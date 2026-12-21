package plan

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	formatcfg "github.com/go-git/go-git/v6/plumbing/format/config"
	"golang.org/x/crypto/ssh"

	"github.com/vehagn/thyra/thyra/gates"
	"github.com/vehagn/thyra/thyra/internal/gittest"
	"github.com/vehagn/thyra/thyra/internal/testdocs"
	"github.com/vehagn/thyra/thyra/render"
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
	key     ssh.Signer
	planner *Planner
}

func newFixture(t *testing.T) *fixture {
	t.Helper()

	key, pub := gittest.NewKey(t)
	repo := gittest.New(t, formatcfg.SHA256)
	repo.Commit("initial", key, talosFiles(t))

	signers, err := source.LoadSigners(gittest.SignersFile(t, "dev "+pub))
	if err != nil {
		t.Fatal(err)
	}

	dir, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	src := &source.Source{Repo: repo.Dir, Branch: "main", Signers: signers, CacheDir: dir.GitCache()}
	t.Cleanup(func() { src.Close() })

	return &fixture{repo: repo, key: key, planner: &Planner{Source: src, State: dir}}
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

	// Nothing applied yet: every machine is waiting to enrol.
	res := f.plan(t)
	if res.Plan.Phase != state.PhaseWaitingForSync {
		t.Fatalf("phase %s: %s", res.Plan.Phase, res.Plan.Error)
	}

	if a := actions(res.Plan); a["node-1"] != ActionInstall || a["node-2"] != ActionInstall {
		t.Fatalf("actions: %v", a)
	}

	if res.Plan.Commit.Signer != "dev" {
		t.Errorf("signer %q", res.Plan.Commit.Signer)
	}

	if err := f.planner.Record(res, Outcome{}); err != nil {
		t.Fatal(err)
	}

	// Same commit again: nothing to do.
	if res := f.plan(t); res.Plan.Phase != state.PhaseIdle || res.Plan.Changes() {
		t.Fatalf("after record: %s %v", res.Plan.Phase, actions(res.Plan))
	}

	// A config change for every machine.
	f.repo.Commit("time servers", f.key, map[string]string{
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

	// A new Talos version is tuppr's to roll out: for Thyra it is the installer image in the
	// config, an apply, and what new machines install. And a machine removed.
	f.repo.Commit("new Talos version, drop node-2", f.key, map[string]string{
		testdocs.ClusterPath:  testdocs.Cluster("https://192.0.2.10:6443", "v1.14.8"),
		testdocs.MachinesPath: testdocs.Machines(testdocs.Node1),
	})

	res = f.plan(t)
	if a := actions(res.Plan); a["node-1"] != ActionApply || a["node-2"] != ActionRemove {
		t.Fatalf("actions: %v", a)
	}

	if r := strings.Join(res.Plan.Machines[0].Reasons, "; "); !strings.Contains(r, "TalosUpgrade (tuppr)") {
		t.Errorf("the reasons don't say tuppr moves the version: %s", r)
	}

	// An installer of our own in place of the factory's is an upgrade too, although the
	// Talos version and the schematic stay.
	if err := f.planner.Record(res, Outcome{}); err != nil {
		t.Fatal(err)
	}

	f.repo.Commit("our own installer", f.key, map[string]string{
		testdocs.ClusterPath: testdocs.Cluster("https://192.0.2.10:6443", "v1.14.8", "installer: registry.example.com/talos/installer"),
	})

	res = f.plan(t)
	if a := actions(res.Plan); a["node-1"] != ActionUpgrade {
		t.Fatalf("a new installer should plan an upgrade: %v %v", a, res.Plan.Machines)
	}

	// Paused: the plan stands, the phase says so.
	f.repo.Commit("pause", f.key, map[string]string{testdocs.RolloutPath: testdocs.Rollout("paused: true")})

	if res := f.plan(t); res.Plan.Phase != state.PhasePaused {
		t.Errorf("phase %s", res.Plan.Phase)
	}

	// An unsigned commit on top is refused, with the reason.
	f.repo.Commit("sneaky", nil, map[string]string{testdocs.RolloutPath: testdocs.Rollout("paused: false")})

	res = f.plan(t)
	if res.Plan.Phase != state.PhaseRefused || !strings.Contains(res.Plan.Error, "not signed") {
		t.Errorf("unsigned: %s %q", res.Plan.Phase, res.Plan.Error)
	}
}

func TestPlanGates(t *testing.T) {
	f := newFixture(t)

	var cps []string

	f.planner.Checker = func(inv *render.Inventory) *gates.Checker {
		cps = inv.ControlPlaneAddresses()

		return &gates.Checker{ControlPlanes: cps}
	}

	res := f.plan(t)

	if len(cps) != 1 || cps[0] != "192.0.2.11" {
		t.Errorf("control planes: %v", cps)
	}

	if len(res.Plan.Gates) != 3 || gates.AllOK(res.Plan.Gates) {
		t.Errorf("gates without access should fail with a reason: %+v", res.Plan.Gates)
	}
}

// The folder Thyra reads can be anywhere in the repository, e.g. one per cluster.
func TestPath(t *testing.T) {
	key, pub := gittest.NewKey(t)
	repo := gittest.New(t, formatcfg.SHA256)

	files := map[string]string{}
	for k, v := range talosFiles(t) {
		files["clusters/home/talos/"+strings.TrimPrefix(k, "machineconfig/")] = v
	}

	repo.Commit("initial", key, files)

	signers, err := source.LoadSigners(gittest.SignersFile(t, "dev "+pub))
	if err != nil {
		t.Fatal(err)
	}

	dir, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	src := &source.Source{Repo: repo.Dir, Branch: "main", Signers: signers, CacheDir: dir.GitCache()}
	t.Cleanup(func() { src.Close() })

	f := &fixture{repo: repo, key: key, planner: &Planner{Source: src, State: dir, Path: "clusters/home/talos"}}
	if a := actions(f.plan(t).Plan); a["node-1"] != ActionInstall || a["node-2"] != ActionInstall {
		t.Fatalf("actions: %v", a)
	}

	f.planner.Path = ""
	if _, err := f.planner.Make(context.Background()); err == nil {
		t.Error("the default path machineconfig/ isn't in this repository, so planning it should fail")
	}
}
