package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	flag "github.com/spf13/pflag"
	"go.yaml.in/yaml/v4"
	"golang.org/x/crypto/bcrypt"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/internal/clusterdir"
	"github.com/vehagn/thyra/thyra/internal/host"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
	"github.com/vehagn/thyra/thyra/zot"
)

// MirrorsFile is where thyra zot config writes the machines' mirrors, in common/.
const MirrorsFile = "registry-cache.yaml"

// zotFlags are thyra zot config's (and up's) flags.
func zotFlags(fs *flag.FlagSet) (address *string, upstreams *[]string) {
	address = fs.String("address", "", "Where the machines reach zot, host or host:port (port "+zot.DefaultPort+"); default: this machine's address, or the one set before")
	upstreams = fs.StringArray("upstream", nil, "Another registry to cache, besides "+strings.Join(zot.DefaultUpstreams, ", ")+
		" and the installer's: a host, or http://host:port for one without TLS (repeatable)")

	return address, upstreams
}

// CmdZotConfig writes zot's settings in .thyra/zot and the machines' mirrors in common/.
func CmdZotConfig(fs *flag.FlagSet) cli.RunIn {
	address, upstreams := zotFlags(fs)

	return func(_ context.Context, w *workspace.Workspace, _ []string) error {
		ui.Section("Registry cache")

		_, err := ConfigureZot(w, *address, *upstreams)

		return err
	}
}

// ConfigureZotQuietly is ConfigureZot for thyra init, which lists the files itself.
func ConfigureZotQuietly(w *workspace.Workspace, address string) (string, error) {
	quiet = true
	defer func() { quiet = false }()

	return ConfigureZot(w, address, nil)
}

// quiet keeps ConfigureZot from listing what it wrote.
var quiet bool

// ConfigureZot sets the cache up in the workspace, keeping its logins and certificate
// when they still fit: .thyra/zot (config.json, htpasswd, credentials.json, tls/), zot's
// login for the machines in registry-auth.yaml, and common/registry-cache.yaml. It
// returns zot's address, host:port.
func ConfigureZot(w *workspace.Workspace, address string, extra []string) (string, error) {
	spec := w.Context.Spec.Zot
	if spec == nil {
		spec = &v1alpha1.ZotSpec{}
	}

	if address != "" {
		spec.Address = address
	}

	if spec.Address == "" {
		spec.Address = ZotHere()
	}

	addr, err := zot.Address(spec.Address)
	if err != nil {
		return "", err
	}

	host, port, _ := zot.SplitAddress(addr)
	spec.Address = addr

	for _, u := range extra {
		if !slices.Contains(spec.Upstreams, u) {
			spec.Upstreams = append(spec.Upstreams, u)
		}
	}

	ups := slices.Clone(spec.Upstreams)

	// The installer's registry too, unless zot is where it lives.
	if inv, err := render.LoadInventory(w.ClusterDir()); err == nil && inv.Spec.OS.Installer != "" {
		if h := Host(inv.Spec.OS.Installer); h != addr && !slices.ContainsFunc(ups, func(s string) bool {
			u, _ := zot.ParseUpstream(s)
			return u.Host == h
		}) {
			ups = append(ups, h)
		}
	}

	upstreams, err := zot.Upstreams(ups...)
	if err != nil {
		return "", err
	}

	dir := w.File(workspace.ZotDir)
	if err := os.MkdirAll(filepath.Join(dir, "data"), 0o700); err != nil {
		return "", err
	}

	// Logins: the machines read, you (admin) may push.
	machinePw, _, err := w.EnsureToken(workspace.ZotDir, "machine-password")
	if err != nil {
		return "", err
	}

	adminPw, _, err := w.EnsureToken(workspace.ZotDir, "admin-password")
	if err != nil {
		return "", err
	}

	var htpasswd strings.Builder

	for _, l := range []struct{ user, pw string }{{zot.MachineUser, machinePw}, {zot.AdminUser, adminPw}} {
		h, err := bcryptHash(l.pw)
		if err != nil {
			return "", err
		}

		fmt.Fprintf(&htpasswd, "%s:%s\n", l.user, h)
	}

	// zot's own logins for private upstreams: the machines' logins for them.
	logins, err := Logins(w.File(workspace.RegistryAuth))
	if err != nil {
		return "", err
	}

	creds, err := zot.CredentialsFile(upstreams, logins)
	if err != nil {
		return "", err
	}

	cfg, err := zot.Config(port, upstreams)
	if err != nil {
		return "", err
	}

	// A certificate from the CA in .thyra/ca for the address, renewed a month early.
	if names, notAfter, err := keys.CertNames(filepath.Join(dir, zot.CertFile)); err != nil ||
		!slices.Contains(names, host) || time.Until(notAfter) < 30*24*time.Hour {
		if err := keys.IssueCert(w.File(workspace.CADir), dir, "", host); err != nil {
			return "", err
		}
	}

	for _, f := range []struct {
		name string
		data []byte
	}{
		{zot.ConfigFile, cfg},
		{zot.Htpasswd, []byte(htpasswd.String())},
		{zot.Credentials, creds},
	} {
		if err := workspace.WritePrivate(filepath.Join(dir, f.name), f.data); err != nil {
			return "", err
		}
	}

	caPEM, err := os.ReadFile(w.File(workspace.CADir, keys.CACert))
	if err != nil {
		return "", err
	}

	mirrors, err := zot.MirrorsFile(addr, upstreams, caPEM)
	if err != nil {
		return "", err
	}

	mirrorsPath := w.ClusterDir("common", MirrorsFile)
	if err := os.MkdirAll(filepath.Dir(mirrorsPath), 0o755); err != nil {
		return "", err
	}

	if err := os.WriteFile(mirrorsPath, mirrors, 0o644); err != nil {
		return "", err
	}

	if err := SaveLogin(w.File(workspace.RegistryAuth), addr, zot.MachineUser, machinePw); err != nil {
		return "", err
	}

	w.Context.Spec.Zot = spec
	if err := w.Save(); err != nil {
		return "", err
	}

	hosts := make([]string, len(upstreams))
	for i, u := range upstreams {
		hosts[i] = u.Host
	}

	if quiet {
		return addr, nil
	}

	rel, _ := filepath.Rel(w.Root, mirrorsPath)

	ui.Item(rel, "makes the machines pull through zot at "+addr+", or straight from the registries if it's down")
	ui.Item(".thyra/zot/", "the config, certificate, and logins for zot (your password is in admin-password)")
	ui.Item(".thyra/"+workspace.RegistryAuth, "the machines' read-only login for zot")
	ui.Info("It caches %s", strings.Join(hosts, ", "))

	return addr, nil
}

// Logins are the logins in the registry-auth files, by registry.
func Logins(file string) (map[string]zot.Login, error) {
	data, err := LoginYAML(file)
	if err != nil {
		return nil, err
	}

	return ParseLogins(data)
}

// ParseLogins are the logins in a registry-auth file's content, by registry. It clears data when
// it has them.
func ParseLogins(data []byte) (map[string]zot.Login, error) {
	defer clear(data)

	out := map[string]zot.Login{}

	docs, err := render.ParseSecretDocuments("registry logins", data)
	if err != nil {
		return nil, err
	}

	for _, d := range docs {
		var l registryLogin
		if err := yaml.Unmarshal(d.Data, &l); err != nil {
			return nil, err
		}

		if l.Kind == "RegistryAuthConfig" && l.Username != "" {
			out[l.Name] = zot.Login{Username: l.Username, Password: l.Password}
		}
	}

	return out, nil
}

// ZotContainer is the name of the workspace's zot container.
func ZotContainer(w *workspace.Workspace) string {
	return "thyra-zot-" + clusterdir.ClusterName(w)
}

// Zot is a container that Thyra runs zot in on this machine, for this checkout or another one.
type Zot struct {
	Name string
	// Dir is the .thyra/zot folder that it runs with, and Port what it listens on here.
	Dir, Port string
}

// Zots are the containers on this machine that Thyra runs zot in.
func Zots(engine string) ([]Zot, error) {
	out, err := exec.Command(engine, "ps", "-a", "--filter", "name=thyra-zot-", "--format", "{{.Names}}").Output()
	if err != nil {
		return nil, fmt.Errorf("%s ps: %w", engine, err)
	}

	names := strings.Fields(string(out))
	if len(names) == 0 {
		return nil, nil
	}

	if out, err = exec.Command(engine, append([]string{"container", "inspect"}, names...)...).Output(); err != nil {
		return nil, fmt.Errorf("%s inspect: %w", engine, err)
	}

	return parseZots(out)
}

// parseZots reads what podman inspect or docker inspect says about the containers.
func parseZots(data []byte) ([]Zot, error) {
	var containers []struct {
		Name       string
		HostConfig struct {
			Binds        []string
			PortBindings map[string][]struct{ HostPort string }
		}
	}

	if err := json.Unmarshal(data, &containers); err != nil {
		return nil, err
	}

	var zots []Zot

	for _, c := range containers {
		z := Zot{Name: strings.TrimPrefix(c.Name, "/")} // docker has the slash

		for _, b := range c.HostConfig.Binds {
			if dir, _, ok := strings.Cut(b, ":"+zot.ConfigDir+":"); ok {
				z.Dir = dir
			}
		}

		for _, ports := range c.HostConfig.PortBindings {
			for _, p := range ports {
				z.Port = p.HostPort
			}
		}

		zots = append(zots, z)
	}

	return zots, nil
}

// Of reports whether it's the workspace's own. The name doesn't say so: it has the cluster's, which
// another checkout may share, and a branch without cluster.yaml doesn't have.
func (z Zot) Of(w *workspace.Workspace) bool {
	dir := w.File(workspace.ZotDir)
	if z.Dir == dir {
		return true
	}

	a, errA := os.Stat(z.Dir)
	b, errB := os.Stat(dir)

	return errA == nil && errB == nil && os.SameFile(a, b)
}

// InTheWay reports whether it isn't the workspace's own, but has the name or the address of it.
func (z Zot) InTheWay(w *workspace.Workspace) bool {
	if z.Of(w) || w.Context.Spec.Zot == nil {
		return false
	}

	on, port, err := zot.SplitAddress(w.Context.Spec.Zot.Address)

	return z.Name == ZotContainer(w) || err == nil && z.Port == port && host.IsLocal(on)
}

// container is the name of the workspace's zot container: the one that is there, or else what we'd call it.
func container(engine string, w *workspace.Workspace) string {
	zots, _ := Zots(engine) // without it, the name is the best guess
	for _, z := range zots {
		if z.Of(w) {
			return z.Name
		}
	}

	return ZotContainer(w)
}

// CmdZotUp sets zot up (when it isn't yet, or with flags) and runs it here.
func CmdZotUp(fs *flag.FlagSet) cli.RunIn {
	address, upstreams := zotFlags(fs)

	return func(ctx context.Context, w *workspace.Workspace, _ []string) error {
		ui.Section("Registry cache")

		if _, err := ConfigureZot(w, *address, *upstreams); err != nil {
			return err
		}

		return StartZot(ctx, w)
	}
}

// StartZot runs zot here with podman or docker, replacing a container from before, and
// waits until it answers with the machines' login.
func StartZot(ctx context.Context, w *workspace.Workspace) error {
	engine, err := imager.Engine()
	if err != nil {
		return err
	}

	_, port, err := zot.SplitAddress(w.Context.Spec.Zot.Address)
	if err != nil {
		return err
	}

	dir := w.File(workspace.ZotDir)
	name := ZotContainer(w)

	// A backup doesn't have zot's images, and Docker would make their folder as root.
	if err := os.MkdirAll(filepath.Join(dir, "data"), 0o700); err != nil {
		return err
	}

	// Root in a rootless podman is you; docker gets your own user, which owns the folder.
	user := fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
	if filepath.Base(engine) == "podman" || os.Getuid() < 0 {
		user = "0:0"
	}

	_ = exec.CommandContext(ctx, engine, "rm", "-f", name).Run()

	// podman on macOS starts the container even when it can't publish the port, and then
	// another program answers there: say which, rather than wait for zot.
	if err := portFree(ctx, port); err != nil {
		return err
	}

	s := ui.Begin("Starting zot (%s, container %s)", engine, name)

	run := []string{
		"run", "-d", "--name", name, "--restart", "unless-stopped",
		"-p", port + ":" + port,
		"-v", dir + ":" + zot.ConfigDir + ":ro",
		"-v", filepath.Join(dir, "data") + ":" + zot.StorageDir,
		"--user", user, "--read-only", "--tmpfs", "/tmp",
		zot.Image, "serve", zot.ConfigDir + "/" + zot.ConfigFile,
	}

	if out, err := exec.CommandContext(ctx, engine, run...).CombinedOutput(); err != nil {
		s.Fail("zot didn't start")

		return fmt.Errorf("%s couldn't start zot (%w)\n%s", engine, err, strings.TrimSpace(string(out)))
	}

	machinePw, err := w.ReadSecret(filepath.Join(workspace.ZotDir, "machine-password"))
	if err != nil {
		return err
	}

	local := net.JoinHostPort("127.0.0.1", port)

	deadline := time.Now().Add(90 * time.Second)

	for {
		status, err := AskZot(ctx, w, local, "/v2/", zot.MachineUser, machinePw, nil)
		if err == nil && status == http.StatusOK {
			break
		}

		if time.Now().After(deadline) {
			s.Fail("zot doesn't answer")

			logs, _ := exec.CommandContext(ctx, engine, "logs", "--tail", "20", name).CombinedOutput()

			return fmt.Errorf("zot at %s: %v (status %d)\n%s", local, err, status, strings.TrimSpace(string(logs)))
		}

		if err := rollout.Sleep(ctx, time.Second); err != nil {
			return err
		}
	}

	s.Succeed("zot is running at %s, and the machines reach it at %s", local, w.Context.Spec.Zot.Address)
	ui.Hint("It keeps running until you stop it with %s, even if you restart this machine", ui.Code("thyra zot down"))

	return nil
}

// portFree checks that no other program listens on port here, after a moment for a
// container just removed to let go of it.
func portFree(ctx context.Context, port string) error {
	var err error

	for range 10 {
		var l net.Listener
		if l, err = net.Listen("tcp", ":"+port); err == nil {
			return l.Close()
		}

		if err := rollout.Sleep(ctx, 500*time.Millisecond); err != nil {
			return err
		}
	}

	stop := "Find out which one with lsof -i :" + port + ", and stop it"
	if runtime.GOOS == "darwin" && (port == "5000" || port == "7000") {
		stop = "On macOS that's the AirPlay Receiver, which you can turn off in System Settings > General > AirDrop & Handoff"
	}

	return fmt.Errorf("another program on this machine uses port %s, so zot can't start (%w). %s. You can also give zot another port with "+
		"thyra zot config --address <host>:<port>. If the installer is in zot, change the port in spec.os.installer as well", port, err, stop)
}

// AskZot asks zot at address for path with a login, trusting the workspace's CA, and
// decodes JSON into out when given.
func AskZot(ctx context.Context, w *workspace.Workspace, address, path, user, pw string, out any) (int, error) {
	c := &http.Client{Timeout: 5 * time.Second, Transport: ZotTransport(w)}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+address+path, nil)
	if err != nil {
		return 0, err
	}

	req.SetBasicAuth(user, pw)

	resp, err := c.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if out != nil && resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return resp.StatusCode, err
		}
	}

	return resp.StatusCode, nil
}

// CmdZotDown stops and removes zot's container; its data stays in .thyra/zot/data.
func CmdZotDown(fs *flag.FlagSet) cli.RunIn {
	return func(_ context.Context, w *workspace.Workspace, _ []string) error {
		engine, err := imager.Engine()
		if err != nil {
			return err
		}

		name := container(engine, w)

		if out, err := exec.Command(engine, "rm", "-f", name).CombinedOutput(); err != nil {
			return fmt.Errorf("%s rm: %w\n%s", engine, err, strings.TrimSpace(string(out)))
		}

		ui.OK("Stopped zot. Its images are still in .thyra/zot/data")
		ui.Hint("The machines now pull straight from the registries. If you don't want to use zot any more, delete %s, commit the change, and run thyra sync", w.Path("common", MirrorsFile))

		return nil
	}
}

// CmdZotStatus says whether zot runs here and answers, and what it holds.
func CmdZotStatus(fs *flag.FlagSet) cli.RunIn {
	return func(ctx context.Context, w *workspace.Workspace, _ []string) error {
		if w.Context.Spec.Zot == nil {
			return errors.New("this cluster doesn't have a registry cache yet. You can run one here with thyra zot up, or on another host with thyra zot bundle")
		}

		addr := w.Context.Spec.Zot.Address
		ui.Say("The machines reach zot at %s", addr)

		if engine, err := imager.Engine(); err == nil {
			name := container(engine, w)

			state, err := exec.CommandContext(ctx, engine, "inspect", "-f", "{{.State.Status}}", name).Output()
			if err != nil {
				ui.Info("It isn't running on this computer")
			} else {
				ui.Info("It's on this computer, in the container %s (%s)", name, strings.TrimSpace(string(state)))
			}
		}

		adminPw, err := w.ReadSecret(filepath.Join(workspace.ZotDir, "admin-password"))
		if err != nil {
			return err
		}

		var catalog struct {
			Repositories []string `json:"repositories"`
		}

		status, err := AskZot(ctx, w, addr, "/v2/_catalog", zot.AdminUser, adminPw, &catalog)
		if err != nil || status != http.StatusOK {
			why := fmt.Sprintf("status %d", status)
			if err != nil {
				why = host.DialError(err)
			}

			ui.Warn("zot doesn't answer at %s (%s), so the machines pull straight from the registries", addr, why)
			ui.Hint("%s", ZotFix(w))

			return nil
		}

		ui.OK("zot answers at %s, and has %d %s", addr, len(catalog.Repositories), ui.Plural(len(catalog.Repositories), "repository", "repositories"))

		for _, r := range catalog.Repositories {
			ui.Info("%s", r)
		}

		return nil
	}
}

// CmdZotBundle writes a folder that runs zot on another host: the config, logins and
// certificate, and a compose.yaml.
func CmdZotBundle(fs *flag.FlagSet) cli.RunIn {
	address, upstreams := zotFlags(fs)

	return func(_ context.Context, w *workspace.Workspace, rest []string) error {
		if len(rest) != 1 {
			return cli.Missing("a folder, and where zot will run", "thyra zot bundle <folder> --address <host[:port]>")
		}

		// The address set before may be this computer's, from the zot that runs here.
		before := ""
		if w.Context.Spec.Zot != nil {
			before, _, _ = zot.SplitAddress(w.Context.Spec.Zot.Address)
		}

		if *address == "" && (before == "" || host.IsLocal(before)) {
			return errors.New("we need the address that the machines will reach zot at on that host, e.g. --address nas.example.com")
		}

		ui.Section("Registry cache for another host")

		addr, err := ConfigureZot(w, *address, *upstreams)
		if err != nil {
			return err
		}

		_, port, _ := zot.SplitAddress(addr)
		out := rest[0]

		if err := os.MkdirAll(filepath.Join(out, "data"), 0o700); err != nil {
			return err
		}

		// The folder has zot's logins and key, and may well be inside the repository.
		if err := os.WriteFile(filepath.Join(out, ".gitignore"), []byte("*\n"), 0o644); err != nil { //nolint:gosec // nothing secret
			return err
		}

		files, err := ZotFiles(w)
		if err != nil {
			return err
		}

		for f, data := range files {
			if err := workspace.WritePrivate(filepath.Join(out, f), data); err != nil {
				return err
			}
		}

		compose, err := zot.Compose(port)
		if err != nil {
			return err
		}

		if err := os.WriteFile(filepath.Join(out, "compose.yaml"), compose, 0o644); err != nil {
			return err
		}

		ui.Item(out+"/", "copy this folder to that host, and run "+ui.Code("docker compose up -d")+" (or podman compose) there")
		ui.Warn("It contains the logins and the certificate key for zot, so make sure to copy it over e.g. ssh, and to keep it to yourself")
		ui.Hint("Next, commit %s, and run thyra sync to make the machines use it", w.Path("common", MirrorsFile))

		return nil
	}
}

// ZotFiles are the files that zot reads, from .thyra/zot.
func ZotFiles(w *workspace.Workspace) (map[string][]byte, error) {
	files := map[string][]byte{}

	for _, f := range []string{zot.ConfigFile, zot.Htpasswd, zot.Credentials, zot.CertFile, zot.KeyFile} {
		data, err := os.ReadFile(w.File(workspace.ZotDir, f))
		if err != nil {
			return nil, err
		}

		files[f] = data
	}

	return files, nil
}

// bcryptHash is the bcrypt hash of a password for zot's htpasswd file.
func bcryptHash(pw string) (string, error) {
	h, err := bcrypt.GenerateFromPassword([]byte(pw), 12)
	if err != nil {
		return "", err
	}

	return string(h), nil
}

// ZotHere is where the machines reach a zot this machine runs: its address, and zot's
// port, or the next free one when another program holds it.
func ZotHere() string {
	return net.JoinHostPort(host.Address(), host.FreePortSaid(zot.DefaultPort, "zot"))
}
