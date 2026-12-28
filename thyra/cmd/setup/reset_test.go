package setup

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
	"github.com/vehagn/thyra/thyra/internal/clusterdir"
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

			if !workspace.Exists(filepath.Join(w.Root, ".git", "HEAD")) {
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
			doc := v1alpha1.NewMachine("node-1", v1alpha1.MachineSpec{Role: render.RoleControlPlane, UUID: "03000200-0400-0500-0006-000700080001", Address: "192.0.2.11"})

			data, err := yamldoc.Marshal(doc)
			if err == nil {
				err = os.WriteFile(w.ClusterDir(render.MachinesFolder, "node-1.yaml"), data, 0o644)
			}

			if err == nil {
				err = clusterdir.SetEndpoint(w.ClusterDir(render.ClusterFile), "https://192.0.2.11:6443")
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
		o := &Options{Path: workspace.DefaultPath, set: map[string]bool{}}

		err := keepOrRestart(p, git.Repo{Dir: w.Root}, o)
		if (err != nil) != (c.cluster == fails) {
			t.Errorf("%q: %v", c.answers, err)
		}

		if got := workspace.Exists(w.ClusterDir(render.ClusterFile)); got != (c.cluster != goes) {
			t.Errorf("%q: cluster.yaml there: %v", c.answers, got)
		}

		if got := w.Has(workspace.SecretsBundle); got != (c.secrets != goes) {
			t.Errorf("%q: the Talos secrets there: %v", c.answers, got)
		}

		// It starts over in the folder it was in.
		if c.cluster == goes && o.Path != "talos" {
			t.Errorf("%q: the new one goes to %s", c.answers, o.Path)
		}

		if left, _ := io.ReadAll(p.In); len(left) > 0 {
			t.Errorf("%q: not asked for %q", c.answers, left)
		}
	}
}
