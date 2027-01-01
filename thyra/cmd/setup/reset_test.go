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
	"github.com/vehagn/thyra/thyra/internal/testkit"
	"github.com/vehagn/thyra/thyra/internal/yamldoc"
	"github.com/vehagn/thyra/thyra/keys"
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
// stay where they are, and so do the keys, or only those for Secure Boot, unless you want new
// ones. A cluster's folder that is the repository itself is no exception.
func TestRestart(t *testing.T) {
	t.Parallel()

	yours := []string{"README.md", "clusters/home/apps.yaml"}
	keys := []string{
		".thyra/ca/ca.key", ".thyra/cluster-secrets.yaml", ".thyra/iso/node-1.iso", ".thyra/nodes/node-1.token",
		".thyra/secureboot/uki-signing.key", ".thyra/zot/config.json",
	}

	for _, folder := range []string{"machineconfig", "."} {
		for _, keep := range []string{keepAll, keepSecureBoot, keepNone} {
			w := setUp(t, folder)
			before := there(t, w.Root)

			if err := (restart{documents: true, keepKeys: keep}).run(&ui.Prompter{Yes: true}, w); err != nil {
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
			switch keep {
			case keepAll:
				want = append(want, keys...)
			case keepSecureBoot:
				want = append(want, ".thyra/secureboot/uki-signing.key")
			}

			slices.Sort(want)

			left := there(t, w.Root)
			if slices.Sort(left); !slices.Equal(left, want) {
				t.Errorf("%s, keep %s: left %v, want %v", folder, keep, left, want)
			}

			// Each file is in one of the two, where it was.
			all := append(moved, left...)
			slices.Sort(all)

			if slices.Sort(before); !slices.Equal(all, before) {
				t.Errorf("%s, keep %s: %v and %v, want together %v", folder, keep, moved, left, before)
			}
		}
	}
}

// A list of what Flux applies stays if you've added something of your own to it, without the files that
// are moved. Those from before there was a flux-ks.yaml are moved as well.
func TestRestartKeepsYourList(t *testing.T) {
	t.Parallel()

	w := setUp(t, "machineconfig")
	list := filepath.Join(w.Root, "clusters/home/kustomization.yaml")

	if _, err := scaffold.AddResources(w.Root, "clusters/home", "clusters/home/apps.yaml", "clusters/home/tuppr.yaml"); err != nil {
		t.Fatal(err)
	}

	if err := workspace.WritePrivate(filepath.Join(w.Root, "clusters/home/tuppr.yaml"), []byte("old\n")); err != nil {
		t.Fatal(err)
	}

	if err := (restart{documents: true, keepKeys: keepAll}).run(&ui.Prompter{Yes: true}, w); err != nil {
		t.Fatal(err)
	}

	if got := readFile(t, list); !strings.HasSuffix(got, "\nresources:\n  - apps.yaml\n") {
		t.Errorf("the list:\n%s", got)
	}

	if workspace.Exists(filepath.Join(w.Root, "clusters/home/tuppr.yaml")) || !workspace.Exists(filepath.Join(w.Root, "clusters/home/apps.yaml")) {
		t.Errorf("left %v", there(t, w.Root))
	}
}

// What init asks where a cluster is set up already: Enter keeps it. Starting over keeps the
// keys unless you pick something else, and asks once more where a machine may still run the cluster.
func TestKeepOrRestart(t *testing.T) {
	t.Parallel()

	const (
		stays, goes, fails = "stays", "goes", "fails"
	)

	for _, c := range []struct {
		answers                      string
		machine, broken              bool
		cluster, secrets, secureBoot string
	}{
		{answers: "\n", cluster: stays, secrets: stays},
		{answers: "keep\n", machine: true, cluster: stays, secrets: stays},
		{answers: "2\n\n", cluster: goes, secrets: stays},
		{answers: "restart\n3\n", cluster: goes, secrets: goes, secureBoot: goes},
		{answers: "2\n\n\n", machine: true, cluster: fails, secrets: stays},
		{answers: "2\nnone\ny\n", machine: true, cluster: goes, secrets: goes, secureBoot: goes},
		{answers: "2\nsecure-boot\n", cluster: goes, secrets: goes},
		{answers: "2\n2\ny\n", machine: true, cluster: goes, secrets: goes},
		{answers: "2\n2\n\n", machine: true, cluster: fails, secrets: stays},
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

		if got := w.Has(workspace.SecureBootDir); got != (c.secureBoot != goes) {
			t.Errorf("%q: the Secure Boot keys there: %v", c.answers, got)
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

// Only the Secure Boot keys are kept, and the next cluster is set up with them: nothing new to
// enrol on the machines, and everything else is new.
func TestResetKeepsSecureBoot(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	initialise := func(args ...string) *workspace.Workspace {
		t.Helper()

		o, _, err := initOptions(append(args, "--yes", "--name", "home", "--secure-boot", "--thyra-url", "https://192.0.2.5:8443", dir)...)
		if err != nil {
			t.Fatal(err)
		}

		w, _, err := InitWorkspace(&ui.Prompter{Yes: true}, o)
		if err != nil {
			t.Fatal(err)
		}

		return w
	}

	w := initialise()
	secureBoot, secrets, ca := there(t, w.File(workspace.SecureBootDir)), readFile(t, w.File(workspace.SecretsBundle)), readFile(t, w.File(workspace.CADir, keys.CACert))

	before := map[string]string{}
	for _, f := range secureBoot {
		before[f] = readFile(t, w.File(workspace.SecureBootDir, f))
	}

	if err := (restart{documents: true, keepKeys: keepSecureBoot}).run(&ui.Prompter{Yes: true}, w); err != nil {
		t.Fatal(err)
	}

	w = initialise()

	for f, data := range before {
		if readFile(t, w.File(workspace.SecureBootDir, f)) != data {
			t.Errorf("%s isn't the one from before", f)
		}
	}

	if len(before) == 0 || readFile(t, w.File(workspace.SecretsBundle)) == secrets || readFile(t, w.File(workspace.CADir, keys.CACert)) == ca {
		t.Errorf("kept %v, and the cluster's keys or the CA are still the old ones", secureBoot)
	}

	// With those gone, there is nothing it could keep, and it says so before it moves anything.
	if err := os.RemoveAll(w.File(workspace.SecureBootDir)); err != nil {
		t.Fatal(err)
	}

	if err := (restart{documents: true, keepKeys: keepSecureBoot}).run(&ui.Prompter{Yes: true}, w); err == nil || !w.Has(workspace.SecretsBundle) {
		t.Errorf("without Secure Boot keys: %v", err)
	}
}

func TestParseKeepKeys(t *testing.T) {
	t.Parallel()

	for in, want := range map[string]string{
		"all": keepAll, "secure-boot": keepSecureBoot, "none": keepNone, "true": keepAll, "false": keepNone, "": "", "secureboot": "",
	} {
		if got, err := parseKeepKeys(in); got != want || (err != nil) != (want == "") {
			t.Errorf("%q: %q, %v", in, got, err)
		}
	}
}

// Starting over stops the zot that runs with this checkout's .thyra/, whatever it's called. One from
// another folder in its place only goes if you say so, or if that folder is gone.
func TestStopZot(t *testing.T) {
	testkit.CaptureUI(t)

	root, elsewhere := t.TempDir(), t.TempDir()
	w := testkit.NewWorkspace(t, root, "main")
	w.Context.Spec.Zot = &v1alpha1.ZotSpec{Address: "localhost:5443"}

	for _, dir := range []string{w.File(workspace.ZotDir), elsewhere} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	bin := t.TempDir()
	removed := filepath.Join(bin, "removed")
	testkit.WriteScript(t, filepath.Join(bin, "docker"), `case "$1" in
ps) echo thyra-zot-home ;;
container) cat `+filepath.Join(bin, "inspect.json")+` ;;
rm) echo "$3" >> `+removed+` ;;
esac`)
	t.Setenv("CONTAINER_CLI", filepath.Join(bin, "docker"))

	for _, tc := range []struct {
		name, dir, port, answers string
		yes, want                bool
	}{
		{name: "its own", dir: w.File(workspace.ZotDir), port: "5443", want: true},
		{name: "another folder's, Enter", dir: elsewhere, port: "5443", answers: "\n"},
		{name: "another folder's, yes", dir: elsewhere, port: "5443", answers: "y\n", want: true},
		{name: "another folder's, --yes", dir: elsewhere, port: "5443", yes: true},
		{name: "a folder that is gone", dir: filepath.Join(elsewhere, "gone"), port: "5443", answers: "\n", want: true},
		{name: "another port", dir: elsewhere, port: "5444"},
	} {
		_ = os.Remove(removed)

		inspect := `[{"Name": "/thyra-zot-home", "HostConfig": {"Binds": ["` + tc.dir + `:/etc/zot:ro", "` + tc.dir + `/data:/var/lib/registry"],
			"PortBindings": {"` + tc.port + `/tcp": [{"HostIp": "", "HostPort": "` + tc.port + `"}]}}}]`
		if err := os.WriteFile(filepath.Join(bin, "inspect.json"), []byte(inspect), 0o644); err != nil {
			t.Fatal(err)
		}

		p := &ui.Prompter{Yes: tc.yes, In: bufio.NewReader(strings.NewReader(tc.answers)), Out: io.Discard, TTY: true}
		if err := stopZot(p, w); err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}

		if got := workspace.Exists(removed); got != tc.want {
			t.Errorf("%s: stopped %t, want %t", tc.name, got, tc.want)
		}

		if left, _ := io.ReadAll(p.In); len(left) > 0 {
			t.Errorf("%s: not asked for %q", tc.name, left)
		}
	}
}
