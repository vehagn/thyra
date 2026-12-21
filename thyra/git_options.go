package main

import (
	"context"
	"errors"
	"flag"
	"os"
	"time"

	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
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

// gitOptions are the flags that point Thyra at a repository, its signers, a state
// folder, and read-only access to the cluster. serve, plan and status share them.
type gitOptions struct {
	repo, branch, path, signers, pgpKeys, stateDir string
	talosconfig, kubeconfig                        string
}

func addGitFlags(fs *flag.FlagSet) *gitOptions {
	o := &gitOptions{}
	fs.StringVar(&o.repo, "repo", env("THYRA_REPO", ""), "git repository to follow: URL or local path (THYRA_REPO)")
	fs.StringVar(&o.branch, "branch", env("THYRA_BRANCH", "main"), "branch to follow (THYRA_BRANCH)")
	fs.StringVar(&o.path, "path", env("THYRA_PATH", plan.DefaultPath), "folder in the repository with cluster.yaml (THYRA_PATH)")
	fs.StringVar(&o.signers, "allowed-signers", env("THYRA_ALLOWED_SIGNERS", ""), "allowed_signers file: the SSH keys whose signed commits are trusted (THYRA_ALLOWED_SIGNERS)")
	fs.StringVar(&o.pgpKeys, "allowed-pgp-keys", env("THYRA_ALLOWED_PGP_KEYS", ""), "OpenPGP public keys (gpg --armor --export) whose signed commits are trusted (THYRA_ALLOWED_PGP_KEYS)")
	fs.StringVar(&o.stateDir, "state-dir", env("THYRA_STATE_DIR", ""), "folder for Thyra's state (THYRA_STATE_DIR)")
	fs.StringVar(&o.talosconfig, "talosconfig", env("THYRA_TALOSCONFIG", ""), "talosconfig with read access (os:reader), for the gates (THYRA_TALOSCONFIG)")
	fs.StringVar(&o.kubeconfig, "kubeconfig", env("THYRA_KUBECONFIG", os.Getenv("KUBECONFIG")), "kubeconfig with read access, for the gates (THYRA_KUBECONFIG)")

	return o
}

func (o *gitOptions) enabled() bool { return o.repo != "" }

// planner builds the planner. Close the returned source when done.
func (o *gitOptions) planner(ctx context.Context) (*plan.Planner, error) {
	switch {
	case o.repo == "":
		return nil, errors.New("set --repo (THYRA_REPO) (in a cluster repository .thyra/ has it: cd into one, or thyra init)")
	case o.signers == "" && o.pgpKeys == "":
		return nil, errors.New("set --allowed-signers (THYRA_ALLOWED_SIGNERS) for SSH keys or --allowed-pgp-keys (THYRA_ALLOWED_PGP_KEYS) for GnuPG keys, " +
			"or put your signing key in ~/.config/thyra/allowed_signers or allowed_pgp_keys.asc (thyra bootstrap offers to): Thyra acts only on signed commits")
	}

	src := &source.Source{
		Repo: o.repo, Branch: o.branch,
		// From the environment only: a flag would show the token in the process list.
		Token: os.Getenv("THYRA_REPO_TOKEN"), User: os.Getenv("THYRA_REPO_USER"),
	}

	if o.signers != "" {
		signers, err := source.LoadSigners(o.signers)
		if err != nil {
			return nil, err
		}

		src.Signers = signers
	}

	if o.pgpKeys != "" {
		keys, err := source.LoadPGPKeys(o.pgpKeys)
		if err != nil {
			return nil, err
		}

		src.PGPKeys = keys
	}

	dir, err := state.Open(o.stateDir)
	if err != nil {
		return nil, err
	}

	kube, dyn, err := o.kube()
	if err != nil {
		return nil, err
	}

	src.CacheDir = dir.GitCache()

	return &plan.Planner{
		Source: src,
		Path:   o.path,
		State:  dir,
		Checker: func(inv *render.Inventory) *gates.Checker {
			return &gates.Checker{
				Talos:         o.talos(ctx, inv.ControlPlaneAddresses()),
				ControlPlanes: inv.ControlPlaneAddresses(),
				Kube:          kube,
				Dynamic:       dyn,
			}
		},
	}, nil
}

// talos is a client for the control planes, or nil without a talosconfig. A failure
// here shows up as a failing etcd gate, not as an error: the cluster may not exist yet.
func (o *gitOptions) talos(ctx context.Context, endpoints []string) *talosclient.Client {
	if o.talosconfig == "" || len(endpoints) == 0 {
		return nil
	}

	c, err := talosclient.New(ctx, talosclient.WithConfigFromFile(o.talosconfig), talosclient.WithEndpoints(endpoints...))
	if err != nil {
		return nil
	}

	return c
}

func (o *gitOptions) kube() (kubernetes.Interface, dynamic.Interface, error) {
	var (
		cfg *rest.Config
		err error
	)

	switch {
	case o.kubeconfig != "":
		cfg, err = clientcmd.BuildConfigFromFlags("", o.kubeconfig)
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

// syncTargets is a runner with admin access minted from the bundle: Talos for every
// machine, and Kubernetes for the gates and drains unless a kubeconfig is there. The caller sets Planner and Log, and calls cleanup when
// the sync is over.
func (o *gitOptions) syncTargets(ctx context.Context, bundle *secrets.Bundle, inv *render.Inventory) (*rollout.Runner, func(), error) {
	cps := inv.ControlPlaneAddresses()

	talosCfg, err := rollout.AdminTalosConfig(bundle, cps)
	if err != nil {
		return nil, nil, err
	}

	kube, dyn, err := o.kube()
	if err != nil {
		return nil, nil, err
	}

	if kube == nil {
		cfg, err := rollout.AdminKubeConfig(bundle, inv.Cluster.Endpoint)
		if err != nil {
			return nil, nil, err
		}

		if kube, err = kubernetes.NewForConfig(cfg); err != nil {
			return nil, nil, err
		}

		if dyn, err = dynamic.NewForConfig(cfg); err != nil {
			return nil, nil, err
		}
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
