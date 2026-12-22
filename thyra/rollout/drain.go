package rollout

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

// errNoNode means Kubernetes has no node by that name: nothing to drain.
var errNoNode = errors.New("no such Kubernetes node")

// Drain cordons a node and evicts its pods, for up to timeout. It reports false for a
// machine that isn't a Kubernetes node: there is nothing to drain then.
func (r *Runner) Drain(ctx context.Context, node string, timeout time.Duration) (bool, error) {
	log := r.log().With("machine", node)

	if r.Kube == nil {
		return false, fmt.Errorf("couldn't drain %s: there's no access to Kubernetes", node)
	}

	switch err := cordon(ctx, r.Kube, node, true); {
	case errors.Is(err, errNoNode):
		log.Info("isn't a Kubernetes node yet, so there's nothing to drain")

		return false, nil
	case err != nil:
		return false, fmt.Errorf("couldn't cordon %s: %w", node, err)
	}

	if err := drain(ctx, r.Kube, node, timeout, r.interval()); err != nil {
		return true, err
	}

	log.Info("drained")

	return true, nil
}

// cordon marks a node (un)schedulable.
func cordon(ctx context.Context, kube kubernetes.Interface, node string, unschedulable bool) error {
	patch := fmt.Appendf(nil, `{"spec":{"unschedulable":%t}}`, unschedulable)

	_, err := kube.CoreV1().Nodes().Patch(ctx, node, types.StrategicMergePatchType, patch, metav1.PatchOptions{})
	if apierrors.IsNotFound(err) {
		return errNoNode
	}

	return err
}

// drain evicts every pod on the node that something else would put back: not those of
// DaemonSets, not static (mirror) pods, not finished ones. It goes through the Eviction
// API, so PodDisruptionBudgets hold it back, and retries until the timeout.
func drain(ctx context.Context, kube kubernetes.Interface, node string, timeout, interval time.Duration) error {
	deadline := time.Now().Add(timeout)

	for {
		pods, err := kube.CoreV1().Pods("").List(ctx, metav1.ListOptions{
			FieldSelector: fields.OneTermEqualSelector("spec.nodeName", node).String(),
		})
		if err != nil {
			return err
		}

		var waiting []string

		for _, p := range pods.Items {
			if p.Spec.NodeName != node || !evictable(&p) {
				continue
			}

			waiting = append(waiting, p.Namespace+"/"+p.Name)

			if p.DeletionTimestamp != nil {
				continue
			}

			err := kube.PolicyV1().Evictions(p.Namespace).Evict(ctx, &policyv1.Eviction{
				ObjectMeta: metav1.ObjectMeta{Name: p.Name, Namespace: p.Namespace},
			})

			switch {
			case err == nil, apierrors.IsNotFound(err), apierrors.IsTooManyRequests(err):
				// gone, or a disruption budget says not yet: look again next round
			default:
				return fmt.Errorf("couldn't evict %s/%s: %w", p.Namespace, p.Name, err)
			}
		}

		if len(waiting) == 0 {
			return nil
		}

		if time.Now().After(deadline) {
			return fmt.Errorf("couldn't drain %s in %s. It still has %s", node, timeout, strings.Join(waiting, ", "))
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

func evictable(p *corev1.Pod) bool {
	if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
		return false
	}

	if _, mirror := p.Annotations[corev1.MirrorPodAnnotationKey]; mirror {
		return false
	}

	for _, o := range p.OwnerReferences {
		if o.Kind == "DaemonSet" {
			return false
		}
	}

	return true
}
