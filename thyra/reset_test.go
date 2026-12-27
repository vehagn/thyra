package main

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/git"
	"github.com/vehagn/thyra/thyra/internal/yamldoc"
	"github.com/vehagn/thyra/thyra/modules/cilium"
	"github.com/vehagn/thyra/thyra/modules/flux"
	"github.com/vehagn/thyra/thyra/modules/tuppr"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

func TestIgnoreResets(t *testing.T) {
	t.Parallel()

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

// setUp is a repository after thyra init, with Flux and tuppr, a machine, and files of your
// own in the folder Flux syncs.
func setUp(t *testing.T, folder string) *workspace.Workspace {
	t.Helper()

	dir := t.TempDir()
	if _, err := (git.Repo{Dir: dir}).Run("init", "-q", "-b", "main"); err != nil {
		t.Fatal(err)
	}

	if _, err := scaffold.Write(dir, scaffold.Values{
		Name: "home", TalosVersion: "v1.15.0", KubernetesVersion: "v1.35.2", Arch: "amd64", EnrolmentURL: "https://192.0.2.5:8443",
		TalosPath: folder, FluxPath: "clusters/home",
	}, cilium.New().Part(), flux.New().Part(), tuppr.New("").Part()); err != nil {
		t.Fatal(err)
	}

	w, err := workspace.Create(dir, v1alpha1.NewContext("local", v1alpha1.ContextSpec{
		Repository: v1alpha1.RepositorySpec{Branch: "main", Path: folder}, Thyra: v1alpha1.ThyraSpec{URL: "https://192.0.2.5:8443"},
	}))
	if err != nil {
		t.Fatal(err)
	}

	for _, f := range []string{
		".thyra/cluster-secrets.yaml", ".thyra/ca/ca.key", ".thyra/nodes/node-1.token", ".thyra/secureboot/uki-signing.key",
		".thyra/zot/config.json", ".thyra/iso/node-1.iso", ".thyra/state/state.json", ".thyra/waiting/node-2/machine.yaml", ".thyra/kubeconfig",
		"clusters/home/apps.yaml", "README.md",
	} {
		if err := workspace.WritePrivate(filepath.Join(dir, f), []byte("old\n")); err != nil {
			t.Fatal(err)
		}
	}

	return w
}

// there are the files below a repository's root, but for git's own and .gitignore.
func there(t *testing.T, root string) []string {
	t.Helper()

	var out []string

	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() && d.Name() == ".git":
			return filepath.SkipDir
		case !d.IsDir() && d.Name() != ".gitignore":
			rel, _ := filepath.Rel(root, p)
			out = append(out, rel)
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	return out
}

// Starting over moves what init and bootstrap made aside, and nothing else: your own files
// stay where they are, and so do the keys unless you want new ones. A cluster's folder that
// is the repository itself is no exception.
func TestRestart(t *testing.T) {
	t.Parallel()

	yours := []string{"README.md", "clusters/home/apps.yaml"}
	keys := []string{
		".thyra/ca/ca.key", ".thyra/cluster-secrets.yaml", ".thyra/iso/node-1.iso", ".thyra/nodes/node-1.token",
		".thyra/secureboot/uki-signing.key", ".thyra/zot/config.json",
	}

	for _, folder := range []string{"machineconfig", "."} {
		for _, keep := range []bool{true, false} {
			w := setUp(t, folder)
			before := there(t, w.Root)

			if err := (restart{documents: true, keepKeys: &keep}).run(&ui.Prompter{Yes: true}, w); err != nil {
				t.Fatal(err)
			}

			aside, _ := filepath.Glob(filepath.Join(w.Root, ".thyra.reset-*"))
			if len(aside) != 1 {
				t.Fatalf("moved to %v", aside)
			}

			if !fileExists(filepath.Join(w.Root, ".git", "HEAD")) {
				t.Fatalf("%s: the repository is gone", folder)
			}

			moved := there(t, aside[0])
			if err := os.RemoveAll(aside[0]); err != nil {
				t.Fatal(err)
			}

			want := slices.Clone(yours)
			if keep {
				want = append(slices.Clone(keys), yours...)
			}

			slices.Sort(want)

			left := there(t, w.Root)
			if slices.Sort(left); !slices.Equal(left, want) {
				t.Errorf("%s, keep the keys %v: left %v, want %v", folder, keep, left, want)
			}

			// Each file is in one of the two, where it was.
			all := append(moved, left...)
			slices.Sort(all)

			if slices.Sort(before); !slices.Equal(all, before) {
				t.Errorf("%s, keep the keys %v: %v and %v, want together %v", folder, keep, moved, left, before)
			}
		}
	}
}

// What init asks where a cluster is set up already: Enter keeps it. Starting over keeps the
// keys unless you say no, and asks once more where a machine may still run the cluster.
func TestKeepOrRestart(t *testing.T) {
	t.Parallel()

	const (
		stays, goes, fails = "stays", "goes", "fails"
	)

	for _, c := range []struct {
		answers          string
		machine, broken  bool
		cluster, secrets string
	}{
		{answers: "\n", cluster: stays, secrets: stays},
		{answers: "keep\n", machine: true, cluster: stays, secrets: stays},
		{answers: "2\n\n", cluster: goes, secrets: stays},
		{answers: "restart\nn\n", cluster: goes, secrets: goes},
		{answers: "2\n\n\n", machine: true, cluster: fails, secrets: stays},
		{answers: "2\nn\ny\n", machine: true, cluster: goes, secrets: goes},
		{answers: "\n", broken: true, cluster: fails, secrets: stays},
		{answers: "2\n\n", broken: true, cluster: goes, secrets: stays},
	} {
		w := setUp(t, "talos")

		if c.machine {
			doc := v1alpha1.NewMachine("node-1", v1alpha1.MachineSpec{Role: render.RoleControlPlane, UUID: uuid1, Address: "192.0.2.11"})

			data, err := yamldoc.Marshal(doc)
			if err == nil {
				err = os.WriteFile(w.ClusterDir(render.MachinesFolder, "node-1.yaml"), data, 0o644)
			}

			if err == nil {
				err = setEndpoint(w.ClusterDir(render.ClusterFile), "https://192.0.2.11:6443")
			}

			if err != nil {
				t.Fatal(err)
			}
		}

		if c.broken {
			if err := os.WriteFile(w.ClusterDir(render.ClusterFile), []byte("kind: Cluster\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		p := &ui.Prompter{In: bufio.NewReader(strings.NewReader(c.answers)), Out: io.Discard, TTY: true}
		o := &bootstrapOptions{path: workspace.DefaultPath, set: map[string]bool{}}

		err := keepOrRestart(p, git.Repo{Dir: w.Root}, o)
		if (err != nil) != (c.cluster == fails) {
			t.Errorf("%q: %v", c.answers, err)
		}

		if got := fileExists(w.ClusterDir(render.ClusterFile)); got != (c.cluster != goes) {
			t.Errorf("%q: cluster.yaml there: %v", c.answers, got)
		}

		if got := w.Has(workspace.SecretsBundle); got != (c.secrets != goes) {
			t.Errorf("%q: the Talos secrets there: %v", c.answers, got)
		}

		// It starts over in the folder it was in.
		if c.cluster == goes && o.path != "talos" {
			t.Errorf("%q: the new one goes to %s", c.answers, o.path)
		}

		if left, _ := io.ReadAll(p.In); len(left) > 0 {
			t.Errorf("%q: not asked for %q", c.answers, left)
		}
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

		o, _, err := initOptions(append(args, dir)...)
		if err != nil {
			t.Fatal(err)
		}

		p := &ui.Prompter{Yes: o.yes, In: bufio.NewReader(strings.NewReader(answers)), Out: io.Discard, TTY: true}

		w, written, err := initWorkspace(p, o)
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

	// Start over with the same keys; the name, Talos, DHCP, Thyra's address, Flannel, no
	// Secure Boot, no zot, no Flux, no tuppr, and yes to all of it. A post-quantum Talos API isn't asked about: the Talos
	// secrets that stay have settled that.
	w, _ = run("2\n\nnew\ntalos\n\nhttps://192.0.2.6:8443\nflannel\n\n\n\n\n\n")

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

	b := &bootstrapper{cmd: "thyra bootstrap", o: &bootstrapOptions{}, p: &ui.Prompter{Yes: true}, w: w, g: g}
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
