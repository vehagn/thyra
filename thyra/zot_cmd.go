package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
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

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/crane"
	flag "github.com/spf13/pflag"
	"go.yaml.in/yaml/v4"
	"golang.org/x/crypto/bcrypt"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/internal/yamldoc"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/workspace"
	"github.com/vehagn/thyra/thyra/zot"
)

// MirrorsFile is where thyra zot config writes the machines' mirrors, in common/.
const mirrorsFile = "registry-cache.yaml"

// zotFlags are thyra zot config's (and up's) flags.
func zotFlags(fs *flag.FlagSet) (address *string, upstreams *[]string) {
	address = fs.String("address", "", "Where the machines reach zot, host or host:port (port "+zot.DefaultPort+"); default: this machine's address, or the one set before")
	upstreams = fs.StringArray("upstream", nil, "Another registry to cache, besides "+strings.Join(zot.DefaultUpstreams, ", ")+
		" and the installer's: a host, or http://host:port for one without TLS (repeatable)")

	return address, upstreams
}

// cmdZotConfig writes zot's settings in .thyra/zot and the machines' mirrors in common/.
func cmdZotConfig(fs *flag.FlagSet) runIn {
	address, upstreams := zotFlags(fs)

	return func(_ context.Context, w *workspace.Workspace, _ []string) error {
		section("Registry cache")

		_, err := configureZot(w, *address, *upstreams)

		return err
	}
}

// configureZotQuietly is configureZot for thyra init, which lists the files itself.
func configureZotQuietly(w *workspace.Workspace, address string) (string, error) {
	quiet = true
	defer func() { quiet = false }()

	return configureZot(w, address, nil)
}

// quiet keeps configureZot from listing what it wrote.
var quiet bool

// configureZot sets the cache up in the workspace, keeping its logins and certificate
// when they still fit: .thyra/zot (config.json, htpasswd, credentials.json, tls/), zot's
// login for the machines in registry-auth.yaml, and common/registry-cache.yaml. It
// returns zot's address, host:port.
func configureZot(w *workspace.Workspace, address string, extra []string) (string, error) {
	spec := w.Context.Spec.Zot
	if spec == nil {
		spec = &v1alpha1.ZotSpec{}
	}

	if address != "" {
		spec.Address = address
	}

	if spec.Address == "" {
		spec.Address = zotHere()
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
	if inv, err := render.LoadInventory(w.ClusterDir()); err == nil && inv.Spec.Talos.Installer != "" {
		if h := registryHost(inv.Spec.Talos.Installer); h != addr && !slices.ContainsFunc(ups, func(s string) bool {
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
	logins, err := registryLogins(w.File(workspace.RegistryAuth))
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

	mirrorsPath := w.ClusterDir("common", mirrorsFile)
	if err := os.MkdirAll(filepath.Dir(mirrorsPath), 0o755); err != nil {
		return "", err
	}

	if err := os.WriteFile(mirrorsPath, mirrors, 0o644); err != nil {
		return "", err
	}

	if err := saveRegistryLogin(w.File(workspace.RegistryAuth), addr, zot.MachineUser, machinePw); err != nil {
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

	item(rel, "makes the machines pull through zot at "+addr+", or straight from the registries if it's down")
	item(".thyra/zot/", "the config, certificate, and logins for zot (your password is in admin-password)")
	item(".thyra/"+workspace.RegistryAuth, "the machines' read-only login for zot")
	infof("It caches %s", strings.Join(hosts, ", "))

	return addr, nil
}

// registryLogins are the logins in the registry-auth files, by registry.
func registryLogins(file string) (map[string]zot.Login, error) {
	data, err := registryAuthDocs(file)
	if err != nil {
		return nil, err
	}

	return parseLogins(data)
}

func parseLogins(data []byte) (map[string]zot.Login, error) {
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

// zotContainer is the name of the workspace's zot container.
func zotContainer(w *workspace.Workspace) string {
	return "thyra-zot-" + workspaceClusterName(w)
}

// cmdZotUp sets zot up (when it isn't yet, or with flags) and runs it here.
func cmdZotUp(fs *flag.FlagSet) runIn {
	address, upstreams := zotFlags(fs)

	return func(ctx context.Context, w *workspace.Workspace, _ []string) error {
		section("Registry cache")

		if _, err := configureZot(w, *address, *upstreams); err != nil {
			return err
		}

		return startZot(ctx, w)
	}
}

// startZot runs zot here with podman or docker, replacing a container from before, and
// waits until it answers with the machines' login.
func startZot(ctx context.Context, w *workspace.Workspace) error {
	engine, err := imager.Engine()
	if err != nil {
		return err
	}

	_, port, err := zot.SplitAddress(w.Context.Spec.Zot.Address)
	if err != nil {
		return err
	}

	dir := w.File(workspace.ZotDir)
	name := zotContainer(w)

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

	s := begin("Starting zot (%s, container %s)", engine, name)

	run := []string{
		"run", "-d", "--name", name, "--restart", "unless-stopped",
		"-p", port + ":" + port,
		"-v", dir + ":" + zot.ConfigDir + ":ro",
		"-v", filepath.Join(dir, "data") + ":" + zot.StorageDir,
		"--user", user, "--read-only", "--tmpfs", "/tmp",
		zot.Image, "serve", zot.ConfigDir + "/" + zot.ConfigFile,
	}

	if out, err := exec.CommandContext(ctx, engine, run...).CombinedOutput(); err != nil {
		s.fail("zot didn't start")

		return fmt.Errorf("%s couldn't start zot (%w)\n%s", engine, err, strings.TrimSpace(string(out)))
	}

	machinePw, err := w.ReadSecret(filepath.Join(workspace.ZotDir, "machine-password"))
	if err != nil {
		return err
	}

	local := net.JoinHostPort("127.0.0.1", port)

	deadline := time.Now().Add(90 * time.Second)

	for {
		status, err := zotGet(ctx, w, local, "/v2/", zot.MachineUser, machinePw, nil)
		if err == nil && status == http.StatusOK {
			break
		}

		if time.Now().After(deadline) {
			s.fail("zot doesn't answer")

			logs, _ := exec.CommandContext(ctx, engine, "logs", "--tail", "20", name).CombinedOutput()

			return fmt.Errorf("zot at %s: %v (status %d)\n%s", local, err, status, strings.TrimSpace(string(logs)))
		}

		if err := rollout.Sleep(ctx, time.Second); err != nil {
			return err
		}
	}

	s.succeed("zot is running at %s, and the machines reach it at %s", local, w.Context.Spec.Zot.Address)
	hintf("It keeps running until you stop it with %s, even if you restart this machine", code("thyra zot down"))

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
		"thyra zot config --address <host>:<port>. If the installer is in zot, change the port in spec.talos.installer as well", port, err, stop)
}

// zotGet asks zot at address for path with a login, trusting the workspace's CA, and
// decodes JSON into out when given.
func zotGet(ctx context.Context, w *workspace.Workspace, address, path, user, pw string, out any) (int, error) {
	c := &http.Client{Timeout: 5 * time.Second, Transport: zotTransport(w)}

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

// zotTransport reaches the workspace's zot: straight, not through a proxy, as it is on
// the local network, trusting the workspace's CA.
func zotTransport(w *workspace.Workspace) *http.Transport {
	pool := x509.NewCertPool()

	if ca, err := os.ReadFile(w.File(workspace.CADir, keys.CACert)); err == nil {
		pool.AppendCertsFromPEM(ca)
	}

	host, _, _ := zot.SplitAddress(w.Context.Spec.Zot.Address)

	return &http.Transport{
		Proxy:               nil,
		TLSClientConfig:     &tls.Config{RootCAs: pool, ServerName: host, MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout: 10 * time.Second,
	}
}

// inZot reports whether an image repository is in the workspace's zot, rather than
// one zot caches.
func inZot(w *workspace.Workspace, repo string) bool {
	return w.Context.Spec.Zot != nil && registryHost(repo) == w.Context.Spec.Zot.Address
}

// registryOptions are how thyra reaches repo's registry: for the workspace's zot, with
// zot's admin login and the workspace's CA; otherwise as docker login or podman login
// keep it, and with TLS unless the cluster's config says that it has none.
func registryOptions(w *workspace.Workspace, repo string) []crane.Option {
	if !inZot(w, repo) {
		if plainHTTP(w, registryHost(repo)) {
			return []crane.Option{imager.PlainHTTP}
		}

		return nil
	}

	pw, err := w.ReadSecret(filepath.Join(workspace.ZotDir, "admin-password"))
	if err != nil {
		return nil
	}

	login := authn.FromConfig(authn.AuthConfig{Username: zot.AdminUser, Password: pw})

	return []crane.Option{
		crane.WithTransport(zotTransport(w)),
		crane.WithAuthFromKeychain(authn.NewMultiKeychain(staticKeychain{registryHost(repo): login}, authn.DefaultKeychain)),
	}
}

// plainHTTP reports whether the machines pull from a registry without TLS: a RegistryMirrorConfig
// has its own address with http://, or zot caches it that way.
func plainHTTP(w *workspace.Workspace, host string) bool {
	if z := w.Context.Spec.Zot; z != nil && slices.Contains(z.Upstreams, "http://"+host) {
		return true
	}

	for _, folder := range []string{"common", "controlplane", "worker"} {
		files, _ := filepath.Glob(w.ClusterDir(folder, "*.yaml"))

		for _, file := range files {
			data, _ := os.ReadFile(file)
			docs, _ := yamldoc.Nodes(data) // rendering says what's wrong with it

			for _, d := range docs {
				var mirror struct {
					Kind, Name string
					Endpoints  []struct{ URL string }
				}

				_ = d.Decode(&mirror)

				if mirror.Kind == "RegistryMirrorConfig" && mirror.Name == host && slices.ContainsFunc(mirror.Endpoints,
					func(e struct{ URL string }) bool { return strings.TrimSuffix(e.URL, "/") == "http://"+host }) {
					return true
				}
			}
		}
	}

	return false
}

// staticKeychain gives a login per registry host.
type staticKeychain map[string]authn.Authenticator

func (k staticKeychain) Resolve(r authn.Resource) (authn.Authenticator, error) {
	if a, ok := k[r.RegistryStr()]; ok {
		return a, nil
	}

	return authn.Anonymous, nil
}

// cmdZotDown stops and removes zot's container; its data stays in .thyra/zot/data.
func cmdZotDown(fs *flag.FlagSet) runIn {
	return func(_ context.Context, w *workspace.Workspace, _ []string) error {
		engine, err := imager.Engine()
		if err != nil {
			return err
		}

		name := zotContainer(w)

		if out, err := exec.Command(engine, "rm", "-f", name).CombinedOutput(); err != nil {
			return fmt.Errorf("%s rm: %w\n%s", engine, err, strings.TrimSpace(string(out)))
		}

		okf("Stopped zot. Its images are still in .thyra/zot/data")
		hintf("The machines now pull straight from the registries. If you don't want to use zot any more, delete %s, commit the change, and run thyra sync", w.Path("common", mirrorsFile))

		return nil
	}
}

// cmdZotStatus says whether zot runs here and answers, and what it holds.
func cmdZotStatus(fs *flag.FlagSet) runIn {
	return func(ctx context.Context, w *workspace.Workspace, _ []string) error {
		if w.Context.Spec.Zot == nil {
			return errors.New("this cluster doesn't have a registry cache yet. You can run one here with thyra zot up, or on another host with thyra zot bundle")
		}

		addr := w.Context.Spec.Zot.Address
		say("The machines reach zot at %s", addr)

		if engine, err := imager.Engine(); err == nil {
			state, err := exec.CommandContext(ctx, engine, "inspect", "-f", "{{.State.Status}}", zotContainer(w)).Output()
			if err != nil {
				infof("It isn't running on this computer")
			} else {
				infof("It's on this computer, in the container %s (%s)", zotContainer(w), strings.TrimSpace(string(state)))
			}
		}

		adminPw, err := w.ReadSecret(filepath.Join(workspace.ZotDir, "admin-password"))
		if err != nil {
			return err
		}

		var catalog struct {
			Repositories []string `json:"repositories"`
		}

		status, err := zotGet(ctx, w, addr, "/v2/_catalog", zot.AdminUser, adminPw, &catalog)
		if err != nil || status != http.StatusOK {
			why := fmt.Sprintf("status %d", status)
			if err != nil {
				why = dialError(err)
			}

			warnf("zot doesn't answer at %s (%s), so the machines pull straight from the registries", addr, why)

			if host, _, _ := zot.SplitAddress(addr); isLocalAddress(host) {
				hintf("Start it with %s", code("thyra zot up"))
			}

			return nil
		}

		okf("zot answers at %s, and has %d %s", addr, len(catalog.Repositories), plural(len(catalog.Repositories), "repository", "repositories"))

		for _, r := range catalog.Repositories {
			infof("%s", r)
		}

		return nil
	}
}

// cmdZotBundle writes a folder that runs zot on another host: the config, logins and
// certificate, and a compose.yaml.
func cmdZotBundle(fs *flag.FlagSet) runIn {
	address, upstreams := zotFlags(fs)

	return func(_ context.Context, w *workspace.Workspace, rest []string) error {
		if len(rest) != 1 {
			return missing("a folder, and where zot will run", "thyra zot bundle <folder> --address <host[:port]>")
		}

		// The address set before may be this computer's, from the zot that runs here.
		before := ""
		if w.Context.Spec.Zot != nil {
			before, _, _ = zot.SplitAddress(w.Context.Spec.Zot.Address)
		}

		if *address == "" && (before == "" || isLocalAddress(before)) {
			return errors.New("we need the address that the machines will reach zot at on that host, e.g. --address nas.example.com")
		}

		section("Registry cache for another host")

		addr, err := configureZot(w, *address, *upstreams)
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

		files, err := zotFiles(w)
		if err != nil {
			return err
		}

		for f, data := range files {
			if err := workspace.WritePrivate(filepath.Join(out, f), data); err != nil {
				return err
			}
		}

		if err := os.WriteFile(filepath.Join(out, "compose.yaml"), zot.Compose(port), 0o644); err != nil {
			return err
		}

		item(out+"/", "copy this folder to that host, and run "+code("docker compose up -d")+" (or podman compose) there")
		warnf("It contains the logins and the certificate key for zot, so make sure to copy it over e.g. ssh, and to keep it to yourself")
		hintf("Next, commit %s, and run thyra sync to make the machines use it", w.Path("common", mirrorsFile))

		return nil
	}
}

// zotFiles are the files that zot reads, from .thyra/zot.
func zotFiles(w *workspace.Workspace) (map[string][]byte, error) {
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

// isLocalAddress reports whether host is one of this machine's addresses.
func isLocalAddress(host string) bool {
	if host == "localhost" || host == localAddress() {
		return true
	}

	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}

	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.String() == host {
			return true
		}
	}

	return false
}

// plural is one when n is 1, else many.
func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}

	return many
}

// bcryptHash is the bcrypt hash of a password for zot's htpasswd file.
func bcryptHash(pw string) (string, error) {
	h, err := bcrypt.GenerateFromPassword([]byte(pw), 12)
	if err != nil {
		return "", err
	}

	return string(h), nil
}
