package main

import (
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/vehagn/thyra/thyra/rollout"
)

const nodeResetUsage = `usage: thyra node reset <name> [--wipe-mode all|system-disk|user-disks]
       [--system-labels-to-wipe STATE,EPHEMERAL] [--user-disks-to-wipe /dev/sdb]
       [--graceful=false] [--reboot] [--wait] [--yes]

Wipe a machine, as talosctl reset does: by default its whole system disk, Talos itself
included, after it drained and left etcd, and then it shuts down. The machine is found
at the signed head of the branch, reached with a certificate minted from the secrets
bundle, and forgotten by this state folder: the next plan installs it again.

  · to reinstall it, keep its boot medium in and --reboot: it boots that, enrols, and gets
    its config from Thyra again (unlocked, or thyra approve)
  · --system-labels-to-wipe STATE,EPHEMERAL keeps Talos installed: with --reboot it boots
    from its disk into maintenance mode, and --wait waits for that
  · --wipe-mode user-disks --user-disks-to-wipe /dev/sdb wipes only other disks
  · --graceful=false when draining or leaving etcd can't work: a broken cluster, or the
    last control plane`

// cmdNodeReset wipes one machine with Talos's reset, as topf reset and talosctl reset do.
func cmdNodeReset(args []string) error {
	fs := flag.NewFlagSet("node reset", flag.ContinueOnError)
	opts := addGitFlags(fs)
	secretsFile := fs.String("secrets", env("THYRA_SECRETS", ""), "the cluster's Talos secrets bundle (THYRA_SECRETS)")
	wipeMode := fs.String("wipe-mode", "all", "which disks to wipe: "+strings.Join(rollout.WipeModes(), ", "))
	labels := fs.String("system-labels-to-wipe", "", "wipe only these system partitions, comma-separated (STATE,EPHEMERAL keeps Talos installed)")
	disks := fs.String("user-disks-to-wipe", "", "other disks to wipe, comma-separated (/dev/sdb)")
	graceful := fs.Bool("graceful", true, "drain the node and leave etcd first")
	reboot := fs.Bool("reboot", false, "reboot after the wipe instead of shutting down")
	wait := fs.Bool("wait", false, "reboot, then wait until the machine is in maintenance mode")
	timeout := fs.Duration("timeout", 15*time.Minute, "how long --wait waits")
	yes := fs.Bool("yes", false, "don't ask")

	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}

	if len(pos) != 1 {
		return errors.New(nodeResetUsage)
	}

	name := pos[0]

	if *wait {
		set := false

		fs.Visit(func(f *flag.Flag) { set = set || f.Name == "reboot" })

		if set && !*reboot {
			return errors.New("--wait needs --reboot: a machine that shuts down never reaches maintenance mode")
		}

		*reboot = true
	}

	o := rollout.ResetOptions{
		WipeMode: *wipeMode, SystemLabels: splitList(*labels), UserDisks: splitList(*disks),
		Graceful: *graceful, Reboot: *reboot,
	}

	if _, err := o.Request(); err != nil {
		return err
	}

	ctx, stop := signalContext()
	defer stop()

	c, err := openCluster(ctx, opts, *secretsFile)
	if err != nil {
		return err
	}
	defer c.Close()

	m, ok := c.res.Inventory.Machine(name)

	switch {
	case !ok:
		return fmt.Errorf("no machine %s at the signed head of the branch", name)
	case m.Address == "":
		return fmt.Errorf("%s has no address in its Machine: Thyra can't reach it", name)
	}

	section("Reset %s (%s, %s)", name, m.Role, m.Address)
	infof("wipes %s", describeWipe(o))

	switch {
	case o.Graceful && m.Role == "controlplane":
		infof("drains the node and leaves etcd first")
	case o.Graceful:
		infof("drains the node first")
	}

	if o.Reboot {
		infof("then reboots")
	} else {
		infof("then shuts down")
	}

	if !*yes {
		p := newPrompter(false)
		if !p.interactive() {
			return errors.New("node reset: run it on a terminal, or pass --yes")
		}

		ok, err := p.yesNo("Reset "+name+"?", false)
		if err != nil {
			return err
		}

		if !ok {
			return errors.New("not reset")
		}
	}

	cfg, err := rollout.AdminTalosConfig(c.bundle, []string{m.Address})
	if err != nil {
		return err
	}

	node, err := (&rollout.TalosMachines{Config: cfg}).Node(ctx, m.Address)
	if err != nil {
		return err
	}
	defer node.Close()

	if _, err := node.Version(ctx); err != nil {
		return fmt.Errorf("%s doesn't answer with the cluster's certificate: is it off, already reset or in maintenance mode? (%w)", name, err)
	}

	r, ok := node.(rollout.Resetter)
	if !ok {
		return errors.New("resets are not supported")
	}

	if err := r.Reset(ctx, o); err != nil {
		if o.Graceful {
			hintf("%s when draining or leaving etcd can't work (a broken cluster, the last control plane)", code("--graceful=false"))
		}

		return fmt.Errorf("reset %s: %w", name, err)
	}

	okf("%s is resetting", name)

	if err := forgetMachine(c, name); err != nil {
		return err
	}

	if *wait {
		infof("waiting for maintenance mode (up to %s)", *timeout)

		log := slog.New(slog.NewTextHandler(os.Stderr, nil))
		if err := rollout.WaitForMaintenance(ctx, log, m.Address, *timeout, 5*time.Second); err != nil {
			return err
		}

		okf("%s is in maintenance mode", name)
	}

	return nil
}

// forgetMachine drops a reset machine from the state folder, so the next plan installs it
// again rather than expect it to answer with the cluster's certificate.
func forgetMachine(c *clusterCommand, name string) error {
	st, err := c.planner.State.Load()
	if err != nil {
		return err
	}

	if h := st.HandedOver; h != nil {
		warnf("this state was handed over to %s: Thyra there still expects %s until it enrols again", h.To, name)

		return nil
	}

	if _, ok := st.Machines[name]; !ok {
		return nil
	}

	delete(st.Machines, name)

	if err := c.planner.State.Save(st); err != nil {
		return fmt.Errorf("forgetting %s in the state folder: %w", name, err)
	}

	infof("forgotten here: the next plan installs %s when it enrols again", name)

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

func splitList(s string) []string {
	var out []string

	for f := range strings.SplitSeq(s, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}

	return out
}
