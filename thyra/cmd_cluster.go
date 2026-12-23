package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/role"

	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/workspace"
)

// clusterCommand is what etcd snapshot and backup share: the secrets bundle and the
// inventory at the head of the branch.
type clusterCommand struct {
	bundle  *secrets.Bundle
	planner *plan.Planner
	res     *plan.Result
}

func openCluster(ctx context.Context, opts *gitOptions) (*clusterCommand, error) {
	if err := needSecrets(opts.secrets); err != nil {
		return nil, err
	}

	bundle, err := secrets.LoadBundle(opts.secrets)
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

	return &clusterCommand{bundle: bundle, planner: planner, res: res}, nil
}

func (c *clusterCommand) Close() {
	c.res.Cleanup()
	c.planner.Source.Close()
}

// cmdEtcdSnapshot saves an etcd snapshot.
func cmdEtcdSnapshot(args []string) error {
	fs := flag.NewFlagSet("etcd snapshot", flag.ExitOnError)
	opts := addGitFlags(fs)
	out := fs.String("out", "", "where to save the snapshot (default: .thyra/snapshots/etcd-<cluster>-<time>.snapshot in a cluster repository, otherwise the current folder)")

	if _, err := parseArgs(fs, args); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	c, err := openCluster(ctx, opts)
	if err != nil {
		return err
	}
	defer c.Close()

	inv := c.res.Inventory
	if len(inv.ControlPlaneAddresses()) == 0 {
		return errors.New("there's no control plane to create a snapshot from yet. You can set up the first one with thyra bootstrap")
	}

	if *out == "" {
		if *out, err = snapshotFile(inv.Cluster.Name, time.Now()); err != nil {
			return err
		}
	}

	from, n, err := c.snapshot(ctx, *out)
	if err != nil {
		return err
	}

	okf("Saved a snapshot from %s to %s (%s)", from, *out, humanize.Bytes(uint64(n))) //nolint:gosec // never negative
	hintf("It contains every Secret in Kubernetes, so make sure to keep it to yourself. To get an encrypted file with both a snapshot and the cluster's keys, use %s", code("thyra backup"))
	warnTracked(*out, "every Secret in Kubernetes")

	return nil
}

// snapshot saves an etcd snapshot from the first control plane that answers to out. It mints
// an os:etcd:backup certificate, which can do nothing else.
func (c *clusterCommand) snapshot(ctx context.Context, out string) (from string, size int64, err error) {
	inv := c.res.Inventory

	cfg, err := rollout.TalosConfig(c.bundle, inv.ControlPlaneAddresses(), role.EtcdBackup)
	if err != nil {
		return "", 0, err
	}

	machines := &rollout.TalosMachines{Config: cfg}

	var errs []error

	for _, m := range inv.Machines {
		if m.Address == "" || m.Role != "controlplane" {
			continue
		}

		n, err := snapshotFrom(ctx, machines, m.Address, out)
		if err == nil {
			return m.Name, n, nil
		}

		errs = append(errs, fmt.Errorf("%s: %w", m.Name, err))
	}

	return "", 0, errors.Join(append([]error{errors.New("we couldn't create a snapshot on any of the control planes")}, errs...)...)
}

// snapshotFile is where a snapshot goes when no flag says: it holds every Kubernetes
// Secret, so in a cluster repository that is .thyra/snapshots, which it makes.
func snapshotFile(cluster string, at time.Time) (string, error) {
	dir, err := secretFolder(workspace.SnapshotsDir, ".")
	if err != nil {
		return "", err
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}

	return filepath.Join(dir, snapshotName(cluster, at)), nil
}

func snapshotName(cluster string, at time.Time) string {
	return fmt.Sprintf("etcd-%s-%s.snapshot", cluster, at.UTC().Format("20060102T150405Z"))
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
