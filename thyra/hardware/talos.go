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
	r := &reader{ctx: ctx, st: st}

	for _, part := range []struct {
		about string
		read  func() error
	}{
		{"system information", r.system},
		{"processors", r.processors},
		{"memory", r.memory},
		{"PCI devices", r.pci},
	} {
		if err := part.read(); err != nil {
			r.note("%s: %v", part.about, err)
		}
	}

	if err := r.disks(); err != nil {
		return nil, fmt.Errorf("reading its disks: %w", err)
	}

	if err := r.links(); err != nil {
		return nil, fmt.Errorf("reading its links: %w", err)
	}

	// Nobody misses these if they aren't there. Talos only has neighbours since 1.15.
	_ = r.secureBoot()
	_ = r.addresses()
	_ = r.neighbours()

	return &r.Report, nil
}

// reader reads a machine's hardware, one part at a time.
type reader struct {
	Report

	ctx context.Context //nolint:containedctx // it's for one call of FromTalos
	st  state.State
}

func (r *reader) note(format string, a ...any) { r.Notes = append(r.Notes, fmt.Sprintf(format, a...)) }

func (r *reader) system() error {
	info, err := safe.StateGetByID[*talosHW.SystemInformation](r.ctx, r.st, talosHW.SystemInformationID)
	if err != nil {
		return err
	}

	s := info.TypedSpec()
	r.System = System{UUID: s.UUID, Manufacturer: s.Manufacturer, Product: s.ProductName, BIOSVersion: s.BIOSVersion}

	return nil
}

func (r *reader) processors() error {
	cpus, err := safe.StateListAll[*talosHW.Processor](r.ctx, r.st)
	if err != nil {
		return err
	}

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

	return nil
}

func (r *reader) memory() error {
	modules, err := safe.StateListAll[*talosHW.MemoryModule](r.ctx, r.st)
	if err != nil {
		return err
	}

	for m := range modules.All() {
		if size := m.TypedSpec().Size; size > 0 {
			r.Memory += uint64(size) << 20
			r.Modules++
		}
	}

	return nil
}

func (r *reader) secureBoot() error {
	security, err := safe.StateGetByID[*runtime.SecurityState](r.ctx, r.st, runtime.SecurityStateID)
	if err == nil {
		r.SecureBoot = new(security.TypedSpec().SecureBoot)
	}

	return err
}

func (r *reader) pci() error {
	devices, err := safe.StateListAll[*talosHW.PCIDevice](r.ctx, r.st)
	if err != nil {
		return err
	}

	for p := range devices.All() {
		s := p.TypedSpec()
		r.PCI = append(r.PCI, PCI{
			Address: p.Metadata().ID(), ClassID: s.ClassID, VendorID: s.VendorID, ProductID: s.ProductID,
			Vendor: s.Vendor, Product: s.Product, Driver: s.Driver,
		})
	}

	return nil
}

func (r *reader) disks() error {
	disks, err := safe.StateListAll[*block.Disk](r.ctx, r.st)
	if err != nil {
		return err
	}

	on, err := diskContents(r.ctx, r.st)
	if err != nil {
		r.note("what is on its disks: %v", err)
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

	return nil
}

func (r *reader) links() error {
	links, err := safe.StateListAll[*network.LinkStatus](r.ctx, r.st)
	if err != nil {
		return err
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

	slices.SortFunc(r.Links, func(a, b Link) int { return strings.Compare(a.Name, b.Name) })

	return nil
}

// link is the link with that name, or nil if it isn't one of the machine's ports.
func (r *reader) link(name string) *Link {
	if i := slices.IndexFunc(r.Links, func(l Link) bool { return l.Name == name }); i >= 0 {
		return &r.Links[i]
	}

	return nil
}

func (r *reader) addresses() error {
	addresses, err := safe.StateListAll[*network.AddressStatus](r.ctx, r.st)
	if err != nil {
		return err
	}

	for a := range addresses.All() {
		s := a.TypedSpec()
		if l := r.link(s.LinkName); l != nil && s.Address.Addr().Is4() {
			l.Addresses = append(l.Addresses, s.Address.String())
		}
	}

	return nil
}

// neighbours are what the switches say of themselves (LLDP).
func (r *reader) neighbours() error {
	heard, err := safe.StateListAll[*network.LLDPNeighborStatus](r.ctx, r.st)
	if err != nil {
		return err
	}

	for n := range heard.All() {
		l := r.link(n.Metadata().ID())
		if l == nil {
			continue
		}

		for _, s := range n.TypedSpec().Neighbors {
			l.Neighbours = append(l.Neighbours, fmt.Sprintf("%s (%s)", cmp.Or(s.SystemName, s.ChassisID), cmp.Or(s.PortDescription, s.PortID)))
		}
	}

	return nil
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
