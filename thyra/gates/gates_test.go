package gates

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	"github.com/siderolabs/talos/pkg/machinery/client"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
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
	before := kinds
	defer func() { kinds = before }()

	Add(Kind{Type: "busy", Always: true, Check: func(context.Context, *Checker, Gate) (string, error) { return "", errors.New("it's at it") }})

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
		ControlPlaneNodes: []string{"192.0.2.11"},
		Kube:              fake.NewSimpleClientset(node("node-1", corev1.ConditionTrue), node("node-2", corev1.ConditionFalse)),
		Dynamic:           dyn,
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

// etcd is Talos on the control plane nodes, as far as etcd goes: statuses by address. One without hasn't
// joined yet, and Talos answers once it has.
type etcd struct {
	machineapi.UnimplementedMachineServiceServer

	statuses map[string]*machineapi.EtcdMemberStatus
	members  []*machineapi.EtcdMember
}

func (e *etcd) EtcdStatus(ctx context.Context, _ *emptypb.Empty) (*machineapi.EtcdStatusResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)

	status := e.statuses[strings.Join(md.Get("node"), ",")]
	if status == nil {
		<-ctx.Done()

		return nil, ctx.Err()
	}

	return &machineapi.EtcdStatusResponse{Messages: []*machineapi.EtcdStatus{{MemberStatus: status}}}, nil
}

func (e *etcd) EtcdMemberList(context.Context, *machineapi.EtcdMemberListRequest) (*machineapi.EtcdMemberListResponse, error) {
	return &machineapi.EtcdMemberListResponse{Messages: []*machineapi.EtcdMembers{{Members: e.members}}}, nil
}

func TestEtcd(t *testing.T) {
	const cp1, cp2 = "192.0.2.11", "192.0.2.12"

	member := func(id uint64, name string) *machineapi.EtcdMember {
		return &machineapi.EtcdMember{Id: id, Hostname: name}
	}
	one, two := &machineapi.EtcdMemberStatus{MemberId: 1}, &machineapi.EtcdMemberStatus{MemberId: 2}
	members := []*machineapi.EtcdMember{member(1, "node-1"), member(2, "node-2")}
	gone := append(slices.Clone(members), member(0xab, "node-3"))

	for name, tc := range map[string]struct {
		second  *machineapi.EtcdMemberStatus
		members []*machineapi.EtcdMember
		all, ok bool
		detail  string
	}{
		"one still joins": {nil, members[:1], true, false, "1 of 2 members are healthy: 192.0.2.12: it didn't answer in time"},
		"healthy":         {two, members, true, true, "2 of 2 members are healthy, so etcd stops while one of them restarts"},
		"no leader": {&machineapi.EtcdMemberStatus{MemberId: 2, Errors: []string{"etcdserver: no leader"}}, members, true, false,
			"1 of 2 members are healthy: node-2: etcdserver: no leader"},
		"no vote": {&machineapi.EtcdMemberStatus{MemberId: 2, IsLearner: true}, members, true, false,
			"1 of 2 members are healthy: node-2: it's still catching up, and doesn't have a vote yet"},
		"one that isn't in git": {two, gone, true, false, "etcd has 3 members, but there are only 2 control plane nodes in git, so node-3 (00000000000000ab) shouldn't be there. " +
			"If it's gone for good, take it out with talosctl etcd remove-member <ID>"},
		"one that we leave out": {two, gone, false, true, "2 of 2 members are healthy, so etcd stops while one of them restarts"},
	} {
		t.Run(name, func(t *testing.T) {
			statuses := map[string]*machineapi.EtcdMemberStatus{cp1: one}
			if tc.second != nil {
				statuses[cp2] = tc.second
			}

			c := &Checker{Talos: serve(t, &etcd{statuses: statuses, members: tc.members}), ControlPlaneNodes: []string{cp1, cp2}, All: tc.all, Timeout: 5 * time.Second}
			if tc.second == nil {
				c.Timeout = 500 * time.Millisecond
			}

			if r := c.Check(t.Context(), []Gate{{Name: "etcd", Type: TypeEtcd}}); r[0].OK != tc.ok || r[0].Detail != tc.detail {
				t.Errorf("%+v, want %v and %q", r[0], tc.ok, tc.detail)
			}
		})
	}
}

// serve is a client for the machines.
func serve(t *testing.T, machines machineapi.MachineServiceServer) *client.Client {
	t.Helper()

	socket := filepath.Join(t.TempDir(), "s") // macOS only takes about 100 characters

	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}

	srv := grpc.NewServer()
	machineapi.RegisterMachineServiceServer(srv, machines)

	go srv.Serve(l)

	t.Cleanup(srv.Stop)

	talos, err := client.New(t.Context(), client.WithUnixSocket(socket), client.WithGRPCDialOptions(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { talos.Close() })

	return talos
}
