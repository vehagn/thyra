// Package cluster goes between the cluster's repository and the running cluster: it plans, shows and
// applies the changes, and gives out access.
//
// Its commands are thyra status, plan, sync, render, kubeconfig and talosconfig, and thyra node list.
package cluster

import (
	"context"
	"path/filepath"
	"time"

	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/role"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/vehagn/thyra/thyra/gates"
	"github.com/vehagn/thyra/thyra/git"
	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/source"
	"github.com/vehagn/thyra/thyra/state"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// Checkout is the cluster's repository on this computer, and with the keys in its .thyra/ the
// way to the cluster.
type Checkout struct {
	// Workspace is where the repository is, the cluster's folder in it, and its .thyra/.
	Workspace *workspace.Workspace
	// Reach takes the place of the cluster's own APIs in tests.
	Reach func(*render.Inventory) *rollout.Runner
	// locked: this command has the lock already.
	locked bool
}

// Planner plans the head of the branch.
func (c *Checkout) Planner() (*plan.Planner, error) {
	dir, err := c.State()
	if err != nil {
		return nil, err
	}

	return &plan.Planner{Source: &source.Source{Dir: c.Workspace.Root, Branch: c.Workspace.Branch()}, Path: c.Workspace.Path(), State: dir}, nil
}

// State is the folder with what Thyra remembers of the cluster between its runs.
func (c *Checkout) State() (state.Dir, error) {
	return state.Open(c.Workspace.File(workspace.StateDir))
}

// Lock keeps other commands from changing the cluster until unlock: two of them at once could take
// down one control plane node too many.
func (c *Checkout) Lock() (unlock func(), err error) {
	if c.locked {
		return func() {}, nil
	}

	dir, err := c.State()
	if err != nil {
		return nil, err
	}

	release, err := dir.Lock()
	if err != nil {
		return nil, err
	}

	c.locked = true

	return func() {
		c.locked = false

		release()
	}, nil
}

// Bundle is the cluster's keys. We mint our access to the cluster from them when we need it, and
// for no longer. We never use the KUBECONFIG or TALOSCONFIG of your shell.
func (c *Checkout) Bundle() (*secrets.Bundle, error) {
	if err := needSecrets(c.Workspace); err != nil {
		return nil, err
	}

	return c.Workspace.Bundle()
}

// Runner is a runner with admin access minted from the bundle, for as long as the
// sync may take: Talos for every machine, and Kubernetes for the gates and drains. The caller
// sets Planner and Log, and calls cleanup when the sync is over.
func (c *Checkout) Runner(ctx context.Context, bundle *secrets.Bundle, inv *render.Inventory) (*rollout.Runner, func(), error) {
	if c.Reach != nil {
		return c.Reach(inv), func() {}, nil
	}

	cps := inv.ControlPlaneAddresses()
	ttl := rollout.SyncTTL(len(inv.Machines))

	talosCfg, err := rollout.TalosConfigFor(bundle, "thyra", cps, ttl, role.Admin)
	if err != nil {
		return nil, nil, err
	}

	checker, cleanup := &gates.Checker{ControlPlaneNodes: cps}, func() {}

	if inv.Cluster.Endpoint != "" {
		cfg, err := rollout.AdminKubeConfigFor(bundle, inv.Cluster.Endpoint, ttl)
		if err != nil {
			return nil, nil, err
		}

		cfg.Timeout = 10 * time.Second

		if checker.Kube, err = kubernetes.NewForConfig(cfg); err != nil {
			return nil, nil, err
		}

		if checker.Dynamic, err = dynamic.NewForConfig(cfg); err != nil {
			return nil, nil, err
		}
	}

	if len(cps) > 0 {
		talos, err := talosclient.New(ctx, talosclient.WithConfig(talosCfg))
		if err != nil {
			return nil, nil, err
		}

		checker.Talos, cleanup = talos, func() { talos.Close() }
	}

	return &rollout.Runner{Machines: &rollout.TalosMachines{Config: talosCfg}, Gates: checker, Kube: checker.Kube}, cleanup, nil
}

// warnTracked warns about a file that holds what (the cluster's keys, say) where git would
// commit it: in a checkout, and nothing ignores it.
func warnTracked(file, what string) {
	abs, err := filepath.Abs(file)
	if err == nil && (git.Repo{Dir: filepath.Dir(abs)}).Tracks(abs) {
		ui.Warn("%s contains %s, and git doesn't ignore it, so make sure to keep it out of your commits", file, what)
	}
}
