package main

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/vehagn/thyra/thyra/state"
)

// askSync is thyra sync with answers to its question, and returns what it says.
func (l *lab) askSync(yes, rewritten bool, answers string, machines ...string) (*state.Rollout, string, error) {
	l.t.Helper()

	out := captureUI(l.t)
	opts := l.bootstrapper("thyra sync").opts
	q := &syncQuestion{p: &prompter{in: bufio.NewReader(strings.NewReader(answers)), out: io.Discard, tty: true, yes: yes},
		opts: opts, rewritten: rewritten, wait: begin("Asking")}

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

	l.wantHolds("the question", out, "the last synced commit", "amended")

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
	l := newRunningCluster(t, false, 1, 1)
	l.edit("machineconfig/machines/node-1.yaml", "  role: controlplane\n", "  role: controlplane\n  extensions: [siderolabs/i915]\n")
	l.git("commit", "-qam", "a GPU for node-1")

	if err := l.bootstrapper("thyra node add").syncOnly(context.Background(), nil); err == nil ||
		!strings.Contains(err.Error(), "node-1 has to be reinstalled (") {
		t.Fatal(err)
	}
}

// A new version in git doesn't upgrade a machine that runs: that is said, and not left to be found out.
func TestNewTalosVersion(t *testing.T) {
	l := newRunningCluster(t, false, 1, 1)
	l.edit("machineconfig/cluster.yaml", "version: v1.15.0", "version: v1.15.1")
	l.git("commit", "-qam", "a new Talos")

	_, out, err := l.askSync(false, false, "n\n")
	if err == nil {
		t.Fatal("it didn't ask")
	}

	l.wantHolds("the question", out, "node-1   control plane  new config  it's running Talos v1.15.0 instead of v1.15.1, which tuppr takes care of",
		"node-1 is running another version of Talos or Kubernetes than the one in cluster.yaml")
}

func TestStatus(t *testing.T) {
	l := newRunningCluster(t, false, 2, 1)
	l.machines[1].off, l.broken = true, "nodes"

	opts := l.bootstrapper("thyra status").opts

	k, err := opts.look(context.Background(), "")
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
