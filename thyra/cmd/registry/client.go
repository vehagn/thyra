package registry

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/crane"

	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/internal/host"
	"github.com/vehagn/thyra/thyra/internal/yamldoc"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/workspace"
	"github.com/vehagn/thyra/thyra/zot"
)

// Host is the registry endpoint of an image repository, as Talos's
// RegistryAuthConfig names it: ghcr.io for ghcr.io/you/talos-installer.
func Host(repo string) string {
	h, _, _ := strings.Cut(repo, "/")

	return h
}

// ZotTransport reaches the workspace's zot: straight, not through a proxy, as it is on
// the local network, trusting the workspace's CA.
func ZotTransport(w *workspace.Workspace) *http.Transport {
	pool := x509.NewCertPool()

	if ca, err := os.ReadFile(w.File(workspace.CADir, keys.CACert)); err == nil {
		pool.AppendCertsFromPEM(ca)
	}

	name, _, _ := zot.SplitAddress(w.Context.Spec.Zot.Address)

	return &http.Transport{
		Proxy:               nil,
		TLSClientConfig:     &tls.Config{RootCAs: pool, ServerName: name, MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout: 10 * time.Second,
	}
}

// InZot reports whether an image repository is in the workspace's zot, rather than
// one zot caches.
func InZot(w *workspace.Workspace, repo string) bool {
	return w.Context.Spec.Zot != nil && Host(repo) == w.Context.Spec.Zot.Address
}

// ZotFix says what to do about the workspace's zot when it doesn't answer.
func ZotFix(w *workspace.Workspace) string {
	addr, _, _ := zot.SplitAddress(w.Context.Spec.Zot.Address)

	switch moved := Moved(w, addr); {
	case host.IsLocal(addr):
		return "Start it with thyra zot up"
	case moved != "":
		return moved
	default:
		return "To run it there, make a folder with everything it needs with thyra zot bundle <folder>"
	}
}

// Moved says what to do if addr was this computer's address and no longer is, or nothing. New machines
// ask Thyra at this computer, so that is the address it had.
func Moved(w *workspace.Workspace, addr string) string {
	u, err := url.Parse(w.Context.Spec.Thyra.URL)
	if err != nil || u.Hostname() != addr || net.ParseIP(addr) == nil || host.IsLocal(addr) {
		return ""
	}

	return fmt.Sprintf("%s was the address of this computer, which now has %s. Get the old one back, or see \"A new address\" in docs/images.md", addr, host.Address())
}

// Options are how thyra reaches repo's registry: for the workspace's zot, with
// zot's admin login and the workspace's CA; otherwise as docker login or podman login
// keep it, and with TLS unless the cluster's config says that it has none.
func Options(w *workspace.Workspace, repo string) []crane.Option {
	if !InZot(w, repo) {
		if PlainHTTP(w, Host(repo)) {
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
		crane.WithTransport(ZotTransport(w)),
		crane.WithAuthFromKeychain(authn.NewMultiKeychain(staticKeychain{Host(repo): login}, authn.DefaultKeychain)),
	}
}

// PlainHTTP reports whether the machines pull from a registry without TLS: a RegistryMirrorConfig
// has its own address with http://, or zot caches it that way.
func PlainHTTP(w *workspace.Workspace, host string) bool {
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
