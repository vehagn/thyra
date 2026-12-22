// Package gates reads the RolloutPolicy (rollout.yaml) and answers whether the cluster is healthy
// enough for the next node to change.
//
// A gate is a typed check compiled into Thyra, never a script from the repo, so a commit
// can't make Thyra run code. The kinds:
//
//   - etcd: every member answers and reports no errors (Talos API, os:reader is enough).
//   - nodes: every Kubernetes node is Ready.
//   - condition: a field of any Kubernetes object, picked by JSONPath, equals a value.
//     This is how cluster-specific health goes in: Ceph is CephCluster
//     .status.ceph.health == HEALTH_OK.
//   - http: a URL answers with the expected status (200 by default).
//   - tuppr: no tuppr upgrade has a node in flight, so Thyra never changes a machine
//     while tuppr drains, upgrades or reboots one. Always checked, listed or not.
//
// Every check here only reads.
package gates

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/client"
	"google.golang.org/grpc/codes"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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
	TypeTuppr     = "tuppr"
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
		return nil, fmt.Errorf("%s: one RolloutPolicy, not %d", File, len(policies))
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

	// tuppr upgrades Talos and Kubernetes; Thyra waits while it has a node in flight. It
	// passes where tuppr isn't installed, so it is always there.
	if !slices.ContainsFunc(r.Gates, func(g Gate) bool { return g.Type == TypeTuppr }) {
		r.Gates = append(r.Gates, Gate{Type: TypeTuppr})
	}

	seen := map[string]bool{}

	for i := range r.Gates {
		g := &r.Gates[i]
		if g.Name == "" {
			g.Name = g.Type
		}

		if seen[g.Name] {
			return nil, fmt.Errorf("%s: two gates named %q", File, g.Name)
		}

		seen[g.Name] = true

		if err := validate(g); err != nil {
			return nil, fmt.Errorf("%s: gate %q: %w", File, g.Name, err)
		}
	}

	return r, nil
}

func validate(g *Gate) error {
	switch g.Type {
	case TypeEtcd, TypeNodes, TypeTuppr:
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
		return fmt.Errorf("unknown type %q (etcd, nodes, condition, http or tuppr)", g.Type)
	}
}

// errNoKubernetes is a gate's answer without a client: before the cluster has an endpoint,
// or on a machine that holds neither of these.
var errNoKubernetes = errors.New("no Kubernetes access: it comes from the secrets bundle (--secrets) and cluster.yaml's endpoint, or --kubeconfig")

// Checker runs gates. A nil client makes the gates that need it fail with a reason,
// which is the honest answer before the cluster exists.
type Checker struct {
	Talos *client.Client
	// ControlPlanes are the control-plane addresses etcd is asked on.
	ControlPlanes []string
	Kube          kubernetes.Interface
	Dynamic       dynamic.Interface
	HTTP          *http.Client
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
	case TypeTuppr:
		detail, err = c.tuppr(ctx)
	default:
		err = fmt.Errorf("unknown type %q", g.Type)
	}

	if err != nil {
		return err.Error(), false
	}

	return detail, true
}

func (c *Checker) etcd(ctx context.Context) (string, error) {
	switch {
	case len(c.ControlPlanes) == 0:
		return "", errors.New("no control plane has an address in its Machine yet")
	case c.Talos == nil:
		return "", errors.New("no Talos access: it comes from the secrets bundle (--secrets), or --talosconfig")
	}

	resp, err := c.Talos.EtcdStatus(client.WithNodes(ctx, c.ControlPlanes...))
	if err != nil && resp == nil {
		// One whose etcd doesn't run yet holds up the answers of the others.
		if client.StatusCode(err) == codes.DeadlineExceeded {
			err = errors.New("not every control plane answered in time")
		}

		return "", err
	}

	var bad []string

	healthy := 0

	for _, m := range resp.GetMessages() {
		node := m.GetMetadata().GetHostname()

		switch {
		case m.GetMetadata().GetError() != "":
			bad = append(bad, node+": "+m.GetMetadata().GetError())
		case len(m.GetMemberStatus().GetErrors()) > 0:
			bad = append(bad, node+": "+strings.Join(m.GetMemberStatus().GetErrors(), "; "))
		default:
			healthy++
		}
	}

	if missing := len(c.ControlPlanes) - len(resp.GetMessages()); missing > 0 {
		bad = append(bad, fmt.Sprintf("%d control plane(s) did not answer", missing))
	}

	if len(bad) > 0 {
		return "", fmt.Errorf("%d of %d members healthy: %s", healthy, len(c.ControlPlanes), strings.Join(bad, ", "))
	}

	detail := fmt.Sprintf("%d of %d members healthy", healthy, len(c.ControlPlanes))
	if healthy < 3 {
		detail += " (no quorum margin: a reboot pauses etcd)"
	}

	return detail, nil
}

func (c *Checker) nodes(ctx context.Context) (string, error) {
	if c.Kube == nil {
		return "", errNoKubernetes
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
		return "", fmt.Errorf("not Ready: %s", strings.Join(notReady, ", "))
	}

	return fmt.Sprintf("%d nodes Ready", len(list.Items)), nil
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
		return "", errNoKubernetes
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

// tuppr's API: its upgrades are cluster-scoped, and it labels each node while it upgrades
// it (github.com/home-operations/tuppr).
var (
	tupprUpgrades = []schema.GroupVersionResource{
		{Group: "tuppr.home-operations.com", Version: "v1alpha1", Resource: "talosupgrades"},
		{Group: "tuppr.home-operations.com", Version: "v1alpha1", Resource: "kubernetesupgrades"},
	}
	// tupprInFlight are the phases in which tuppr has a node out of service: hooks,
	// drain, upgrade and reboot. Not HealthChecking: that only waits, between nodes too.
	tupprInFlight = []string{"PreHook", "Draining", "Upgrading", "Rebooting", "PostHook"}
)

// TupprUpgradingLabel is on a node while tuppr upgrades it.
const TupprUpgradingLabel = "tuppr.home-operations.com/upgrading"

func (c *Checker) tuppr(ctx context.Context) (string, error) {
	if c.Dynamic == nil || c.Kube == nil {
		return "", errNoKubernetes
	}

	var busy []string

	installed := false

	for _, gvr := range tupprUpgrades {
		list, err := c.Dynamic.Resource(gvr).List(ctx, metav1.ListOptions{})

		switch {
		case apierrors.IsNotFound(err):
			continue
		case err != nil:
			return "", fmt.Errorf("%s: %w", gvr.Resource, err)
		}

		installed = true

		for _, u := range list.Items {
			phase, _, _ := unstructured.NestedString(u.Object, "status", "phase")
			if slices.Contains(tupprInFlight, phase) {
				busy = append(busy, fmt.Sprintf("%s %s is %s", u.GetKind(), u.GetName(), phase))
			}
		}
	}

	nodes, err := c.Kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: TupprUpgradingLabel})
	if err != nil {
		return "", fmt.Errorf("nodes: %w", err)
	}

	for _, n := range nodes.Items {
		busy = append(busy, n.Name+" is being upgraded")
	}

	if len(busy) > 0 {
		sort.Strings(busy)

		return "", fmt.Errorf("tuppr is upgrading: %s", strings.Join(busy, ", "))
	}

	if !installed {
		return "tuppr isn't installed", nil
	}

	return "no tuppr upgrade in flight", nil
}
