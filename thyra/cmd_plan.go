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
	"text/tabwriter"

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
	}

	// A refused head is still a plan (it says why), but scripts should see a failure.
	if res.Plan.Phase == state.PhaseRefused {
		return errors.New(res.Plan.Error)
	}

	return nil
}

// cmdStatus shows the rollout: from a running Thyra with --url, worked out here from the
// repository and the state folder with --repo, or from the state folder alone.
func cmdStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	opts := addGitFlags(fs)
	output := outputFlag(fs)
	newClient := clientFlags(fs)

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
		c, err := newClient()
		if err != nil {
			return errors.New("give --url for a running Thyra, --repo (with --allowed-signers and --state-dir) to work it out here, or --state-dir alone")
		}

		body, err := c.do("GET", "/v1/rollout", nil)
		if err != nil {
			return err
		}

		if err := json.Unmarshal(body, &r); err != nil {
			return err
		}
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
	if p.Commit != nil {
		fmt.Fprintf(w, "commit   %s  %s\n", shortHash(p.Commit.Hash), p.Commit.Subject)
		fmt.Fprintf(w, "signer   %s\n", dash(p.Commit.Signer))
	}

	fmt.Fprintf(w, "applied  %s\n", dash(shortHash(p.Applied)))
	fmt.Fprintf(w, "state    %s\n", p.Phase)

	if p.Error != "" {
		fmt.Fprintf(w, "error    %s\n", p.Error)
	}

	if len(p.Machines) > 0 {
		fmt.Fprintln(w)

		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "MACHINE\tROLE\tACTION\tWHY")

		for _, m := range p.Machines {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", m.Name, m.Role, m.Action, strings.Join(m.Reasons, "; "))
		}

		tw.Flush()
	}

	printGates(w, p.Gates)

	if showDiff {
		for _, m := range p.Machines {
			if m.Diff != "" {
				fmt.Fprintf(w, "\n%s", m.Diff)
			}
		}
	}
}

func printRollout(w io.Writer, r *state.Rollout) {
	fmt.Fprintf(w, "commit  %s\n", dash(shortHash(r.Commit)))
	fmt.Fprintf(w, "state   %s\n", r.Phase)

	if r.Node != "" {
		fmt.Fprintf(w, "node    %s (%s)\n", r.Node, r.Step)
	}

	if len(r.Done) > 0 {
		fmt.Fprintf(w, "done    %s\n", strings.Join(r.Done, ", "))
	}

	if r.Error != "" {
		fmt.Fprintf(w, "error   %s\n", r.Error)
	}

	printGates(w, r.Gates)
}

func printGates(w io.Writer, gates []state.GateResult) {
	if len(gates) == 0 {
		return
	}

	fmt.Fprintln(w)

	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "GATE\tKIND\tOK\tDETAIL")

	for _, g := range gates {
		ok := "no"
		if g.OK {
			ok = "yes"
		}

		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", g.Name, g.Kind, ok, g.Detail)
	}

	tw.Flush()
}

func shortHash(h string) string {
	if len(h) > 12 {
		return h[:12]
	}

	return h
}
