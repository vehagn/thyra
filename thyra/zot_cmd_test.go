package main

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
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

// A default thyra offers is a port nothing here holds: the next one up when it is taken.
func TestFreePort(t *testing.T) {
	t.Parallel()

	l, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	_, port, _ := net.SplitHostPort(l.Addr().String())

	got := freePort(port)
	if got == port || portTaken(got) {
		t.Errorf("freePort(%s) = %s, which is taken", port, got)
	}

	if got := freePort("x"); got != "x" {
		t.Errorf("not a port: %s", got)
	}
}

// This machine's addresses leave out loopback, and the guess for Thyra's URL is one of
// them (or the route's, without any).
func TestLocalAddresses(t *testing.T) {
	t.Parallel()

	addrs := localAddresses()
	for _, a := range addrs {
		if strings.HasPrefix(a.ip, "127.") {
			t.Errorf("loopback listed: %+v", a)
		}
	}

	if got := localAddress(); net.ParseIP(got) == nil {
		t.Errorf("localAddress() = %q", got)
	}
}

// Only a registry that the machines reach over plain HTTP gets that from Thyra, too.
func TestPlainHTTP(t *testing.T) {
	t.Parallel()

	w := newTestWorkspace(t, t.TempDir(), "main")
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
		if got := plainHTTP(w, host); got != want {
			t.Errorf("%s: %t, want %t", host, got, want)
		}
	}
}
