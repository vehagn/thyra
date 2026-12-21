package main

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"

	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/state"
)

// watcher keeps the latest plan for thyra serve, refreshing it on an interval. While serve
// holds the secrets bundle, it also acts on the plan: it approves machines listed
// in git that are waiting to enrol, and syncs, which adopts them once they have
// installed. It runs only as long as thyra serve or thyra bootstrap does, on this machine.
type watcher struct {
	planner  *plan.Planner
	interval time.Duration
	log      *slog.Logger
	// opts reaches the cluster for syncs; secrets and store may be nil, and then the
	// watcher only plans.
	opts    *gitOptions
	secrets *heldSecrets
	store   *Store
	// targets reaches the cluster for a sync; tests replace it. Default opts.syncTargets.
	targets func(context.Context, *secrets.Bundle, *render.Inventory) (*rollout.Runner, func(), error)

	pokeCh  chan struct{}
	syncing atomic.Bool
	// failed is the commit whose rollout failed: it isn't retried until a new commit, or
	// thyra serve starts again.
	failed string
	// tried is the commit last synced.
	tried string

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

	if w.act(ctx, res) {
		w.poke()
	}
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

// act approves enrolling machines and syncs, if the bundle is held and the plan has
// something to do. It reports whether a sync got somewhere, so the plan is refreshed at
// once.
func (w *watcher) act(ctx context.Context, res *plan.Result) bool {
	bundle, docs, until, ok := w.secrets.get()
	if !ok || res.Inventory == nil || res.Plan.Phase != state.PhaseWaitingForSync {
		return false
	}

	configs, err := rollout.Render(res, bundle, docs)
	if err != nil {
		w.log.Error("render with the secrets failed", "err", err)

		return false
	}

	w.enrol(res, configs, until)

	// Each commit is synced once per run of serve, which adopts machines that are
	// installed already; after that only when there is something to apply, or a machine
	// has fetched its config. A failed rollout waits for a new commit.
	commit := res.Plan.Hash
	if w.failed == commit || (w.tried == commit && !w.wantSync(res)) {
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

	w.tried = commit

	targets := w.targets
	if targets == nil {
		targets = w.opts.syncTargets
	}

	runner, cleanup, err := targets(ctx, bundle, res.Inventory)
	if err != nil {
		w.log.Error("sync failed to reach the cluster", "err", err)
		w.failed = commit

		return false
	}
	defer cleanup()

	runner.Planner, runner.Log = w.planner, w.log
	runner.Rerender = func(name, kube string) ([]byte, error) { return rollout.RenderMachine(res, bundle, docs, name, kube) }

	w.log.Info("sync started", "commit", res.Plan.Hash)

	ro, err := runner.Run(ctx, res, configs)
	if err != nil {
		w.failed = commit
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
// config, until serve drops the secrets. A machine that enrolled before and asks again is left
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

		w.log.Info("approved from git", "machine", m.Name, "uuid", im.UUID, "until", until)
	}
}

func (w *watcher) storeGet(uuid string) (Machine, bool) {
	if w.store == nil {
		return Machine{}, false
	}

	return w.store.Get(uuid)
}

func commitOf(p *plan.Plan) string {
	if p == nil || p.Commit == nil {
		return ""
	}

	return p.Commit.Hash
}
