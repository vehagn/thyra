// Package state is what Thyra remembers between runs. All of it can be rebuilt from git
// and the cluster, so losing it costs a re-read, never a wrong apply: the next sync
// compares against the live configs instead.
//
// No secrets are kept. Configs are stored as rendered with the plan bundle, a throwaway
// secrets bundle made once per state folder, so they show what changed without holding a
// single real key.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"go.yaml.in/yaml/v4"
)

// Rollout states, as GET /v1/rollout and thyra status report them (the "state" field).
const (
	PhaseIdle           = "idle"             // the cluster matches the last applied commit
	PhaseWaitingForSync = "waiting_for_sync" // a verified commit has changes; a sync applies them
	PhaseRefused        = "refused"          // the branch head failed verification
	PhasePaused         = "paused"           // talos/rollout.yaml says paused: true
	PhaseRunning        = "running"
	PhaseBlocked        = "blocked" // waiting on a gate
	PhaseDone           = "done"
	PhaseFailed         = "failed"
)

// Steps of a rollout on one node.
const (
	StepGateBefore = "gate_before"
	StepDrain      = "drain"
	StepApply      = "apply"
	StepReboot     = "reboot"
	StepSettle     = "settle"
	StepGateAfter  = "gate_after"
)

// State is the whole of what is kept, in state.json.
type State struct {
	// Applied is the last commit a sync finished.
	Applied *Applied `json:"applied,omitempty"`
	// Machines are the machines as of Applied.
	Machines map[string]Machine `json:"machines,omitempty"`
	// Rollout is the sync in progress, or the last one.
	Rollout *Rollout `json:"rollout,omitempty"`
	// HandedOver is set once this folder's state has moved to another Thyra. Syncs from
	// here are refused after that: the other Thyra owns the cluster.
	HandedOver *HandedOver `json:"handedOver,omitempty"`
}

// HandedOver records a handover.
type HandedOver struct {
	To string    `json:"to"`
	At time.Time `json:"at"`
}

// Applied records a finished sync.
type Applied struct {
	Commit string    `json:"commit"`
	At     time.Time `json:"at"`
}

// Machine is one machine as last applied.
type Machine struct {
	Role string `json:"role"`
	UUID string `json:"uuid"`
	// TalosVersion is the cluster's version when this was recorded: what the machine
	// installed with, or was later moved to by tuppr.
	TalosVersion string `json:"talosVersion"`
	// KubernetesVersion is the Cluster's at the time. Empty in state written before Thyra
	// recorded it.
	KubernetesVersion string `json:"kubernetesVersion,omitempty"`
	SchematicID       string `json:"schematicId"`
	// Installer is the installer image the machine was installed or last upgraded with.
	// Empty in state written before Thyra recorded it.
	Installer string `json:"installer,omitempty"`
	// ConfigSHA256 is the hash of the plan-bundle render, kept in renders/<name>.yaml.
	ConfigSHA256 string `json:"configSha256"`
}

// Rollout is the progress of a sync: which node, which step, which gates hold it.
type Rollout struct {
	Commit  string       `json:"commit"`
	Phase   string       `json:"state"`
	Node    string       `json:"node,omitempty"`
	Step    string       `json:"step,omitempty"`
	Done    []string     `json:"done,omitempty"`
	Gates   []GateResult `json:"gates,omitempty"`
	Error   string       `json:"error,omitempty"`
	Started time.Time    `json:"started,omitzero"`
	Updated time.Time    `json:"updated,omitzero"`
}

// GateResult is one gate's last answer.
type GateResult struct {
	Name   string `json:"name"`
	Kind   string `json:"kind"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

// Dir is a state folder.
type Dir string

var namePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Open makes the folder if needed. It is private: renders hold node addresses and
// cluster layout, even without keys.
func Open(path string) (Dir, error) {
	if path == "" {
		return "", errors.New("no state folder (--state-dir)")
	}

	if err := os.MkdirAll(filepath.Join(path, "renders"), 0o700); err != nil {
		return "", err
	}

	return Dir(path), nil
}

// GitCache is where the bare clone of the watched repository lives.
func (d Dir) GitCache() string { return filepath.Join(string(d), "git") }

// Load reads state.json. A missing file is an empty state: nothing applied yet.
func (d Dir) Load() (*State, error) {
	data, err := os.ReadFile(filepath.Join(string(d), "state.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return &State{Machines: map[string]Machine{}}, nil
	}

	if err != nil {
		return nil, err
	}

	var s State
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("state.json: %w", err)
	}

	if s.Machines == nil {
		s.Machines = map[string]Machine{}
	}

	return &s, nil
}

// Save writes state.json atomically.
func (d Dir) Save(s *State) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}

	return writeAtomic(filepath.Join(string(d), "state.json"), append(data, '\n'))
}

// Render is the stored plan-bundle render of a machine, or nil if there is none.
func (d Dir) Render(name string) ([]byte, error) {
	if !namePattern.MatchString(name) {
		return nil, fmt.Errorf("bad machine name %q", name)
	}

	data, err := os.ReadFile(filepath.Join(string(d), "renders", name+".yaml"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}

	return data, err
}

// SaveRender stores a machine's plan-bundle render; nil removes it.
func (d Dir) SaveRender(name string, data []byte) error {
	if !namePattern.MatchString(name) {
		return fmt.Errorf("bad machine name %q", name)
	}

	p := filepath.Join(string(d), "renders", name+".yaml")
	if data == nil {
		err := os.Remove(p)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}

		return err
	}

	return writeAtomic(p, data)
}

// PlanSecrets is the throwaway secrets bundle plans render with, made on first use.
// It must stay the same between runs, or every plan would show every key as changed.
func (d Dir) PlanSecrets(newBundle func() (*secrets.Bundle, error)) (*secrets.Bundle, error) {
	p := filepath.Join(string(d), "plan-secrets.yaml")

	if b, err := secrets.LoadBundle(p); err == nil {
		return b, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%s: %w", p, err)
	}

	b, err := newBundle()
	if err != nil {
		return nil, err
	}

	data, err := yaml.Marshal(b)
	if err != nil {
		return nil, err
	}

	return b, writeAtomic(p, data)
}

func writeAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-")
	if err != nil {
		return err
	}

	defer os.Remove(tmp.Name())

	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()

		return err
	}

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()

		return err
	}

	if err := tmp.Close(); err != nil {
		return err
	}

	return os.Rename(tmp.Name(), path)
}

// Lock takes the folder for one sync at a time. The lock goes with the process, so a
// crashed sync leaves none behind.
func (d Dir) Lock() (unlock func(), err error) {
	f, err := os.OpenFile(filepath.Join(string(d), "sync.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()

		return nil, fmt.Errorf("another sync is running on %s: %w", d, err)
	}

	return func() {
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN) //nolint:errcheck
		f.Close()
	}, nil
}

// Export is a state folder in one piece, for a handover: everything but the git cache,
// which the new Thyra fetches again.
type Export struct {
	State       *State            `json:"state"`
	Renders     map[string]string `json:"renders,omitempty"`
	PlanSecrets string            `json:"planSecrets,omitempty"`
}

// Export reads the whole folder.
func (d Dir) Export() (*Export, error) {
	st, err := d.Load()
	if err != nil {
		return nil, err
	}

	e := &Export{State: st, Renders: map[string]string{}}

	for name := range st.Machines {
		data, err := d.Render(name)
		if err != nil {
			return nil, err
		}

		if data != nil {
			e.Renders[name] = string(data)
		}
	}

	data, err := os.ReadFile(filepath.Join(string(d), "plan-secrets.yaml"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}

	e.PlanSecrets = string(data)

	return e, nil
}

// Import replaces the folder's state with e. The rollout and handover records are not
// carried over: they belong to the Thyra that made them.
func (d Dir) Import(e *Export) error {
	if e.State == nil {
		return errors.New("no state")
	}

	for name := range e.Renders {
		if !namePattern.MatchString(name) {
			return fmt.Errorf("bad machine name %q", name)
		}
	}

	old, err := filepath.Glob(filepath.Join(string(d), "renders", "*.yaml"))
	if err != nil {
		return err
	}

	for _, p := range old {
		if err := os.Remove(p); err != nil {
			return err
		}
	}

	for name, data := range e.Renders {
		if err := d.SaveRender(name, []byte(data)); err != nil {
			return err
		}
	}

	if e.PlanSecrets != "" {
		if err := writeAtomic(filepath.Join(string(d), "plan-secrets.yaml"), []byte(e.PlanSecrets)); err != nil {
			return err
		}
	}

	st := *e.State
	st.Rollout, st.HandedOver = nil, nil

	if st.Machines == nil {
		st.Machines = map[string]Machine{}
	}

	return d.Save(&st)
}
