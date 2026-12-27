package main

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/vehagn/thyra/thyra/gates"
	"github.com/vehagn/thyra/thyra/state"
	"github.com/vehagn/thyra/thyra/ui"
)

// askSync is thyra sync with answers to its question, and returns what it says.
func (l *lab) askSync(yes, rewritten bool, answers string, machines ...string) (*state.Rollout, string, error) {
	l.t.Helper()

	out := captureUI(l.t)
	opts := l.bootstrapper("thyra sync").opts
	q := &syncQuestion{p: &ui.Prompter{In: bufio.NewReader(strings.NewReader(answers)), Out: io.Discard, TTY: true, Yes: yes},
		opts: opts, rewritten: rewritten, wait: ui.Begin("Asking")}

	ro, err := syncHead(context.Background(), opts, syncOptions{machines: machines, approve: q.approve, log: slog.New(slog.DiscardHandler)})

	return ro, out.String(), err
}

func (l *lab) wantHolds(what, text string, parts ...string) {
	l.t.Helper()

	for _, p := range parts {
		if !strings.Contains(text, p) {
			l.t.Errorf("%s doesn't have %q:\n%s", what, p, text)
		}
	}
}

// A sync shows what it does and asks, and names what git has that it leaves out.
func TestSyncAsks(t *testing.T) {
	l := newRunningCluster(t, false, 2, 1)
	was := string(l.machines[0].config)

	l.write("machineconfig/common/zz.yaml", "apiVersion: v1alpha1\nkind: SysctlConfig\nparams:\n  vm.swappiness: \"10\"\n")

	if ro, out, err := l.askSync(false, false, ""); err != nil || len(ro.Done) != 0 || strings.Contains(out, "node-1") {
		t.Fatalf("nothing is committed: %+v, %v\n%s", ro, err, out)
	}

	l.git("add", "-A")
	l.git("commit", "-qm", "less swapping")
	l.write("machineconfig/common/more.yaml", "")

	_, out, err := l.askSync(false, false, "d\nn\n")
	if err == nil || err.Error() != errNoOK.Error() || string(l.machines[0].config) != was {
		t.Fatalf("a no: %v", err)
	}

	l.wantHolds("the question", out, "less swapping", "node-1   control plane  new config\n", "node-2   worker         new config\n",
		"machineconfig/common/more.yaml has uncommitted changes", `+    vm.swappiness: "10"`)

	if strings.Contains(out, l.keys.Cluster.Secret) {
		t.Error("the diff has the cluster's secret")
	}

	ro, _, err := l.askSync(false, false, "y\n", "node-1")
	if err != nil || strings.Join(ro.Done, " ") != "node-1" || !strings.Contains(string(l.machines[0].config), "vm.swappiness") {
		t.Fatalf("node-1 alone: %+v, %v", ro, err)
	}

	// The other one doesn't answer: nothing starts, and who can go on is named.
	l.machines[1].off = true

	_, _, err = l.askSync(true, false, "")
	if err == nil {
		t.Fatal("it synced a machine that is off")
	}

	l.wantHolds("the error", err.Error(), "there's a change for node-2 in git, but it doesn't answer", "Nothing has changed", "thyra sync node-1")
}

// An amended commit isn't what was synced: that takes a yes of its own.
func TestSyncAmended(t *testing.T) {
	l := newRunningCluster(t, false, 1, 1)
	l.sync()
	l.write("machineconfig/common/zz.yaml", "apiVersion: v1alpha1\nkind: SysctlConfig\nparams:\n  vm.swappiness: \"10\"\n")
	l.git("add", "-A")
	l.git("commit", "-q", "--amend", "--no-edit")

	if _, _, err := l.askSync(true, false, ""); err == nil || !strings.Contains(err.Error(), "--rewritten") {
		t.Fatalf("--yes alone: %v", err)
	}

	_, out, err := l.askSync(false, false, "\n")
	if err == nil {
		t.Fatal("Enter is a no here")
	}

	l.wantHolds("the question", out, "The last synced commit", "amended")

	if ro, _, err := l.askSync(true, true, ""); err != nil || len(ro.Done) != 1 {
		t.Fatalf("--rewritten: %+v, %v", ro, err)
	}

	if ro, _, err := l.askSync(false, false, ""); err != nil || len(ro.Done) != 0 {
		t.Fatalf("after that: %+v, %v", ro, err)
	}
}

// A machine that came up without an extension is told of, and only reinstalled by a sync that
// asks.
func TestSyncInBackground(t *testing.T) {
	t.Parallel()

	l := newRunningCluster(t, false, 1, 1)
	l.edit("machineconfig/machines/node-1.yaml", "  role: controlplane\n", "  role: controlplane\n  extensions: [siderolabs/i915]\n")
	l.git("commit", "-qam", "a GPU for node-1")

	if err := l.bootstrapper("thyra node add").syncOnly(context.Background(), nil); err == nil ||
		!strings.Contains(err.Error(), "node-1 needs a new install of Talos (") {
		t.Fatal(err)
	}
}

// A new version of Talos in git upgrades the machines, and one of Kubernetes doesn't: that is said,
// and not left to be found out.
func TestSyncUpgrades(t *testing.T) {
	l := newRunningCluster(t, false, 2, 1)
	l.edit("machineconfig/cluster.yaml", "version: v1.15.0", "version: v1.15.1")
	l.edit("machineconfig/cluster.yaml", "kubernetesVersion: v1.35.2", "kubernetesVersion: v1.36.0")
	l.git("commit", "-qam", "a new Talos and Kubernetes")

	ro, out, err := l.askSync(false, false, "y\n")
	if err != nil || strings.Join(ro.Done, " ") != "node-1 node-2" || l.machines[0].talos != "v1.15.1" || l.machines[1].talos != "v1.15.1" {
		t.Fatalf("%+v, %v\n%s", ro, err, out)
	}

	l.wantHolds("the question", out, "node-1   control plane  upgrade  Talos v1.15.0 → v1.15.1. ",
		"To upgrade or reinstall a machine, we first move its pods",
		"node-1 and node-2 are running another version of Kubernetes than the one in cluster.yaml")

	if ro, out, err := l.askSync(false, false, ""); err != nil || len(ro.Done) != 0 {
		t.Fatalf("after that: %+v, %v\n%s", ro, err, out)
	}
}

// tuppr would move the machines back to the version that it has.
func TestSyncBesideTuppr(t *testing.T) {
	t.Parallel()

	kinds := map[schema.GroupVersionResource]string{{Group: "tuppr.home-operations.com", Version: "v1alpha1", Resource: "talosupgrades"}: "TalosUpgradeList"}
	theirs := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "tuppr.home-operations.com/v1alpha1", "kind": "TalosUpgrade", "metadata": map[string]any{"name": "talos"},
	}}

	if err := checkTuppr(t.Context(), &gates.Checker{Dynamic: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), kinds)}); err != nil {
		t.Errorf("without a TalosUpgrade: %v", err)
	}

	err := checkTuppr(t.Context(), &gates.Checker{Dynamic: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), kinds, theirs)})
	if err == nil || !strings.Contains(err.Error(), "its TalosUpgrade (talos). Delete that first") {
		t.Errorf("with one: %v", err)
	}
}

func TestStatus(t *testing.T) {
	t.Parallel()

	l := newRunningCluster(t, false, 2, 1)
	l.machines[1].off, l.broken = true, "nodes"

	opts := l.bootstrapper("thyra status").opts

	k, err := opts.look(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()

	st, err := k.planner.State.Load()
	if err != nil {
		t.Fatal(err)
	}

	var out, planned strings.Builder

	printStatus(&out, k, st, k.nodes(context.Background()))
	printPlan(&planned, k.res.Plan, false)
	l.wantHolds("status", out.String(), "last commit  ", "last sync    ", "node-2   worker         192.0.2.102  no answer", "nodes  no   broken", "All the machines that answer are in sync")
	l.wantHolds("plan", planned.String(), "node-2   worker         nothing?  doesn't answer: ")
}
