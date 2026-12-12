package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
)

// userConfigHome points thyra's user config at a fresh folder for one test.
func userConfigHome(t *testing.T) string {
	t.Helper()

	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)

	return filepath.Join(home, "thyra")
}

func TestUserConfigMissingIsEmpty(t *testing.T) {
	userConfigHome(t)

	c, err := loadUserConfig()
	if err != nil {
		t.Fatal(err)
	}

	if c.Kind != v1alpha1.KindUserConfig || len(c.Spec.Clusters) != 0 || c.Spec.CurrentCluster != "" {
		t.Fatalf("want an empty UserConfig, got %+v", c)
	}
}

func TestUserConfigDefaultsRoundTrip(t *testing.T) {
	dir := userConfigHome(t)

	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	cfg := `apiVersion: thyroros.dev/v1alpha1
kind: UserConfig
metadata:
  name: user
spec:
  defaults:
    arch: arm64
    secureBoot: true
`
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}

	o := &bootstrapOptions{arch: "amd64", set: map[string]bool{}}
	if err := applyUserDefaults(o); err != nil {
		t.Fatal(err)
	}

	if o.arch != "arm64" || !o.secureBoot {
		t.Fatalf("defaults not applied: arch %q secureBoot %v", o.arch, o.secureBoot)
	}

	// A flag given wins over the default.
	o = &bootstrapOptions{arch: "amd64", set: map[string]bool{"arch": true}}
	if err := applyUserDefaults(o); err != nil {
		t.Fatal(err)
	}

	if o.arch != "amd64" {
		t.Fatalf("flag lost to the default: arch %q", o.arch)
	}

	// Saving keeps the defaults and makes the file private.
	if err := rememberCluster("one", t.TempDir()); err != nil {
		t.Fatal(err)
	}

	c, err := loadUserConfig()
	if err != nil {
		t.Fatal(err)
	}

	if c.Spec.Defaults.Arch != "arm64" {
		t.Fatalf("defaults lost on save: %+v", c.Spec.Defaults)
	}

	st, err := os.Stat(filepath.Join(dir, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	if st.Mode().Perm() != 0o600 {
		t.Fatalf("config.yaml is %v, want 0600", st.Mode().Perm())
	}
}

func TestRememberCluster(t *testing.T) {
	userConfigHome(t)

	a, b := t.TempDir(), t.TempDir()

	for _, step := range []struct{ name, path string }{{"a", a}, {"b", b}, {"a", a}, {"renamed", b}} {
		if err := rememberCluster(step.name, step.path); err != nil {
			t.Fatal(err)
		}
	}

	c, err := loadUserConfig()
	if err != nil {
		t.Fatal(err)
	}

	if len(c.Spec.Clusters) != 2 {
		t.Fatalf("want 2 clusters, got %+v", c.Spec.Clusters)
	}

	if c.Spec.CurrentCluster != "renamed" {
		t.Fatalf("current is %q, want renamed", c.Spec.CurrentCluster)
	}

	if p, ok := clusterPath(c, "renamed"); !ok || p != b {
		t.Fatalf("renamed is at %q, want %q", p, b)
	}
}

func TestRegistryAuthRepoWinsOverUser(t *testing.T) {
	userConfigHome(t)

	repo := filepath.Join(t.TempDir(), "registry-auth.yaml")

	for _, l := range []struct{ file, host, user string }{
		{repo, "zot.example:5000", "repo"},
		{userRegistryAuth(), "zot.example:5000", "user"},
		{userRegistryAuth(), "ghcr.io", "shared"},
	} {
		if err := saveRegistryLogin(l.file, l.host, l.user, "pw"); err != nil {
			t.Fatal(err)
		}
	}

	data, err := registryAuthDocs(repo)
	if err != nil {
		t.Fatal(err)
	}

	got := string(data)
	if !strings.Contains(got, "username: repo") || strings.Contains(got, "username: user") {
		t.Fatalf("the repository's login should win for zot.example:5000:\n%s", got)
	}

	if !strings.Contains(got, "name: ghcr.io") {
		t.Fatalf("the shared ghcr.io login is missing:\n%s", got)
	}
}
