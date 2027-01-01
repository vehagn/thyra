package bootstrap

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/config/machine"
	netconfig "github.com/siderolabs/talos/pkg/machinery/config/types/network"
	"github.com/siderolabs/talos/pkg/machinery/resources/block"
	runtimeres "github.com/siderolabs/talos/pkg/machinery/resources/runtime"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/cmd/flash"
	"github.com/vehagn/thyra/thyra/cmd/images"
	"github.com/vehagn/thyra/thyra/cmd/setup"
	"github.com/vehagn/thyra/thyra/enrol"
	"github.com/vehagn/thyra/thyra/gates"
	"github.com/vehagn/thyra/thyra/hardware"
	"github.com/vehagn/thyra/thyra/internal/testkit"
	"github.com/vehagn/thyra/thyra/internal/yamldoc"
	"github.com/vehagn/thyra/thyra/netdocs"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/state"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// bootedMachine is a machine that booted from its ISO, with Talos's manners as far as
// Thyra sees them: it asks for a config until it gets one, its Talos API opens to the keys
// of the config it has, and it installs once, on the first disk that config picks.
type bootedMachine struct {
	uuid, token string
	// iso is the name of the ISO on its boot medium, which has that token.
	iso string
	// dhcp is its address until a config gives it another.
	address, dhcp string
	disks         []hardware.Disk
	// arch is its architecture, if not amd64.
	arch string

	// volumes are what became of the ones its config has, by their labels, and cleared the disks
	// that it wiped for them.
	volumes map[string]block.VolumeStatusSpec
	cleared []string

	config []byte
	// talos is the version it was upgraded to, and boots counts its upgrades.
	talos string
	boots int
	// reverts takes back a config that it tries.
	reverts *time.Timer
	wiped   []string
	// name is its hostname, once it is installed.
	name string
	off  bool
	// reset is what it was last asked to wipe.
	reset *rollout.ResetOptions
}

// lab is a cluster's repository, a Thyra, and machines that ask it for their configs. The
// ones that install are its cluster: Kubernetes has a node for each, and etcd the control
// planes.
type lab struct {
	t   *testing.T
	now time.Time
	// store is what the machines ask, as they would over the network.
	store    *enrol.Store
	dir      string
	mu       sync.Mutex
	machines []*bootedMachine
	// next are switched on when a machine has been wiped.
	next []*bootedMachine
	// cut ends a run where it would hand over the configs, or look at the installs.
	cut string

	keys *secrets.Bundle
	kube *fake.Clientset
	etcd []string
	// noMedium has us not find the machines' boot media.
	noMedium bool
	// broken is a rollout gate that fails.
	broken string
	// kubernetes is the version that every machine runs, if not cluster.yaml's.
	kubernetes string
	// unreached is why the machines can't reach Thyra.
	unreached error
	// isoFiles are the ISOs that were built, with their architecture.
	isoFiles []string
	// starts counts the machines that have started from their boot medium.
	starts int
	// isos are the ones that were built, with the extensions on them.
	isos []string
}

// h5Disks are the disks of an Odroid H5, as Talos names them.
func h5Disks(t *testing.T) []hardware.Disk {
	t.Helper()

	rep, err := hardware.FromTalos(context.Background(), h5(t))
	if err != nil {
		t.Fatal(err)
	}

	return rep.Disks
}

// newLab is a new cluster, and count machines that have booted: node-1 at 192.0.2.101 and
// so on.
func newLab(t *testing.T, static bool, count int) *lab {
	t.Helper()

	l := &lab{t: t, now: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC), store: enrol.NewStore(4), dir: t.TempDir(), kube: fake.NewClientset()}
	l.store.Now = func() time.Time { return l.now }
	l.kube.PrependReactor("delete", "nodes", l.deleteNode)

	v := scaffold.Values{Name: "home", TalosVersion: "v1.15.0", KubernetesVersion: "v1.35.2", Arch: "amd64",
		EnrolmentURL: "https://192.0.2.5:8443", TalosPath: "machineconfig", StaticAddresses: static}
	if _, err := scaffold.Write(l.dir, v); err != nil {
		t.Fatal(err)
	}

	l.write(".gitignore", "/.thyra/\n")
	l.git("init", "-q", "-b", "main")
	l.git("config", "user.name", "Dev")
	l.git("config", "user.email", "dev@example.com")

	var err error
	if l.keys, err = render.ThrowawaySecrets(v.TalosVersion); err != nil {
		t.Fatal(err)
	}

	data, err := yamldoc.Marshal(l.keys)
	if err != nil {
		t.Fatal(err)
	}

	w := testkit.NewWorkspace(t, l.dir, "main")
	if err := workspace.WritePrivate(w.File(workspace.SecretsBundle), data); err != nil {
		t.Fatal(err)
	}

	for i, uuid := range []string{uuid1, uuid2, uuid3}[:count] {
		l.machines = append(l.machines, l.machine(fmt.Sprintf("node-%d", i+1), uuid, fmt.Sprintf("192.0.2.%d", 101+i)))
	}

	l.ask()

	return l
}

// newCluster is a lab in which a bootstrap has installed count machines, the first
// controlPlanes of them as control planes: with static addresses 192.0.2.11 and so on, or
// else where DHCP has them.
func newCluster(t *testing.T, static bool, count, controlPlanes int) *lab {
	t.Helper()

	l := newLab(t, static, count)
	answers := []string{commitCluster, theKingston, fromTheList, nameLAN, nameCeph}

	names := make([]string, count)
	for i := range names {
		names[i] = fmt.Sprintf("node-%d", i+1)

		if static {
			answers = append(answers, fmt.Sprintf("192.0.2.%d/24", 11+i), "", "")
		}
	}

	b := l.bootstrapper("thyra bootstrap", append(answers, noExtension, noWatchdog, wipe, commitMachines)...)
	b.o.ControlPlanes = controlPlanes

	if err := l.steps(b, names); err != nil {
		t.Fatal(err)
	}

	if err := b.record(context.Background(), nil); err != nil {
		t.Fatal(err)
	}

	return l
}

// machine is a machine with the boot ISO of name in it, at address. It is switched on once
// it is among the lab's machines.
func (l *lab) machine(name, uuid, address string) *bootedMachine {
	l.t.Helper()

	w := testkit.NewWorkspace(l.t, l.dir, "main")

	token, err := w.NodeToken(name)
	if err != nil {
		l.t.Fatal(err)
	}

	if err := workspace.WritePrivate(images.ISOPath(w, name, "v1.15.0"), nil); err != nil {
		l.t.Fatal(err)
	}

	return &bootedMachine{uuid: uuid, token: token, iso: name, address: address, dhcp: address, disks: h5Disks(l.t)}
}

func (l *lab) git(args ...string) string {
	l.t.Helper()

	out, err := exec.Command("git", append([]string{"-C", l.dir}, args...)...).CombinedOutput()
	if err != nil {
		l.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}

	return string(out)
}

// write writes a file of the repository.
func (l *lab) write(file, data string) {
	l.t.Helper()

	if err := os.WriteFile(filepath.Join(l.dir, file), []byte(data), 0o644); err != nil {
		l.t.Fatal(err)
	}
}

// edit replaces the one place in a file of the repository where it says old.
func (l *lab) edit(file, old, new string) {
	l.t.Helper()

	data, err := os.ReadFile(filepath.Join(l.dir, file))
	if err != nil || strings.Count(string(data), old) != 1 {
		l.t.Fatalf("%s: %v; want one %q in\n%s", file, err, old, data)
	}

	l.write(file, strings.Replace(string(data), old, new, 1))
}

// ask has each machine that runs no config ask Thyra for one.
func (l *lab) ask() {
	for _, m := range l.machines {
		if m.config != nil || m.off {
			continue
		}

		if config, outcome := l.store.Fetch(enrol.Request{UUID: m.uuid, Token: m.token, RemoteAddr: m.address}); outcome == enrol.OutcomeServed {
			l.take(m, config)
		}
	}
}

// use has a machine run with data.
func (l *lab) use(m *bootedMachine, data []byte) config.Provider {
	cfg, err := configloader.NewFromBytes(data)
	if err != nil {
		l.t.Fatal(err)
	}

	m.config = data
	_, m.address = m.lan(cfg)

	return cfg
}

// lan is the link by which a machine that runs with cfg is on 192.0.2.0/24, and its address
// there, or none: once there is a document for any link, Talos runs DHCP only where one says so.
func (m *bootedMachine) lan(cfg config.Provider) (link, address string) {
	link = "enp2s0"

	for _, d := range cfg.NetworkLinkAliasConfigs() {
		if by := d.LinkSelector().String(); strings.Contains(by, "0000:02:00.0") || strings.Contains(by, "00:1e:06:45:e1:44") {
			link = d.Name()
		}
	}

	links, dhcp := cfg.NetworkCommonLinkConfigs(), cfg.NetworkDHCPv4Configs()

	for _, d := range links {
		if d, ok := d.(talosconfig.NetworkBridgeConfig); ok && slices.Contains(d.Links(), link) {
			link = d.Name()

			break
		}
	}

	if len(links)+len(dhcp) == 0 || slices.ContainsFunc(dhcp, func(d talosconfig.NetworkDHCPv4Config) bool { return d.Name() == link }) {
		address = m.dhcp
	}

	for _, d := range links {
		for _, a := range d.Addresses() {
			if d.Name() == link && a.Address().Addr().Is4() {
				address = a.Address().Addr().String()
			}
		}
	}

	return link, address
}

// take has a machine that isn't installed run with data: if that picks a disk, it installs
// and joins the cluster.
func (l *lab) take(m *bootedMachine, data []byte) {
	cfg := l.use(m, data)

	_, picked, err := hardware.InstallDisks(cfg, m.disks)
	if err != nil {
		l.t.Fatal(err)
	}

	if len(picked) == 0 {
		return
	}

	m.wiped = append(m.wiped, picked[0].ID)
	m.name = cfg.NetworkHostnameConfig().Hostname()
	l.makeVolumes(m, cfg, picked[0].ID)

	controlPlane := cfg.Machine().Type() == machine.TypeControlPlane
	if controlPlane {
		l.etcd = append(l.etcd, m.name)
	}

	if _, err := l.kube.CoreV1().Nodes().Create(context.Background(), l.kubeNode(m.name, m.address, controlPlane), metav1.CreateOptions{}); err != nil {
		l.t.Error(err)
	}
}

// makeVolumes has a machine that is installed on a disk make the volumes of its config.
func (l *lab) makeVolumes(m *bootedMachine, cfg config.Provider, install string) {
	volumes, err := hardware.PlaceVolumes(cfg, m.disks, install, 0)
	if err != nil {
		l.t.Fatal(err)
	}

	m.fill(install, "META", "STATE", "EPHEMERAL")
	m.volumes = map[string]block.VolumeStatusSpec{}

	for _, v := range volumes {
		switch {
		case v.Disk == nil:
			m.volumes[v.Label] = block.VolumeStatusSpec{Phase: block.VolumePhaseFailed, ErrorMessage: "not enough space"}

			continue
		case !v.There:
			m.fill(v.Disk.ID, append(m.disk(v.Disk.ID).Holds, v.Label)...)
		}

		m.volumes[v.Label] = block.VolumeStatusSpec{Phase: block.VolumePhaseReady, ParentLocation: "/dev/" + v.Disk.ID}
	}
}

// disk is one of the machine's disks, by its name.
func (m *bootedMachine) disk(id string) *hardware.Disk {
	return &m.disks[slices.IndexFunc(m.disks, func(d hardware.Disk) bool { return d.ID == id })]
}

// fill has a disk hold this and nothing else. With nothing it's empty.
func (m *bootedMachine) fill(id string, holds ...string) {
	d := m.disk(id)
	d.Holds, d.Free = holds, 0

	if len(holds) == 0 {
		d.Free = d.Size
	}
}

// kubeNode is a node as Kubernetes has it once it is Ready.
func (l *lab) kubeNode(name, address string, controlPlane bool) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: corev1.NodeStatus{
		Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		Addresses:  []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: address}},
		NodeInfo:   corev1.NodeSystemInfo{KubeletVersion: "v1.35.2"},
	}}

	if controlPlane {
		n.Labels = map[string]string{"node-role.kubernetes.io/control-plane": ""}
	}

	return n
}

// restart boots a machine from its ISO again, with no config: it asks Thyra for one.
func (l *lab) restart(m *bootedMachine) {
	m.config, m.address = nil, m.dhcp
	l.ask()
}

// at is the machine whose Talos API answers to keys at address. Only 192.0.2.0/24 is in reach.
func (l *lab) at(keys *secrets.Bundle, address string) (*bootedMachine, error) {
	l.ask()

	if !strings.HasPrefix(address, "192.0.2.") {
		return nil, errors.New("no route to host")
	}

	for _, m := range l.machines {
		if m.address != address || m.config == nil || m.off {
			continue
		}

		cfg, err := configloader.NewFromBytes(m.config)
		if err != nil {
			return nil, err
		}

		if !bytes.Equal(cfg.Machine().Security().IssuingCA().Crt, keys.Certs.OS.Crt) {
			return nil, errors.New("x509: certificate signed by unknown authority")
		}

		return m, nil
	}

	return nil, errors.New("connection refused")
}

func (l *lab) look(_ context.Context, keys *secrets.Bundle, name, address string) (*machineHardware, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	m, err := l.at(keys, address)
	if err != nil {
		return nil, err
	}

	rep, err := hardware.FromTalos(context.Background(), h5(l.t))
	if err != nil {
		return nil, err
	}

	rep.Arch = cmp.Or(m.arch, "amd64")
	rep.System.UUID, rep.Disks, rep.Watchdogs = m.uuid, m.disks, []hardware.Watchdog{{Device: "/dev/watchdog0", Identity: "wdat_wdt"}}

	cfg, err := configloader.NewFromBytes(m.config)
	if err != nil {
		return nil, err
	}

	on := netdocs.Lease{Link: "enp2s0", MAC: "00:1e:06:45:e1:44", Address: netip.MustParsePrefix(address + "/24"), Gateway: netip.MustParseAddr("192.0.2.1")}

	switch link, _ := m.lan(cfg); {
	case strings.HasPrefix(link, bridgePrefix):
		on.Link, on.Alias, on.Kind = link, link, netconfig.BridgeKind
	case link != on.Link:
		on.Alias = link
	}

	return &machineHardware{report: rep, aliases: map[string]string{}, lease: on}, nil
}

func (l *lab) apply(_ context.Context, keys *secrets.Bundle, address string, config []byte) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.cut == "apply" {
		return ui.ErrGiveUp
	}

	m, err := l.at(keys, address)
	if err == nil {
		l.take(m, config)
	}

	return err
}

func (l *lab) installed(_ context.Context, keys *secrets.Bundle, address string) (*runtimeres.UnattendedInstallStatusSpec, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.cut != "" {
		return nil, ui.ErrGiveUp
	}

	m, err := l.at(keys, address)
	if err != nil {
		return nil, err
	}

	if len(m.wiped) == 0 {
		return &runtimeres.UnattendedInstallStatusSpec{Phase: runtimeres.UnattendedInstallPhasePending}, nil
	}

	return &runtimeres.UnattendedInstallStatusSpec{Phase: runtimeres.UnattendedInstallPhaseInstalled}, nil
}

func (l *lab) wipeDisk(_ context.Context, keys *secrets.Bundle, address, disk string) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	m, err := l.at(keys, address)
	if err != nil {
		return err
	}

	m.fill(disk)
	m.cleared = append(m.cleared, disk)

	return nil
}

func (l *lab) volumesOf(_ context.Context, keys *secrets.Bundle, address string) (map[string]block.VolumeStatusSpec, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	m, err := l.at(keys, address)
	if err != nil {
		return nil, err
	}

	return m.volumes, nil
}

// deleteNode is what Kubernetes makes of a node that is deleted while its machine runs: the
// kubelet there makes it again.
func (l *lab) deleteNode(action clienttesting.Action) (bool, runtime.Object, error) {
	name := action.(clienttesting.DeleteAction).GetName()

	if slices.ContainsFunc(l.machines, func(m *bootedMachine) bool { return m.name == name && !m.off }) {
		l.t.Errorf("deleted the node of %s, which still runs", name)
	}

	return false, nil, nil
}

// Check passes every gate but the broken one.
func (l *lab) Check(ctx context.Context, gs []gates.Gate) []state.GateResult {
	out := passGates{}.Check(ctx, gs)

	for i := range out {
		if out[i].Name == l.broken {
			out[i].OK, out[i].Detail = false, "broken"
		}
	}

	return out
}

// Node is how a sync and the node commands reach a machine: with the cluster's keys.
func (l *lab) Node(ctx context.Context, address string) (rollout.Node, error) {
	return labMachines{l, l.keys}.Node(ctx, address)
}

// labMachines are the lab's machines as they answer to keys.
type labMachines struct {
	l    *lab
	keys *secrets.Bundle
}

func (ms labMachines) Node(_ context.Context, address string) (rollout.Node, error) {
	return &labNode{labMachines: ms, address: address}, nil
}

type labNode struct {
	fakeNode // for what no test here needs
	labMachines

	address string
}

func (n *labNode) machine() (*bootedMachine, error) {
	n.l.mu.Lock()
	defer n.l.mu.Unlock()

	m, err := n.l.at(n.keys, n.address)
	if err != nil {
		err = fmt.Errorf("%w: %w", rollout.ErrNotReachable, err)
	}

	return m, err
}

func (n *labNode) Version(context.Context) (string, error) {
	m, err := n.machine()
	if err != nil {
		return "", err
	}

	return cmp.Or(m.talos, "v1.15.0"), nil
}

func (n *labNode) BootID(context.Context) (string, error) {
	m, err := n.machine()
	if err != nil {
		return "", err
	}

	return strconv.Itoa(m.boots), nil
}

func (n *labNode) Pull(context.Context, string) error { return nil }

func (n *labNode) Install(_ context.Context, image string) error {
	m, err := n.machine()
	if err != nil {
		return err
	}

	n.l.mu.Lock()
	defer n.l.mu.Unlock()

	m.talos = render.ImageTag(image)

	return nil
}

func (n *labNode) Restart(context.Context, bool) error {
	m, err := n.machine()
	if err != nil {
		return err
	}

	n.l.mu.Lock()
	defer n.l.mu.Unlock()

	m.boots++

	return nil
}

func (n *labNode) UUID(context.Context) (string, error) {
	m, err := n.machine()
	if err != nil {
		return "", err
	}

	return m.uuid, nil
}

func (n *labNode) KubernetesVersion(context.Context) (string, error) {
	if _, err := n.machine(); err != nil {
		return "", err
	}

	return cmp.Or(n.l.kubernetes, "v1.35.2"), nil
}

func (n *labNode) DryRun(_ context.Context, config []byte) (bool, error) {
	m, err := n.machine()
	if err != nil {
		return false, err
	}

	return !bytes.Equal(m.config, config), nil
}

func (n *labNode) Config(context.Context) ([]byte, error) {
	m, err := n.machine()
	if err != nil {
		return nil, err
	}

	return m.config, nil
}

// Extensions are those that git has for the machine, as if its installer was right.
func (n *labNode) Extensions(context.Context) ([]string, error) {
	m, err := n.machine()
	if err != nil {
		return nil, err
	}

	inv, err := render.LoadInventory(filepath.Join(n.l.dir, "machineconfig"))
	if err != nil {
		return nil, err
	}

	listed, _ := inv.Machine(m.name)

	var out []string

	for _, e := range inv.Spec.OS.SchematicWith(listed.Extensions).Customization.SystemExtensions.OfficialExtensions {
		out = append(out, e[strings.LastIndex(e, "/")+1:])
	}

	return out, nil
}

func (n *labNode) Compare(_ context.Context, config []byte) (render.Change, error) {
	m, err := n.machine()
	if err != nil {
		return render.Change{}, err
	}

	return render.Compare(m.config, config)
}

func (n *labNode) Apply(_ context.Context, config []byte) error {
	m, err := n.machine()
	if err != nil {
		return err
	}

	n.l.mu.Lock()
	defer n.l.mu.Unlock()

	if m.reverts != nil {
		m.reverts.Stop()
	}

	n.l.use(m, config)

	return nil
}

func (n *labNode) Try(_ context.Context, config []byte, revert time.Duration) error {
	m, err := n.machine()
	if err != nil {
		return err
	}

	n.l.mu.Lock()
	defer n.l.mu.Unlock()

	old, was := m.config, m.address
	n.l.use(m, config)

	m.reverts = time.AfterFunc(revert, func() {
		n.l.mu.Lock()
		defer n.l.mu.Unlock()

		m.config, m.address = old, was
	})

	return nil
}

func (n *labNode) Reset(_ context.Context, o rollout.ResetOptions) error {
	m, err := n.machine()
	if err != nil {
		return err
	}

	n.l.mu.Lock()
	defer n.l.mu.Unlock()

	if o.Graceful {
		n.l.etcd = slices.DeleteFunc(n.l.etcd, func(name string) bool { return name == m.name })
	}

	for _, disk := range m.wiped {
		m.fill(disk)
	}

	m.reset, m.wiped, m.name, m.off = &o, nil, "", !o.Reboot
	n.l.machines, n.l.next = append(n.l.machines, n.l.next...), nil
	n.l.restart(m)

	return nil
}

func (n *labNode) RemoveEtcdMember(_ context.Context, name, _ string) (bool, error) {
	if _, err := n.machine(); err != nil {
		return false, err
	}

	i := slices.Index(n.l.etcd, name)
	if i >= 0 {
		n.l.etcd = slices.Delete(n.l.etcd, i, i+1)
	}

	return i >= 0, nil
}

// bootstrapper is a run of cmd with the answers it gets, in the lab instead of on real
// machines.
func (l *lab) bootstrapper(cmd string, answers ...string) *bootstrapper {
	w := testkit.NewWorkspace(l.t, l.dir, "main")
	p := &ui.Prompter{In: bufio.NewReader(strings.NewReader(strings.Join(answers, "\n") + "\n")), Out: io.Discard, TTY: true}

	b := newBootstrapper(w, p, &setup.Options{Timeout: time.Minute, ControlPlanes: 1}, cmd)
	b.checkout.Reach = func(*render.Inventory) *rollout.Runner {
		return &rollout.Runner{Machines: l, Gates: l, Kube: l.kube, Interval: 10 * time.Millisecond}
	}
	b.store, b.serve = l.store, func(*enrol.Server) (func(), error) { return func() {}, nil }
	b.reached = func(context.Context) error { return l.unreached }
	b.look, b.apply, b.installed, b.wipeDisk, b.volumes = l.look, l.apply, l.installed, l.wipeDisk, l.volumesOf
	b.buildISO, b.medium, b.flash = l.buildISO, l.medium, l.flash
	b.system = func(context.Context, *secrets.Bundle, render.Machine) (string, string) {
		return "nvme1n1", "nvme, KINGSTON SEDC2000BYM8240G, 240 GB"
	}
	b.try = func(ctx context.Context, keys *secrets.Bundle, address string, m render.Machine, config []byte) error {
		return tryOn(ctx, labMachines{l, keys}, address, m, config, 40*time.Millisecond)
	}

	return b
}

// buildISO is a file with the token. You write it to the boot medium of the machine that it's for,
// unless that is still installed.
func (l *lab) buildISO(ctx context.Context, w *workspace.Workspace, spec *v1alpha1.ClusterSpec, dir, name, path string) (string, error) {
	l.isoFiles = append(l.isoFiles, filepath.Base(path)+" for "+spec.OS.ArchOrDefault())

	token, err := w.NodeToken(name)
	if err != nil {
		return "", err
	}

	l.isos = append(l.isos, name+" with "+strings.Join(spec.OS.Schematic.Customization.SystemExtensions.OfficialExtensions, " "))

	l.mu.Lock()
	for _, m := range slices.Concat(l.machines, l.next) {
		if m.iso == name && m.name == "" {
			m.token = token
		}
	}
	l.mu.Unlock()

	l.ask()

	// Those with extensions need a registry for this. Without it, the ISO is never current.
	if inputs, err := images.ISOInputs(ctx, w, spec, dir, name); err == nil {
		if err := workspace.WritePrivate(path+images.InputsSuffix, []byte(inputs)); err != nil {
			return "", err
		}
	}

	return path, workspace.WritePrivate(path, []byte(token))
}

func (l *lab) medium(context.Context, *secrets.Bundle, render.Machine, int64) (flash.Medium, error) {
	if l.noMedium {
		return flash.Medium{}, errors.New("no disk on the machine holds a boot ISO")
	}

	return flash.Medium{ID: "mmcblk0", ISO: true}, nil
}

// flash writes an ISO to the boot medium of a machine that runs.
func (l *lab) flash(_ context.Context, keys *secrets.Bundle, _ string, m render.Machine, iso string) error {
	on, err := l.at(keys, m.Address)
	if err != nil {
		return err
	}

	token, err := os.ReadFile(iso)
	on.iso, on.token = m.Name, string(token)

	return err
}

// run is thyra bootstrap from the questions on, a new run each time.
func (l *lab) run(names []string, answers ...string) (*bootstrapper, error) {
	b := l.bootstrapper("thyra bootstrap", answers...)

	return b, l.steps(b, names)
}

// steps are thyra bootstrap's, without etcd and what comes with it. No answer may be left
// over.
func (l *lab) steps(b *bootstrapper, names []string) error {
	l.t.Helper()

	ctx := context.Background()

	for _, step := range []func() error{
		b.reload, b.checkClasses, b.resume,
		func() error { return b.settleRoles(names) },
		func() (err error) { names, err = b.comeBack(ctx, names, true); return err },
		func() error { return b.pickClasses(names) },
		func() error { _, err := b.addNetworks(ctx); return err },
		b.checkConfigs,
		b.commitCluster,
		func() error { return b.enlist(ctx, names) },
		func() error { return b.install(ctx, b.inv.Machines) },
	} {
		if err := step(); err != nil {
			return err
		}
	}

	l.wantAnswered(b)

	return nil
}

// wantAnswered checks that a run asked as much as it got answers for.
func (l *lab) wantAnswered(b *bootstrapper) {
	l.t.Helper()

	if left, err := io.ReadAll(b.p.In); err != nil || strings.TrimSpace(string(left)) != "" {
		l.t.Errorf("answers left over: %q, %v", left, err)
	}
}

// wantInstalled checks that each machine installed once, on its Kingston, and that nothing
// is left to do for a later run.
func (l *lab) wantInstalled() {
	l.t.Helper()

	for _, m := range l.machines {
		if !m.off && !slices.Equal(m.wiped, []string{"nvme1n1"}) {
			l.t.Errorf("the machine at %s wiped %v, want nvme1n1 once", m.address, m.wiped)
		}
	}

	if left, _ := filepath.Glob(filepath.Join(l.dir, ".thyra", workspace.WaitingDir, "*")); len(left) > 0 {
		l.t.Errorf("still waiting: %v", left)
	}

	if s := l.git("status", "--porcelain"); s != "" {
		l.t.Errorf("not committed:\n%s", s)
	}
}

// Answers, in the order bootstrap asks. The scaffold's selector picks both NVMe drives of an
// H5, so it asks for the disk on the first machine; the second then has nothing to ask.
const (
	commitCluster  = "y"
	theKingston    = "3" // after mmcblk0 and nvme0n1
	allForTalos    = ""  // the partitions, with --advanced
	noVolume       = ""
	fromTheList    = "n" // no cable is pulled
	nameLAN        = ""  // the default for the link that reached Thyra, which comes first
	nameCeph       = "ceph"
	likeTheOthers  = "" // a machine that joins them
	everyExtension = "y"
	noExtension    = "n"
	noWatchdog     = "n"
	wipe           = "y"
	commitMachines = "y"
)
