package hardware

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/dustin/go-humanize"
	"github.com/siderolabs/talos/pkg/machinery/resources/block"
	talosHW "github.com/siderolabs/talos/pkg/machinery/resources/hardware"
	"github.com/siderolabs/talos/pkg/machinery/resources/network"
	"github.com/siderolabs/talos/pkg/machinery/resources/runtime"
)

// FromTalos reads a report from a Talos machine's API (SMBIOS, PCI devices, disks, links,
// Secure Boot). A device's driver is the one Talos's own kernel bound, so a device whose
// driver only an extension brings has none here. What it can't read is left out, with a note.
func FromTalos(ctx context.Context, st state.State, name string) (*Report, error) {
	r := New(name)
	r.Collected = Collected{At: time.Now().UTC(), OS: "Talos", Root: true}
	r.System.Arch = "amd64"

	if si, err := safe.StateGetByID[*talosHW.SystemInformation](ctx, st, talosHW.SystemInformationID); err == nil {
		s := si.TypedSpec()
		r.System.Manufacturer, r.System.Product, r.System.Version = s.Manufacturer, s.ProductName, s.Version
		r.System.Serial, r.System.UUID, r.System.SKU, r.System.BIOS.Version = s.SerialNumber, s.UUID, s.SKUNumber, s.BIOSVersion
	} else {
		addNote(r, "system information: %v", err)
	}

	if cpus, err := safe.StateListAll[*talosHW.Processor](ctx, st); err == nil {
		for p := range cpus.All() {
			s := p.TypedSpec()
			if s.ProductName == "" && s.CoreCount == 0 {
				continue // an empty socket
			}

			r.CPU.Sockets++
			r.CPU.Model, r.CPU.Cores, r.CPU.Threads = s.ProductName, r.CPU.Cores+int(s.CoreCount), r.CPU.Threads+int(s.ThreadCount)
			r.CPU.Vendor = cpuVendor(s.Manufacturer + " " + s.ProductName)
		}
	} else {
		addNote(r, "processors: %v", err)
	}

	if mods, err := safe.StateListAll[*talosHW.MemoryModule](ctx, st); err == nil {
		for m := range mods.All() {
			s := m.TypedSpec()
			if s.Size == 0 {
				continue
			}

			r.Memory.Bytes += uint64(s.Size) << 20
			r.Memory.Modules = append(r.Memory.Modules, Module{
				Locator: s.DeviceLocator, Size: humanize.IBytes(uint64(s.Size) << 20),
				Manufacturer: s.Manufacturer, PartNumber: s.ProductName, Serial: s.SerialNumber,
			})
		}

		if r.Memory.Bytes > 0 {
			r.Memory.Total = humanize.IBytes(r.Memory.Bytes)
		}
	} else {
		addNote(r, "memory: %v", err)
	}

	if sec, err := safe.StateGetByID[*runtime.SecurityState](ctx, st, runtime.SecurityStateID); err == nil {
		on := sec.TypedSpec().SecureBoot
		r.Firmware = Firmware{Boot: "uefi", SecureBoot: &on}
	}

	if pci, err := safe.StateListAll[*talosHW.PCIDevice](ctx, st); err == nil {
		for p := range pci.All() {
			s := p.TypedSpec()
			r.PCI = append(r.PCI, PCI{
				Address: p.Metadata().ID(), Class: s.Class, Subclass: s.Subclass, ClassID: s.ClassID,
				VendorID: s.VendorID, ProductID: s.ProductID, Vendor: s.Vendor, Product: s.Product, Driver: s.Driver,
			})
		}
	} else {
		addNote(r, "PCI devices: %v", err)
	}

	disks, err := safe.StateListAll[*block.Disk](ctx, st)
	if err != nil {
		return nil, fmt.Errorf("reading its disks: %w", err)
	}

	on, err := diskContents(ctx, st)
	if err != nil {
		addNote(r, "what is on its disks: %v", err)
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
			Name: l.Metadata().ID(), Type: "ether", HardwareAddr: s.HardwareAddr.String(), PermanentAddr: s.PermanentAddr.String(),
			MTU: s.MTU, OperationalState: s.OperationalState.String(), BusPath: s.BusPath, PCIID: s.PCIID,
			Driver: s.Driver, DriverVersion: s.DriverVersion, FirmwareVersion: s.FirmwareVersion,
			VendorID: s.VendorID, ProductID: s.ProductID, Vendor: s.Vendor, Product: s.Product,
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

func addNote(r *Report, format string, a ...any) {
	r.Notes = append(r.Notes, fmt.Sprintf(format, a...))
}

// Speed is a link's speed when it has a carrier: 10G, 2.5G, 100M; else "".
func (l Link) Speed() string {
	m := l.SpeedMegabits
	if !l.LinkState || m <= 0 || m == math.MaxUint32 { // the kernel's "unknown", as VMs have it
		return ""
	}

	switch {
	case m >= 1000 && m%1000 == 0:
		return fmt.Sprintf("%dG", m/1000)
	case m > 1000:
		return fmt.Sprintf("%.1fG", float64(m)/1000)
	}

	return fmt.Sprintf("%dM", m)
}
