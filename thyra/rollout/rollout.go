// Package rollout carries out a plan: it applies each machine's config, one machine at a
// time, behind the rollout gates.
//
// Talos 1.14 applies every config change without a reboot: the AUTO mode resolves to
// NO_REBOOT, and the REBOOT mode is refused on an installed machine. So an apply needs no
// drain. What it can still do is break a node (a bad network document, say), which is
// what the gates are for: they must pass before each machine changes and again after,
// and the rollout stops at the first machine that leaves them failing. Reboots come with
// Talos upgrades, which drain first.
//
// A machine Thyra has no record of is adopted: if it answers on the Talos API with the
// cluster's admin certificate it is installed, and the dry-run shows whether its live
// config differs. A machine that doesn't answer has not enrolled yet; it is skipped and
// gets its config when it does.
package rollout

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"

	"github.com/vehagn/thyra/thyra/gates"
	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/state"
)

// ErrNotReachable means a machine didn't answer on the Talos API with the admin
// certificate: it is off, or still waiting to enrol.
var ErrNotReachable = errors.New("not reachable")

// Machines opens a connection to one machine's Talos API.
type Machines interface {
	Node(ctx context.Context, address string) (Node, error)
}

// Node is what a rollout does to one machine.
type Node interface {
	// Version is the Talos version the machine runs; it fails with ErrNotReachable if
	// the machine doesn't answer.
	Version(ctx context.Context) (string, error)
	// DryRun reports Talos's diff of config against the live one, and whether they differ.
	DryRun(ctx context.Context, config []byte) (diff string, changed bool, err error)
	// Apply applies config without a reboot.
	Apply(ctx context.Context, config []byte) error
	Close() error
}

// Gates checks the rollout gates.
type Gates interface {
	Check(ctx context.Context, gates []gates.Gate) []state.GateResult
}

// Runner carries out plans.
type Runner struct {
	Planner  *plan.Planner
	Machines Machines
	Gates    Gates
	Log      *slog.Logger
	// Interval is how often a blocked gate is checked again. Default 10s.
	Interval time.Duration
}

// Render renders every listed machine with the cluster's real secrets.
func Render(res *plan.Result, bundle *secrets.Bundle) (map[string][]byte, error) {
	r := &render.Renderer{TalosDir: res.TalosDir, TalosVersion: res.Vars["TALOS_VERSION"], Secrets: bundle, Vars: res.Vars}
	out := map[string][]byte{}

	for _, m := range res.Inventory.Machines {
		cfg, err := r.Machine(res.Inventory.Cluster, m)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", m.Name, err)
		}

		out[m.Name] = cfg.Config
	}

	return out, nil
}

// Run carries out res with configs (from Render). It saves its progress in the state
// folder as it goes, and returns the final rollout; the error says why it stopped.
func (r *Runner) Run(ctx context.Context, res *plan.Result, configs map[string][]byte) (*state.Rollout, error) {
	p := res.Plan
	// Gates are the ones this rollout checked, with admin access; the plan's were checked
	// with whatever read access it had.
	ro := &state.Rollout{Commit: p.Hash, Phase: p.Phase, Error: p.Error, Started: now(), Updated: now()}

	switch p.Phase {
	case state.PhaseRefused:
		return ro, errors.New(p.Error)
	case state.PhasePaused:
		ro.Gates = p.Gates

		return ro, r.save(ro)
	}

	if i := slices.IndexFunc(p.Machines, func(m plan.Machine) bool { return m.Action == plan.ActionUpgrade }); i >= 0 {
		ro.Phase, ro.Error = state.PhaseFailed, fmt.Sprintf("%s: %s: Thyra doesn't upgrade Talos yet; upgrade it with talosctl, then sync",
			p.Machines[i].Name, strings.Join(p.Machines[i].Reasons, "; "))

		return ro, r.fail(ro)
	}

	ro.Phase = state.PhaseRunning
	if err := r.save(ro); err != nil {
		return ro, err
	}

	outcome := plan.Outcome{Skip: map[string]bool{}, TalosVersions: map[string]string{}}

	for _, m := range p.Machines {
		if m.Action != plan.ActionApply && m.Action != plan.ActionInstall {
			continue
		}

		if err := r.machine(ctx, res, ro, m, configs[m.Name], outcome); err != nil {
			ro.Phase, ro.Error = state.PhaseFailed, fmt.Sprintf("%s: %v", m.Name, err)

			return ro, r.fail(ro)
		}
	}

	if err := r.Planner.Record(res, outcome); err != nil {
		ro.Phase, ro.Error = state.PhaseFailed, "recording the applied commit: "+err.Error()

		return ro, r.fail(ro)
	}

	ro.Phase, ro.Node, ro.Step = state.PhaseDone, "", ""

	return ro, r.save(ro)
}

func (r *Runner) machine(ctx context.Context, res *plan.Result, ro *state.Rollout, m plan.Machine, config []byte, outcome plan.Outcome) error {
	log := r.log().With("machine", m.Name)

	if len(config) == 0 {
		return errors.New("no config rendered")
	}

	if m.Address == "" {
		if m.Action == plan.ActionInstall {
			log.Info("skipped: no address in machines.yaml; its config is served when it enrols")

			outcome.Skip[m.Name] = true

			return nil
		}

		return errors.New("no address in machines.yaml")
	}

	node, err := r.Machines.Node(ctx, m.Address)
	if err != nil {
		return err
	}
	defer node.Close()

	version, err := node.Version(ctx)

	switch {
	case errors.Is(err, ErrNotReachable) && m.Action == plan.ActionInstall:
		log.Info("skipped: not installed yet; its config is served when it enrols", "err", err)

		outcome.Skip[m.Name] = true

		return nil
	case err != nil:
		return err
	}

	if m.Action == plan.ActionInstall {
		log.Info("adopting an installed machine", "talos", version)

		outcome.TalosVersions[m.Name] = version
	}

	diff, changed, err := node.DryRun(ctx, config)
	if err != nil {
		return fmt.Errorf("dry run: %w", err)
	}

	if !changed {
		log.Info("live config already matches")

		ro.Done = append(ro.Done, m.Name)

		return r.save(ro)
	}

	log.Info("config differs", "diff", diff)

	ro.Node = m.Name

	if err := r.gate(ctx, res, ro, state.StepGateBefore); err != nil {
		return err
	}

	ro.Step = state.StepApply
	if err := r.save(ro); err != nil {
		return err
	}

	if err := node.Apply(ctx, config); err != nil {
		return fmt.Errorf("apply: %w", err)
	}

	log.Info("applied")

	if err := r.gate(ctx, res, ro, state.StepGateAfter); err != nil {
		return err
	}

	ro.Done = append(ro.Done, m.Name)

	return r.save(ro)
}

// gate waits until every gate passes, for up to the gate timeout. While one fails the
// rollout is blocked.
func (r *Runner) gate(ctx context.Context, res *plan.Result, ro *state.Rollout, step string) error {
	ro.Step = step
	deadline := time.Now().Add(time.Duration(res.Rollout.GateTimeout))

	for {
		ro.Gates = r.Gates.Check(ctx, res.Rollout.Gates)
		ok := gates.AllOK(ro.Gates)

		if ok {
			ro.Phase = state.PhaseRunning
		} else {
			ro.Phase = state.PhaseBlocked
		}

		if err := r.save(ro); err != nil {
			return err
		}

		if ok {
			return nil
		}

		if time.Now().After(deadline) {
			return fmt.Errorf("%s: gates still failing after %s: %s", step, time.Duration(res.Rollout.GateTimeout), failing(ro.Gates))
		}

		r.log().Info("waiting for gates", "machine", ro.Node, "step", step, "failing", failing(ro.Gates))

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(r.interval()):
		}
	}
}

func failing(results []state.GateResult) string {
	var out []string

	for _, g := range results {
		if !g.OK {
			out = append(out, g.Name+": "+g.Detail)
		}
	}

	return strings.Join(out, "; ")
}

// save stores the rollout in state.json, leaving the rest of the state as it is.
func (r *Runner) save(ro *state.Rollout) error {
	st, err := r.Planner.State.Load()
	if err != nil {
		return err
	}

	ro.Updated = now()
	cp := *ro
	cp.Done = slices.Clone(ro.Done)
	st.Rollout = &cp

	return r.Planner.State.Save(st)
}

// fail saves a failed rollout. The error returned is the rollout's, so the caller can
// report it; a failure to save is joined to it.
func (r *Runner) fail(ro *state.Rollout) error {
	return errors.Join(errors.New(ro.Error), r.save(ro))
}

func (r *Runner) log() *slog.Logger {
	if r.Log == nil {
		return slog.New(slog.DiscardHandler)
	}

	return r.Log
}

func (r *Runner) interval() time.Duration {
	if r.Interval == 0 {
		return 10 * time.Second
	}

	return r.Interval
}

func now() time.Time { return time.Now().UTC() }
