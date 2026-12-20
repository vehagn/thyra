package render

import (
	"fmt"
	"sort"
	"strings"

	"github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/constants"
)

// DefaultKubernetesVersion is the Kubernetes a Cluster without spec.kubernetesVersion
// gets: the one the Talos library Thyra is built with ships, so it moves with Thyra's
// releases. thyra init writes it into cluster.yaml so that it doesn't.
func DefaultKubernetesVersion() string { return "v" + constants.DefaultKubernetesVersion }

// EffectiveKubernetesVersion is the Kubernetes a Cluster's new machines get, with a v.
func (c Cluster) EffectiveKubernetesVersion() string {
	if c.KubernetesVersion == "" {
		return DefaultKubernetesVersion()
	}

	return "v" + strings.TrimPrefix(c.KubernetesVersion, "v")
}

// KubernetesVersion is the Kubernetes a machine config runs, with a v: the tag of its
// kubelet image and, on a control plane, of the API server, controller manager and
// scheduler too. They differ half way through a Kubernetes upgrade (the API servers move
// first, the kubelets last), and then it says which runs what.
func KubernetesVersion(cfg config.Config) (string, error) {
	images := map[string]string{}

	if k := cfg.K8sKubeletConfig(); k != nil {
		images["kubelet"] = k.Image()
	}

	if cfg.Machine() != nil && cfg.Machine().Type().IsControlPlane() {
		if c := cfg.K8sAPIServerConfig(); c != nil {
			images["kube-apiserver"] = c.Image()
		}

		if c := cfg.K8sControllerManagerConfig(); c != nil {
			images["kube-controller-manager"] = c.Image()
		}

		if c := cfg.K8sSchedulerConfig(); c != nil {
			images["kube-scheduler"] = c.Image()
		}
	}

	versions := map[string][]string{}

	for name, image := range images {
		if tag := ImageTag(image); tag != "" {
			versions[tag] = append(versions[tag], name)
		}
	}

	switch len(versions) {
	case 0:
		return "", fmt.Errorf("no Kubernetes image with a version tag in the config")
	case 1:
		for v := range versions {
			return "v" + strings.TrimPrefix(v, "v"), nil
		}
	}

	var parts []string

	for v, names := range versions {
		sort.Strings(names)
		parts = append(parts, strings.Join(names, ", ")+" "+v)
	}

	sort.Strings(parts)

	return "", fmt.Errorf("Kubernetes is half way through an upgrade here (%s)", strings.Join(parts, "; "))
}

// ImageTag is an image reference's tag, without a digest: v1.35.0 of
// registry.k8s.io/kube-apiserver:v1.35.0, empty if it has none.
func ImageTag(ref string) string {
	ref, _, _ = strings.Cut(ref, "@")

	slash := strings.LastIndex(ref, "/")
	if colon := strings.LastIndex(ref, ":"); colon > slash {
		return ref[colon+1:]
	}

	return ""
}

// ImageRepository is an image reference without its tag and digest:
// factory.talos.dev/metal-installer/<id> of factory.talos.dev/metal-installer/<id>:v1.15.0.
// A registry's port is kept.
func ImageRepository(ref string) string {
	ref, _, _ = strings.Cut(ref, "@")

	slash := strings.LastIndex(ref, "/")
	if colon := strings.LastIndex(ref, ":"); colon > slash {
		return ref[:colon]
	}

	return ref
}
