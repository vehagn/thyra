package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/gates"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/workspace"
)

const nodeRemoveUsage = `usage: thyra node remove <name> [flags]

Take a machine out of the cluster for good. It checks that the cluster can do without it,
and asks. Then the machine is drained, leaves etcd, is wiped and switches itself off, and
its Kubernetes node and its Machine in git go. The other machines stay as they are.

  · a machine that doesn't answer can't be drained or wiped. The rest happens all the same,
    so don't switch it on again with the system disk it has
  · only its system disk is wiped: its other disks keep what is on them
  · its token and boot ISO stay in .thyra/, and thyra node add uses them again
  · run it again to go on after an interruption`

func cmdNodeRemove(args []string) error {
	var o bootstrapOptions

	fs := flag.NewFlagSet("node remove", flag.ContinueOnError)
	fs.BoolVar(&o.yes, "yes", false, "don't ask; where only you can decide, stop")
	fs.BoolVar(&o.noPush, "no-push", false, "commit, but don't push")
	fs.DurationVar(&o.timeout, "timeout", 30*time.Minute, "how long the machine may take to leave etcd, wipe its disk and switch itself off")

	names, err := parseArgs(fs, args)
	if err != nil {
		return err
	}

	if len(names) != 1 {
		return errors.New(nodeRemoveUsage)
	}

	return onCluster(&o, "thyra node remove", names, func(ctx context.Context, b *bootstrapper) error {
		return b.remove(ctx, names[0])
	})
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
}

func (b *bootstrapper) remove(ctx context.Context, name string) error {
	waiting := b.w.File(workspace.WaitingDir, name)

	switch _, listed := b.inv.Machine(name); {
	case !listed && b.inHead(name): // an earlier run stopped at the commit
		if err := b.forgetMachine(ctx, name); err != nil {
			return err
		}
	case !listed && fileExists(waiting):
		okf("%s hadn't joined the cluster: it is no longer awaited", name)

		return os.RemoveAll(waiting)
	default:
		if _, err := b.takeOut(ctx, name, false); err != nil {
			return err
		}
	}

	// It may have waited for its config, and never installed.
	if err := os.RemoveAll(waiting); err != nil {
		return err
	}

	okf("%s is out of the cluster", ui.style(styleBold, name))
	hintf("its token and boot ISO stay in .thyra/: %s uses them again", code("thyra node add "+name))

	return nil
}

// takeOut takes a machine out of the cluster once you say so, and returns the Machine it
// had. That is kept for another one, or for the machine itself, to take its place.
func (b *bootstrapper) takeOut(ctx context.Context, name string, replace bool) (*v1alpha1.Machine, error) {
	section("Take %s out of the cluster", name)

	l, done, err := b.leaver(ctx, name)
	if err != nil {
		return nil, err
	}
	defer done()

	if replace {
		if err := b.whoComes(ctx, l); err != nil {
			return nil, err
		}
	}

	if err := b.confirmLeave(ctx, l); err != nil {
		return nil, err
	}

	if replace {
		if err := b.keepPrevious(l.doc); err != nil {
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
		return nil, nil, fmt.Errorf("no machine %s in %s/%s (if Kubernetes still shows it: kubectl delete node %s)", name, b.w.Path(), render.MachinesFolder, name)
	}

	doc, err := b.ownFile(name)
	if err != nil {
		return nil, nil, err
	}

	l := &leaver{m: m, doc: doc, rest: without(b.inv, name)}

	if isControlPlane(m) {
		if len(l.rest.ControlPlaneAddresses()) == 0 {
			return nil, nil, fmt.Errorf("%s is the only control plane: without it there is no cluster (thyra node reset %s --graceful=false --reboot wipes it, and thyra bootstrap then starts a new cluster on it)", name, name)
		}

		// Everything that talks to Kubernetes would lose it, this command first.
		if u, err := url.Parse(b.inv.Cluster.Endpoint); err == nil && m.Address != "" && u.Hostname() == m.Address {
			return nil, nil, fmt.Errorf("the cluster's endpoint is %s's own address, %s. Set spec.endpoint in %s/%s to a virtual IP, or to another control plane's address, commit, and run thyra sync if %s still runs. Then try again",
				name, m.Address, b.w.Path(), render.ClusterFile, name)
		}
	}

	if l.policy, err = gates.Load(b.w.ClusterDir()); err != nil {
		return nil, nil, err
	}

	bundle, err := secrets.LoadBundle(b.w.File(workspace.SecretsBundle))
	if err != nil {
		return nil, nil, err
	}

	runner, done, err := b.opts.syncTargets(ctx, bundle, l.rest)
	if err != nil {
		return nil, nil, err
	}

	l.runner = runner
	l.silent = l.dial(ctx)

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
		return errors.New("its Machine has no address")
	}

	l.node, l.version, err = rollout.Reach(ctx, l.runner.Machines, l.m)

	return err
}

// wiped is what a machine does once it is wiped.
func (b *bootstrapper) wiped() string {
	return map[bool]string{true: "reboots", false: "switches itself off"}[b.o.reboot]
}

// confirmLeave says what is about to happen to a machine and asks. Where the cluster isn't
// well, or the machine doesn't answer, only you can say that it may go: --yes doesn't.
func (b *bootstrapper) confirmLeave(ctx context.Context, l *leaver) error {
	name, doubt := l.m.Name, ""

	if isControlPlane(l.m) {
		if err := etcdHealthy(ctx, l.runner.Gates); err != nil {
			return fmt.Errorf("etcd isn't healthy without %s, so it can't let %s go: %w", name, name, err)
		}
	}

	if l.silent != nil {
		doubt = "it doesn't answer"
		warnf("%s doesn't answer at %s: %v", name, orDefault(l.m.Address, "any address"), l.silent)
		infof("it can't be drained or wiped so: if it still works, switch it on, or commit the address it has now (spec.address in %s), and run this again", b.machinePath(name))
		infof("once it is out, don't start it from the system disk it has: Reset system disk, in its ISO's boot menu, wipes that")
	} else {
		okf("%s answers, with Talos %s", name, l.version)

		if results := l.runner.Gates.Check(ctx, l.policy.Gates); !gates.AllOK(results) {
			doubt = "not every rollout gate passes"
			warnf("%s: %s", doubt, gates.Failing(results))
		}

		infof("it is drained, its system disk is wiped, and it %s", b.wiped())
		infof("its other disks keep what is on them")
	}

	if n := len(l.rest.ControlPlaneAddresses()); isControlPlane(l.m) {
		infof("it leaves etcd, which goes on with %d member(s)%s", n, map[bool]string{true: ", and stops when either does"}[n == 2])
	}

	infof("its Kubernetes node and its Machine in git go")

	switch {
	case b.o.yes && doubt == "":
		return nil
	case b.o.yes:
		return fmt.Errorf("%s stays as it is, since %s: without --yes you can say that it goes all the same", name, doubt)
	case !b.p.interactive():
		return fmt.Errorf("%s stays as it is without a yes: run it on a terminal, or pass --yes", name)
	}

	ok, err := b.p.yesNo("Take "+name+" out of the cluster?", false)
	if err == nil && !ok {
		err = fmt.Errorf("stopped: %s stays as it is", name)
	}

	return err
}

// leave takes a machine out of the cluster. Its Machine goes last, so the same command goes
// on where one was interrupted.
func (b *bootstrapper) leave(ctx context.Context, l *leaver) error {
	if l.node != nil {
		if err := b.wipe(ctx, l); err != nil {
			return err
		}
	}

	every := cmp.Or(l.runner.Interval, 5*time.Second)

	if isControlPlane(l.m) {
		if err := poll(ctx, l.m.Name+" is out of etcd", b.o.timeout, every, func(ctx context.Context) (bool, error) {
			err := l.leaveEtcd(ctx)

			return err == nil, err
		}); err != nil {
			return err
		}
	}

	if err := poll(ctx, l.m.Name+" is out of Kubernetes", b.o.timeout, every, func(ctx context.Context) (bool, error) {
		err := l.runner.Kube.CoreV1().Nodes().Delete(ctx, l.m.Name, metav1.DeleteOptions{})

		return err == nil || apierrors.IsNotFound(err), err
	}); err != nil {
		return err
	}

	if err := os.Remove(machineFile(b.w.ClusterDir(), l.m.Name)); err != nil {
		return err
	}

	return b.forgetMachine(ctx, l.m.Name)
}

// wipe drains a machine, and has Talos take it out of etcd, wipe its system disk and switch
// it off, or reboot it. It is over once the machine has stopped answering.
func (b *bootstrapper) wipe(ctx context.Context, l *leaver) error {
	name := l.m.Name

	if limit := time.Duration(l.policy.DrainTimeout); *l.policy.Drain {
		s := begin("draining %s: its pods move to other machines %s", name, ui.style(styleDim, "(up to "+limit.String()+")"))

		_, err := l.runner.Drain(ctx, name, limit)

		switch {
		case ctx.Err() != nil:
			s.end()

			return ctx.Err()
		case err == nil:
			s.succeed("%s is drained", name)
		default:
			s.fail("%v", err)

			ok, askErr := b.p.yesNo("Wipe "+name+" all the same? What runs there stops at once", false)
			if askErr != nil || !ok {
				return errors.Join(askErr, fmt.Errorf("%s isn't drained, and stays: kubectl uncordon %s lets pods run there again", name, name))
			}
		}
	}

	r, ok := l.node.(rollout.Resetter)
	if !ok {
		return errors.New("resets are not supported")
	}

	if err := r.Reset(ctx, rollout.ResetOptions{WipeMode: "all", Graceful: true, Reboot: b.o.reboot}); err != nil {
		return fmt.Errorf("reset %s: %w", name, err)
	}

	err := stops(ctx, l.node, name+" stops, wipes its disk and "+b.wiped(), b.o.timeout, cmp.Or(l.runner.Interval, 5*time.Second))
	if err != nil {
		return fmt.Errorf("%w (its console says why, and so does talosctl dmesg; thyra node reset %s --graceful=false wipes it as it is)", err, name)
	}

	return nil
}

// stops waits until a machine that Talos resets has stopped answering: until then it passes
// for installed.
func stops(ctx context.Context, node rollout.Node, what string, timeout, every time.Duration) error {
	silent := 0

	return poll(ctx, what, timeout, every, func(ctx context.Context) (bool, error) {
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

// inHead reports whether git's last commit lists a machine.
func (b *bootstrapper) inHead(name string) bool {
	_, err := b.g.run("cat-file", "-e", "HEAD:./"+b.machinePath(name))

	return err == nil
}

// ownFile is a machine's Machine, from the file that it has to itself.
func (b *bootstrapper) ownFile(name string) (*v1alpha1.Machine, error) {
	doc, err := readMachine(machineFile(b.w.ClusterDir(), name))
	if err != nil || doc.Metadata.Name != name {
		return nil, fmt.Errorf("%s has to be in a file of its own, %s: %w", name, b.machinePath(name), cmp.Or(err, errors.New("another machine is in that")))
	}

	return doc, nil
}

// machinePath is where a machine's Machine is in the repository.
func (b *bootstrapper) machinePath(name string) string {
	return filepath.ToSlash(relPath(b.w, machineFile(b.w.ClusterDir(), name)))
}

// forgetMachine commits that a machine is gone, with nothing else in the commit, and has the
// state folder know.
func (b *bootstrapper) forgetMachine(ctx context.Context, name string) error {
	if b.inHead(name) {
		if err := b.commitAndPush("take out "+name, b.machinePath(name)); err != nil {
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
	return b.accessFiles()
}
