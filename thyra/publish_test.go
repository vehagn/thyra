package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/vehagn/thyra/thyra/api/mirror"
	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/state"
)

const testMachine = `apiVersion: thyroros.dev/v1alpha1
kind: Machine
metadata:
  name: node-1
spec:
  role: controlplane
  uuid: 1111-2222
  address: 192.0.2.11
  patches:
    - apiVersion: v1alpha1
      kind: HostnameConfig
      hostname: node-1 # kept
`

func testPublisher(t *testing.T) (*publisher, *dynfake.FakeDynamicClient, *kubefake.Clientset, string) {
	t.Helper()

	root := t.TempDir()
	if _, err := scaffold.Write(root, scaffold.Values{Name: "lab", TalosVersion: "v1.14.7", Arch: "amd64",
		EnrolmentURL: "https://192.0.2.2:8443", TalosPath: "talos"}); err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(root, "talos")
	if err := os.WriteFile(filepath.Join(dir, "machines", "node-1.yaml"), []byte(testMachine), 0o600); err != nil {
		t.Fatal(err)
	}

	scheme := runtime.NewScheme()
	dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
		gvrClusters: "ClusterList", gvrMachines: "MachineList", gvrRolloutPolicies: "RolloutPolicyList",
	})
	dyn.PrependReactor("patch", "*", applyReactor(dyn))
	kube := kubefake.NewClientset()

	p := newPublisher(dyn, kube, slog.New(slog.NewTextHandler(testWriter{t}, nil)))
	now := time.Date(2026, 12, 12, 20, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return now }

	return p, dyn, kube, dir
}

func TestPublisherSpecsAndStatus(t *testing.T) {
	p, dyn, kube, dir := testPublisher(t)
	ctx := context.Background()

	p.specs(ctx, dir, "abc123")

	m, err := dyn.Resource(gvrMachines).Get(ctx, "node-1", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("machine not published: %v", err)
	}

	if m.GetLabels()[labelManagedBy] != mirror.ManagedBy || m.GetAnnotations()[annotCommit] != "abc123" {
		t.Errorf("labels %v, annotations %v", m.GetLabels(), m.GetAnnotations())
	}

	patches, _, _ := unstructured.NestedSlice(m.Object, "spec", "patches")
	if len(patches) != 1 || patches[0].(map[string]any)["hostname"] != "node-1" {
		t.Errorf("patches: %v", patches)
	}

	if _, err := dyn.Resource(gvrClusters).Get(ctx, "lab", metav1.GetOptions{}); err != nil {
		t.Fatalf("cluster not published: %v", err)
	}

	pl := &plan.Plan{Hash: "abc123", Phase: state.PhaseIdle, Machines: []plan.Machine{{Name: "node-1", Action: plan.ActionNone}}}
	p.status(ctx, view{plan: pl, enrolment: map[string]string{"1111-2222": "enrolled"}})

	c, _ := dyn.Resource(gvrClusters).Get(ctx, "lab", metav1.GetOptions{})
	conds, _, _ := unstructured.NestedSlice(c.Object, "status", "conditions")

	if len(conds) != 3 || conds[0].(map[string]any)["status"] != "True" {
		t.Errorf("cluster conditions: %v", conds)
	}

	m, _ = dyn.Resource(gvrMachines).Get(ctx, "node-1", metav1.GetOptions{})
	if e, _, _ := unstructured.NestedString(m.Object, "status", "enrolment"); e != "enrolled" {
		t.Errorf("machine status: %v", m.Object["status"])
	}

	// A machine gone from the commit goes from the mirror too.
	os.Remove(filepath.Join(dir, "machines", "node-1.yaml"))
	p.specs(ctx, dir, "def456")

	if _, err := dyn.Resource(gvrMachines).Get(ctx, "node-1", metav1.GetOptions{}); err == nil {
		t.Error("node-1 should be pruned")
	}

	// A new head is an Event on the Cluster.
	p.status(ctx, view{plan: &plan.Plan{Hash: "def456", Phase: state.PhaseWaitingForSync, Subject: "more"}})

	evs, _ := kube.CoreV1().Events(eventNamespace).List(ctx, metav1.ListOptions{})
	if len(evs.Items) != 1 || evs.Items[0].Reason != "NewCommit" {
		t.Errorf("events: %+v", evs.Items)
	}
}

func TestConditionsKeepTransitionTime(t *testing.T) {
	p, _, _, _ := testPublisher(t)

	first := p.conditions("Cluster/lab", clusterConditions(state.PhaseIdle, ""))
	later := p.now().Add(time.Hour)
	p.now = func() time.Time { return later }

	same := p.conditions("Cluster/lab", clusterConditions(state.PhaseDone, ""))
	if !same[0].LastTransitionTime.Equal(&first[0].LastTransitionTime) {
		t.Error("Ready stayed True: its transition time should stay")
	}

	changed := p.conditions("Cluster/lab", clusterConditions(state.PhaseWaitingForSync, ""))
	if changed[0].LastTransitionTime.Time != later.Truncate(time.Second) {
		t.Error("Ready went False: its transition time should be now")
	}
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(b []byte) (int, error) {
	w.t.Log(string(b))

	return len(b), nil
}

// applyReactor stands in for server-side apply, which the fake dynamic client lacks for
// custom kinds: create, or replace the spec and metadata, or set the status.
func applyReactor(dyn *dynfake.FakeDynamicClient) k8stesting.ReactionFunc {
	return func(action k8stesting.Action) (bool, runtime.Object, error) {
		pa, ok := action.(k8stesting.PatchAction)
		if !ok || pa.GetPatchType() != types.ApplyPatchType {
			return false, nil, nil
		}

		obj := &unstructured.Unstructured{}
		if err := json.Unmarshal(pa.GetPatch(), &obj.Object); err != nil {
			return true, nil, err
		}

		gvr, tr := pa.GetResource(), dyn.Tracker()

		old, err := tr.Get(gvr, "", pa.GetName())
		if err != nil {
			if pa.GetSubresource() == "status" {
				return true, nil, err
			}

			obj.SetUID(types.UID("uid-" + pa.GetName()))
			obj.SetGeneration(1)

			return true, obj, tr.Create(gvr, obj, "")
		}

		cur := old.(*unstructured.Unstructured).DeepCopy()
		if pa.GetSubresource() == "status" {
			cur.Object["status"] = obj.Object["status"]
		} else {
			cur.Object["spec"] = obj.Object["spec"]
			cur.SetLabels(obj.GetLabels())
			cur.SetAnnotations(obj.GetAnnotations())
		}

		return true, cur, tr.Update(gvr, cur, "")
	}
}
