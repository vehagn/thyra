package gates

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/vehagn/thyra/thyra/internal/testdocs"
)

func writeRollout(t *testing.T, contents string) string {
	t.Helper()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "rollout.yaml"), []byte(testdocs.Rollout(contents)), 0o600); err != nil {
		t.Fatal(err)
	}

	return dir
}

func TestLoadDefaults(t *testing.T) {
	r, err := Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	if r.Paused || !*r.Drain || time.Duration(r.DrainTimeout) != 15*time.Minute || len(r.Gates) != 2 {
		t.Errorf("defaults: %+v", r)
	}

	if r.Gates[0].Name != "etcd" || r.Gates[1].Name != "nodes" {
		t.Errorf("default gates: %+v", r.Gates)
	}
}

func TestLoad(t *testing.T) {
	r, err := Load(writeRollout(t, `
paused: true
drain: false
drainTimeout: 5m
gates:
  - type: etcd
  - name: ceph
    type: condition
    apiVersion: ceph.rook.io/v1
    resource: cephclusters
    namespace: rook-ceph
    object: rook-ceph
    jsonPath: .status.ceph.health
    equals: HEALTH_OK
`))
	if err != nil {
		t.Fatal(err)
	}

	if !r.Paused || *r.Drain || time.Duration(r.DrainTimeout) != 5*time.Minute || r.Gates[1].Name != "ceph" {
		t.Errorf("loaded: %+v", r)
	}
}

func TestLoadRejects(t *testing.T) {
	for name, doc := range map[string]string{
		"unknown type":     "gates: [{type: exec}]",
		"unknown field":    "pause: true",
		"duplicate":        "gates: [{type: etcd}, {type: etcd}]",
		"condition fields": "gates: [{type: condition, apiVersion: v1}]",
		"bad jsonpath":     "gates: [{type: condition, apiVersion: v1, resource: nodes, object: a, jsonPath: '{.a['}]",
		"http url":         "gates: [{type: http, url: ftp://x}]",
		"bad duration":     "drainTimeout: soon",
	} {
		if _, err := Load(writeRollout(t, doc)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func node(name string, ready corev1.ConditionStatus) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: ready}}},
	}
}

func TestCheck(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ok" {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()

	ceph := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "ceph.rook.io/v1",
		"kind":       "CephCluster",
		"metadata":   map[string]any{"name": "rook-ceph", "namespace": "rook-ceph"},
		"status":     map[string]any{"ceph": map[string]any{"health": "HEALTH_WARN"}},
	}}

	gvr := schema.GroupVersionResource{Group: "ceph.rook.io", Version: "v1", Resource: "cephclusters"}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{gvr: "CephClusterList"}, ceph)

	c := &Checker{
		Kube:    fake.NewSimpleClientset(node("node-1", corev1.ConditionTrue), node("node-2", corev1.ConditionFalse)),
		Dynamic: dyn,
	}

	cephGate := Gate{Name: "ceph", Type: TypeCondition, APIVersion: "ceph.rook.io/v1", Resource: "cephclusters",
		Namespace: "rook-ceph", Object: "rook-ceph", JSONPath: ".status.ceph.health", Equals: "HEALTH_OK"}

	results := c.Check(context.Background(), []Gate{
		{Name: "etcd", Type: TypeEtcd},
		{Name: "nodes", Type: TypeNodes},
		cephGate,
		{Name: "up", Type: TypeHTTP, URL: srv.URL + "/ok"},
		{Name: "down", Type: TypeHTTP, URL: srv.URL + "/down"},
	})

	want := map[string]struct {
		ok     bool
		detail string
	}{
		"etcd":  {false, "no Talos access"},
		"nodes": {false, "not Ready: node-2"},
		"ceph":  {false, `"HEALTH_WARN", want "HEALTH_OK"`},
		"up":    {true, "answered 200"},
		"down":  {false, "answered 503"},
	}

	for _, r := range results {
		w := want[r.Name]
		if r.OK != w.ok || !strings.Contains(r.Detail, w.detail) {
			t.Errorf("%s: ok=%v %q, want ok=%v containing %q", r.Name, r.OK, r.Detail, w.ok, w.detail)
		}
	}

	if AllOK(results) {
		t.Error("AllOK with failing gates")
	}

	// Ceph recovers.
	ceph.Object["status"] = map[string]any{"ceph": map[string]any{"health": "HEALTH_OK"}}
	if _, err := dyn.Resource(gvr).Namespace("rook-ceph").Update(context.Background(), ceph, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	if r := c.Check(context.Background(), []Gate{cephGate}); !AllOK(r) {
		t.Errorf("ceph after recovery: %+v", r)
	}
}
