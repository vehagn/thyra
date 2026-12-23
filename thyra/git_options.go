package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/role"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/vehagn/thyra/thyra/gates"
	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/source"
	"github.com/vehagn/thyra/thyra/state"
)

// gitOptions are the flags that point Thyra at a repository, a state folder and the
// cluster.
type gitOptions struct {
	repo, branch, path, stateDir string
	// secrets is the bundle Thyra mints its access to the cluster from, when it needs it
	// and for no longer. talosconfig and kubeconfig, if given, take its place for the gates.
	secrets, talosconfig, kubeconfig string
	// reach takes the place of the cluster's own APIs in tests.
	reach func(*render.Inventory) *rollout.Runner
}

func addGitFlags(fs *flag.FlagSet) *gitOptions {
	o := &gitOptions{}
	fs.StringVar(&o.repo, "repo", env("THYRA_REPO", ""), "the git repository to use, as a URL or a local path (THYRA_REPO)")
	fs.StringVar(&o.branch, "branch", env("THYRA_BRANCH", "main"), "the branch to use (THYRA_BRANCH)")
	fs.StringVar(&o.path, "path", env("THYRA_PATH", plan.DefaultPath), "the folder in the repository that has cluster.yaml (THYRA_PATH)")
	fs.StringVar(&o.stateDir, "state-dir", env("THYRA_STATE_DIR", ""), "the folder for Thyra's state (THYRA_STATE_DIR)")
	fs.StringVar(&o.secrets, "secrets", env("THYRA_SECRETS", ""), "the cluster's Talos secrets bundle, which we make our access to the cluster from (THYRA_SECRETS)")
	fs.StringVar(&o.talosconfig, "talosconfig", env("THYRA_TALOSCONFIG", ""), "a talosconfig for the checks that thyra plan and thyra status show, instead of access made from --secrets (THYRA_TALOSCONFIG. One with os:reader is enough)")
	fs.StringVar(&o.kubeconfig, "kubeconfig", env("THYRA_KUBECONFIG", ""), "a kubeconfig for the checks, and for draining machines, instead of access made from --secrets (THYRA_KUBECONFIG. We never use your shell's KUBECONFIG)")

	return o
}

func (o *gitOptions) enabled() bool { return o.repo != "" }

// planner builds the planner. Close the returned source when done. It takes a branch whose history
// was rewritten since the last sync, for the command to say so.
func (o *gitOptions) planner(ctx context.Context) (*plan.Planner, error) {
	if o.repo == "" {
		_, err := needWorkspace()

		return nil, cmp.Or(err, errors.New("we need to know which repository to use, with --repo (THYRA_REPO)"))
	}

	src := &source.Source{
		Repo: o.repo, Branch: o.branch,
		// From the environment only: a flag would show the token in the process list.
		Token: os.Getenv("THYRA_REPO_TOKEN"), User: os.Getenv("THYRA_REPO_USER"),
	}

	dir, err := state.Open(o.stateDir)
	if err != nil {
		return nil, err
	}

	src.CacheDir = dir.GitCache()

	return &plan.Planner{Source: src, Path: o.path, State: dir, Rewritten: true}, nil
}

// readTTL is how long the certificates plan and status check the gates with are valid.
const readTTL = 10 * time.Minute

// checkGates makes the planner check the gates too, for plan and status to show: with the
// talosconfig and kubeconfig given, else with certificates minted from the bundle for each
// plan. Without either, the gates say so.
func (o *gitOptions) checkGates(ctx context.Context, planner *plan.Planner) error {
	var bundle *secrets.Bundle

	if o.secrets != "" {
		var err error
		if bundle, err = secrets.LoadBundle(o.secrets); err != nil {
			return err
		}
	}

	planner.Checker = func(inv *render.Inventory) (*gates.Checker, func(), error) {
		cps := inv.ControlPlaneAddresses()

		talos, err := o.talos(ctx, bundle, cps)
		if err != nil {
			return nil, nil, fmt.Errorf("Talos access: %w", err)
		}

		cleanup := func() {}
		if talos != nil {
			cleanup = func() { talos.Close() }
		}

		kube, dyn, err := o.kube(bundle, inv.Cluster.Endpoint, readTTL)
		if err != nil {
			cleanup()

			return nil, nil, fmt.Errorf("Kubernetes access: %w", err)
		}

		return &gates.Checker{Talos: talos, ControlPlanes: cps, Kube: kube, Dynamic: dyn}, cleanup, nil
	}

	return nil
}

// talos is a client for the control planes that only reads: from the talosconfig given,
// else minted from the bundle. It is nil without either, or without a control plane.
func (o *gitOptions) talos(ctx context.Context, bundle *secrets.Bundle, endpoints []string) (*talosclient.Client, error) {
	if len(endpoints) == 0 {
		return nil, nil
	}

	access := talosclient.WithConfigFromFile(o.talosconfig)

	if o.talosconfig == "" {
		if bundle == nil {
			return nil, nil
		}

		cfg, err := rollout.TalosConfigFor(bundle, "thyra", endpoints, readTTL, role.Reader)
		if err != nil {
			return nil, err
		}

		access = talosclient.WithConfig(cfg)
	}

	return talosclient.New(ctx, access, talosclient.WithEndpoints(endpoints...))
}

// kube is a client for Kubernetes: from the kubeconfig given, else minted from the bundle
// for ttl. It is nil without either, or before the cluster has an endpoint.
func (o *gitOptions) kube(bundle *secrets.Bundle, endpoint string, ttl time.Duration) (kubernetes.Interface, dynamic.Interface, error) {
	var (
		cfg *rest.Config
		err error
	)

	switch {
	case o.kubeconfig != "":
		cfg, err = clientcmd.BuildConfigFromFlags("", o.kubeconfig)
	case bundle != nil && endpoint != "":
		cfg, err = rollout.AdminKubeConfigFor(bundle, endpoint, ttl)
	default:
		return nil, nil, nil
	}

	if err != nil {
		return nil, nil, err
	}

	cfg.Timeout = 10 * time.Second

	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, nil, err
	}

	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, nil, err
	}

	return kube, dyn, nil
}

// syncTargets is a runner with admin access minted from the bundle, for as long as the
// sync may take: Talos for every machine, and Kubernetes for the gates and drains, unless
// a kubeconfig is given. The caller sets Planner and Log, and calls cleanup when the sync
// is over.
func (o *gitOptions) syncTargets(ctx context.Context, bundle *secrets.Bundle, inv *render.Inventory) (*rollout.Runner, func(), error) {
	if o.reach != nil {
		return o.reach(inv), func() {}, nil
	}

	cps := inv.ControlPlaneAddresses()
	ttl := rollout.SyncTTL(len(inv.Machines))

	talosCfg, err := rollout.TalosConfigFor(bundle, "thyra", cps, ttl, role.Admin)
	if err != nil {
		return nil, nil, err
	}

	kube, dyn, err := o.kube(bundle, inv.Cluster.Endpoint, ttl)
	if err != nil {
		return nil, nil, err
	}

	checker := &gates.Checker{ControlPlanes: cps, Kube: kube, Dynamic: dyn}
	cleanup := func() {}

	if len(cps) > 0 {
		c, err := talosclient.New(ctx, talosclient.WithConfig(talosCfg))
		if err != nil {
			return nil, nil, err
		}

		checker.Talos, cleanup = c, func() { c.Close() }
	}

	return &rollout.Runner{Machines: &rollout.TalosMachines{Config: talosCfg}, Gates: checker, Kube: kube}, cleanup, nil
}
