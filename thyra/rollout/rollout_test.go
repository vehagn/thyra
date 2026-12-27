package rollout

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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
	// onStep is called for each step of an upgrade (pull, install, and restart), and may fail it.
	onStep func(step string) error
	events *[]string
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
	// refuses is what the machines say to the config of a dry run, if they don't accept it.
	refuses error
	// extensions are, per address, the extensions the machine runs.
	extensions map[string][]string
	// uuids are, per address, the UUID of the machine there; empty as for one without.
	uuids map[string]string
	// reverts takes back a config that is tried, unless stuck.
	reverts *time.Timer
	stuck   bool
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

func (n *fakeNode) UUID(context.Context) (string, error) {
	n.f.mu.Lock()
	defer n.f.mu.Unlock()

	return n.f.uuids[n.addr], nil
}

func (n *fakeNode) DryRun(_ context.Context, cfg []byte) (bool, error) {
	n.f.mu.Lock()
	defer n.f.mu.Unlock()

	return string(n.f.live[n.addr]) != string(cfg), n.f.refuses
}

func (n *fakeNode) KubernetesVersion(context.Context) (string, error) {
	n.f.mu.Lock()
	defer n.f.mu.Unlock()

	return liveKubernetes(n.f.live[n.addr])
}

func (n *fakeNode) Config(context.Context) ([]byte, error) {
	n.f.mu.Lock()
	defer n.f.mu.Unlock()

	return n.f.live[n.addr], nil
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

func (n *fakeNode) Compare(_ context.Context, cfg []byte) (render.Change, error) {
	n.f.mu.Lock()
	defer n.f.mu.Unlock()

	change, err := render.Compare(n.f.live[n.addr], cfg)
	if err != nil {
		return render.Change{}, nil //nolint:nilerr // a stand-in, not a config
	}

	return change, nil
}

// Try moves the machine to the static address in cfg, if it has one.
func (n *fakeNode) Try(_ context.Context, cfg []byte, revert time.Duration) error {
	n.f.mu.Lock()
	defer n.f.mu.Unlock()

	*n.f.events = append(*n.f.events, "try "+n.addr)

	next, err := configloader.NewFromBytes(cfg)
	if err != nil {
		return err
	}

	to, old := n.addr, n.f.live[n.addr]

	for _, l := range next.NetworkCommonLinkConfigs() {
		for _, a := range l.Addresses() {
			to = a.Address().Addr().String()
		}
	}

	delete(n.f.live, n.addr)
	n.f.live[to] = cfg

	if !n.f.stuck {
		n.f.reverts = time.AfterFunc(revert, func() {
			n.f.mu.Lock()
			defer n.f.mu.Unlock()

			delete(n.f.live, to)
			n.f.live[n.addr] = old
		})
	}

	return nil
}

func (n *fakeNode) Apply(_ context.Context, cfg []byte) error {
	n.f.mu.Lock()
	defer n.f.mu.Unlock()

	*n.f.events = append(*n.f.events, "apply "+n.addr)

	if n.f.reverts != nil {
		n.f.reverts.Stop()
	}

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

func (n *fakeNode) Pull(context.Context, string) error { return n.upgrades("pull") }

func (n *fakeNode) Install(_ context.Context, image string) error {
	if err := n.upgrades("install"); err != nil {
		return err
	}

	n.f.mu.Lock()
	defer n.f.mu.Unlock()

	n.f.images = append(n.f.images, image)

	return nil
}

// upgrades is a step of an upgrade, which goes wrong if the test says so.
func (n *fakeNode) upgrades(step string) error {
	n.f.mu.Lock()
	defer n.f.mu.Unlock()

	*n.f.events = append(*n.f.events, step+" "+n.addr)

	if n.f.onStep != nil {
		return n.f.onStep(step)
	}

	return nil
}

func (n *fakeNode) Restart(ctx context.Context, powercycle bool) error {
	if err := errors.Join(n.upgrades("restart"), ctx.Err()); err != nil {
		return err
	}

	n.f.mu.Lock()
	defer n.f.mu.Unlock()

	n.f.powercycles = append(n.f.powercycles, powercycle)

	image := n.f.images[len(n.f.images)-1]
	n.f.version[n.addr] = image[strings.LastIndex(image, ":")+1:]
	n.f.boots[n.addr]++

	return nil
}

func (n *fakeNode) Extensions(context.Context) ([]string, error) {
	n.f.mu.Lock()
	defer n.f.mu.Unlock()

	return n.f.extensions[n.addr], nil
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

func (n *fakeNode) Restore(ctx context.Context, snapshot io.Reader) error {
	data, err := io.ReadAll(snapshot)
	if err != nil {
		return err
	}

	if err := n.Bootstrap(ctx); err != nil {
		return err
	}

	n.f.mu.Lock()
	defer n.f.mu.Unlock()

	(*n.f.events)[len(*n.f.events)-1] += " from " + string(data)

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

	common, err := filepath.Glob("../scaffold/files/machineconfig/common/*.yaml")
	if err != nil || len(common) == 0 {
		t.Fatalf("no machineconfig/common documents in the repo: %v", err)
	}

	for _, p := range common {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}

		f.files["machineconfig/common/"+filepath.Base(p)] = string(data)
	}

	for k, v := range extra {
		f.files[k] = v
	}

	f.repo = gittest.New(t, "sha256")
	f.repo.Commit("initial", f.files)

	dir, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	src := &source.Source{Dir: f.repo.Dir, Branch: "main"}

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
		if configs, err = renderAll(res, f.bundle, nil); err != nil {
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
func TestReinstall(t *testing.T) {
	f := synced(t)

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
	f.repo.Commit("our own installer", f.files)

	if a := actions(f.plan(t)); a["node-1"] != plan.ActionReinstall {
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
		"pull 192.0.2.11", "gates", `patch node-1 {"spec":{"unschedulable":true}}`, "evict app", "install 192.0.2.11", "restart 192.0.2.11",
		`patch node-1 {"spec":{"unschedulable":false}}`, "apply 192.0.2.11", "gates",
		"pull 192.0.2.12", "gates", `patch node-2 {"spec":{"unschedulable":true}}`, "evict other", "install 192.0.2.12", "restart 192.0.2.12",
		`patch node-2 {"spec":{"unschedulable":false}}`, "apply 192.0.2.12", "gates",
	}
	if !slices.Equal(f.events, want) {
		t.Fatalf("events\n%s\nwant\n%s", strings.Join(f.events, "\n"), strings.Join(want, "\n"))
	}

	if _, err := kube.CoreV1().Pods("default").Get(context.Background(), "cilium", metav1.GetOptions{}); err != nil {
		t.Fatal("the DaemonSet pod was evicted")
	}

	if want := "registry.example.com/talos/installer/" + emptySchematic + ":v1.14.7"; f.machines.images[0] != want || f.machines.version["192.0.2.11"] != "v1.14.7" {
		t.Fatalf("reinstalled with %v, want %s", f.machines.images, want)
	}

	if a := actions(f.plan(t)); a["node-1"] != plan.ActionNone || a["node-2"] != plan.ActionNone {
		t.Fatalf("after upgrade: %v", a)
	}
}

// A new version of Talos is one install for each machine, also if the installer changes with it.
func TestUpgrade(t *testing.T) {
	f := synced(t)
	f.repo.Commit("new version and installer", map[string]string{
		testdocs.ClusterPath: testdocs.Cluster("https://192.0.2.10:6443", "v1.14.8", "installer: registry.example.com/talos/installer"),
	})

	f.events = nil

	if ro, _, err := f.sync(t); err != nil || ro.Phase != state.PhaseDone {
		t.Fatalf("rollout %+v: %v", ro, err)
	}

	want := []string{
		"pull 192.0.2.11", "gates", "install 192.0.2.11", "restart 192.0.2.11", "apply 192.0.2.11", "gates",
		"pull 192.0.2.12", "gates", "install 192.0.2.12", "restart 192.0.2.12", "apply 192.0.2.12", "gates",
	}
	if !slices.Equal(f.events, want) {
		t.Fatalf("events %q, want %q", f.events, want)
	}

	image := "registry.example.com/talos/installer/" + emptySchematic + ":v1.14.8"
	if !slices.Equal(f.machines.images, []string{image, image}) || f.machines.version["192.0.2.12"] != "v1.14.8" {
		t.Fatalf("upgraded with %v, want %s", f.machines.images, image)
	}

	if p := f.inspect(t); p.Changes() {
		t.Fatalf("after the upgrade: %+v", p.Machines)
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

	files := map[string]string{"machineconfig/common/zz-sysctl.yaml": "apiVersion: v1alpha1\nkind: SysctlConfig\nparams:\n  net.ipv4.tcp_keepalive_time: \"601\"\n"}
	f.repo.Commit("sysctl", files)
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

// A sync for some of the machines leaves the others as they are, and in the plan: also one
// that doesn't answer, and one that git no longer lists. The commit counts as applied once
// the last of them has it.
func TestOnly(t *testing.T) {
	f := newFixture(t, nil)
	f.machines.live["192.0.2.11"] = nil
	f.machines.live["192.0.2.12"] = nil

	if _, _, err := f.sync(t); err != nil {
		t.Fatal(err)
	}

	first := f.stored(t).Applied.Commit

	f.repo.Commit("sysctl", map[string]string{"machineconfig/common/zz-sysctl.yaml": "apiVersion: v1alpha1\nkind: SysctlConfig\nparams:\n  net.ipv4.tcp_keepalive_time: \"601\"\n"})
	delete(f.machines.live, "192.0.2.11")
	f.machines.applies = nil
	f.runner.Only = []string{"node-2"}

	ro, _, err := f.sync(t)
	if err != nil || ro.Phase != state.PhaseDone || !slices.Equal(ro.Done, []string{"node-2"}) {
		t.Fatalf("rollout %+v: %v", ro, err)
	}

	if !slices.Equal(f.machines.applies, []string{"192.0.2.12"}) {
		t.Fatalf("applies %v", f.machines.applies)
	}

	if a := actions(f.plan(t)); a["node-1"] != plan.ActionApply || a["node-2"] != plan.ActionNone {
		t.Fatalf("after the sync for node-2: %v", a)
	}

	if st := f.stored(t); st.Applied.Commit != first {
		t.Fatal("the commit counts as applied, and node-1 doesn't have it")
	}

	// node-1 goes: for node-2 alone it stays recorded, for node-1 alone it is dropped, and
	// with that the head is applied.
	head := f.repo.Commit("node-1 is gone", map[string]string{testdocs.MachinesPath: testdocs.Machines(testdocs.Node2)})

	if _, _, err := f.sync(t); err != nil {
		t.Fatal(err)
	}

	if a := actions(f.plan(t)); a["node-1"] != plan.ActionRemove {
		t.Fatalf("after another sync for node-2: %v", a)
	}

	f.runner.Only = []string{"node-1"}

	if _, _, err := f.sync(t); err != nil {
		t.Fatal(err)
	}

	if st := f.stored(t); st.Applied.Commit != head || len(st.Machines) != 1 || st.Machines["node-2"].UUID == "" {
		t.Fatalf("after the sync for node-1: %+v", st)
	}
}

// A machine at another one's address (DHCP gave it that lease) is left alone: it isn't
// adopted as that one, nor given its config.
func TestOtherMachine(t *testing.T) {
	f := newFixture(t, nil)
	f.machines.live["192.0.2.11"] = nil
	f.machines.live["192.0.2.12"] = nil
	f.machines.uuids = map[string]string{"192.0.2.11": strings.ToUpper(testdocs.Node1.UUID), "192.0.2.12": testdocs.Node1.UUID}

	if ro, _, err := f.sync(t); err != nil || !slices.Equal(ro.Done, []string{"node-1"}) {
		t.Fatalf("rollout %+v: %v", ro, err)
	}

	f.machines.uuids["192.0.2.12"] = testdocs.Node2.UUID

	if ro, _, err := f.sync(t); err != nil || !slices.Equal(ro.Done, []string{"node-2"}) {
		t.Fatalf("rollout %+v: %v", ro, err)
	}

	f.repo.Commit("sysctl", map[string]string{"machineconfig/common/zz-sysctl.yaml": "apiVersion: v1alpha1\nkind: SysctlConfig\nparams:\n  net.ipv4.tcp_keepalive_time: \"601\"\n"})
	f.machines.uuids["192.0.2.12"] = testdocs.Node1.UUID
	f.machines.applies = nil

	if ro, _, err := f.sync(t); err == nil || !strings.Contains(ro.Error, "node-2: not reachable: another machine has its address") || !slices.Equal(f.machines.applies, []string{"192.0.2.11"}) {
		t.Fatalf("applied to %v, rollout %+v: %v", f.machines.applies, ro, err)
	}
}

func TestPaused(t *testing.T) {
	f := newFixture(t, nil)

	if ro, _, err := f.sync(t); err != nil || ro.Phase != state.PhaseDone {
		t.Fatalf("applied: %+v %v", ro, err)
	}

	f.events = nil

	f.repo.Commit("paused", map[string]string{testdocs.RolloutPath: testdocs.Rollout("paused: true\nreadyFor: 20ms")})
	f.machines.live["192.0.2.11"] = []byte("old")

	if ro, _, err := f.sync(t); err != nil || ro.Phase != state.PhasePaused || len(f.events) != 0 {
		t.Fatalf("paused: %+v %v %v", ro, err, f.events)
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
	f.repo.Commit("our own installer", f.files)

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

// emptySchematic is the ID of the schematic with nothing in it.
const emptySchematic = "376567988ad370138ad8b2698212367b8edcb69b5fd68c80be1f2ec7d603b4ba"

// A new endpoint changes the issuer that the API server accepts tokens from. A sync stops
// before it locks the cluster's pods out, and goes on once the old one is still named.
func TestEndpointMoves(t *testing.T) {
	f := newFixture(t, map[string]string{testdocs.ClusterPath: testdocs.Cluster("https://192.0.2.10:6443", "v1.15.0")})
	f.machines.live["192.0.2.11"] = nil
	f.machines.live["192.0.2.12"] = nil

	if _, _, err := f.sync(t); err != nil {
		t.Fatal(err)
	}

	f.events = nil
	f.repo.Commit("another endpoint", map[string]string{testdocs.ClusterPath: testdocs.Cluster("https://192.0.2.9:6443", "v1.15.0")})

	ro, _, err := f.sync(t)
	if err == nil || !strings.Contains(ro.Error, "node-1: apply: this config changes the issuer of the pods' tokens") || !slices.Equal(f.events, []string{"gates"}) {
		t.Fatalf("the pods' tokens: %v, rollout %+v: %v", f.events, ro, err)
	}

	f.repo.Commit("keep the issuer", map[string]string{"machineconfig/controlplane/issuer.yaml": "apiVersion: v1alpha1\nkind: KubeServiceAccountConfig\nissuer:\n  issuerURL: https://192.0.2.10:6443\n"})

	if ro, _, err := f.sync(t); err != nil || !slices.Equal(ro.Done, []string{"node-1", "node-2"}) {
		t.Fatalf("with the old issuer: rollout %+v: %v", ro, err)
	}
}

// renderAll renders every listed machine with the cluster's real secrets: the bundle, and
// the secret documents that come with it (registry logins).
func renderAll(res *plan.Result, bundle *secrets.Bundle, secretDocs []render.Document) (map[string][]byte, error) {
	out := map[string][]byte{}

	for _, m := range res.Inventory.Machines {
		cfg, err := RenderMachine(res, bundle, secretDocs, m.Name, "")
		if err != nil {
			return nil, err
		}

		out[m.Name] = cfg
	}

	return out, nil
}
