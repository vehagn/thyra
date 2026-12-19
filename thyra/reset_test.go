package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
)

func TestIgnoreResets(t *testing.T) {
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, ".gitignore"), []byte("/.thyra/"), 0o644)

	for range 2 {
		if err := ignoreResets(root); err != nil {
			t.Fatal(err)
		}
	}

	data, _ := os.ReadFile(filepath.Join(root, ".gitignore"))
	if got := strings.Count(string(data), "/.thyra.reset-*/"); got != 1 || !strings.HasPrefix(string(data), "/.thyra/\n") {
		t.Fatalf(".gitignore:\n%s", data)
	}
}

func TestForgetPath(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	for _, k := range []v1alpha1.KnownCluster{{Name: "a", Path: "/r/a"}, {Name: "b", Path: "/r/b"}} {
		if err := rememberCluster(k.Name, k.Path); err != nil {
			t.Fatal(err)
		}
	}

	if err := forgetPath("/r/b"); err != nil {
		t.Fatal(err)
	}

	c, err := loadUserConfig()
	if err != nil {
		t.Fatal(err)
	}

	if len(c.Spec.Clusters) != 1 || c.Spec.Clusters[0].Name != "a" || c.Spec.CurrentCluster != "" {
		t.Fatalf("after forgetting b: %+v", c.Spec)
	}
}
