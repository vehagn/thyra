package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/vehagn/thyra/thyra/gates"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/workspace"
)

const nodeAddUsage = `usage: thyra node add <name>... [flags]

Add machines to a cluster that runs, the way thyra bootstrap brings its first ones: it
builds a boot ISO for each and waits for the machines you boot from them, shows each one's
hardware and asks which disk Talos installs on, writes its Machine, commits, and hands it
its config. It is done once the machines are Ready nodes, and etcd has the control planes
among them.

The machines that are there already stay as they are: what git has for them waits for
thyra sync. Run it again to go on after an interruption.`

func cmdNodeAdd(args []string) error {
	var o bootstrapOptions

	fs := flag.NewFlagSet("node add", flag.ContinueOnError)
	controlPlanesFlag(fs, &o)
	enrolFlags(fs, &o)
	fs.BoolVar(&o.yes, "yes", false, "ask nothing: take every default, and wipe the disk the install selector picks")

	names, err := parseArgs(fs, args)
	if err != nil {
		return err
	}

	if len(names) == 0 {
		return errors.New(nodeAddUsage)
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

	ctx, stop := signalContext()
	defer stop()

	b := newBootstrapper(w, newPrompter(o.yes), o, cmd, args...)
	defer func() { b.stopThyra() }()

	if err := b.reload(); err != nil {
		return err
	}

	return run(ctx, b)
}

func (b *bootstrapper) add(ctx context.Context, names []string) error {
	if len(b.inv.Machines) == 0 {
		return errors.New("the cluster has no machine yet: thyra bootstrap starts it, with as many machines as you like")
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
			okf("%s is in the cluster already: %s installs it again", n, code("thyra node replace "+n))
		case b.waits(n) == nil && fileExists(b.w.File(workspace.WaitingDir, n, previousFile)):
			return fmt.Errorf("%s is being replaced: thyra node replace %s goes on with that, and thyra node remove %s ends it", n, n, n)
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

	return b.join(ctx, joining)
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
		err := poll(ctx, "etcd runs on every control plane", b.o.timeout, 10*time.Second, func(ctx context.Context) (bool, error) {
			err := etcdHealthy(ctx, runner.Gates)

			return err == nil, err
		})
		if err != nil {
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
		okf("%s is in the cluster, %s at %s", ui.style(styleBold, m.Name), m.Role, m.Address)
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
		return fmt.Errorf("Kubernetes doesn't answer at %s, so no machine can join it: %w (thyra bootstrap goes on with a cluster that isn't up yet)",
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
		return fmt.Errorf("etcd isn't healthy, so no control plane can join it: %w (one that is gone for good: thyra node remove)", err)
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
