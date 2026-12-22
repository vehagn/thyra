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

	"github.com/dustin/go-humanize"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/role"

	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/workspace"
)

// clusterCommand is what etcd bootstrap and etcd snapshot share: the secrets bundle and the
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

// cmdEtcdBootstrap starts etcd on the first control plane in machines/, once.
func cmdEtcdBootstrap(args []string) error {
	fs := flag.NewFlagSet("etcd bootstrap", flag.ExitOnError)
	opts := addGitFlags(fs)
	allowUnreachable := fs.Bool("allow-unreachable", false, "bootstrap although some control planes don't answer (they are not installed yet)")
	wait := fs.Duration("wait", 5*time.Minute, "how long to keep asking control planes that don't answer (a machine that was just installed is rebooting)")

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

	cfg, err := rollout.AdminTalosConfig(c.bundle, c.res.Inventory.ControlPlaneAddresses())
	if err != nil {
		return err
	}

	b := &rollout.Bootstrapper{
		Machines:         &rollout.TalosMachines{Config: cfg},
		AllowUnreachable: *allowUnreachable,
		Wait:             *wait,
		Log:              slog.New(logHandler()),
	}

	name, err := b.Bootstrap(ctx, c.res.Inventory)

	switch {
	case errors.Is(err, rollout.ErrAlreadyBootstrapped):
		okf("%v", err)

		return nil
	case err != nil:
		return err
	}

	okf("etcd runs on %s. The other control planes join it by themselves", name)

	return nil
}

// cmdEtcdSnapshot saves an etcd snapshot from the first control plane that answers. It
// mints an os:etcd:backup certificate, which can do nothing else.
func cmdEtcdSnapshot(args []string) error {
	fs := flag.NewFlagSet("etcd snapshot", flag.ExitOnError)
	opts := addGitFlags(fs)
	out := fs.String("out", "", "file to write (default: etcd-<cluster>-<time>.snapshot, in .thyra/snapshots in a cluster repository, else in the current folder)")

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
		return errors.New("there's no control plane to take a snapshot of yet. thyra bootstrap brings up the first one")
	}

	if *out == "" {
		if *out, err = snapshotFile(inv.Cluster.Name, time.Now()); err != nil {
			return err
		}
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
			okf("Saved a snapshot from %s to %s (%s)", m.Name, *out, humanize.Bytes(uint64(n))) //nolint:gosec // never negative
			hintf("It has every Kubernetes Secret, so keep it to yourself. Copy it somewhere else too")
			warnTracked(*out, "every Kubernetes Secret")

			return nil
		}

		errs = append(errs, fmt.Errorf("%s: %w", m.Name, err))
	}

	return errors.Join(append([]error{errors.New("we couldn't get a snapshot from any control plane")}, errs...)...)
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

	return filepath.Join(dir, fmt.Sprintf("etcd-%s-%s.snapshot", cluster, at.UTC().Format("20060102T150405Z"))), nil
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
