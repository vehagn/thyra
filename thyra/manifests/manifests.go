// Package manifests applies the bootstrap folder of a repository to a new cluster: each file once, in
// the order of their names.
package manifests

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"

	"github.com/vehagn/thyra/thyra/ui"
)

// bootstrapRecord is the ConfigMap that notes which files of the bootstrap folder a
// cluster has had applied, by name, with their SHA-256.
const (
	bootstrapRecordNamespace = "kube-system"
	bootstrapRecordName      = "thyra-bootstrap"
	fieldManager             = "thyra"
)

// Applier applies the bootstrap folder's manifests to a new cluster.
type Applier struct {
	kube    kubernetes.Interface
	dynamic dynamic.Interface
	mapper  *restmapper.DeferredDiscoveryRESTMapper
	timeout time.Duration
	// Ready, when set, says whether a file may be applied now; one it holds back is
	// applied by a later run.
	Ready func(name string) (bool, error)
}

// NewApplier is an applier for the cluster that rc reaches. Each wait for a Job may take timeout.
func NewApplier(rc *rest.Config, timeout time.Duration) (*Applier, error) {
	kube, err := kubernetes.NewForConfig(rc)
	if err != nil {
		return nil, err
	}

	dyn, err := dynamic.NewForConfig(rc)
	if err != nil {
		return nil, err
	}

	disco, err := discovery.NewDiscoveryClientForConfig(rc)
	if err != nil {
		return nil, err
	}

	return &Applier{
		kube: kube, dynamic: dyn, timeout: timeout,
		mapper: restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(disco)),
	}, nil
}

// ApplyFolder applies every *.yaml in dir, in name order, each file once per cluster: a
// file the cluster's record names is skipped, with a note when it changed since. After
// each file it waits for the file's Jobs to complete, so a later file can count on it.
func (a *Applier) ApplyFolder(ctx context.Context, dir string) error {
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil || len(files) == 0 {
		return err
	}

	sort.Strings(files)

	record, err := a.record(ctx)
	if err != nil {
		return err
	}

	for _, file := range files {
		name := filepath.Base(file)

		data, err := os.ReadFile(file)
		if err != nil {
			return err
		}

		sum := sha256.Sum256(data)
		hash := hex.EncodeToString(sum[:])

		if prev, ok := record[name]; ok {
			if prev != hash {
				ui.Info("%s has changed since it was applied. Each file is applied once, so apply the change yourself if you want it", name)
			} else {
				ui.Info("%s is already applied", name)
			}

			continue
		}

		if a.Ready != nil {
			ok, err := a.Ready(name)
			if err != nil {
				return err
			}

			if !ok {
				continue
			}
		}

		objs, err := decodeManifests(data)
		if err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}

		for _, obj := range objs {
			if err := a.apply(ctx, obj); err != nil {
				return fmt.Errorf("%s: %s %s: %w", name, obj.GetKind(), obj.GetName(), err)
			}
		}

		ui.OK("Applied %s (%d objects)", name, len(objs))

		for _, obj := range objs {
			if obj.GetKind() == "Job" && obj.GroupVersionKind().Group == "batch" {
				if err := a.waitJob(ctx, obj.GetNamespace(), obj.GetName()); err != nil {
					return fmt.Errorf("%s: %w", name, err)
				}
			}
		}

		if err := a.note(ctx, name, hash); err != nil {
			return err
		}
	}

	return nil
}

// decodeManifests reads the Kubernetes objects of a multi-document YAML file.
func decodeManifests(data []byte) ([]*unstructured.Unstructured, error) {
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)

	var objs []*unstructured.Unstructured

	for {
		var m map[string]any

		err := dec.Decode(&m)
		if errors.Is(err, io.EOF) {
			return objs, nil
		}

		if err != nil {
			return nil, err
		}

		if len(m) == 0 {
			continue // an empty document, or one of comments only
		}

		obj := &unstructured.Unstructured{Object: m}
		if obj.GetKind() == "" || obj.GetAPIVersion() == "" || obj.GetName() == "" {
			return nil, fmt.Errorf("a document without apiVersion, kind or metadata.name")
		}

		objs = append(objs, obj)
	}
}

// apply server-side applies one object, as field manager thyra.
func (a *Applier) apply(ctx context.Context, obj *unstructured.Unstructured) error {
	gvk := obj.GroupVersionKind()

	mapping, err := a.mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if meta.IsNoMatchError(err) {
		a.mapper.Reset() // a CRD an earlier file installed
		mapping, err = a.mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	}

	if err != nil {
		return err
	}

	data, err := obj.MarshalJSON()
	if err != nil {
		return err
	}

	var res dynamic.ResourceInterface = a.dynamic.Resource(mapping.Resource)
	if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
		ns := obj.GetNamespace()
		if ns == "" {
			ns = metav1.NamespaceDefault
		}

		res = a.dynamic.Resource(mapping.Resource).Namespace(ns)
	}

	force := true
	_, err = res.Patch(ctx, obj.GetName(), types.ApplyPatchType, data, metav1.PatchOptions{FieldManager: fieldManager, Force: &force})

	return err
}

// waitJob waits until a Job has completed. While it runs, the spinner shows its pod's last
// log line; when it fails or Thyra gives up, its last lines are shown.
func (a *Applier) waitJob(ctx context.Context, ns, name string) error {
	err := ui.Poll(ctx, fmt.Sprintf("Job %s/%s completes", ns, name), a.timeout, 5*time.Second, func(ctx context.Context) (bool, error) {
		job, err := a.kube.BatchV1().Jobs(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}

		for _, c := range job.Status.Conditions {
			if c.Status != corev1.ConditionTrue {
				continue
			}

			switch c.Type {
			case batchv1.JobComplete:
				return true, nil
			case batchv1.JobFailed:
				return false, fmt.Errorf("%w: Job %s/%s failed: %s", ui.ErrGiveUp, ns, name, c.Message)
			}
		}

		if line := lastLine(a.jobLog(ctx, ns, name, 1)); line != "" {
			return false, errors.New(line)
		}

		return false, fmt.Errorf("%d running, %d failed so far", job.Status.Active, job.Status.Failed)
	})
	if err == nil || errors.Is(err, context.Canceled) {
		return err
	}

	logCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()

	if tail := a.jobLog(logCtx, ns, name, 15); tail != "" {
		ui.Hint("Its last lines (kubectl -n %s logs job/%s):", ns, name)
		for _, l := range strings.Split(tail, "\n") {
			ui.Line("       " + ui.Style(ui.Dim, l))
		}
	}

	return err
}

// jobLog is the last lines of the log of a Job's newest pod, or "" when there is none yet.
func (a *Applier) jobLog(ctx context.Context, ns, name string, lines int64) string {
	pods, err := a.kube.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: "job-name=" + name})
	if err != nil || len(pods.Items) == 0 {
		return ""
	}

	newest := pods.Items[0]
	for _, p := range pods.Items[1:] {
		if p.CreationTimestamp.After(newest.CreationTimestamp.Time) {
			newest = p
		}
	}

	data, err := a.kube.CoreV1().Pods(ns).GetLogs(newest.Name, &corev1.PodLogOptions{TailLines: &lines}).DoRaw(ctx)
	if err != nil {
		return ""
	}

	return strings.TrimRight(ui.Plain(string(data)), "\n")
}

// lastLine is the last non-empty line of s, without the step markers some tools print.
func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")

	l := strings.TrimSpace(lines[len(lines)-1])
	for _, mark := range []string{"◎", "✔", "✗", "►", "•"} {
		l = strings.TrimSpace(strings.TrimPrefix(l, mark))
	}

	return l
}

// record reads which files the cluster has had applied.
func (a *Applier) record(ctx context.Context) (map[string]string, error) {
	cm, err := a.kube.CoreV1().ConfigMaps(bootstrapRecordNamespace).Get(ctx, bootstrapRecordName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return map[string]string{}, nil
	}

	if err != nil {
		return nil, err
	}

	if cm.Data == nil {
		return map[string]string{}, nil
	}

	return cm.Data, nil
}

// note adds a file to the cluster's record.
func (a *Applier) note(ctx context.Context, file, hash string) error {
	patch := fmt.Sprintf(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":%q,"namespace":%q},"data":{%q:%q}}`,
		bootstrapRecordName, bootstrapRecordNamespace, file, hash)

	force := true
	_, err := a.kube.CoreV1().ConfigMaps(bootstrapRecordNamespace).Patch(ctx, bootstrapRecordName, types.ApplyPatchType,
		[]byte(patch), metav1.PatchOptions{FieldManager: fieldManager + "-" + strings.TrimSuffix(file, ".yaml"), Force: &force})

	return err
}
