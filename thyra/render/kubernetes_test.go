package render

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestImageTagAndRepository(t *testing.T) {
	for ref, want := range map[string][2]string{
		"registry.k8s.io/kube-apiserver:v1.35.0":           {"registry.k8s.io/kube-apiserver", "v1.35.0"},
		"zot.lan:5000/talos/installer:v1.15.0":             {"zot.lan:5000/talos/installer", "v1.15.0"},
		"zot.lan:5000/talos/installer":                     {"zot.lan:5000/talos/installer", ""},
		"ghcr.io/siderolabs/kubelet:v1.35.0@sha256:abcdef": {"ghcr.io/siderolabs/kubelet", "v1.35.0"},
	} {
		if r, tag := ImageRepository(ref), ImageTag(ref); r != want[0] || tag != want[1] {
			t.Errorf("%s: %s, %s; want %v", ref, r, tag, want)
		}
	}
}

func TestKubernetesVersion(t *testing.T) {
	dir := t.TempDir()
	copyDir(t, filepath.Join(repoTalos, "common"), filepath.Join(dir, "common"))

	r := newRenderer(t, dir)

	cp, err := r.Machine(Cluster{Name: "test", Endpoint: "https://192.0.2.10:6443", KubernetesVersion: "1.36.1"}, Machine{Name: "node-1", Role: RoleControlPlane})
	if err != nil {
		t.Fatal(err)
	}

	if v, err := KubernetesVersion(load(t, cp.Config)); err != nil || v != "v1.36.1" {
		t.Fatalf("version %s, %v", v, err)
	}

	// Half way through an upgrade: the API server moved, the kubelet not yet.
	half := strings.Replace(string(cp.Config), "kube-apiserver:v1.36.1", "kube-apiserver:v1.37.0", 1)

	if _, err := KubernetesVersion(load(t, []byte(half))); err == nil || !strings.Contains(err.Error(), "kube-apiserver v1.37.0") {
		t.Fatalf("half way: %v", err)
	}
}
