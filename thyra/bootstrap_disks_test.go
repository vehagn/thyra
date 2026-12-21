package main

import (
	"context"
	"strings"
	"testing"

	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/resources/block"

	"github.com/vehagn/thyra/thyra/hardware"
)

// An H5: two NVMe drives and the eMMC it booted from. The scaffold's old default picked
// both NVMe drives, and Talos wiped the first (the Ceph drive).
func TestInstallDisksH5(t *testing.T) {
	ctx := context.Background()
	st := state.WrapCore(inmem.NewState())

	for id, spec := range map[string]block.DiskSpec{
		"nvme0n1": {Transport: "nvme", Model: "Micron_7450_MTFDKBA480TFR", Size: 480 << 30},
		"nvme1n1": {Transport: "nvme", Model: "KINGSTON SEDC2000BYM8240G", Size: 240 << 30},
		"mmcblk0": {Transport: "mmc", Size: 58 << 30},
		"sr0":     {CDROM: true},
		"loop0":   {Size: 1 << 20},
	} {
		d := block.NewDisk(block.NamespaceName, id)
		*d.TypedSpec() = spec
		if err := st.Create(ctx, d); err != nil {
			t.Fatal(err)
		}
	}

	disks, err := readDisks(ctx, st)
	if err != nil {
		t.Fatal(err)
	}

	if len(disks) != 3 {
		t.Fatalf("disks = %v", disks)
	}

	for selector, want := range map[string][]string{
		`disk.transport == "nvme"`: {"nvme0n1", "nvme1n1"},
		`disk.transport == "nvme" && disk.model.startsWith("KINGSTON SEDC2000B")`: {"nvme1n1"},
		`disk.transport == "sata"`: nil,
	} {
		cfg, err := configloader.NewFromBytes([]byte("apiVersion: v1alpha1\nkind: UnattendedInstallConfig\ninstaller:\n  image: example.com/installer:v1\nprovisioning:\n  diskSelector:\n    match: " + selector + "\n  wipe: true\n"))
		if err != nil {
			t.Fatal(err)
		}

		expr, matched, err := hardware.InstallDisks(cfg, disks)
		if err != nil {
			t.Fatal(err)
		}

		var got []string
		for _, d := range matched {
			got = append(got, d.ID)
		}

		if expr != selector || strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%s: %q picks %v, want %v", selector, expr, got, want)
		}
	}
}

