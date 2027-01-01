package flash

import (
	"cmp"
	"context"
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
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/resources/block"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/streaming/pkg/httpstream"
	"k8s.io/utils/ptr"

	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/cmd/images"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// flashJobImage runs the write on the node: dd, blockdev, sha256sum and nothing else.
// renovate: datasource=docker depName=docker.io/library/busybox
const flashJobImage = "docker.io/library/busybox:1.37.0@sha256:5b0da975d434fb4475a57a353c505122dffbe8b066b7414a3a4391e20bc41028"

// flashNamespace is where the Job runs: Talos exempts kube-system from Pod Security,
// and writing a raw disk needs a privileged pod.
const flashNamespace = "kube-system"

// flashJobTTL is how long a finished Job stays, with its log.
const flashJobTTL = 7 * 24 * time.Hour

// talosSystemLabels are the partitions of an installed Talos. A disk with any of them is
// a machine's system disk, wherever Talos says it booted from.
var talosSystemLabels = []string{"META", "STATE", "EPHEMERAL", "BOOT", "IMAGECACHE"}

// mediumFS are what a boot medium may already hold: the hybrid ISO's filesystem, its EFI
// system partition, and the partition tables around them.
var mediumFS = []string{"iso9660", "vfat", "gpt", "dos"}

// Medium is a disk of a running machine that may take its boot ISO.
type Medium struct {
	// ID is the disk's name on the machine, e.g. mmcblk0.
	ID string
	// ISO: it holds an ISO already, so it is the boot medium.
	ISO bool

	devPath, model, transport, link string
	bytes                           uint64
	refused                         string   // why it can't be written, if it can't
	holds                           []string // what is on it, for people
}

// Describe is what people know the disk by, and what is on it.
func (m Medium) Describe() string {
	parts := diskWords(m.transport, m.model, m.bytes)

	if len(m.holds) > 0 {
		parts = append(parts, "holds "+strings.Join(m.holds, ", "))
	} else {
		parts = append(parts, "blank")
	}

	return strings.Join(parts, ", ")
}

// diskWords are what people know a disk by.
func diskWords(transport, model string, bytes uint64) []string {
	return slices.DeleteFunc([]string{transport, model, ui.DiskSize(int64(bytes))}, func(s string) bool { return s == "" }) //nolint:gosec // disk sizes fit
}

// SystemDisk is the disk that a running machine has Talos on: its name, and what people know it by. Both are
// empty if it doesn't say.
func SystemDisk(ctx context.Context, bundle *secrets.Bundle, m render.Machine) (id, words string) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	c, ctx, err := rollout.AdminTalos(ctx, bundle, m)
	if err != nil {
		return "", ""
	}
	defer c.Close()

	return readSystemDisk(ctx, c.State())
}

func readSystemDisk(ctx context.Context, st state.State) (id, words string) {
	system, err := block.GetSystemDisk(ctx, st)
	if err != nil || system == nil {
		return "", ""
	}

	d, err := safe.StateGetByID[*block.Disk](ctx, st, system.DiskID)
	if err != nil {
		return "", ""
	}

	s := d.TypedSpec()

	return system.DiskID, strings.Join(diskWords(s.Transport, s.Model, s.Size), ", ")
}

// readMedia lists a running machine's disks, each with why it can't take the ISO if it
// can't: Talos's system disk, a disk Talos has a volume on, a disk holding anything but an
// ISO, read-only and virtual disks, and disks smaller than the ISO.
func readMedia(ctx context.Context, st state.State, isoBytes int64) ([]Medium, error) {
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

	var out []Medium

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

		m := Medium{ID: id, devPath: dev, model: s.Model, transport: s.Transport, bytes: s.Size, link: byIDLink(s.Symlinks)}

		for v := range vols.All() {
			vs := v.TypedSpec()
			if vs.DevPath != dev && vs.ParentDevPath != dev {
				continue
			}

			if vs.Name == "iso9660" {
				m.ISO = true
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
			m.refused = "it's Talos's system disk"
		case s.Readonly:
			m.refused = "it's read-only"
		case s.DeviceMapperName != "" || strings.HasPrefix(id, "dm-") || strings.HasPrefix(id, "md"):
			m.refused = "it's a virtual disk"
		case s.Size < uint64(isoBytes): //nolint:gosec // file sizes are positive
			m.refused = "it's smaller than the ISO"
		}

		out = append(out, m)
	}

	slices.SortFunc(out, func(a, b Medium) int { return strings.Compare(a.ID, b.ID) })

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
func pickMedium(media []Medium, want string) (Medium, error) {
	if want != "" {
		for _, m := range media {
			if want == m.ID || want == m.devPath || (m.link != "" && want == m.link) {
				if m.refused != "" {
					return Medium{}, fmt.Errorf("we won't write to %s, since %s", m.ID, m.refused)
				}

				return m, nil
			}
		}

		return Medium{}, fmt.Errorf("there's no disk %s on the machine. It has %s", want, mediaList(media))
	}

	var found []Medium

	for _, m := range media {
		if m.ISO && m.refused == "" {
			found = append(found, m)
		}
	}

	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return Medium{}, fmt.Errorf("no disk on the machine holds a boot ISO, so name the one to write to with --disk. It has %s", mediaList(media))
	default:
		return Medium{}, fmt.Errorf("more than one disk holds a boot ISO, so name the one to write to with --disk. The machine has %s", mediaList(media))
	}
}

func mediaList(media []Medium) string {
	var s []string

	for _, m := range media {
		line := m.ID + " (" + m.Describe()
		if m.refused != "" {
			line += ", off limits since " + m.refused
		}

		s = append(s, line+")")
	}

	if len(s) == 0 {
		return "no disks"
	}

	return strings.Join(s, ", ")
}

// cmdFlashInPlace rewrites the boot medium of a machine that runs in the cluster, from
// this laptop: Talos says which disk it is, a Job with a privileged pod pinned to the node writes
// the ISO streamed to it, and reads it back. The token stays here: the ISO only goes through
// the Kubernetes API's attach stream.
func cmdFlashInPlace(ctx context.Context, name, want, confirm string) error {
	w, err := workspace.Find(".")
	if err != nil {
		return err
	}

	inv, err := render.LoadInventory(w.ClusterDir())
	if err != nil {
		return err
	}

	m, ok := inv.Machine(name)
	if !ok {
		return cli.UnknownMachine(name, w.Path()+"/machines", cli.MachineNames())
	}

	ip, err := netip.ParseAddr(m.Address)
	if err != nil {
		return fmt.Errorf("we need an IP address to reach %s at, and spec.address is %q", name, m.Address)
	}

	if inv.Cluster.Endpoint == "" {
		return errors.New("cluster.yaml has no endpoint, and we need Kubernetes to write to a boot medium in place")
	}

	bundle, err := w.Bundle()
	if err != nil {
		return err
	}

	iso, err := images.BuildISO(ctx, w, images.ISOSpec(inv, name, m.Arch, m.Classes), w.ClusterDir(), name, "")
	if err != nil {
		return err
	}

	st, err := os.Stat(iso)
	if err != nil {
		return err
	}

	media, err := machineMedia(ctx, bundle, m, st.Size())
	if err != nil {
		return fmt.Errorf("couldn't read %s's disks over the Talos API: %w", name, err)
	}

	med, err := pickMedium(media, want)
	if err != nil {
		return err
	}

	n, err := flashNodeOf(ctx, bundle, inv.Cluster.Endpoint, name, ip)
	if err != nil {
		return err
	}

	ui.Section("Flash %s's boot medium in place", name)
	ui.Say("     %s %s %s", ui.Style(ui.Dim, "image"), iso, ui.Style(ui.Dim, "("+ui.DiskSize(st.Size())+")"))
	ui.Say("     %s  %s, %s", ui.Style(ui.Dim, "disk"), med.devPath, med.Describe())

	if med.link != "" {
		ui.Say("     %s    %s", ui.Style(ui.Dim, "id"), med.link)
	}

	ui.Say("     %s  %s, through a privileged job in %s", ui.Style(ui.Dim, "node"), n.name, flashNamespace)

	switch {
	case confirm != "" && strings.TrimPrefix(confirm, "/dev/") != med.ID:
		return fmt.Errorf("--confirm says %s, though we'd write to %s. Nothing was written", confirm, med.ID)
	case confirm == "":
		p := ui.NewPrompter(false)
		if !p.Interactive() {
			return fmt.Errorf("we need your OK to erase %s. Run it on a terminal, or pass --confirm %s", med.ID, med.ID)
		}

		answer, err := p.Ask("Write the image to "+med.ID+" on "+name+"? (Disk will be erased. Type its name to confirm)", "")
		if err != nil {
			return err
		}

		if strings.TrimPrefix(strings.TrimSpace(answer), "/dev/") != med.ID {
			ui.Info("Stopped, and nothing was written")

			return nil
		}
	}

	log, err := n.flash(ctx, med, name, iso)
	if err != nil {
		return err
	}

	ui.Hint("You can see its log for a week with %s", ui.Code(log))
	ui.Hint("The machine boots this ISO the next time it can't boot from its system disk, e.g. after thyra node reset")

	return nil
}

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

// BootMedium is the one disk of a running machine that holds a boot ISO.
func BootMedium(ctx context.Context, bundle *secrets.Bundle, m render.Machine, isoBytes int64) (Medium, error) {
	media, err := machineMedia(ctx, bundle, m, isoBytes)
	if err != nil {
		return Medium{}, fmt.Errorf("couldn't read its disks: %w", err)
	}

	return pickMedium(media, "")
}

// InPlace writes an ISO to the boot medium of a running machine.
func InPlace(ctx context.Context, bundle *secrets.Bundle, endpoint string, m render.Machine, iso string) error {
	st, err := os.Stat(iso)
	if err != nil {
		return err
	}

	med, err := BootMedium(ctx, bundle, m, st.Size())
	if err != nil {
		return err
	}

	ip, err := netip.ParseAddr(m.Address)
	if err != nil {
		return err
	}

	n, err := flashNodeOf(ctx, bundle, endpoint, m.Name, ip)
	if err != nil {
		return err
	}

	_, err = n.flash(ctx, med, m.Name, iso)

	return err
}

// machineMedia reads a running machine's disks with the cluster's own certificates.
func machineMedia(ctx context.Context, bundle *secrets.Bundle, m render.Machine, isoBytes int64) ([]Medium, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	c, ctx, err := rollout.AdminTalos(ctx, bundle, m)
	if err != nil {
		return nil, err
	}
	defer c.Close()

	return readMedia(ctx, c.State(), isoBytes)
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

// flashScript runs in the pod: it checks the disk is still the one Talos named, writes
// what comes on stdin, and compares the medium's first bytes with the ISO's hash. What it
// says ends up in the Job's log, and the reason it fails also in the pod's status.
// It exits with 2 if the medium holds something else than the ISO.
// $1 kernel name, $2 the disk's size, $3 the ISO's size, $4 its sha256.
const flashScript = `set -eu
name=$1 want_bytes=$2 iso_bytes=$3 sum=$4
dev=/host/dev/$name
sys=/sys/class/block/$name
fail() { echo "$1" | tee /dev/termination-log >&2; exit "${2:-1}"; }
[ -b "$dev" ] || fail "$dev isn't a disk"
[ -d "$sys" ] && [ ! -e "$sys/partition" ] || fail "$name isn't a whole disk"
have=$(blockdev --getsize64 "$dev")
[ "$have" = "$want_bytes" ] || fail "$name has $have bytes, though Talos said $want_bytes. Nothing was written"
for h in "$sys"/holders/* "$sys"/"$name"*/holders/*; do
  [ -e "$h" ] && fail "$name is in use by $(basename "$h")"
done
if grep -Eq "^/dev/${name}(p?[0-9]+)? " /proc/1/mounts; then fail "$name is mounted on the node"; fi
echo "Writing $iso_bytes bytes to $name"
dd of="$dev" bs=4M conv=fsync
blockdev --flushbufs "$dev"
blockdev --rereadpt "$dev" 2>/dev/null || true
echo "Reading it back"
got=$(head -c "$iso_bytes" "$dev" | sha256sum | cut -d' ' -f1)
[ "$got" = "$sum" ] || fail "what we read back from $name has the sha256 $got, and the ISO has $sum" 2
echo "$name holds the image, sha256 $got"
`

// flash writes the ISO through a Job with a privileged pod pinned to the node. The Job stays
// for flashJobTTL, so that its log can be read afterwards with the command it returns, unless it never got to write.
func (n *flashNode) flash(ctx context.Context, med Medium, machine, iso string) (log string, err error) {
	rc, kube, node := n.rc, n.kube, n.name

	st, err := os.Stat(iso)
	if err != nil {
		return "", err
	}

	isoBytes := st.Size()

	sum, err := fileSHA256(iso)
	if err != nil {
		return "", err
	}

	f, err := os.Open(iso)
	if err != nil {
		return "", err
	}
	defer f.Close()

	s := ui.Begin("Starting a job on %s", node)

	job, err := kube.BatchV1().Jobs(flashNamespace).Create(ctx, flashJob(node, machine, med, isoBytes, sum), metav1.CreateOptions{})
	if err != nil {
		s.Fail("Couldn't start a job on %s", node)

		return "", fmt.Errorf("couldn't create a job in %s: %w", flashNamespace, err)
	}

	pod, err := waitFlashPod(ctx, kube, job.Name, 3*time.Minute)
	if err != nil {
		s.Fail("The job on %s didn't start", node)
		deleteFlashJob(ctx, kube, job.Name)

		return "", err
	}

	s.Succeed("The job %s is running on %s", job.Name, node)

	s = ui.Begin("Writing %s to %s on %s", ui.DiskSize(isoBytes), med.ID, node)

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
					s.Update("Writing %s to %s on %s, %d%% done", ui.DiskSize(isoBytes), med.ID, node, n*100/isoBytes)
				} else {
					s.Update("Reading it back from %s on %s", med.ID, node)
				}
			}
		}
	}()

	sendErr := podAttach(ctx, rc, pod, &countingReader{r: f, n: &sent})

	// The pod has the last word: the connection can break after it got everything, and it can stop
	// before we've connected. Without the rest of the ISO it fails at once.
	patience := 30 * time.Second
	if sent.Load() == isoBytes {
		patience = 5 * time.Minute
	}

	end, err := waitFlashEnd(ctx, kube, pod, patience)
	if err != nil {
		s.Fail("We don't know if %s on %s holds the image", med.ID, node)

		// One that got everything stops by itself.
		if sent.Load() < isoBytes {
			deleteFlashJob(ctx, kube, job.Name)
		}

		return "", cmp.Or(sendErr, err)
	}

	log = fmt.Sprintf("kubectl -n %s logs job/%s", flashNamespace, job.Name)

	if end.ExitCode != 0 {
		s.Fail("Couldn't write to %s on %s", med.ID, node)
		ui.Hint("You can see its log with %s", ui.Code(log))

		if end.ExitCode == 2 && sendErr != nil && sent.Load() < isoBytes {
			return "", fmt.Errorf("the connection broke, so it didn't get all of the image: %w", sendErr)
		}

		return "", errors.New(cmp.Or(strings.TrimSpace(end.Message), fmt.Sprintf("the job ended with %d (%s)", end.ExitCode, end.Reason)))
	}

	s.Succeed("%s on %s holds the image, sha256 %s", med.ID, node, sum)

	return log, nil
}

func flashJob(node, machine string, med Medium, isoBytes int64, sum string) *batchv1.Job {
	hostPathDir := corev1.HostPathDirectory
	labels := map[string]string{"app.kubernetes.io/name": "thyra-flash", "app.kubernetes.io/managed-by": "thyra"}

	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "thyra-flash-" + machine + "-", Namespace: flashNamespace, Labels: labels},
		Spec: batchv1.JobSpec{
			BackoffLimit:            ptr.To[int32](0), // a second pod would get no ISO
			TTLSecondsAfterFinished: ptr.To(int32(flashJobTTL.Seconds())),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					NodeName:                     node, // pinned: no scheduler, no surprises
					RestartPolicy:                corev1.RestartPolicyNever,
					HostPID:                      true, // to read the node's mount table
					AutomountServiceAccountToken: ptr.To(false),
					// Not the Job's own deadline, which removes the pod, and its log with it.
					ActiveDeadlineSeconds:         ptr.To[int64](3600),
					TerminationGracePeriodSeconds: ptr.To[int64](0),
					Tolerations:                   []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
					Containers: []corev1.Container{{
						Name:  "flash",
						Image: flashJobImage,
						Command: []string{"sh", "-c", flashScript, "thyra-flash",
							med.ID, strconv.FormatUint(med.bytes, 10), strconv.FormatInt(isoBytes, 10), sum},
						// The ISO comes on stdin, which ends with our connection.
						Stdin:                    true,
						StdinOnce:                true,
						TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
						SecurityContext:          &corev1.SecurityContext{Privileged: ptr.To(true)},
						// What's written stays in memory until a slow medium has it. Without a limit, that can fill up
						// a small machine, and Talos then kills the pod that uses the most.
						Resources:    corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")}},
						VolumeMounts: []corev1.VolumeMount{{Name: "dev", MountPath: "/host/dev"}},
					}},
					Volumes: []corev1.Volume{{
						Name:         "dev",
						VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/dev", Type: &hostPathDir}},
					}},
				},
			},
		},
	}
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

type countingReader struct {
	r io.Reader
	n *atomic.Int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))

	return n, err
}
