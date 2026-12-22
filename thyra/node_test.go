package main

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	talosconfig "github.com/siderolabs/talos/pkg/machinery/client/config"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/state"
	"github.com/vehagn/thyra/thyra/workspace"
)

// node runs one of the node commands, with the answers it gets. No answer may be left over
// when it goes well.
func (l *lab) node(cmd string, answers []string, run func(context.Context, *bootstrapper) error) error {
	l.t.Helper()

	b := l.bootstrapper("thyra node "+cmd, answers...)
	b.o.controlPlanes = 0

	if err := b.reload(); err != nil {
		return err
	}

	if err := run(context.Background(), b); err != nil {
		return err
	}

	l.wantAnswered(b)

	return nil
}

func (l *lab) add(names []string, answers ...string) error {
	l.t.Helper()

	return l.node("add", answers, func(ctx context.Context, b *bootstrapper) error { return b.add(ctx, names) })
}

// switchOn adds a machine to the lab, which asks Thyra for a config.
func (l *lab) switchOn(m *bootedMachine) *bootedMachine {
	l.machines = append(l.machines, m)
	l.ask()

	return m
}

// wantNodes checks which nodes Kubernetes has, and which members etcd.
func (l *lab) wantNodes(nodes, etcd []string) {
	l.t.Helper()

	list, err := l.kube.CoreV1().Nodes().List(context.Background(), metav1.ListOptions{})
	if err != nil {
		l.t.Fatal(err)
	}

	var have []string
	for _, n := range list.Items {
		have = append(have, n.Name)
	}

	if !slices.Equal(have, nodes) {
		l.t.Errorf("Kubernetes has %v, want %v", have, nodes)
	}

	if members := slices.Sorted(slices.Values(l.etcd)); !slices.Equal(members, etcd) {
		l.t.Errorf("etcd has %v, want %v", members, etcd)
	}
}

// wantPlan checks what thyra plan makes of the machines.
func (l *lab) wantPlan(want map[string]string) {
	l.t.Helper()

	opts := &gitOptions{repo: l.dir, branch: "main", path: "machineconfig", stateDir: filepath.Join(l.dir, ".thyra", workspace.StateDir)}

	planner, err := opts.planner(context.Background())
	if err != nil {
		l.t.Fatal(err)
	}
	defer planner.Source.Close()

	res, err := planner.Make(context.Background())
	if err != nil {
		l.t.Fatal(err)
	}
	defer res.Cleanup()

	have := map[string]string{}
	for _, m := range res.Plan.Machines {
		have[m.Name] = m.Action
	}

	if !maps.Equal(have, want) || res.Plan.Phase == state.PhaseRefused {
		l.t.Errorf("the plan is %v (%s %s), want %v", have, res.Plan.Phase, res.Plan.Error, want)
	}
}

// A machine joins a running cluster alone: what git has for another one waits for thyra
// sync.
func TestNodeAdd(t *testing.T) {
	l := newCluster(t, false, 1, 1)
	before := bytes.Clone(l.machines[0].config)

	l.write("machineconfig/common/motd.yaml", "machine:\n  sysctls:\n    kernel.panic: \"10\"\n")
	l.git("add", ".")
	l.git("commit", "-qm", "a change for every machine")

	l.switchOn(l.machine("node-2", uuid2, "192.0.2.102"))

	const worker = "" // the default: with two control planes etcd stops when either does

	if err := l.add([]string{"node-2"}, worker, noExtension, wipe, commitMachines); err != nil {
		t.Fatal(err)
	}

	l.wantInstalled()
	l.wantNodes([]string{"node-1", "node-2"}, []string{"node-1"})
	l.wantPlan(map[string]string{"node-1": plan.ActionApply, "node-2": plan.ActionNone})

	if !bytes.Equal(l.machines[0].config, before) {
		t.Error("node-1 got a new config")
	}

	if got := l.git("log", "-1", "--format=%s"); got != "thyra node add: enrol node-2\n" {
		t.Errorf("commit %q", got)
	}

	// Again: it is there.
	if err := l.add([]string{"node-2"}); err != nil {
		t.Fatal(err)
	}
}

// Two machines become control planes three and two. The run is cut off before they get their
// configs, and the next one goes on without a question.
func TestNodeAddControlPlanes(t *testing.T) {
	l := newCluster(t, true, 1, 1)
	l.switchOn(l.machine("node-2", uuid2, "192.0.2.102"))
	l.switchOn(l.machine("node-3", testUUID, "192.0.2.103"))

	names := []string{"node-2", "node-3"}

	l.broken = "etcd"
	if err := l.add(names, "3"); err == nil || !strings.Contains(err.Error(), "etcd isn't healthy, so no control plane can join it: broken") {
		t.Fatalf("with a broken etcd: %v", err)
	}

	l.broken, l.cut = "", "apply"
	if err := l.add(names, "3", noExtension, noExtension, "192.0.2.12/24", "", "", "192.0.2.13/24", "", "", wipe, commitMachines); !errors.Is(err, errStop) {
		t.Fatalf("cut off: %v", err)
	}

	l.cut = ""
	if err := l.add(names); err != nil {
		t.Fatal(err)
	}

	l.wantInstalled()
	l.wantNodes([]string{"node-1", "node-2", "node-3"}, []string{"node-1", "node-2", "node-3"})
	l.wantPlan(map[string]string{"node-1": plan.ActionNone, "node-2": plan.ActionNone, "node-3": plan.ActionNone})

	cfg, err := talosconfig.Open(filepath.Join(l.dir, ".thyra", workspace.TalosConfig))
	if err != nil {
		t.Fatal(err)
	}

	if got := cfg.Contexts[cfg.Context].Endpoints; !slices.Equal(got, []string{"192.0.2.11", "192.0.2.12", "192.0.2.13"}) {
		t.Errorf("the talosconfig's endpoints: %v", got)
	}
}

// The list has what each machine runs, also when one doesn't answer, and a node that git
// doesn't have.
func TestNodeList(t *testing.T) {
	l := newCluster(t, false, 2, 1)
	l.machines[1].off = true

	stray := l.kubeNode("node-9", "192.0.2.109", false)
	stray.Status.Conditions, stray.Spec.Unschedulable = nil, true

	if _, err := l.kube.CoreV1().Nodes().Create(context.Background(), stray, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	got, err := listNodes(context.Background(), l.bootstrapper("thyra node list").opts)
	if err != nil {
		t.Fatal(err)
	}

	want := []listedNode{
		{Name: "node-1", Role: "controlplane", Address: "192.0.2.101", Talos: "v1.15.0", Kubernetes: "v1.35.2", State: "Ready", Plan: "none"},
		{Name: "node-2", Role: "worker", Address: "192.0.2.102", Kubernetes: "v1.35.2", State: "Ready", Plan: "none"},
		{Name: "node-9", Role: "worker", Address: "192.0.2.109", Kubernetes: "v1.35.2", State: "NotReady, cordoned"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("got\n%+v\nwant\n%+v", got, want)
	}

	var table strings.Builder

	writeNodes(&table, got)

	if want := `
MACHINE  ROLE          ADDRESS      TALOS      KUBERNETES  NODE                SYNC
node-1   controlplane  192.0.2.101  v1.15.0    v1.35.2     Ready               none
node-2   worker        192.0.2.102  no answer  v1.35.2     Ready               none
node-9   worker        192.0.2.109  no answer  v1.35.2     NotReady, cordoned  not in git
`; "\n"+table.String() != want {
		t.Errorf("got\n%swant%s", table.String(), want)
	}
}
