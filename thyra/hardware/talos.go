package hardware

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/siderolabs/talos/pkg/machinery/resources/block"
	talosHW "github.com/siderolabs/talos/pkg/machinery/resources/hardware"
	"github.com/siderolabs/talos/pkg/machinery/resources/network"
	"github.com/siderolabs/talos/pkg/machinery/resources/runtime"
)

// FromTalos reads a machine's hardware from its Talos API. A device's driver is the one
// Talos's own kernel bound, so a device whose driver only an extension brings has none here.
// Without its disks and links that's an error. Anything else it can't read is left out, with
// a note.
func FromTalos(ctx context.Context, st state.State) (*Report, error) {
	r := &Report{}

	note := func(format string, a ...any) { r.Notes = append(r.Notes, fmt.Sprintf(format, a...)) }

	if si, err := safe.StateGetByID[*talosHW.SystemInformation](ctx, st, talosHW.SystemInformationID); err == nil {
		s := si.TypedSpec()
		r.System = System{UUID: s.UUID, Manufacturer: s.Manufacturer, Product: s.ProductName, BIOSVersion: s.BIOSVersion}
	} else {
		note("system information: %v", err)
	}

	if cpus, err := safe.StateListAll[*talosHW.Processor](ctx, st); err == nil {
		for p := range cpus.All() {
			s := p.TypedSpec()
			if s.ProductName == "" && s.CoreCount == 0 {
				continue // an empty socket
			}

			r.CPU = CPU{
				Vendor: cpuVendor(s.Manufacturer + " " + s.ProductName), Model: s.ProductName,
				Cores: r.CPU.Cores + int(s.CoreCount), Threads: r.CPU.Threads + int(s.ThreadCount),
			}
		}
	} else {
		note("processors: %v", err)
	}

	if mods, err := safe.StateListAll[*talosHW.MemoryModule](ctx, st); err == nil {
		for m := range mods.All() {
			if size := m.TypedSpec().Size; size > 0 {
				r.Memory += uint64(size) << 20
				r.Modules++
			}
		}
	} else {
		note("memory: %v", err)
	}

	if sec, err := safe.StateGetByID[*runtime.SecurityState](ctx, st, runtime.SecurityStateID); err == nil {
		r.SecureBoot = new(sec.TypedSpec().SecureBoot)
	}

	if pci, err := safe.StateListAll[*talosHW.PCIDevice](ctx, st); err == nil {
		for p := range pci.All() {
			s := p.TypedSpec()
			r.PCI = append(r.PCI, PCI{
				Address: p.Metadata().ID(), ClassID: s.ClassID, VendorID: s.VendorID, ProductID: s.ProductID,
				Vendor: s.Vendor, Product: s.Product, Driver: s.Driver,
			})
		}
	} else {
		note("PCI devices: %v", err)
	}

	disks, err := safe.StateListAll[*block.Disk](ctx, st)
	if err != nil {
		return nil, fmt.Errorf("reading its disks: %w", err)
	}

	on, err := diskContents(ctx, st)
	if err != nil {
		note("what is on its disks: %v", err)
	}

	for d := range disks.All() {
		s, id := d.TypedSpec(), d.Metadata().ID()
		if s.Readonly || s.CDROM || strings.HasPrefix(id, "loop") {
			continue
		}

		disk := Disk{ID: id, DiskSpec: *s, Holds: on[id].holds}
		if on != nil && !on[id].full {
			disk.Free = s.Size - min(on[id].used, s.Size)
		}

		r.Disks = append(r.Disks, disk)
	}

	links, err := safe.StateListAll[*network.LinkStatus](ctx, st)
	if err != nil {
		return nil, fmt.Errorf("reading its links: %w", err)
	}

	for l := range links.All() {
		s := l.TypedSpec()
		if !s.Physical() {
			continue
		}

		r.Links = append(r.Links, Link{
			Name: l.Metadata().ID(), PermanentAddr: s.PermanentAddr.String(), BusPath: s.BusPath, Driver: s.Driver,
			LinkState: s.LinkState, SpeedMegabits: int64(s.SpeedMegabits),
		})
	}

	at := func(name string) int { return slices.IndexFunc(r.Links, func(l Link) bool { return l.Name == name }) }

	if addresses, err := safe.StateListAll[*network.AddressStatus](ctx, st); err == nil {
		for a := range addresses.All() {
			if i := at(a.TypedSpec().LinkName); i >= 0 && a.TypedSpec().Address.Addr().Is4() {
				r.Links[i].Addresses = append(r.Links[i].Addresses, a.TypedSpec().Address.String())
			}
		}
	}

	if heard, err := safe.StateListAll[*network.LLDPNeighborStatus](ctx, st); err == nil { // not before Talos 1.15
		for n := range heard.All() {
			if i := at(n.Metadata().ID()); i >= 0 {
				for _, s := range n.TypedSpec().Neighbors {
					r.Links[i].Neighbours = append(r.Links[i].Neighbours, fmt.Sprintf("%s (%s)", cmp.Or(s.SystemName, s.ChassisID), cmp.Or(s.PortDescription, s.PortID)))
				}
			}
		}
	}

	slices.SortFunc(r.Links, func(a, b Link) int { return strings.Compare(a.Name, b.Name) })

	return r, nil
}

// contents are what Talos finds on a disk.
type contents struct {
	holds []string
	// used is what its partitions have. A disk is full, whatever they have, when Talos can't
	// add one: a filesystem has all of it, or the partition table isn't GPT.
	used uint64
	full bool
}

// diskContents is what Talos finds on each disk, by the disk's name.
func diskContents(ctx context.Context, st state.State) (map[string]contents, error) {
	volumes, err := safe.StateListAll[*block.DiscoveredVolume](ctx, st)
	if err != nil {
		return nil, err
	}

	devices, err := safe.StateListAll[*block.Device](ctx, st)
	if err != nil {
		return nil, err
	}

	out, tables, found := map[string]contents{}, map[string]string{}, map[string]bool{}

	for v := range volumes.All() {
		s := v.TypedSpec()
		id, what := cmp.Or(s.Parent, v.Metadata().ID()), cmp.Or(s.PartitionLabel, s.Name)
		disk := out[id]
		found[v.Metadata().ID()] = true

		switch {
		case s.Parent != "":
			disk.used += s.Size
			disk.holds = append(disk.holds, cmp.Or(what, "an unknown partition"))
		case what == "" || what == "gpt": // the disk itself is among them, with its partition table as its name
			tables[id] = what
		default:
			disk.full = true
			disk.holds = append(disk.holds, what)
		}

		out[id] = disk
	}

	for id, disk := range out {
		if tables[id] == "" && disk.used > 0 {
			disk.full = true
			out[id] = disk
		}
	}

	// Talos may take a disk with an MBR for an empty one. The kernel knows its partitions.
	for d := range devices.All() {
		if s := d.TypedSpec(); s.Type == block.DeviceTypePartition && s.Parent != "" && !found[d.Metadata().ID()] {
			disk := out[s.Parent]
			disk.holds, disk.full = append(disk.holds, cmp.Or(s.PartitionName, "an unknown partition")), true
			out[s.Parent] = disk
		}
	}

	return out, nil
}

// cpuVendor is the CPUID vendor string for what SMBIOS says.
func cpuVendor(s string) string {
	switch l := strings.ToLower(s); {
	case strings.Contains(l, "intel"):
		return "GenuineIntel"
	case strings.Contains(l, "amd"):
		return "AuthenticAMD"
	}

	return ""
}
