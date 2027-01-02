package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	flag "github.com/spf13/pflag"

	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/cmd/cluster"
	"github.com/vehagn/thyra/thyra/cmd/flash"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/state"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// NodeResetUsage is the help of thyra node reset.
const NodeResetUsage = `usage: thyra node reset <name> [--wipe-mode all|system-disk|user-disks]
       [--system-labels-to-wipe STATE,EPHEMERAL] [--user-disks-to-wipe /dev/sdb]
       [--graceful=false] [--reboot] [--wait] [--yes]

Wipe a machine, like talosctl reset does. By default, it's drained and leaves etcd before its
whole system disk is wiped, Talos included, and then it shuts down. We look the machine up at
the head of the branch, and use the cluster's secrets to reach it. Since git still lists it
afterwards, thyra plan will want to install it again.

  · To install it again, use thyra node replace <name>, which wipes the machine and takes it
    back into the cluster. To take it out for good, use thyra node remove <name>
  · --system-labels-to-wipe STATE,EPHEMERAL keeps Talos installed. With --reboot, it then
    boots from its disk into maintenance mode, and --wait waits for that
  · --wipe-mode user-disks --user-disks-to-wipe /dev/sdb only wipes other disks
  · --graceful=false is for when draining or leaving etcd can't work, e.g. in a broken cluster
    or on the last control plane node. With --reboot, thyra bootstrap then starts a new cluster on it`

// CmdNodeReset wipes one machine with Talos's reset, as topf reset and talosctl reset do.
func CmdNodeReset(fs *flag.FlagSet) cli.RunIn {
	wipeMode := fs.String("wipe-mode", "all", "which disks to wipe: "+strings.Join(rollout.WipeModes(), ", "))
	labels := fs.String("system-labels-to-wipe", "", "only wipe these system partitions, comma-separated (STATE,EPHEMERAL keeps Talos installed)")
	disks := fs.String("user-disks-to-wipe", "", "other disks to wipe, comma-separated (e.g. /dev/sdb)")
	graceful := fs.Bool("graceful", true, "drain the node and leave etcd first")
	reboot := fs.Bool("reboot", false, "reboot after the wipe instead of shutting down")
	wait := fs.Bool("wait", false, "reboot, then wait until the machine is in maintenance mode")
	timeout := fs.Duration("timeout", 15*time.Minute, "how long the machine may take to stop, and to reach maintenance mode with --wait")
	yes := fs.Bool("yes", false, "don't ask")

	return func(ctx context.Context, w *workspace.Workspace, pos []string) error {
		if len(pos) != 1 {
			return cli.WhichMachine(NodeResetUsage)
		}

		if *wait && !*reboot && fs.Changed("reboot") {
			return errors.New("--wait needs --reboot, since a machine that shuts down never reaches maintenance mode")
		}

		o := rollout.ResetOptions{
			WipeMode: *wipeMode, SystemLabels: ui.SplitList(*labels), UserDisks: ui.SplitList(*disks),
			Graceful: *graceful, Reboot: *reboot || *wait,
		}

		if _, err := o.Request(); err != nil {
			return err
		}

		c := &cluster.Checkout{Workspace: w}

		bundle, err := c.Bundle()
		if err != nil {
			return err
		}

		unlock, err := c.Lock()
		if err != nil {
			return err
		}
		defer unlock()

		l, err := c.LookAway(ctx)
		if err != nil {
			return err
		}
		defer l.Close()

		m, ok := l.Result.Inventory.Machine(pos[0])

		switch {
		case !ok:
			return cli.UnknownMachine(pos[0], "the last commit", cli.MachineNames())
		case m.Address == "":
			return fmt.Errorf("there's no address for %s in git, so we can't reach it", pos[0])
		}

		r := &nodeReset{o: o, m: m, bundle: bundle, state: l.Planner.State, timeout: *timeout}
		r.describe(ctx, len(l.Result.Inventory.ControlPlaneAddresses())-1)

		if !*yes {
			if err := r.confirm(); err != nil {
				return err
			}
		}

		if err := r.run(ctx); err != nil || !*wait {
			return err
		}

		return r.maintenance(ctx)
	}
}

// nodeReset wipes one machine.
type nodeReset struct {
	o       rollout.ResetOptions
	m       render.Machine
	bundle  *secrets.Bundle
	state   state.Dir
	timeout time.Duration
}

// describe says what happens to the machine, and what that means for the cluster, which has this many
// other control plane nodes.
func (r *nodeReset) describe(ctx context.Context, others int) {
	ui.Section("Reset %s (%s, %s)", r.m.Name, cli.RoleWords(r.m.Role), r.m.Address)
	ui.Info("This wipes %s", describeWipe(r.o))

	wipesSystem := r.o.WipeMode != "user-disks"
	if wipesSystem {
		if id, words := flash.SystemDisk(ctx, r.bundle, r.m); id != "" {
			ui.Info("Its system disk is %s (%s)", id, words)
		}
	}

	switch {
	case r.o.Graceful && isControlPlane(r.m):
		ui.Info("It's drained and leaves etcd first")
	case r.o.Graceful:
		ui.Info("It's drained first")
	}

	if r.o.Reboot {
		ui.Info("Then it reboots")
	} else {
		ui.Info("Then it shuts down")
	}

	switch {
	case !isControlPlane(r.m) || !wipesSystem:
	case others == 0:
		ui.Warn("%s is the only control plane node, so this deletes the cluster, along with the state of Kubernetes in etcd", r.m.Name)
		ui.Hint("You can save a copy of that first with %s", ui.Code("thyra backup"))
	case others == 1 && !r.o.Graceful:
		ui.Warn("Without %s, only one of two etcd members is left, so etcd stops until it's back. To make it leave etcd first, leave out --graceful=false", r.m.Name)
	}
}

// confirm asks whether to go on.
func (r *nodeReset) confirm() error {
	p := ui.NewPrompter(false)
	if !p.Interactive() {
		return fmt.Errorf("we need your OK to reset %s. Run it on a terminal, or pass --yes", r.m.Name)
	}

	p.ForgetTyped()

	ok, err := p.YesNo("Reset "+r.m.Name+"?", false)
	if err == nil && !ok {
		err = fmt.Errorf("stopped. %s is left as it is", r.m.Name)
	}

	return err
}

// run has the machine wipe itself, and waits until it stops.
func (r *nodeReset) run(ctx context.Context) error {
	name := r.m.Name

	node, err := rollout.AdminNode(ctx, r.bundle, r.m)
	if err != nil {
		return fmt.Errorf("%s doesn't answer: %s. It may be turned off, already reset, or in maintenance mode", name, silence(err))
	}
	defer node.Close()

	resetter, ok := node.(rollout.Resetter)
	if !ok {
		return errors.New("resets are not supported")
	}

	if err := resetter.Reset(ctx, r.o); err != nil {
		if r.o.Graceful {
			ui.Hint("If draining or leaving etcd can't work, e.g. in a broken cluster, try again with %s", ui.Code("--graceful=false"))
		}

		return fmt.Errorf("couldn't reset %s: %w", name, err)
	}

	ui.OK("%s is resetting", name)

	if err := forgetMachine(r.state, name); err != nil {
		return err
	}

	if err := stops(ctx, node, name+" stops and is wiped", r.timeout, 5*time.Second); err != nil {
		return fmt.Errorf("%w. To find out why, take a look at its screen, or run talosctl dmesg", err)
	}

	return nil
}

// maintenance waits until the machine is in maintenance mode.
func (r *nodeReset) maintenance(ctx context.Context) error {
	ui.Info("Waiting for maintenance mode (up to %s)", ui.Duration(r.timeout))

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := rollout.WaitForMaintenance(ctx, log, r.m.Address, r.timeout, 5*time.Second); err != nil {
		return err
	}

	ui.OK("%s is in maintenance mode", r.m.Name)

	return nil
}

// forgetMachine drops a reset machine from the state folder, so the next plan installs it
// again rather than expect it to answer with the cluster's certificate.
func forgetMachine(dir state.Dir, name string) error {
	known, err := dir.Forget(name)
	if err != nil {
		return fmt.Errorf("forgetting %s in the state folder: %w", name, err)
	}

	if known {
		ui.Info("Git still lists %s, so thyra plan will want to install it again", name)
	}

	return nil
}

// describeWipe says in words what a reset wipes.
func describeWipe(o rollout.ResetOptions) string {
	var parts []string

	if o.WipeMode != "user-disks" {
		if len(o.SystemLabels) > 0 {
			parts = append(parts, "the system partitions "+strings.Join(o.SystemLabels, ", ")+" (Talos stays installed)")
		} else {
			parts = append(parts, "the whole system disk, Talos included")
		}
	}

	if len(o.UserDisks) > 0 {
		parts = append(parts, strings.Join(o.UserDisks, ", "))
	}

	return strings.Join(parts, " and ")
}
