package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"slices"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"

	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/state"
)

// cmdSync applies the head of the branch in the foreground: one machine at a
// time, behind the gates. It holds the secrets bundle only while it runs, and records
// its progress in the state folder, so `thyra status` can follow it from elsewhere.
func cmdSync(args []string) error {
	fs := flag.NewFlagSet("sync", flag.ExitOnError)
	opts := addGitFlags(fs)
	output := outputFlag(fs)
	registryAuth := registryAuthFlag(fs)

	machines, err := parseArgs(fs, args)
	if err != nil {
		return err
	}

	if err := checkOutput(*output); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	ro, runErr := syncHead(ctx, opts, *registryAuth, slog.New(logHandler()), machines)
	if ro == nil {
		return runErr
	}

	if *output == "json" {
		if err := writeJSONTo(os.Stdout, ro); err != nil {
			return err
		}
	} else {
		printRollout(os.Stdout, ro)
	}

	return runErr
}

// syncHead applies the head of the branch to the machines named, or to all of them when none
// is. The rollout it returns is nil when it didn't get as far as one.
func syncHead(ctx context.Context, opts *gitOptions, registryAuth string, log *slog.Logger, machines []string) (*state.Rollout, error) {
	if opts.secrets == "" {
		return nil, errors.New("set --secrets (THYRA_SECRETS): a sync needs the cluster's secrets bundle (in a cluster repository .thyra/ has it: cd into one, or thyra init)")
	}

	bundle, err := secrets.LoadBundle(opts.secrets)
	if err != nil {
		return nil, err
	}

	planner, err := opts.planner(ctx)
	if err != nil {
		return nil, err
	}
	defer planner.Source.Close()

	unlock, err := planner.State.Lock()
	if err != nil {
		return nil, err
	}
	defer unlock()

	res, err := planner.Make(ctx)
	if err != nil {
		return nil, err
	}
	defer res.Cleanup()

	runner := &rollout.Runner{}

	var configs map[string][]byte

	if res.Inventory != nil {
		picked, err := planFor(res.Plan, machines)
		if err != nil {
			return nil, err
		}

		if err := checkSyncInstallers(ctx, picked); err != nil {
			return nil, err
		}

		docs, err := readRegistryAuth(registryAuth)
		if err != nil {
			return nil, err
		}

		if configs, err = rollout.Render(res, bundle, docs); err != nil {
			return nil, err
		}

		var cleanup func()

		if runner, cleanup, err = opts.syncTargets(ctx, bundle, res.Inventory); err != nil {
			return nil, err
		}
		defer cleanup()

		runner.Rerender = func(name, kube string) ([]byte, error) { return rollout.RenderMachine(res, bundle, docs, name, kube) }
	}

	runner.Planner, runner.Log, runner.Only = planner, log, machines

	return runner.Run(ctx, res, configs)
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
			return nil, fmt.Errorf("no machine %s at the head of the branch", name)
		}

		part.Machines = append(part.Machines, p.Machines[i])
	}

	return &part, nil
}
