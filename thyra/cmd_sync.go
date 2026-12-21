package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"os"
	"os/signal"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"

	"github.com/vehagn/thyra/thyra/rollout"
)

// cmdSync applies the signed head of the branch in the foreground: one machine at a
// time, behind the gates. It holds the secrets bundle only while it runs, and records
// its progress in the state folder, so `thyra status` can follow it from elsewhere.
func cmdSync(args []string) error {
	fs := flag.NewFlagSet("sync", flag.ExitOnError)
	opts := addGitFlags(fs)
	output := outputFlag(fs)
	secretsFile := fs.String("secrets", env("THYRA_SECRETS", ""), "the cluster's Talos secrets bundle (THYRA_SECRETS)")
	registryAuth := registryAuthFlag(fs)

	if _, err := parseArgs(fs, args); err != nil {
		return err
	}

	if err := checkOutput(*output); err != nil {
		return err
	}

	if *secretsFile == "" {
		return errors.New("set --secrets (THYRA_SECRETS): a sync needs the cluster's secrets bundle (in a cluster repository .thyra/ has it: cd into one, or thyra init)")
	}

	bundle, err := secrets.LoadBundle(*secretsFile)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	planner, err := opts.planner(ctx)
	if err != nil {
		return err
	}
	defer planner.Source.Close()

	unlock, err := planner.State.Lock()
	if err != nil {
		return err
	}
	defer unlock()

	res, err := planner.Make(ctx)
	if err != nil {
		return err
	}
	defer res.Cleanup()

	if err := checkSyncInstallers(ctx, res.Plan); err != nil {
		return err
	}

	runner := &rollout.Runner{}

	var configs map[string][]byte

	if res.Inventory != nil {
		docs, err := readRegistryAuth(*registryAuth)
		if err != nil {
			return err
		}

		if configs, err = rollout.Render(res, bundle, docs); err != nil {
			return err
		}

		var cleanup func()

		if runner, cleanup, err = opts.syncTargets(ctx, bundle, res.Inventory); err != nil {
			return err
		}
		defer cleanup()

		runner.Rerender = func(name, kube string) ([]byte, error) { return rollout.RenderMachine(res, bundle, docs, name, kube) }
	}

	runner.Planner, runner.Log = planner, slog.New(logHandler())

	ro, runErr := runner.Run(ctx, res, configs)

	if *output == "json" {
		if err := writeJSONTo(os.Stdout, ro); err != nil {
			return err
		}
	} else {
		printRollout(os.Stdout, ro)
	}

	return runErr
}
