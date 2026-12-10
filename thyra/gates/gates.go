// Package gates reads talos/rollout.yaml and answers whether the cluster is healthy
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
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/client"
	"go.yaml.in/yaml/v4"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/jsonpath"

	"github.com/vehagn/thyra/thyra/state"
)

// Gate kinds.
const (
	KindEtcd      = "etcd"
	KindNodes     = "nodes"
	KindCondition = "condition"
	KindHTTP      = "http"
)

// Rollout is talos/rollout.yaml.
type Rollout struct {
	// Paused stops applies and upgrades; plans and gate reports keep running.
	Paused bool `yaml:"paused"`
	// Drain cordons and evicts a node before a reboot. Default true.
	Drain *bool `yaml:"drain,omitempty"`
	// DrainTimeout stops the rollout if a drain takes longer. Default 15m.
	DrainTimeout Duration `yaml:"drainTimeout,omitempty"`
	// GateTimeout is how long a rollout waits for the gates before it stops. Default 30m.
	GateTimeout Duration `yaml:"gateTimeout,omitempty"`
	// Gates are checked before and after each node. Default: etcd and nodes.
	Gates []Gate `yaml:"gates,omitempty"`
}

// Gate is one check.
type Gate struct {
	// Name defaults to the kind.
	Name string `yaml:"name,omitempty"`
	Kind string `yaml:"kind"`

	// condition
	APIVersion string `yaml:"apiVersion,omitempty"`
	Resource   string `yaml:"resource,omitempty"`
	Namespace  string `yaml:"namespace,omitempty"`
	Object     string `yaml:"object,omitempty"`
	JSONPath   string `yaml:"jsonPath,omitempty"`
	Equals     string `yaml:"equals,omitempty"`

	// http
	URL          string `yaml:"url,omitempty"`
	ExpectStatus int    `yaml:"expectStatus,omitempty"`
}

// Duration is a time.Duration written as "15m" in YAML.
type Duration time.Duration

// UnmarshalYAML reads "15m"-style durations.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	v, err := time.ParseDuration(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}

	*d = Duration(v)

	return nil
}

// Load reads talos/rollout.yaml from the talos/ folder. A missing file means the
// defaults: not paused, drain, etcd and nodes gates.
func Load(talosDir string) (*Rollout, error) {
	r := &Rollout{}

	data, err := os.ReadFile(filepath.Join(talosDir, "rollout.yaml"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}

	if len(data) > 0 {
		dec := yaml.NewDecoder(bytes.NewReader(data))
		dec.KnownFields(true)

		if err := dec.Decode(r); err != nil {
			return nil, fmt.Errorf("rollout.yaml: %w", err)
		}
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

	if len(r.Gates) == 0 {
		r.Gates = []Gate{{Kind: KindEtcd}, {Kind: KindNodes}}
	}

	seen := map[string]bool{}

	for i := range r.Gates {
		g := &r.Gates[i]
		if g.Name == "" {
			g.Name = g.Kind
		}

		if seen[g.Name] {
			return nil, fmt.Errorf("rollout.yaml: two gates named %q", g.Name)
		}

		seen[g.Name] = true

		if err := g.validate(); err != nil {
			return nil, fmt.Errorf("rollout.yaml: gate %q: %w", g.Name, err)
		}
	}

	return r, nil
}

func (g *Gate) validate() error {
	switch g.Kind {
	case KindEtcd, KindNodes:
		return nil
	case KindCondition:
		if g.APIVersion == "" || g.Resource == "" || g.Object == "" || g.JSONPath == "" {
			return errors.New("condition needs apiVersion, resource, object and jsonPath")
		}

		if _, err := parseJSONPath(g.JSONPath); err != nil {
			return err
		}

		return nil
	case KindHTTP:
		if !strings.HasPrefix(g.URL, "http://") && !strings.HasPrefix(g.URL, "https://") {
			return errors.New("http needs an http:// or https:// url")
		}

		return nil
	default:
		return fmt.Errorf("unknown kind %q (etcd, nodes, condition or http)", g.Kind)
	}
}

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
		res := state.GateResult{Name: g.Name, Kind: g.Kind}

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

	switch g.Kind {
	case KindEtcd:
		detail, err = c.etcd(ctx)
	case KindNodes:
		detail, err = c.nodes(ctx)
	case KindCondition:
		detail, err = c.condition(ctx, g)
	case KindHTTP:
		detail, err = c.http(ctx, g)
	default:
		err = fmt.Errorf("unknown kind %q", g.Kind)
	}

	if err != nil {
		return err.Error(), false
	}

	return detail, true
}

func (c *Checker) etcd(ctx context.Context) (string, error) {
	if c.Talos == nil || len(c.ControlPlanes) == 0 {
		return "", errors.New("no Talos access (--talosconfig and control-plane addresses in machines.yaml)")
	}

	resp, err := c.Talos.EtcdStatus(client.WithNodes(ctx, c.ControlPlanes...))
	if err != nil && resp == nil {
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
		return "", errors.New("no Kubernetes access (--kubeconfig)")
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
		if !nodeReady(&n) {
			notReady = append(notReady, n.Name)
		}
	}

	if len(notReady) > 0 {
		return "", fmt.Errorf("not Ready: %s", strings.Join(notReady, ", "))
	}

	return fmt.Sprintf("%d nodes Ready", len(list.Items)), nil
}

func nodeReady(n *corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}

	return false
}

func (c *Checker) condition(ctx context.Context, g Gate) (string, error) {
	if c.Dynamic == nil {
		return "", errors.New("no Kubernetes access (--kubeconfig)")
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
