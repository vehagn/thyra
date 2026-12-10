package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"os"
	"os/signal"

	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/vehagn/thyra/thyra/gates"
	"github.com/vehagn/thyra/thyra/render"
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

	if _, err := parseArgs(fs, args); err != nil {
		return err
	}

	if err := checkOutput(*output); err != nil {
		return err
	}

	if *secretsFile == "" {
		return errors.New("set --secrets (THYRA_SECRETS): a sync needs the cluster's secrets bundle")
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

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	runner := &rollout.Runner{Planner: planner, Log: log}

	var configs map[string][]byte

	if res.Inventory != nil {
		if configs, err = rollout.Render(res, bundle); err != nil {
			return err
		}

		if runner.Machines, runner.Gates, err = syncClients(ctx, opts, bundle, res.Inventory); err != nil {
			return err
		}
	}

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

// syncClients mints admin access from the bundle: Talos for every machine, and
// Kubernetes for the gates unless --kubeconfig gives other credentials.
func syncClients(ctx context.Context, opts *gitOptions, bundle *secrets.Bundle, inv *render.Inventory) (rollout.Machines, rollout.Gates, error) {
	cps := inv.ControlPlaneAddresses()

	talosCfg, err := rollout.AdminTalosConfig(bundle, cps)
	if err != nil {
		return nil, nil, err
	}

	machines := &rollout.TalosMachines{Config: talosCfg}

	var kubeCfg *rest.Config

	if opts.kubeconfig != "" {
		kubeCfg, err = clientcmd.BuildConfigFromFlags("", opts.kubeconfig)
	} else {
		kubeCfg, err = rollout.AdminKubeConfig(bundle, inv.Cluster.Endpoint)
	}

	if err != nil {
		return nil, nil, err
	}

	kube, err := kubernetes.NewForConfig(kubeCfg)
	if err != nil {
		return nil, nil, err
	}

	dyn, err := dynamic.NewForConfig(kubeCfg)
	if err != nil {
		return nil, nil, err
	}

	checker := &gates.Checker{ControlPlanes: cps, Kube: kube, Dynamic: dyn}

	if len(cps) > 0 {
		if checker.Talos, err = talosclient.New(ctx, talosclient.WithConfig(talosCfg)); err != nil {
			return nil, nil, err
		}
	}

	return machines, checker, nil
}
