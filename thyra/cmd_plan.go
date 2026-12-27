package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	flag "github.com/spf13/pflag"

	"github.com/vehagn/thyra/thyra/gates"
	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/state"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// outputFlag adds --output text|json.
func outputFlag(fs *flag.FlagSet) *string {
	return fs.String("output", "text", "text or json")
}

func checkOutput(o string) error {
	if o != "text" && o != "json" {
		return fmt.Errorf("--output %q: want text or json", o)
	}

	return nil
}

const planUsage = `usage: thyra plan [--diff] [--offline] [--output text|json]

Show what thyra sync would do, without changing anything. We ask every machine what it's running,
and compare that to the last commit. This way we find changes in git, as well as machines that
have been changed in some other way.

Without the cluster's keys, or with --offline, we compare the last commit to the last sync instead.
In a script you can use --detailed-exitcode, which exits with 2 if there's something to sync.`

// cmdPlan shows what a sync would change. It only reads: nothing is applied and the state is
// left as it was.
func cmdPlan(fs *flag.FlagSet) runIn {
	output := outputFlag(fs)
	showDiff := fs.Bool("diff", false, "show the diff for each machine's config (always included with json)")
	offline := fs.Bool("offline", false, "compare to the last sync, instead of asking the machines, Kubernetes, and the registry")
	detailed := fs.Bool("detailed-exitcode", false, "exit with 2 if a machine would change, 0 if not, and 1 on errors (like tofu plan)")

	return func(ctx context.Context, w *workspace.Workspace, pos []string) error {
		if len(pos) > 0 {
			return errors.New("thyra plan always shows all the machines, so you can't name any. You can do that with thyra sync")
		}

		if err := checkOutput(*output); err != nil {
			return err
		}

		opts := &checkout{w: w}
		look := func() (*clusterLook, error) {
			if *offline {
				return opts.lookAway(ctx)
			}

			s := ui.Begin("Asking the machines what they're running")
			defer s.End()

			return opts.look(ctx)
		}

		l, err := look()
		if err != nil {
			return err
		}
		defer l.Close()

		p := l.res.Plan

		if *output == "json" {
			if err := writeJSONTo(os.Stdout, p); err != nil {
				return err
			}
		} else {
			printPlan(os.Stdout, p, *showDiff)
			opts.warnings(p)

			if !*offline {
				printInstallers(ctx, w, p)
			}
		}

		if *detailed && p.Changes() {
			return errChanges
		}

		return nil
	}
}

// exitCode ends a command with a code other than 1, and nothing printed.
type exitCode int

func (e exitCode) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

// errChanges is thyra plan --detailed-exitcode's answer for a plan with changes, so a
// scheduled job can tell them from an error.
const errChanges = exitCode(2)

const statusUsage = `usage: thyra status [--output text|json]

Show how the cluster is doing. This includes the last commit, the last sync, the machines, and the
health checks (the gates in rollout.yaml). If a sync is running in another terminal, you can also
see how far it has come.`

// cmdStatus shows the cluster.
func cmdStatus(fs *flag.FlagSet) runIn {
	output := outputFlag(fs)

	return func(ctx context.Context, w *workspace.Workspace, _ []string) error {
		if err := checkOutput(*output); err != nil {
			return err
		}

		opts := &checkout{w: w}
		s := ui.Begin("Asking the machines and Kubernetes")
		defer s.End()

		l, err := opts.look(ctx)
		if err != nil {
			return err
		}
		defer l.Close()

		st, err := l.planner.State.Load()
		if err != nil {
			return err
		}

		if *output == "json" {
			return writeJSONTo(os.Stdout, status(st, l.res.Plan))
		}

		// One that was killed is still running, by its own account.
		if r := st.Rollout; r != nil && (r.Phase == state.PhaseRunning || r.Phase == state.PhaseBlocked) {
			if unlock, err := l.planner.State.Lock(); err == nil {
				unlock()

				r.Phase, r.Error = state.PhaseFailed, "it was interrupted"
			}
		}

		nodes := l.nodes(ctx)
		s.End()

		printStatus(os.Stdout, l, st, nodes)
		opts.warnings(l.res.Plan)

		return nil
	}
}

func printStatus(w io.Writer, l *clusterLook, st *state.State, nodes []listedNode) {
	t, p := ui.For(w), l.res.Plan

	printCommit(w, p)

	if last := lastSync(st); last != "" {
		fmt.Fprintf(w, "%s  %s\n", t.Style(ui.Dim, "last sync  "), last)
	}

	if len(nodes) > 0 {
		fmt.Fprintln(w)
		writeNodes(w, nodes)
		printGates(w, p.Gates)
	}

	fmt.Fprintf(w, "\n%s\n", phaseWords(p))
}

// lastSync is what became of the last sync, or how far one is that runs now.
func lastSync(st *state.State) string {
	r := st.Rollout
	if r == nil {
		return "none yet"
	}

	what := shortHash(r.Commit) + ", " + ui.Ago(time.Now(), r.Updated)

	switch r.Phase {
	case state.PhaseRunning, state.PhaseBlocked:
		if words, ok := syncSteps[r.Step]; ok {
			what += ". " + fmt.Sprintf(words[0], r.Node)
		}

		if r.Phase == state.PhaseBlocked {
			what += ", waiting for " + gates.Failing(r.Gates)
		}

		return what
	case state.PhaseFailed:
		return what + ", failed: " + r.Error
	case state.PhasePaused:
		return what + ", paused"
	}

	return what
}

// printCommit writes which commit the rest is about.
func printCommit(w io.Writer, p *plan.Plan) {
	t := ui.For(w)
	fmt.Fprintf(w, "%s  %s  %s\n", t.Style(ui.Dim, "last commit"), t.Style(ui.Yellow, shortHash(p.Hash)), t.Style(ui.Bold, p.Subject))
}

func writeJSONTo(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")

	return enc.Encode(v)
}

func printPlan(w io.Writer, p *plan.Plan, showDiff bool) {
	t := ui.For(w)

	printCommit(w, p)

	if p.Applied != p.Hash && p.Changes() {
		fmt.Fprintf(w, "%s  %s\n", t.Style(ui.Dim, "last synced"), cmp.Or(shortHash(p.Applied), "none yet"))
	}

	if len(p.Machines) > 0 {
		fmt.Fprintln(w)
		writeChanges(w, t, p.Machines)
		printGates(w, p.Gates)
	}

	if showDiff {
		for _, m := range p.Machines {
			if m.Diff != "" {
				fmt.Fprintf(w, "\n%s", ui.Diff(t, m.Diff))
			}
		}
	}

	fmt.Fprintf(w, "\n%s\n", phaseWords(p))
}

func printGates(w io.Writer, results []state.GateResult) {
	if len(results) == 0 {
		return
	}

	t := ui.For(w)

	fmt.Fprintln(w)

	rows := [][]ui.Cell{{{Text: "GATE", Style: ui.Dim}, {Text: "OK", Style: ui.Dim}, {Text: "", Style: ui.Dim}}}

	for _, g := range results {
		ok := ui.Cell{Text: "✗ no", Style: ui.Red}
		if g.OK {
			ok = ui.Cell{Text: "✓ yes", Style: ui.Green}
		}

		if !t.Styled {
			ok.Text = strings.TrimPrefix(strings.TrimPrefix(ok.Text, "✓ "), "✗ ")
		}

		rows = append(rows, []ui.Cell{{Text: g.Name, Style: ui.Bold}, ok, {Text: g.Detail, Style: ""}})
	}

	ui.Table(w, t, rows)
}

func actionStyle(action string) string {
	switch action {
	case "install":
		return ui.Cyan
	case "apply":
		return ui.Yellow
	case "reinstall", "upgrade":
		return ui.Magenta
	case "remove":
		return ui.Red
	default:
		return ui.Dim
	}
}

func shortHash(h string) string {
	if len(h) > 12 {
		return h[:12]
	}

	return h
}

// status is the rollout view of a plan: the sync in progress if there is one, or the
// last sync of the planned commit, otherwise what the plan says is waiting.
func status(st *state.State, p *plan.Plan) *state.Rollout {
	if r := st.Rollout; r != nil {
		switch r.Phase {
		case state.PhaseRunning, state.PhaseBlocked:
			return r
		case state.PhaseDone, state.PhaseFailed:
			// The last sync of this very commit: its outcome says more than the plan,
			// which still lists machines that were skipped because they hadn't enrolled.
			if p.Commit != nil && r.Commit == p.Commit.Hash {
				return r
			}
		}
	}

	r := &state.Rollout{Phase: p.Phase, Gates: p.Gates, Updated: p.At}
	if p.Commit != nil {
		r.Commit = p.Commit.Hash
	}

	return r
}

// printInstallers says which installers the machines need that the registry doesn't
// have: one that a machine is about to install from stops thyra sync, and one that only new
// machines need would fail them later.
func printInstallers(ctx context.Context, w *workspace.Workspace, p *plan.Plan) {
	for _, c := range checkPlanInstallers(ctx, w, p, false) {
		switch {
		case c.err != nil:
			ui.Warn("Couldn't check if the installer %s exists: %v", c.ref, c.err)
		case !c.ok && c.reinstall:
			ui.Warn("%s would install from %s, which doesn't exist, so you can't sync yet. %s", strings.Join(c.machines, ", "), c.ref, installerFix(w, c.ref))
		case !c.ok:
			ui.Warn("The installer %s (%s) doesn't exist, and new machines need it. %s", c.ref, strings.Join(c.machines, ", "), installerFix(w, c.ref))
		}
	}
}
