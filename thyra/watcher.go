package main

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"

	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/state"
)

// watcher plans the head of the branch for thyra serve, on an interval. While serve
// holds the secrets bundle, it also acts on the plan: it approves machines listed
// in git that are waiting to enrol, and syncs, which adopts them once they have
// installed. A sync can wait on its gates for a long time, so it runs beside the planning:
// a machine committed meanwhile still gets its config. The watcher runs only as long as
// thyra serve or thyra bootstrap does, on this machine.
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

	// said is the phase and commit of the plan last logged.
	said string

	mu     sync.Mutex
	pokeCh chan struct{}
	// running is closed when the sync that runs is over; nil when none does.
	running chan struct{}
	// behind: the plan asked for a sync while another one ran, so it is planned again as
	// soon as that one is over.
	behind bool
	// failed is the commit whose rollout failed: it isn't retried until a new commit, or
	// thyra serve starts again.
	failed string
	// tried is the commit last synced.
	tried string
}

// run plans until ctx ends, and then waits for the sync that runs to stop: it saves how far
// it got.
func (w *watcher) run(ctx context.Context) {
	defer w.planner.Source.Close()
	defer w.wait()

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

// wait waits for the sync that runs, if one does.
func (w *watcher) wait() {
	w.mu.Lock()
	running := w.running
	w.mu.Unlock()

	if running != nil {
		<-running
	}
}

func (w *watcher) refresh(ctx context.Context) {
	res, err := w.planner.Make(ctx)
	if err != nil {
		w.log.Error("plan failed", "err", err)

		return
	}

	if now := res.Plan.Phase + " " + res.Plan.Hash; now != w.said {
		w.said = now
		w.log.Info("plan", "phase", res.Plan.Phase, "commit", res.Plan.Hash, "error", res.Plan.Error)
	}

	if !w.act(ctx, res) {
		res.Cleanup()
	}
}

// act approves enrolling machines and starts a sync, if the bundle is held and the plan
// has something to do. It reports whether a sync took res over: that one cleans it up.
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

	if !w.due(res) {
		return false
	}

	unlock, err := w.planner.State.Lock()
	if err != nil {
		w.log.Info("sync skipped", "err", err)

		return false
	}

	over := w.begin(res.Plan.Hash)

	go func() {
		again := w.sync(ctx, res, bundle, docs, configs)

		unlock()
		res.Cleanup()
		over(again)
	}()

	return true
}

// due reports whether to sync now. Each commit is synced once per run of serve, which
// adopts machines that are installed already; after that only when there is something to
// apply, or a machine has fetched its config. A failed rollout waits for a new commit, and
// a commit made while another one is synced for that sync to end.
func (w *watcher) due(res *plan.Result) bool {
	commit, want := res.Plan.Hash, w.wantSync(res)

	w.mu.Lock()
	defer w.mu.Unlock()

	switch {
	case w.failed == commit, w.tried == commit && !want:
		return false
	case w.running != nil:
		w.behind = w.tried != commit

		return false
	}

	return true
}

// begin marks a sync of commit as running. over ends it, and asks for a new plan if the
// sync got somewhere or another commit waits.
func (w *watcher) begin(commit string) (over func(again bool)) {
	running := make(chan struct{})

	w.mu.Lock()
	defer w.mu.Unlock()

	w.running, w.tried, w.behind = running, commit, false

	return func(again bool) {
		w.mu.Lock()
		again = again || w.behind
		w.running = nil
		w.mu.Unlock()

		if again {
			w.poke()
		}

		close(running)
	}
}

// sync carries out the plan, and reports whether it changed or adopted a machine.
func (w *watcher) sync(ctx context.Context, res *plan.Result, bundle *secrets.Bundle, docs []render.Document, configs map[string][]byte) bool {
	commit := res.Plan.Hash

	failed := func(msg string, err error) bool {
		w.mu.Lock()
		w.failed = commit
		w.mu.Unlock()

		w.log.Error(msg, "commit", commit, "err", err)

		return false
	}

	targets := w.targets
	if targets == nil {
		targets = w.opts.syncTargets
	}

	runner, cleanup, err := targets(ctx, bundle, res.Inventory)
	if err != nil {
		return failed("sync failed to reach the cluster", err)
	}
	defer cleanup()

	runner.Planner, runner.Log = w.planner, w.log
	runner.Rerender = func(name, kube string) ([]byte, error) { return rollout.RenderMachine(res, bundle, docs, name, kube) }

	w.log.Info("sync started", "commit", commit)

	ro, err := runner.Run(ctx, res, configs)
	if err != nil {
		return failed("sync failed", err)
	}

	w.log.Info("sync done", "commit", commit, "done", ro.Done)

	// A sync that only skipped machines (they have their config, but are still
	// installing) changed nothing: the next one waits for the interval, or this spins.
	return len(ro.Done) > 0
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
