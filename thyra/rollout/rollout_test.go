package rollout

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	formatcfg "github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"golang.org/x/crypto/ssh"

	"github.com/vehagn/thyra/thyra/gates"
	"github.com/vehagn/thyra/thyra/internal/gittest"
	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/source"
	"github.com/vehagn/thyra/thyra/state"
)

const machinesYAML = `machines:
  - {name: h5-01, role: controlplane, uuid: 03000200-0400-0500-0006-000700080001, address: 10.0.10.11}
  - {name: h5-02, role: worker, uuid: 03000200-0400-0500-0006-000700080002, address: 10.0.10.12}
`

// fakeMachines is a cluster in memory: each address has a live config, or doesn't answer.
type fakeMachines struct {
	mu      sync.Mutex
	live    map[string][]byte // address → config; missing = not reachable
	applies []string
	failOn  string
	version string
	events  *[]string
}

func (f *fakeMachines) Node(_ context.Context, addr string) (Node, error) {
	return &fakeNode{f: f, addr: addr}, nil
}

type fakeNode struct {
	f    *fakeMachines
	addr string
}

func (n *fakeNode) Version(context.Context) (string, error) {
	n.f.mu.Lock()
	defer n.f.mu.Unlock()

	if _, ok := n.f.live[n.addr]; !ok {
		return "", fmt.Errorf("%w: connection refused", ErrNotReachable)
	}

	if n.f.version != "" {
		return n.f.version, nil
	}

	return "v1.14.7", nil
}

func (n *fakeNode) DryRun(_ context.Context, cfg []byte) (string, bool, error) {
	n.f.mu.Lock()
	defer n.f.mu.Unlock()

	if string(n.f.live[n.addr]) == string(cfg) {
		return "Config diff:\n\nNo changes.", false, nil
	}

	return "Config diff:\n\n(something)", true, nil
}

func (n *fakeNode) Apply(_ context.Context, cfg []byte) error {
	n.f.mu.Lock()
	defer n.f.mu.Unlock()

	*n.f.events = append(*n.f.events, "apply "+n.addr)

	if n.addr == n.f.failOn {
		return errors.New("boom")
	}

	n.f.live[n.addr] = cfg
	n.f.applies = append(n.f.applies, n.addr)

	return nil
}

func (n *fakeNode) Close() error { return nil }

// fakeGates passes unless ok says otherwise, and records each check.
type fakeGates struct {
	ok     func() bool
	events *[]string
}

func (g *fakeGates) Check(_ context.Context, gs []gates.Gate) []state.GateResult {
	*g.events = append(*g.events, "gates")

	ok := g.ok == nil || g.ok()
	out := make([]state.GateResult, 0, len(gs))

	for _, gate := range gs {
		out = append(out, state.GateResult{Name: gate.Name, Kind: gate.Kind, OK: ok, Detail: "fake"})
	}

	return out
}

type fixture struct {
	repo     *gittest.Repo
	key      ssh.Signer
	files    map[string]string
	runner   *Runner
	machines *fakeMachines
	gates    *fakeGates
	bundle   *secrets.Bundle
	events   []string
}

func newFixture(t *testing.T, extra map[string]string) *fixture {
	t.Helper()

	f := &fixture{files: map[string]string{
		"talos/cluster.yaml":  "name: test\nendpoint: https://10.0.10.10:6443\n",
		"talos/machines.yaml": machinesYAML,
		"talos/versions.env":  "TALOS_VERSION=v1.14.7\nSCHEMATIC_ID=" + strings.Repeat("a", 64) + "\n",
	}}

	common, err := filepath.Glob("../../talos/common/*.yaml")
	if err != nil || len(common) == 0 {
		t.Fatalf("no talos/common documents in the repo: %v", err)
	}

	for _, p := range common {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}

		f.files["talos/common/"+filepath.Base(p)] = string(data)
	}

	for k, v := range extra {
		f.files[k] = v
	}

	var pub string

	f.key, pub = gittest.NewKey(t)
	f.repo = gittest.New(t, formatcfg.SHA256)
	f.repo.Commit("initial", f.key, f.files)

	signers, err := source.LoadSigners(gittest.SignersFile(t, "vegard "+pub))
	if err != nil {
		t.Fatal(err)
	}

	dir, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	src := &source.Source{Repo: f.repo.Dir, Branch: "main", Signers: signers, CacheDir: dir.GitCache()}
	t.Cleanup(func() { src.Close() })

	if f.bundle, err = render.ThrowawaySecrets("v1.14.7"); err != nil {
		t.Fatal(err)
	}

	f.machines = &fakeMachines{live: map[string][]byte{}, events: &f.events}
	f.gates = &fakeGates{events: &f.events}
	f.runner = &Runner{
		Planner:  &plan.Planner{Source: src, State: dir},
		Machines: f.machines,
		Gates:    f.gates,
		Interval: time.Millisecond,
	}

	return f
}

// sync plans and runs, as thyra sync does.
func (f *fixture) sync(t *testing.T) (*state.Rollout, map[string][]byte, error) {
	t.Helper()

	res, err := f.runner.Planner.Make(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer res.Cleanup()

	var configs map[string][]byte

	if res.Inventory != nil {
		if configs, err = Render(res, f.bundle); err != nil {
			t.Fatal(err)
		}
	}

	ro, err := f.runner.Run(context.Background(), res, configs)

	return ro, configs, err
}

func (f *fixture) plan(t *testing.T) *plan.Plan {
	t.Helper()

	res, err := f.runner.Planner.Make(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	res.Cleanup()

	return res.Plan
}

func (f *fixture) stored(t *testing.T) *state.State {
	t.Helper()

	st, err := f.runner.Planner.State.Load()
	if err != nil {
		t.Fatal(err)
	}

	return st
}

func actions(p *plan.Plan) map[string]string {
	out := map[string]string{}
	for _, m := range p.Machines {
		out[m.Name] = m.Action
	}

	return out
}

// The first sync adopts h5-01, which answers with an old config, and skips h5-02, which
// hasn't enrolled. Gates are checked before and after the apply.
func TestFirstSyncAdopts(t *testing.T) {
	f := newFixture(t, nil)
	f.machines.live["10.0.10.11"] = []byte("old config")
	f.machines.version = "v1.14.6"

	ro, configs, err := f.sync(t)
	if err != nil {
		t.Fatalf("sync: %v (%+v)", err, ro)
	}

	if ro.Phase != state.PhaseDone || !slices.Equal(ro.Done, []string{"h5-01"}) {
		t.Fatalf("rollout %+v", ro)
	}

	if want := []string{"gates", "apply 10.0.10.11", "gates"}; !slices.Equal(f.events, want) {
		t.Fatalf("events %v, want %v", f.events, want)
	}

	if string(f.machines.live["10.0.10.11"]) != string(configs["h5-01"]) {
		t.Fatal("h5-01 didn't get its config")
	}

	st := f.stored(t)
	if st.Applied == nil || st.Rollout.Phase != state.PhaseDone {
		t.Fatalf("state %+v", st)
	}

	if _, ok := st.Machines["h5-02"]; ok {
		t.Fatal("h5-02 was recorded although it never answered")
	}

	// Adopted on another Talos version than versions.env: that is an upgrade now.
	if a := actions(f.plan(t)); a["h5-01"] != plan.ActionUpgrade || a["h5-02"] != plan.ActionInstall {
		t.Fatalf("after sync: %v", a)
	}
}

// A machine whose live config already matches is recorded without an apply or a gate.
func TestAdoptUnchanged(t *testing.T) {
	f := newFixture(t, nil)
	f.machines.live["10.0.10.11"] = nil
	f.machines.live["10.0.10.12"] = nil

	// The first sync brings both machines to their configs.
	if _, _, err := f.sync(t); err != nil {
		t.Fatal(err)
	}

	if len(f.machines.applies) != 2 {
		t.Fatalf("applies %v", f.machines.applies)
	}

	f.events = nil

	// Same commit, fresh state: everything is adopted unchanged.
	st := f.stored(t)
	st.Applied, st.Machines = nil, nil

	if err := f.runner.Planner.State.Save(st); err != nil {
		t.Fatal(err)
	}

	ro, _, err := f.sync(t)
	if err != nil || ro.Phase != state.PhaseDone || len(ro.Done) != 2 {
		t.Fatalf("rollout %+v: %v", ro, err)
	}

	if len(f.events) != 0 {
		t.Fatalf("events %v, want none", f.events)
	}
}

// A gate that never passes blocks the rollout, then fails it after the gate timeout,
// before anything is applied. Nothing is recorded.
func TestGateTimeout(t *testing.T) {
	f := newFixture(t, map[string]string{"talos/rollout.yaml": "gateTimeout: 5ms\n"})
	f.machines.live["10.0.10.11"] = []byte("old")
	f.gates.ok = func() bool { return false }

	ro, _, err := f.sync(t)
	if err == nil || ro.Phase != state.PhaseFailed || ro.Step != state.StepGateBefore || ro.Node != "h5-01" {
		t.Fatalf("rollout %+v: %v", ro, err)
	}

	if len(f.machines.applies) != 0 {
		t.Fatalf("applied %v behind a failing gate", f.machines.applies)
	}

	if st := f.stored(t); st.Applied != nil || st.Rollout.Phase != state.PhaseFailed {
		t.Fatalf("state %+v", st)
	}
}

// A gate that fails for a while blocks, then the rollout carries on.
func TestGateBlocksThenPasses(t *testing.T) {
	f := newFixture(t, nil)
	f.machines.live["10.0.10.11"] = []byte("old")

	n := 0
	f.gates.ok = func() bool { n++; return n > 2 }

	ro, _, err := f.sync(t)
	if err != nil || ro.Phase != state.PhaseDone {
		t.Fatalf("rollout %+v: %v", ro, err)
	}
}

// A failed apply on a known machine fails the rollout and leaves the applied commit as
// it was.
func TestApplyFails(t *testing.T) {
	f := newFixture(t, nil)
	f.machines.live["10.0.10.11"] = nil
	f.machines.live["10.0.10.12"] = nil

	if _, _, err := f.sync(t); err != nil {
		t.Fatal(err)
	}

	first := f.stored(t).Applied.Commit

	files := map[string]string{"talos/common/zz-sysctl.yaml": "apiVersion: v1alpha1\nkind: SysctlConfig\nparams:\n  net.ipv4.tcp_keepalive_time: \"601\"\n"}
	f.repo.Commit("sysctl", f.key, files)
	f.machines.failOn = "10.0.10.12"

	ro, _, err := f.sync(t)
	if err == nil || ro.Phase != state.PhaseFailed || !slices.Equal(ro.Done, []string{"h5-01"}) {
		t.Fatalf("rollout %+v: %v", ro, err)
	}

	if st := f.stored(t); st.Applied.Commit != first {
		t.Fatal("a failed rollout moved the applied commit")
	}

	// Fixed: the next sync finds h5-01 already done, and finishes h5-02.
	f.machines.failOn = ""
	f.machines.applies = nil

	if ro, _, err = f.sync(t); err != nil || ro.Phase != state.PhaseDone {
		t.Fatalf("rollout %+v: %v", ro, err)
	}

	if !slices.Equal(f.machines.applies, []string{"10.0.10.12"}) {
		t.Fatalf("applies %v", f.machines.applies)
	}
}

func TestRefusedAndPaused(t *testing.T) {
	f := newFixture(t, nil)
	f.repo.Commit("unsigned", nil, map[string]string{"talos/x.txt": "x"})

	if ro, _, err := f.sync(t); err == nil || ro.Phase != state.PhaseRefused {
		t.Fatalf("unsigned: %+v %v", ro, err)
	}

	f.repo.Commit("paused", f.key, map[string]string{"talos/rollout.yaml": "paused: true\n"})
	f.machines.live["10.0.10.11"] = []byte("old")

	if ro, _, err := f.sync(t); err != nil || ro.Phase != state.PhasePaused || len(f.events) != 0 {
		t.Fatalf("paused: %+v %v %v", ro, err, f.events)
	}
}
