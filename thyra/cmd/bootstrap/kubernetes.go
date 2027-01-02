package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/vehagn/thyra/thyra/gates"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/ui"
)

// waitNodes waits until Kubernetes answers and has a node for each machine named: a Ready
// one, if ready.
func waitNodes(ctx context.Context, kube kubernetes.Interface, machines []string, ready bool, timeout time.Duration) error {
	what := ui.Plural(len(machines), "has", "have") + " joined Kubernetes"
	if ready {
		what = ui.Plural(len(machines), "is", "are") + " Ready in Kubernetes"
	}

	return ui.Poll(ctx, strings.Join(machines, ", ")+" "+what, timeout, 10*time.Second, func(ctx context.Context) (bool, error) {
		nodes, err := kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
		if err != nil {
			return false, err
		}

		missing := slices.DeleteFunc(slices.Clone(machines), func(name string) bool {
			return slices.ContainsFunc(nodes.Items, func(n corev1.Node) bool { return n.Name == name && (!ready || gates.NodeReady(&n)) })
		})

		return len(missing) == 0, errors.New("not yet: " + strings.Join(missing, ", "))
	})
}

// waitBack waits until each machine has told Kubernetes about itself since it booted. A snapshot of
// etcd has every node as it was then, most likely Ready.
func waitBack(ctx context.Context, runner *rollout.Runner, machines []render.Machine, timeout time.Duration) error {
	return ui.Poll(ctx, "Kubernetes hears from every machine again", timeout, 10*time.Second, func(ctx context.Context) (bool, error) {
		for _, m := range machines {
			node, _, err := rollout.Reach(ctx, runner.Machines, m)
			if err != nil {
				return false, err
			}

			boot, err := node.BootID(ctx)
			node.Close()

			if err != nil {
				return false, fmt.Errorf("%s: %w", m.Name, err)
			}

			n, err := runner.Kube.CoreV1().Nodes().Get(ctx, m.Name, metav1.GetOptions{})
			if err != nil {
				return false, err
			}

			if n.Status.NodeInfo.BootID != strings.TrimSpace(boot) {
				return false, errors.New("not yet: " + m.Name)
			}
		}

		return true, nil
	})
}

// waitEtcd waits until etcd runs on every control plane node. Those after the first join it by
// themselves, and that can take longer than it takes their nodes to be Ready.
func waitEtcd(ctx context.Context, checker rollout.Gates, timeout time.Duration) error {
	return ui.Poll(ctx, "etcd runs on every control plane node", timeout, 10*time.Second, func(ctx context.Context) (bool, error) {
		err := etcdHealthy(ctx, checker)

		return err == nil, err
	})
}

// etcdHealthy asks each control plane node for its etcd member, and says what is wrong.
func etcdHealthy(ctx context.Context, checker rollout.Gates) error {
	results := checker.Check(ctx, []gates.Gate{{Name: gates.TypeEtcd, Type: gates.TypeEtcd}})
	if gates.AllOK(results) {
		return nil
	}

	return errors.New(strings.TrimPrefix(gates.Failing(results), gates.TypeEtcd+": "))
}
