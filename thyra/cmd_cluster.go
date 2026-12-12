package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/role"

	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/state"
)

// cmdEtcd runs thyra etcd bootstrap | snapshot.
func cmdEtcd(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: thyra etcd bootstrap | snapshot")
	}

	switch args[0] {
	case "help", "-h", "--help":
		fmt.Println("usage: thyra etcd bootstrap [--allow-unreachable] [--wait 5m] | snapshot [--out <file>]")

		return nil
	case "bootstrap":
		return cmdEtcdBootstrap(args[1:])
	case "snapshot":
		return cmdEtcdSnapshot(args[1:])
	default:
		return fmt.Errorf("thyra etcd: unknown command %q (bootstrap or snapshot)", args[0])
	}
}

// clusterCommand is what etcd bootstrap and etcd snapshot share: the secrets bundle and the
// inventory at the signed head of the branch.
type clusterCommand struct {
	bundle  *secrets.Bundle
	planner *plan.Planner
	res     *plan.Result
}

func openCluster(ctx context.Context, opts *gitOptions, secretsFile string) (*clusterCommand, error) {
	if secretsFile == "" {
		return nil, errors.New("set --secrets (THYRA_SECRETS) (in a cluster repository .thyra/ has it: cd into one, or thyra init)")
	}

	bundle, err := secrets.LoadBundle(secretsFile)
	if err != nil {
		return nil, err
	}

	planner, err := opts.planner(ctx)
	if err != nil {
		return nil, err
	}

	res, err := planner.Make(ctx)
	if err != nil {
		planner.Source.Close()

		return nil, err
	}

	if res.Plan.Phase == state.PhaseRefused {
		planner.Source.Close()

		return nil, errors.New(res.Plan.Error)
	}

	return &clusterCommand{bundle: bundle, planner: planner, res: res}, nil
}

func (c *clusterCommand) Close() {
	c.res.Cleanup()
	c.planner.Source.Close()
}

// cmdEtcdBootstrap starts etcd on the first control plane in machines/, once.
func cmdEtcdBootstrap(args []string) error {
	fs := flag.NewFlagSet("etcd bootstrap", flag.ExitOnError)
	opts := addGitFlags(fs)
	secretsFile := fs.String("secrets", env("THYRA_SECRETS", ""), "the cluster's Talos secrets bundle (THYRA_SECRETS)")
	allowUnreachable := fs.Bool("allow-unreachable", false, "bootstrap although some control planes don't answer (they are not installed yet)")
	wait := fs.Duration("wait", 5*time.Minute, "how long to keep asking control planes that don't answer (a machine that was just installed is rebooting)")

	if _, err := parseArgs(fs, args); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	c, err := openCluster(ctx, opts, *secretsFile)
	if err != nil {
		return err
	}
	defer c.Close()

	cfg, err := rollout.AdminTalosConfig(c.bundle, c.res.Inventory.ControlPlaneAddresses())
	if err != nil {
		return err
	}

	b := &rollout.Bootstrapper{
		Machines:         &rollout.TalosMachines{Config: cfg},
		AllowUnreachable: *allowUnreachable,
		Wait:             *wait,
		Log:              slog.New(slog.NewTextHandler(os.Stderr, nil)),
	}

	name, err := b.Bootstrap(ctx, c.res.Inventory)

	switch {
	case errors.Is(err, rollout.ErrAlreadyBootstrapped):
		fmt.Println(err)

		return nil
	case err != nil:
		return err
	}

	fmt.Printf("etcd bootstrapped on %s; the other control planes join by themselves\n", name)

	return nil
}

// cmdEtcdSnapshot saves an etcd snapshot from the first control plane that answers. It
// mints an os:etcd:backup certificate, which can do nothing else.
func cmdEtcdSnapshot(args []string) error {
	fs := flag.NewFlagSet("etcd snapshot", flag.ExitOnError)
	opts := addGitFlags(fs)
	secretsFile := fs.String("secrets", env("THYRA_SECRETS", ""), "the cluster's Talos secrets bundle (THYRA_SECRETS)")
	out := fs.String("out", "", "file to write (default etcd-<cluster>-<time>.snapshot in the current folder)")

	if _, err := parseArgs(fs, args); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	c, err := openCluster(ctx, opts, *secretsFile)
	if err != nil {
		return err
	}
	defer c.Close()

	inv := c.res.Inventory

	if *out == "" {
		*out = fmt.Sprintf("etcd-%s-%s.snapshot", inv.Cluster.Name, time.Now().UTC().Format("20060102T150405Z"))
	}

	cfg, err := rollout.TalosConfig(c.bundle, inv.ControlPlaneAddresses(), role.EtcdBackup)
	if err != nil {
		return err
	}

	machines := &rollout.TalosMachines{Config: cfg}

	var errs []error

	for _, m := range inv.Machines {
		if m.Address == "" || m.Role != "controlplane" {
			continue
		}

		n, err := snapshotFrom(ctx, machines, m.Address, *out)
		if err == nil {
			fmt.Printf("%s: %d bytes from %s\n", *out, n, m.Name)

			return nil
		}

		errs = append(errs, fmt.Errorf("%s: %w", m.Name, err))
	}

	return errors.Join(append([]error{errors.New("no control plane gave a snapshot")}, errs...)...)
}

func snapshotFrom(ctx context.Context, machines rollout.Machines, addr, out string) (int64, error) {
	node, err := machines.Node(ctx, addr)
	if err != nil {
		return 0, err
	}
	defer node.Close()

	s, ok := node.(rollout.Snapshotter)
	if !ok {
		return 0, errors.New("snapshots are not supported")
	}

	f, err := os.CreateTemp(filepath.Dir(out), ".etcd-snapshot-*")
	if err != nil {
		return 0, err
	}
	defer os.Remove(f.Name())

	n, err := s.Snapshot(ctx, f)
	if err == nil {
		err = f.Sync()
	}

	if cerr := f.Close(); err == nil {
		err = cerr
	}

	if err != nil {
		return 0, err
	}

	return n, os.Rename(f.Name(), out)
}
