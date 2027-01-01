package setup

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/cmd/registry"
	"github.com/vehagn/thyra/thyra/git"
	"github.com/vehagn/thyra/thyra/internal/clusterdir"
	"github.com/vehagn/thyra/thyra/internal/testdocs"
	"github.com/vehagn/thyra/thyra/internal/testkit"
	"github.com/vehagn/thyra/thyra/modules"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// A clone has the machines, and not their keys: new ones are never made without a yes.
func TestInitInAClone(t *testing.T) {
	testkit.CaptureUI(t)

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

	if _, err := (git.Repo{Dir: dir}).Run("init", "-q", "-b", "main"); err != nil {
		t.Fatal(err)
	}

	bundle := filepath.Join(dir, workspace.DirName, workspace.SecretsBundle)

	if err := testkit.Run(CmdInit, dir, "--yes"); err == nil || !strings.Contains(err.Error(), "the repository has node-1, but the keys aren't here") || workspace.Exists(bundle) {
		t.Fatalf("--yes: %v", err)
	}

	p := &ui.Prompter{In: bufio.NewReader(strings.NewReader("\n")), Out: io.Discard, TTY: true}
	if err := keysElsewhere(p, git.Repo{Dir: dir}, &Options{Path: "machineconfig"}); err == nil {
		t.Fatal("Enter made new keys")
	}

	// Which thyra reset has moved aside on request.
	if err := workspace.WritePrivate(filepath.Join(dir, workspace.DirName+".reset-1", workspace.DirName, workspace.SecretsBundle), nil); err != nil {
		t.Fatal(err)
	}

	if err := keysElsewhere(p, git.Repo{Dir: dir}, &Options{Path: "machineconfig"}); err != nil {
		t.Fatal(err)
	}
}

func TestZotAddress(t *testing.T) {
	t.Parallel()

	w := &workspace.Workspace{Context: &v1alpha1.Context{}}

	if got := zotAddress(w, &Options{}); got != "" {
		t.Errorf("no cache: %q", got)
	}

	if got := zotAddress(w, &Options{zot: "nas.example.com"}); got != "nas.example.com:5443" {
		t.Errorf("--zot host: %q", got)
	}

	w.Context.Spec.Zot = &v1alpha1.ZotSpec{Address: "10.0.0.2:5443"}

	if got := zotAddress(w, &Options{}); got != "10.0.0.2:5443" {
		t.Errorf("the workspace's: %q", got)
	}

	if !registry.InZot(w, "10.0.0.2:5443/talos/installer") || registry.InZot(w, "ghcr.io/you/talos-installer") {
		t.Error("inZot")
	}

	if registry.Options(w, "ghcr.io/you/talos-installer") != nil {
		t.Error("another registry keeps docker's logins")
	}
}

// With --advanced the install disk is picked from each machine's own, unless you write a
// selector.
func TestAskInstallDisk(t *testing.T) {
	t.Parallel()

	const small = `disk.transport == "nvme" && disk.size < 300u * GB`

	for answers, want := range map[string]string{
		"\n":                              scaffold.DefaultInstallDisk,
		"pick\n":                          scaffold.DefaultInstallDisk,
		"2\ndisk.colour\n" + small + "\n": small,
	} {
		o := Options{Advanced: true, installDisk: scaffold.DefaultInstallDisk,
			given: map[string]bool{"control-plane-workloads": true}}
		p := &ui.Prompter{In: bufio.NewReader(strings.NewReader(answers)), Out: io.Discard, TTY: true}

		a := &asker{p: p, w: &workspace.Workspace{Root: t.TempDir()}, o: &o, c: &modules.Cluster{}}

		if err := a.machines(); err != nil || o.installDisk != want {
			t.Errorf("%q: %s, %v; want %s", answers, o.installDisk, err, want)
		}
	}
}

// thyra init --advanced only asks if you want these, and leaves a file for bootstrap to fill in.
func TestAskForLater(t *testing.T) {
	t.Parallel()

	for _, c := range []struct{ answers, file, about, not string }{
		{"y\nn\n", clusterdir.NetworksFile, "the networks", clusterdir.VolumesFile},
		{"n\ny\n", clusterdir.VolumesFile, "the partitions", clusterdir.NetworksFile},
	} {
		w := testkit.NewWorkspace(t, t.TempDir(), "main")
		if err := os.MkdirAll(w.ClusterDir("common"), 0o755); err != nil {
			t.Fatal(err)
		}

		p := &ui.Prompter{In: bufio.NewReader(strings.NewReader(c.answers)), Out: io.Discard, TTY: true}
		if err := askForLater(p, w, &Options{Advanced: true}); err != nil {
			t.Fatal(err)
		}

		want := "# thyra bootstrap asks about " + c.about + " once the first machine has booted, and writes them here.\n"
		if data, err := os.ReadFile(w.ClusterDir(c.file)); err != nil || string(data) != want || clusterdir.Settled(w, c.file) {
			t.Errorf("%s is settled: %t, %v\n%s", c.file, clusterdir.Settled(w, c.file), err, data)
		}

		if workspace.Exists(w.ClusterDir(c.not)) {
			t.Errorf("there's a %s", c.not)
		}
	}
}
