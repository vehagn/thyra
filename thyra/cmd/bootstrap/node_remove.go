package bootstrap

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	flag "github.com/spf13/pflag"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/cmd/cluster"
	"github.com/vehagn/thyra/thyra/cmd/flash"
	"github.com/vehagn/thyra/thyra/cmd/setup"
	"github.com/vehagn/thyra/thyra/gates"
	"github.com/vehagn/thyra/thyra/git"
	"github.com/vehagn/thyra/thyra/internal/clusterdir"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// NodeRemoveUsage is the help of thyra node remove.
const NodeRemoveUsage = `usage: thyra node remove <name> [flags]

Take a machine out of the cluster for good. We first check that the cluster can do without it,
and ask you to confirm. The machine is then drained, leaves etcd, wipes its system disk, and
turns itself off. Lastly, we remove its Kubernetes node and its file in git. The other machines
are left alone.

  · A machine that doesn't answer can't be drained or wiped. We take it out anyway if you say
    so, but make sure you don't start it from its old system disk again
  · Only the system disk is wiped, so data on its other disks is kept
  · Its token no longer works, so neither does its boot ISO. If you add it back with
    thyra node add, we build a new one
  · If it's interrupted, you can run it again to continue`

// CmdNodeRemove takes a machine out of the cluster for good.
func CmdNodeRemove(fs *flag.FlagSet) cli.Run {
	var o setup.Options

	fs.BoolVar(&o.Yes, "yes", false, "don't ask, and stop where only you can decide")
	fs.BoolVar(&o.NoPush, "no-push", false, "commit, but don't push")
	fs.DurationVar(&o.Timeout, "timeout", 30*time.Minute, "how long the machine may take to leave etcd, wipe its disk, and turn itself off")

	return func(ctx context.Context, names []string) error {
		if len(names) != 1 {
			return cli.WhichMachine(NodeRemoveUsage)
		}

		return onCluster(ctx, &o, "thyra node remove", names, func(ctx context.Context, b *bootstrapper) error {
			return b.remove(ctx, names[0])
		})
	}
}

// leaver is a machine that is about to leave the cluster.
type leaver struct {
	m   render.Machine
	doc *v1alpha1.Machine
	// node is the machine itself, which runs Talos version; or silent says why it doesn't
	// answer.
	node    rollout.Node
	version string
	silent  error
	// rest is the cluster without it, and runner reaches that.
	rest   *render.Inventory
	runner *rollout.Runner
	policy *gates.Rollout
	// replaced: another machine takes its place, or the machine itself. That has to boot a new
	// ISO, on medium if we can write to it.
	replaced bool
	medium   *flash.Medium
	// disk is what we wipe, and what people know it by.
	disk, diskWords string
}

func (b *bootstrapper) remove(ctx context.Context, name string) error {
	waiting := b.w.File(workspace.WaitingDir, name)

	switch _, listed := b.inv.Machine(name); {
	case !listed && b.g.Committed(b.machinePath(name)): // an earlier run stopped at the commit
		if err := b.forgetMachine(ctx, name); err != nil {
			return err
		}
	case !listed && workspace.Exists(waiting):
		ui.OK("%s hadn't joined the cluster yet, and we no longer wait for it", name)

		return errors.Join(os.RemoveAll(waiting), b.forgetToken(name))
	default:
		doc, err := b.takeOut(ctx, name, false)
		if err != nil {
			return err
		}

		if b.hasSharedToken(doc) {
			ui.Hint("%s booted from the ISO that the machines share. To give that a new token as well, run %s", name, ui.Code("thyra node iso "+workspace.SharedToken+" --new-token"))
		}
	}

	// It may have waited for its config, and never installed.
	if err := os.RemoveAll(waiting); err != nil {
		return err
	}

	ui.OK("%s is out of the cluster", ui.Style(ui.Bold, name))
	ui.Hint("Its boot medium doesn't work any more. To add it back, run %s, which builds a new ISO", ui.Code("thyra node add "+name))

	return nil
}

// takeOut takes a machine out of the cluster once you say so, and returns the Machine it
// had. That is kept for another one, or for the machine itself, to take its place.
func (b *bootstrapper) takeOut(ctx context.Context, name string, replace bool) (*v1alpha1.Machine, error) {
	ui.Section("Take %s out of the cluster", name)

	l, done, err := b.leaver(ctx, name)
	if err != nil {
		return nil, err
	}
	defer done()

	if l.replaced = replace; replace {
		if err := b.whoComes(ctx, l); err != nil {
			return nil, err
		}
	}

	if replace && b.o.Reboot && l.silent != nil && b.p.Interactive() {
		if err := b.canLeave(ctx, l); err != nil {
			return nil, err
		}

		return nil, b.fromMedium(l)
	}

	if err := b.confirmLeave(ctx, l); err != nil {
		return nil, err
	}

	if replace {
		if err := b.renew(ctx, l); err != nil {
			return nil, err
		}
	}

	return l.doc, b.leave(ctx, l)
}

// leaver finds a machine that should leave, and checks what no answer can change: that there
// is a cluster without it.
func (b *bootstrapper) leaver(ctx context.Context, name string) (*leaver, func(), error) {
	m, ok := b.inv.Machine(name)
	if !ok {
		return nil, nil, fmt.Errorf("there's no machine %s in %s/%s. If Kubernetes still shows it, run kubectl delete node %s", name, b.w.Path(), render.MachinesFolder, name)
	}

	doc, err := b.ownFile(name)
	if err != nil {
		return nil, nil, err
	}

	l := &leaver{m: m, doc: doc, rest: without(b.inv, name)}

	if isControlPlane(m) {
		if len(l.rest.ControlPlaneAddresses()) == 0 {
			return nil, nil, fmt.Errorf("%s is the only control plane, so there's no cluster without it. To start over, wipe it with thyra node reset %s --graceful=false --reboot, and then run thyra bootstrap", name, name)
		}

		// Everything that talks to Kubernetes would lose it, this command first.
		if u, err := url.Parse(b.inv.Cluster.Endpoint); err == nil && m.Address != "" && u.Hostname() == m.Address {
			return nil, nil, fmt.Errorf("the cluster's endpoint is %s's own address, %s. Change spec.endpoint in %s/%s to a virtual IP, or to the address of another control plane (see https://github.com/vehagn/thyra/blob/main/docs/networks-and-disks.md#moving-the-endpoint), commit it, and run thyra sync if %s still runs. Then try again",
				name, m.Address, b.w.Path(), render.ClusterFile, name)
		}
	}

	if l.policy, err = gates.Load(b.w.ClusterDir()); err != nil {
		return nil, nil, err
	}

	bundle, err := b.w.Bundle()
	if err != nil {
		return nil, nil, err
	}

	runner, done, err := b.checkout.Runner(ctx, bundle, l.rest)
	if err != nil {
		return nil, nil, err
	}

	l.runner = runner
	if l.silent = l.dial(ctx); l.silent == nil {
		l.disk, l.diskWords = b.system(ctx, bundle, m)
	}

	return l, func() {
		if l.node != nil {
			l.node.Close()
		}

		done()
	}, nil
}

// dial connects to the machine itself, and asks its Talos version.
func (l *leaver) dial(ctx context.Context) (err error) {
	if l.m.Address == "" {
		return errors.New("there's no address for it in git")
	}

	l.node, l.version, err = rollout.Reach(ctx, l.runner.Machines, l.m)

	return err
}

// silence is why a machine doesn't answer, for a message that says already that it doesn't.
func silence(err error) string {
	return strings.TrimPrefix(err.Error(), rollout.ErrNotReachable.Error()+": ")
}

// canLeave checks that etcd can do without a control plane.
func (b *bootstrapper) canLeave(ctx context.Context, l *leaver) error {
	if isControlPlane(l.m) {
		if err := etcdHealthy(ctx, l.runner.Gates); err != nil {
			return fmt.Errorf("etcd isn't healthy without %s, so %s has to stay: %w", l.m.Name, l.m.Name, err)
		}
	}

	return nil
}

// confirmLeave says what is about to happen to a machine and asks. Where the cluster isn't
// well, or the machine doesn't answer, only you can say that it may go: --yes doesn't.
func (b *bootstrapper) confirmLeave(ctx context.Context, l *leaver) error {
	name, doubt := l.m.Name, ""

	if err := b.canLeave(ctx, l); err != nil {
		return err
	}

	if l.silent != nil {
		doubt = "it doesn't answer"
		if !l.replaced || !b.p.Interactive() { // else whoComes has said so
			ui.Warn("%s doesn't answer%s: %s", name, ui.Prefixed(" at ", l.m.Address), silence(l.silent))
		}

		ui.Info("It can't be drained or wiped like this. If it still works, turn it on, and run this again")
		ui.Info("If it has a new address, change spec.address in %s first, and commit it", b.machinePath(name))
		ui.Info("Once it's out, don't start it from its old system disk. To wipe that, boot its ISO, and pick Reset system disk")
	} else {
		ui.OK("%s answers, and runs Talos %s", name, l.version)

		if results := l.runner.Gates.Check(ctx, l.policy.Gates); !gates.AllOK(results) {
			doubt = "the cluster isn't healthy"
			ui.Warn("The cluster isn't healthy, since these gates fail: %s", gates.Failing(results))
		}

		ui.Info("We'll drain it and wipe its system disk%s, before it %s", inWords(l.disk, l.diskWords), map[bool]string{true: "reboots", false: "turns itself off"}[b.o.Reboot])
		ui.Info("Data on its other disks is kept")
		cluster.WarnBare(ctx, l.runner, name)
	}

	if n := len(l.rest.ControlPlaneAddresses()); isControlPlane(l.m) {
		ui.Info("It leaves etcd, which continues with %d %s%s", n, ui.Plural(n, "member", "members"), map[bool]string{true: " (and stops if either of them does)"}[n == 2])
	}

	ui.Info("Its Kubernetes node and its file in git will be removed")

	switch {
	case !l.replaced || b.o.SharedISO:
	case l.medium != nil:
		ui.Info("It gets a new token, so we first write a new ISO to its boot medium, %s (%s)", l.medium.ID, l.medium.Describe())
	case b.o.Reboot:
		ui.Info("It gets a new token, so its boot medium needs a new ISO. We build that first, and wait until you've written it")
	default:
		ui.Info("The one that takes its place gets a new token, so it has to boot from a new ISO")
	}

	switch {
	case b.o.Yes && doubt == "":
		return nil
	case b.o.Yes:
		return fmt.Errorf("%s is left as it is, since %s. Run it without --yes to take it out anyway", name, doubt)
	case !b.p.Interactive():
		return fmt.Errorf("we need your OK to take %s out of the cluster. Run it on a terminal, or pass --yes", name)
	}

	which := ""
	if l.disk != "" {
		which = ", " + l.disk + ","
	}

	question := "Take " + name + " out of the cluster? (Its system disk" + which + " will be wiped)"
	if l.silent != nil {
		question = "Take " + name + " out of the cluster anyway?"
	}

	b.p.ForgetTyped()

	ok, err := b.p.YesNo(question, false)
	if err == nil && !ok {
		err = fmt.Errorf("stopped. %s is left as it is", name)
	}

	return err
}

// inWords is a system disk's name in the middle of a sentence, or nothing if we don't know it.
func inWords(id, words string) string {
	if id == "" {
		return ""
	}

	return ", " + id + " (" + words + ")"
}

// leave takes a machine out of the cluster. Its Machine goes last, so the same command goes
// on where one was interrupted.
func (b *bootstrapper) leave(ctx context.Context, l *leaver) error {
	if l.node != nil {
		if err := b.wipe(ctx, l); err != nil {
			return err
		}
	}

	if err := b.goesFrom(ctx, l); err != nil {
		return err
	}

	if !l.replaced {
		if err := b.forgetToken(l.m.Name); err != nil {
			return err
		}
	}

	if err := os.Remove(clusterdir.MachineFile(b.w.ClusterDir(), l.m.Name)); err != nil {
		return err
	}

	return b.forgetMachine(ctx, l.m.Name)
}

// goesFrom takes a machine out of etcd and Kubernetes, if it's still there.
func (b *bootstrapper) goesFrom(ctx context.Context, l *leaver) error {
	every := cmp.Or(l.runner.Interval, 5*time.Second)

	if isControlPlane(l.m) {
		if err := ui.Poll(ctx, l.m.Name+" is out of etcd", b.o.Timeout, every, func(ctx context.Context) (bool, error) {
			err := l.leaveEtcd(ctx)

			return err == nil, err
		}); err != nil {
			return err
		}
	}

	return ui.Poll(ctx, l.m.Name+" is out of Kubernetes", b.o.Timeout, every, func(ctx context.Context) (bool, error) {
		err := l.runner.Kube.CoreV1().Nodes().Delete(ctx, l.m.Name, metav1.DeleteOptions{})

		return err == nil || apierrors.IsNotFound(err), err
	})
}

// wipe drains a machine, and has Talos take it out of etcd, wipe its system disk and switch
// it off, or reboot it. It is over once the machine has stopped answering.
func (b *bootstrapper) wipe(ctx context.Context, l *leaver) error {
	name := l.m.Name

	drained := false

	if limit := time.Duration(l.policy.DrainTimeout); *l.policy.Drain {
		s := ui.Begin("Draining %s. Its pods move to other machines %s", name, ui.Style(ui.Dim, "(up to "+ui.Duration(limit)+")"))

		var err error
		drained, err = l.runner.Drain(ctx, name, limit)

		switch {
		case ctx.Err() != nil:
			s.End()

			return ctx.Err()
		case err == nil:
			s.Succeed("%s is drained", name)
		default:
			s.Fail("%s", ui.Capitalise(err.Error()))

			b.p.ForgetTyped()

			ok, askErr := b.p.YesNo("Wipe "+name+" anyway? (The pods still running there stop at once)", false)
			if askErr != nil || !ok {
				return errors.Join(askErr, fmt.Errorf("%s isn't drained, so it stays in the cluster", name))
			}
		}
	}

	r, ok := l.node.(rollout.Resetter)
	if !ok {
		return errors.New("resets are not supported")
	}

	if err := r.Reset(ctx, rollout.ResetOptions{WipeMode: "all", Graceful: true, Reboot: b.o.Reboot}); err != nil {
		if drained { // it stays, so its pods may too
			if still := l.runner.Uncordon(ctx, name); still != nil {
				ui.Hint("%s is still drained, so it doesn't get any new pods until you run %s", name, ui.Code("kubectl uncordon "+name))
			}
		}

		return fmt.Errorf("couldn't reset %s: %w", name, err)
	}

	err := stops(ctx, l.node, name+" is wiped and "+map[bool]string{true: "restarting", false: "turned off"}[b.o.Reboot],
		b.o.Timeout, cmp.Or(l.runner.Interval, 5*time.Second))
	if err != nil {
		return fmt.Errorf("%w. To find out why, take a look at its screen, or run talosctl dmesg. To wipe it anyway, run thyra node reset %s --graceful=false", err, name)
	}

	return nil
}

// stops waits until a machine that Talos resets has stopped answering: until then it passes
// for installed.
func stops(ctx context.Context, node rollout.Node, what string, timeout, every time.Duration) error {
	silent := 0

	return ui.Poll(ctx, what, timeout, every, func(ctx context.Context) (bool, error) {
		if _, err := node.Version(ctx); err != nil {
			silent++

			return silent == 3, err
		}

		silent = 0

		return false, errors.New("it still answers")
	})
}

// leaveEtcd takes the machine out of etcd through another control plane, unless it left by
// itself as Talos reset it.
func (l *leaver) leaveEtcd(ctx context.Context) error {
	var errs []error

	for _, addr := range l.rest.ControlPlaneAddresses() {
		node, err := l.runner.Machines.Node(ctx, addr)
		if err != nil {
			errs = append(errs, err)

			continue
		}
		defer node.Close()

		r, ok := node.(rollout.EtcdRemover)
		if !ok {
			return errors.New("removing etcd members is not supported")
		}

		if _, err = r.RemoveEtcdMember(ctx, l.m.Name, l.m.Address); err == nil {
			return nil
		}

		errs = append(errs, fmt.Errorf("%s: %w", addr, err))
	}

	return errors.Join(errs...)
}

// ownFile is a machine's Machine, from the file that it has to itself.
func (b *bootstrapper) ownFile(name string) (*v1alpha1.Machine, error) {
	doc, err := clusterdir.ReadMachine(clusterdir.MachineFile(b.w.ClusterDir(), name))
	if err != nil || doc.Metadata.Name != name {
		return nil, fmt.Errorf("%s needs a file of its own, %s: %w", name, b.machinePath(name), cmp.Or(err, errors.New("there's another machine in it")))
	}

	return doc, nil
}

// machinePath is where a machine's Machine is in the repository.
func (b *bootstrapper) machinePath(name string) string {
	return filepath.ToSlash(b.w.Rel(clusterdir.MachineFile(b.w.ClusterDir(), name)))
}

// forgetMachine commits that a machine is gone, with nothing else in the commit, and has the
// state folder know.
func (b *bootstrapper) forgetMachine(ctx context.Context, name string) error {
	if file := b.machinePath(name); b.g.Committed(file) {
		if err := b.commitAndPush(git.CommitMessage(b.inv.Cluster.Name, "chore", "remove "+name), file); err != nil {
			return err
		}
	}

	if err := b.reload(); err != nil {
		return err
	}

	if err := b.record(ctx, []string{name}); err != nil {
		return err
	}

	// The endpoints in your talosconfig are the control planes.
	return cluster.WriteAccess(b.w)
}
