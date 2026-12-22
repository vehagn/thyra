package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"slices"
	"strings"

	"github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/vehagn/thyra/thyra/gates"
	"github.com/vehagn/thyra/thyra/hardware"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/workspace"
)

const nodeAddUsage = `usage: thyra node add <name>... [flags]

Add machines to a running cluster. We first list the settings they share with the other machines,
since we don't ask about those again. Next, we build a boot ISO for each, wait until you've booted
them, and show the hardware of each machine. No disk is touched before you say yes. Lastly, we
commit a file for each in machines/, and hand the machines their configs. Once it's done, they
should all be Ready, with any new control planes in etcd.

The other machines are left alone, though changes you've committed for them still wait for
thyra sync. If it's interrupted, you can run it again to continue.`

func cmdNodeAdd(args []string) error {
	var o bootstrapOptions

	fs := flag.NewFlagSet("node add", flag.ContinueOnError)
	controlPlanesFlag(fs, &o)
	enrolFlags(fs, &o)
	fs.BoolVar(&o.yes, "yes", false, "don't ask, take every default, and wipe the disk the install selector picks")

	names, err := parseArgs(fs, args)
	if err != nil {
		return err
	}

	if len(names) == 0 {
		return missing("a name for each new machine", nodeAddUsage)
	}

	if err := checkNames(names, nil); err != nil {
		return err
	}

	return onCluster(&o, "thyra node add", names, func(ctx context.Context, b *bootstrapper) error {
		return b.add(ctx, names)
	})
}

// onCluster runs one of the node commands on the workspace's cluster.
func onCluster(o *bootstrapOptions, cmd string, args []string, run func(context.Context, *bootstrapper) error) error {
	w, err := needWorkspace()
	if err != nil {
		return err
	}

	if err := canCommit(w.Root); err != nil {
		return err
	}

	ctx, stop := signalContext()
	defer stop()

	b := newBootstrapper(w, newPrompter(o.yes), o, cmd, args...)
	defer func() { b.stopThyra() }()

	if err := b.reload(); err != nil {
		return err
	}

	stayAwake()

	return run(ctx, b)
}

func (b *bootstrapper) add(ctx context.Context, names []string) error {
	if len(b.inv.Machines) == 0 {
		return errors.New("the cluster has no machines yet. Start it with thyra bootstrap, with as many machines as you like")
	}

	if err := b.resume(); err != nil {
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
			okf("%s is already in the cluster. To install it again, run %s", n, code("thyra node replace "+n))
		case b.waits(n) == nil && fileExists(b.w.File(workspace.WaitingDir, n, previousFile)):
			return fmt.Errorf("%s is being replaced. Run thyra node replace %s to continue, or thyra node remove %s to take it out for good", n, n, n)
		default:
			joining = append(joining, n)
		}
	}

	if len(joining)+len(b.waiting) == 0 {
		return nil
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

// saySettings lists what new machines get like every other one. That's settled once for the whole
// cluster, so they would get it without a word.
func (b *bootstrapper) saySettings(names []string) error {
	if len(names) == 0 {
		return nil
	}

	keys, err := secrets.LoadBundle(b.w.File(workspace.SecretsBundle))
	if err != nil {
		return err
	}

	doc, err := b.newMachine(names[0], b.roles[names[0]], Machine{})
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

	section("Settings")
	hintf("New machines get the same settings as the others, so we don't ask about these again:")
	row("disk", "the one that matches "+disk)
	row("port names", strings.Join(ports, ", ")) // without any, we do ask
	row("networks", orDefault(strings.Join(networks, ", "), "no VLANs or bridges"))
	row("partitions", orDefault(strings.Join(partitions, ", "), "none for your own data"))
	row("extensions", orDefault(strings.Join(b.inv.Spec.Talos.Schematic.Customization.SystemExtensions.OfficialExtensions, ", "), "none"))
	row("watchdog", watchdog)

	if !b.p.interactive() {
		return nil
	}

	hintf("We still ask before the disk is wiped, and you can pick another one then. To change the rest,")
	hintf("edit %s/ and commit it first. Once every machine is installed, you can set up VLANs", b.w.Path())
	hintf("and bridges with %s", code("thyra bootstrap --advanced"))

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

	bundle, err := secrets.LoadBundle(b.w.File(workspace.SecretsBundle))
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

	section("Joining the cluster")

	runner, done, err := b.opts.syncTargets(ctx, bundle, b.inv)
	if err != nil {
		return err
	}
	defer done()

	if err := waitNodes(ctx, runner.Kube, names, true, b.o.timeout); err != nil {
		return err
	}

	if slices.ContainsFunc(added, isControlPlane) {
		if err := waitEtcd(ctx, runner.Gates, b.o.timeout); err != nil {
			return err
		}

		if err := b.accessFiles(); err != nil {
			return err
		}
	}

	if err := b.record(ctx, names); err != nil {
		return err
	}

	section("Done")

	for _, m := range added {
		okf("%s is in the cluster (%s at %s)", ui.style(styleBold, m.Name), roleWords(m.Role), m.Address)
	}

	return nil
}

// canJoin checks, before anything slow, that there is a cluster to join: Kubernetes
// answers, and etcd is healthy if one of the new machines is to run it.
func (b *bootstrapper) canJoin(ctx context.Context, bundle *secrets.Bundle, names []string) error {
	runner, done, err := b.opts.syncTargets(ctx, bundle, without(b.inv, names...))
	if err != nil {
		return err
	}
	defer done()

	if _, err := runner.Kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{Limit: 1}); err != nil {
		return fmt.Errorf("Kubernetes doesn't answer at %s, so no machine can join it: %w. If the cluster isn't up yet, run thyra bootstrap to continue with it",
			b.inv.Cluster.Endpoint, err)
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

func isControlPlane(m render.Machine) bool { return m.Role == render.RoleControlPlane }

// without is the inventory without some of its machines.
func without(inv *render.Inventory, names ...string) *render.Inventory {
	rest := *inv
	rest.Machines = slices.DeleteFunc(slices.Clone(inv.Machines), func(m render.Machine) bool { return slices.Contains(names, m.Name) })

	return &rest
}

// etcdHealthy asks each control plane for its etcd member, and says what is wrong.
func etcdHealthy(ctx context.Context, checker rollout.Gates) error {
	results := checker.Check(ctx, []gates.Gate{{Name: gates.TypeEtcd, Type: gates.TypeEtcd}})
	if gates.AllOK(results) {
		return nil
	}

	return errors.New(strings.TrimPrefix(gates.Failing(results), gates.TypeEtcd+": "))
}
