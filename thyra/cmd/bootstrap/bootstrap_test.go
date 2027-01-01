package bootstrap

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	flag "github.com/spf13/pflag"

	"github.com/vehagn/thyra/thyra/cmd/setup"
	"github.com/vehagn/thyra/thyra/git"
	"github.com/vehagn/thyra/thyra/internal/testkit"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// etcd is only restored with the keys that it was made with.
func TestRestoreEtcdNeedsKeys(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	snapshot := filepath.Join(dir, "etcd.snapshot")
	if err := canRestore(&options{Options: setup.Options{Folder: dir}, RestoreEtcd: snapshot}); err == nil || !strings.Contains(err.Error(), "couldn't find the snapshot") {
		t.Errorf("no snapshot: %v", err)
	}

	if err := os.WriteFile(snapshot, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := canRestore(&options{Options: setup.Options{Folder: dir}, RestoreEtcd: snapshot}); err == nil || !strings.Contains(err.Error(), "thyra restore") {
		t.Errorf("no keys: %v", err)
	}
}

// thyra init where a cluster is set up already, and you start over: every question again,
// also for what .thyra/ holds beside the keys, but with the same keys. The next commit then
// takes out what the new cluster hasn't got.
func TestInitStartsOver(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	run := func(answers string, args ...string) (*workspace.Workspace, []string) {
		t.Helper()

		o, fs := &setup.Options{}, flag.NewFlagSet("init", flag.ContinueOnError)
		setup.Flags(fs, o)

		if err := fs.Parse(append(args, dir)); err != nil {
			t.Fatal(err)
		}

		if err := o.Settle(fs, fs.Args()); err != nil {
			t.Fatal(err)
		}

		p := &ui.Prompter{Yes: o.Yes, In: bufio.NewReader(strings.NewReader(answers)), Out: io.Discard, TTY: true}

		w, written, err := setup.InitWorkspace(p, o)
		if err != nil {
			t.Fatal(err)
		}

		if left, _ := io.ReadAll(p.In); len(left) > 0 {
			t.Errorf("not asked for %q", left)
		}

		return w, written
	}

	w, _ := run("", "--yes", "--distribution", "talos", "--name", "old", "--thyra-url", "https://192.0.2.5:8443", "--tuppr=false")
	g := git.Repo{Dir: dir}

	secrets, err := os.ReadFile(w.File(workspace.SecretsBundle))
	if err != nil {
		t.Fatal(err)
	}

	for _, args := range [][]string{{"config", "user.name", "Dev"}, {"config", "user.email", "dev@example.com"}, {"add", "-A"}, {"commit", "-qm", "old"}} {
		if _, err := g.Run(args...); err != nil {
			t.Fatal(err)
		}
	}

	// Keep it: nothing is asked and nothing written.
	if _, written := run("\n"); len(written) > 0 {
		t.Errorf("kept, and wrote %v", written)
	}

	// Start over with the same keys; nothing advanced, the name, the same folder, Talos, DHCP, Thyra's
	// address, Flannel, no Secure Boot, no zot, no Flux, no tuppr, and yes to all of it. A post-quantum Talos API isn't asked about: the Talos
	// secrets that stay have settled that.
	w, _ = run("2\n\n\nnew\n\ntalos\n\nhttps://192.0.2.6:8443\nflannel\n\n\n\n\n\n")

	if got := w.Context.Spec.Thyra.URL; got != "https://192.0.2.6:8443" {
		t.Errorf("Thyra is at %s", got)
	}

	inv, err := render.LoadInventory(w.ClusterDir())
	if err != nil || inv.Cluster.Name != "new" {
		t.Errorf("the cluster is %v, %v", inv, err)
	}

	if now, err := os.ReadFile(w.File(workspace.SecretsBundle)); err != nil || string(now) != string(secrets) {
		t.Errorf("the Talos secrets changed: %v", err)
	}

	b := &bootstrapper{cmd: "thyra bootstrap", o: &options{}, p: &ui.Prompter{Yes: true}, w: w, g: g}
	if err := b.commitAndPush("cluster new"); err != nil {
		t.Fatal(err)
	}

	if left, err := g.Run("status", "--porcelain"); err != nil || left != "" {
		t.Errorf("not committed: %v\n%s", err, left)
	}

	if files, _ := g.Run("ls-files", "bootstrap"); files != "" {
		t.Errorf("Cilium's install is still in git: %s", files)
	}
}

// Before it asks anything, bootstrap knows if it can commit, and build the ISOs.
func TestCanBootstrap(t *testing.T) {

	dir, bin := t.TempDir(), t.TempDir()
	o := &options{Options: setup.Options{Folder: dir, Path: "machineconfig"}}

	engine := func(script string) {
		t.Helper()

		testkit.WriteScript(t, filepath.Join(bin, "podman"), script)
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
