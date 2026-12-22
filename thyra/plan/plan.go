// Package plan works out what a verified commit would change, without any real secret.
//
// It renders every machine with the state folder's plan bundle, a throwaway secrets
// bundle, and compares the result with the render stored at the last sync. The diff
// shows every change to documents and settings. Whether a machine's live config differs
// is for the Talos API's dry-run to say, with admin access, at sync.
package plan

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/pmezard/go-difflib/difflib"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"

	"github.com/vehagn/thyra/thyra/gates"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/source"
	"github.com/vehagn/thyra/thyra/state"
)

// Actions a plan can have for a machine.
const (
	ActionNone    = "none"
	ActionInstall = "install" // listed, never applied: served at enrolment
	ActionApply   = "apply"   // config changed
	ActionUpgrade = "upgrade" // schematic or installer changed: reinstall at the same Talos version
	ActionRemove  = "remove"  // no longer listed
)

// DefaultPath is the folder in the repository Thyra reads when none is given.
const DefaultPath = "machineconfig"

// Plan is what a commit would change.
type Plan struct {
	// Commit is the branch head, refused or not. Its fields are repeated flat below for
	// JSON readers.
	Commit    *source.Commit `json:"-"`
	Hash      string         `json:"commit,omitempty"`
	Subject   string         `json:"subject,omitempty"`
	Author    string         `json:"author,omitempty"`
	Committed time.Time      `json:"committed,omitzero"`
	Applied   string         `json:"applied,omitempty"`
	// Phase is state.PhaseIdle, PhaseWaitingForSync, PhasePaused or PhaseRefused.
	Phase    string             `json:"state"`
	Machines []Machine          `json:"machines,omitempty"`
	Gates    []state.GateResult `json:"gates,omitempty"`
	Error    string             `json:"error,omitempty"`
	// Rewritten is why the head doesn't follow the commit that was applied last, for a Planner
	// that goes on all the same.
	Rewritten string    `json:"rewritten,omitempty"`
	At        time.Time `json:"at"`
}

// Machine is one machine's part of the plan.
type Machine struct {
	Name    string   `json:"name"`
	Role    string   `json:"role"`
	Address string   `json:"address,omitempty"`
	Action  string   `json:"action"`
	Reasons []string `json:"reasons,omitempty"`
	// Diff is a unified diff of the redacted render against the last applied one.
	Diff string `json:"diff,omitempty"`
	// Installer is the installer it installs and upgrades from: its schematic's.
	Installer string `json:"installer,omitempty"`
	// Extensions are the official extensions its schematic holds: the Cluster's and
	// its own.
	Extensions []string `json:"extensions,omitempty"`
	// Live is what the machine itself answered. Nil: it wasn't asked, and the rest goes by the
	// state folder's record of the last sync.
	Live *Live `json:"live,omitempty"`

	render []byte
	state  state.Machine
	// recorded are the extensions that the record says it has; nil if it doesn't.
	recorded []string
}

// Live is what a machine says of itself.
type Live struct {
	// Silent is why it doesn't answer, and Other that another machine has its address.
	Silent string `json:"silent,omitempty"`
	Other  bool   `json:"other,omitempty"`
	// Talos and Kubernetes are the versions it runs.
	Talos      string `json:"talos,omitempty"`
	Kubernetes string `json:"kubernetes,omitempty"`
	// Problem is why it can't be compared to git, although it answers.
	Problem string `json:"problem,omitempty"`
}

// Known are the extensions a machine has, by their full names where the record or git knows
// those: the machine only has the last part (i915, not siderolabs/i915).
func (m *Machine) Known(running []string) []string {
	out := []string{}

	for _, e := range running {
		for _, full := range slices.Concat(m.Extensions, m.recorded) {
			if full[strings.LastIndex(full, "/")+1:] == e {
				out = append(out, full)

				break
			}
		}
	}

	return out
}

// Changes reports whether any machine has something to do.
func (p *Plan) Changes() bool {
	return slices.ContainsFunc(p.Machines, func(m Machine) bool { return m.Action != ActionNone })
}

// Planner makes plans from a source and a state folder.
type Planner struct {
	Source *source.Source
	State  state.Dir
	// Path is the folder in the repository with cluster.yaml (DefaultPath if empty).
	Path string
	// Rewritten plans a head that doesn't follow the last applied commit as well: an amended
	// commit, say. Otherwise that head is refused.
	Rewritten bool
	// Checker, if set, gives what evaluates the rollout gates for the plan, and how to let
	// go of it. It is given the inventory so it can find the control planes.
	Checker func(*render.Inventory) (*gates.Checker, func(), error)
}

// Result is a plan together with what a sync needs to carry it out.
type Result struct {
	Plan      *Plan
	Inventory *render.Inventory
	Rollout   *gates.Rollout
	// Dir is the commit's folder, extracted. Remove it with Cleanup.
	Dir  string
	Vars map[string]string
}

// Cleanup removes the extracted folder.
func (r *Result) Cleanup() {
	if r != nil && r.Dir != "" {
		os.RemoveAll(filepath.Dir(r.Dir))
	}
}

// SetPhase is called when the machines' actions are settled.
func (r *Result) SetPhase() {
	switch {
	case !r.Plan.Changes():
		r.Plan.Phase = state.PhaseIdle
	case r.Rollout.Paused:
		r.Plan.Phase = state.PhasePaused
	default:
		r.Plan.Phase = state.PhaseWaitingForSync
	}
}

// Make fetches the branch and plans its head. A refused head is a plan in
// phase refused, not an error; errors are for what couldn't be checked at all.
func (p *Planner) Make(ctx context.Context) (*Result, error) {
	st, err := p.State.Load()
	if err != nil {
		return nil, err
	}

	plan := &Plan{At: time.Now().UTC()}
	if st.Applied != nil {
		plan.Applied = st.Applied.Commit
	}

	head, err := p.Source.Head(ctx, plan.Applied)
	if head != nil {
		plan.Commit, plan.Hash, plan.Subject, plan.Author, plan.Committed =
			head, head.Hash, head.Subject, head.Author, head.Committed
	}

	if errors.Is(err, source.ErrRefused) && p.Rewritten {
		plan.Rewritten, err = strings.TrimPrefix(err.Error(), source.ErrRefused.Error()+": "), nil
	}

	if errors.Is(err, source.ErrRefused) {
		plan.Phase, plan.Error = state.PhaseRefused, err.Error()

		return &Result{Plan: plan}, nil
	}

	if err != nil {
		return nil, err
	}

	tmp, err := os.MkdirTemp("", "thyra-plan-")
	if err != nil {
		return nil, err
	}

	res := &Result{Plan: plan, Dir: filepath.Join(tmp, "tree")}

	if err := p.plan(ctx, res, st); err != nil {
		res.Cleanup()

		return nil, err
	}

	return res, nil
}

func (p *Planner) plan(ctx context.Context, res *Result, st *state.State) error {
	plan := res.Plan

	if err := p.Source.Extract(plan.Commit, p.path(), res.Dir); err != nil {
		return err
	}

	inv, err := render.LoadInventory(res.Dir)
	if err != nil {
		return err
	}

	rollout, err := gates.Load(res.Dir)
	if err != nil {
		return err
	}

	vars, err := inv.Vars()
	if err != nil {
		return err
	}

	res.Inventory, res.Rollout, res.Vars = inv, rollout, vars

	bundle, err := p.State.PlanSecrets(func() (*secrets.Bundle, error) { return render.ThrowawaySecrets(vars["TALOS_VERSION"]) })
	if err != nil {
		return err
	}

	r := &render.Renderer{Dir: res.Dir, TalosVersion: vars["TALOS_VERSION"], Secrets: bundle, Vars: vars}

	for _, m := range inv.Machines {
		pm, err := p.machine(r, inv, m, st, vars)
		if err != nil {
			return fmt.Errorf("%s: %w", m.Name, err)
		}

		plan.Machines = append(plan.Machines, pm)
	}

	for name, old := range st.Machines {
		if _, ok := inv.Machine(name); !ok {
			plan.Machines = append(plan.Machines, Machine{Name: name, Role: old.Role, Action: ActionRemove,
				Reasons: []string{"no longer among the machines"}})
		}
	}

	slices.SortFunc(plan.Machines, func(a, b Machine) int { return strings.Compare(a.Name, b.Name) })

	res.SetPhase()

	if p.Checker != nil {
		checker, done, err := p.Checker(inv)
		if err != nil {
			return err
		}
		defer done()

		plan.Gates = checker.Check(ctx, rollout.Gates)
	}

	return nil
}

func (p *Planner) machine(r *render.Renderer, inv *render.Inventory, m render.Machine, st *state.State, vars map[string]string) (Machine, error) {
	out, err := r.Machine(inv.Cluster, m)
	if err != nil {
		return Machine{}, err
	}

	vars = render.MachineVars(vars, m)
	own := inv.Spec.Talos.SchematicWith(m.Extensions)

	pm := Machine{
		Name:       m.Name,
		Role:       m.Role,
		Address:    m.Address,
		Action:     ActionNone,
		Installer:  render.InstallerImage(vars),
		Extensions: own.Customization.SystemExtensions.OfficialExtensions,
		render:     out.Config,
		state: state.Machine{
			Role:              m.Role,
			UUID:              m.UUID,
			TalosVersion:      vars["TALOS_VERSION"],
			KubernetesVersion: inv.Cluster.EffectiveKubernetesVersion(),
			SchematicID:       vars["SCHEMATIC_ID"],
			Extensions:        own.Customization.SystemExtensions.OfficialExtensions,
			Installer:         render.InstallerImage(vars),
			ConfigSHA256:      hash(out.Config),
		},
	}

	old, known := st.Machines[m.Name]
	if !known {
		pm.Action, pm.Reasons = ActionInstall, []string{"not installed yet"}

		return pm, nil
	}

	pm.recorded = old.Extensions

	// Versions are tuppr's to move (TalosUpgrade, KubernetesUpgrade): in cluster.yaml they
	// are what new machines install, and the running ones keep theirs. A new schematic or
	// another installer repository (TALOS_INSTALLER: one of your own, e.g. signed for
	// Secure Boot) is Thyra's: a reinstall at the same Talos version, which tuppr can't do.
	switch {
	case old.SchematicID != pm.state.SchematicID:
		pm.Action = ActionUpgrade
		pm.Reasons = append(pm.Reasons, fmt.Sprintf("schematic %s → %s%s: reinstall at the same Talos version",
			short(old.SchematicID), short(pm.state.SchematicID), inBrackets(ExtensionChange(old.Extensions, pm.state.Extensions))))
	case old.Installer != "" && render.ImageRepository(old.Installer) != render.ImageRepository(pm.state.Installer):
		pm.Action = ActionUpgrade
		pm.Reasons = append(pm.Reasons, fmt.Sprintf("installer %s → %s: reinstall at the same Talos version",
			render.ImageRepository(old.Installer), render.ImageRepository(pm.state.Installer)))
	}

	if old.TalosVersion != pm.state.TalosVersion {
		pm.Reasons = append(pm.Reasons, fmt.Sprintf("Talos %s → %s: new machines install it; a TalosUpgrade (tuppr) moves running ones",
			old.TalosVersion, pm.state.TalosVersion))
	}

	if old.KubernetesVersion != "" && old.KubernetesVersion != pm.state.KubernetesVersion {
		pm.Reasons = append(pm.Reasons, fmt.Sprintf("Kubernetes %s → %s: new machines get it; a KubernetesUpgrade (tuppr) moves running ones, and Thyra keeps their version",
			old.KubernetesVersion, pm.state.KubernetesVersion))
	}

	if old.UUID != m.UUID {
		pm.Reasons = append(pm.Reasons, "uuid changed: this is another machine now")
	}

	if old.ConfigSHA256 != pm.state.ConfigSHA256 {
		if pm.Action == ActionNone {
			pm.Action = ActionApply
		}

		prev, err := p.State.Render(m.Name)
		if err != nil {
			return Machine{}, err
		}

		pm.Diff = Diff(m.Name+" (applied)", m.Name+" (planned)", string(prev), string(out.Config))
		pm.Reasons = append(pm.Reasons, "config changed")
	}

	return pm, nil
}

// Outcome is what a sync learnt that the plan couldn't know.
type Outcome struct {
	// Skip are machines that were not installed yet: they stay unrecorded, and keep
	// planning as install until a sync finds them.
	Skip map[string]bool
	// Keep are machines the sync wasn't for: they keep the record they have, if any, and so
	// what the plan has for them.
	Keep map[string]bool
}

// Record stores a plan as applied: every machine's redacted render, and the commit unless a
// machine that was kept is behind it. A sync calls it once the rollout is done.
func (p *Planner) Record(res *Result, out Outcome) error {
	st, err := p.State.Load()
	if err != nil {
		return err
	}

	before, behind := st.Machines, false
	st.Machines = map[string]state.Machine{}

	for _, m := range res.Plan.Machines {
		switch {
		case out.Keep[m.Name]:
			if old, known := before[m.Name]; known {
				st.Machines[m.Name] = old
			}

			behind = behind || m.Action != ActionNone

			continue
		case m.Action == ActionRemove:
			if err := p.State.SaveRender(m.Name, nil); err != nil {
				return err
			}

			continue
		case out.Skip[m.Name]:
			continue
		}

		if err := p.State.SaveRender(m.Name, m.render); err != nil {
			return err
		}

		st.Machines[m.Name] = m.state
	}

	if !behind {
		st.Applied = &state.Applied{Commit: res.Plan.Commit.Hash, At: time.Now().UTC()}
	}

	return p.State.Save(st)
}

// path is the folder Thyra reads in the repository.
func (p *Planner) path() string {
	if p.Path == "" {
		return DefaultPath
	}

	return p.Path
}

// Diff is a unified diff of two configs.
func Diff(from, to, a, b string) string {
	text, _ := difflib.GetUnifiedDiffString(difflib.UnifiedDiff{
		A:        difflib.SplitLines(a),
		B:        difflib.SplitLines(b),
		FromFile: from,
		ToFile:   to,
		Context:  3,
	})

	return text
}

func hash(b []byte) string {
	sum := sha256.Sum256(b)

	return hex.EncodeToString(sum[:])
}

func short(s string) string {
	if len(s) > 12 {
		return s[:12]
	}

	return s
}

// ExtensionChange says which extensions a new schematic adds and drops, when the old
// one's are known: "+siderolabs/i915 -siderolabs/zfs".
func ExtensionChange(old, now []string) string {
	if old == nil {
		return ""
	}

	var out []string

	for _, e := range now {
		if !slices.Contains(old, e) {
			out = append(out, "+"+e)
		}
	}

	for _, e := range old {
		if !slices.Contains(now, e) {
			out = append(out, "-"+e)
		}
	}

	if len(out) == 0 {
		return ""
	}

	return strings.Join(out, " ")
}

func inBrackets(s string) string {
	if s == "" {
		return ""
	}

	return " (" + s + ")"
}
