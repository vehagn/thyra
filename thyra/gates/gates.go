// Package gates reads the RolloutPolicy (rollout.yaml) and answers whether the cluster is healthy
// enough for the next node to change.
//
// A gate is a typed check compiled into Thyra, never a script from the repo, so a commit
// can't make Thyra run code. Each has a Kind: those here, and the ones that modules add.
//
// Every check only reads.
package gates

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/client"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/state"
)

// Gate is one check.
type Gate = v1alpha1.Gate

// Kind is a kind of gate: what the type of one in rollout.yaml says.
type Kind struct {
	// Type is its name in rollout.yaml.
	Type string
	// Always: it's checked, listed in rollout.yaml or not. That's for a module that takes machines
	// out of service by itself, so that Thyra waits for it. It has to pass where the module
	// isn't installed.
	Always bool
	// Validate says what's wrong with the settings of one. Nil: it has none.
	Validate func(Gate) error
	// Check says how the cluster is doing, or as an error, why the next machine has to wait.
	Check func(context.Context, *Checker, Gate) (string, error)
}

// The types of the gates here. Without any in rollout.yaml, those are etcd and nodes.
const (
	TypeEtcd      = "etcd"
	TypeNodes     = "nodes"
	TypeCondition = "condition"
	TypeHTTP      = "http"
)

var kinds = []Kind{
	// Every member answers, has a vote, and reports no errors, which it does without a leader. In a
	// sync, there are no others than the control plane nodes in git. (Talos API, os:reader is enough)
	{Type: TypeEtcd, Check: checkEtcd},
	// Every Kubernetes node is Ready.
	{Type: TypeNodes, Check: checkNodes},
	// A field of any Kubernetes object, picked by JSONPath, equals a value. This is how
	// cluster-specific health goes in: Ceph is CephCluster .status.ceph.health == HEALTH_OK.
	{Type: TypeCondition, Validate: validateCondition, Check: checkCondition},
	// A URL answers with the expected status (200 by default).
	{Type: TypeHTTP, Validate: validateHTTP, Check: checkHTTP},
}

// Add adds a kind of gate. A module does that in its init.
func Add(k Kind) { kinds = append(kinds, k) }

// kind is the one with that type.
func kind(name string) (Kind, error) {
	var types []string

	for _, k := range kinds {
		if k.Type == name {
			return k, nil
		}

		types = append(types, k.Type)
	}

	return Kind{}, fmt.Errorf("unknown type %q (%s)", name, strings.Join(types, ", "))
}

func validate(g Gate) error {
	k, err := kind(g.Type)
	if err != nil || k.Validate == nil {
		return err
	}

	return k.Validate(g)
}

// ErrNoKubernetes is a gate's answer without a client: before the cluster has an endpoint,
// or on a machine that holds neither of these.
var ErrNoKubernetes = errors.New("we can't ask Kubernetes, since there's no endpoint in cluster.yaml yet, or the cluster's keys aren't here")

// Checker runs gates. A nil client makes the gates that need it fail with a reason,
// which is the honest answer before the cluster exists.
type Checker struct {
	Talos *client.Client
	// ControlPlaneNodes are the control-plane addresses etcd is asked on.
	ControlPlaneNodes []string
	// All: those are all the control plane nodes there should be, so etcd mustn't have others.
	All     bool
	Kube    kubernetes.Interface
	Dynamic dynamic.Interface
	HTTP    *http.Client
	// Timeout bounds each check. Default 10s.
	Timeout time.Duration
}

// Check runs every gate and reports each one.
func (c *Checker) Check(ctx context.Context, gates []Gate) []state.GateResult {
	out := make([]state.GateResult, 0, len(gates))

	for _, g := range gates {
		res := state.GateResult{Name: g.Name, Kind: g.Type}

		res.Detail, res.OK = c.check(ctx, g)
		out = append(out, res)
	}

	return out
}

// AllOK reports whether every result passed.
func AllOK(results []state.GateResult) bool {
	for _, r := range results {
		if !r.OK {
			return false
		}
	}

	return true
}

// Failing names the gates that don't pass, and says why.
func Failing(results []state.GateResult) string {
	var out []string

	for _, r := range results {
		if !r.OK {
			out = append(out, r.Name+": "+r.Detail)
		}
	}

	return strings.Join(out, "; ")
}

func (c *Checker) check(ctx context.Context, g Gate) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(c.Timeout, 10*time.Second))
	defer cancel()

	k, err := kind(g.Type)
	if err != nil {
		return err.Error(), false
	}

	detail, err := k.Check(ctx, c, g)
	if err != nil {
		return err.Error(), false
	}

	return detail, true
}
