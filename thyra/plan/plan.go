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
	"fmt"
	"os"
	"path"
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
	ActionNone      = "none"
	ActionInstall   = "install"   // listed, never applied: served at enrolment
	ActionApply     = "apply"     // config changed
	ActionReinstall = "reinstall" // schematic or installer changed: Talos again, at the version it has
	ActionUpgrade   = "upgrade"   // Talos version changed
	ActionRemove    = "remove"    // no longer listed
)

// DefaultPath is the folder in the repository Thyra reads when none is given.
const DefaultPath = "machineconfig"

// Plan is what a commit would change.
type Plan struct {
	// Commit is the branch head. Its fields are repeated flat below for JSON readers.
	Commit    *source.Commit `json:"-"`
	Hash      string         `json:"commit,omitempty"`
	Subject   string         `json:"subject,omitempty"`
	Author    string         `json:"author,omitempty"`
	Committed time.Time      `json:"committed,omitzero"`
	Applied   string         `json:"applied,omitempty"`
	// Phase is state.PhaseIdle, PhaseWaitingForSync or PhasePaused.
	Phase    string             `json:"state"`
	Machines []Machine          `json:"machines,omitempty"`
	Gates    []state.GateResult `json:"gates,omitempty"`
	// Rewritten is why the head doesn't follow the commit that was applied last, if it doesn't: an
	// amended commit, say.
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
	Arch string `json:"arch,omitempty"`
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
			if path.Base(full) == e {
				out = append(out, full)

				break
			}
		}
	}

	return out
}

// Installs reports whether the machine gets Talos installed over the one it has, which takes a
// restart.
func (m Machine) Installs() bool { return m.Action == ActionReinstall || m.Action == ActionUpgrade }

// Reinstall gives it a reason to install Talos again, which an upgrade does as well.
func (m *Machine) Reinstall(why string) {
	if m.Action != ActionUpgrade {
		m.Action = ActionReinstall
	}

	m.Reasons = append(m.Reasons, why)
}

// NewTalos is the reason for an upgrade.
func NewTalos(from, to string) string { return fmt.Sprintf("Talos %s → %s", from, to) }

// Changes reports whether any machine has something to do.
func (p *Plan) Changes() bool {
	return slices.ContainsFunc(p.Machines, func(m Machine) bool { return m.Action != ActionNone })
}

// Planner makes plans from a source and a state folder.
type Planner struct {
	Source *source.Source
	State  state.Dir
	// Path is the folder in the repository with the Talos documents (DefaultPath if empty).
	Path string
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

// Make plans the head of the branch.
func (p *Planner) Make(ctx context.Context) (*Result, error) {
	st, err := p.State.Load()
	if err != nil {
		return nil, err
	}

	plan := &Plan{At: time.Now().UTC()}
	if st.Applied != nil {
		plan.Applied = st.Applied.Commit
	}

	head, err := p.Source.Head(ctx)
	if err != nil {
		return nil, err
	}

	plan.Commit, plan.Hash, plan.Subject, plan.Author, plan.Committed =
		head, head.Hash, head.Subject, head.Author, head.Committed

	if plan.Rewritten, err = p.Source.Rewritten(ctx, head, plan.Applied); err != nil {
		return nil, err
	}

	tmp, err := os.MkdirTemp("", "thyra-plan-")
	if err != nil {
		return nil, err
	}

	// Called what it is in the repository, since errors name it.
	tree := path.Base(path.Clean(p.path()))
	if tree == "." {
		tree = "tree"
	}

	res := &Result{Plan: plan, Dir: filepath.Join(tmp, tree)}

	if err := p.plan(ctx, res, st); err != nil {
		res.Cleanup()

		return nil, err
	}

	return res, nil
}

func (p *Planner) plan(ctx context.Context, res *Result, st *state.State) error {
	plan := res.Plan

	if err := p.Source.Extract(ctx, plan.Commit, p.path(), res.Dir); err != nil {
		return err
	}

	left, err := p.Source.LeftOut(ctx, plan.Commit, p.path(), res.Dir)
	if err != nil {
		return err
	}

	if i := slices.IndexFunc(left, render.Reads); i >= 0 {
		return fmt.Errorf("%s is committed, but git leaves it out of what we read, so no machine would get it. "+
			"It's either a link, or marked as export-ignore in .gitattributes", path.Join(p.path(), left[i]))
	}

	// It's beside the folder, or in it in an older repository.
	if folder := path.Clean(p.path()); folder != "." {
		data, err := p.Source.File(ctx, plan.Commit, path.Join(path.Dir(folder), render.ClusterFile))
		if err != nil {
			return err
		}

		if data != nil {
			if err := os.WriteFile(filepath.Join(filepath.Dir(res.Dir), render.ClusterFile), data, 0o600); err != nil {
				return err
			}
		}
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

	bundle, err := p.State.PlanSecrets(func() (*secrets.Bundle, error) { return render.ThrowawaySecrets(vars[render.VarVersion]) })
	if err != nil {
		return err
	}

	r := &render.Renderer{Dir: res.Dir, TalosVersion: vars[render.VarVersion], Secrets: bundle, Vars: vars}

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
				Reasons: []string{"it's no longer in git"}})
		}
	}

	slices.SortFunc(plan.Machines, func(a, b Machine) int { return strings.Compare(a.Name, b.Name) })

	res.SetPhase()

	return nil
}

func (p *Planner) machine(r *render.Renderer, inv *render.Inventory, m render.Machine, st *state.State, vars map[string]string) (Machine, error) {
	out, err := r.Machine(inv.Cluster, m)
	if err != nil {
		return Machine{}, err
	}

	vars = render.MachineVars(vars, m)
	own := inv.Spec.OS.SchematicWith(m.Extensions)

	pm := Machine{
		Name:       m.Name,
		Role:       m.Role,
		Address:    m.Address,
		Arch:       m.Arch,
		Action:     ActionNone,
		Installer:  render.InstallerImage(vars),
		Extensions: own.Customization.SystemExtensions.OfficialExtensions,
		render:     out.Config,
		state: state.Machine{
			Role:              m.Role,
			UUID:              m.UUID,
			TalosVersion:      vars[render.VarVersion],
			KubernetesVersion: inv.Cluster.EffectiveKubernetesVersion(),
			SchematicID:       vars[render.VarSchematicID],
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

	if old.TalosVersion != pm.state.TalosVersion {
		pm.Action, pm.Reasons = ActionUpgrade, []string{NewTalos(old.TalosVersion, pm.state.TalosVersion)}
	}

	// A new schematic, or another installer repository (OS_INSTALLER: one of your own, e.g. signed
	// for Secure Boot).
	switch {
	case old.SchematicID != pm.state.SchematicID:
		pm.Reinstall(fmt.Sprintf("the extensions or kernel arguments have changed, schematic %s → %s%s",
			short(old.SchematicID), short(pm.state.SchematicID), inBrackets(ExtensionChange(old.Extensions, pm.state.Extensions))))
	case old.Installer != "" && render.ImageRepository(old.Installer) != render.ImageRepository(pm.state.Installer):
		pm.Reinstall(fmt.Sprintf("the installer has changed, %s → %s",
			render.ImageRepository(old.Installer), render.ImageRepository(pm.state.Installer)))
	}

	// Kubernetes is tuppr's to upgrade. In cluster.yaml it's the version that new machines install,
	// and those that run keep theirs.
	if old.KubernetesVersion != "" && old.KubernetesVersion != pm.state.KubernetesVersion {
		pm.Reasons = append(pm.Reasons, fmt.Sprintf("Kubernetes %s → %s, which only applies to new machines, since tuppr upgrades the others",
			old.KubernetesVersion, pm.state.KubernetesVersion))
	}

	if old.UUID != m.UUID {
		pm.Reasons = append(pm.Reasons, "the UUID has changed, so this is another machine")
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
