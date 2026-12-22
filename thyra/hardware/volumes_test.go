package hardware

import (
	"fmt"
	"strings"
	"testing"

	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/resources/block"
)

// Volumes go where Talos puts them: by their selectors, the ones with a size first, on disks with
// enough free space, and where they are already.
func TestPlaceVolumes(t *testing.T) {
	const gb = 1000 * 1000 * 1000

	volume := func(kind, name, disk, sizes string) string {
		return fmt.Sprintf("---\napiVersion: v1alpha1\nkind: %s\nname: %s\nprovisioning:\n  diskSelector:\n    match: %s\n%s", kind, name, disk, sizes)
	}

	const talos, rest, fifty = "apiVersion: v1alpha1\nkind: VolumeConfig\nname: EPHEMERAL\nprovisioning:\n  maxSize: 100GB\n",
		"  minSize: 1GB\n", "  minSize: 50GB\n  maxSize: 50GB\n"

	const micron = `disk.model == "Micron"`

	for name, c := range map[string]struct {
		config string
		second Disk // beside the one that Talos is installed on
		want   string
	}{
		"beside Talos":        {talos + volume("UserVolumeConfig", "data", "system_disk", rest), Disk{}, "data on nvme1n1"},
		"Talos has all of it": {volume("UserVolumeConfig", "data", "system_disk", rest), Disk{}, "data nowhere"},
		"the one with a size first": {
			talos + volume("UserVolumeConfig", "a", "system_disk", rest) + volume("RawVolumeConfig", "b", "system_disk", fifty) + volume("RawVolumeConfig", "c", "system_disk", "  minSize: 90GB\n  maxSize: 90GB\n"),
			Disk{}, "b on nvme1n1, c nowhere, a on nvme1n1",
		},
		"an empty disk":          {volume("RawVolumeConfig", "osd", micron, rest), Disk{Free: 480 * gb}, "osd on nvme0n1"},
		"a disk that isn't":      {volume("RawVolumeConfig", "osd", micron, rest), Disk{Holds: []string{"bluestore"}}, "osd nowhere, though nvme0n1 holds bluestore"},
		"free space beside that": {volume("RawVolumeConfig", "osd", micron, fifty), Disk{Holds: []string{"debian"}, Free: 60 * gb}, "osd on nvme0n1"},
		"not enough of it":       {volume("RawVolumeConfig", "osd", micron, fifty), Disk{Holds: []string{"debian"}, Free: 40 * gb}, "osd nowhere, though nvme0n1 holds debian"},
		"a disk that is too small": {
			volume("RawVolumeConfig", "osd", micron, "  minSize: 500GB\n  maxSize: 500GB\n"), Disk{Holds: []string{"debian"}}, "osd nowhere",
		},
		"there already":        {volume("UserVolumeConfig", "data", micron, fifty), Disk{Holds: []string{"u-data"}}, "data is on nvme0n1"},
		"another by that name": {volume("RawVolumeConfig", "data", micron, fifty), Disk{Holds: []string{"u-data"}}, "data nowhere, though nvme0n1 holds u-data"},
		"no such disk":         {volume("UserVolumeConfig", "data", `disk.model == "Samsung"`, rest), Disk{Free: 480 * gb}, "data nowhere"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := configloader.NewFromBytes([]byte(strings.TrimPrefix(c.config, "---\n")))
			if err != nil {
				t.Fatal(err)
			}

			c.second.ID, c.second.DiskSpec = "nvme0n1", block.DiskSpec{Transport: "nvme", Model: "Micron", Size: 480 * gb}
			disks := []Disk{c.second, {ID: "nvme1n1", DiskSpec: block.DiskSpec{Transport: "nvme", Model: "Kingston", Size: 240 * gb}, Holds: []string{"u-data"}}}

			volumes, err := PlaceVolumes(cfg, disks, "nvme1n1", 2*gb)
			if err != nil {
				t.Fatal(err)
			}

			var got []string

			for _, v := range volumes {
				s := v.Name + " nowhere"

				switch {
				case v.There:
					s = v.Name + " is on " + v.Disk.ID
				case v.Disk != nil:
					s = v.Name + " on " + v.Disk.ID
				case len(v.Taken) > 0:
					s += ", though " + v.Taken[0].ID + " holds " + strings.Join(v.Taken[0].Holds, ", ")
				}

				got = append(got, s)
			}

			if s := strings.Join(got, ", "); s != c.want {
				t.Errorf("%s, want %s", s, c.want)
			}
		})
	}
}
