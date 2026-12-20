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
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"golang.org/x/crypto/ssh"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/vehagn/thyra/thyra/gates"
	"github.com/vehagn/thyra/thyra/internal/gittest"
	"github.com/vehagn/thyra/thyra/internal/testdocs"
	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/source"
	"github.com/vehagn/thyra/thyra/state"
)

var machinesYAML = testdocs.Machines(testdocs.Node1, testdocs.Node2)

// vanilla is the schematic ID of vanilla Talos, which an empty schematic means.
const vanilla = "376567988ad370138ad8b2698212367b8edcb69b5fd68c80be1f2ec7d603b4ba"

// fakeMachines is a cluster in memory: each address has a live config, or doesn't answer.
type fakeMachines struct {
	mu      sync.Mutex
	live    map[string][]byte // address → config; missing = not reachable
	applies []string
	failOn  string
	version map[string]string // address → Talos version; default v1.14.7
	boots   map[string]int
	etcd    map[string]bool // address → runs etcd
	images  []string
	events  *[]string
	// refuse is how many more Bootstrap calls are refused as by a machine that is
	// rebooting.
	refuse int
	// notReady is, per address, what the next calls to Ready answer, one each; ready
	// once they are used up.
	notReady map[string][]string
	// readyCalls counts calls to Ready per address.
	readyCalls map[string]int
	// powercycles records each upgrade's reboot mode.
	powercycles []bool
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

	if v := n.f.version[n.addr]; v != "" {
		return v, nil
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

func (n *fakeNode) KubernetesVersion(context.Context) (string, error) {
	n.f.mu.Lock()
	defer n.f.mu.Unlock()

	return liveKubernetes(n.f.live[n.addr])
}

// liveKubernetes is the Kubernetes version of a live config, as a machine would read it.
// A stand-in that isn't a config runs the version Thyra's Clusters default to.
func liveKubernetes(live []byte) (string, error) {
	cfg, err := configloader.NewFromBytes(live)
	if err != nil {
		return render.DefaultKubernetesVersion(), nil //nolint:nilerr
	}

	return render.KubernetesVersion(cfg)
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

func (n *fakeNode) BootID(context.Context) (string, error) {
	n.f.mu.Lock()
	defer n.f.mu.Unlock()

	return fmt.Sprintf("boot-%d", n.f.boots[n.addr]), nil
}

func (n *fakeNode) Ready(context.Context) (string, error) {
	n.f.mu.Lock()
	defer n.f.mu.Unlock()

	n.f.readyCalls[n.addr]++

	if q := n.f.notReady[n.addr]; len(q) > 0 {
		n.f.notReady[n.addr] = q[1:]

		return q[0], nil
	}

	return "", nil
}

func (n *fakeNode) Upgrade(_ context.Context, image string, powercycle bool) error {
	n.f.mu.Lock()
	defer n.f.mu.Unlock()

	n.f.powercycles = append(n.f.powercycles, powercycle)

	*n.f.events = append(*n.f.events, "upgrade "+n.addr)
	n.f.images = append(n.f.images, image)
	n.f.version[n.addr] = image[strings.LastIndex(image, ":")+1:]
	n.f.boots[n.addr]++

	return nil
}

func (n *fakeNode) EtcdMembers(context.Context) ([]string, error) {
	n.f.mu.Lock()
	defer n.f.mu.Unlock()

	if n.f.etcd[n.addr] {
		return []string{n.addr}, nil
	}

	return nil, errors.New("etcd is not running")
}

func (n *fakeNode) Bootstrap(context.Context) error {
	n.f.mu.Lock()
	defer n.f.mu.Unlock()

	if n.f.refuse > 0 {
		n.f.refuse--

		return status.Error(codes.Unavailable, "dial tcp "+n.addr+":50000: connect: connection refused")
	}

	*n.f.events = append(*n.f.events, "bootstrap "+n.addr)
	n.f.etcd[n.addr] = true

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
		out = append(out, state.GateResult{Name: gate.Name, Kind: gate.Type, OK: ok, Detail: "fake"})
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
		testdocs.ClusterPath:  testdocs.Cluster("https://192.0.2.10:6443", "v1.14.7"),
		testdocs.MachinesPath: machinesYAML,
		// Machines stay ready for a moment here, not the default 30s.
		testdocs.RolloutPath: testdocs.Rollout("readyFor: 20ms"),
	}}

	common, err := filepath.Glob("../scaffold/files/talos/common/*.yaml")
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

	signers, err := source.LoadSigners(gittest.SignersFile(t, "dev "+pub))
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

	f.machines = &fakeMachines{live: map[string][]byte{}, version: map[string]string{}, boots: map[string]int{}, etcd: map[string]bool{}, events: &f.events,
		notReady: map[string][]string{}, readyCalls: map[string]int{}}
	f.gates = &fakeGates{events: &f.events}
	f.runner = &Runner{
		Planner:  &plan.Planner{Source: src, State: dir},
		Machines: f.machines,
		Gates:    f.gates,
		Kube:     fake.NewClientset(),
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
		if configs, err = Render(res, f.bundle, nil); err != nil {
			t.Fatal(err)
		}
	}

	f.runner.Rerender = func(name, kube string) ([]byte, error) { return RenderMachine(res, f.bundle, nil, name, kube) }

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

// The first sync adopts node-1, which answers with an old config, and skips node-2, which
// hasn't enrolled. Gates are checked before and after the apply.
func TestFirstSyncAdopts(t *testing.T) {
	f := newFixture(t, nil)
	f.machines.live["192.0.2.11"] = []byte("old config")
	f.machines.version["192.0.2.11"] = "v1.14.6"

	ro, configs, err := f.sync(t)
	if err != nil {
		t.Fatalf("sync: %v (%+v)", err, ro)
	}

	if ro.Phase != state.PhaseDone || !slices.Equal(ro.Done, []string{"node-1"}) {
		t.Fatalf("rollout %+v", ro)
	}

	// On another Talos version than the Cluster: given its config, and left on its
	// version, which is tuppr's to move.
	if want := []string{"gates", "apply 192.0.2.11", "gates"}; !slices.Equal(f.events, want) {
		t.Fatalf("events %v, want %v", f.events, want)
	}

	if len(f.machines.images) != 0 || f.machines.version["192.0.2.11"] != "v1.14.6" {
		t.Fatalf("upgraded to %v", f.machines.images)
	}

	if string(f.machines.live["192.0.2.11"]) != string(configs["node-1"]) {
		t.Fatal("node-1 didn't get its config")
	}

	st := f.stored(t)
	if st.Applied == nil || st.Rollout.Phase != state.PhaseDone {
		t.Fatalf("state %+v", st)
	}

	if _, ok := st.Machines["node-2"]; ok {
		t.Fatal("node-2 was recorded although it never answered")
	}

	if a := actions(f.plan(t)); a["node-1"] != plan.ActionNone || a["node-2"] != plan.ActionInstall {
		t.Fatalf("after sync: %v", a)
	}
}

// A reinstall for another installer (or schematic) cordons and drains the node (but leaves
// DaemonSet pods), upgrades it at the version it runs, waits for the new boot, and
// uncordons it.
func TestUpgrade(t *testing.T) {
	f := newFixture(t, nil)
	f.machines.live["192.0.2.11"] = nil
	f.machines.live["192.0.2.12"] = nil

	if _, _, err := f.sync(t); err != nil {
		t.Fatal(err)
	}

	kube := fake.NewClientset(
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-2"}},
		pod("app", "node-1", "ReplicaSet"),
		pod("cilium", "node-1", "DaemonSet"),
		pod("other", "node-2", "ReplicaSet"),
	)
	kube.PrependReactor("create", "pods/eviction", func(a k8stesting.Action) (bool, runtime.Object, error) {
		ev := a.(k8stesting.CreateAction).GetObject().(*policyv1.Eviction)
		f.events = append(f.events, "evict "+ev.Name)

		return true, nil, kube.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("pods"), ev.Namespace, ev.Name)
	})
	refused := 0
	kube.PrependReactor("patch", "nodes", func(a k8stesting.Action) (bool, runtime.Object, error) {
		patch := string(a.(k8stesting.PatchAction).GetPatch())

		// Right after the reboot the API server doesn't answer yet: the uncordon retries.
		if strings.Contains(patch, "false") && refused < 2 {
			refused++

			return true, nil, errors.New("dial tcp 192.0.2.10:6443: connect: connection refused")
		}

		f.events = append(f.events, "patch "+a.(k8stesting.PatchAction).GetName()+" "+patch)

		return false, nil, nil
	})
	f.runner.Kube = kube

	f.files[testdocs.ClusterPath] = testdocs.Cluster("https://192.0.2.10:6443", "v1.14.7", "installer: registry.example.com/talos/installer")
	f.repo.Commit("our own installer", f.key, f.files)

	if a := actions(f.plan(t)); a["node-1"] != plan.ActionUpgrade {
		t.Fatalf("plan: %v", a)
	}

	f.events = nil

	ro, _, err := f.sync(t)
	if err != nil || ro.Phase != state.PhaseDone {
		t.Fatalf("rollout %+v: %v", ro, err)
	}

	// The config names the installer with its version (common/install.yaml), so each
	// upgrade is followed by an apply.
	want := []string{
		"gates", `patch node-1 {"spec":{"unschedulable":true}}`, "evict app", "upgrade 192.0.2.11",
		`patch node-1 {"spec":{"unschedulable":false}}`, "apply 192.0.2.11", "gates",
		"gates", `patch node-2 {"spec":{"unschedulable":true}}`, "evict other", "upgrade 192.0.2.12",
		`patch node-2 {"spec":{"unschedulable":false}}`, "apply 192.0.2.12", "gates",
	}
	if !slices.Equal(f.events, want) {
		t.Fatalf("events\n%s\nwant\n%s", strings.Join(f.events, "\n"), strings.Join(want, "\n"))
	}

	if _, err := kube.CoreV1().Pods("default").Get(context.Background(), "cilium", metav1.GetOptions{}); err != nil {
		t.Fatal("the DaemonSet pod was evicted")
	}

	if want := "registry.example.com/talos/installer:v1.14.7"; f.machines.images[0] != want || f.machines.version["192.0.2.11"] != "v1.14.7" {
		t.Fatalf("reinstalled with %v, want %s", f.machines.images, want)
	}

	if a := actions(f.plan(t)); a["node-1"] != plan.ActionNone || a["node-2"] != plan.ActionNone {
		t.Fatalf("after upgrade: %v", a)
	}
}

// A new installer while the Cluster's Talos version isn't the one the machine runs waits
// for tuppr: Thyra reinstalls only at the version a machine runs, and never moves it.
func TestReinstallWaitsForTuppr(t *testing.T) {
	f := newFixture(t, nil)
	f.machines.live["192.0.2.11"] = nil
	f.machines.live["192.0.2.12"] = nil

	if _, _, err := f.sync(t); err != nil {
		t.Fatal(err)
	}

	f.files[testdocs.ClusterPath] = testdocs.Cluster("https://192.0.2.10:6443", "v1.14.8", "installer: registry.example.com/talos/installer")
	f.repo.Commit("new version and installer", f.key, f.files)

	f.events = nil

	ro, _, err := f.sync(t)
	if err == nil || !strings.Contains(ro.Error, "tuppr") || !strings.Contains(ro.Error, "v1.14.7") {
		t.Fatalf("rollout %+v: %v", ro, err)
	}

	if len(f.machines.images) != 0 {
		t.Fatalf("upgraded: %v", f.machines.images)
	}

	// tuppr moves both machines; the reinstall goes ahead.
	f.machines.version["192.0.2.11"], f.machines.version["192.0.2.12"] = "v1.14.8", "v1.14.8"

	if ro, _, err := f.sync(t); err != nil || ro.Phase != state.PhaseDone {
		t.Fatalf("rollout %+v: %v", ro, err)
	}

	if want := []string{"registry.example.com/talos/installer:v1.14.8", "registry.example.com/talos/installer:v1.14.8"}; !slices.Equal(f.machines.images, want) {
		t.Fatalf("reinstalled with %v, want %v", f.machines.images, want)
	}
}

// A machine that tuppr moved to another Kubernetes version keeps it: its config is
// rendered for the version it runs, so an apply doesn't undo the KubernetesUpgrade.
func TestKeepsKubernetes(t *testing.T) {
	f := newFixture(t, nil)

	res, err := f.runner.Planner.Make(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	moved, err := RenderMachine(res, f.bundle, nil, "node-1", "v1.36.2")
	res.Cleanup()

	if err != nil {
		t.Fatal(err)
	}

	f.machines.live["192.0.2.11"] = moved

	ro, configs, err := f.sync(t)
	if err != nil || ro.Phase != state.PhaseDone {
		t.Fatalf("rollout %+v: %v", ro, err)
	}

	if v, err := liveKubernetes(f.machines.live["192.0.2.11"]); err != nil || v != "v1.36.2" {
		t.Fatalf("node-1 runs Kubernetes %s (%v) after the sync, want v1.36.2", v, err)
	}

	if string(f.machines.live["192.0.2.11"]) == string(configs["node-1"]) {
		t.Fatal("node-1 got the Cluster's Kubernetes version")
	}

	if len(f.machines.applies) != 0 {
		t.Fatalf("applied %v: nothing but the Kubernetes version differed", f.machines.applies)
	}
}

func pod(name, node, owner string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default",
			OwnerReferences: []metav1.OwnerReference{{Kind: owner, Name: name}}},
		Spec:   corev1.PodSpec{NodeName: node},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
}

// A machine whose live config already matches is recorded without an apply or a gate.
func TestAdoptUnchanged(t *testing.T) {
	f := newFixture(t, nil)
	f.machines.live["192.0.2.11"] = nil
	f.machines.live["192.0.2.12"] = nil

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
	f := newFixture(t, map[string]string{testdocs.RolloutPath: testdocs.Rollout("gateTimeout: 5ms\nreadyFor: 20ms")})
	f.machines.live["192.0.2.11"] = []byte("old")
	f.gates.ok = func() bool { return false }

	ro, _, err := f.sync(t)
	if err == nil || ro.Phase != state.PhaseFailed || ro.Step != state.StepGateBefore || ro.Node != "node-1" {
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
	f.machines.live["192.0.2.11"] = []byte("old")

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
	f.machines.live["192.0.2.11"] = nil
	f.machines.live["192.0.2.12"] = nil

	if _, _, err := f.sync(t); err != nil {
		t.Fatal(err)
	}

	first := f.stored(t).Applied.Commit

	files := map[string]string{"talos/common/zz-sysctl.yaml": "apiVersion: v1alpha1\nkind: SysctlConfig\nparams:\n  net.ipv4.tcp_keepalive_time: \"601\"\n"}
	f.repo.Commit("sysctl", f.key, files)
	f.machines.failOn = "192.0.2.12"

	ro, _, err := f.sync(t)
	if err == nil || ro.Phase != state.PhaseFailed || !slices.Equal(ro.Done, []string{"node-1"}) {
		t.Fatalf("rollout %+v: %v", ro, err)
	}

	if st := f.stored(t); st.Applied.Commit != first {
		t.Fatal("a failed rollout moved the applied commit")
	}

	// Fixed: the next sync finds node-1 already done, and finishes node-2.
	f.machines.failOn = ""
	f.machines.applies = nil

	if ro, _, err = f.sync(t); err != nil || ro.Phase != state.PhaseDone {
		t.Fatalf("rollout %+v: %v", ro, err)
	}

	if !slices.Equal(f.machines.applies, []string{"192.0.2.12"}) {
		t.Fatalf("applies %v", f.machines.applies)
	}
}

func TestRefusedAndPaused(t *testing.T) {
	f := newFixture(t, nil)
	f.repo.Commit("unsigned", nil, map[string]string{"talos/x.txt": "x"})

	if ro, _, err := f.sync(t); err == nil || ro.Phase != state.PhaseRefused {
		t.Fatalf("unsigned: %+v %v", ro, err)
	}

	f.repo.Commit("paused", f.key, map[string]string{testdocs.RolloutPath: testdocs.Rollout("paused: true\nreadyFor: 20ms")})
	f.machines.live["192.0.2.11"] = []byte("old")

	if ro, _, err := f.sync(t); err != nil || ro.Phase != state.PhasePaused || len(f.events) != 0 {
		t.Fatalf("paused: %+v %v %v", ro, err, f.events)
	}
}

// Another Thyra holding a fresh sync lease stops the rollout before it starts; a stale
// lease is taken over, and released at the end.
func TestLease(t *testing.T) {
	f := newFixture(t, nil)
	f.machines.live["192.0.2.11"] = []byte("old")

	other, secs := "thyra@cluster", int32(120)
	fresh := metav1.NewMicroTime(time.Now())
	kube := fake.NewClientset(&coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: LeaseName, Namespace: LeaseNamespace},
		Spec:       coordinationv1.LeaseSpec{HolderIdentity: &other, LeaseDurationSeconds: &secs, RenewTime: &fresh},
	})
	f.runner.Kube, f.runner.Holder = kube, "thyra@laptop"

	ro, _, err := f.sync(t)
	if !errors.Is(err, ErrLeaseHeld) || ro.Phase != state.PhaseFailed || len(f.machines.applies) != 0 {
		t.Fatalf("rollout %+v: %v", ro, err)
	}

	leases := kube.CoordinationV1().Leases(LeaseNamespace)
	l, _ := leases.Get(context.Background(), LeaseName, metav1.GetOptions{})
	stale := metav1.NewMicroTime(time.Now().Add(-time.Hour))
	l.Spec.RenewTime = &stale

	if _, err := leases.Update(context.Background(), l, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	if ro, _, err = f.sync(t); err != nil || ro.Phase != state.PhaseDone {
		t.Fatalf("rollout %+v: %v", ro, err)
	}

	if l, _ = leases.Get(context.Background(), LeaseName, metav1.GetOptions{}); *l.Spec.HolderIdentity != "" {
		t.Fatalf("lease still held by %q", *l.Spec.HolderIdentity)
	}
}

// A state folder that was handed over refuses to sync.
func TestHandedOver(t *testing.T) {
	f := newFixture(t, nil)
	st := f.stored(t)
	st.HandedOver = &state.HandedOver{To: "https://thyra.example", At: time.Now()}

	if err := f.runner.Planner.State.Save(st); err != nil {
		t.Fatal(err)
	}

	if ro, _, err := f.sync(t); err == nil || !strings.Contains(ro.Error, "handed over") {
		t.Fatalf("rollout %+v: %v", ro, err)
	}
}

// After an apply, a machine that was ready must stay ready for readyFor in a row before the
// rollout moves on; a static pod still on its old manifest isn't ready.
func TestSettle(t *testing.T) {
	f := newFixture(t, nil)
	f.machines.live["192.0.2.11"] = []byte("old config")
	f.machines.notReady["192.0.2.11"] = []string{"", "static pods rolling out (kube-apiserver: waiting for kubelet)", "not ready (nodeReady: kubelet restarting)"}

	ro, _, err := f.sync(t)
	if err != nil || ro.Phase != state.PhaseDone {
		t.Fatalf("rollout %+v: %v", ro, err)
	}

	// Once before, twice not ready, then ready for 20ms at 1ms intervals.
	if n := f.machines.readyCalls["192.0.2.11"]; n < 5 {
		t.Fatalf("Ready asked %d times: it didn't wait", n)
	}
}

// A machine that doesn't stay ready stops the rollout before the next machine.
func TestSettleTimesOut(t *testing.T) {
	f := newFixture(t, nil)
	f.machines.live["192.0.2.11"] = []byte("old config")
	f.machines.live["192.0.2.12"] = []byte("old config")
	f.runner.RebootTimeout = 30 * time.Millisecond

	flapping := []string{""}
	for range 10000 {
		flapping = append(flapping, "not ready (staticPods: kube-apiserver crash loop)")
	}

	f.machines.notReady["192.0.2.11"] = flapping

	ro, _, err := f.sync(t)
	if err == nil || ro.Phase != state.PhaseFailed || !strings.Contains(err.Error(), "crash loop") || ro.Step != state.StepSettle {
		t.Fatalf("rollout %+v: %v", ro, err)
	}

	if slices.Contains(f.machines.applies, "192.0.2.12") {
		t.Fatal("node-2 changed after node-1 didn't settle")
	}
}

// A machine that wasn't ready before the change isn't waited for after it.
func TestNotReadyBefore(t *testing.T) {
	f := newFixture(t, nil)
	f.machines.live["192.0.2.11"] = []byte("old config")
	f.machines.notReady["192.0.2.11"] = []string{"not ready (nodeReady: no CNI yet)", "not ready (nodeReady: no CNI yet)"}

	ro, _, err := f.sync(t)
	if err != nil || ro.Phase != state.PhaseDone {
		t.Fatalf("rollout %+v: %v", ro, err)
	}

	if n := f.machines.readyCalls["192.0.2.11"]; n != 1 {
		t.Fatalf("Ready asked %d times, want once (before the change)", n)
	}
}

// readyFor: 0s doesn't ask at all, and rebootMode: powercycle reinstalls with a full reboot.
func TestPowercycleNoWait(t *testing.T) {
	f := newFixture(t, map[string]string{testdocs.RolloutPath: testdocs.Rollout("readyFor: 0s\nrebootMode: powercycle\ndrain: false")})
	f.machines.live["192.0.2.11"] = nil

	if _, _, err := f.sync(t); err != nil {
		t.Fatal(err)
	}

	f.files[testdocs.ClusterPath] = testdocs.Cluster("https://192.0.2.10:6443", "v1.14.7", "installer: registry.example.com/talos/installer")
	f.repo.Commit("our own installer", f.key, f.files)

	ro, _, err := f.sync(t)
	if err != nil || ro.Phase != state.PhaseDone {
		t.Fatalf("rollout %+v: %v", ro, err)
	}

	if !slices.Equal(f.machines.powercycles, []bool{true}) {
		t.Fatalf("reboot modes %v, want one powercycle", f.machines.powercycles)
	}

	if n := f.machines.readyCalls["192.0.2.11"]; n != 0 {
		t.Fatalf("Ready asked %d times with readyFor: 0s", n)
	}
}
