package bootstrap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	talosconfig "github.com/siderolabs/talos/pkg/machinery/client/config"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/cmd/cluster"
	"github.com/vehagn/thyra/thyra/cmd/images"
	"github.com/vehagn/thyra/thyra/internal/clusterdir"
	"github.com/vehagn/thyra/thyra/internal/testdocs"
	"github.com/vehagn/thyra/thyra/internal/testkit"
	"github.com/vehagn/thyra/thyra/netdocs"
	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// node runs one of the node commands, with the answers it gets. No answer may be left over
// when it goes well.
func (l *lab) node(cmd string, answers []string, run func(context.Context, *bootstrapper) error) error {
	l.t.Helper()

	b := l.bootstrapper("thyra node "+cmd, answers...)
	b.o.ControlPlaneNodes = 0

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

func (l *lab) remove(name string, answers ...string) error {
	l.t.Helper()

	return l.node("remove", answers, func(ctx context.Context, b *bootstrapper) error { return b.remove(ctx, name) })
}

func (l *lab) replace(name string, answers ...string) error {
	l.t.Helper()

	return l.node("replace", answers, func(ctx context.Context, b *bootstrapper) error { return b.replace(ctx, name) })
}

// switchOn adds a machine to the lab, which asks Thyra for a config.
func (l *lab) switchOn(m *bootedMachine) *bootedMachine {
	l.machines = append(l.machines, m)
	l.ask()

	return m
}

// machineDoc is the Machine of name in git's checkout.
func (l *lab) machineDoc(name string) render.Machine {
	l.t.Helper()

	inv, err := render.LoadInventory(filepath.Join(l.dir, "machineconfig"))
	if err != nil {
		l.t.Fatal(err)
	}

	m, ok := inv.Machine(name)
	if !ok {
		l.t.Fatalf("no Machine %s", name)
	}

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

	planner, err := (&cluster.Checkout{Workspace: testkit.NewWorkspace(l.t, l.dir, "main")}).Planner()
	if err != nil {
		l.t.Fatal(err)
	}

	res, err := planner.Make(context.Background())
	if err != nil {
		l.t.Fatal(err)
	}
	defer res.Cleanup()

	have := map[string]string{}
	for _, m := range res.Plan.Machines {
		have[m.Name] = m.Action
	}

	if !maps.Equal(have, want) {
		l.t.Errorf("the plan is %v (%s), want %v", have, res.Plan.Phase, want)
	}
}

// A machine joins a running cluster alone: what git has for another one waits for thyra
// sync.
func TestNodeAdd(t *testing.T) {
	t.Parallel()

	l := newCluster(t, false, 1, 1)
	before := bytes.Clone(l.machines[0].config)

	l.write("machineconfig/common/motd.yaml", "machine:\n  sysctls:\n    kernel.panic: \"10\"\n")
	l.git("add", ".")
	l.git("commit", "-qm", "a change for every machine")

	l.switchOn(l.machine("node-2", uuid2, "192.0.2.102"))
	l.kubernetes = "v1.35.4" // tuppr has upgraded it, and cluster.yaml says v1.35.2

	const (
		worker  = "" // the default: with two control plane nodes etcd stops when either does
		message = "feat(home): node-2, for the attic"
	)

	if err := l.add([]string{"node-2"}, worker, likeTheOthers, noExtension, wipe, message); err != nil {
		t.Fatal(err)
	}

	l.wantInstalled()
	l.wantNodes([]string{"node-1", "node-2"}, []string{"node-1"})
	l.wantPlan(map[string]string{"node-1": plan.ActionApply, "node-2": plan.ActionNone})

	if c := l.machines[1].config; !bytes.Contains(c, []byte("kubelet:v1.35.4")) || bytes.Contains(c, []byte("v1.35.2")) {
		t.Errorf("node-2 doesn't get the version of Kubernetes that the cluster runs:\n%s", c)
	}

	if !bytes.Equal(l.machines[0].config, before) {
		t.Error("node-1 got a new config")
	}

	if got := l.git("log", "-1", "--format=%s"); got != message+"\n" {
		t.Errorf("commit %q", got)
	}

	// Again: it is there.
	if err := l.add([]string{"node-2"}); err != nil {
		t.Fatal(err)
	}
}

// The node commands stop before they do anything where the cluster's config isn't what git has on
// the branch Thyra follows, or another command is changing the cluster.
func TestNodeCommandsRefuse(t *testing.T) {
	l := newCluster(t, true, 2, 1)
	t.Chdir(l.dir)

	w := testkit.NewWorkspace(t, l.dir, "main")
	w.Context = v1alpha1.NewContext("local", w.Context.Spec)

	if err := w.Save(); err != nil {
		t.Fatal(err)
	}

	commands := map[string]func(...string) error{
		"add":     func(args ...string) error { return testkit.Run(CmdNodeAdd, args...) },
		"remove":  func(args ...string) error { return testkit.Run(CmdNodeRemove, args...) },
		"replace": func(args ...string) error { return testkit.Run(CmdNodeReplace, args...) },
		"reset":   func(args ...string) error { return testkit.Run(CmdNodeReset, args...) },
	}

	refused := func(why string, args ...string) {
		t.Helper()

		if err := commands[args[0]](args[1:]...); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("%s: %v, want %q", args, err, why)
		}
	}

	all := [][]string{{"add", "node-3"}, {"remove", "node-2", "--yes"}, {"replace", "node-2", "--yes"}}

	unlock, err := (&cluster.Checkout{Workspace: w}).Lock()
	if err != nil {
		t.Fatal(err)
	}

	for _, args := range append(all, []string{"reset", "node-2", "--yes"}) {
		refused("another thyra command is changing the cluster already", args...)
	}

	unlock()
	l.git("switch", "-qc", "wip")

	for _, args := range all {
		refused("Thyra follows main here (.thyra/context.yaml), but wip is checked out", args...)
	}

	l.git("switch", "-q", "main")
	l.write("machineconfig/common/draft.yaml", "machine:\n  sysctls:\n    kernel.panic: \"10\"\n")

	refused("machineconfig/common/draft.yaml has uncommitted changes", all[0]...)
	refused("machineconfig/common/draft.yaml has uncommitted changes", all[2]...)

	if l.machines[1].reset != nil {
		t.Error("node-2 was reset")
	}
}

// A machine that joins gets what the others have unless you say so, so that is listed first.
func TestNodeAddSaysSettings(t *testing.T) {
	l := newCluster(t, false, 1, 1)
	l.write("machineconfig/common/networks.yaml", "apiVersion: v1alpha1\nkind: VLANConfig\nname: iot\nvlanID: 20\nparent: lan\n---\n"+
		"apiVersion: v1alpha1\nkind: BridgeConfig\nname: br-iot\nlinks: [iot]\n")
	l.git("add", ".")
	l.git("commit", "-qm", "networks")

	out := testkit.CaptureUI(t)
	l.broken = "etcd" // it stops right after the list

	if err := l.add([]string{"node-2"}, "3"); err == nil || !strings.Contains(err.Error(), "etcd isn't healthy") {
		t.Fatal(err)
	}

	const want = `
== Settings
     Every machine gets these settings, unless you pick others for it:
     arch        amd64 (for another one, use --arch)
     disk        the one that matches disk.transport == "nvme" && disk.model == "KINGSTON SEDC2000BYM8240G"
     port names  lan, ceph
     networks    iot (VLAN 20), br-iot (bridge)
     partitions  none for your own data
     extensions  none
     watchdog    no
`
	if got := out.String(); !strings.Contains(got, want) {
		t.Errorf("it says\n%s\nwant in it\n%s", got, want)
	}
}

// Two machines become control plane nodes three and two. The run is cut off before they get their
// configs, and the next one goes on without a question.
func TestNodeAddControlPlaneNodes(t *testing.T) {
	t.Parallel()

	l := newCluster(t, true, 1, 1)
	l.switchOn(l.machine("node-2", uuid2, "192.0.2.102"))
	l.switchOn(l.machine("node-3", uuid3, "192.0.2.103"))

	names := []string{"node-2", "node-3"}

	l.broken = "etcd"
	if err := l.add(names, "3"); err == nil || !strings.Contains(err.Error(), "etcd isn't healthy, so no control plane node can join it: broken") {
		t.Fatalf("with a broken etcd: %v", err)
	}

	l.broken, l.cut = "", "apply"
	if err := l.add(names, "3", likeTheOthers, "192.0.2.12/24", "", "", likeTheOthers, "192.0.2.13/24", "", "", noExtension, noExtension, wipe, commitMachines); !errors.Is(err, ui.ErrGiveUp) {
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

// A machine leaves only with a yes, and only where the cluster can do without it. One that
// is off leaves too, but --yes doesn't say so.
func TestNodeRemove(t *testing.T) {
	l := newCluster(t, true, 3, 3)
	all := []string{"node-1", "node-2", "node-3"}

	refused := func(name, why string, answers ...string) {
		t.Helper()

		if err := l.remove(name, answers...); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("%s: err %v, want one that says %q", name, err, why)
		}
	}

	// Without a question, for a cluster that isn't well and one machine that is off.
	byItself := func(name string) error {
		return l.node("remove", nil, func(ctx context.Context, b *bootstrapper) error {
			b.p.Yes, b.o.Yes = true, true

			return b.remove(ctx, name)
		})
	}

	refused("node-9", "no machine node-9")
	refused("node-1", "the cluster's endpoint is node-1's own address, 192.0.2.11")
	refused("node-3", "stopped. node-3 is left as it is", "n")

	l.broken = "etcd"
	refused("node-3", "etcd isn't healthy without node-3")

	l.broken = "nodes"
	if err := byItself("node-3"); err == nil || !strings.Contains(err.Error(), "node-3 is left as it is, since the cluster isn't healthy") {
		t.Errorf("with a broken gate: %v", err)
	}

	l.broken = ""

	// DHCP has given node-3's address to node-2.
	node2, node3 := l.machines[1], l.machines[2]
	node2.address, node3.address = node3.address, node2.address

	if err := byItself("node-3"); err == nil || !strings.Contains(err.Error(), "node-3 is left as it is, since it doesn't answer") {
		t.Errorf("with node-2 at its address: %v", err)
	}

	if node2.reset != nil || node3.reset != nil {
		t.Errorf("node-2 was reset with %+v, node-3 with %+v", node2.reset, node3.reset)
	}

	node2.address, node3.address = node3.address, node2.address

	l.wantNodes(all, all)
	l.wantInstalled()

	// node-3, which runs. The commit waits for the next run.
	out := testkit.CaptureUI(t)
	refused("node-3", "nothing is committed", "y", "n")

	if s := "wipe its system disk, nvme1n1 (nvme, KINGSTON SEDC2000BYM8240G, 240 GB), before it turns itself off"; !strings.Contains(out.String(), s) {
		t.Errorf("it doesn't say %q:\n%s", s, out)
	}

	if want := (&rollout.ResetOptions{WipeMode: "all", Graceful: true}); !reflect.DeepEqual(node3.reset, want) {
		t.Errorf("node-3 was reset with %+v, want %+v", node3.reset, want)
	}

	if err := l.remove("node-3", "y"); err != nil {
		t.Fatal(err)
	}

	// Its boot ISO is of no use any more.
	w := testkit.NewWorkspace(t, l.dir, "main")
	if workspace.Exists(images.ISOPath(w, "node-3", "v1.15.0")) || !workspace.Exists(images.ISOPath(w, "node-2", "v1.15.0")) {
		t.Error("node-3's ISO should be gone, and node-2's should not")
	}

	if token, err := w.NodeToken("node-3"); err != nil || token == node3.token {
		t.Errorf("node-3 still has its token: %v", err)
	}

	l.wantNodes(all[:2], all[:2])
	l.wantInstalled()
	l.wantPlan(map[string]string{"node-1": plan.ActionNone, "node-2": plan.ActionNone})

	// node-2, which is off for good.
	node2.off = true

	if err := byItself("node-2"); err == nil || !strings.Contains(err.Error(), "node-2 is left as it is, since it doesn't answer") {
		t.Errorf("a machine that is off, with --yes: %v", err)
	}

	if err := l.remove("node-2", "y", "y"); err != nil {
		t.Fatal(err)
	}

	l.wantNodes(all[:1], all[:1])
	l.wantPlan(map[string]string{"node-1": plan.ActionNone})
	refused("node-1", "node-1 is the only control plane node")

	if got := strings.Split(strings.TrimSpace(l.git("log", "-2", "--format=%s")), "\n"); !slices.Equal(got, []string{"chore(home): remove node-2", "chore(home): remove node-3"}) {
		t.Errorf("commits %q", got)
	}
}

// A running cluster gets encrypted disks one machine at a time: replacing a machine with itself
// encrypts its disk, and the others are left as they are until it's their turn.
func TestNodeReplaceEncrypts(t *testing.T) {
	t.Parallel()

	l := newCluster(t, true, 2, 1)
	docs := "apiVersion: v1alpha1\nkind: VolumeConfig\nname: %s\nencryption: {provider: luks2, keys: [{slot: 0, tpm: {}}]}\n"

	l.write("machineconfig/"+clusterdir.EncryptionFile, fmt.Sprintf(docs, "STATE")+"---\n"+fmt.Sprintf(docs, "EPHEMERAL"))
	l.git("add", ".")
	l.git("commit", "-qm", "encrypt the disks")

	node1, node2 := l.machines[0], l.machines[1]
	before := string(node1.config)
	l.next = []*bootedMachine{node2}

	if err := l.replace("node-2", "1", "y", "y", noExtension, wipe, commitMachines); err != nil {
		t.Fatal(err)
	}

	l.wantNodes([]string{"node-1", "node-2"}, []string{"node-1"})

	if node2.reset == nil || strings.Count(string(node2.config), "provider: luks2") != 2 {
		t.Errorf("node-2 was reset with %+v, and runs with\n%s", node2.reset, node2.config)
	}

	if string(node1.config) != before {
		t.Errorf("node-1 runs with\n%s", node1.config)
	}
}

// Another machine takes over a worker's name with all that its Machine has, save what goes by
// the old hardware.
func TestNodeReplace(t *testing.T) {
	t.Parallel()

	l := newCluster(t, true, 2, 1)
	file := "machineconfig/machines/node-2.yaml"

	if err := os.MkdirAll(filepath.Join(l.dir, "machineconfig/classes/big"), 0o755); err != nil {
		t.Fatal(err)
	}

	l.write("machineconfig/classes/big/sysctl.yaml", "machine:\n  sysctls:\n    vm.nr_hugepages: \"1024\"\n")

	l.edit(file, "  patches:\n", `  classes: [big]
  extensions: [siderolabs/intel-ucode]
  patches:
    - machine:
        sysctls:
          kernel.panic: "10"
    - apiVersion: v1alpha1
      kind: LinkAliasConfig
      name: san
      selector:
        match: mac(link.permanent_addr) == "02:00:00:00:00:99"
`)
	l.git("add", ".")
	l.git("commit", "-qm", "more for node-2")

	const (
		itself, another = "1", "2"
		takeOut         = "y"
		commitTakeOut   = "y"
	)

	l.next = []*bootedMachine{l.machine("node-2", uuid3, "192.0.2.150")}

	if err := l.replace("node-2", another, takeOut, commitTakeOut, noExtension, "n"); err == nil || !strings.Contains(err.Error(), "No disk has been touched") {
		t.Fatalf("without a yes: %v", err)
	}

	l.wantNodes([]string{"node-1"}, []string{"node-1"})

	old, node2 := l.machines[1], l.machines[2]
	if !old.off || len(node2.wiped) > 0 {
		t.Errorf("the old machine is off: %t; the new one wiped %v", old.off, node2.wiped)
	}

	// The next run turns that machine away, and takes the one that asks.
	l.restart(node2)

	if err := l.replace("node-2", "n", noExtension, wipe, commitMachines); err != nil {
		t.Fatal(err)
	}

	check := func(uuid string, patches int) {
		t.Helper()
		l.wantInstalled()
		l.wantNodes([]string{"node-1", "node-2"}, []string{"node-1"})
		l.wantPlan(map[string]string{"node-1": plan.ActionNone, "node-2": plan.ActionNone})

		m := l.machineDoc("node-2")
		if m.UUID != uuid || m.Role != render.RoleWorker || m.Address != "192.0.2.12" || !slices.Equal(m.Classes, []string{"big"}) ||
			!slices.Equal(m.Extensions, []string{"siderolabs/intel-ucode"}) || len(m.Patches) != patches {
			t.Errorf("node-2 is %+v, with %d patches, want %d", m, len(m.Patches), patches)
		}

		if node2.address != "192.0.2.12" || !bytes.Contains(node2.config, []byte("kernel.panic")) || !bytes.Contains(node2.config, []byte("vm.nr_hugepages")) {
			t.Errorf("node-2 runs at %s with\n%s", node2.address, node2.config)
		}
	}

	check(uuid3, 3) // the sysctl, the static address and the DNS servers

	// The same machine once more: its Machine comes back as it was, with what that says of the
	// link beside the address too. Its boot medium is one that every machine shares.
	shared := l.machine(workspace.SharedToken, uuid3, "")
	l.edit(file, workspace.SHA256(node2.token), workspace.SHA256(shared.token))
	l.edit(file, "      routes:\n", "      mtu: 9000\n      routes:\n")
	l.edit(file, "      kind: ResolverConfig\n", "      kind: WatchdogTimerConfig\n      device: /dev/watchdog0\n    - apiVersion: v1alpha1\n      kind: ResolverConfig\n")
	l.git("commit", "-qam", "jumbo frames for node-2")

	node2.token = shared.token
	was := l.machineDoc("node-2")

	if err := l.replace("node-2", itself, takeOut, commitTakeOut, noExtension, wipe, commitMachines); err != nil {
		t.Fatal(err)
	}

	if node2.reset == nil || !node2.reset.Reboot || !bytes.Contains(node2.config, []byte("mtu: 9000")) {
		t.Errorf("it was reset with %+v, want a reboot, and runs with\n%s", node2.reset, node2.config)
	}

	check(uuid3, 4)

	// It has a new token of its own, from the ISO that we wrote to its boot medium.
	renewed := func(old string) {
		t.Helper()

		is := l.machineDoc("node-2")
		if node2.token == old || node2.iso != "node-2" || is.TokenSHA256 != workspace.SHA256(node2.token) {
			t.Errorf("it had token %s, and has %s from the ISO %s, with the hash %s in git", old, node2.token, node2.iso, is.TokenSHA256)
		}

		if is.TokenSHA256 = was.TokenSHA256; !reflect.DeepEqual(is, was) {
			t.Errorf("its Machine was\n%+v\nand is\n%+v", was, is)
		}
	}

	renewed(shared.token)

	if token, err := testkit.NewWorkspace(t, l.dir, "main").NodeToken(workspace.SharedToken); err != nil || token != shared.token {
		t.Errorf("the token of the others is %q, %v", token, err)
	}

	// Where we can't write to its boot medium, you do that before it's wiped.
	l.noMedium, node2.reset = true, nil
	before := node2.token

	err := l.node("replace", nil, func(ctx context.Context, b *bootstrapper) error {
		b.p.Yes, b.o.Yes, b.o.Reboot = true, true, true

		return b.replace(ctx, "node-2")
	})
	if err == nil || !strings.Contains(err.Error(), "its boot medium needs a new ISO") {
		t.Errorf("with --yes: %v", err)
	}

	if err := l.replace("node-2", itself, takeOut, "n"); err == nil || !strings.Contains(err.Error(), "node-2 is still in the cluster") {
		t.Errorf("without a new ISO: %v", err)
	}

	if node2.reset != nil {
		t.Errorf("it was reset with %+v", node2.reset)
	}

	// The one you've written by the next run still works.
	w := testkit.NewWorkspace(t, l.dir, "main")
	if node2.token, err = w.NodeToken("node-2"); err != nil {
		t.Fatal(err)
	}

	if err := l.replace("node-2", itself, takeOut, "y", commitTakeOut, noExtension, wipe, commitMachines); err != nil {
		t.Fatal(err)
	}

	check(uuid3, 4)
	renewed(before)
}

// The list has what each machine runs, also when one doesn't answer, and a node that git
// doesn't have.
func TestNodeList(t *testing.T) {
	t.Parallel()

	l := newCluster(t, false, 2, 1)
	l.machines[1].off = true

	stray := l.kubeNode("node-9", "192.0.2.109", false)
	stray.Status.Conditions, stray.Spec.Unschedulable = nil, true

	if _, err := l.kube.CoreV1().Nodes().Create(context.Background(), stray, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	got, err := l.bootstrapper("thyra node list").checkout.Nodes(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	want := []cluster.Node{
		{Name: "node-1", Role: "controlplane", Address: "192.0.2.101", Talos: "v1.15.0", Kubernetes: "v1.35.2", State: "Ready", Plan: "none"},
		{Name: "node-2", Role: "worker", Address: "192.0.2.102", Kubernetes: "v1.35.2", State: "Ready", Plan: "none"},
		{Name: "node-9", Role: "worker", Address: "192.0.2.109", Kubernetes: "v1.35.2", State: "NotReady, cordoned"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("got\n%+v\nwant\n%+v", got, want)
	}

	var table strings.Builder

	cluster.WriteNodes(&table, got)

	if want := `
MACHINE  ROLE           ADDRESS      TALOS      KUBERNETES  NODE                SYNC
node-1   control plane  192.0.2.101  v1.15.0    v1.35.2     Ready               nothing
node-2   worker         192.0.2.102  no answer  v1.35.2     Ready               nothing
node-9   worker         192.0.2.109  no answer  v1.35.2     NotReady, cordoned  not in git
`; "\n"+table.String() != want {
		t.Errorf("got\n%swant%s", table.String(), want)
	}
}

// A machine that is installed again keeps every patch, those for its static address on their
// own. Another one in its place doesn't get those that go by the old hardware, nor what the
// static address's documents say beside it.
func TestInherit(t *testing.T) {
	t.Parallel()

	file := filepath.Join(t.TempDir(), "node-1.yaml")
	doc := testdocs.Machines(testdocs.M{Name: "node-1", Role: "worker", UUID: uuid1, Address: "192.0.2.11", Classes: []string{"big"},
		Extensions: []string{"siderolabs/i915"}, Patches: `
- machine: {sysctls: {kernel.panic: "10"}}
- {apiVersion: v1alpha1, kind: UnattendedInstallConfig, provisioning: {diskSelector: {match: disk.model == "A"}}}
- {apiVersion: v1alpha1, kind: LinkAliasConfig, name: lan, selector: {match: mac(link.permanent_addr) == "02:00:00:00:00:01"}}
- {apiVersion: v1alpha1, kind: LinkConfig, name: lan, mtu: 9000, addresses: [{address: 192.0.2.11/24}], routes: [{gateway: 192.0.2.1}]}
- {apiVersion: v1alpha1, kind: ResolverConfig, nameservers: [{address: 192.0.2.1}]}
- {apiVersion: v1alpha1, kind: LinkAliasConfig, name: ceph, selector: {match: link.bus_path == "0000:01:00.0"}}
- {apiVersion: v1alpha1, kind: LinkConfig, name: ceph, addresses: [{address: 10.0.0.1/24}]}
- {apiVersion: v1alpha1, kind: UserVolumeConfig, name: data, provisioning: {diskSelector: {match: disk.serial == "S1"}}}
- {apiVersion: v1alpha1, kind: UserVolumeConfig, name: photos, $patch: delete}
- {apiVersion: v1alpha1, kind: UserVolumeConfig, name: music, $patch: delete}
- {apiVersion: v1alpha1, kind: UserVolumeConfig, name: music, provisioning: {diskSelector: {match: system_disk}}}
- {apiVersion: v1alpha1, kind: BridgeConfig, name: br-iot, hardwareAddr: 02:00:00:00:00:02}
- {apiVersion: v1alpha1, kind: BridgeConfig, name: br-cctv, hardwareAddr: 02:00:00:00:00:02, addresses: [{address: 10.0.1.1/24}]}
`})

	doc = strings.Replace(doc, "spec:\n", "spec:\n  waitForThyra: 0\n", 1)

	if err := os.WriteFile(file, []byte(strings.Replace(doc, "patches:\n    \n", "patches:\n", 1)), 0o644); err != nil {
		t.Fatal(err)
	}

	previous, err := clusterdir.ReadMachine(file)
	if err != nil {
		t.Fatal(err)
	}

	for uuid, want := range map[string]struct{ kept, left []string }{
		uuid1: {kept: []string{"machine", "UnattendedInstallConfig", "LinkAliasConfig ceph", "LinkConfig ceph", "UserVolumeConfig data", "UserVolumeConfig photos", "UserVolumeConfig music", "UserVolumeConfig music", "BridgeConfig br-iot", "BridgeConfig br-cctv"}},
		uuid2: {[]string{"machine", "LinkAliasConfig ceph", "LinkConfig ceph", "UserVolumeConfig music", "UserVolumeConfig music", "BridgeConfig br-cctv"}, []string{"UnattendedInstallConfig", "LinkConfig lan", "UserVolumeConfig data", "UserVolumeConfig photos"}},
	} {
		m := v1alpha1.NewMachine("node-1", v1alpha1.MachineSpec{UUID: uuid})
		left := netdocs.PatchNames(inherit(m, previous))

		if d := netdocs.ReadDoc(&m.Spec.Patches[len(m.Spec.Patches)-1]); len(d.Addresses) != 1 || (d.HardwareAddr != "") != (uuid == uuid1) {
			t.Errorf("%s: br-cctv has %q and %v", uuid, d.HardwareAddr, d.Addresses)
		}

		if kept := netdocs.PatchNames(m.Spec.Patches); !slices.Equal(kept, want.kept) || !slices.Equal(left, want.left) {
			t.Errorf("%s: kept %q and left %q, want %q and %q", uuid, kept, left, want.kept, want.left)
		}

		if m.Spec.WaitForThyra == nil || *m.Spec.WaitForThyra != 0 {
			t.Errorf("%s waits for us for %v", uuid, m.Spec.WaitForThyra)
		}

		if !slices.Equal(m.Spec.Classes, previous.Spec.Classes) || !slices.Equal(m.Spec.Extensions, previous.Spec.Extensions) {
			t.Errorf("%s: %+v", uuid, m.Spec)
		}
	}
}
