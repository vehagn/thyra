package registry

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/internal/testkit"
)

// A port another program holds is an error that says so, before zot is started; a free
// one is fine.
func TestPortFree(t *testing.T) {
	t.Parallel()

	l, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}

	_, port, _ := net.SplitHostPort(l.Addr().String())

	if err := portFree(context.Background(), port); err == nil || !strings.Contains(err.Error(), "another program on this machine uses port") {
		t.Errorf("a port in use: %v", err)
	}

	l.Close()

	if err := portFree(context.Background(), port); err != nil {
		t.Errorf("a free port: %v", err)
	}
}

// Only a registry that the machines reach over plain HTTP gets that from Thyra, too.
func TestPlainHTTP(t *testing.T) {
	t.Parallel()

	w := testkit.NewWorkspace(t, t.TempDir(), "main")
	w.Context.Spec.Zot = &v1alpha1.ZotSpec{Upstreams: []string{"http://192.0.2.9:5000"}}

	for name, data := range map[string]string{
		"common/registries.yaml": "# ours\napiVersion: v1alpha1\nkind: HostnameConfig\n---\napiVersion: v1alpha1\nkind: RegistryMirrorConfig\nname: registry.lan:5000\nendpoints: [{url: 'http://registry.lan:5000/'}]\n",
		"worker/mirror.yaml":     "apiVersion: v1alpha1\nkind: RegistryMirrorConfig\nname: ghcr.io\nendpoints: [{url: 'http://cache.lan:5000/v2/ghcr.io'}]\n",
		"worker/broken.yaml":     ":\n  - ][",
	} {
		file := w.ClusterDir(name)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(file, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	for host, want := range map[string]bool{"registry.lan:5000": true, "192.0.2.9:5000": true, "ghcr.io": false, "cache.lan:5000": false, "192.0.2.5:5000": false} {
		if got := PlainHTTP(w, host); got != want {
			t.Errorf("%s: %t, want %t", host, got, want)
		}
	}
}
