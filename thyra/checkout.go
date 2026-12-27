package main

import (
	"context"
	"os"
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

// checkout is the cluster's repository on this computer, and with the keys in its .thyra/ the
// way to the cluster.
type checkout struct {
	w *workspace.Workspace
	// reach takes the place of the cluster's own APIs in tests.
	reach func(*render.Inventory) *rollout.Runner
	// locked: this command has the lock already.
	locked bool
}

// planner plans the head of the branch.
func (o *checkout) planner() (*plan.Planner, error) {
	dir, err := o.state()
	if err != nil {
		return nil, err
	}

	return &plan.Planner{Source: &source.Source{Dir: o.w.Root, Branch: o.w.Branch()}, Path: o.w.Path(), State: dir}, nil
}

func (o *checkout) state() (state.Dir, error) { return state.Open(o.w.File(workspace.StateDir)) }

// lock keeps other commands from changing the cluster until unlock: two of them at once could take
// down one control plane too many.
func (o *checkout) lock() (unlock func(), err error) {
	if o.locked {
		return func() {}, nil
	}

	dir, err := o.state()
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

// bundle is the cluster's keys. We mint our access to the cluster from them when we need it, and
// for no longer. We never use the KUBECONFIG or TALOSCONFIG of your shell.
func (o *checkout) bundle() (*secrets.Bundle, error) {
	if err := needSecrets(o.w); err != nil {
		return nil, err
	}

	return o.w.Bundle()
}

// syncTargets is a runner with admin access minted from the bundle, for as long as the
// sync may take: Talos for every machine, and Kubernetes for the gates and drains. The caller
// sets Planner and Log, and calls cleanup when the sync is over.
func (o *checkout) syncTargets(ctx context.Context, bundle *secrets.Bundle, inv *render.Inventory) (*rollout.Runner, func(), error) {
	if o.reach != nil {
		return o.reach(inv), func() {}, nil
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

// writeDoc writes a document in the cluster's folder, and says what is in it.
func writeDoc(w *workspace.Workspace, name string, data []byte, about string) error {
	if err := os.WriteFile(w.ClusterDir(name), data, 0o644); err != nil {
		return err
	}

	ui.Item(w.Path(name), about)

	return nil
}

// warnTracked warns about a file that holds what (the cluster's keys, say) where git would
// commit it: in a checkout, and nothing ignores it.
func warnTracked(file, what string) {
	abs, err := filepath.Abs(file)
	if err == nil && (git.Repo{Dir: filepath.Dir(abs)}).Tracks(abs) {
		ui.Warn("%s contains %s, and git doesn't ignore it, so make sure to keep it out of your commits", file, what)
	}
}
