package flash

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/resources/block"

	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/ui"
)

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

	found, err := safe.StateListAll[*block.DiscoveredVolume](ctx, st)
	if err != nil {
		return nil, fmt.Errorf("reading what is on its disks: %w", err)
	}

	volumes, err := safe.StateListAll[*block.VolumeStatus](ctx, st)
	if err != nil {
		return nil, fmt.Errorf("reading Talos's volumes: %w", err)
	}

	system, err := block.GetSystemDisk(ctx, st)
	if err != nil {
		return nil, err
	}

	var out []Medium

	for d := range disks.All() {
		s, id := d.TypedSpec(), d.Metadata().ID()

		if s.CDROM || strings.HasPrefix(id, "loop") || strings.HasPrefix(id, "zram") || strings.HasPrefix(id, "ram") {
			continue
		}

		m := Medium{
			ID: id, devPath: cmp.Or(s.DevPath, "/dev/"+id), model: s.Model, transport: s.Transport, bytes: s.Size, link: byIDLink(s.Symlinks),
		}

		for v := range found.All() {
			if vs := v.TypedSpec(); vs.DevPath == m.devPath || vs.ParentDevPath == m.devPath {
				m.holdsVolume(vs)
			}
		}

		for v := range volumes.All() {
			if vs := v.TypedSpec(); strings.HasPrefix(vs.Location, m.devPath) || strings.HasPrefix(vs.ParentLocation, m.devPath) {
				m.refuse("Talos has its volume " + v.Metadata().ID() + " on it")
			}
		}

		if system != nil && (system.DiskID == id || system.DevPath == m.devPath) {
			m.refuse("it's Talos's system disk")
		}

		if s.Readonly {
			m.refuse("it's read-only")
		}

		if s.DeviceMapperName != "" || strings.HasPrefix(id, "dm-") || strings.HasPrefix(id, "md") {
			m.refuse("it's a virtual disk")
		}

		if s.Size < uint64(isoBytes) { //nolint:gosec // file sizes are positive
			m.refuse("it's smaller than the ISO")
		}

		out = append(out, m)
	}

	slices.SortFunc(out, func(a, b Medium) int { return strings.Compare(a.ID, b.ID) })

	return out, nil
}

// refuse says why the disk can't be written. The first reason is the one that counts.
func (m *Medium) refuse(why string) { m.refused = cmp.Or(m.refused, why) }

// holdsVolume takes note of something that's on the disk.
func (m *Medium) holdsVolume(v *block.DiscoveredVolumeSpec) {
	if slices.Contains(talosSystemLabels, v.PartitionLabel) && !strings.HasPrefix(m.refused, "it has Talos's") {
		m.refused = "it has Talos's " + v.PartitionLabel + " partition" // whatever else is on it
	}

	if v.Name == "" {
		return
	}

	m.ISO = m.ISO || v.Name == "iso9660"

	if !slices.Contains(m.holds, v.Name) {
		m.holds = append(m.holds, v.Name)
	}

	if !slices.Contains(mediumFS, v.Name) {
		m.refuse("it holds " + v.Name)
	}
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
