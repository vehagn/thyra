// Package gates reads the RolloutPolicy (rollout.yaml) and answers whether the cluster is healthy
// enough for the next node to change.
//
// A gate is a typed check compiled into Thyra, never a script from the repo, so a commit
// can't make Thyra run code. The kinds:
//
//   - etcd: every member answers, has a vote, and reports no errors, which it does without a
//     leader. In a sync there are no others than the control planes in git (Talos API, os:reader is enough).
//   - nodes: every Kubernetes node is Ready.
//   - condition: a field of any Kubernetes object, picked by JSONPath, equals a value.
//     This is how cluster-specific health goes in: Ceph is CephCluster
//     .status.ceph.health == HEALTH_OK.
//   - http: a URL answers with the expected status (200 by default).
//
// A module can add one that is always checked, listed or not (Always). tuppr does.
//
// Every check here only reads.
package gates

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	"github.com/siderolabs/talos/pkg/machinery/client"
	etcdres "github.com/siderolabs/talos/pkg/machinery/resources/etcd"
	"google.golang.org/grpc/codes"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/jsonpath"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/state"
)

// Gate types.
const (
	TypeEtcd      = "etcd"
	TypeNodes     = "nodes"
	TypeCondition = "condition"
	TypeHTTP      = "http"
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

// Gate is one check.
type Gate = v1alpha1.Gate

// Duration is a time.Duration written as "15m" in YAML.
type Duration = v1alpha1.Duration

// File is the RolloutPolicy's file in the folder Thyra follows.
const File = "rollout.yaml"

// Load reads the RolloutPolicy in rollout.yaml from the folder Thyra follows. A missing
// file means the defaults: not paused, drain, 30s ready, etcd and nodes gates.
func Load(dir string) (*Rollout, error) {
	r := &Rollout{}

	policies, err := v1alpha1.DecodeFile(filepath.Join(dir, File), v1alpha1.KindRolloutPolicy,
		func() *v1alpha1.RolloutPolicy { return &v1alpha1.RolloutPolicy{} })
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}

	switch len(policies) {
	case 0:
	case 1:
		r = &policies[0].Spec
	default:
		return nil, fmt.Errorf("%s has to have one RolloutPolicy, not %d", File, len(policies))
	}

	if r.Drain == nil {
		r.Drain = new(bool)
		*r.Drain = true
	}

	if r.DrainTimeout == 0 {
		r.DrainTimeout = Duration(15 * time.Minute)
	}

	if r.GateTimeout == 0 {
		r.GateTimeout = Duration(30 * time.Minute)
	}

	if r.ReadyFor == nil {
		r.ReadyFor = new(Duration(DefaultReadyFor))
	}

	if *r.ReadyFor < 0 {
		return nil, fmt.Errorf("%s: readyFor %s: want 0s or more", File, time.Duration(*r.ReadyFor))
	}

	switch r.RebootMode {
	case "":
		r.RebootMode = RebootDefault
	case RebootDefault, RebootPowercycle:
	default:
		return nil, fmt.Errorf("%s: rebootMode %q: want %s or %s", File, r.RebootMode, RebootDefault, RebootPowercycle)
	}

	if len(r.Gates) == 0 {
		r.Gates = []Gate{{Type: TypeEtcd}, {Type: TypeNodes}}
	}

	for _, name := range slices.Sorted(maps.Keys(always)) {
		if !slices.ContainsFunc(r.Gates, func(g Gate) bool { return g.Type == name }) {
			r.Gates = append(r.Gates, Gate{Type: name})
		}
	}

	seen := map[string]bool{}

	for i := range r.Gates {
		g := &r.Gates[i]
		if g.Name == "" {
			g.Name = g.Type
		}

		if seen[g.Name] {
			return nil, fmt.Errorf("%s has two gates named %q", File, g.Name)
		}

		seen[g.Name] = true

		if err := validate(g); err != nil {
			return nil, fmt.Errorf("%s: gate %q: %w", File, g.Name, err)
		}
	}

	return r, nil
}

func validate(g *Gate) error {
	if always[g.Type] != nil {
		return nil
	}

	switch g.Type {
	case TypeEtcd, TypeNodes:
		return nil
	case TypeCondition:
		if g.APIVersion == "" || g.Resource == "" || g.Object == "" || g.JSONPath == "" {
			return errors.New("condition needs apiVersion, resource, object and jsonPath")
		}

		if _, err := parseJSONPath(g.JSONPath); err != nil {
			return err
		}

		return nil
	case TypeHTTP:
		if !strings.HasPrefix(g.URL, "http://") && !strings.HasPrefix(g.URL, "https://") {
			return errors.New("http needs an http:// or https:// url")
		}

		return nil
	default:
		return fmt.Errorf("unknown type %q (%s)", g.Type, strings.Join(slices.Concat(
			[]string{TypeEtcd, TypeNodes, TypeCondition, TypeHTTP}, slices.Sorted(maps.Keys(always))), ", "))
	}
}

// always are the gates that are always checked, listed in rollout.yaml or not, by type.
var always = map[string]func(context.Context, *Checker) (string, error){}

// Always adds such a gate. A module has one if it takes machines out of service by itself, so that
// Thyra waits for it. It has to pass where the module isn't installed.
func Always(name string, check func(context.Context, *Checker) (string, error)) { always[name] = check }

// ErrNoKubernetes is a gate's answer without a client: before the cluster has an endpoint,
// or on a machine that holds neither of these.
var ErrNoKubernetes = errors.New("we can't ask Kubernetes, since there's no endpoint in cluster.yaml yet, or the cluster's keys aren't here")

// Checker runs gates. A nil client makes the gates that need it fail with a reason,
// which is the honest answer before the cluster exists.
type Checker struct {
	Talos *client.Client
	// ControlPlanes are the control-plane addresses etcd is asked on.
	ControlPlanes []string
	// All: those are all the control planes there should be, so etcd mustn't have others.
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
	timeout := c.Timeout
	if timeout == 0 {
		timeout = 10 * time.Second
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var (
		detail string
		err    error
	)

	switch g.Type {
	case TypeEtcd:
		detail, err = c.etcd(ctx)
	case TypeNodes:
		detail, err = c.nodes(ctx)
	case TypeCondition:
		detail, err = c.condition(ctx, g)
	case TypeHTTP:
		detail, err = c.http(ctx, g)
	default:
		if check := always[g.Type]; check != nil {
			detail, err = check(ctx, c)
		} else {
			err = fmt.Errorf("unknown type %q", g.Type)
		}
	}

	if err != nil {
		return err.Error(), false
	}

	return detail, true
}

func (c *Checker) etcd(ctx context.Context) (string, error) {
	switch {
	case len(c.ControlPlanes) == 0:
		return "", errors.New("there's no control plane with an address yet")
	case c.Talos == nil:
		return "", errors.New("we can't ask the machines, since the cluster's keys aren't here")
	}

	statuses, errs := make([]*machineapi.EtcdMemberStatus, len(c.ControlPlanes)), make([]error, len(c.ControlPlanes))

	var (
		members []*machineapi.EtcdMember // the longest list that any of them has
		mu      sync.Mutex
		wg      sync.WaitGroup
	)

	for i, address := range c.ControlPlanes {
		wg.Go(func() {
			if statuses[i], errs[i] = c.member(ctx, address); errs[i] != nil {
				return
			}

			list, err := c.members(ctx, address)
			errs[i] = err

			mu.Lock()
			defer mu.Unlock()

			if len(list) > len(members) {
				members = list
			}
		})
	}

	wg.Wait()

	name := func(i int) string {
		for _, m := range members {
			if statuses[i] != nil && m.GetId() == statuses[i].GetMemberId() {
				return m.GetHostname()
			}
		}

		return c.ControlPlanes[i]
	}

	var bad []string

	for i, s := range statuses {
		switch {
		case errs[i] != nil:
			bad = append(bad, fmt.Sprintf("%s: %v", name(i), errs[i]))
		case len(s.GetErrors()) > 0:
			bad = append(bad, name(i)+": "+strings.Join(s.GetErrors(), "; "))
		case s.GetIsLearner():
			bad = append(bad, name(i)+": it's still catching up, and doesn't have a vote yet")
		}
	}

	healthy := len(c.ControlPlanes) - len(bad)
	if len(bad) > 0 {
		return "", fmt.Errorf("%d of %d members are healthy: %s", healthy, len(c.ControlPlanes), strings.Join(bad, ", "))
	}

	// A member that nobody has asked counts towards the majority as well, even if it's long gone.
	if c.All && len(members) > len(c.ControlPlanes) {
		var others []string

		for _, m := range members {
			if !slices.ContainsFunc(statuses, func(s *machineapi.EtcdMemberStatus) bool { return s.GetMemberId() == m.GetId() }) {
				others = append(others, fmt.Sprintf("%s (%s)", m.GetHostname(), etcdres.FormatMemberID(m.GetId())))
			}
		}

		return "", fmt.Errorf("etcd has %d members, but there are only %d control planes in git, so %s shouldn't be there. If it's gone for good, take it out with talosctl etcd remove-member <ID>",
			len(members), len(c.ControlPlanes), strings.Join(others, ", "))
	}

	detail := fmt.Sprintf("%d of %d members are healthy", healthy, len(c.ControlPlanes))
	if healthy < 3 {
		detail += ", so etcd stops while one of them restarts"
	}

	return detail, nil
}

// member is what the etcd of one control plane says of itself.
func (c *Checker) member(ctx context.Context, address string) (*machineapi.EtcdMemberStatus, error) {
	resp, err := c.Talos.EtcdStatus(client.WithNode(ctx, address))

	switch {
	case client.StatusCode(err) == codes.DeadlineExceeded: // Talos answers once its etcd has joined
		return nil, errors.New("it didn't answer in time")
	case err != nil:
		return nil, err
	case len(resp.GetMessages()) != 1:
		return nil, errors.New("it has no answer")
	}

	return resp.GetMessages()[0].GetMemberStatus(), nil
}

// members are those of the whole etcd, as one control plane knows them.
func (c *Checker) members(ctx context.Context, address string) ([]*machineapi.EtcdMember, error) {
	resp, err := c.Talos.EtcdMemberList(client.WithNode(ctx, address), &machineapi.EtcdMemberListRequest{})
	if err != nil {
		return nil, err
	}

	var out []*machineapi.EtcdMember
	for _, m := range resp.GetMessages() {
		out = append(out, m.GetMembers()...)
	}

	return out, nil
}

func (c *Checker) nodes(ctx context.Context) (string, error) {
	if c.Kube == nil {
		return "", ErrNoKubernetes
	}

	list, err := c.Kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", err
	}

	if len(list.Items) == 0 {
		return "", errors.New("no nodes")
	}

	var notReady []string

	for _, n := range list.Items {
		if !NodeReady(&n) {
			notReady = append(notReady, n.Name)
		}
	}

	if len(notReady) > 0 {
		return "", fmt.Errorf("these nodes aren't Ready: %s", strings.Join(notReady, ", "))
	}

	return fmt.Sprintf("%d Ready", len(list.Items)), nil
}

// NodeReady reports whether a Kubernetes node is Ready.
func NodeReady(n *corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}

	return false
}

func (c *Checker) condition(ctx context.Context, g Gate) (string, error) {
	if c.Dynamic == nil {
		return "", ErrNoKubernetes
	}

	gv, err := schema.ParseGroupVersion(g.APIVersion)
	if err != nil {
		return "", err
	}

	res := c.Dynamic.Resource(gv.WithResource(g.Resource))

	var ri dynamic.ResourceInterface = res
	if g.Namespace != "" {
		ri = res.Namespace(g.Namespace)
	}

	obj, err := ri.Get(ctx, g.Object, metav1.GetOptions{})
	if err != nil {
		return "", err
	}

	jp, err := parseJSONPath(g.JSONPath)
	if err != nil {
		return "", err
	}

	var buf bytes.Buffer
	if err := jp.Execute(&buf, obj.Object); err != nil {
		return "", fmt.Errorf("%s: %w", g.JSONPath, err)
	}

	got := buf.String()
	if got != g.Equals {
		return "", fmt.Errorf("%s is %q, want %q", g.JSONPath, got, g.Equals)
	}

	return fmt.Sprintf("%s is %q", g.JSONPath, got), nil
}

func parseJSONPath(expr string) (*jsonpath.JSONPath, error) {
	if !strings.HasPrefix(expr, "{") {
		expr = "{" + expr + "}"
	}

	jp := jsonpath.New("gate").AllowMissingKeys(false)
	if err := jp.Parse(expr); err != nil {
		return nil, fmt.Errorf("jsonPath: %w", err)
	}

	return jp, nil
}

func (c *Checker) http(ctx context.Context, g Gate) (string, error) {
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}

	want := g.ExpectStatus
	if want == 0 {
		want = http.StatusOK
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.URL, nil)
	if err != nil {
		return "", err
	}

	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != want {
		return "", fmt.Errorf("%s answered %d, want %d", g.URL, resp.StatusCode, want)
	}

	return fmt.Sprintf("%s answered %d", g.URL, resp.StatusCode), nil
}
