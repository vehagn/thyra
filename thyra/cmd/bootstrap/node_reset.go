package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	flag "github.com/spf13/pflag"

	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/cmd/cluster"
	"github.com/vehagn/thyra/thyra/cmd/flash"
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
    or on the last control plane. With --reboot, thyra bootstrap then starts a new cluster on it`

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

		name := pos[0]

		if *wait {
			set := false

			fs.Visit(func(f *flag.Flag) { set = set || f.Name == "reboot" })

			if set && !*reboot {
				return errors.New("--wait needs --reboot, since a machine that shuts down never reaches maintenance mode")
			}

			*reboot = true
		}

		o := rollout.ResetOptions{
			WipeMode: *wipeMode, SystemLabels: ui.SplitList(*labels), UserDisks: ui.SplitList(*disks),
			Graceful: *graceful, Reboot: *reboot,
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

		m, ok := l.Result.Inventory.Machine(name)

		switch {
		case !ok:
			return cli.UnknownMachine(name, "the last commit", cli.MachineNames())
		case m.Address == "":
			return fmt.Errorf("there's no address for %s in git, so we can't reach it", name)
		}

		ui.Section("Reset %s (%s, %s)", name, cli.RoleWords(m.Role), m.Address)
		ui.Info("This wipes %s", describeWipe(o))

		if o.WipeMode != "user-disks" {
			if id, words := flash.SystemDisk(ctx, bundle, m); id != "" {
				ui.Info("Its system disk is %s (%s)", id, words)
			}
		}

		switch {
		case o.Graceful && m.Role == "controlplane":
			ui.Info("It's drained and leaves etcd first")
		case o.Graceful:
			ui.Info("It's drained first")
		}

		if o.Reboot {
			ui.Info("Then it reboots")
		} else {
			ui.Info("Then it shuts down")
		}

		if left := len(l.Result.Inventory.ControlPlaneAddresses()) - 1; isControlPlane(m) && o.WipeMode != "user-disks" {
			switch {
			case left == 0:
				ui.Warn("%s is the only control plane, so this deletes the cluster, along with the state of Kubernetes in etcd", name)
				ui.Hint("You can save a copy of that first with %s", ui.Code("thyra backup"))
			case left == 1 && !o.Graceful:
				ui.Warn("Without %s, only one of two etcd members is left, so etcd stops until it's back. To make it leave etcd first, leave out --graceful=false", name)
			}
		}

		if !*yes {
			p := ui.NewPrompter(false)
			if !p.Interactive() {
				return fmt.Errorf("we need your OK to reset %s. Run it on a terminal, or pass --yes", name)
			}

			p.ForgetTyped()

			ok, err := p.YesNo("Reset "+name+"?", false)
			if err != nil {
				return err
			}

			if !ok {
				return fmt.Errorf("stopped. %s is left as it is", name)
			}
		}

		node, err := rollout.AdminNode(ctx, bundle, m)
		if err != nil {
			return fmt.Errorf("%s doesn't answer: %s. It may be turned off, already reset, or in maintenance mode", name, silence(err))
		}
		defer node.Close()

		r, ok := node.(rollout.Resetter)
		if !ok {
			return errors.New("resets are not supported")
		}

		if err := r.Reset(ctx, o); err != nil {
			if o.Graceful {
				ui.Hint("If draining or leaving etcd can't work, e.g. in a broken cluster, try again with %s", ui.Code("--graceful=false"))
			}

			return fmt.Errorf("couldn't reset %s: %w", name, err)
		}

		ui.OK("%s is resetting", name)

		if err := forgetMachine(l.Planner.State, name); err != nil {
			return err
		}

		if err := stops(ctx, node, name+" stops and is wiped", *timeout, 5*time.Second); err != nil {
			return fmt.Errorf("%w. To find out why, take a look at its screen, or run talosctl dmesg", err)
		}

		if *wait {
			ui.Info("Waiting for maintenance mode (up to %s)", ui.Duration(*timeout))

			log := slog.New(slog.NewTextHandler(os.Stderr, nil))
			if err := rollout.WaitForMaintenance(ctx, log, m.Address, *timeout, 5*time.Second); err != nil {
				return err
			}

			ui.OK("%s is in maintenance mode", name)
		}

		return nil
	}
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
