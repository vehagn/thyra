package manifests

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestLastLine(t *testing.T) {
	t.Parallel()

	for in, want := range map[string]string{
		"": "",
		"◎ Downloading artifacts...\n✔ Download completed in 3s\n◎ Waiting for Flux instance to be ready...\n": "Waiting for Flux instance to be ready...",
		"plain\n\n": "plain",
	} {
		if got := lastLine(in); got != want {
			t.Errorf("lastLine(%q) = %q, want %q", in, got, want)
		}
	}
}

// The newest of a Job's pods is the one whose log counts.
func TestJobLog(t *testing.T) {
	t.Parallel()

	pod := func(name string, age time.Duration) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "kube-system", Labels: map[string]string{"job-name": "flux-install"},
			CreationTimestamp: metav1.NewTime(time.Now().Add(-age)),
		}}
	}

	a := &Applier{kube: fake.NewClientset(pod("old", time.Hour), pod("new", time.Minute))}
	if got := a.jobLog(context.Background(), "kube-system", "flux-install", 1); got != "fake logs" {
		t.Errorf("jobLog = %q", got)
	}

	if got := a.jobLog(context.Background(), "kube-system", "other", 1); got != "" {
		t.Errorf("jobLog without pods = %q", got)
	}
}

// The bootstrap folder's files: every document an object, empty and comment-only ones
// skipped, and one without a name refused.
func TestDecodeManifests(t *testing.T) {
	t.Parallel()

	objs, err := decodeManifests([]byte("# a comment\n---\napiVersion: v1\nkind: ServiceAccount\nmetadata:\n  name: a\n  namespace: kube-system\n---\n---\napiVersion: batch/v1\nkind: Job\nmetadata:\n  name: b\n"))
	if err != nil || len(objs) != 2 || objs[1].GetKind() != "Job" || objs[0].GetNamespace() != "kube-system" {
		t.Fatalf("%v, %v", objs, err)
	}

	if _, err := decodeManifests([]byte("apiVersion: v1\nkind: ConfigMap\n")); err == nil {
		t.Error("no name should be an error")
	}
}
