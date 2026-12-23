package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vehagn/thyra/thyra/internal/testdocs"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/workspace"
)

// What holds the cluster's secrets stays out of git: rendered configs (the private keys)
// and etcd snapshots (every Kubernetes Secret) go to .thyra/, and a folder of your own
// that git doesn't ignore gets a warning.
func TestSecretsStayOutOfGit(t *testing.T) {
	bundle, err := render.ThrowawaySecrets("v1.14.7")
	if err != nil {
		t.Fatal(err)
	}

	w := clusterRepo(t, bundle, "https://192.0.2.10:6443")
	g := gitRepo{dir: w.Root}

	if _, err := g.run("init", "-q", "-b", "main"); err != nil {
		t.Fatal(err)
	}

	if err := workspace.WritePrivate(filepath.Join(w.Root, testdocs.MachinesPath), []byte(testdocs.Machines(testdocs.Node1))); err != nil {
		t.Fatal(err)
	}

	untracked := func() string {
		t.Helper()

		out, err := g.run("status", "--porcelain", "--untracked-files=all")
		if err != nil {
			t.Fatal(err)
		}

		return out
	}

	before, said := untracked(), captureUI(t)

	if err := dispatch([]string{"render", "node-1"}); err != nil {
		t.Fatal(err)
	}

	config, err := os.ReadFile(w.File(workspace.RenderDir, "node-1.yaml"))
	if err != nil || !strings.Contains(string(config), "key: ") {
		t.Fatalf("no config with keys in .thyra/%s: %v", workspace.RenderDir, err)
	}

	snapshot, err := snapshotFile("test", time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}

	if want := w.File(workspace.SnapshotsDir, "etcd-test-20260102T030405Z.snapshot"); snapshot != want {
		t.Errorf("the snapshot goes to %s, want %s", snapshot, want)
	}

	if err := os.WriteFile(snapshot, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if after := untracked(); after != before {
		t.Errorf("git would commit what was written:\n%s", after)
	}

	if said.Len() > 0 {
		t.Errorf("warned about .thyra: %s", said)
	}

	// Asked for, a folder in the checkout is used, with a word on what is in it.
	if err := dispatch([]string{"render", "node-1", "--out", "build"}); err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(said.String(), "build/node-1.yaml contains the cluster's private keys, and git doesn't ignore it") {
		t.Errorf("no warning about build/: %q", said)
	}

	// Throwaway secrets are nobody's.
	said.Reset()

	if err := dispatch([]string{"render", "node-1", "--throwaway-secrets", "--out", "build"}); err != nil {
		t.Fatal(err)
	}

	if said.Len() > 0 {
		t.Errorf("warned about throwaway secrets: %s", said)
	}
}
