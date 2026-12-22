package gates

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	"github.com/siderolabs/talos/pkg/machinery/client"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/emptypb"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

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

	if r.Paused || !*r.Drain || time.Duration(r.DrainTimeout) != 15*time.Minute || len(r.Gates) != 3 {
		t.Errorf("defaults: %+v", r)
	}

	if r.Gates[0].Name != "etcd" || r.Gates[1].Name != "nodes" || r.Gates[2].Name != "tuppr" {
		t.Errorf("default gates: %+v", r.Gates)
	}

	if time.Duration(*r.ReadyFor) != 30*time.Second || r.RebootMode != RebootDefault {
		t.Errorf("readyFor %s, rebootMode %q", time.Duration(*r.ReadyFor), r.RebootMode)
	}
}

func TestLoad(t *testing.T) {
	r, err := Load(writeRollout(t, `
paused: true
drain: false
drainTimeout: 5m
readyFor: 0s
rebootMode: powercycle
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

	if !r.Paused || *r.Drain || time.Duration(r.DrainTimeout) != 5*time.Minute || r.Gates[1].Name != "ceph" ||
		*r.ReadyFor != 0 || r.RebootMode != RebootPowercycle {
		t.Errorf("loaded: %+v", r)
	}

	// The tuppr gate is there although the policy doesn't list it.
	if len(r.Gates) != 3 || r.Gates[2].Type != TypeTuppr {
		t.Errorf("gates: %+v", r.Gates)
	}
}

func upgrade(kind, name, phase string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "tuppr.home-operations.com/v1alpha1",
		"kind":       kind,
		"metadata":   map[string]any{"name": name},
		"status":     map[string]any{"phase": phase},
	}}
}

func tupprClient(objs ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		tupprUpgrades[0]: "TalosUpgradeList",
		tupprUpgrades[1]: "KubernetesUpgradeList",
	}, objs...)
}

func TestTuppr(t *testing.T) {
	ctx := context.Background()
	gate := []Gate{{Name: "tuppr", Type: TypeTuppr}}
	idle := fake.NewSimpleClientset(node("node-1", corev1.ConditionTrue))

	for name, tc := range map[string]struct {
		dyn  *dynamicfake.FakeDynamicClient
		kube *fake.Clientset
		ok   bool
		want string
	}{
		"done":            {tupprClient(upgrade("TalosUpgrade", "cluster", "Completed"), upgrade("KubernetesUpgrade", "kubernetes", "Pending")), idle, true, "no tuppr upgrade in flight"},
		"health checking": {tupprClient(upgrade("TalosUpgrade", "cluster", "HealthChecking")), idle, true, "no tuppr upgrade in flight"},
		"rebooting":       {tupprClient(upgrade("TalosUpgrade", "cluster", "Rebooting")), idle, false, "TalosUpgrade cluster is Rebooting"},
		"kubernetes":      {tupprClient(upgrade("KubernetesUpgrade", "kubernetes", "Upgrading")), idle, false, "KubernetesUpgrade kubernetes is Upgrading"},
		"labelled node": {tupprClient(), fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name: "node-2", Labels: map[string]string{TupprUpgradingLabel: "true"}}}), false, "node-2 is being upgraded"},
	} {
		res := (&Checker{Kube: tc.kube, Dynamic: tc.dyn}).Check(ctx, gate)
		if res[0].OK != tc.ok || !strings.Contains(res[0].Detail, tc.want) {
			t.Errorf("%s: %+v, want ok=%v and %q", name, res[0], tc.ok, tc.want)
		}
	}

	// Without tuppr's CRDs the gate passes.
	dyn := tupprClient()
	dyn.PrependReactor("list", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewNotFound(schema.GroupResource{Group: "tuppr.home-operations.com"}, "")
	})

	res := (&Checker{Kube: idle, Dynamic: dyn}).Check(ctx, gate)
	if !res[0].OK || res[0].Detail != "tuppr isn't installed" {
		t.Errorf("without tuppr: %+v", res[0])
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
		"negative ready":   "readyFor: -1s",
		"reboot mode":      "rebootMode: kexec",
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
		ControlPlanes: []string{"192.0.2.11"},
		Kube:          fake.NewSimpleClientset(node("node-1", corev1.ConditionTrue), node("node-2", corev1.ConditionFalse)),
		Dynamic:       dyn,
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
		"etcd":  {false, "we can't ask the machines"},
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

// joiningEtcd is Talos on a control plane that hasn't joined etcd yet: it answers once etcd does.
type joiningEtcd struct {
	machineapi.UnimplementedMachineServiceServer
}

func (joiningEtcd) EtcdStatus(ctx context.Context, _ *emptypb.Empty) (*machineapi.EtcdStatusResponse, error) {
	<-ctx.Done()

	return nil, ctx.Err()
}

func TestEtcdStillJoins(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "talos.sock")

	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}

	srv := grpc.NewServer()
	machineapi.RegisterMachineServiceServer(srv, joiningEtcd{})

	go srv.Serve(l)
	defer srv.Stop()

	talos, err := client.New(t.Context(), client.WithUnixSocket(socket), client.WithGRPCDialOptions(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	defer talos.Close()

	c := &Checker{Talos: talos, ControlPlanes: []string{"192.0.2.11", "192.0.2.12"}, Timeout: 100 * time.Millisecond}

	if r := c.Check(t.Context(), []Gate{{Name: "etcd", Type: TypeEtcd}}); r[0].OK || r[0].Detail != "not every control plane answered in time" {
		t.Errorf("while one joins: %+v", r[0])
	}
}
