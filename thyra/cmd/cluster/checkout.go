// Package cluster goes between the cluster's repository and the running cluster: it plans, shows and
// applies the changes, and gives out access.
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
	Workspace *workspace.Workspace
	// Reach takes the place of the cluster's own APIs in tests.
	Reach func(*render.Inventory) *rollout.Runner
	// locked: this command has the lock already.
	locked bool
}

// Planner plans the head of the branch.
func (o *Checkout) Planner() (*plan.Planner, error) {
	dir, err := o.State()
	if err != nil {
		return nil, err
	}

	return &plan.Planner{Source: &source.Source{Dir: o.Workspace.Root, Branch: o.Workspace.Branch()}, Path: o.Workspace.Path(), State: dir}, nil
}

func (o *Checkout) State() (state.Dir, error) {
	return state.Open(o.Workspace.File(workspace.StateDir))
}

// Lock keeps other commands from changing the cluster until unlock: two of them at once could take
// down one control plane too many.
func (o *Checkout) Lock() (unlock func(), err error) {
	if o.locked {
		return func() {}, nil
	}

	dir, err := o.State()
	if err != nil {
		return nil, err
	}

	release, err := dir.Lock()
	if err != nil {
		return nil, err
	}

	o.locked = true

	return func() {
		o.locked = false

		release()
	}, nil
}

// Bundle is the cluster's keys. We mint our access to the cluster from them when we need it, and
// for no longer. We never use the KUBECONFIG or TALOSCONFIG of your shell.
func (o *Checkout) Bundle() (*secrets.Bundle, error) {
	if err := needSecrets(o.Workspace); err != nil {
		return nil, err
	}

	return o.Workspace.Bundle()
}

// SyncTargets is a runner with admin access minted from the bundle, for as long as the
// sync may take: Talos for every machine, and Kubernetes for the gates and drains. The caller
// sets Planner and Log, and calls cleanup when the sync is over.
func (o *Checkout) SyncTargets(ctx context.Context, bundle *secrets.Bundle, inv *render.Inventory) (*rollout.Runner, func(), error) {
	if o.Reach != nil {
		return o.Reach(inv), func() {}, nil
	}

	cps := inv.ControlPlaneAddresses()
	ttl := rollout.SyncTTL(len(inv.Machines))

	talosCfg, err := rollout.TalosConfigFor(bundle, "thyra", cps, ttl, role.Admin)
	if err != nil {
		return nil, nil, err
	}

	checker, cleanup := &gates.Checker{ControlPlanes: cps}, func() {}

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
		c, err := talosclient.New(ctx, talosclient.WithConfig(talosCfg))
		if err != nil {
			return nil, nil, err
		}

		checker.Talos, cleanup = c, func() { c.Close() }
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
