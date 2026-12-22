package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"unicode/utf8"

	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/state"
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

// cmdPlan fetches the branch, verifies its head and shows what a sync would change. It
// only reads: nothing is applied and the state is left as it was.
func cmdPlan(args []string) error {
	fs := flag.NewFlagSet("plan", flag.ExitOnError)
	opts := addGitFlags(fs)
	output := outputFlag(fs)
	showDiff := fs.Bool("diff", false, "show each machine's config diff (text output; json always has it)")
	offline := fs.Bool("offline", false, "don't ask the registry whether the installers are there")
	detailed := fs.Bool("detailed-exitcode", false, "exit 2 when the head would change a machine, 0 when it changes nothing, 1 on errors (as tofu plan does)")

	if _, err := parseArgs(fs, args); err != nil {
		return err
	}

	if err := checkOutput(*output); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	planner, err := opts.planner(ctx)
	if err != nil {
		return err
	}
	defer planner.Source.Close()

	if err := opts.checkGates(ctx, planner); err != nil {
		return err
	}

	res, err := planner.Make(ctx)
	if err != nil {
		return err
	}
	defer res.Cleanup()

	if *output == "json" {
		if err := writeJSONTo(os.Stdout, res.Plan); err != nil {
			return err
		}
	} else {
		printPlan(os.Stdout, res.Plan, *showDiff)

		if !*offline {
			printInstallers(ctx, res.Plan)
		}
	}

	// A refused head is still a plan (it says why), but scripts should see a failure.
	if res.Plan.Phase == state.PhaseRefused {
		return errors.New(res.Plan.Error)
	}

	if *detailed && res.Plan.Changes() {
		return errChanges
	}

	return nil
}

// exitCode ends a command with a code other than 1, and nothing printed.
type exitCode int

func (e exitCode) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

// errChanges is thyra plan --detailed-exitcode's answer for a plan with changes, so a
// scheduled job can tell them from an error.
const errChanges = exitCode(2)

// cmdStatus shows the rollout: from a running Thyra with --url, worked out here from the
// repository and the state folder with --repo, or from the state folder alone.
func cmdStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	opts := addGitFlags(fs)
	output := outputFlag(fs)

	if _, err := parseArgs(fs, args); err != nil {
		return err
	}

	if err := checkOutput(*output); err != nil {
		return err
	}

	var r state.Rollout

	switch {
	case opts.enabled():
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()

		planner, err := opts.planner(ctx)
		if err != nil {
			return err
		}
		defer planner.Source.Close()

		if err := opts.checkGates(ctx, planner); err != nil {
			return err
		}

		res, err := planner.Make(ctx)
		if err != nil {
			return err
		}
		defer res.Cleanup()

		st, err := planner.State.Load()
		if err != nil {
			return err
		}

		r = *status(st, res.Plan)
	case opts.stateDir != "":
		dir, err := state.Open(opts.stateDir)
		if err != nil {
			return err
		}

		st, err := dir.Load()
		if err != nil {
			return err
		}

		r = stored(st)
	default:
		return errors.New("give --repo (with --state-dir) to work it out here, or --state-dir alone; in a cluster repository .thyra/ has them")
	}

	if *output == "json" {
		return writeJSONTo(os.Stdout, r)
	}

	printRollout(os.Stdout, &r)

	return nil
}

// stored is the rollout as the state folder alone knows it: the last sync, or idle at the
// last applied commit.
func stored(st *state.State) state.Rollout {
	if st.Rollout != nil {
		return *st.Rollout
	}

	r := state.Rollout{Phase: state.PhaseIdle}
	if st.Applied != nil {
		r.Commit, r.Updated = st.Applied.Commit, st.Applied.At
	}

	return r
}

func writeJSONTo(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")

	return enc.Encode(v)
}

func printPlan(w io.Writer, p *plan.Plan, showDiff bool) {
	t := stdoutStyle(w)

	if p.Commit != nil {
		fmt.Fprintf(w, "%s   %s  %s\n", t.style(styleDim, "commit"), t.style(styleWarn, shortHash(p.Commit.Hash)), t.style(styleBold, p.Commit.Subject))
	}

	fmt.Fprintf(w, "%s  %s\n", t.style(styleDim, "applied"), dash(shortHash(p.Applied)))
	fmt.Fprintf(w, "%s    %s\n", t.style(styleDim, "state"), t.style(phaseStyle(p.Phase), p.Phase))

	if p.Error != "" {
		fmt.Fprintf(w, "%s    %s\n", t.style(styleDim, "error"), t.style(styleErr, p.Error))
	}

	if len(p.Machines) > 0 {
		fmt.Fprintln(w)

		rows := [][]cell{{{"MACHINE", styleDim}, {"ROLE", styleDim}, {"ACTION", styleDim}, {"WHY", styleDim}}}
		for _, m := range p.Machines {
			rows = append(rows, []cell{{m.Name, styleBold}, {m.Role, ""}, {m.Action, actionStyle(m.Action)}, {strings.Join(m.Reasons, "; "), ""}})
		}

		writeTable(w, t, rows)
	}

	printGates(w, p.Gates)

	if showDiff {
		for _, m := range p.Machines {
			if m.Diff != "" {
				fmt.Fprintf(w, "\n%s", styleDiff(t, m.Diff))
			}
		}
	}
}

func printRollout(w io.Writer, r *state.Rollout) {
	t := stdoutStyle(w)

	fmt.Fprintf(w, "%s  %s\n", t.style(styleDim, "commit"), t.style(styleWarn, dash(shortHash(r.Commit))))
	fmt.Fprintf(w, "%s   %s\n", t.style(styleDim, "state"), t.style(phaseStyle(r.Phase), r.Phase))

	if r.Node != "" {
		fmt.Fprintf(w, "%s    %s %s\n", t.style(styleDim, "node"), t.style(styleBold, r.Node), t.style(styleDim, "("+r.Step+")"))
	}

	if len(r.Done) > 0 {
		fmt.Fprintf(w, "%s    %s\n", t.style(styleDim, "done"), t.style(styleOK, strings.Join(r.Done, ", ")))
	}

	if r.Error != "" {
		fmt.Fprintf(w, "%s   %s\n", t.style(styleDim, "error"), t.style(styleErr, r.Error))
	}

	printGates(w, r.Gates)
}

func printGates(w io.Writer, gates []state.GateResult) {
	if len(gates) == 0 {
		return
	}

	t := stdoutStyle(w)

	fmt.Fprintln(w)

	rows := [][]cell{{{"GATE", styleDim}, {"KIND", styleDim}, {"OK", styleDim}, {"DETAIL", styleDim}}}

	for _, g := range gates {
		ok := cell{"✗ no", styleErr}
		if g.OK {
			ok = cell{"✓ yes", styleOK}
		}

		if !t.styled {
			ok.text = strings.TrimPrefix(strings.TrimPrefix(ok.text, "✓ "), "✗ ")
		}

		rows = append(rows, []cell{{g.Name, styleBold}, {g.Kind, ""}, ok, {g.Detail, ""}})
	}

	writeTable(w, t, rows)
}

// stdoutStyle styles output to w when w is standard output on a terminal.
func stdoutStyle(w io.Writer) *terminal {
	if f, ok := w.(*os.File); ok {
		return newTerminal(f)
	}

	return &terminal{out: w}
}

type cell struct {
	text, style string
}

// writeTable writes rows in columns two spaces apart, styling each cell after padding,
// so that colour does not upset the alignment.
func writeTable(w io.Writer, t *terminal, rows [][]cell) {
	widths := map[int]int{}

	for _, r := range rows {
		for i, c := range r {
			widths[i] = max(widths[i], utf8.RuneCountInString(c.text))
		}
	}

	for _, r := range rows {
		var b strings.Builder

		for i, c := range r {
			if i == len(r)-1 {
				b.WriteString(t.style(c.style, c.text))

				break
			}

			b.WriteString(t.style(c.style, c.text) + strings.Repeat(" ", widths[i]-utf8.RuneCountInString(c.text)+2))
		}

		fmt.Fprintln(w, strings.TrimRight(b.String(), " "))
	}
}

func phaseStyle(phase string) string {
	switch phase {
	case state.PhaseIdle, state.PhaseDone:
		return styleOK
	case state.PhaseFailed, state.PhaseRefused:
		return styleErr
	case state.PhaseWaitingForSync, state.PhasePaused, state.PhaseBlocked:
		return styleWarn
	case state.PhaseRunning:
		return styleInfo
	default:
		return ""
	}
}

func actionStyle(action string) string {
	switch action {
	case "install":
		return styleInfo
	case "apply":
		return styleWarn
	case "upgrade":
		return styleMore
	case "remove":
		return styleErr
	default:
		return styleDim
	}
}

// styleDiff colours a unified diff: additions green, removals red, hunks cyan.
func styleDiff(t *terminal, diff string) string {
	if !t.styled {
		return diff
	}

	var b strings.Builder

	for line := range strings.Lines(diff) {
		body, nl := strings.CutSuffix(line, "\n")

		switch {
		case strings.HasPrefix(body, "+++"), strings.HasPrefix(body, "---"):
			body = t.style(styleBold, body)
		case strings.HasPrefix(body, "+"):
			body = t.style(styleOK, body)
		case strings.HasPrefix(body, "-"):
			body = t.style(styleErr, body)
		case strings.HasPrefix(body, "@@"):
			body = t.style(styleInfo, body)
		}

		b.WriteString(body)

		if nl {
			b.WriteString("\n")
		}
	}

	return b.String()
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

	r := &state.Rollout{Phase: p.Phase, Gates: p.Gates, Error: p.Error, Updated: p.At}
	if p.Commit != nil {
		r.Commit = p.Commit.Hash
	}

	return r
}

// printInstallers says which installers the machines need that the registry doesn't
// have: one a reinstall needs stops thyra sync; one only new machines (or a tuppr
// TalosUpgrade to cluster.yaml's version) need would fail them later.
func printInstallers(ctx context.Context, p *plan.Plan) {
	for _, c := range checkPlanInstallers(ctx, p, false) {
		switch {
		case c.err != nil:
			warnf("Can't check if the installer %s is there: %v", c.ref, c.err)
		case !c.ok && c.reinstall:
			warnf("%s would install from %s, which isn't there, so thyra sync won't start. %s", strings.Join(c.machines, ", "), c.ref, installerFix(c.ref))
		case !c.ok:
			warnf("The installer %s (%s) isn't there, though new machines and upgrades need it. %s", c.ref, strings.Join(c.machines, ", "), installerFix(c.ref))
		}
	}
}
