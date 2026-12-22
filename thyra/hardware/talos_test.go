package hardware

import (
	"context"
	"strings"
	"testing"

	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/siderolabs/talos/pkg/machinery/resources/block"
)

// A volume only has room where Talos finds nothing, or free space beside partitions of its own
// kind. A disk with an MBR isn't empty, whether or not Talos has looked into its partitions.
func TestWhatDisksHold(t *testing.T) {
	const gb = 1_000_000_000

	ctx, st := context.Background(), state.WrapCore(inmem.NewState())

	for _, id := range []string{"empty", "ceph", "gpt", "mbr", "mbr-too"} {
		d := block.NewDisk(block.NamespaceName, id)
		d.TypedSpec().Size = 480 * gb

		if err := st.Create(ctx, d); err != nil {
			t.Fatal(err)
		}
	}

	for id, spec := range map[string]block.DiscoveredVolumeSpec{
		"empty":    {},
		"ceph":     {Name: "bluestore"},
		"gpt":      {Name: "gpt"},
		"gpt1":     {Parent: "gpt", PartitionLabel: "u-data", Name: "xfs", Size: 100 * gb},
		"mbr":      {},
		"mbr1":     {Parent: "mbr", Name: "ext4", Size: 100 * gb},
		"mbr-too":  {},
		"another1": {Parent: "another", Name: "ext4", Size: gb}, // of a disk that is gone
	} {
		v := block.NewDiscoveredVolume(block.NamespaceName, id)
		*v.TypedSpec() = spec

		if err := st.Create(ctx, v); err != nil {
			t.Fatal(err)
		}
	}

	for id, parent := range map[string]string{"empty": "", "gpt1": "gpt", "mbr1": "mbr", "mbr-too1": "mbr-too"} {
		d := block.NewDevice(block.NamespaceName, id)
		d.TypedSpec().Type, d.TypedSpec().Parent = map[bool]string{true: block.DeviceTypeDisk, false: block.DeviceTypePartition}[parent == ""], parent

		if err := st.Create(ctx, d); err != nil {
			t.Fatal(err)
		}
	}

	r, err := FromTalos(ctx, st, "node-1")
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]struct {
		holds string
		free  uint64
	}{
		"empty": {"", 480 * gb}, "ceph": {"bluestore", 0}, "gpt": {"u-data", 380 * gb}, "mbr": {"ext4", 0}, "mbr-too": {"an unknown partition", 0},
	}

	if len(r.Disks) != len(want) {
		t.Errorf("%d disks, want %d", len(r.Disks), len(want))
	}

	for _, d := range r.Disks {
		if got, w := strings.Join(d.Holds, ", "), want[d.ID]; got != w.holds || d.Free != w.free {
			t.Errorf("%s holds %q with %d free, want %q with %d", d.ID, got, d.Free, w.holds, w.free)
		}
	}
}
