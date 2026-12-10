package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"os"
	"sync"
	"time"

	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/vehagn/thyra/thyra/gates"
	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/source"
	"github.com/vehagn/thyra/thyra/state"
)

// gitOptions are the flags that point Thyra at a repository, its signers, a state
// folder, and read-only access to the cluster. serve, plan and status share them.
type gitOptions struct {
	repo, branch, signers, stateDir string
	talosconfig, kubeconfig         string
}

func addGitFlags(fs *flag.FlagSet) *gitOptions {
	o := &gitOptions{}
	fs.StringVar(&o.repo, "repo", env("THYRA_REPO", ""), "git repository to follow: URL or local path (THYRA_REPO)")
	fs.StringVar(&o.branch, "branch", env("THYRA_BRANCH", "main"), "branch to follow (THYRA_BRANCH)")
	fs.StringVar(&o.signers, "allowed-signers", env("THYRA_ALLOWED_SIGNERS", ""), "allowed_signers file: the SSH keys whose signed commits are trusted (THYRA_ALLOWED_SIGNERS)")
	fs.StringVar(&o.stateDir, "state-dir", env("THYRA_STATE_DIR", ""), "folder for Thyra's state (THYRA_STATE_DIR)")
	fs.StringVar(&o.talosconfig, "talosconfig", env("THYRA_TALOSCONFIG", ""), "talosconfig with read access (os:reader), for the gates (THYRA_TALOSCONFIG)")
	fs.StringVar(&o.kubeconfig, "kubeconfig", env("THYRA_KUBECONFIG", os.Getenv("KUBECONFIG")), "kubeconfig with read access, for the gates; in a pod the service account is used (THYRA_KUBECONFIG)")

	return o
}

func (o *gitOptions) enabled() bool { return o.repo != "" }

// planner builds the planner. Close the returned source when done.
func (o *gitOptions) planner(ctx context.Context) (*plan.Planner, error) {
	switch {
	case o.repo == "":
		return nil, errors.New("set --repo (THYRA_REPO)")
	case o.signers == "":
		return nil, errors.New("set --allowed-signers (THYRA_ALLOWED_SIGNERS): Thyra acts only on signed commits")
	}

	signers, err := source.LoadSigners(o.signers)
	if err != nil {
		return nil, err
	}

	dir, err := state.Open(o.stateDir)
	if err != nil {
		return nil, err
	}

	kube, dyn, err := o.kube()
	if err != nil {
		return nil, err
	}

	return &plan.Planner{
		Source: &source.Source{Repo: o.repo, Branch: o.branch, Signers: signers, CacheDir: dir.GitCache()},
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
	case os.Getenv("KUBERNETES_SERVICE_HOST") != "":
		cfg, err = rest.InClusterConfig()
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

// status is the rollout view of a plan: the sync in progress if there is one, or the
// last sync of the planned commit, otherwise what the plan says is waiting.
func status(st *state.State, p *plan.Plan) *state.Rollout {
	if r := st.Rollout; r != nil {
		switch r.Phase {
		case state.PhaseRunning, state.PhaseBlocked:
			return r
		case state.PhaseDone, state.PhaseFailed:
			// The last sync of this very commit: its outcome says more than the plan,
			// which still lists machines that were skipped because they hadn't enrolled.
			if p.Commit != nil && r.Commit == p.Commit.Hash {
				return r
			}
		}
	}

	r := &state.Rollout{Phase: p.Phase, Gates: p.Gates, Error: p.Error, Updated: p.At}
	if p.Commit != nil {
		r.Commit = p.Commit.Hash
	}

	return r
}

// watcher keeps the latest plan for the server, refreshing it on an interval.
type watcher struct {
	planner  *plan.Planner
	interval time.Duration
	log      *slog.Logger

	mu      sync.RWMutex
	plan    *plan.Plan
	rollout *state.Rollout
	err     string
}

func (w *watcher) run(ctx context.Context) {
	defer w.planner.Source.Close()

	t := time.NewTicker(w.interval)
	defer t.Stop()

	for {
		w.refresh(ctx)

		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (w *watcher) refresh(ctx context.Context) {
	res, err := w.planner.Make(ctx)

	w.mu.Lock()
	defer w.mu.Unlock()

	if err != nil {
		w.err = err.Error()
		w.log.Error("plan failed", "err", err)

		return
	}

	defer res.Cleanup()

	st, err := w.planner.State.Load()
	if err != nil {
		w.err = err.Error()

		return
	}

	if w.plan == nil || w.plan.Phase != res.Plan.Phase || commitOf(w.plan) != commitOf(res.Plan) {
		w.log.Info("plan", "phase", res.Plan.Phase, "commit", commitOf(res.Plan), "error", res.Plan.Error)
	}

	w.plan, w.rollout, w.err = res.Plan, status(st, res.Plan), ""
}

func (w *watcher) snapshot() (*plan.Plan, *state.Rollout, string) {
	w.mu.RLock()
	defer w.mu.RUnlock()

	return w.plan, w.rollout, w.err
}

func commitOf(p *plan.Plan) string {
	if p == nil || p.Commit == nil {
		return ""
	}

	return p.Commit.Hash
}
