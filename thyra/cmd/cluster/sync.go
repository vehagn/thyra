package cluster

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	flag "github.com/spf13/pflag"

	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/cmd/images"
	"github.com/vehagn/thyra/thyra/gates"
	"github.com/vehagn/thyra/thyra/internal/host"
	"github.com/vehagn/thyra/thyra/modules/tuppr"
	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/state"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// SyncUsage is the help of thyra sync.
const SyncUsage = `usage: thyra sync [machine...] [--yes] [--skip-gate <name>]

Apply the last commit to the machines, either all of them or only the ones you name. We first show
what would change, and ask before we do anything.

We change one machine at a time, and only while the cluster is healthy (the gates in rollout.yaml).
A new config is applied without a restart. If the version of Talos, the extensions, or the installer
have changed, we have to install Talos again. We then drain the machine first, and wait until it's
healthy again before we continue with the next one. The data on it is kept.

The version of Kubernetes isn't changed, since tuppr takes care of those upgrades.

If the cluster is unhealthy because of the machine you're trying to fix, you can leave out the gate
that fails, e.g. with --skip-gate nodes. If the sync is interrupted, you can run it again to continue.`

// SyncOptions say what a sync is for, and who follows it.
type SyncOptions struct {
	// Machines are the ones to sync, by name; empty is all of them.
	Machines []string
	// SkipGates are the gates to leave out this time, by name.
	SkipGates []string
	// Ask is who gets to see the changes, and has to say yes before any of them is made. Nil: a
	// sync in the background, for machines that have just been installed.
	Ask *ui.Prompter
	// Rewritten lets a yes in advance stand when the last synced commit is no longer in the branch.
	Rewritten bool
	// Log gets what happens. With Progress, each step is shown on the terminal instead, and why
	// it waits.
	Log      *slog.Logger
	Progress bool
}

// CmdSync applies the head of the branch in the foreground: one machine at a time, behind the
// gates. It records its progress in the state folder, for thyra status elsewhere.
func CmdSync(fs *flag.FlagSet) cli.RunIn {
	output := cli.OutputFlag(fs)
	yes := fs.Bool("yes", false, "don't ask")
	skip := fs.String("skip-gate", "", "gates to leave out this time, comma-separated, e.g. nodes")
	rewritten := fs.Bool("rewritten", false, "with --yes, sync even if the last synced commit is no longer in the branch (amended, rebased, or reset)")

	return func(ctx context.Context, w *workspace.Workspace, machines []string) error {
		if err := cli.CheckOutput(*output); err != nil {
			return err
		}

		host.StayAwake()

		ro, err := (&Checkout{Workspace: w}).Sync(ctx, SyncOptions{
			Machines: machines, SkipGates: ui.SplitList(*skip), Ask: ui.NewPrompter(*yes), Rewritten: *rewritten,
			Log: slog.New(ui.LogHandler()), Progress: ui.Stderr.Live,
		})
		if ro == nil {
			return err
		}

		if *output == "json" {
			return errors.Join(cli.WriteJSON(os.Stdout, ro), err)
		}

		if err != nil {
			leftBehind(ro, cli.IsInterrupt(err))

			return err
		}

		switch {
		case ro.Phase == state.PhasePaused:
			ui.Warn("Nothing has changed, since rollout.yaml says paused: true")
		case len(ro.Done) == 0:
			ui.OK("Everything is already in sync%s", ui.Prefixed(" at ", shortHash(ro.Commit)))
		default:
			ui.OK("%s %s in sync%s", strings.Join(ro.Done, ", "), ui.Plural(len(ro.Done), "is", "are"), ui.Prefixed(" with ", shortHash(ro.Commit)))
		}

		return nil
	}
}

// leftBehind says how a sync that didn't get to its end has left the cluster.
func leftBehind(ro *state.Rollout, interrupted bool) {
	if len(ro.Done) > 0 {
		ui.Info("%s %s done", strings.Join(ro.Done, ", "), ui.Plural(len(ro.Done), "is", "are"))
	}

	if interrupted {
		switch ro.Step {
		case "":
		case state.StepReboot:
			ui.Info("%s restarts by itself, and then runs its new install", ro.Node)
		case state.StepInstall:
			ui.Info("%s hasn't restarted, so it still runs its old install. Run %s to try again", ro.Node, ui.Code("thyra sync"))
		case state.StepSettle, state.StepGateAfter:
			ui.Info("%s has been changed, though we didn't get to check that it stays healthy", ro.Node)
		default:
			ui.Info("%s hasn't been changed", ro.Node)
		}
	}

	if ro.Drained != "" {
		ui.Warn("%s is still drained, so it doesn't get any new pods. To fix this, run either %s or %s", ro.Drained, ui.Code("thyra sync"), ui.Code("kubectl uncordon "+ro.Drained))
	}
}

// Sync applies the head of the branch: one machine at a time, behind the gates. The rollout it
// returns is nil when it didn't get as far as one.
func (c *Checkout) Sync(ctx context.Context, o SyncOptions) (*state.Rollout, error) {
	var (
		ask   *syncQuestion
		watch func(state.Rollout)
	)

	if o.Ask != nil {
		ask = &syncQuestion{p: o.Ask, checkout: c, rewritten: o.Rewritten, skipped: o.SkipGates}
		ask.wait = ui.Begin("Asking the machines what they're running")

		defer ask.wait.End()
	}

	if o.Progress {
		p := &syncProgress{}
		o.Log, watch = slog.New(p), p.watch
	}

	if err := needSecrets(c.Workspace); err != nil {
		return nil, err
	}

	unlock, err := c.Lock()
	if err != nil {
		return nil, err
	}
	defer unlock()

	l, err := c.Look(ctx)
	if err != nil {
		return nil, err
	}
	defer l.Close()

	part, err := planFor(l.Result.Plan, o.Machines)
	if err != nil {
		return nil, err
	}

	if err := knownGates(l.Result.Rollout, o.SkipGates); err != nil {
		return nil, err
	}

	if part.Phase == state.PhaseWaitingForSync {
		if err := canSync(ctx, c.Workspace, l, part); err != nil {
			return nil, err
		}

		if i := slices.IndexFunc(part.Machines, plan.Machine.Installs); i >= 0 && ask == nil {
			m := part.Machines[i]

			return nil, fmt.Errorf("%s needs a new install of Talos (%s), and we don't do that without your OK", m.Name, strings.Join(m.Reasons, ". "))
		}

		if ask != nil && touched(part.Machines) {
			if err := ask.approve(ctx, l, part); err != nil {
				return nil, err
			}
		}
	}

	l.runner.Log, l.runner.Only, l.runner.SkipGates, l.runner.Watch = o.Log, o.Machines, o.SkipGates, watch

	return l.runner.Run(ctx, l.Result, l.configs)
}

// planFor is a plan's part for the machines named, or all of it when none is.
func planFor(p *plan.Plan, machines []string) (*plan.Plan, error) {
	if len(machines) == 0 {
		return p, nil
	}

	part := *p
	part.Machines = nil

	for _, name := range machines {
		i := slices.IndexFunc(p.Machines, func(m plan.Machine) bool { return m.Name == name })
		if i < 0 {
			return nil, noMachine(name, p.Machines)
		}

		part.Machines = append(part.Machines, p.Machines[i])
	}

	return &part, nil
}

// noMachine is the error for a name that no machine has.
func noMachine(name string, machines []plan.Machine) error {
	names := make([]string, len(machines))
	for i, m := range machines {
		names[i] = m.Name
	}

	return cli.UnknownMachine(name, "the last commit", names)
}

// knownGates checks that the gates to leave out are there.
func knownGates(r *gates.Rollout, skip []string) error {
	names := make([]string, len(r.Gates))
	for i, g := range r.Gates {
		names[i] = g.Name
	}

	for _, s := range skip {
		if !slices.Contains(names, s) {
			return fmt.Errorf("there's no gate %s. The gates are %s", s, strings.Join(names, ", "))
		}
	}

	return nil
}

// canSync finds what would stop a sync half way, before it changes the first machine.
func canSync(ctx context.Context, w *workspace.Workspace, l *Look, part *plan.Plan) error {
	var (
		stuck, others []string
		errs          []error
	)

	for _, m := range part.Machines {
		live, changes := m.Live, m.Action == plan.ActionApply || m.Installs()
		if live == nil {
			live = &plan.Live{}
		}

		switch {
		case live.Silent != "" && (changes || live.Other):
			errs = append(errs, fmt.Errorf("there's a change for %s in git, but it doesn't answer: %s", m.Name, live.Silent))
		case live.Problem != "":
			errs = append(errs, fmt.Errorf("%s: %s", m.Name, live.Problem))
		default:
			if live.Silent == "" {
				others = append(others, m.Name)
			}

			continue
		}

		stuck = append(stuck, m.Name)
	}

	if len(stuck) > 0 {
		hint := "Nothing has changed"
		if len(others) > 0 {
			hint += ". To leave " + ui.Plural(len(stuck), "it", "them") + " out for now, run thyra sync " + strings.Join(others, " ")
		}

		return fmt.Errorf("%w. %s", errors.Join(errs...), hint)
	}

	if slices.ContainsFunc(part.Machines, func(m plan.Machine) bool { return m.Action == plan.ActionUpgrade }) {
		if images.TupprUpgradesTalos(w) {
			return errors.New("the cluster upgrades the OS by itself: once you've pushed the commit, it builds the installer, and tuppr upgrades the machines one at a time. " +
				"You can follow it with kubectl get talosupgrade. Once it's done, run thyra sync if there's anything else to apply")
		}

		if err := checkTuppr(ctx, l.runner.Gates); err != nil {
			return err
		}
	}

	return images.CheckSyncInstallers(ctx, w, part)
}

// checkTuppr stops an upgrade of Talos if tuppr does that in this cluster.
func checkTuppr(ctx context.Context, g rollout.Gates) error {
	c, ok := g.(*gates.Checker)
	if !ok || c.Dynamic == nil {
		return nil
	}

	names, err := tuppr.TalosUpgrades(ctx, c.Dynamic)

	switch {
	case err != nil:
		ui.Warn("We couldn't check if tuppr upgrades the OS in this cluster (%v)", err)
	case len(names) > 0:
		return fmt.Errorf("tuppr upgrades the OS in this cluster, and would move the machines back to the version in its TalosUpgrade (%s). "+
			"Delete that first, both in git and in the cluster, and try again", strings.Join(names, ", "))
	}

	return nil
}

// WarnBare warns about the pods that are gone for good once we've drained a machine.
func WarnBare(ctx context.Context, r *rollout.Runner, machine string) {
	switch bare, err := r.Bare(ctx, machine); {
	case err != nil:
		ui.Warn("We couldn't check if there are pods on %s that nothing recreates: %v", machine, err)
	case len(bare) > 0:
		ui.Warn("Nothing recreates %s on %s, so %s gone once we've drained it: %s",
			ui.Plural(len(bare), "this pod", "these pods"), machine, ui.Plural(len(bare), "it's", "they're"), strings.Join(bare, ", "))
	}
}

// syncQuestion shows what a sync does, and asks.
type syncQuestion struct {
	p         *ui.Prompter
	checkout  *Checkout
	rewritten bool
	skipped   []string
	// wait is the spinner of the time before the question.
	wait *ui.Spinner
}

func (q *syncQuestion) approve(ctx context.Context, l *Look, part *plan.Plan) error {
	q.wait.End()
	ui.Section("Sync %s with %s %s", l.Result.Inventory.Cluster.Name, shortHash(part.Hash), ui.Style(ui.Dim, part.Subject))
	ui.Indented(func(w io.Writer) { writeChanges(w, ui.Stderr, part.Machines) })
	q.checkout.warnings(part)

	failing := slices.DeleteFunc(slices.Clone(part.Gates), func(g state.GateResult) bool { return g.OK || slices.Contains(q.skipped, g.Name) })
	if len(failing) > 0 {
		limit := ui.Duration(time.Duration(l.Result.Rollout.GateTimeout))
		ui.Warn("The cluster isn't healthy, since these gates fail: %s", gates.Failing(failing))
		ui.Hint("We wait up to %s for the cluster to become healthy before we change a machine. If that's what you're trying to fix, you can leave out the gate with --skip-gate %s", limit, failing[0].Name)
	}

	if slices.ContainsFunc(part.Machines, plan.Machine.Installs) {
		ui.Info("To upgrade or reinstall a machine, we first move its pods to other machines, and then restart it. Its data is kept")
	}

	for _, m := range part.Machines {
		if m.Installs() && (l.Result.Rollout.Drain == nil || *l.Result.Rollout.Drain) {
			WarnBare(ctx, l.runner, m.Name)
		}
	}

	switch {
	case q.p.Yes && part.Rewritten != "" && !q.rewritten:
		return errors.New("the last synced commit is no longer in the branch, so --yes isn't enough. Take a look at the changes with thyra plan --diff, and add --rewritten if they're what you want")
	case q.p.Yes:
		return nil
	case !q.p.Interactive():
		return errors.New("we need your OK to sync. Run it on a terminal, or pass --yes")
	}

	letters := "Y/n/d"
	if part.Rewritten != "" {
		letters = "y/N/d"
	}

	for {
		q.p.ForgetTyped()

		answer, err := q.p.Letter("Apply these changes? (d: show the diff)", letters)
		if err != nil {
			return err
		}

		switch answer {
		case "y":
			return nil
		case "n":
			return cli.ErrStopped
		}

		for _, m := range part.Machines {
			if m.Diff != "" {
				ui.Print("\n" + ui.Diff(ui.Stderr, m.Diff) + "\n")
			}
		}
	}
}

// syncProgress shows a sync on a terminal: a line per step, and why it waits.
type syncProgress struct {
	at   state.Rollout
	step *ui.Spinner
	msg  string
}

// syncSteps are the steps of a sync in words: while it's at it, and when it's done. Those
// without the latter leave no line.
var syncSteps = map[string][2]string{
	state.StepGateBefore: {"Checking the cluster before we change %s", ""},
	state.StepPull:       {"Pulling the installer on %s", "%s has pulled its installer"},
	state.StepDrain:      {"Moving the pods away from %s", "The pods have moved away from %s"},
	state.StepInstall:    {"Installing Talos on %s", ""},
	state.StepReboot:     {"Restarting %s", "%s has restarted with its new install"},
	state.StepApply:      {"Applying the new config to %s", "%s has its new config"},
	state.StepSettle:     {"Making sure that %s is healthy, and stays that way", "%s is healthy"},
	state.StepGateAfter:  {"Checking the cluster after the change to %s", ""},
}

func (p *syncProgress) watch(ro state.Rollout) {
	if ro.Node == p.at.Node && ro.Step == p.at.Step && ro.Phase != state.PhaseFailed {
		return
	}

	if p.step != nil {
		if done := syncSteps[p.at.Step][1]; done != "" && ro.Phase != state.PhaseFailed {
			p.step.Succeed(done, p.at.Node)
		} else {
			p.step.End()
		}

		p.step = nil
	}

	if words, ok := syncSteps[ro.Step]; ok && ro.Phase != state.PhaseFailed {
		p.msg = fmt.Sprintf(words[0], ro.Node)
		p.step = ui.Begin("%s", p.msg)
	}

	p.at = ro
}

// Enabled and the rest make it the sync's log as well: why it waits is shown beside the step,
// and a warning on a line of its own.
func (p *syncProgress) Enabled(_ context.Context, l slog.Level) bool { return l >= slog.LevelInfo }

func (p *syncProgress) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &syncLog{syncProgress: p, attrs: attrs}
}

func (p *syncProgress) WithGroup(string) slog.Handler { return p }

func (p *syncProgress) Handle(ctx context.Context, r slog.Record) error {
	return (&syncLog{syncProgress: p}).Handle(ctx, r)
}

type syncLog struct {
	*syncProgress
	attrs []slog.Attr
}

func (l *syncLog) Handle(_ context.Context, r slog.Record) error {
	if r.Level >= slog.LevelWarn {
		ui.Log(r, l.attrs)

		return nil
	}

	r.Attrs(func(a slog.Attr) bool {
		if l.step != nil && slices.Contains([]string{"failing", "why", "err"}, a.Key) {
			l.step.Update("%s: %s", l.msg, a.Value)
		}

		return true
	})

	if l.step != nil && r.Message == rollout.TryingNetwork {
		l.step.Update("%s. If we can't reach it on the new network, it goes back to the old one", l.msg)
	}

	return nil
}
