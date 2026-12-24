// Copyright 2026 PostFinance AG
// SPDX-License-Identifier: MIT
//
// Adapted from topf (github.com/postfinance/topf, internal/topf/staticpods.go): the
// package and the doc comments changed. See NOTICE.

package rollout

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/siderolabs/talos/pkg/machinery/resources/k8s"
	corev1 "k8s.io/api/core/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
)

// staticPodsPending returns why the machine's static pods don't run their current
// manifests yet, or "" if they all do.
//
// Talos updates a StaticPod resource when its manifest changes (after an apply, say), but
// kubelet only picks the change up on its next poll of Talos's static pod server and
// restarts the pod then: tens of seconds later, while the machine still reports ready. A
// pod runs its current manifest once all its containers started after the manifest's
// last update, or if they still run long after it.
func staticPodsPending(ctx context.Context, st state.State) (string, error) {
	pods, err := safe.StateListAll[*k8s.StaticPod](ctx, st)
	if err != nil {
		return "", fmt.Errorf("couldn't list static pods: %w", err)
	}

	if pods.Len() == 0 {
		return "", nil
	}

	nodename, err := safe.StateGetByID[*k8s.Nodename](ctx, st, k8s.NodenameID)
	if err != nil {
		return "", fmt.Errorf("couldn't get nodename: %w", err)
	}

	var pending []string

	for pod := range pods.All() {
		var manifest corev1.Pod
		if err := k8sruntime.DefaultUnstructuredConverter.FromUnstructured(pod.TypedSpec().Pod, &manifest); err != nil {
			return "", fmt.Errorf("couldn't decode static pod %s: %w", pod.Metadata().ID(), err)
		}

		namespace := manifest.Namespace
		if namespace == "" {
			namespace = corev1.NamespaceDefault // kubelet's default
		}

		// kubelet names a static pod <name>-<nodename>
		id := fmt.Sprintf("%s/%s-%s", namespace, manifest.Name, nodename.TypedSpec().Nodename)

		status, err := safe.StateGetByID[*k8s.StaticPodStatus](ctx, st, id)
		if state.IsNotFoundError(err) {
			pending = append(pending, manifest.Name+": not started")

			continue
		}

		if err != nil {
			return "", fmt.Errorf("couldn't get static pod status %s: %w", id, err)
		}

		var podStatus corev1.PodStatus
		if err := k8sruntime.DefaultUnstructuredConverter.FromUnstructured(status.TypedSpec().PodStatus, &podStatus); err != nil {
			return "", fmt.Errorf("couldn't decode static pod status %s: %w", id, err)
		}

		if reason := staticPodPending(pod.Metadata().Updated(), time.Now(), &podStatus); reason != "" {
			pending = append(pending, manifest.Name+": "+reason)
		}
	}

	return strings.Join(pending, ", "), nil
}

// noticed is long enough for kubelet to stop a pod whose manifest has changed: it polls every
// 20 seconds, and a pod gets 30 to stop. One that still runs after that has this manifest
// already: Talos takes them away while etcd is unhealthy, and then the same ones come back.
const noticed = 2 * time.Minute

// staticPodPending returns why a static pod whose manifest was last updated at updated
// doesn't run it yet, or "" if it does.
func staticPodPending(updated, now time.Time, status *corev1.PodStatus) string {
	if status.Phase == corev1.PodSucceeded {
		return "" // ran to completion, like Talos's own readiness check
	}

	ready := false

	for _, c := range status.Conditions {
		if c.Type == corev1.PodReady {
			ready = c.Status == corev1.ConditionTrue
		}
	}

	if !ready {
		return "not ready"
	}

	if len(status.ContainerStatuses) == 0 {
		return "no containers"
	}

	// startedAt has second precision
	updated = updated.Truncate(time.Second)

	for _, c := range status.ContainerStatuses {
		if c.State.Running == nil {
			return c.Name + " not running"
		}

		if c.State.Running.StartedAt.Time.Before(updated) && now.Sub(updated) < noticed {
			return "waiting for kubelet to restart it with the updated manifest"
		}
	}

	return ""
}
