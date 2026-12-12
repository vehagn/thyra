// Package plan works out what a verified commit would change, without any real secret.
//
// It renders every machine with the state folder's plan bundle, a throwaway secrets
// bundle, and compares the result with the render stored at the last sync. The diff
// shows every change to documents and settings. Whether a machine's live config differs
// is for the Talos API's dry-run to say, with admin access, at sync.
package plan

import (
	"bufio"
	"bytes"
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
	ActionUpgrade = "upgrade" // Talos version or schematic changed (and maybe the config)
	ActionRemove  = "remove"  // no longer listed
)

// TalosDir is the folder in the repository that Thyra reads.
const TalosDir = "talos"

// Plan is what a commit would change.
type Plan struct {
	// Commit is the branch head, verified or not. Its fields are repeated flat below for
	// JSON readers.
	Commit    *source.Commit `json:"-"`
	Hash      string         `json:"commit,omitempty"`
	Subject   string         `json:"subject,omitempty"`
	Author    string         `json:"author,omitempty"`
	Signer    string         `json:"signer,omitempty"`
	Committed time.Time      `json:"committed,omitzero"`
	Applied   string         `json:"applied,omitempty"`
	// Phase is state.PhaseIdle, PhaseWaitingForSync, PhasePaused or PhaseRefused.
	Phase    string             `json:"state"`
	Machines []Machine          `json:"machines,omitempty"`
	Gates    []state.GateResult `json:"gates,omitempty"`
	Error    string             `json:"error,omitempty"`
	At       time.Time          `json:"at"`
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

	render []byte
	state  state.Machine
}

// Changes reports whether any machine has something to do.
func (p *Plan) Changes() bool {
	return slices.ContainsFunc(p.Machines, func(m Machine) bool { return m.Action != ActionNone })
}

// Planner makes plans from a source and a state folder.
type Planner struct {
	Source *source.Source
	State  state.Dir
	// Checker, if set, evaluates the rollout gates for the plan. It is given the
	// inventory so it can find the control planes.
	Checker func(*render.Inventory) *gates.Checker
}

// Result is a plan together with what a sync needs to carry it out.
type Result struct {
	Plan      *Plan
	Inventory *render.Inventory
	Rollout   *gates.Rollout
	// TalosDir is the commit's talos/ folder, extracted. Remove it with Cleanup.
	TalosDir string
	Vars     map[string]string
}

// Cleanup removes the extracted folder.
func (r *Result) Cleanup() {
	if r != nil && r.TalosDir != "" {
		os.RemoveAll(filepath.Dir(r.TalosDir))
	}
}

// Make fetches the branch, verifies its head and plans it. A refused head is a plan in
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
		plan.Commit, plan.Hash, plan.Subject, plan.Author, plan.Signer, plan.Committed =
			head, head.Hash, head.Subject, head.Author, head.Signer, head.Committed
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

	res := &Result{Plan: plan, TalosDir: filepath.Join(tmp, TalosDir)}

	if err := p.plan(ctx, res, st); err != nil {
		res.Cleanup()

		return nil, err
	}

	return res, nil
}

func (p *Planner) plan(ctx context.Context, res *Result, st *state.State) error {
	plan := res.Plan

	if err := p.Source.Extract(plan.Commit, TalosDir, res.TalosDir); err != nil {
		return err
	}

	inv, err := render.LoadInventory(res.TalosDir)
	if err != nil {
		return err
	}

	rollout, err := gates.Load(res.TalosDir)
	if err != nil {
		return err
	}

	vars, err := ReadEnvFile(filepath.Join(res.TalosDir, "versions.env"))
	if err != nil {
		return err
	}

	res.Inventory, res.Rollout, res.Vars = inv, rollout, vars

	bundle, err := p.State.PlanSecrets(func() (*secrets.Bundle, error) { return render.ThrowawaySecrets(vars["TALOS_VERSION"]) })
	if err != nil {
		return err
	}

	r := &render.Renderer{TalosDir: res.TalosDir, TalosVersion: vars["TALOS_VERSION"], Secrets: bundle, Vars: vars}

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
				Reasons: []string{"no longer in machines.yaml"}})
		}
	}

	slices.SortFunc(plan.Machines, func(a, b Machine) int { return strings.Compare(a.Name, b.Name) })

	switch {
	case !plan.Changes():
		plan.Phase = state.PhaseIdle
	case rollout.Paused:
		plan.Phase = state.PhasePaused
	default:
		plan.Phase = state.PhaseWaitingForSync
	}

	if p.Checker != nil {
		plan.Gates = p.Checker(inv).Check(ctx, rollout.Gates)
	}

	return nil
}

func (p *Planner) machine(r *render.Renderer, inv *render.Inventory, m render.Machine, st *state.State, vars map[string]string) (Machine, error) {
	out, err := r.Machine(inv.Cluster, m)
	if err != nil {
		return Machine{}, err
	}

	pm := Machine{
		Name:    m.Name,
		Role:    m.Role,
		Address: m.Address,
		Action:  ActionNone,
		render:  out.Config,
		state: state.Machine{
			Role:         m.Role,
			UUID:         m.UUID,
			TalosVersion: vars["TALOS_VERSION"],
			SchematicID:  vars["SCHEMATIC_ID"],
			Installer:    render.InstallerImage(vars),
			ConfigSHA256: hash(out.Config),
		},
	}

	old, known := st.Machines[m.Name]
	if !known {
		pm.Action, pm.Reasons = ActionInstall, []string{"new machine: its config is served when it enrols"}

		return pm, nil
	}

	// An upgrade is a new Talos version, a new schematic, or another installer image
	// (TALOS_INSTALLER: an installer of your own, e.g. signed for Secure Boot).
	switch {
	case old.TalosVersion != pm.state.TalosVersion || old.SchematicID != pm.state.SchematicID:
		pm.Action = ActionUpgrade
		pm.Reasons = append(pm.Reasons, fmt.Sprintf("Talos %s (%s) → %s (%s)",
			old.TalosVersion, short(old.SchematicID), pm.state.TalosVersion, short(pm.state.SchematicID)))
	case old.Installer != "" && old.Installer != pm.state.Installer:
		pm.Action = ActionUpgrade
		pm.Reasons = append(pm.Reasons, fmt.Sprintf("installer %s → %s", old.Installer, pm.state.Installer))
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

		pm.Diff = diff(m.Name, prev, out.Config)
		pm.Reasons = append(pm.Reasons, "config changed")
	}

	return pm, nil
}

// Outcome is what a sync learnt that the plan couldn't know.
type Outcome struct {
	// Skip are machines that were not installed yet: they stay unrecorded, and keep
	// planning as install until a sync finds them.
	Skip map[string]bool
}

// Record stores a plan as applied: the commit and every machine's redacted render. A sync
// calls it once the rollout is done.
func (p *Planner) Record(res *Result, out Outcome) error {
	st, err := p.State.Load()
	if err != nil {
		return err
	}

	st.Applied = &state.Applied{Commit: res.Plan.Commit.Hash, At: time.Now().UTC()}
	st.Machines = map[string]state.Machine{}

	for _, m := range res.Plan.Machines {
		switch {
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

	return p.State.Save(st)
}

// ReadEnvFile reads KEY=VALUE lines, as talos/versions.env has them. Comments and blank
// lines are skipped; quotes around a value are removed.
func ReadEnvFile(path string) (map[string]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	vars := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(data))

	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		k, v, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("%s:%d: want KEY=VALUE", path, n)
		}

		vars[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
	}

	if vars["TALOS_VERSION"] == "" {
		return nil, fmt.Errorf("%s: no TALOS_VERSION", path)
	}

	return vars, sc.Err()
}

func diff(name string, a, b []byte) string {
	text, _ := difflib.GetUnifiedDiffString(difflib.UnifiedDiff{
		A:        difflib.SplitLines(string(a)),
		B:        difflib.SplitLines(string(b)),
		FromFile: name + " (applied)",
		ToFile:   name + " (planned)",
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
