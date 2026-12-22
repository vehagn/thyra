package main

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/vehagn/thyra/thyra/internal/testdocs"
	"github.com/vehagn/thyra/thyra/workspace"
	"github.com/vehagn/thyra/thyra/zot"
)

// Outside a cluster repository, every command that needs one says the same.
func TestOutsideARepository(t *testing.T) {
	t.Chdir(t.TempDir())
	captureUI(t)

	for _, k := range []string{"WORKSPACE", "REPO", "DIR", "PATH", "SECRETS", "URL", "ADMIN_TOKEN", "STATE_DIR"} {
		t.Setenv("THYRA_"+k, "")
	}

	for _, line := range []string{
		"plan", "sync", "status", "node list", "node remove node-1", "node reset node-1", "node add node-1", "node address node-1",
		"render node-1", "kubeconfig", "talosconfig", "machines", "etcd snapshot", "zot status", "talos installer", "talos extensions list",
	} {
		if err := dispatch(strings.Fields(line)); err == nil || !strings.HasPrefix(err.Error(), "this isn't a cluster repository") {
			t.Errorf("thyra %s: %v", line, err)
		}
	}
}

func TestUnknownCommand(t *testing.T) {
	for line, want := range map[string]string{
		"sycn":           "Did you mean thyra sync?",
		"node lits":      "Did you mean thyra node list?",
		"zot frobnicate": "thyra zot --help shows them all",
	} {
		if err := dispatch(strings.Fields(line)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("thyra %s: %v, want %q", line, err, want)
		}
	}
}

// A clone has the machines, and not their keys: new ones are never made without a yes.
func TestInitInAClone(t *testing.T) {
	isolateGit(t)
	captureUI(t)

	dir := t.TempDir()
	file := filepath.Join(dir, "machineconfig", "machines", "node-1.yaml")

	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}

	for f, text := range map[string]string{
		filepath.Join(dir, testdocs.ClusterPath): testdocs.Cluster("https://192.0.2.10:6443", "v1.14.7"),
		file:                                     testdocs.Machines(testdocs.Node1),
	} {
		if err := os.WriteFile(f, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := (gitRepo{dir: dir}).run("init", "-q", "-b", "main"); err != nil {
		t.Fatal(err)
	}

	bundle := filepath.Join(dir, workspace.DirName, workspace.SecretsBundle)

	if err := dispatch([]string{"init", dir, "--yes"}); err == nil || !strings.Contains(err.Error(), "git has node-1, though their keys aren't here") || fileExists(bundle) {
		t.Fatalf("--yes: %v", err)
	}

	p := &prompter{in: bufio.NewReader(strings.NewReader("\n")), out: io.Discard, tty: true}
	if err := keysElsewhere(p, gitRepo{dir: dir}, &bootstrapOptions{path: "machineconfig"}); err == nil {
		t.Fatal("Enter made new keys")
	}

	// Which thyra reset has moved aside on request.
	if err := workspace.WritePrivate(filepath.Join(dir, workspace.DirName+".reset-1", workspace.DirName, workspace.SecretsBundle), nil); err != nil {
		t.Fatal(err)
	}

	if err := keysElsewhere(p, gitRepo{dir: dir}, &bootstrapOptions{path: "machineconfig"}); err != nil {
		t.Fatal(err)
	}
}

// Before it asks anything, bootstrap knows if it can commit, and build the ISOs.
func TestCanBootstrap(t *testing.T) {
	isolateGit(t)

	dir, bin := t.TempDir(), t.TempDir()
	o := &bootstrapOptions{folder: dir, path: "machineconfig"}

	engine := func(script string) {
		t.Helper()

		if err := os.WriteFile(filepath.Join(bin, "podman"), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	t.Setenv("CONTAINER_CLI", filepath.Join(bin, "podman"))
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "user.useConfigOnly")
	t.Setenv("GIT_CONFIG_VALUE_0", "true")
	engine("exit 125")

	if err := canBootstrap(o); err == nil || !strings.Contains(err.Error(), "git doesn't know who you are") {
		t.Fatal(err)
	}

	t.Setenv("GIT_COMMITTER_NAME", "Someone")
	t.Setenv("GIT_COMMITTER_EMAIL", "someone@example.com")

	if err := canBootstrap(o); err == nil || !strings.Contains(err.Error(), "doesn't answer") {
		t.Fatal(err)
	}

	engine("exit 0")

	if err := canBootstrap(o); err != nil {
		t.Fatal(err)
	}
}

func TestUncommitted(t *testing.T) {
	l := newLab(t, false, 0)
	g := gitRepo{dir: l.dir}

	l.git("add", "-A")
	l.git("commit", "-qm", "start")

	if got := g.uncommitted("machineconfig"); len(got) > 0 {
		t.Fatalf("a clean checkout: %q", got)
	}

	l.edit("machineconfig/common/time.yaml", "apiVersion", "# later\napiVersion")
	l.write("machineconfig/common/new.yaml", "")
	l.write("README.md", "")

	if got, want := g.uncommitted("machineconfig"), []string{"machineconfig/common/time.yaml", "machineconfig/common/new.yaml"}; !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// The steps of a sync on a terminal, and why it waits.
func TestSyncProgress(t *testing.T) {
	saved := ui
	t.Cleanup(func() { ui = saved })

	var out bytes.Buffer
	ui = &terminal{out: &out, fd: -1}

	l := newRunningCluster(t, false, 1, 1)
	l.write("machineconfig/common/zz.yaml", "apiVersion: v1alpha1\nkind: SysctlConfig\nparams:\n  vm.swappiness: \"10\"\n")
	l.git("add", "-A")
	l.git("commit", "-qm", "less swapping")
	out.Reset()

	p := &syncProgress{}
	if _, err := syncHead(context.Background(), l.bootstrapper("thyra sync").opts, syncOptions{watch: p.watch}); err != nil {
		t.Fatal(err)
	}

	l.wantHolds("the progress", out.String(), "Checking the cluster before we change node-1\n", "✓ node-1 has its new config", "Checking the cluster after the change to node-1\n")

	if strings.Contains(out.String(), "%!") {
		t.Error(out.String())
	}
}

// A folder for zot on another host is never set up for this computer's address, and git leaves its
// logins and key alone.
func TestZotBundle(t *testing.T) {
	isolateGit(t)
	captureUI(t)
	t.Chdir(t.TempDir())

	if err := dispatch(strings.Fields("init --yes --name home --distribution talos --zot here")); err != nil {
		t.Fatal(err)
	}

	if err := cmdZotBundle([]string{"nas"}); err == nil || !strings.Contains(err.Error(), "we need the address") {
		t.Fatalf("for this computer's address: %v", err)
	}

	if err := cmdZotBundle([]string{"nas", "--address", "nas.example.com"}); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join("nas", zot.KeyFile)); err != nil {
		t.Fatal(err)
	}

	if out, _ := exec.Command("git", "status", "--short").Output(); strings.Contains(string(out), "nas/") {
		t.Errorf("git would commit it:\n%s", out)
	}
}
