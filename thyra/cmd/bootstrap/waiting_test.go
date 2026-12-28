package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"k8s.io/client-go/kubernetes/fake"

	"github.com/vehagn/thyra/thyra/enrol"
	"github.com/vehagn/thyra/thyra/internal/clusterdir"
	"github.com/vehagn/thyra/thyra/internal/testdocs"
	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/state"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// A new cluster of a control plane and a worker, with static addresses: every question
// comes while the disks are untouched, and then each machine installs once, on its own disk.
func TestBootstrapNewMachines(t *testing.T) {
	t.Parallel()

	l := newLab(t, true, 2)

	b, err := l.run([]string{"node-1", "node-2"}, commitCluster,
		theKingston, fromTheList, nameLAN, nameCeph, "192.0.2.11/24", "", "",
		"192.0.2.12/24", "", "",
		everyExtension, noWatchdog, wipe, commitMachines)
	if err != nil {
		t.Fatal(err)
	}

	l.wantInstalled()

	if got := strings.Split(strings.TrimSpace(l.git("log", "--format=%s")), "\n"); !slices.Equal(got, []string{"feat(home): add node-1 and node-2", "feat(home): add the cluster's config"}) {
		t.Errorf("commits: %q", got)
	}

	if got := b.inv.Cluster.Endpoint; got != "https://192.0.2.11:6443" {
		t.Errorf("endpoint %s, want node-1's static address", got)
	}

	for i, want := range []render.Machine{
		{Name: "node-1", Role: render.RoleControlPlane, UUID: uuid1, Address: "192.0.2.11"},
		{Name: "node-2", Role: render.RoleWorker, UUID: uuid2, Address: "192.0.2.12"},
	} {
		m, ok := b.inv.Machine(want.Name)
		if !ok || m.Role != want.Role || m.UUID != want.UUID || m.Address != want.Address || m.TokenSHA256 != enrol.HashToken(l.machines[i].token) {
			t.Errorf("%s: %+v", want.Name, m)
		}

		if got := l.machines[i].address; got != want.Address {
			t.Errorf("%s is at %s, want %s", want.Name, got, want.Address)
		}
	}

	if got := b.inv.Spec.Talos.Schematic.Customization.SystemExtensions.OfficialExtensions; !slices.Contains(got, "siderolabs/intel-ucode") {
		t.Errorf("cluster.yaml's extensions: %v", got)
	}

	// Again: nothing to ask, to install or to commit.
	if _, err := l.run([]string{"node-1", "node-2"}); err != nil {
		t.Fatal(err)
	}

	l.wantInstalled()
}

// Without a yes nothing is wiped and no Machine is written. The next run asks about the same
// machines again, also about one that was switched off and on in between.
func TestBootstrapGoesOnWithWaitingMachines(t *testing.T) {
	t.Parallel()

	l := newLab(t, false, 2)
	names := []string{"node-1", "node-2"}

	_, err := l.run(names, commitCluster, theKingston, fromTheList, nameLAN, nameCeph, everyExtension, noWatchdog, "n")
	if err == nil || !strings.Contains(err.Error(), "No disk has been touched") {
		t.Fatalf("err %v", err)
	}

	for _, m := range l.machines {
		if len(m.wiped) > 0 {
			t.Fatalf("wiped %v without a yes", m.wiped)
		}
	}

	if files, _ := filepath.Glob(filepath.Join(l.dir, "machineconfig/machines/*.yaml")); len(files) > 0 {
		t.Errorf("written without a yes: %v", files)
	}

	l.restart(l.machines[1])

	// Go on with them, commit what the first run settled, no watchdog, wipe, commit.
	if _, err := l.run(nil, "y", "y", noWatchdog, wipe, commitMachines); err != nil {
		t.Fatal(err)
	}

	l.wantInstalled()
}

// A bootstrap that stops once the machines are in git has nothing left to ask: the next one
// hands them their configs if they haven't got them, also after they were switched off and on.
func TestBootstrapHandsOverLater(t *testing.T) {
	t.Parallel()

	for cut, restarts := range map[string]bool{"apply": true, "installed": false} {
		t.Run("cut at "+cut, func(t *testing.T) {
			l := newLab(t, false, 2)
			l.cut = cut

			_, err := l.run([]string{"node-1", "node-2"}, commitCluster,
				theKingston, fromTheList, nameLAN, nameCeph, everyExtension, noWatchdog, wipe, commitMachines)
			if !errors.Is(err, ui.ErrGiveUp) {
				t.Fatalf("err %v", err)
			}

			l.cut = ""

			if restarts {
				l.restart(l.machines[1])
			}

			if _, err := l.run(nil); err != nil {
				t.Fatal(err)
			}

			l.wantInstalled()
		})
	}
}

// reset does what thyra node reset --graceful=false --reboot does to a cluster of one machine:
// that is gone with it.
func (l *lab) reset(m *bootedMachine) {
	l.t.Helper()

	dir, err := state.Open(filepath.Join(l.dir, ".thyra", workspace.StateDir))
	if err != nil {
		l.t.Fatal(err)
	}

	if _, err := dir.Forget(m.name); err != nil {
		l.t.Fatal(err)
	}

	l.wipe(m)
}

// wipe is reset from the boot menu of the machine's ISO, which Thyra learns nothing of.
func (l *lab) wipe(m *bootedMachine) {
	l.t.Helper()

	l.kube, l.etcd = fake.NewClientset(), nil

	if err := (&labNode{labMachines: labMachines{l, l.keys}, address: m.address}).Reset(context.Background(), rollout.ResetOptions{WipeMode: "all", Reboot: true}); err != nil {
		l.t.Fatal(err)
	}
}

// The only control plane can't be replaced. Reset, it is where the next bootstrap starts a
// new cluster, with the Machine it has in git: only what that leaves open is asked.
func TestBootstrapStartsOver(t *testing.T) {
	t.Parallel()

	l := newCluster(t, true, 1, 1)
	head, m := l.git("rev-parse", "HEAD"), l.machines[0]

	l.reset(m)

	b, err := l.run(nil, noExtension, noWatchdog, wipe)
	if err != nil {
		t.Fatal(err)
	}

	if err := b.record(context.Background(), nil); err != nil {
		t.Fatal(err)
	}

	l.wantInstalled()
	l.wantNodes([]string{"node-1"}, []string{"node-1"})
	l.wantPlan(map[string]string{"node-1": plan.ActionNone})

	if got := l.git("rev-parse", "HEAD"); got != head || m.address != "192.0.2.11" {
		t.Errorf("HEAD is %s, was %s; node-1 is at %s", got, head, m.address)
	}
}

// Thyra still knows a machine that was wiped from its ISO's boot menu as it was before, whether
// you take it out of git or not. Once a bootstrap has installed it again, with another schematic
// here, nothing is left to do for a sync.
func TestBootstrapAfterAWipeFromTheBootMenu(t *testing.T) {
	t.Parallel()

	for _, listed := range []bool{true, false} {
		t.Run(fmt.Sprintf("in git: %t", listed), func(t *testing.T) {
			l := newCluster(t, true, 1, 1)
			l.wipe(l.machines[0])

			var answers []string

			if listed {
				b := l.bootstrapper("thyra bootstrap", "") // it's just turned off
				if err := b.reload(); err != nil {
					t.Fatal(err)
				}

				if names, err := b.comeBack(context.Background(), nil, true); err != nil || len(names) > 0 {
					t.Fatalf("%v comes back without a yes: %v", names, err)
				}

				answers = []string{"y"}
			} else {
				l.git("rm", "-q", "machineconfig/machines/node-1.yaml")
				l.git("commit", "-qm", "start over")

				answers = []string{"192.0.2.11/24", "", ""}
			}

			b, err := l.run([]string{"node-1"}, append(answers, everyExtension, noWatchdog, wipe, commitMachines)...)
			if err != nil {
				t.Fatal(err)
			}

			if err := b.record(context.Background(), nil); err != nil {
				t.Fatal(err)
			}

			l.wantInstalled()
			l.wantPlan(map[string]string{"node-1": plan.ActionNone})
		})
	}
}

// What git says of a machine may not settle its disk: it was enrolled by a selector that
// picks two. Talos would wipe the first of them, so this is asked as for a new machine, also
// by a run after one that wiped nothing, and then with what git says by now.
func TestBootstrapSettlesWhatGitLeavesOpen(t *testing.T) {
	t.Parallel()

	l := newCluster(t, false, 1, 1)
	m := l.machines[0]

	l.edit("machineconfig/common/install.yaml", ` && disk.model == "KINGSTON SEDC2000BYM8240G"`, "")
	l.git("commit", "-qam", "any NVMe disk")

	l.reset(m)
	m.dhcp = "192.0.2.150" // its lease is another one now
	l.restart(m)

	if _, err := l.run(nil, theKingston, noExtension, noWatchdog, "n"); err == nil || !strings.Contains(err.Error(), "No disk has been touched") {
		t.Fatalf("without a yes: %v", err)
	}

	if len(m.wiped) > 0 {
		t.Fatalf("wiped %v without a yes", m.wiped)
	}

	l.edit("machineconfig/machines/node-1.yaml", "spec:\n", "spec:\n  extensions: [siderolabs/i915]\n")

	// Go on with it, commit what the first run settled, no more extensions, no watchdog.
	b, err := l.run(nil, "y", "y", noExtension, noWatchdog, wipe, commitMachines)
	if err != nil {
		t.Fatal(err)
	}

	l.wantInstalled()

	if got := l.git("log", "-2", "--format=%s"); got != "chore(home): reinstall node-1\nchore(home): update the cluster's config\n" {
		t.Errorf("commits: %q", got)
	}

	if d := l.machineDoc("node-1"); d.Address != "192.0.2.150" || !slices.Equal(d.Extensions, []string{"siderolabs/i915"}) {
		t.Errorf("node-1 is %+v", d)
	}

	if got := b.inv.Cluster.Endpoint; got != "https://192.0.2.150:6443" {
		t.Errorf("the endpoint is %s", got)
	}

	// Again: nothing to ask.
	if _, err := l.run(nil); err != nil {
		t.Fatal(err)
	}
}

// "No" forgets the machines that wait: they are new again, once they ask. A machine whose
// name another one got meanwhile is forgotten without a question.
func TestResumeForgets(t *testing.T) {
	t.Parallel()

	l := newLab(t, false, 2)

	if _, err := l.run([]string{"node-1", "node-2"}, commitCluster, theKingston, fromTheList, nameLAN, nameCeph, everyExtension, noWatchdog, "n"); err == nil {
		t.Fatal("went on without a yes")
	}

	docs := testdocs.Machines(testdocs.M{Name: "node-2", Role: render.RoleWorker, UUID: "another"})
	if err := os.WriteFile(filepath.Join(l.dir, "machineconfig/machines/node-2.yaml"), []byte(docs), 0o644); err != nil {
		t.Fatal(err)
	}

	b := l.bootstrapper("thyra bootstrap", "n")
	if err := clusterdir.SetEndpoint(b.w.ClusterDir(render.ClusterFile), "https://192.0.2.10:6443"); err != nil {
		t.Fatal(err)
	}

	if err := b.reload(); err != nil {
		t.Fatal(err)
	}

	if err := b.resume(); err != nil {
		t.Fatal(err)
	}

	if len(b.waiting) > 0 || !slices.Equal(b.missing([]string{"node-1", "node-2"}), []string{"node-1"}) {
		t.Errorf("waiting %v, missing %v", b.waiting, b.missing([]string{"node-1", "node-2"}))
	}

	if left, _ := filepath.Glob(b.w.File(workspace.WaitingDir, "*")); len(left) > 0 {
		t.Errorf("kept %v", left)
	}
}
