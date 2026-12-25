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

// Drain cordons a node and evicts its pods, for up to timeout. It reports whether the node is
// cordoned now by its doing: not one that Kubernetes doesn't have, nor one that somebody had
// cordoned before, which is theirs to uncordon. When the drain fails, pods may run there again.
func (r *Runner) Drain(ctx context.Context, node string, timeout time.Duration) (bool, error) {
	log := r.log().With("machine", node)

	if r.Kube == nil {
		return false, fmt.Errorf("couldn't drain %s, since we don't have access to Kubernetes", node)
	}

	n, err := r.Kube.CoreV1().Nodes().Get(ctx, node, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		log.Info("isn't a Kubernetes node yet, so there's nothing to drain")

		return false, nil
	}

	ours := err == nil && !n.Spec.Unschedulable
	if ours {
		err = cordon(ctx, r.Kube, node, true)
	}

	if err != nil {
		return false, fmt.Errorf("couldn't cordon %s: %w", node, err)
	}

	if err := drain(ctx, r.Kube, node, timeout, r.interval()); err != nil {
		if ours {
			if still := r.Uncordon(ctx, node); still != nil {
				return true, fmt.Errorf("%w. It's still cordoned, since Kubernetes doesn't answer (%w)", err, still)
			}
		}

		return false, err
	}

	log.Info("drained")

	return ours, nil
}

// Uncordon lets pods run on a node again, also when ctx has ended: that may be why a drain
// stopped.
func (r *Runner) Uncordon(ctx context.Context, node string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()

	return cordon(ctx, r.Kube, node, false)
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
//
// Only the pods that are there from the start have to go. One that comes to a cordoned node tolerates
// that, as tuppr's does, and would come back every time it's evicted.
func drain(ctx context.Context, kube kubernetes.Interface, node string, timeout, interval time.Duration) error {
	deadline := time.Now().Add(timeout)

	var there map[types.UID]bool

	for {
		pods, err := kube.CoreV1().Pods("").List(ctx, metav1.ListOptions{
			FieldSelector: fields.OneTermEqualSelector("spec.nodeName", node).String(),
		})
		if err != nil {
			return err
		}

		if there == nil {
			there = map[types.UID]bool{}
			for _, p := range pods.Items {
				there[p.UID] = true
			}
		}

		var waiting []string

		for _, p := range pods.Items {
			if p.Spec.NodeName != node || !there[p.UID] || !evictable(&p) {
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
			return fmt.Errorf("couldn't drain %s within %s. These pods are still running: %s", node, timeout, strings.Join(waiting, ", "))
		}

		if err := Sleep(ctx, interval); err != nil {
			return err
		}
	}
}

// Bare are the pods on a node that a drain evicts for good, since nothing recreates them elsewhere.
func (r *Runner) Bare(ctx context.Context, node string) ([]string, error) {
	if r.Kube == nil {
		return nil, errors.New("we don't have access to Kubernetes")
	}

	pods, err := r.Kube.CoreV1().Pods("").List(ctx, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("spec.nodeName", node).String(),
	})
	if err != nil {
		return nil, err
	}

	var bare []string

	for _, p := range pods.Items {
		if p.Spec.NodeName == node && evictable(&p) && metav1.GetControllerOf(&p) == nil {
			bare = append(bare, p.Namespace+"/"+p.Name)
		}
	}

	return bare, nil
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
