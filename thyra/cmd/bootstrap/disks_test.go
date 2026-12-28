package bootstrap

import (
	"context"
	"os"
	"path/filepath"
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
	t.Parallel()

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

	rep, err := hardware.FromTalos(ctx, st)
	if err != nil {
		t.Fatal(err)
	}

	disks := rep.Disks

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

func TestDiskSelector(t *testing.T) {
	t.Parallel()

	disks := []hardware.Disk{
		{ID: "nvme0n1", DiskSpec: block.DiskSpec{Transport: "nvme", Model: "Micron_7450_MTFDKBA480TFR", BusPath: "/pci0000:00/0000:00:1c.0/0000:04:00.0/nvme"}},
		{ID: "nvme1n1", DiskSpec: block.DiskSpec{Transport: "nvme", Model: "KINGSTON SEDC2000BYM8240G", BusPath: "/pci0000:00/0000:00:1d.0/0000:05:00.0/nvme"}},
		{ID: "sda", DiskSpec: block.DiskSpec{Transport: "sata", Model: "SSD", BusPath: "/pci0000:00/0000:00:17.0/ata1"}},
		{ID: "sdb", DiskSpec: block.DiskSpec{Transport: "sata", Model: "SSD", BusPath: "/pci0000:00/0000:00:17.0/ata2"}},
		{ID: "sdc", DiskSpec: block.DiskSpec{Transport: "usb", Model: "Stick", Serial: "0123"}},
		{ID: "sdd", DiskSpec: block.DiskSpec{Transport: "usb", Model: "Stick"}},
	}

	for i, want := range []struct {
		sel        string
		everywhere bool
	}{
		{`disk.transport == "nvme" && disk.model == "Micron_7450_MTFDKBA480TFR"`, true},
		{`disk.transport == "nvme" && disk.model == "KINGSTON SEDC2000BYM8240G"`, true},
		{`disk.bus_path == "/pci0000:00/0000:00:17.0/ata1"`, true},
		{`disk.bus_path == "/pci0000:00/0000:00:17.0/ata2"`, true},
		{`disk.serial == "0123"`, false}, // no other machine has that disk
		{"", false},
	} {
		sel, everywhere, err := diskSelector(disks[i], disks)
		if sel != want.sel || everywhere != want.everywhere || (sel == "") != (err != nil) {
			t.Errorf("%s: %q, %v, %v; want %+v", disks[i].ID, sel, everywhere, err, want)
		}
	}
}

func TestSetInstallSelector(t *testing.T) {
	t.Parallel()

	file := filepath.Join(t.TempDir(), "install.yaml")
	orig := "# Where it installs.\n#   match: not this one\napiVersion: v1alpha1\nkind: UnattendedInstallConfig\nprovisioning:\n  diskSelector:\n    match: disk.transport == \"nvme\"\n  wipe: true\n"

	if err := os.WriteFile(file, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}

	sel := `disk.transport == "nvme" && disk.model == "KINGSTON SEDC2000BYM8240G"`
	if err := setInstallSelector(file, sel); err != nil {
		t.Fatal(err)
	}

	got, _ := os.ReadFile(file)
	if want := strings.Replace(orig, `match: disk.transport == "nvme"`+"\n", "match: "+sel+"\n", 1); string(got) != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}

	if _, err := configloader.NewFromBytes(got); err != nil {
		t.Errorf("not valid Talos config: %v", err)
	}
}
