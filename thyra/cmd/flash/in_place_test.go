package flash

import (
	"context"
	"strings"
	"testing"

	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/siderolabs/talos/pkg/machinery/resources/block"
)

// installedMachine is a machine in the cluster as Talos shows it: Talos installed on one
// NVMe drive, Ceph on the other, its boot ISO on an eMMC, a blank USB stick, and a loop
// device of an extension.
func installedMachine(t *testing.T) state.State {
	t.Helper()

	ctx := context.Background()
	st := state.WrapCore(inmem.NewState())

	must := func(err error) {
		t.Helper()

		if err != nil {
			t.Fatal(err)
		}
	}

	for id, spec := range map[string]block.DiskSpec{
		"nvme0n1": {DevPath: "/dev/nvme0n1", Transport: "nvme", Model: "Ceph drive", Size: 480 << 30},
		"nvme1n1": {DevPath: "/dev/nvme1n1", Transport: "nvme", Model: "OS drive", Size: 240 << 30},
		"mmcblk0": {DevPath: "/dev/mmcblk0", Transport: "mmc", Size: 58 << 30, Symlinks: []string{"/dev/disk/by-path/x", "/dev/disk/by-id/mmc-A3A561_0x1234"}},
		"sda":     {DevPath: "/dev/sda", Transport: "usb", Model: "Flash Drive", Size: 32 << 30},
		"loop0":   {DevPath: "/dev/loop0", Size: 1 << 20},
	} {
		d := block.NewDisk(block.NamespaceName, id)
		*d.TypedSpec() = spec
		must(st.Create(ctx, d))
	}

	for id, spec := range map[string]block.DiscoveredVolumeSpec{
		"mmcblk0":   {DevPath: "/dev/mmcblk0", Type: "disk", Name: "iso9660", Label: "TALOS_V1_15_0"},
		"mmcblk0p2": {DevPath: "/dev/mmcblk0p2", ParentDevPath: "/dev/mmcblk0", Type: "partition", Name: "vfat"},
		"nvme0n1":   {DevPath: "/dev/nvme0n1", Type: "disk", Name: "bluestore"},
		"nvme1n1":   {DevPath: "/dev/nvme1n1", Type: "disk", Name: "gpt"},
		"nvme1n1p1": {DevPath: "/dev/nvme1n1p1", ParentDevPath: "/dev/nvme1n1", Type: "partition", Name: "vfat", PartitionLabel: "EFI"},
		"nvme1n1p3": {DevPath: "/dev/nvme1n1p3", ParentDevPath: "/dev/nvme1n1", Type: "partition", PartitionLabel: "META"},
		"nvme1n1p4": {DevPath: "/dev/nvme1n1p4", ParentDevPath: "/dev/nvme1n1", Type: "partition", Name: "xfs", PartitionLabel: "STATE"},
	} {
		v := block.NewDiscoveredVolume(block.NamespaceName, id)
		*v.TypedSpec() = spec
		must(st.Create(ctx, v))
	}

	sd := block.NewSystemDisk(block.NamespaceName, block.SystemDiskID)
	*sd.TypedSpec() = block.SystemDiskSpec{DiskID: "nvme1n1", DevPath: "/dev/nvme1n1"}
	must(st.Create(ctx, sd))

	vs := block.NewVolumeStatus(block.NamespaceName, "EPHEMERAL")
	vs.TypedSpec().Location, vs.TypedSpec().ParentLocation = "/dev/nvme1n1p5", "/dev/nvme1n1"
	must(st.Create(ctx, vs))

	return st
}

func TestSystemDisk(t *testing.T) {
	if id, words := readSystemDisk(t.Context(), installedMachine(t)); id != "nvme1n1" || words != "nvme, OS drive, 258 GB" {
		t.Errorf("%s (%s)", id, words)
	}

	if id, _ := readSystemDisk(t.Context(), state.WrapCore(inmem.NewState())); id != "" {
		t.Errorf("a machine without one has %s", id)
	}
}

func TestPickMediumFindsTheISO(t *testing.T) {
	t.Parallel()

	media, err := readMedia(context.Background(), installedMachine(t), 300<<20)
	if err != nil {
		t.Fatal(err)
	}

	if len(media) != 4 {
		t.Fatalf("loop devices are no media: %v", mediaList(media))
	}

	m, err := pickMedium(media, "")
	if err != nil {
		t.Fatal(err)
	}

	if m.ID != "mmcblk0" || m.link != "/dev/disk/by-id/mmc-A3A561_0x1234" || m.bytes != 58<<30 {
		t.Errorf("picked %+v", m)
	}

	for _, want := range []string{"mmcblk0", "/dev/mmcblk0", "/dev/disk/by-id/mmc-A3A561_0x1234"} {
		if m, err := pickMedium(media, want); err != nil || m.ID != "mmcblk0" {
			t.Errorf("--disk %s: %v, %v", want, m.ID, err)
		}
	}
}

func TestPickMediumRefuses(t *testing.T) {
	t.Parallel()

	media, err := readMedia(context.Background(), installedMachine(t), 300<<20)
	if err != nil {
		t.Fatal(err)
	}

	for want, why := range map[string]string{
		"nvme1n1":      "Talos's META partition",
		"/dev/nvme0n1": "it holds bluestore",
		"sdz":          "no disk sdz",
		"loop0":        "no disk loop0",
	} {
		_, err := pickMedium(media, want)
		if err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("--disk %s: %v, want %q", want, err, why)
		}
	}

	// A blank disk is written only when named.
	if m, err := pickMedium(media, "sda"); err != nil || m.ID != "sda" {
		t.Errorf("--disk sda: %v, %v", m.ID, err)
	}

	// Too small for the ISO.
	small, err := readMedia(context.Background(), installedMachine(t), 64<<30)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := pickMedium(small, ""); err == nil || !strings.Contains(err.Error(), "smaller than the ISO") {
		t.Errorf("an ISO larger than the eMMC: %v", err)
	}
}

func TestPickMediumSystemDiskWithoutPartitions(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st := state.WrapCore(inmem.NewState())

	d := block.NewDisk(block.NamespaceName, "vda")
	*d.TypedSpec() = block.DiskSpec{DevPath: "/dev/vda", Size: 10 << 30}

	sd := block.NewSystemDisk(block.NamespaceName, block.SystemDiskID)
	*sd.TypedSpec() = block.SystemDiskSpec{DiskID: "vda", DevPath: "/dev/vda"}

	if err := st.Create(ctx, d); err != nil {
		t.Fatal(err)
	}

	if err := st.Create(ctx, sd); err != nil {
		t.Fatal(err)
	}

	media, err := readMedia(ctx, st, 1<<20)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := pickMedium(media, "vda"); err == nil || !strings.Contains(err.Error(), "system disk") {
		t.Errorf("--disk vda: %v", err)
	}

	if _, err := pickMedium(media, ""); err == nil || !strings.Contains(err.Error(), "no disk on the machine holds a boot ISO") {
		t.Errorf("no ISO anywhere: %v", err)
	}
}

func TestFlashPodIsPinnedAndPrivileged(t *testing.T) {
	t.Parallel()

	p := flashPod("node-1", "thyra-flash-abc")

	if p.Namespace != "kube-system" || p.Spec.NodeName != "node-1" || p.Spec.RestartPolicy != "Never" {
		t.Errorf("pod %s/%s on %q, restart %s", p.Namespace, p.Name, p.Spec.NodeName, p.Spec.RestartPolicy)
	}

	c := p.Spec.Containers[0]
	if c.SecurityContext == nil || c.SecurityContext.Privileged == nil || !*c.SecurityContext.Privileged {
		t.Error("not privileged: it can't open the disk")
	}

	if c.Resources.Limits.Memory().IsZero() {
		t.Error("without a memory limit, what it writes can fill up the machine")
	}

	if !strings.Contains(c.Image, "@sha256:") {
		t.Errorf("image %s is not pinned by digest", c.Image)
	}

	if p.Spec.AutomountServiceAccountToken == nil || *p.Spec.AutomountServiceAccountToken {
		t.Error("the pod needs no Kubernetes token")
	}
}
