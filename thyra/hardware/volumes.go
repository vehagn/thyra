package hardware

import (
	"cmp"
	"math"
	"slices"

	"github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/constants"
	"github.com/siderolabs/talos/pkg/machinery/resources/block"
)

// Volume is a partition that a config has Talos make beside its own, for other data.
type Volume struct {
	Kind, Name string
	// Label is its partition's. Talos finds it again by that, also after a reinstall.
	Label string
	// Selector picks the disks that it can go on, and Min is the room it needs at least.
	Selector string
	Min      uint64

	// Disk is the one that it goes on, or that it's There on already: nil if no disk has the room.
	Disk  *Disk
	There bool
	// Taken are the disks that would have the room if they didn't hold something else.
	Taken []Disk

	provisioning config.VolumeProvisioningConfig
}

// Volumes are the volumes of a config, in the order that Talos makes them.
func Volumes(cfg config.Config) []Volume {
	var out []Volume

	add := func(kind, prefix, name string, p config.VolumeProvisioningConfig) {
		v := Volume{Kind: kind, Name: name, Label: prefix + name, Min: cmp.Or(p.MinSize().ValueOrZero(), 100<<20), provisioning: p}
		if sel, ok := p.DiskSelector().Get(); ok {
			v.Selector = sel.String()
		}

		out = append(out, v)
	}

	for _, v := range cfg.UserVolumeConfigs() {
		if v.Type().ValueOr(block.VolumeTypePartition) == block.VolumeTypePartition {
			add("UserVolumeConfig", constants.UserVolumePrefix, v.Name(), v.Provisioning())
		}
	}

	for _, v := range cfg.RawVolumeConfigs() {
		add("RawVolumeConfig", constants.RawVolumePrefix, v.Name(), v.Provisioning())
	}

	for _, v := range cfg.SwapVolumeConfigs() {
		add("SwapVolumeConfig", constants.SwapVolumePrefix, v.Name(), v.Provisioning())
	}

	// Those that grow last, and the one that takes all that's left after those with a size.
	most := func(v Volume) uint64 { return cmp.Or(v.provisioning.MaxSize().ValueOrZero(), math.MaxUint64) }
	grows := func(v Volume) int {
		if v.provisioning.Grow().ValueOrZero() {
			return 1
		}

		return 0
	}

	slices.SortFunc(out, func(a, b Volume) int {
		return cmp.Or(cmp.Compare(grows(a), grows(b)), cmp.Compare(most(a), most(b)), cmp.Compare(a.Label, b.Label))
	})

	return out
}

// PlaceVolumes works out where Talos puts the volumes of a config once it's installed on one of
// these disks: each on the first disk that its selector picks and that has the room, unless
// it's on another disk already. boot is what Talos's own partitions take beside its data.
func PlaceVolumes(cfg config.Config, disks []Disk, install string, boot uint64) ([]Volume, error) {
	c, free := &checker{r: &Report{Disks: disks}}, map[string]uint64{}

	for _, d := range disks {
		free[d.ID] = d.Free
		if d.ID == install { // wiped
			free[d.ID] = d.Size - min(d.Size, boot)
		}
	}

	take := func(disk string, p config.VolumeProvisioningConfig) error {
		spec := block.PartitionSpec{MaxSize: p.MaxSize().ValueOrZero(), RelativeMaxSize: p.RelativeMaxSize().ValueOrZero(), NegativeMaxSize: p.MaxSizeNegative()}

		size, err := spec.ResolveMaxSize(free[disk])
		if size == 0 || size > free[disk] {
			size = free[disk]
		}

		free[disk] -= size

		return err
	}

	// Talos's own data comes first, on the disk it's installed on unless the config says otherwise.
	own, _ := cfg.Volumes().ByName(constants.EphemeralPartitionLabel)
	on := install

	if sel, ok := own.Provisioning().DiskSelector().Get(); ok && !sel.IsZero() {
		matched, err := c.matchDisks(sel, install)
		if err != nil {
			return nil, err
		}

		if len(matched) > 0 {
			on = matched[0].ID
		}
	}

	if err := take(on, own.Provisioning()); err != nil {
		return nil, err
	}

	volumes := Volumes(cfg)

	for i := range volumes {
		v := &volumes[i]

		if at := slices.IndexFunc(disks, func(d Disk) bool { return d.ID != install && slices.Contains(d.Holds, v.Label) }); at >= 0 {
			v.Disk, v.There = &disks[at], true

			continue
		}

		sel, ok := v.provisioning.DiskSelector().Get()
		if !ok || sel.IsZero() {
			continue
		}

		matched, err := c.matchDisks(sel, install)
		if err != nil {
			return nil, err
		}

		if at := slices.IndexFunc(matched, func(d Disk) bool { return free[d.ID] >= v.Min }); at >= 0 {
			v.Disk = &matched[at]

			if err := take(v.Disk.ID, v.provisioning); err != nil {
				return nil, err
			}

			continue
		}

		v.Taken = slices.DeleteFunc(matched, func(d Disk) bool { return d.ID == install || d.Size < v.Min || len(d.Holds) == 0 })
	}

	return volumes, nil
}
