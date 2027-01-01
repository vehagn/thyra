package registry

import (
	"cmp"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/internal/host"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
	"github.com/vehagn/thyra/thyra/zot"
)

// MirrorsFile is where thyra zot config writes the machines' mirrors, in common/.
const MirrorsFile = "registry-cache.yaml"

// ZotConfig is the registry cache of a workspace, as it's configured.
type ZotConfig struct {
	// Address is where the machines reach it, host:port.
	Address string

	w         *workspace.Workspace
	upstreams []zot.Upstream
}

// ConfigureZot sets the cache up in the workspace, keeping its logins and certificate
// when they still fit: .thyra/zot (config.json, htpasswd, credentials.json, tls/), zot's
// login for the machines in registry-auth.yaml, and common/registry-cache.yaml. Without an
// address, it keeps the one it has, or gets one on this machine.
func ConfigureZot(w *workspace.Workspace, address string, extra []string) (*ZotConfig, error) {
	spec := w.Context.Spec.Zot
	if spec == nil {
		spec = &v1alpha1.ZotSpec{}
	}

	if address = cmp.Or(address, spec.Address); address == "" {
		address = ZotHere()
	}

	address, err := zot.Address(address)
	if err != nil {
		return nil, err
	}

	spec.Address = address

	for _, u := range extra {
		if !slices.Contains(spec.Upstreams, u) {
			spec.Upstreams = append(spec.Upstreams, u)
		}
	}

	c := &ZotConfig{Address: address, w: w}
	if c.upstreams, err = zot.Upstreams(c.withInstaller(spec.Upstreams)...); err != nil {
		return nil, err
	}

	if err := os.MkdirAll(w.File(workspace.ZotDir, "data"), 0o700); err != nil {
		return nil, err
	}

	for _, write := range []func() error{c.writeLogins, c.writeConfig, c.writeCert, c.writeMirrors} {
		if err := write(); err != nil {
			return nil, err
		}
	}

	w.Context.Spec.Zot = spec

	return c, w.Save()
}

// withInstaller adds the installer's registry to the upstreams, unless zot is where it lives.
func (c *ZotConfig) withInstaller(upstreams []string) []string {
	inv, err := render.LoadInventory(c.w.ClusterDir())
	if err != nil || inv.Spec.OS.Installer == "" {
		return upstreams
	}

	h := Host(inv.Spec.OS.Installer)
	if h == c.Address || slices.ContainsFunc(upstreams, func(s string) bool {
		u, _ := zot.ParseUpstream(s)

		return u.Host == h
	}) {
		return upstreams
	}

	return append(slices.Clone(upstreams), h)
}

// writeLogins writes who may use zot: the machines read, and you (admin) may push. zot itself gets the
// machines' logins for private upstreams.
func (c *ZotConfig) writeLogins() error {
	var htpasswd strings.Builder

	for _, l := range []struct{ user, file string }{{zot.MachineUser, "machine-password"}, {zot.AdminUser, "admin-password"}} {
		pw, _, err := c.w.EnsureToken(workspace.ZotDir, l.file)
		if err != nil {
			return err
		}

		hash, err := bcrypt.GenerateFromPassword([]byte(pw), 12)
		if err != nil {
			return err
		}

		fmt.Fprintf(&htpasswd, "%s:%s\n", l.user, hash)

		if l.user == zot.MachineUser {
			if err := SaveLogin(c.w.File(workspace.RegistryAuth), c.Address, l.user, pw); err != nil {
				return err
			}
		}
	}

	if err := c.write(zot.Htpasswd, []byte(htpasswd.String())); err != nil {
		return err
	}

	logins, err := Logins(c.w.File(workspace.RegistryAuth))
	if err != nil {
		return err
	}

	creds, err := zot.CredentialsFile(c.upstreams, logins)
	if err != nil {
		return err
	}

	return c.write(zot.Credentials, creds)
}

// writeConfig writes zot's own config.json.
func (c *ZotConfig) writeConfig() error {
	_, port, _ := zot.SplitAddress(c.Address)

	cfg, err := zot.Config(port, c.upstreams)
	if err != nil {
		return err
	}

	return c.write(zot.ConfigFile, cfg)
}

// writeCert makes sure that zot has a certificate for its address from the CA in .thyra/ca. It's renewed a
// month early.
func (c *ZotConfig) writeCert() error {
	host, _, _ := zot.SplitAddress(c.Address)
	dir := c.w.File(workspace.ZotDir)

	names, notAfter, err := keys.CertNames(filepath.Join(dir, zot.CertFile))
	if err == nil && slices.Contains(names, host) && time.Until(notAfter) > 30*24*time.Hour {
		return nil
	}

	return keys.IssueCert(c.w.File(workspace.CADir), dir, "", host)
}

// writeMirrors writes the document that has the machines pull through zot, and trust its certificate.
func (c *ZotConfig) writeMirrors() error {
	ca, err := os.ReadFile(c.w.File(workspace.CADir, keys.CACert))
	if err != nil {
		return err
	}

	mirrors, err := zot.MirrorsFile(c.Address, c.upstreams, ca)
	if err != nil {
		return err
	}

	file := c.w.ClusterDir("common", MirrorsFile)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}

	return os.WriteFile(file, mirrors, 0o644)
}

func (c *ZotConfig) write(name string, data []byte) error {
	return workspace.WritePrivate(c.w.File(workspace.ZotDir, name), data)
}

// Say lists what was written.
func (c *ZotConfig) Say() {
	hosts := make([]string, len(c.upstreams))
	for i, u := range c.upstreams {
		hosts[i] = u.Host
	}

	ui.Item(c.w.Path("common", MirrorsFile), "makes the machines pull through zot at "+c.Address+", or straight from the registries if it's down")
	ui.Item(".thyra/zot/", "the config, certificate, and logins for zot (your password is in admin-password)")
	ui.Item(".thyra/"+workspace.RegistryAuth, "the machines' read-only login for zot")
	ui.Info("It caches %s", strings.Join(hosts, ", "))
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

// ZotHere is where the machines reach a zot this machine runs: its address, and zot's
// port, or the next free one when another program holds it.
func ZotHere() string {
	return net.JoinHostPort(host.Address(), host.FreePortSaid(zot.DefaultPort, "zot"))
}
