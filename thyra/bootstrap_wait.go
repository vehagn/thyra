package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/workspace"
)

func loadBundle(file string) (*secrets.Bundle, error) {
	return secrets.LoadBundle(file)
}

// errStop, wrapped in a check's error, ends a poll at once: waiting longer won't help.
var errStop = errors.New("giving up")

// poll calls check every interval until it reports done, the timeout passes or ctx ends.
// what names the wait in messages; check's error is shown when it changes.
func poll(ctx context.Context, what string, timeout, interval time.Duration, check func(context.Context) (bool, error)) error {
	deadline := time.Now().Add(timeout)
	last := ""
	s := begin("%s %s", ui.style(styleDim, "waiting:"), what)

	for {
		callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		done, err := check(callCtx)
		cancel()

		if done {
			s.succeed("%s", what)

			return nil
		}

		if errors.Is(err, errStop) {
			s.fail("%s", what)

			return err
		}

		if err != nil && err.Error() != last {
			last = err.Error()
			s.update("%s %s %s", ui.style(styleDim, "waiting:"), what, ui.style(styleDim, "("+truncate(last, 60)+")"))
		}

		if time.Now().After(deadline) {
			s.fail("%s", what)

			return fmt.Errorf("gave up waiting for %s after %s: %s", what, timeout, orDefault(last, "not yet"))
		}

		select {
		case <-ctx.Done():
			s.end()

			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

// waitTalos waits until every machine answers on the Talos API with the cluster's own
// certificates: it has fetched its config, installed and rebooted.
func waitTalos(ctx context.Context, bundle *secrets.Bundle, inv *render.Inventory, timeout time.Duration) error {
	cfg, err := rollout.AdminTalosConfig(bundle, inv.ControlPlaneAddresses())
	if err != nil {
		return err
	}

	machines := &rollout.TalosMachines{Config: cfg}

	for _, m := range inv.Machines {
		if m.Address == "" {
			return fmt.Errorf("%s has no address in its Machine", m.Name)
		}

		addr := m.Address

		err := poll(ctx, m.Name+" installed and answers on the Talos API", timeout, 10*time.Second, func(ctx context.Context) (bool, error) {
			node, err := machines.Node(ctx, addr)
			if err != nil {
				return false, err
			}
			defer node.Close()

			_, err = node.Version(ctx)

			return err == nil, err
		})
		if err != nil {
			return err
		}
	}

	return nil
}

// adminKube is a cluster-admin client minted from the bundle for an hour.
func adminKube(bundle *secrets.Bundle, inv *render.Inventory) (kubernetes.Interface, error) {
	rc, err := rollout.AdminKubeConfigFor(bundle, inv.Cluster.Endpoint, time.Hour)
	if err != nil {
		return nil, err
	}

	rc.Timeout = 30 * time.Second

	return kubernetes.NewForConfig(rc)
}

// waitNodes waits until Kubernetes answers and every machine is a node, Ready or not.
func waitNodes(ctx context.Context, bundle *secrets.Bundle, inv *render.Inventory, timeout time.Duration) error {
	kube, err := adminKube(bundle, inv)
	if err != nil {
		return err
	}

	return poll(ctx, fmt.Sprintf("Kubernetes answers and has its %d node(s)", len(inv.Machines)), timeout, 10*time.Second,
		func(ctx context.Context) (bool, error) {
			nodes, err := kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
			if err != nil {
				return false, err
			}

			if len(nodes.Items) < len(inv.Machines) {
				return false, fmt.Errorf("%d of %d nodes", len(nodes.Items), len(inv.Machines))
			}

			return true, nil
		})
}

// waitKubernetes waits until every machine is a Ready node.
func waitKubernetes(ctx context.Context, bundle *secrets.Bundle, inv *render.Inventory, timeout time.Duration) error {
	kube, err := adminKube(bundle, inv)
	if err != nil {
		return err
	}

	return poll(ctx, fmt.Sprintf("Kubernetes answers and its %d node(s) are Ready", len(inv.Machines)), timeout, 10*time.Second,
		func(ctx context.Context) (bool, error) {
			nodes, err := kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
			if err != nil {
				return false, err
			}

			ready := 0

			for _, n := range nodes.Items {
				for _, c := range n.Status.Conditions {
					if c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue {
						ready++
					}
				}
			}

			if ready < len(inv.Machines) {
				return false, fmt.Errorf("%d of %d nodes Ready", ready, len(inv.Machines))
			}

			return true, nil
		})
}

// hasFlux reports whether the repository starts Flux: from the bootstrap folder, or from
// Talos config as thyra init wrote it before.
func hasFlux(w *workspace.Workspace) bool {
	return fileExists(filepath.Join(w.Root, scaffold.BootstrapPath, "20-flux.yaml")) ||
		fileExists(filepath.Join(w.ClusterDir(), "controlplane", "flux-instance.yaml"))
}

// fluxSecret gives Flux read access to a private repository: the Secret its FluxInstance
// names, from .thyra/repo-token. Nothing to do without Flux or a token.
func (b *bootstrapper) fluxSecret(ctx context.Context, bundle *secrets.Bundle) error {
	token, err := b.w.ReadSecret(workspace.RepoToken)
	if errors.Is(err, os.ErrNotExist) || token == "" {
		return nil
	}

	if err != nil {
		return err
	}

	if !hasFlux(b.w) {
		return nil
	}

	kube, err := adminKube(bundle, b.inv)
	if err != nil {
		return err
	}

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "flux-system"}}
	if _, err := kube.CoreV1().Namespaces().Create(ctx, ns, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "flux-system", Namespace: "flux-system"},
		StringData: map[string]string{"username": env("THYRA_REPO_USER", "git"), "password": token},
	}

	_, err = kube.CoreV1().Secrets("flux-system").Create(ctx, secret, metav1.CreateOptions{})

	switch {
	case apierrors.IsAlreadyExists(err):
		_, err = kube.CoreV1().Secrets("flux-system").Update(ctx, secret, metav1.UpdateOptions{})
	case err != nil:
		return err
	}

	if err == nil {
		item("flux-system/flux-system", "Flux's read access to the repository (from .thyra/repo-token)")
	}

	return err
}
