// Package hardware is what bootstrap reads of a machine before it installs, over Talos's
// API: its UUID, disks, network links, and devices. With those it works out which disk an
// install selector picks, where volumes go, and which system extensions the machine wants.
package hardware

import (
	"fmt"
	"math"

	"github.com/siderolabs/talos/pkg/machinery/resources/block"
)

// Report is one machine's hardware.
type Report struct {
	System System
	// Arch is its architecture, e.g. arm64. Empty when Talos doesn't say.
	Arch string
	CPU  CPU
	// Memory is in bytes, in so many Modules.
	Memory  uint64
	Modules int
	// SecureBoot is whether it's on. Nil when Talos doesn't say.
	SecureBoot *bool
	// TPM is whether it has a TPM 2.0 that is turned on. Nil when Talos doesn't say.
	TPM       *bool
	Disks     []Disk
	Links     []Link
	PCI       []PCI
	Watchdogs []Watchdog
	// Notes are what couldn't be read, and why.
	Notes []string
}

// System is what the machine says it is, from SMBIOS. Thyra knows it by its UUID.
type System struct {
	UUID, Manufacturer, Product, BIOSVersion string
}

// CPU is the processors, all alike as far as Talos cares.
type CPU struct {
	// Vendor is the CPUID vendor string: GenuineIntel, AuthenticAMD, or empty.
	Vendor         string
	Model          string
	Cores, Threads int
}

// Disk is one disk, as Talos's disk.* selectors see it.
type Disk struct {
	// ID is the kernel's name for it (nvme0n1, sda). The kernel numbers disks in the order it
	// finds them, which can differ between boots: select by model, serial, wwid, or bus_path,
	// never by this.
	ID string
	block.DiskSpec
	// Holds is what Talos finds on it: partitions by their labels, else filesystems. Free is
	// what is left beside its partitions, where Talos can make a volume.
	Holds []string
	Free  uint64
}

// Link is one physical network link.
type Link struct {
	Name          string
	PermanentAddr string
	BusPath       string
	Driver        string
	LinkState     bool
	SpeedMegabits int64
	// Addresses are its IPv4 addresses, and Neighbours the switch and port at the other end of
	// its cable, if that announces itself (LLDP, since Talos 1.15).
	Addresses  []string
	Neighbours []string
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

// PCI is one PCI device, and the kernel driver Talos bound to it.
type PCI struct {
	Address   string
	ClassID   string
	VendorID  string
	ProductID string
	Vendor    string
	Product   string
	Driver    string
}

// Watchdog is one hardware watchdog timer, for Talos's WatchdogTimerConfig.
type Watchdog struct {
	Device   string
	Identity string
}
