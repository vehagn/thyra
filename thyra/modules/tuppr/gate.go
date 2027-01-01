package tuppr

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/vehagn/thyra/thyra/gates"
)

// Thyra never changes a machine while tuppr drains, upgrades or reboots one.
func init() { gates.Add(gates.Kind{Type: Name, Always: true, Check: gate}) }

// tuppr's API: its upgrades are cluster-scoped, and it labels each node while it upgrades
// it (github.com/home-operations/tuppr).
var (
	upgrades = []schema.GroupVersionResource{
		{Group: "tuppr.home-operations.com", Version: "v1alpha1", Resource: "talosupgrades"},
		{Group: "tuppr.home-operations.com", Version: "v1alpha1", Resource: "kubernetesupgrades"},
	}
	// inFlight are the phases in which tuppr has a node out of service: hooks,
	// drain, upgrade and reboot. Not HealthChecking: that only waits, between nodes too.
	inFlight = []string{"PreHook", "Draining", "Upgrading", "Rebooting", "PostHook"}
)

// UpgradingLabel is on a node while tuppr upgrades it.
const UpgradingLabel = "tuppr.home-operations.com/upgrading"

// gate says if tuppr has a machine in flight. It passes where tuppr isn't installed.
func gate(ctx context.Context, c *gates.Checker, _ gates.Gate) (string, error) {
	if c.Dynamic == nil || c.Kube == nil {
		return "", gates.ErrNoKubernetes
	}

	var busy []string

	installed := false

	for _, gvr := range upgrades {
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
			if slices.Contains(inFlight, phase) {
				busy = append(busy, fmt.Sprintf("%s %s is %s", u.GetKind(), u.GetName(), phase))
			}
		}
	}

	nodes, err := c.Kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: UpgradingLabel})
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

	return "tuppr isn't upgrading anything", nil
}

// TalosUpgrades are the names of those in the cluster. tuppr moves the machines to the version that
// one has, so nobody else can upgrade Talos as well.
func TalosUpgrades(ctx context.Context, kube dynamic.Interface) ([]string, error) {
	list, err := kube.Resource(upgrades[0]).List(ctx, metav1.ListOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}

		return nil, err
	}

	names := make([]string, len(list.Items))
	for i, u := range list.Items {
		names[i] = u.GetName()
	}

	return names, nil
}
