package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vehagn/thyra/thyra/gates"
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

const planUsage = `usage: thyra plan [--diff] [--offline] [--output text|json]

Show what thyra sync would do, without changing anything. We ask every machine what it's running,
and compare that to the last commit. This way we find changes in git, as well as machines that
have been changed in some other way.

Without the cluster's keys, or with --offline, we compare the last commit to the last sync instead.
In a script you can use --detailed-exitcode, which exits with 2 if there's something to sync.`

// cmdPlan shows what a sync would change. It only reads: nothing is applied and the state is
// left as it was.
func cmdPlan(args []string) error {
	fs := flag.NewFlagSet("plan", flag.ExitOnError)
	opts := addGitFlags(fs)
	output := outputFlag(fs)
	registryAuth := registryAuthFlag(fs)
	showDiff := fs.Bool("diff", false, "show the diff for each machine's config (always included with json)")
	offline := fs.Bool("offline", false, "compare to the last sync, instead of asking the machines, Kubernetes, and the registry")
	detailed := fs.Bool("detailed-exitcode", false, "exit with 2 if a machine would change, 0 if not, and 1 on errors (like tofu plan)")

	if pos, err := parseArgs(fs, args); err != nil {
		return err
	} else if len(pos) > 0 {
		return errors.New("thyra plan always shows all the machines, so you can't name any. You can do that with thyra sync")
	}

	if err := checkOutput(*output); err != nil {
		return err
	}

	ctx, stop := signalContext()
	defer stop()

	look := func() (*clusterLook, error) {
		if *offline {
			return opts.lookAway(ctx, false)
		}

		s := begin("Asking the machines what they're running")
		defer s.end()

		return opts.look(ctx, *registryAuth)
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
			printInstallers(ctx, p)
		}
	}

	if *detailed && p.Changes() {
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

const statusUsage = `usage: thyra status [--output text|json]

Show how the cluster is doing. This includes the last commit, the last sync, the machines, and the
health checks (the gates in rollout.yaml). If a sync is running in another terminal, you can also
see how far it has come.`

// cmdStatus shows the cluster: worked out here from the repository, or from the state folder
// alone.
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

	if !opts.enabled() && opts.stateDir != "" {
		dir, err := state.Open(opts.stateDir)
		if err != nil {
			return err
		}

		st, err := dir.Load()
		if err != nil {
			return err
		}

		return writeJSONTo(os.Stdout, stored(st))
	}

	ctx, stop := signalContext()
	defer stop()

	s := begin("Asking the machines and Kubernetes")
	defer s.end()

	l, err := opts.look(ctx, env("THYRA_REGISTRY_AUTH", ""))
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
	s.end()

	printStatus(os.Stdout, l, st, nodes)
	opts.warnings(l.res.Plan)

	return nil
}

func printStatus(w io.Writer, l *clusterLook, st *state.State, nodes []listedNode) {
	t, p := stdoutStyle(w), l.res.Plan

	printCommit(w, p)

	if last := lastSync(st); last != "" {
		fmt.Fprintf(w, "%s  %s\n", t.style(styleDim, "last sync  "), last)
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

	what := shortHash(r.Commit) + ", " + ago(time.Now(), r.Updated)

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
	t := stdoutStyle(w)
	fmt.Fprintf(w, "%s  %s  %s\n", t.style(styleDim, "last commit"), t.style(styleWarn, shortHash(p.Hash)), t.style(styleBold, p.Subject))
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

	printCommit(w, p)

	if p.Applied != p.Hash && p.Changes() {
		fmt.Fprintf(w, "%s  %s\n", t.style(styleDim, "last synced"), orDefault(shortHash(p.Applied), "none yet"))
	}

	if len(p.Machines) > 0 {
		fmt.Fprintln(w)
		writeChanges(w, t, p.Machines)
		printGates(w, p.Gates)
	}

	if showDiff {
		for _, m := range p.Machines {
			if m.Diff != "" {
				fmt.Fprintf(w, "\n%s", styleDiff(t, m.Diff))
			}
		}
	}

	fmt.Fprintf(w, "\n%s\n", phaseWords(p))
}

func printGates(w io.Writer, results []state.GateResult) {
	if len(results) == 0 {
		return
	}

	t := stdoutStyle(w)

	fmt.Fprintln(w)

	rows := [][]cell{{{"GATE", styleDim}, {"OK", styleDim}, {"", styleDim}}}

	for _, g := range results {
		ok := cell{"✗ no", styleErr}
		if g.OK {
			ok = cell{"✓ yes", styleOK}
		}

		if !t.styled {
			ok.text = strings.TrimPrefix(strings.TrimPrefix(ok.text, "✓ "), "✗ ")
		}

		rows = append(rows, []cell{{g.Name, styleBold}, ok, {g.Detail, ""}})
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

		at := 0

		for i, c := range r {
			if i == len(r)-1 {
				b.WriteString(t.style(c.style, hang(c.text, at, t.width())))

				break
			}

			at += widths[i] + 2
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
			warnf("Couldn't check if the installer %s exists: %v", c.ref, c.err)
		case !c.ok && c.reinstall:
			warnf("%s would install from %s, which doesn't exist, so you can't sync yet. %s", strings.Join(c.machines, ", "), c.ref, installerFix(c.ref))
		case !c.ok:
			warnf("The installer %s (%s) doesn't exist, and it's needed for new machines and upgrades. %s", c.ref, strings.Join(c.machines, ", "), installerFix(c.ref))
		}
	}
}
