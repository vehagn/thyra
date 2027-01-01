package gates

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"time"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
)

// DefaultReadyFor is how long a changed machine must stay ready, unless the
// RolloutPolicy says otherwise.
const DefaultReadyFor = 30 * time.Second

// Reboot modes of a reinstall.
const (
	RebootDefault    = "default"
	RebootPowercycle = "powercycle"
)

// Rollout is a RolloutPolicy's spec, with the defaults filled in by Load.
type Rollout = v1alpha1.RolloutPolicySpec

// Duration is a time.Duration written as "15m" in YAML.
type Duration = v1alpha1.Duration

// File is the RolloutPolicy's file in the folder Thyra follows.
const File = "rollout.yaml"

// Load reads the RolloutPolicy in rollout.yaml from the folder Thyra follows. A missing
// file means the defaults: not paused, drain, 30s ready, etcd and nodes gates.
func Load(dir string) (*Rollout, error) {
	policies, err := v1alpha1.DecodeFile(filepath.Join(dir, File), v1alpha1.KindRolloutPolicy,
		func() *v1alpha1.RolloutPolicy { return &v1alpha1.RolloutPolicy{} })
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}

	r := &Rollout{}

	switch len(policies) {
	case 0:
	case 1:
		r = &policies[0].Spec
	default:
		return nil, fmt.Errorf("%s has to have one RolloutPolicy, not %d", File, len(policies))
	}

	r.Drain = cmp.Or(r.Drain, new(true))
	r.DrainTimeout = cmp.Or(r.DrainTimeout, Duration(15*time.Minute))
	r.GateTimeout = cmp.Or(r.GateTimeout, Duration(30*time.Minute))
	r.ReadyFor = cmp.Or(r.ReadyFor, new(Duration(DefaultReadyFor)))
	r.RebootMode = cmp.Or(r.RebootMode, RebootDefault)

	if *r.ReadyFor < 0 {
		return nil, fmt.Errorf("%s: readyFor %s: want 0s or more", File, time.Duration(*r.ReadyFor))
	}

	if r.RebootMode != RebootDefault && r.RebootMode != RebootPowercycle {
		return nil, fmt.Errorf("%s: rebootMode %q: want %s or %s", File, r.RebootMode, RebootDefault, RebootPowercycle)
	}

	if r.Gates, err = settle(r.Gates); err != nil {
		return nil, fmt.Errorf("%s: %w", File, err)
	}

	return r, nil
}

// settle fills in and checks the gates that rollout.yaml lists, and adds those that are always checked.
func settle(list []Gate) ([]Gate, error) {
	if len(list) == 0 {
		list = []Gate{{Type: TypeEtcd}, {Type: TypeNodes}}
	}

	for _, k := range kinds {
		if k.Always && !slices.ContainsFunc(list, func(g Gate) bool { return g.Type == k.Type }) {
			list = append(list, Gate{Type: k.Type})
		}
	}

	seen := map[string]bool{}

	for i := range list {
		g := &list[i]
		g.Name = cmp.Or(g.Name, g.Type)

		if seen[g.Name] {
			return nil, fmt.Errorf("two gates are named %q", g.Name)
		}

		seen[g.Name] = true

		if err := validate(*g); err != nil {
			return nil, fmt.Errorf("gate %q: %w", g.Name, err)
		}
	}

	return list, nil
}
