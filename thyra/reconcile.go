package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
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
	repo, branch, path, signers, stateDir string
	talosconfig, kubeconfig               string
}

func addGitFlags(fs *flag.FlagSet) *gitOptions {
	o := &gitOptions{}
	fs.StringVar(&o.repo, "repo", env("THYRA_REPO", ""), "git repository to follow: URL or local path (THYRA_REPO)")
	fs.StringVar(&o.branch, "branch", env("THYRA_BRANCH", "main"), "branch to follow (THYRA_BRANCH)")
	fs.StringVar(&o.path, "path", env("THYRA_PATH", plan.DefaultPath), "folder in the repository with cluster.yaml (THYRA_PATH)")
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
		return nil, errors.New("set --repo (THYRA_REPO) (in a cluster repository .thyra/ has it: cd into one, or thyra init)")
	case o.signers == "":
		return nil, errors.New("set --allowed-signers (THYRA_ALLOWED_SIGNERS), or put your SSH signing key in ~/.config/thyra/allowed_signers (thyra bootstrap offers to): Thyra acts only on signed commits")
	}

	signers, err := source.LoadSigners(o.signers)
	if err != nil {
		return nil, err
	}

	dir, err := state.Open(o.stateDir)
	if err != nil {
		return nil, err
	}

	if err := ensureTemp(string(dir)); err != nil {
		return nil, err
	}

	kube, dyn, err := o.kube()
	if err != nil {
		return nil, err
	}

	return &plan.Planner{
		Source: &source.Source{
			Repo: o.repo, Branch: o.branch, Signers: signers, CacheDir: dir.GitCache(),
			// From the environment only: a flag would show the token in the process list.
			Token: os.Getenv("THYRA_REPO_TOKEN"), User: os.Getenv("THYRA_REPO_USER"),
		},
		Path:  o.path,
		State: dir,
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

// ensureTemp makes sure there is somewhere for temporary files. Thyra's image is built
// from scratch and has no /tmp, and in a pod the root filesystem is read-only, so when
// the usual folder can't be written, temporary files go under the state folder.
func ensureTemp(stateDir string) error {
	if probe, err := os.MkdirTemp("", "thyra-probe-"); err == nil {
		return os.Remove(probe)
	}

	tmp := filepath.Join(stateDir, "tmp")
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return fmt.Errorf("no folder for temporary files: %w", err)
	}

	// What a crash left behind. Another Thyra may share the folder, so only old entries.
	if entries, err := os.ReadDir(tmp); err == nil {
		for _, e := range entries {
			if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > time.Hour {
				_ = os.RemoveAll(filepath.Join(tmp, e.Name()))
			}
		}
	}

	return os.Setenv("TMPDIR", tmp)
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

// syncTargets is a runner with admin access minted from the bundle: Talos for every
// machine, and Kubernetes for the gates and drains unless a kubeconfig or the pod's
// service account is there. The caller sets Planner and Log, and calls cleanup when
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

// watcher keeps the latest plan for the server, refreshing it on an interval. While the
// secrets bundle is lent (vault), it also acts on the plan: it approves machines listed
// in git that are waiting to enrol, and syncs.
type watcher struct {
	planner  *plan.Planner
	interval time.Duration
	log      *slog.Logger
	// opts reaches the cluster for syncs; vault and store may be nil, and then the
	// watcher only plans.
	opts  *gitOptions
	vault *vault
	store *Store
	// targets reaches the cluster for a sync; tests replace it. Default opts.syncTargets.
	targets func(context.Context, *secrets.Bundle, *render.Inventory) (*rollout.Runner, func(), error)

	// pub writes the status mirror into the cluster; nil without one.
	pub *publisher

	pokeCh  chan struct{}
	syncing atomic.Bool
	// held is the commit and lend whose rollout failed: it isn't retried until a new
	// commit or a new unlock.
	held string
	// tried is the commit and lend last synced.
	tried string

	mu       sync.RWMutex
	plan     *plan.Plan
	rollout  *state.Rollout
	err      string
	approved map[string]bool // uuids approved from git during this lend
}

func (w *watcher) run(ctx context.Context) {
	defer w.planner.Source.Close()

	if w.pub != nil {
		go w.publishLoop(ctx)
	}

	t := time.NewTicker(w.interval)
	defer t.Stop()

	for {
		w.refresh(ctx)

		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-w.pokes():
		}
	}
}

// poke asks for a refresh now, without waiting for the interval.
func (w *watcher) poke() {
	select {
	case w.pokes() <- struct{}{}:
	default:
	}
}

func (w *watcher) pokes() chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.pokeCh == nil {
		w.pokeCh = make(chan struct{}, 1)
	}

	return w.pokeCh
}

func (w *watcher) refresh(ctx context.Context) {
	res, err := w.planner.Make(ctx)
	if err != nil {
		w.mu.Lock()
		w.err = err.Error()
		w.mu.Unlock()
		w.log.Error("plan failed", "err", err)

		return
	}

	defer res.Cleanup()

	if !w.show(res) {
		return
	}

	if w.pub != nil && res.Inventory != nil {
		w.pub.specs(ctx, res.Dir, res.Plan.Hash)
		w.publish(ctx)
	}

	if w.act(ctx, res) {
		w.poke()
	}

	w.publish(ctx)
}

// publishLoop keeps the status mirror up to date during a sync, which refresh waits for.
func (w *watcher) publishLoop(ctx context.Context) {
	t := time.NewTicker(publishEvery)
	defer t.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if w.syncing.Load() {
				w.publish(ctx)
			}
		}
	}
}

// publish writes the status mirror from the latest plan, rollout, state, machine table
// and lend.
func (w *watcher) publish(ctx context.Context) {
	if w.pub == nil {
		return
	}

	v := view{enrolment: map[string]string{}}
	v.plan, v.rollout, v.err = w.snapshot()

	if st, err := w.planner.State.Load(); err == nil {
		v.state = st
	}

	if w.store != nil {
		for _, m := range w.store.List() {
			v.enrolment[m.UUID] = string(m.State)
		}
	}

	if _, _, until, _, ok := w.vault.getAll(); ok {
		v.lentUntil = until
	}

	w.pub.status(ctx, v)
}

// show makes res the latest plan, and reports whether that worked.
func (w *watcher) show(res *plan.Result) bool {
	st, err := w.planner.State.Load()

	w.mu.Lock()
	defer w.mu.Unlock()

	if err != nil {
		w.err = err.Error()

		return false
	}

	if w.plan == nil || w.plan.Phase != res.Plan.Phase || commitOf(w.plan) != commitOf(res.Plan) {
		w.log.Info("plan", "phase", res.Plan.Phase, "commit", commitOf(res.Plan), "error", res.Plan.Error)
	}

	w.plan, w.rollout, w.err = res.Plan, status(st, res.Plan), ""

	return true
}

// act approves enrolling machines and syncs, if the bundle is lent and the plan has
// something to do. It reports whether a sync got somewhere, so the plan is refreshed at
// once.
func (w *watcher) act(ctx context.Context, res *plan.Result) bool {
	bundle, docs, until, lends, ok := w.vault.getAll()
	if !ok || res.Inventory == nil || res.Plan.Phase != state.PhaseWaitingForSync {
		return false
	}

	configs, err := rollout.Render(res, bundle, docs)
	if err != nil {
		w.log.Error("render with the lent bundle failed", "err", err)

		return false
	}

	w.enrol(res, configs, until)

	// Each commit is synced once per lend, which adopts machines that are installed
	// already; after that only when there is something to apply, or a machine has
	// fetched its config. A failed rollout waits for a new commit or a new unlock.
	key := fmt.Sprintf("%s@%d", res.Plan.Hash, lends)
	if w.held == key || (w.tried == key && !w.wantSync(res)) {
		return false
	}

	unlock, err := w.planner.State.Lock()
	if err != nil {
		w.log.Info("sync skipped", "err", err)

		return false
	}
	defer unlock()

	w.syncing.Store(true)
	defer w.syncing.Store(false)

	w.tried = key

	targets := w.targets
	if targets == nil {
		targets = w.opts.syncTargets
	}

	runner, cleanup, err := targets(ctx, bundle, res.Inventory)
	if err != nil {
		w.log.Error("sync failed to reach the cluster", "err", err)
		w.held = key

		return false
	}
	defer cleanup()

	runner.Planner, runner.Log = w.planner, w.log
	runner.Rerender = func(name, kube string) ([]byte, error) { return rollout.RenderMachine(res, bundle, docs, name, kube) }

	w.log.Info("sync started", "commit", res.Plan.Hash)

	ro, err := runner.Run(ctx, res, configs)
	if err != nil {
		w.held = key
		w.log.Error("sync failed", "commit", res.Plan.Hash, "err", err)
	} else {
		w.log.Info("sync done", "commit", res.Plan.Hash, "done", ro.Done)
	}

	w.mu.Lock()
	w.rollout = ro
	w.mu.Unlock()

	// A sync that only skipped machines (they have their config, but are still
	// installing) changed nothing: the next one waits for the interval, or this spins.
	return err != nil || len(ro.Done) > 0
}

// wantSync: something to apply or remove, or a machine that has fetched its config and
// may be installed by now. Machines that are only waiting to enrol aren't worth a round
// of dry-runs every interval.
func (w *watcher) wantSync(res *plan.Result) bool {
	for _, m := range res.Plan.Machines {
		switch m.Action {
		case plan.ActionApply, plan.ActionRemove, plan.ActionUpgrade:
			return true
		case plan.ActionInstall:
			im, _ := res.Inventory.Machine(m.Name)
			if cur, ok := w.storeGet(im.UUID); ok && cur.State == StateEnrolled && m.Address != "" {
				return true
			}
		}
	}

	return false
}

// enrol approves each machine git lists but Thyra hasn't installed, with its real
// config, until the lend ends. A machine that enrolled before and asks again is left
// for a human: that is a reinstall, or someone else with its uuid.
func (w *watcher) enrol(res *plan.Result, configs map[string][]byte, until time.Time) {
	if w.store == nil {
		return
	}

	for _, m := range res.Plan.Machines {
		if m.Action != plan.ActionInstall {
			continue
		}

		im, _ := res.Inventory.Machine(m.Name)
		if im.TokenSHA256 == "" || len(configs[m.Name]) == 0 {
			continue
		}

		if cur, seen := w.store.Get(im.UUID); seen && (cur.State != StatePending || cur.Reenrol) {
			continue
		}

		if _, err := w.store.Approve(im.UUID, slices.Clone(configs[m.Name]), im.TokenSHA256, time.Until(until)); err != nil {
			w.log.Error("approve from git failed", "machine", m.Name, "err", err)

			continue
		}

		w.mu.Lock()
		if w.approved == nil {
			w.approved = map[string]bool{}
		}
		w.approved[im.UUID] = true
		w.mu.Unlock()

		w.log.Info("approved from git", "machine", m.Name, "uuid", im.UUID, "until", until)
	}
}

// revokeApprovals drops the configs approved from git that no machine has fetched.
func (w *watcher) revokeApprovals() {
	w.mu.Lock()
	uuids := w.approved
	w.approved = nil
	w.mu.Unlock()

	for uuid := range uuids {
		if cur, ok := w.storeGet(uuid); ok && cur.State == StateApproved {
			_, _ = w.store.Revoke(uuid)
		}
	}
}

func (w *watcher) storeGet(uuid string) (Machine, bool) {
	if w.store == nil {
		return Machine{}, false
	}

	return w.store.Get(uuid)
}

// snapshot is the latest plan and rollout. During a sync the rollout comes from the
// state folder, where the sync records each step.
func (w *watcher) snapshot() (*plan.Plan, *state.Rollout, string) {
	w.mu.RLock()
	p, r, e := w.plan, w.rollout, w.err
	w.mu.RUnlock()

	if w.syncing.Load() {
		if st, err := w.planner.State.Load(); err == nil && st.Rollout != nil {
			r = st.Rollout
		}
	}

	return p, r, e
}

func commitOf(p *plan.Plan) string {
	if p == nil || p.Commit == nil {
		return ""
	}

	return p.Commit.Hash
}
