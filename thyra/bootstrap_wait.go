package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/vehagn/thyra/thyra/gates"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/workspace"
)

// errStop, wrapped in a check's error, ends a poll at once: waiting longer won't help.
var errStop = errors.New("giving up")

// poll calls check every interval until it reports done, the timeout passes or ctx ends.
// what names the wait in messages; check's error is shown when it changes.
func poll(ctx context.Context, what string, timeout, interval time.Duration, check func(context.Context) (bool, error)) error {
	deadline := time.Now().Add(timeout)
	last := ""
	s := begin("%s %s", ui.style(styleDim, "Waiting:"), what)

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
			s.update("%s %s %s", ui.style(styleDim, "Waiting:"), what, ui.style(styleDim, "("+truncate(last, 60)+")"))
		}

		if time.Now().After(deadline) {
			s.fail("%s", what)

			return fmt.Errorf("gave up after %s. We were waiting for this: %s (%s)", shortly(timeout), what, orDefault(last, "not yet"))
		}

		select {
		case <-ctx.Done():
			s.end()

			return ctx.Err()
		case <-time.After(interval):
		}
	}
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

// waitNodes waits until Kubernetes answers and has a node for each machine named: a Ready
// one, if ready.
func waitNodes(ctx context.Context, kube kubernetes.Interface, machines []string, ready bool, timeout time.Duration) error {
	what := plural(len(machines), "has", "have") + " joined Kubernetes"
	if ready {
		what = plural(len(machines), "is", "are") + " Ready in Kubernetes"
	}

	return poll(ctx, strings.Join(machines, ", ")+" "+what, timeout, 10*time.Second, func(ctx context.Context) (bool, error) {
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
	return poll(ctx, "Kubernetes hears from every machine again", timeout, 10*time.Second, func(ctx context.Context) (bool, error) {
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

// waitEtcd waits until etcd runs on every control plane. Those after the first join it by
// themselves, and that can take longer than it takes their nodes to be Ready.
func waitEtcd(ctx context.Context, checker rollout.Gates, timeout time.Duration) error {
	return poll(ctx, "etcd runs on every control plane", timeout, 10*time.Second, func(ctx context.Context) (bool, error) {
		err := etcdHealthy(ctx, checker)

		return err == nil, err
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
