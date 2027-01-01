// Package rollout carries out a plan: it upgrades Talos and applies each machine's
// config, one machine at a time, behind the rollout gates.
//
// Talos 1.14 applies every config change without a reboot: the AUTO mode resolves to
// NO_REBOOT, and the REBOOT mode is refused on an installed machine. So an apply needs no
// drain. What it can still do is break a node, which is what the gates are for: they must
// pass before each machine changes and again after, and the rollout stops at the first
// machine that leaves them failing. A change to a machine's network is tried first
// (ApplyNetwork), since a mistake there would cut the machine off for good.
//
// An upgrade (a new Talos version or schematic) reboots: once the machine has pulled the
// installer image, the node is cordoned and drained through the Eviction API, upgraded,
// waited for until it is back on the new version with a new boot id, and uncordoned. Its
// config is applied after, since it is rendered for the new version.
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
	"io"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"k8s.io/client-go/kubernetes"

	"github.com/vehagn/thyra/thyra/gates"
	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/state"
)

// ErrNotReachable means a machine didn't answer on the Talos API with the admin
// certificate: it is off, or still waiting to enrol.
var ErrNotReachable = errors.New("not reachable")

// ErrOtherMachine means that another machine of the cluster answers at a machine's address:
// DHCP has given it to that one since, say.
var ErrOtherMachine = fmt.Errorf("%w: another machine has its address", ErrNotReachable)

// Machines opens a connection to one machine's Talos API.
type Machines interface {
	Node(ctx context.Context, address string) (Node, error)
}

// Reach connects to a machine, and returns the Talos version it runs. Every machine of the
// cluster answers to the same certificate, so Reach goes by the UUID to tell that this is the
// one: what comes next may change or wipe it.
func Reach(ctx context.Context, machines Machines, m render.Machine) (Node, string, error) {
	node, err := machines.Node(ctx, m.Address)
	if err != nil {
		return nil, "", err
	}

	var uuid string

	version, err := node.Version(ctx)
	if err == nil {
		uuid, err = node.UUID(ctx)
	}

	if err == nil && uuid != "" && !strings.EqualFold(uuid, m.UUID) {
		err = fmt.Errorf("%w (UUID %s, not %s)", ErrOtherMachine, uuid, m.UUID)
	}

	if err != nil {
		node.Close()

		return nil, "", err
	}

	return node, version, nil
}

// Node is what a rollout does to one machine.
type Node interface {
	// Version is the Talos version the machine runs; it fails with ErrNotReachable if
	// the machine doesn't answer.
	Version(ctx context.Context) (string, error)
	// UUID is the one its firmware gives the machine, and that it enrolled with; empty if it
	// has none (a container).
	UUID(ctx context.Context) (string, error)
	// DryRun has Talos check config, and reports whether it differs from the live one.
	DryRun(ctx context.Context, config []byte) (bool, error)
	// KubernetesVersion is the Kubernetes version the live config runs, with a v. It
	// fails half way through a Kubernetes upgrade.
	KubernetesVersion(ctx context.Context) (string, error)
	// Config is the live config (os:admin: it holds the cluster's secrets).
	Config(ctx context.Context) ([]byte, error)
	// Compare compares config to the live one.
	Compare(ctx context.Context, config []byte) (render.Change, error)
	// Apply applies config without a reboot.
	Apply(ctx context.Context, config []byte) error
	// Try applies config for a while: after revert the machine goes back to the one it had
	// by itself, unless Apply comes first.
	Try(ctx context.Context, config []byte, revert time.Duration) error
	// BootID changes with every boot.
	BootID(ctx context.Context) (string, error)
	// Pull has the machine fetch an installer, so that it's there for Install.
	Pull(ctx context.Context, image string) error
	// Install runs an installer, which the machine starts from once it restarts. Until then it
	// runs on as before.
	Install(ctx context.Context, image string) error
	// Restart restarts the machine, through the firmware if powercycle.
	Restart(ctx context.Context, powercycle bool) error
	// Ready says why the machine isn't ready, or "" if it is: Talos's machine status (its
	// services, static pods and Kubernetes node), and its static pods on their current
	// manifests.
	Ready(ctx context.Context) (string, error)
	// Extensions are the names of the system extensions the machine runs (i915, not
	// siderolabs/i915), without the Image Factory's "schematic" one.
	Extensions(ctx context.Context) ([]string, error)
	// EtcdMembers lists etcd's members by hostname; it fails before etcd runs.
	EtcdMembers(ctx context.Context) ([]string, error)
	// Bootstrap starts a new etcd cluster on this machine.
	Bootstrap(ctx context.Context) error
	// Restore starts a new etcd cluster on this machine with what a snapshot has.
	Restore(ctx context.Context, snapshot io.Reader) error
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
	// Kube drains nodes before an upgrade.
	Kube kubernetes.Interface
	Log  *slog.Logger
	// Only are the machines to carry the plan out for, by name; empty is every machine. The
	// others stay as they are, and in the plan.
	Only []string
	// SkipGates are gates to leave out this once, by name: one that fails because of the very
	// machine that a sync would fix, say.
	SkipGates []string
	// Watch, if set, is told of every step.
	Watch func(state.Rollout)
	// Interval is how often a blocked gate, a drain or a rebooting machine is checked
	// again. Default 10s.
	Interval time.Duration
	// RebootTimeout bounds the wait for an upgraded machine to come back. Default 30m.
	RebootTimeout time.Duration
	// Rerender renders one machine again for another Kubernetes version: the one it runs,
	// which tuppr's KubernetesUpgrade moves, not Thyra. Nil: a machine on another version
	// than the Cluster's stops the rollout.
	Rerender func(machine, kubernetesVersion string) ([]byte, error)
}

// TryingNetwork is what a Runner logs when a config changes a machine's network.
const TryingNetwork = "trying the new network, and going back to the old one if we can't reach the machine"

// InstallerImage is the installer an upgrade boots into, the same one machines install
// from (render.InstallerImage).
func InstallerImage(vars map[string]string) string { return render.InstallerImage(vars) }

// RenderMachine renders one machine with the cluster's real secrets: the bundle, and the secret
// documents that come with it (registry logins). It's for kubernetesVersion if that isn't empty, or
// else the Cluster's.
func RenderMachine(res *plan.Result, bundle *secrets.Bundle, secretDocs []render.Document, name, kubernetesVersion string) ([]byte, error) {
	m, ok := res.Inventory.Machine(name)
	if !ok {
		return nil, fmt.Errorf("%s: not among the machines", name)
	}

	cluster := res.Inventory.Cluster
	if kubernetesVersion != "" {
		cluster.KubernetesVersion = kubernetesVersion
	}

	r := &render.Renderer{Dir: res.Dir, TalosVersion: res.Vars[render.VarVersion], Secrets: bundle, Vars: res.Vars, SecretDocs: secretDocs}

	cfg, err := r.Machine(cluster, m)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}

	return cfg.Config, nil
}

// Run carries out res with configs (from Render). It saves its progress in the state
// folder as it goes, and returns the final rollout; the error says why it stopped.
func (r *Runner) Run(ctx context.Context, res *plan.Result, configs map[string][]byte) (*state.Rollout, error) {
	p := res.Plan
	ro := &state.Rollout{Commit: p.Hash, Phase: p.Phase, Started: now(), Updated: now()}

	if p.Phase == state.PhasePaused {
		return ro, r.save(ro)
	}

	st, err := r.Planner.State.Load()
	if err != nil {
		return ro, err
	}

	if st.Rollout != nil {
		ro.Drained = st.Rollout.Drained
	}

	ro.Phase = state.PhaseRunning
	if err := r.save(ro); err != nil {
		return ro, err
	}

	r.release(ctx, ro)

	outcome := plan.Outcome{Skip: map[string]bool{}, Keep: map[string]bool{}}

	for _, m := range p.Machines {
		if len(r.Only) > 0 && !slices.Contains(r.Only, m.Name) {
			outcome.Keep[m.Name] = true

			continue
		}

		if m.Action != plan.ActionApply && m.Action != plan.ActionInstall && !m.Installs() {
			continue
		}

		if err := r.machine(ctx, res, ro, m, configs[m.Name], outcome); err != nil {
			ro.Phase, ro.Error = state.PhaseFailed, fmt.Sprintf("%s: %v", m.Name, err)

			return ro, r.fail(ctx, ro)
		}
	}

	r.release(ctx, ro)

	if err := r.Planner.Record(res, outcome); err != nil {
		ro.Phase, ro.Error = state.PhaseFailed, "recording the applied commit: "+err.Error()

		return ro, r.fail(ctx, ro)
	}

	ro.Phase, ro.Node, ro.Step = state.PhaseDone, "", ""

	return ro, r.save(ro)
}

// uncordon makes the node schedulable again. Right after a reboot the API server may not
// answer yet (it may run on this very node, or a VIP may be moving), so it retries until
// the reboot timeout.
func (r *Runner) uncordon(ctx context.Context, node string) error {
	deadline := time.Now().Add(r.rebootTimeout())

	for {
		err := cordon(ctx, r.Kube, node, false)
		if err == nil {
			return nil
		}

		if time.Now().After(deadline) {
			return fmt.Errorf("couldn't uncordon it within %s, so %s is still cordoned: %w", r.rebootTimeout(), node, err)
		}

		r.log().Info("waiting for the Kubernetes API to uncordon", "machine", node, "err", err)

		if err := Sleep(ctx, r.interval()); err != nil {
			return err
		}
	}
}

func (r *Runner) rebootTimeout() time.Duration {
	if r.RebootTimeout == 0 {
		return 30 * time.Minute
	}

	return r.RebootTimeout
}

// gate waits until every gate passes, for up to the gate timeout. While one fails the
// rollout is blocked.
func (r *Runner) gate(ctx context.Context, res *plan.Result, ro *state.Rollout, step string) error {
	ro.Step = step
	deadline := time.Now().Add(time.Duration(res.Rollout.GateTimeout))
	list := slices.DeleteFunc(slices.Clone(res.Rollout.Gates), func(g gates.Gate) bool { return slices.Contains(r.SkipGates, g.Name) })

	for {
		ro.Gates = r.Gates.Check(ctx, list)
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
			return fmt.Errorf("the cluster isn't healthy %s. We waited %s for these gates: %s", when(step), time.Duration(res.Rollout.GateTimeout), gates.Failing(ro.Gates))
		}

		r.log().Info("waiting for the cluster to be healthy", "machine", ro.Node, "step", step, "failing", gates.Failing(ro.Gates))

		if err := Sleep(ctx, r.interval()); err != nil {
			return err
		}
	}
}

// when says in words when a gate is checked.
func when(step string) string {
	if step == state.StepGateAfter {
		return "after the change"
	}

	return "before the change"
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

	if r.Watch != nil {
		r.Watch(cp)
	}

	return r.Planner.State.Save(st)
}

// fail saves a failed rollout. The error returned is the rollout's, so the caller can
// report it; a failure to save is joined to it.
func (r *Runner) fail(ctx context.Context, ro *state.Rollout) error {
	err := errors.New(ro.Error)
	if ctx.Err() != nil { // so that whoever stopped it isn't told of a failure
		err = fmt.Errorf("%w: %s", ctx.Err(), ro.Error)
	}

	return errors.Join(err, r.save(ro))
}

// release lets pods run again on a node that an earlier rollout drained, and then didn't get
// to the end with. When Kubernetes doesn't answer, it's for the next one to try.
func (r *Runner) release(ctx context.Context, ro *state.Rollout) {
	if ro.Drained == "" || r.Kube == nil {
		return
	}

	log := r.log().With("machine", ro.Drained)

	if err := r.Uncordon(ctx, ro.Drained); err != nil && !errors.Is(err, errNoNode) {
		log.Warn("it's still cordoned after an earlier sync, and Kubernetes doesn't answer", "err", err)

		return
	}

	log.Info("uncordoned it, since an earlier sync had left it drained")

	ro.Drained = ""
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
