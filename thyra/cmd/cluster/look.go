package cluster

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"

	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/cmd/registry"
	"github.com/vehagn/thyra/thyra/gates"
	"github.com/vehagn/thyra/thyra/git"
	"github.com/vehagn/thyra/thyra/internal/clusterdir"
	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/state"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// Look is the head of the branch, beside what the cluster says of itself.
type Look struct {
	// Planner made the plan, and Result has it, beside the inventory it is for.
	Planner *plan.Planner
	Result  *plan.Result
	// runner reaches the machines, which get configs. It is nil when we couldn't ask them, and
	// Result goes by the state folder alone.
	runner  *rollout.Runner
	configs map[string][]byte
	cleanup []func()
}

// Close lets go of what the look holds: the commit that it read, and its way to the machines.
func (l *Look) Close() {
	for _, f := range slices.Backward(l.cleanup) {
		f()
	}
}

// Look plans the head of the branch by what the machines run, and checks the gates. That takes
// the cluster's keys. Without them the plan goes by the state folder, and the gates fail.
func (c *Checkout) Look(ctx context.Context) (*Look, error) {
	l, err := c.LookAway(ctx)
	if err != nil {
		return nil, err
	}

	if !c.Workspace.Has(workspace.SecretsBundle) {
		l.Result.Plan.Gates = (&gates.Checker{}).Check(ctx, l.Result.Rollout.Gates)

		return l, nil
	}

	bundle, err := c.Bundle()
	if err != nil {
		return nil, err
	}

	docs, err := registry.LoginDocuments(c.Workspace)
	if err != nil {
		return nil, err
	}

	if err := l.ask(ctx, c, bundle, func(name, kube string) ([]byte, error) {
		return rollout.RenderMachine(l.Result, bundle, docs, name, kube)
	}); err != nil {
		l.Close()

		return nil, err
	}

	return l, nil
}

// LookAway plans by the state folder, without a word to the machines.
func (c *Checkout) LookAway(ctx context.Context) (*Look, error) {
	planner, err := c.Planner()
	if err != nil {
		return nil, err
	}

	res, err := planner.Make(ctx)
	if err != nil {
		return nil, err
	}

	return &Look{Planner: planner, Result: res, cleanup: []func(){res.Cleanup}}, nil
}

func (l *Look) ask(ctx context.Context, c *Checkout, bundle *secrets.Bundle, render func(name, kube string) ([]byte, error)) error {
	l.configs = map[string][]byte{}

	for _, m := range l.Result.Inventory.Machines {
		config, err := render(m.Name, "")
		if err != nil {
			return err
		}

		l.configs[m.Name] = config
	}

	runner, done, err := c.Runner(ctx, bundle, l.Result.Inventory)
	if err != nil {
		return err
	}

	runner.Planner, runner.Rerender = l.Planner, render
	l.runner, l.cleanup = runner, append(l.cleanup, done)

	if checker, ok := runner.Gates.(*gates.Checker); ok {
		checker.All = true
	}

	var wg sync.WaitGroup

	wg.Go(func() { runner.Inspect(ctx, l.Result, l.configs) })
	wg.Go(func() { l.Result.Plan.Gates = runner.Gates.Check(ctx, l.Result.Rollout.Gates) })
	wg.Wait()

	return ctx.Err()
}

// warnings are what the plan itself doesn't show: what git has and the head of the branch
// doesn't, and a history that was rewritten.
func (c *Checkout) warnings(p *plan.Plan) {
	g := git.Repo{Dir: c.Workspace.Root}

	if now := g.Branch(); now != "" && now != c.Workspace.Branch() {
		ui.Warn("You're on the branch %s, but we use what's on %s", now, c.Workspace.Branch())
	}

	if files := g.Uncommitted(c.Workspace.Path(), clusterdir.ClusterFile(c.Workspace)); len(files) > 0 {
		ui.Warn("%s %s uncommitted changes, which we don't include", ui.List(files, "files"), ui.Plural(len(files), "has", "have"))
	}

	warnUnread(c.Workspace)

	if p.Rewritten != "" {
		ui.Warn("%s", ui.Capitalise(p.Rewritten))
	}

	var behind []string

	for _, m := range p.Machines {
		if slices.ContainsFunc(m.Reasons, func(r string) bool { return strings.HasSuffix(r, rollout.UpToTuppr) }) {
			behind = append(behind, m.Name)
		}
	}

	if len(behind) > 0 {
		ui.Info("%s %s another version of Kubernetes than the one in cluster.yaml, which thyra sync doesn't change", ui.List(behind, "machines"), ui.Plural(len(behind), "is running", "are running"))
		ui.Hint("You can upgrade with tuppr, or with talosctl if you don't use it. Take a look at https://github.com/vehagn/thyra/blob/main/docs/changes.md#kubernetes")
	}
}

// warnUnread names the files that no machine gets.
func warnUnread(w *workspace.Workspace) {
	if files, _ := render.Unread(w.ClusterDir()); len(files) > 0 {
		ui.Warn("No machine gets what's in %s, since we only read files that end in .yaml, and not the ones in subfolders", ui.List(files, "files"))
	}
}

// What a sync does to a machine, in words.
var actionWords = map[string]string{
	plan.ActionNone: "nothing", plan.ActionInstall: "install", plan.ActionApply: "new config",
	plan.ActionReinstall: "reinstall", plan.ActionUpgrade: "upgrade", plan.ActionRemove: "forget",
}

// syncWords says what a sync would do to a machine, and what to know about that.
func syncWords(m plan.Machine) (ui.Cell, string) {
	does := ui.Cell{Text: actionWords[m.Action], Style: actionStyle(m.Action)}
	// The action says that already, or installs Talos, which always comes with one.
	why := slices.DeleteFunc(slices.Clone(m.Reasons), func(r string) bool { return r == rollout.NewConfig })

	if m.Live != nil {
		switch {
		case m.Live.Silent != "" && m.Action == plan.ActionInstall:
			why = []string{m.Reasons[0] + ". To install it, run " + ui.Code("thyra node add "+m.Name)}
		case m.Live.Silent != "":
			why = append(why, "doesn't answer: "+m.Live.Silent)
		case m.Live.Problem != "":
			why = append(why, m.Live.Problem)
		}

		if m.Action != plan.ActionInstall && m.Live.Silent+m.Live.Problem != "" {
			does = ui.Cell{Text: does.Text + "?", Style: ui.Yellow}
		}
	}

	for i := range why {
		if i > 0 {
			why[i] = ui.Capitalise(why[i])
		}
	}

	return does, strings.Join(why, ". ")
}

// writeChanges writes a line per machine: what a sync would do to it.
func writeChanges(w io.Writer, t *ui.Terminal, machines []plan.Machine) {
	rows := [][]ui.Cell{{{Text: "MACHINE", Style: ui.Dim}, {Text: "ROLE", Style: ui.Dim}, {Text: "SYNC", Style: ui.Dim}, {Text: "", Style: ui.Dim}}}

	for _, m := range machines {
		does, why := syncWords(m)
		rows = append(rows, []ui.Cell{{Text: m.Name, Style: ui.Bold}, {Text: cli.RoleWords(m.Role), Style: ""}, does, {Text: why, Style: ""}})
	}

	ui.Table(w, t, rows)
}

// phaseWords sums up a plan in a line.
func phaseWords(p *plan.Plan) string {
	silent := slices.ContainsFunc(p.Machines, func(m plan.Machine) bool { return m.Live != nil && m.Live.Silent+m.Live.Problem != "" })

	switch {
	case p.Phase == state.PhasePaused:
		return "There are changes, but thyra sync won't apply them as long as rollout.yaml has paused: true"
	case p.Phase == state.PhaseWaitingForSync && !touched(p.Machines):
		return "All the installed machines are in sync"
	case p.Phase == state.PhaseWaitingForSync:
		return "To apply this, run thyra sync"
	case silent:
		return "All the machines that answer are in sync"
	case len(p.Machines) == 0:
		return "There are no machines yet. You can set up the first ones with thyra bootstrap"
	default:
		return "Everything is in sync"
	}
}

// touched reports whether a sync changes any of the machines, and not just what we know of them.
func touched(machines []plan.Machine) bool {
	return slices.ContainsFunc(machines, func(m plan.Machine) bool { return m.Action == plan.ActionApply || m.Installs() })
}

// needSecrets is the error of a command that can't do without the cluster's keys.
func needSecrets(w *workspace.Workspace) error {
	if w.Has(workspace.SecretsBundle) {
		return nil
	}

	return fmt.Errorf("the cluster's keys aren't here, since there's no %s. Git ignores them, so you have to copy .thyra/ from the computer that you set the cluster up on, or restore it from a backup with thyra restore",
		w.Rel(w.File(workspace.SecretsBundle)))
}
