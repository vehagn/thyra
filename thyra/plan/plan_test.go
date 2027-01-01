package plan

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vehagn/thyra/thyra/internal/gittest"
	"github.com/vehagn/thyra/thyra/internal/testdocs"
	"github.com/vehagn/thyra/thyra/source"
	"github.com/vehagn/thyra/thyra/state"
)

var machines = testdocs.Machines(testdocs.Node1, testdocs.Node2)

// talosFiles is a minimal machineconfig/ folder: the repository's common/ documents, a cluster
// and two machines.
func talosFiles(t *testing.T) map[string]string {
	t.Helper()

	files := map[string]string{
		testdocs.ClusterPath:  testdocs.Cluster("https://192.0.2.10:6443", "v1.14.7"),
		testdocs.MachinesPath: machines,
	}

	common, err := filepath.Glob("../scaffold/files/machineconfig/common/*.yaml")
	if err != nil || len(common) == 0 {
		t.Fatalf("no machineconfig/common documents in the repo: %v", err)
	}

	for _, p := range common {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}

		files["machineconfig/common/"+filepath.Base(p)] = string(data)
	}

	return files
}

type fixture struct {
	repo    *gittest.Repo
	planner *Planner
}

func newFixture(t *testing.T) *fixture {
	t.Helper()

	repo := gittest.New(t, "sha256")
	repo.Commit("initial", talosFiles(t))

	dir, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	src := &source.Source{Dir: repo.Dir, Branch: "main"}

	return &fixture{repo: repo, planner: &Planner{Source: src, State: dir}}
}

func (f *fixture) plan(t *testing.T) *Result {
	t.Helper()

	res, err := f.planner.Make(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(res.Cleanup)

	return res
}

func actions(p *Plan) map[string]string {
	out := map[string]string{}
	for _, m := range p.Machines {
		out[m.Name] = m.Action
	}

	return out
}

func TestPlan(t *testing.T) {
	f := newFixture(t)
	first := f.repo.Head()

	// Nothing applied yet: every machine is waiting to enrol.
	res := f.plan(t)
	if res.Plan.Phase != state.PhaseWaitingForSync {
		t.Fatalf("phase %s", res.Plan.Phase)
	}

	if a := actions(res.Plan); a["node-1"] != ActionInstall || a["node-2"] != ActionInstall {
		t.Fatalf("actions: %v", a)
	}

	if err := f.planner.Record(res, Outcome{}); err != nil {
		t.Fatal(err)
	}

	// Same commit again: nothing to do.
	if res := f.plan(t); res.Plan.Phase != state.PhaseIdle || res.Plan.Changes() {
		t.Fatalf("after record: %s %v", res.Plan.Phase, actions(res.Plan))
	}

	// A config change for every machine.
	f.repo.Commit("time servers", map[string]string{
		"machineconfig/common/zz-time.yaml": "apiVersion: v1alpha1\nkind: TimeSyncConfig\nntp:\n  servers: [time.cloudflare.com]\n",
	})

	res = f.plan(t)
	if a := actions(res.Plan); a["node-1"] != ActionApply || a["node-2"] != ActionApply {
		t.Fatalf("actions: %v", a)
	}

	if d := res.Plan.Machines[0].Diff; !strings.Contains(d, "+") || !strings.Contains(d, "time.cloudflare.com") {
		t.Errorf("diff does not show the change:\n%s", d)
	}

	if strings.Contains(res.Plan.Machines[0].Diff, "BEGIN") {
		t.Error("the diff shows key material")
	}

	if err := f.planner.Record(res, Outcome{}); err != nil {
		t.Fatal(err)
	}

	// A new Talos version, and a machine removed.
	f.repo.Commit("new Talos version, drop node-2", map[string]string{
		testdocs.ClusterPath:  testdocs.Cluster("https://192.0.2.10:6443", "v1.14.8"),
		testdocs.MachinesPath: testdocs.Machines(testdocs.Node1),
	})

	res = f.plan(t)
	if a := actions(res.Plan); a["node-1"] != ActionUpgrade || a["node-2"] != ActionRemove {
		t.Fatalf("actions: %v", a)
	}

	if r := res.Plan.Machines[0].Reasons; r[0] != "Talos v1.14.7 → v1.14.8" {
		t.Errorf("the reasons for an upgrade: %q", r)
	}

	// An installer of our own in place of the factory's takes an install too, although the
	// Talos version and the schematic stay.
	if err := f.planner.Record(res, Outcome{}); err != nil {
		t.Fatal(err)
	}

	f.repo.Commit("our own installer", map[string]string{
		testdocs.ClusterPath: testdocs.Cluster("https://192.0.2.10:6443", "v1.14.8", "installer: registry.example.com/talos/installer"),
	})

	res = f.plan(t)
	if a := actions(res.Plan); a["node-1"] != ActionReinstall {
		t.Fatalf("a new installer should plan a reinstall: %v %v", a, res.Plan.Machines)
	}

	// Paused: the plan stands, the phase says so.
	f.repo.Commit("pause", map[string]string{testdocs.RolloutPath: testdocs.Rollout("paused: true")})

	if res := f.plan(t); res.Plan.Phase != state.PhasePaused {
		t.Errorf("phase %s", res.Plan.Phase)
	}

	// A branch reset to before the applied commit is planned, and says so.
	f.repo.Reset(first)

	res = f.plan(t)
	if !res.Plan.Changes() || !strings.Contains(res.Plan.Rewritten, "the last synced commit") {
		t.Errorf("backwards: %s %q", res.Plan.Phase, res.Plan.Rewritten)
	}
}

// The folder Thyra reads can be anywhere in the repository, e.g. one per cluster.
func TestPath(t *testing.T) {
	repo := gittest.New(t, "sha256")

	files := map[string]string{}
	for k, v := range talosFiles(t) {
		files["clusters/home/talos/"+strings.TrimPrefix(k, "machineconfig/")] = v
	}

	repo.Commit("initial", files)

	dir, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	src := &source.Source{Dir: repo.Dir, Branch: "main"}

	f := &fixture{repo: repo, planner: &Planner{Source: src, State: dir, Path: "clusters/home/talos"}}
	if a := actions(f.plan(t).Plan); a["node-1"] != ActionInstall || a["node-2"] != ActionInstall {
		t.Fatalf("actions: %v", a)
	}

	f.planner.Path = ""
	if _, err := f.planner.Make(context.Background()); err == nil {
		t.Error("the default path machineconfig/ isn't in this repository, so planning it should fail")
	}
}

// git archive leaves some files out. A plan without them would look complete, so there's none.
func TestLeftOut(t *testing.T) {
	const doc = "machine:\n  sysctls:\n    kernel.panic: \"10\"\n"

	f := newFixture(t)
	f.repo.Commit("not a document", map[string]string{"machineconfig/.gitattributes": "notes.txt export-ignore\n", "machineconfig/notes.txt": "hello\n"})
	f.plan(t)

	refused := func(file string) {
		t.Helper()

		if _, err := f.planner.Make(context.Background()); err == nil || !strings.Contains(err.Error(), file+" is committed, but git leaves it out") {
			t.Errorf("%s: %v", file, err)
		}
	}

	f.repo.Commit("hidden", map[string]string{"machineconfig/.gitattributes": "common/zz.yaml export-ignore\n", "machineconfig/common/zz.yaml": doc})
	refused("machineconfig/common/zz.yaml")

	f.repo.Commit("not hidden", map[string]string{"machineconfig/.gitattributes": "", "shared.yaml": doc})
	f.plan(t)

	link := filepath.Join(f.repo.Dir, "machineconfig/worker/shared.yaml")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink("../../shared.yaml", link); err != nil {
		t.Fatal(err)
	}

	for _, args := range [][]string{{"add", "."}, {"commit", "-qm", "a link"}} {
		if out, err := exec.Command("git", append([]string{"-C", f.repo.Dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}

	refused("machineconfig/worker/shared.yaml")
}

// The commit has cluster.yaml beside the folder, or in it if the repository is from before that. Moving it
// doesn't change any machine.
func TestPlanClusterInTheFolder(t *testing.T) {
	f := newFixture(t)
	if err := f.planner.Record(f.plan(t), Outcome{}); err != nil {
		t.Fatal(err)
	}

	inside := map[string]string{"machineconfig/cluster.yaml": talosFiles(t)[testdocs.ClusterPath]}
	f.repo.Commit("both", inside)

	if _, err := f.planner.Make(t.Context()); err == nil || !strings.Contains(err.Error(), "both in machineconfig/") {
		t.Fatalf("with two of them: %v", err)
	}

	f.repo.Commit("only in the folder", map[string]string{testdocs.ClusterPath: ""})

	if a := actions(f.plan(t).Plan); a["node-1"] != ActionNone || a["node-2"] != ActionNone {
		t.Errorf("actions: %v", a)
	}

	// git would hand us the path in a link, and not the file.
	if err := os.Symlink("machineconfig/cluster.yaml", filepath.Join(f.repo.Dir, testdocs.ClusterPath)); err != nil {
		t.Fatal(err)
	}

	if out, err := exec.Command("git", "-C", f.repo.Dir, "add", testdocs.ClusterPath).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}

	f.repo.Commit("a link", inside)

	if _, err := f.planner.Make(t.Context()); err == nil || !strings.Contains(err.Error(), "as a link") {
		t.Errorf("with a link: %v", err)
	}
}
