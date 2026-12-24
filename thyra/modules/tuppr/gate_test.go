package tuppr

import (
	"context"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/vehagn/thyra/thyra/gates"
)

func upgrade(kind, name, phase string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "tuppr.home-operations.com/v1alpha1",
		"kind":       kind,
		"metadata":   map[string]any{"name": name},
		"status":     map[string]any{"phase": phase},
	}}
}

func dynamicClient(objs ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		upgrades[0]: "TalosUpgradeList",
		upgrades[1]: "KubernetesUpgradeList",
	}, objs...)
}

func TestGate(t *testing.T) {
	ctx := context.Background()
	ask := []gates.Gate{{Name: "tuppr", Type: "tuppr"}}
	idle := fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}})

	for name, tc := range map[string]struct {
		dyn  *dynamicfake.FakeDynamicClient
		kube *fake.Clientset
		ok   bool
		want string
	}{
		"done":            {dynamicClient(upgrade("TalosUpgrade", "cluster", "Completed"), upgrade("KubernetesUpgrade", "kubernetes", "Pending")), idle, true, "tuppr isn't upgrading anything"},
		"health checking": {dynamicClient(upgrade("TalosUpgrade", "cluster", "HealthChecking")), idle, true, "tuppr isn't upgrading anything"},
		"rebooting":       {dynamicClient(upgrade("TalosUpgrade", "cluster", "Rebooting")), idle, false, "TalosUpgrade cluster is Rebooting"},
		"kubernetes":      {dynamicClient(upgrade("KubernetesUpgrade", "kubernetes", "Upgrading")), idle, false, "KubernetesUpgrade kubernetes is Upgrading"},
		"labelled node": {dynamicClient(), fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name: "node-2", Labels: map[string]string{UpgradingLabel: "true"}}}), false, "node-2 is being upgraded"},
	} {
		res := (&gates.Checker{Kube: tc.kube, Dynamic: tc.dyn}).Check(ctx, ask)
		if res[0].OK != tc.ok || !strings.Contains(res[0].Detail, tc.want) {
			t.Errorf("%s: %+v, want ok=%v and %q", name, res[0], tc.ok, tc.want)
		}
	}

	if names, err := TalosUpgrades(ctx, dynamicClient(upgrade("TalosUpgrade", "cluster", "Completed"), upgrade("KubernetesUpgrade", "kubernetes", ""))); err != nil ||
		!slices.Equal(names, []string{"cluster"}) {
		t.Errorf("TalosUpgrades %q, %v", names, err)
	}

	// Without tuppr's CRDs the gate passes.
	dyn := dynamicClient()
	dyn.PrependReactor("list", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewNotFound(schema.GroupResource{Group: "tuppr.home-operations.com"}, "")
	})

	res := (&gates.Checker{Kube: idle, Dynamic: dyn}).Check(ctx, ask)
	if !res[0].OK || res[0].Detail != "tuppr isn't installed" {
		t.Errorf("without tuppr: %+v", res[0])
	}

	if names, err := TalosUpgrades(ctx, dyn); err != nil || len(names) != 0 {
		t.Errorf("TalosUpgrades without tuppr: %q, %v", names, err)
	}
}
