package rollout

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/vehagn/thyra/thyra/gates"
	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/state"
)

// change is what a rollout does to one machine.
type change struct {
	r   *Runner
	res *plan.Result
	ro  *state.Rollout
	log *slog.Logger

	machine plan.Machine
	listed  render.Machine // as git has it
	node    Node
	// ready says that it was ready before Thyra changed it: only then is it waited for after.
	ready bool
}

// machine changes one machine, or leaves it and says so in outcome.
func (r *Runner) machine(ctx context.Context, res *plan.Result, ro *state.Rollout, m plan.Machine, config []byte, outcome plan.Outcome) error {
	c := &change{r: r, res: res, ro: ro, machine: m, log: r.log().With("machine", m.Name)}

	if len(config) == 0 {
		return errors.New("no config rendered")
	}

	if there, err := c.connect(ctx); err != nil {
		return err
	} else if !there {
		outcome.Skip[m.Name] = true

		return nil
	}

	defer func() { c.node.Close() }()

	ro.Node = m.Name

	// To Talos, a reinstall at the version it has is an upgrade like any other.
	upgrade := m.Installs()
	if upgrade {
		if err := c.upgrade(ctx); err != nil {
			return err
		}
	}

	changed, err := c.configure(ctx, config, upgrade)
	if err != nil {
		return err
	}

	if upgrade || changed {
		if err := r.gate(ctx, res, ro, state.StepGateAfter); err != nil {
			return err
		}
	}

	ro.Node, ro.Step = "", ""
	ro.Done = append(ro.Done, m.Name)

	return r.save(ro)
}

// step saves which step comes next.
func (c *change) step(name string) error {
	c.ro.Step = name

	return c.r.save(c.ro)
}

// connect opens a connection to the machine, and reports whether it's there: one that isn't installed
// yet may not be.
func (c *change) connect(ctx context.Context) (bool, error) {
	install := c.machine.Action == plan.ActionInstall

	switch {
	case c.machine.Address != "":
	case install:
		c.log.Info("skipped, since there's no address in its Machine. It gets its config when it enrols")

		return false, nil
	default:
		return false, errors.New("there's no address in its Machine")
	}

	c.listed, _ = c.res.Inventory.Machine(c.machine.Name)
	node, version, err := Reach(ctx, c.r.Machines, c.listed)

	switch {
	case errors.Is(err, ErrNotReachable) && install:
		c.log.Info("skipped, since it isn't installed yet. It gets its config when it enrols", "err", err)

		return false, nil
	case err != nil:
		return false, err
	}

	if install {
		c.log.Info("adopting an installed machine", "talos", version)
	}

	c.node = node

	return true, nil
}

// prepare waits for the cluster to be healthy before the machine changes.
func (c *change) prepare(ctx context.Context) error {
	if err := c.r.gate(ctx, c.res, c.ro, state.StepGateBefore); err != nil {
		return err
	}

	c.ready = c.isReady(ctx)

	return nil
}

// isReady says whether the machine is ready before Thyra changes it. A machine that
// isn't (a Kubernetes node still joining, say) isn't waited for after the change, which
// wouldn't make it ready either; the gates still are.
func (c *change) isReady(ctx context.Context) bool {
	if readyFor(c.res) == 0 {
		return false
	}

	why, err := c.node.Ready(ctx)
	if err != nil {
		why = err.Error()
	}

	if why != "" {
		c.log.Info("it wasn't ready before the change, so we won't wait for it afterwards", "why", why)

		return false
	}

	return true
}

// configure gives the machine its config, and reports whether that changed anything. An upgrade just
// before it has waited for the cluster already.
func (c *change) configure(ctx context.Context, config []byte, upgraded bool) (bool, error) {
	config, err := c.keepKubernetes(ctx, config)
	if err != nil {
		return false, err
	}

	changed, err := c.node.DryRun(ctx, config)
	if err != nil {
		return false, fmt.Errorf("dry run: %w", err)
	}

	if !changed {
		c.log.Info("the config is already up to date")

		return false, nil
	}

	// Not Talos's own diff: the lines around a change may be the cluster's keys.
	if live, err := c.node.Config(ctx); err == nil {
		c.log.Info("config differs", "diff", configDiff(c.machine.Name, live, config))
	}

	if !upgraded {
		if err := c.prepare(ctx); err != nil {
			return true, err
		}
	}

	if err := c.step(state.StepApply); err != nil {
		return true, err
	}

	if err := c.apply(ctx, config); err != nil {
		return true, fmt.Errorf("apply: %w", err)
	}

	c.log.Info("applied")

	return true, c.settle(ctx)
}

// keepKubernetes renders the machine again for the Kubernetes version it runs, if that
// isn't the Cluster's: tuppr's KubernetesUpgrade moves running machines (in the order
// Kubernetes needs: every API server before any kubelet), and an apply mustn't undo it.
func (c *change) keepKubernetes(ctx context.Context, config []byte) ([]byte, error) {
	live, err := c.node.KubernetesVersion(ctx)
	if err != nil {
		return nil, fmt.Errorf("Kubernetes version: %w", err)
	}

	want := c.res.Inventory.Cluster.EffectiveKubernetesVersion()
	if live == want {
		return config, nil
	}

	if c.r.Rerender == nil {
		return nil, fmt.Errorf("it's running Kubernetes %s instead of %s, and we can't render its config for that version", live, want)
	}

	c.log.Info("keeping the version of Kubernetes it's running, since tuppr takes care of upgrades", "runs", live, "cluster", want)

	return c.r.Rerender(c.machine.Name, live)
}

// apply gives the machine its config. A new network gives it a new connection.
func (c *change) apply(ctx context.Context, config []byte) error {
	differs, err := c.node.Compare(ctx, config)

	switch {
	case err != nil:
		return err
	case len(differs.Encryption) > 0:
		return checkEncryption(c.listed.Name, differs)
	case differs.Issuer != "":
		return fmt.Errorf("this config changes the issuer of the pods' tokens. The API server would then reject the ones they already have, from %s, for up to an hour. "+
			"To keep them valid, add the old issuer to controlplane/issuer.yaml (see https://github.com/vehagn/thyra/blob/main/docs/networks-and-disks.md#moving-the-endpoint), commit the change, and run thyra sync again", differs.Issuer)
	case !differs.Network:
		return c.node.Apply(ctx, config)
	}

	c.log.Info(TryingNetwork, "address", c.listed.Address)

	next, err := ApplyNetwork(ctx, c.r.Machines, c.listed, c.node, config, min(c.r.interval(), time.Second))
	if next != nil {
		c.node.Close()
		c.node = next
	}

	return err
}

// upgrade installs the machine's installer on it: it drains the node, waits for it to come back (and to
// stay ready, if it was before), and uncordons it.
func (c *change) upgrade(ctx context.Context) error {
	// A machine that can't get the installer keeps its pods. It may take a while too, so the
	// gates come after it.
	if err := c.step(state.StepPull); err != nil {
		return err
	}

	c.log.Info("pulling the installer", "image", c.installer())

	if err := c.node.Pull(ctx, c.installer()); err != nil {
		return fmt.Errorf("pull %s: %w", c.installer(), err)
	}

	if err := c.prepare(ctx); err != nil {
		return err
	}

	if c.res.Rollout.Drain == nil || *c.res.Rollout.Drain {
		if err := c.drain(ctx); err != nil {
			return err
		}
	}

	if err := c.reinstall(ctx); err != nil {
		return err
	}

	if err := c.settle(ctx); err != nil {
		return err
	}

	if c.ro.Drained != "" {
		if err := c.r.uncordon(ctx, c.machine.Name); err != nil {
			return err
		}

		c.ro.Drained = ""
	}

	return nil
}

// installer is the image that the machine is upgraded or installed again with.
func (c *change) installer() string {
	return cmp.Or(c.machine.Installer, InstallerImage(c.res.Vars))
}

// drain moves the pods elsewhere.
func (c *change) drain(ctx context.Context) error {
	// Kubernetes may only answer by now. A node that we left cordoned isn't somebody else's.
	c.r.release(ctx, c.ro)

	// The note holds one machine, so this one would replace it, and nothing would uncordon that one.
	if c.ro.Drained != "" && c.ro.Drained != c.machine.Name {
		return fmt.Errorf("%s is still cordoned after an earlier sync, and Kubernetes won't let us uncordon it. We don't drain another machine before that", c.ro.Drained)
	}

	// On record before it's true: a run that is killed leaves the node cordoned.
	c.ro.Drained = c.machine.Name
	if err := c.step(state.StepDrain); err != nil {
		return err
	}

	drained, err := c.r.Drain(ctx, c.machine.Name, time.Duration(c.res.Rollout.DrainTimeout))
	if !drained {
		c.ro.Drained = ""
	}

	return err
}

// reinstall has Talos install the machine's installer and boot it, and waits for that. If it
// doesn't get as far as the restart, the pods may come back at once.
func (c *change) reinstall(ctx context.Context) (err error) {
	restarts := false

	defer func() {
		if err == nil || restarts || c.ro.Drained == "" {
			return
		}

		if uncordoned := c.r.Uncordon(ctx, c.machine.Name); uncordoned == nil {
			c.ro.Drained = ""
		}
	}()

	bootID, err := c.node.BootID(ctx)
	if err != nil {
		return fmt.Errorf("boot id: %w", err)
	}

	if err := c.step(state.StepInstall); err != nil {
		return err
	}

	c.log.Info("installing", "image", c.installer())

	if err := c.node.Install(ctx, c.installer()); err != nil {
		return fmt.Errorf("install %s: %w", c.installer(), err)
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	if err := c.step(state.StepReboot); err != nil {
		return err
	}

	powercycle := c.res.Rollout.RebootMode == gates.RebootPowercycle
	c.log.Info("restarting", "powercycle", powercycle)

	restarts = true

	// Ctrl-C doesn't take this one back: we'd no longer know whether the machine restarts.
	if err := c.node.Restart(context.WithoutCancel(ctx), powercycle); err != nil {
		return fmt.Errorf("restart: %w", err)
	}

	if err := c.waitForBoot(ctx, bootID); err != nil {
		return err
	}

	c.log.Info("upgraded", "talos", c.target())

	return checkExtensions(ctx, c.node, c.machine.Extensions)
}

// target is the version of Talos that the machine should run.
func (c *change) target() string { return c.res.Vars[render.VarVersion] }

// waitForBoot waits until the machine answers with a new boot id, on target.
func (c *change) waitForBoot(ctx context.Context, oldBootID string) error {
	timeout := c.r.rebootTimeout()
	start := time.Now()
	deadline := start.Add(timeout)
	said := start

	for {
		if err := Sleep(ctx, c.r.interval()); err != nil {
			return err
		}

		id, err := c.node.BootID(ctx)
		if err == nil && id != oldBootID {
			version, err := c.node.Version(ctx)
			if err == nil && version == c.target() {
				return nil
			}

			if err == nil {
				return fmt.Errorf("it's running Talos %s instead of %s after the restart, so the install must have failed. Talos goes back to the old version if the new one doesn't boot", version, c.target())
			}
		}

		// Say what it waits for now and then: a machine that doesn't come back is otherwise
		// silent for half an hour.
		if time.Since(said) >= 2*time.Minute {
			said = time.Now()

			switch {
			case err != nil:
				c.log.Info("waiting for the machine to come back", "after", time.Since(start).Round(time.Second), "err", err)
			default:
				c.log.Info("waiting for the machine to restart",
					"after", time.Since(start).Round(time.Second))
			}
		}

		if time.Now().After(deadline) {
			return fmt.Errorf("it didn't come back with Talos %s within %s", c.target(), timeout)
		}
	}
}

// readyFor is how long a changed machine must stay ready; 0 doesn't wait.
func readyFor(res *plan.Result) time.Duration {
	if res.Rollout.ReadyFor == nil {
		return gates.DefaultReadyFor
	}

	return time.Duration(*res.Rollout.ReadyFor)
}

// settle waits for a machine that was ready before, until it has stayed so for readyFor in a row, as topf's
// stabilisation does: a change that breaks a machine a little later (a static pod that
// restarts into a crash loop, a service that fails after the reboot) stops the rollout
// here, before the next machine changes. It gives up after the reboot timeout.
func (c *change) settle(ctx context.Context) error {
	if !c.ready {
		return nil
	}

	want := readyFor(c.res)

	if err := c.step(state.StepSettle); err != nil {
		return err
	}

	start := time.Now()
	deadline := start.Add(c.r.rebootTimeout())
	every := min(c.r.interval(), 2*time.Second)
	said := start

	var since time.Time

	for {
		why, err := c.node.Ready(ctx)
		if err != nil {
			why = err.Error()
		}

		now := time.Now()

		switch {
		case why != "":
			since = time.Time{}
		case since.IsZero():
			since = now
		case now.Sub(since) >= want:
			c.log.Info("ready", "for", want, "after", now.Sub(start).Round(time.Second))

			return nil
		}

		if why != "" && now.Sub(said) >= 30*time.Second {
			said = now
			c.log.Info("waiting for the machine to be ready", "after", now.Sub(start).Round(time.Second), "why", why)
		}

		if now.After(deadline) {
			if why == "" {
				why = "ready, but not yet for " + want.String() + " in a row"
			}

			return fmt.Errorf("it wasn't ready for %s in a row within %s: %s", want, c.r.rebootTimeout(), why)
		}

		if err := Sleep(ctx, every); err != nil {
			return err
		}
	}
}

// checkExtensions stops the rollout when a reinstalled machine doesn't run every
// extension its schematic holds: the installer it pulled isn't the one built for it.
func checkExtensions(ctx context.Context, node Node, want []string) error {
	if len(want) == 0 {
		return nil
	}

	running, err := node.Extensions(ctx)
	if err != nil {
		return fmt.Errorf("its extensions: %w", err)
	}

	if missing := MissingExtensions(running, want); len(missing) > 0 {
		return fmt.Errorf("it came back without %s (it runs %s), which its installer doesn't have. "+
			"Build it again with thyra os installer, and then sync again", strings.Join(missing, ", "), orNone(running))
	}

	return nil
}

func orNone(s []string) string {
	if len(s) == 0 {
		return "none"
	}

	return strings.Join(s, ", ")
}
