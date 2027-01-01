package flash

import (
	"cmp"
	"context"
	"embed"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/streaming/pkg/httpstream"
	"k8s.io/utils/ptr"

	"github.com/vehagn/thyra/thyra/internal/templates"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/ui"
)

// flashJobImage runs the write on the node: dd, blockdev, sha256sum and nothing else.
// renovate: datasource=docker depName=docker.io/library/busybox
const flashJobImage = "docker.io/library/busybox:1.37.0@sha256:5b0da975d434fb4475a57a353c505122dffbe8b066b7414a3a4391e20bc41028"

// flashNamespace is where the Job runs: Talos exempts kube-system from Pod Security,
// and writing a raw disk needs a privileged pod.
const flashNamespace = "kube-system"

// flashJobTTL is how long a finished Job stays, with its log.
const flashJobTTL = 7 * 24 * time.Hour

//go:embed files
var files embed.FS

// flashNode is the Kubernetes node of a machine whose boot medium gets a new ISO.
type flashNode struct {
	rc   *rest.Config
	kube kubernetes.Interface
	name string
}

func flashNodeOf(ctx context.Context, bundle *secrets.Bundle, endpoint, machine string, ip netip.Addr) (*flashNode, error) {
	rc, err := rollout.AdminKubeConfigFor(bundle, endpoint, time.Hour)
	if err != nil {
		return nil, err
	}

	kube, err := kubernetes.NewForConfig(rc)
	if err != nil {
		return nil, err
	}

	node, err := kubeNodeFor(ctx, kube, machine, ip)

	return &flashNode{rc, kube, node}, err
}

// kubeNodeFor is the Kubernetes node of a machine: the one with its address, else the one
// with its name.
func kubeNodeFor(ctx context.Context, kube kubernetes.Interface, name string, ip netip.Addr) (string, error) {
	nodes, err := kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", fmt.Errorf("couldn't list the Kubernetes nodes: %w", err)
	}

	for _, n := range nodes.Items {
		for _, a := range n.Status.Addresses {
			if a.Type == corev1.NodeInternalIP && a.Address == ip.String() {
				return n.Name, nil
			}
		}
	}

	for _, n := range nodes.Items {
		if n.Name == name {
			return n.Name, nil
		}
	}

	return "", fmt.Errorf("%s (%s) isn't a Kubernetes node, and --in-place only works for a machine in the cluster. Plug its boot medium in here instead", name, ip)
}

// flash writes the ISO through a Job with a privileged pod pinned to the node. The Job stays
// for flashJobTTL, so that its log can be read afterwards with the command it returns, unless it never got to write.
func (n *flashNode) flash(ctx context.Context, med Medium, machine, iso string) (log string, err error) {
	img, err := openImage(iso)
	if err != nil {
		return "", err
	}
	defer img.Close()

	job, err := flashJob(n.name, machine, med, img.bytes, img.sha256)
	if err != nil {
		return "", err
	}

	pod, err := n.start(ctx, job)
	if err != nil {
		return "", err
	}

	return n.write(ctx, job.Name, pod, med, img)
}

// start starts the Job, which gets its name, and returns its pod once that runs.
func (n *flashNode) start(ctx context.Context, job *batchv1.Job) (pod string, err error) {
	s := ui.Begin("Starting a job on %s", n.name)

	made, err := n.kube.BatchV1().Jobs(flashNamespace).Create(ctx, job, metav1.CreateOptions{})
	if err != nil {
		s.Fail("Couldn't start a job on %s", n.name)

		return "", fmt.Errorf("couldn't create a job in %s: %w", flashNamespace, err)
	}

	job.Name = made.Name

	pod, err = waitFlashPod(ctx, n.kube, job.Name, 3*time.Minute)
	if err != nil {
		s.Fail("The job on %s didn't start", n.name)
		deleteFlashJob(ctx, n.kube, job.Name)

		return "", err
	}

	s.Succeed("The job %s is running on %s", job.Name, n.name)

	return pod, nil
}

// write sends the ISO to the pod, and waits until it's on the disk.
func (n *flashNode) write(ctx context.Context, job, pod string, med Medium, img *image) (log string, err error) {
	s := ui.Begin("Writing %s to %s on %s", ui.DiskSize(img.bytes), med.ID, n.name)

	done := make(chan struct{})
	defer close(done)

	go everySecond(done, func() {
		if sent := img.sent.Load(); sent < img.bytes {
			s.Update("Writing %s to %s on %s, %d%% done", ui.DiskSize(img.bytes), med.ID, n.name, sent*100/img.bytes)
		} else {
			s.Update("Reading it back from %s on %s", med.ID, n.name)
		}
	})

	sendErr := podAttach(ctx, n.rc, pod, img)
	gotAll := img.sent.Load() == img.bytes

	// The pod has the last word: the connection can break after it got everything, and it can stop
	// before we've connected. Without the rest of the ISO it fails at once.
	patience := 30 * time.Second
	if gotAll {
		patience = 5 * time.Minute
	}

	end, err := waitFlashEnd(ctx, n.kube, pod, patience)
	if err != nil {
		s.Fail("We don't know if %s on %s holds the image", med.ID, n.name)

		if !gotAll { // one that did stops by itself
			deleteFlashJob(ctx, n.kube, job)
		}

		return "", cmp.Or(sendErr, err)
	}

	log = fmt.Sprintf("kubectl -n %s logs job/%s", flashNamespace, job)

	if end.ExitCode == 0 {
		s.Succeed("%s on %s holds the image, sha256 %s", med.ID, n.name, img.sha256)

		return log, nil
	}

	s.Fail("Couldn't write to %s on %s", med.ID, n.name)
	ui.Hint("You can see its log with %s", ui.Code(log))

	if end.ExitCode == 2 && sendErr != nil && !gotAll {
		return "", fmt.Errorf("the connection broke, so it didn't get all of the image: %w", sendErr)
	}

	return "", errors.New(cmp.Or(strings.TrimSpace(end.Message), fmt.Sprintf("the job ended with %d (%s)", end.ExitCode, end.Reason)))
}

// everySecond does something every second until done.
func everySecond(done <-chan struct{}, do func()) {
	t := time.NewTicker(time.Second)
	defer t.Stop()

	for {
		select {
		case <-done:
			return
		case <-t.C:
			do()
		}
	}
}

// image is an ISO that we send, with how much of it we've sent so far.
type image struct {
	file io.ReadCloser

	bytes  int64
	sha256 string
	sent   atomic.Int64
}

func openImage(iso string) (*image, error) {
	sum, err := fileSHA256(iso)
	if err != nil {
		return nil, err
	}

	f, err := os.Open(iso)
	if err != nil {
		return nil, err
	}

	st, err := f.Stat()
	if err != nil {
		f.Close()

		return nil, err
	}

	return &image{file: f, bytes: st.Size(), sha256: sum}, nil
}

func (i *image) Close() error { return i.file.Close() }

func (i *image) Read(p []byte) (int, error) {
	n, err := i.file.Read(p)
	i.sent.Add(int64(n))

	return n, err
}

// flashJob is the Job that writes the ISO.
func flashJob(node, machine string, med Medium, isoBytes int64, sum string) (*batchv1.Job, error) {
	script, err := files.ReadFile("files/flash.sh")
	if err != nil {
		return nil, err
	}

	text, err := templates.Fill(files, "files/job.yaml.tmpl", map[string]any{
		"Machine": machine, "Node": node, "Namespace": flashNamespace, "KeptFor": int(flashJobTTL.Seconds()),
		"Image": flashJobImage, "Script": string(script), "Disk": med.ID, "DiskBytes": med.bytes, "ISOBytes": isoBytes, "SHA256": sum,
	})
	if err != nil {
		return nil, err
	}

	var job batchv1.Job

	return &job, yaml.UnmarshalStrict(text, &job)
}

// deleteFlashJob removes a Job that has no log worth keeping, and its pod, which may still be waiting for the ISO.
func deleteFlashJob(ctx context.Context, kube kubernetes.Interface, name string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()

	err := kube.BatchV1().Jobs(flashNamespace).Delete(ctx, name, metav1.DeleteOptions{PropagationPolicy: ptr.To(metav1.DeletePropagationBackground)})
	if err != nil && !apierrors.IsNotFound(err) {
		ui.Warn("The job %s/%s is still there. Remove it with kubectl -n %s delete job %s", flashNamespace, name, flashNamespace, name)
	}
}

// waitFlashPod waits until a Job's pod has started, and is its name.
func waitFlashPod(ctx context.Context, kube kubernetes.Interface, job string, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	for {
		pods, err := kube.CoreV1().Pods(flashNamespace).List(ctx, metav1.ListOptions{LabelSelector: batchv1.JobNameLabel + "=" + job})
		if err == nil && len(pods.Items) > 0 {
			p := pods.Items[0]

			for _, c := range p.Status.ContainerStatuses {
				// One that has ended already says why itself.
				if c.State.Running != nil || c.State.Terminated != nil {
					return p.Name, nil
				}

				if w := c.State.Waiting; w != nil && (w.Reason == "ErrImagePull" || w.Reason == "ImagePullBackOff" || w.Reason == "InvalidImageName") {
					return "", fmt.Errorf("the node can't pull %s: %s", flashJobImage, w.Message)
				}
			}

			if p.Status.Phase == corev1.PodFailed {
				return "", fmt.Errorf("the pod %s ended before it could write: %s", p.Name, cmp.Or(p.Status.Message, p.Status.Reason))
			}
		}

		select {
		case <-ctx.Done():
			return "", fmt.Errorf("the job %s/%s isn't running after %s", flashNamespace, job, timeout)
		case <-time.After(2 * time.Second):
		}
	}
}

// waitFlashEnd waits until the pod is done, and is how it went.
func waitFlashEnd(ctx context.Context, kube kubernetes.Interface, pod string, timeout time.Duration) (*corev1.ContainerStateTerminated, error) {
	// After Ctrl-C as well: the pod then stops by itself, and we can say where its log is.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()

	for {
		p, err := kube.CoreV1().Pods(flashNamespace).Get(ctx, pod, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("the pod %s/%s was removed before it was done", flashNamespace, pod)
		}

		if err == nil {
			for _, c := range p.Status.ContainerStatuses {
				if c.State.Terminated != nil {
					return c.State.Terminated, nil
				}
			}
		}

		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("the pod %s/%s isn't done after %s", flashNamespace, pod, timeout)
		case <-time.After(time.Second):
		}
	}
}

// podAttach sends stdin to the pod's container, until that has ended.
func podAttach(ctx context.Context, rc *rest.Config, pod string, stdin io.Reader) error {
	rc = rest.CopyConfig(rc)
	rc.Timeout = 0 // the stream lasts as long as the write

	kube, err := kubernetes.NewForConfig(rc)
	if err != nil {
		return err
	}

	req := kube.CoreV1().RESTClient().Post().Resource("pods").Namespace(flashNamespace).Name(pod).SubResource("attach").
		VersionedParams(&corev1.PodAttachOptions{Container: "flash", Stdin: true, Stdout: true, Stderr: true}, scheme.ParameterCodec)

	ws, err := remotecommand.NewWebSocketExecutor(rc, "GET", req.URL().String())
	if err != nil {
		return err
	}

	spdy, err := remotecommand.NewSPDYExecutor(rc, "POST", req.URL())
	if err != nil {
		return err
	}

	// Only if it can't start: one that breaks off has read some of stdin already.
	exec, err := remotecommand.NewFallbackExecutor(ws, spdy, func(err error) bool {
		return httpstream.IsUpgradeFailure(err) || httpstream.IsHTTPSProxyError(err)
	})
	if err != nil {
		return err
	}

	// What it prints is in its log.
	return exec.StreamWithContext(ctx, remotecommand.StreamOptions{Stdin: stdin, Stdout: io.Discard, Stderr: io.Discard})
}
