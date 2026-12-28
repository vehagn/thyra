package bootstrap

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/vehagn/thyra/thyra/cmd/setup"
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

	a := &manifestApplier{kube: fake.NewClientset(pod("old", time.Hour), pod("new", time.Minute))}
	if got := a.jobLog(context.Background(), "kube-system", "flux-install", 1); got != "fake logs" {
		t.Errorf("jobLog = %q", got)
	}

	if got := a.jobLog(context.Background(), "kube-system", "other", 1); got != "" {
		t.Errorf("jobLog without pods = %q", got)
	}
}

// etcd is only restored with the keys that it was made with.
func TestRestoreEtcdNeedsKeys(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	snapshot := filepath.Join(dir, "etcd.snapshot")
	if err := canRestore(&setup.Options{Folder: dir, RestoreEtcd: snapshot}); err == nil || !strings.Contains(err.Error(), "couldn't find the snapshot") {
		t.Errorf("no snapshot: %v", err)
	}

	if err := os.WriteFile(snapshot, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := canRestore(&setup.Options{Folder: dir, RestoreEtcd: snapshot}); err == nil || !strings.Contains(err.Error(), "thyra restore") {
		t.Errorf("no keys: %v", err)
	}
}
