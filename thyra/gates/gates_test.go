package gates

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/api/common"
	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	"github.com/siderolabs/talos/pkg/machinery/client"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/emptypb"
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

	if len(r.Gates) != 2 {
		t.Errorf("gates: %+v", r.Gates)
	}
}

// A gate of a module's own is there although the policy doesn't list it.
func TestAlways(t *testing.T) {
	Always("busy", func(context.Context, *Checker) (string, error) { return "", errors.New("it's at it") })
	defer delete(always, "busy")

	r, err := Load(writeRollout(t, "gates: [{type: etcd}]"))
	if err != nil || len(r.Gates) != 2 || r.Gates[1].Name != "busy" {
		t.Fatalf("gates: %+v, %v", r, err)
	}

	if res := (&Checker{}).Check(t.Context(), r.Gates[1:]); res[0].OK || res[0].Detail != "it's at it" {
		t.Errorf("%+v", res)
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
		"nodes": {false, "these nodes aren't Ready: node-2"},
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

// etcd is Talos on the control planes, as far as etcd goes. Without members, one of them hasn't
// joined yet: Talos answers once it has.
type etcd struct {
	machineapi.UnimplementedMachineServiceServer

	members []*machineapi.EtcdStatus
}

func (e *etcd) EtcdStatus(ctx context.Context, _ *emptypb.Empty) (*machineapi.EtcdStatusResponse, error) {
	if e.members == nil {
		<-ctx.Done()

		return nil, ctx.Err()
	}

	return &machineapi.EtcdStatusResponse{Messages: e.members}, nil
}

func TestEtcd(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "talos.sock")

	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}

	machines := &etcd{}
	srv := grpc.NewServer()
	machineapi.RegisterMachineServiceServer(srv, machines)

	go srv.Serve(l)
	defer srv.Stop()

	talos, err := client.New(t.Context(), client.WithUnixSocket(socket), client.WithGRPCDialOptions(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	defer talos.Close()

	member := func(name string, status *machineapi.EtcdMemberStatus) *machineapi.EtcdStatus {
		return &machineapi.EtcdStatus{Metadata: &common.Metadata{Hostname: name}, MemberStatus: status}
	}
	one := member("node-1", &machineapi.EtcdMemberStatus{})

	for name, tc := range map[string]struct {
		members []*machineapi.EtcdStatus
		ok      bool
		detail  string
	}{
		"one still joins": {nil, false, "not every control plane answered in time"},
		"healthy":         {[]*machineapi.EtcdStatus{one, member("node-2", &machineapi.EtcdMemberStatus{})}, true, "2 of 2 members are healthy, so etcd stops while one of them restarts"},
		"one is missing":  {[]*machineapi.EtcdStatus{one}, false, "1 of 2 members are healthy: 1 of the control planes didn't answer"},
		"no leader": {[]*machineapi.EtcdStatus{one, member("node-2", &machineapi.EtcdMemberStatus{Errors: []string{"etcdserver: no leader"}})}, false,
			"1 of 2 members are healthy: node-2: etcdserver: no leader"},
		"no vote": {[]*machineapi.EtcdStatus{one, member("node-2", &machineapi.EtcdMemberStatus{IsLearner: true})}, false,
			"1 of 2 members are healthy: node-2: it's still catching up, and doesn't have a vote yet"},
	} {
		machines.members = tc.members
		c := &Checker{Talos: talos, ControlPlanes: []string{"192.0.2.11", "192.0.2.12"}, Timeout: 5 * time.Second}

		if tc.members == nil {
			c.Timeout = 100 * time.Millisecond
		}

		if r := c.Check(t.Context(), []Gate{{Name: "etcd", Type: TypeEtcd}}); r[0].OK != tc.ok || r[0].Detail != tc.detail {
			t.Errorf("%s: %+v, want %v and %q", name, r[0], tc.ok, tc.detail)
		}
	}
}
