package bootstrap

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	flag "github.com/spf13/pflag"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/cmd/cluster"
	"github.com/vehagn/thyra/thyra/cmd/setup"
	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/enrol"
	"github.com/vehagn/thyra/thyra/git"
	"github.com/vehagn/thyra/thyra/hardware"
	"github.com/vehagn/thyra/thyra/internal/clusterdir"
	"github.com/vehagn/thyra/thyra/internal/host"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// NodeAddUsage is the help of thyra node add.
const NodeAddUsage = `usage: thyra node add <name>... [flags]

Add machines to a running cluster. We first list the settings that every machine gets. Next, we
build a boot ISO for each, wait until you've booted them, and show the hardware of each machine.
You then pick its settings, which are either the same as the others', those of a type of machine
you've added before (a class), or a disk, partitions, and port names of its own. No disk is touched
before you say yes. Lastly, we commit a file for each in machines/, and hand the machines their
configs. Once it's done, they should all be Ready, with any new control planes in etcd.

A machine may have another architecture than the others, which you tell us with --arch. Its boot
ISO and installer are then built for that.

The other machines are left alone, though changes you've committed for them still wait for
thyra sync. If it's interrupted, you can run it again to continue.`

// CmdNodeAdd adds machines to a running cluster.
func CmdNodeAdd(fs *flag.FlagSet) cli.Run {
	var o setup.Options

	setup.ControlPlanesFlag(fs, &o)
	class := fs.String("class", "", "the type of the new machines, i.e. a folder in classes/ with the settings they get on top of the others' (several with commas). We ask if you leave this out, and with --yes they get the same settings as the others")
	setup.ArchFlag(fs, &o, "the cluster's")
	setup.EnrolFlags(fs, &o)
	fs.BoolVar(&o.Yes, "yes", false, "don't ask, take every default, and wipe the disk the install selector picks")

	return func(ctx context.Context, names []string) error {
		if len(names) == 0 {
			return cli.Missing("a name for each new machine", NodeAddUsage)
		}

		if err := checkNames(names, nil); err != nil {
			return err
		}

		line := names // to run it again
		if *class != "" {
			o.Classes, line = strings.Split(*class, ","), append(slices.Clone(names), "--class", *class)
		}

		line = slices.Concat(line, o.ArchArgs())

		return onCluster(ctx, &o, "thyra node add", line, func(ctx context.Context, b *bootstrapper) error {
			return b.add(ctx, names)
		})
	}
}

// onCluster runs one of the node commands on the workspace's cluster.
func onCluster(ctx context.Context, o *setup.Options, cmd string, args []string, run func(context.Context, *bootstrapper) error) error {
	if o.Arch != "" {
		if err := distro.CheckArch(o.Arch); err != nil {
			return fmt.Errorf("--arch: %w", err)
		}
	}

	w, err := workspace.Find(".")
	if err != nil {
		return err
	}

	if err := canCommit(w.Root); err != nil {
		return err
	}

	if err := setup.OnBranch(git.Repo{Dir: w.Root}, w); err != nil {
		return err
	}

	if err := (git.Repo{Dir: w.Root}).IgnoresKeys(); err != nil {
		return err
	}

	b := newBootstrapper(w, ui.NewPrompter(o.Yes), o, cmd, args...)
	defer func() { b.stopThyra() }()

	unlock, err := b.checkout.Lock()
	if err != nil {
		return err
	}
	defer unlock()

	if err := b.reload(); err != nil {
		return err
	}

	host.StayAwake()

	return run(ctx, b)
}

func (b *bootstrapper) add(ctx context.Context, names []string) error {
	if len(b.inv.Machines) == 0 {
		return errors.New("the cluster has no machines yet. Start it with thyra bootstrap, with as many machines as you like")
	}

	b.adding = true

	if err := b.checkClasses(); err != nil {
		return err
	}

	if err := b.resume(); err != nil {
		return err
	}

	if err := b.allCommitted(names); err != nil {
		return err
	}

	known, err := b.known()
	if err != nil {
		return err
	}

	var joining []string

	for _, n := range names {
		_, listed := b.inv.Machine(n)

		switch {
		case listed && b.waits(n) == nil && slices.Contains(known, n):
			ui.OK("%s is already in the cluster. To install it again, run %s", n, ui.Code("thyra node replace "+n))
		case b.waits(n) == nil && workspace.Exists(b.w.File(workspace.WaitingDir, n, workspace.PreviousFile)):
			return fmt.Errorf("%s is being replaced. Run thyra node replace %s to continue, or thyra node remove %s to take it out for good", n, n, n)
		default:
			joining = append(joining, n)
		}
	}

	if len(joining)+len(b.waiting) == 0 {
		return nil
	}

	if err := b.canInstall(ctx); err != nil {
		return err
	}

	if err := b.settleRoles(joining); err != nil {
		return err
	}

	if joining, err = b.comeBack(ctx, joining, false); err != nil {
		return err
	}

	if err := b.saySettings(b.missing(joining)); err != nil {
		return err
	}

	return b.join(ctx, joining)
}

// allCommitted checks that a machine that joins gets nothing the others can't get from git. The
// files that an earlier run wrote for the machines are fine, since this one commits them.
func (b *bootstrapper) allCommitted(names []string) error {
	ours := []string{}
	for _, n := range names {
		ours = append(ours, b.machinePath(n))
	}

	if len(b.waiting) > 0 {
		ours = append(ours, clusterdir.ClusterFile(b.w), b.w.Path(render.MachinesFolder)+"/", b.w.Path(render.ClassesFolder)+"/")
	}

	files := slices.DeleteFunc(b.g.Uncommitted(b.w.Path(), clusterdir.ClusterFile(b.w)), func(f string) bool {
		return slices.ContainsFunc(ours, func(o string) bool { return f == o || strings.HasSuffix(o, "/") && strings.HasPrefix(f, o) })
	})
	if len(files) == 0 {
		return nil
	}

	return fmt.Errorf("%s %s uncommitted changes, which a new machine would get, but not the others. Commit or undo them, and try again",
		ui.List(files, "files"), ui.Plural(len(files), "has", "have"))
}

// saySettings lists what new machines get like every other one, or by their class.
func (b *bootstrapper) saySettings(names []string) error {
	if len(names) == 0 {
		return nil
	}

	keys, err := b.w.Bundle()
	if err != nil {
		return err
	}

	doc, err := b.newMachine(names[0], b.roles[names[0]], enrol.Machine{})
	if err == nil {
		err = b.addClasses(doc)
	}

	if err != nil {
		return err
	}

	cfg, err := b.config(&waitingMachine{doc: doc, keys: keys})
	if err != nil {
		return err
	}

	disk, _, err := hardware.InstallDisks(cfg, nil)
	if err != nil {
		return err
	}

	var ports, networks, partitions []string

	for _, a := range cfg.NetworkLinkAliasConfigs() {
		ports = append(ports, a.Name())
	}

	for _, l := range cfg.NetworkCommonLinkConfigs() {
		switch l := l.(type) {
		case config.NetworkVLANConfig:
			networks = append(networks, fmt.Sprintf("%s (VLAN %d)", l.Name(), l.VLANID()))
		case config.NetworkBridgeConfig:
			networks = append(networks, l.Name()+" (bridge)")
		}
	}

	for _, v := range hardware.Volumes(cfg) {
		partitions = append(partitions, v.Name)
	}

	watchdog := "no"
	if cfg.Runtime().WatchdogTimer() != nil {
		watchdog = "yes"
	}

	// Most clusters have one architecture, and HeimdallOS only has images for one.
	arch := b.archFor(names[0])
	if arch == b.inv.Spec.OS.ArchOrDefault() && len(distro.MustGet(b.inv.Spec.OS.Distribution).Architectures) < 2 {
		arch = ""
	} else if b.o.Arch == "" {
		arch += " (for another one, use --arch)"
	}

	ui.Section("Settings")
	if len(b.o.Classes) > 0 {
		ui.Hint("New machines of this type get these settings:")
		row("type", strings.Join(b.o.Classes, ", "))
	} else {
		ui.Hint("Every machine gets these settings, unless you pick others for it:")
	}

	row("arch", arch)
	row("disk", "the one that matches "+disk)
	row("port names", strings.Join(ports, ", ")) // without any, we do ask
	row("networks", cmp.Or(strings.Join(networks, ", "), "no VLANs or bridges"))
	row("partitions", cmp.Or(strings.Join(partitions, ", "), "none for your own data"))
	row("extensions", cmp.Or(strings.Join(b.inv.Spec.OS.Schematic.Customization.SystemExtensions.OfficialExtensions, ", "), "none"))
	row("watchdog", watchdog)

	if !b.p.Interactive() {
		return nil
	}

	if len(b.o.Classes) == 0 {
		ui.Hint("Once we've seen the hardware of a new machine, you can give it another disk, partitions, and")
		ui.Hint("port names. To change what every machine gets, edit %s/ and commit it first", b.w.Path())
	} else {
		ui.Hint("To change them, edit %s/ and commit it first. We still ask before the disk is wiped", b.w.Path())
	}

	ui.Hint("Once every machine is installed, you can set up VLANs and bridges with %s", ui.Code("thyra bootstrap --advanced"))

	return nil
}

// join brings new machines, whose roles are settled, into the cluster: they enlist and
// install, and it waits until they are part of it.
func (b *bootstrapper) join(ctx context.Context, names []string) error {
	for _, w := range b.waiting { // those of an earlier run too
		if !slices.Contains(names, w.name()) {
			names = append(names, w.name())
		}
	}

	bundle, err := b.w.Bundle()
	if err != nil {
		return err
	}

	if err := b.canJoin(ctx, bundle, names); err != nil {
		return err
	}

	if err := b.checkConfigs(); err != nil {
		return err
	}

	if err := b.enlist(ctx, names); err != nil {
		return err
	}

	added := slices.DeleteFunc(slices.Clone(b.inv.Machines), func(m render.Machine) bool { return !slices.Contains(names, m.Name) })
	if err := b.install(ctx, added); err != nil {
		return err
	}

	ui.Section("Joining the cluster")

	runner, done, err := b.checkout.Runner(ctx, bundle, b.inv)
	if err != nil {
		return err
	}
	defer done()

	if err := waitNodes(ctx, runner.Kube, names, true, b.o.Timeout); err != nil {
		return err
	}

	if slices.ContainsFunc(added, isControlPlane) {
		if err := waitEtcd(ctx, runner.Gates, b.o.Timeout); err != nil {
			return err
		}

		if err := cluster.WriteAccess(b.w); err != nil {
			return err
		}
	}

	if err := b.record(ctx, names); err != nil {
		return err
	}

	ui.Section("Done")

	for _, m := range added {
		ui.OK("%s is in the cluster (%s at %s)", ui.Style(ui.Bold, m.Name), cli.RoleWords(m.Role), m.Address)
	}

	return nil
}

// canJoin checks, before anything slow, that there is a cluster to join: Kubernetes
// answers, and etcd is healthy if one of the new machines is to run it.
func (b *bootstrapper) canJoin(ctx context.Context, bundle *secrets.Bundle, names []string) error {
	runner, done, err := b.checkout.Runner(ctx, bundle, without(b.inv, names...))
	if err != nil {
		return err
	}
	defer done()

	if _, err := runner.Kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{Limit: 1}); err != nil {
		return fmt.Errorf("Kubernetes doesn't answer at %s, so no machine can join it: %w. If the cluster isn't up yet, run thyra bootstrap to continue with it",
			b.inv.Cluster.Endpoint, err)
	}

	if b.kubernetes, err = b.runningKubernetes(ctx, runner, names); err != nil {
		return err
	}

	controlPlane := slices.ContainsFunc(b.machines(), func(m render.Machine) bool { return slices.Contains(names, m.Name) && isControlPlane(m) })
	for _, role := range b.roles {
		controlPlane = controlPlane || role == render.RoleControlPlane
	}

	if !controlPlane {
		return nil
	}

	if err := etcdHealthy(ctx, runner.Gates); err != nil {
		return fmt.Errorf("etcd isn't healthy, so no control plane can join it: %w. If one of them is gone for good, take it out with thyra node remove", err)
	}

	return nil
}

// askKubernetes is for a bootstrap that adds machines to a cluster that runs already.
func (b *bootstrapper) askKubernetes(ctx context.Context, names []string) error {
	known, err := b.known()
	if err != nil || len(known) == 0 || len(names)+len(b.waiting) == 0 {
		return err
	}

	bundle, err := b.w.Bundle()
	if err != nil {
		return err
	}

	runner, done, err := b.checkout.Runner(ctx, bundle, b.inv)
	if err != nil {
		return err
	}
	defer done()

	if b.kubernetes, err = b.runningKubernetes(ctx, runner, names); err != nil {
		ui.Warn("%s. We go by cluster.yaml, which says %s", ui.Capitalise(err.Error()), b.inv.Cluster.EffectiveKubernetesVersion())
	}

	return nil
}

// runningKubernetes is the version of Kubernetes that the control planes run, but for the ones in
// joining. Halfway through an upgrade it's the older one, since a kubelet mustn't be newer than
// any API server. It isn't cluster.yaml's if tuppr upgrades Kubernetes, or somebody by hand.
func (b *bootstrapper) runningKubernetes(ctx context.Context, runner *rollout.Runner, joining []string) (string, error) {
	oldest, errs := "", []error{errors.New("we can't tell which version of Kubernetes the cluster runs, since no control plane answers")}

	for _, m := range without(b.inv, joining...).Machines {
		if !isControlPlane(m) || b.waits(m.Name) != nil {
			continue
		}

		version, err := kubernetesOf(ctx, runner, m.Address)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %s", m.Name, silence(err)))
		} else if oldest == "" || distro.Older(version, oldest) {
			oldest = version
		}
	}

	if oldest == "" {
		return "", errors.Join(errs...)
	}

	if want := b.inv.Cluster.EffectiveKubernetesVersion(); oldest != want {
		ui.Info("The cluster runs Kubernetes %s, though cluster.yaml says %s. New machines get %s as well", oldest, want, oldest)
	}

	return oldest, nil
}

func kubernetesOf(ctx context.Context, runner *rollout.Runner, address string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	node, err := runner.Machines.Node(ctx, address)
	if err != nil {
		return "", err
	}
	defer node.Close()

	return node.KubernetesVersion(ctx)
}

func isControlPlane(m render.Machine) bool { return m.Role == render.RoleControlPlane }

// without is the inventory without some of its machines.
func without(inv *render.Inventory, names ...string) *render.Inventory {
	rest := *inv
	rest.Machines = slices.DeleteFunc(slices.Clone(inv.Machines), func(m render.Machine) bool { return slices.Contains(names, m.Name) })

	return &rest
}
