package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/resources/block"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/utils/ptr"

	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/workspace"
)

// flashPodImage runs the write on the node: dd, blockdev, sha256sum and nothing else.
// renovate: datasource=docker depName=docker.io/library/busybox
const flashPodImage = "docker.io/library/busybox:1.37.0@sha256:5b0da975d434fb4475a57a353c505122dffbe8b066b7414a3a4391e20bc41028"

// flashPodNamespace is where the pod runs: Talos exempts kube-system from Pod Security,
// and writing a raw disk needs a privileged pod.
const flashPodNamespace = "kube-system"

// talosSystemLabels are the partitions of an installed Talos. A disk with any of them is
// a machine's system disk, wherever Talos says it booted from.
var talosSystemLabels = []string{"META", "STATE", "EPHEMERAL", "BOOT", "IMAGECACHE"}

// mediumFS are what a boot medium may already hold: the hybrid ISO's filesystem, its EFI
// system partition, and the partition tables around them.
var mediumFS = []string{"iso9660", "vfat", "gpt", "dos"}

// medium is a disk of a running machine that may take its boot ISO.
type medium struct {
	id, devPath, model, transport, link string
	bytes                               uint64
	iso                                 bool     // it holds an ISO already: the boot medium
	refused                             string   // why it can't be written, if it can't
	holds                               []string // what is on it, for people
}

func (m medium) describe() string {
	parts := []string{}

	for _, s := range []string{m.transport, m.model} {
		if s != "" {
			parts = append(parts, s)
		}
	}

	parts = append(parts, humanSize(int64(m.bytes))) //nolint:gosec // disk sizes fit

	if len(m.holds) > 0 {
		parts = append(parts, "holds "+strings.Join(m.holds, ", "))
	} else {
		parts = append(parts, "blank")
	}

	return strings.Join(parts, ", ")
}

// readMedia lists a running machine's disks, each with why it can't take the ISO if it
// can't: Talos's system disk, a disk Talos has a volume on, a disk holding anything but an
// ISO, read-only and virtual disks, and disks smaller than the ISO.
func readMedia(ctx context.Context, st state.State, isoBytes int64) ([]medium, error) {
	disks, err := safe.StateListAll[*block.Disk](ctx, st)
	if err != nil {
		return nil, fmt.Errorf("reading its disks: %w", err)
	}

	vols, err := safe.StateListAll[*block.DiscoveredVolume](ctx, st)
	if err != nil {
		return nil, fmt.Errorf("reading what is on its disks: %w", err)
	}

	statuses, err := safe.StateListAll[*block.VolumeStatus](ctx, st)
	if err != nil {
		return nil, fmt.Errorf("reading Talos's volumes: %w", err)
	}

	system, err := block.GetSystemDisk(ctx, st)
	if err != nil {
		return nil, err
	}

	var out []medium

	for d := range disks.All() {
		s := d.TypedSpec()
		id := d.Metadata().ID()

		if s.CDROM || strings.HasPrefix(id, "loop") || strings.HasPrefix(id, "zram") || strings.HasPrefix(id, "ram") {
			continue
		}

		dev := s.DevPath
		if dev == "" {
			dev = "/dev/" + id
		}

		m := medium{id: id, devPath: dev, model: s.Model, transport: s.Transport, bytes: s.Size, link: byIDLink(s.Symlinks)}

		for v := range vols.All() {
			vs := v.TypedSpec()
			if vs.DevPath != dev && vs.ParentDevPath != dev {
				continue
			}

			if vs.Name == "iso9660" {
				m.iso = true
			}

			if vs.Name != "" && !slices.Contains(m.holds, vs.Name) {
				m.holds = append(m.holds, vs.Name)
			}

			if slices.Contains(talosSystemLabels, vs.PartitionLabel) && !strings.HasPrefix(m.refused, "it has Talos's") {
				m.refused = "it has Talos's " + vs.PartitionLabel + " partition"
			}

			if vs.Name != "" && !slices.Contains(mediumFS, vs.Name) && m.refused == "" {
				m.refused = "it holds " + vs.Name
			}
		}

		for v := range statuses.All() {
			vs := v.TypedSpec()
			if (vs.Location != "" && strings.HasPrefix(vs.Location, dev)) || (vs.ParentLocation != "" && strings.HasPrefix(vs.ParentLocation, dev)) {
				if m.refused == "" {
					m.refused = "Talos has its volume " + v.Metadata().ID() + " on it"
				}
			}
		}

		switch {
		case m.refused != "":
		case system != nil && (system.DiskID == id || system.DevPath == dev):
			m.refused = "it is Talos's system disk"
		case s.Readonly:
			m.refused = "it is read-only"
		case s.DeviceMapperName != "" || strings.HasPrefix(id, "dm-") || strings.HasPrefix(id, "md"):
			m.refused = "it is a virtual disk"
		case s.Size < uint64(isoBytes): //nolint:gosec // file sizes are positive
			m.refused = "it is smaller than the ISO"
		}

		out = append(out, m)
	}

	slices.SortFunc(out, func(a, b medium) int { return strings.Compare(a.id, b.id) })

	return out, nil
}

// byIDLink is a disk's stable /dev/disk/by-id name, if it has one.
func byIDLink(links []string) string {
	for _, l := range links {
		if strings.HasPrefix(l, "/dev/disk/by-id/") {
			return l
		}
	}

	return ""
}

// pickMedium is the disk to write: the one named (by Talos's id, /dev path or by-id link),
// else the one disk that holds an ISO and may be written. Thyra never picks a blank disk
// by itself: that has to be named.
func pickMedium(media []medium, want string) (medium, error) {
	if want != "" {
		for _, m := range media {
			if want == m.id || want == m.devPath || (m.link != "" && want == m.link) {
				if m.refused != "" {
					return medium{}, fmt.Errorf("not writing %s: %s", m.id, m.refused)
				}

				return m, nil
			}
		}

		return medium{}, fmt.Errorf("no disk %s on the machine; it has %s", want, mediaList(media))
	}

	var found []medium

	for _, m := range media {
		if m.iso && m.refused == "" {
			found = append(found, m)
		}
	}

	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return medium{}, fmt.Errorf("no disk on the machine holds a boot ISO; name the one to write with --disk: %s", mediaList(media))
	default:
		return medium{}, fmt.Errorf("more than one disk holds a boot ISO; name the one to write with --disk: %s", mediaList(media))
	}
}

func mediaList(media []medium) string {
	var s []string

	for _, m := range media {
		line := m.id + " (" + m.describe()
		if m.refused != "" {
			line += "; not writable: " + m.refused
		}

		s = append(s, line+")")
	}

	if len(s) == 0 {
		return "no disks"
	}

	return strings.Join(s, "; ")
}

// cmdFlashInPlace rewrites the boot medium of a machine that runs in the cluster, from
// this laptop: Talos says which disk it is, a privileged pod pinned to the node writes the
// ISO streamed to it, and reads it back. The token stays here: the ISO only goes through
// the Kubernetes API's exec stream.
func cmdFlashInPlace(name, want, confirm string) error {
	w, err := needWorkspace()
	if err != nil {
		return err
	}

	inv, err := render.LoadInventory(w.ClusterDir())
	if err != nil {
		return err
	}

	m, ok := inv.Machine(name)
	if !ok {
		return fmt.Errorf("no machine %s in %s/machines", name, w.Path())
	}

	ip, err := netip.ParseAddr(m.Address)
	if err != nil {
		return fmt.Errorf("%s has no address Thyra can reach it at (spec.address %q)", name, m.Address)
	}

	if inv.Cluster.Endpoint == "" {
		return errors.New("cluster.yaml has no endpoint: Thyra needs Kubernetes to write a boot medium in place")
	}

	bundle, err := secrets.LoadBundle(w.File(workspace.SecretsBundle))
	if err != nil {
		return err
	}

	ctx, stop := signalContext()
	defer stop()

	iso, err := buildISO(ctx, w, &inv.Spec, w.ClusterDir(), name, "")
	if err != nil {
		return err
	}

	st, err := os.Stat(iso)
	if err != nil {
		return err
	}

	sum, err := fileSHA256(iso)
	if err != nil {
		return err
	}

	media, err := machineMedia(ctx, bundle, ip, st.Size())
	if err != nil {
		return fmt.Errorf("reading %s's disks over the Talos API: %w", name, err)
	}

	med, err := pickMedium(media, want)
	if err != nil {
		return err
	}

	rc, err := rollout.AdminKubeConfigFor(bundle, inv.Cluster.Endpoint, time.Hour)
	if err != nil {
		return err
	}

	kube, err := kubernetes.NewForConfig(rc)
	if err != nil {
		return err
	}

	node, err := kubeNodeFor(ctx, kube, name, ip)
	if err != nil {
		return err
	}

	section("Flash %s's boot medium in place", name)
	say("     %s %s %s", ui.style(styleDim, "image"), iso, ui.style(styleDim, "("+humanSize(st.Size())+")"))
	say("     %s  %s, %s", ui.style(styleDim, "disk"), med.devPath, med.describe())

	if med.link != "" {
		say("     %s    %s", ui.style(styleDim, "id"), med.link)
	}

	say("     %s  %s, through a privileged pod in %s", ui.style(styleDim, "node"), node, flashPodNamespace)

	switch {
	case confirm != "" && strings.TrimPrefix(confirm, "/dev/") != med.id:
		return fmt.Errorf("--confirm %s, but the disk to write is %s: nothing written", confirm, med.id)
	case confirm == "":
		p := newPrompter(false)
		if !p.interactive() {
			return errors.New("thyra node flash erases a disk: run it on a terminal to confirm, or pass --confirm <disk>")
		}

		answer, err := p.ask("Erase "+name+"'s "+med.id+" and write the image to it? Type the disk's name to confirm", "")
		if err != nil {
			return err
		}

		if strings.TrimPrefix(strings.TrimSpace(answer), "/dev/") != med.id {
			hintf("nothing written")

			return nil
		}
	}

	return flashOnNode(ctx, rc, kube, node, med, iso, st.Size(), sum)
}

// machineMedia reads a running machine's disks with the cluster's own certificates.
func machineMedia(ctx context.Context, bundle *secrets.Bundle, ip netip.Addr, isoBytes int64) ([]medium, error) {
	cfg, err := rollout.AdminTalosConfig(bundle, []string{ip.String()})
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	c, err := talosclient.New(ctx, talosclient.WithConfig(cfg), talosclient.WithEndpoints(ip.String()))
	if err != nil {
		return nil, err
	}
	defer c.Close()

	return readMedia(talosclient.WithNode(ctx, ip.String()), c.COSI, isoBytes)
}

// kubeNodeFor is the Kubernetes node of a machine: the one with its address, else the one
// with its name.
func kubeNodeFor(ctx context.Context, kube kubernetes.Interface, name string, ip netip.Addr) (string, error) {
	nodes, err := kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", fmt.Errorf("listing Kubernetes nodes: %w", err)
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

	return "", fmt.Errorf("%s (%s) is not a Kubernetes node: in-place flashing needs it in the cluster; plug its medium into this laptop instead", name, ip)
}

// flashScript runs in the pod: it checks the disk is still the one Talos named, writes
// what comes on stdin, and compares the medium's first bytes with the ISO's hash.
// $1 kernel name, $2 the disk's size, $3 the ISO's size, $4 its sha256.
const flashScript = `set -eu
name=$1 want_bytes=$2 iso_bytes=$3 sum=$4
dev=/host/dev/$name
sys=/sys/class/block/$name
[ -b "$dev" ] || { echo "$dev is not a block device" >&2; exit 1; }
[ -d "$sys" ] && [ ! -e "$sys/partition" ] || { echo "$name is not a whole disk" >&2; exit 1; }
have=$(blockdev --getsize64 "$dev")
[ "$have" = "$want_bytes" ] || { echo "$name is $have bytes, Talos said $want_bytes: not writing" >&2; exit 1; }
for h in "$sys"/holders/* "$sys"/"$name"*/holders/*; do
  [ -e "$h" ] && { echo "$name is in use by $(basename "$h")" >&2; exit 1; }
done
if grep -Eq "^/dev/${name}(p?[0-9]+)? " /proc/1/mounts; then echo "$name is mounted on the node" >&2; exit 1; fi
dd of="$dev" bs=4M conv=fsync 2>/dev/null
blockdev --flushbufs "$dev"
blockdev --rereadpt "$dev" 2>/dev/null || true
got=$(head -c "$iso_bytes" "$dev" | sha256sum | cut -d' ' -f1)
[ "$got" = "$sum" ] || { echo "$name holds $got after writing, not the ISO's $sum" >&2; exit 1; }
echo "$got"
`

// flashOnNode writes the ISO through a privileged pod pinned to the node, and removes the
// pod afterwards, whatever happened.
func flashOnNode(ctx context.Context, rc *rest.Config, kube kubernetes.Interface, node string, med medium, iso string, isoBytes int64, sum string) error {
	suffix := make([]byte, 3)
	_, _ = rand.Read(suffix)

	pod := flashPod(node, "thyra-flash-"+hex.EncodeToString(suffix))
	pods := kube.CoreV1().Pods(flashPodNamespace)

	s := begin("starting a pod on %s", node)

	if _, err := pods.Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		s.fail("starting a pod on %s", node)

		return fmt.Errorf("creating pod %s/%s: %w", flashPodNamespace, pod.Name, err)
	}

	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()

		if err := pods.Delete(ctx, pod.Name, metav1.DeleteOptions{GracePeriodSeconds: ptr.To[int64](0)}); err != nil && !apierrors.IsNotFound(err) {
			warnf("pod %s/%s is still there: kubectl -n %s delete pod %s", flashPodNamespace, pod.Name, flashPodNamespace, pod.Name)
		}
	}()

	if err := waitPodRunning(ctx, kube, pod.Name, 3*time.Minute); err != nil {
		s.fail("the pod on %s didn't start", node)

		return err
	}

	s.succeed("pod %s runs on %s", pod.Name, node)

	f, err := os.Open(iso)
	if err != nil {
		return err
	}
	defer f.Close()

	s = begin("writing %s to %s on %s", humanSize(isoBytes), med.id, node)

	var sent atomic.Int64

	done := make(chan struct{})
	defer close(done)

	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()

		for {
			select {
			case <-done:
				return
			case <-t.C:
				n := sent.Load()
				if n < isoBytes {
					s.update("writing %s to %s on %s: %d%%", humanSize(isoBytes), med.id, node, n*100/isoBytes)
				} else {
					s.update("reading %s back on %s", med.id, node)
				}
			}
		}
	}()

	out, err := podExec(ctx, rc, pod.Name, &countingReader{r: f, n: &sent},
		"sh", "-c", flashScript, "thyra-flash", med.id, strconv.FormatUint(med.bytes, 10), strconv.FormatInt(isoBytes, 10), sum)
	if err != nil {
		s.fail("writing %s on %s", med.id, node)

		return err
	}

	if strings.TrimSpace(out) != sum {
		s.fail("%s on %s doesn't hold what was written", med.id, node)

		return fmt.Errorf("the pod read back %q, the ISO is %s", strings.TrimSpace(out), sum)
	}

	s.succeed("%s on %s holds the image, sha256 %s", med.id, node, sum)
	okf("it boots this ISO the next time the machine can't boot its system disk (after thyra node reset)")

	return nil
}

func flashPod(node, name string) *corev1.Pod {
	hostPathDir := corev1.HostPathDirectory

	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: flashPodNamespace,
			Labels: map[string]string{"app.kubernetes.io/name": "thyra-flash", "app.kubernetes.io/managed-by": "thyra"},
		},
		Spec: corev1.PodSpec{
			NodeName:                      node, // pinned: no scheduler, no surprises
			RestartPolicy:                 corev1.RestartPolicyNever,
			HostPID:                       true, // to read the node's mount table
			AutomountServiceAccountToken:  ptr.To(false),
			ActiveDeadlineSeconds:         ptr.To[int64](3600),
			TerminationGracePeriodSeconds: ptr.To[int64](0),
			Tolerations:                   []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
			Containers: []corev1.Container{{
				Name:            "flash",
				Image:           flashPodImage,
				Command:         []string{"sleep", "3600"},
				SecurityContext: &corev1.SecurityContext{Privileged: ptr.To(true)},
				VolumeMounts:    []corev1.VolumeMount{{Name: "dev", MountPath: "/host/dev"}},
			}},
			Volumes: []corev1.Volume{{
				Name:         "dev",
				VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/dev", Type: &hostPathDir}},
			}},
		},
	}
}

func waitPodRunning(ctx context.Context, kube kubernetes.Interface, name string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	for {
		p, err := kube.CoreV1().Pods(flashPodNamespace).Get(ctx, name, metav1.GetOptions{})
		if err == nil {
			switch p.Status.Phase {
			case corev1.PodRunning:
				return nil
			case corev1.PodFailed, corev1.PodSucceeded:
				return fmt.Errorf("pod %s ended (%s) before it could write: %s", name, p.Status.Phase, p.Status.Message)
			}

			for _, c := range p.Status.ContainerStatuses {
				if w := c.State.Waiting; w != nil && (w.Reason == "ErrImagePull" || w.Reason == "ImagePullBackOff" || w.Reason == "InvalidImageName") {
					return fmt.Errorf("the node can't pull %s: %s", flashPodImage, w.Message)
				}
			}
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("pod %s/%s isn't running after %s", flashPodNamespace, name, timeout)
		case <-time.After(2 * time.Second):
		}
	}
}

// podExec runs a command in the pod's container with stdin, and returns its stdout; its
// stderr is the error.
func podExec(ctx context.Context, rc *rest.Config, pod string, stdin io.Reader, command ...string) (string, error) {
	rc = rest.CopyConfig(rc)
	rc.Timeout = 0 // the stream lasts as long as the write

	kube, err := kubernetes.NewForConfig(rc)
	if err != nil {
		return "", err
	}

	req := kube.CoreV1().RESTClient().Post().Resource("pods").Namespace(flashPodNamespace).Name(pod).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{Container: "flash", Command: command, Stdin: true, Stdout: true, Stderr: true}, scheme.ParameterCodec)

	ws, err := remotecommand.NewWebSocketExecutor(rc, "GET", req.URL().String())
	if err != nil {
		return "", err
	}

	spdy, err := remotecommand.NewSPDYExecutor(rc, "POST", req.URL())
	if err != nil {
		return "", err
	}

	exec, err := remotecommand.NewFallbackExecutor(ws, spdy, func(err error) bool { return true })
	if err != nil {
		return "", err
	}

	var stdout, stderr bytes.Buffer

	err = exec.StreamWithContext(ctx, remotecommand.StreamOptions{Stdin: stdin, Stdout: &stdout, Stderr: &stderr})
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", errors.New(msg)
		}

		return "", err
	}

	return stdout.String(), nil
}

type countingReader struct {
	r io.Reader
	n *atomic.Int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))

	return n, err
}
