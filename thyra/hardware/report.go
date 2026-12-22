// Package hardware is what Thyra needs to know about a machine before Talos runs on it:
// its identity, firmware, disks, network links and the rest, read from any Linux the
// machine boots (a Debian or Ubuntu live image, a rescue system), and checked against a
// cluster's Talos documents on the workstation.
//
// The disks and links are described with Talos's own field names, the ones its CEL
// selectors see (disk.model, disk.transport, link.bus_path and so on), so a selector
// written against a report matches the same hardware once Talos runs. Thyra reads them
// the way Talos does: disks through the same library (go-blockdevice), links from the
// same sysfs files and ethtool calls, the UUID from SMBIOS as Talos decodes it.
package hardware

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"go.yaml.in/yaml/v4"

	"github.com/siderolabs/talos/pkg/machinery/resources/block"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
)

// Kind is a hardware report's kind, in the group thyroros.dev.
const Kind = "HardwareReport"

// Report is one machine's hardware, as one Linux saw it at one time. Nothing in it is
// secret, though serial numbers and MACs are better kept out of public repositories.
type Report struct {
	v1alpha1.TypeMeta `yaml:",inline" json:",inline"`
	Metadata          v1alpha1.ObjectMeta `yaml:"metadata" json:"metadata"`

	Collected Collected  `yaml:"collected" json:"collected"`
	System    System     `yaml:"system" json:"system"`
	Firmware  Firmware   `yaml:"firmware" json:"firmware"`
	CPU       CPU        `yaml:"cpu" json:"cpu"`
	Memory    Memory     `yaml:"memory" json:"memory"`
	TPM       *TPM       `yaml:"tpm,omitempty" json:"tpm,omitempty"`
	Disks     []Disk     `yaml:"disks" json:"disks"`
	Links     []Link     `yaml:"links" json:"links"`
	PCI       []PCI      `yaml:"pci,omitempty" json:"pci,omitempty"`
	Watchdogs []Watchdog `yaml:"watchdogs,omitempty" json:"watchdogs,omitempty"`
	// Notes are what could not be read, and why.
	Notes []string `yaml:"notes,omitempty" json:"notes,omitempty"`
}

// Collected is when, where and by what a report was made.
type Collected struct {
	At     time.Time `yaml:"at" json:"at"`
	Thyra  string    `yaml:"thyra" json:"thyra"`
	OS     string    `yaml:"os,omitempty" json:"os,omitempty"`
	Kernel string    `yaml:"kernel,omitempty" json:"kernel,omitempty"`
	// Root is whether it ran as root. Without root, SMBIOS (the UUID), SMART and the TPM
	// can't be read.
	Root bool `yaml:"root" json:"root"`
}

// System is the machine's identity, from SMBIOS (or a device tree, on boards without it).
type System struct {
	// Arch is amd64 or arm64, as Talos names it.
	Arch string `yaml:"arch" json:"arch"`
	// UUID is the SMBIOS system UUID as Talos reports it, ${uuid} in the enrolment URL:
	// what Thyra knows the machine by.
	UUID         string `yaml:"uuid,omitempty" json:"uuid,omitempty"`
	Serial       string `yaml:"serial,omitempty" json:"serial,omitempty"`
	Manufacturer string `yaml:"manufacturer,omitempty" json:"manufacturer,omitempty"`
	Product      string `yaml:"product,omitempty" json:"product,omitempty"`
	Version      string `yaml:"version,omitempty" json:"version,omitempty"`
	Family       string `yaml:"family,omitempty" json:"family,omitempty"`
	SKU          string `yaml:"sku,omitempty" json:"sku,omitempty"`
	// Model is a device tree's model, on boards without SMBIOS.
	Model string `yaml:"model,omitempty" json:"model,omitempty"`
	Board Board  `yaml:"board,omitempty" json:"board,omitzero"`
	BIOS  BIOS   `yaml:"bios,omitempty" json:"bios,omitzero"`
}

// Board is the baseboard.
type Board struct {
	Manufacturer string `yaml:"manufacturer,omitempty" json:"manufacturer,omitempty"`
	Product      string `yaml:"product,omitempty" json:"product,omitempty"`
	Version      string `yaml:"version,omitempty" json:"version,omitempty"`
	Serial       string `yaml:"serial,omitempty" json:"serial,omitempty"`
}

// BIOS is the firmware's own description of itself.
type BIOS struct {
	Vendor      string `yaml:"vendor,omitempty" json:"vendor,omitempty"`
	Version     string `yaml:"version,omitempty" json:"version,omitempty"`
	ReleaseDate string `yaml:"releaseDate,omitempty" json:"releaseDate,omitempty"`
}

// Firmware is how the machine booted this Linux.
type Firmware struct {
	// Boot is uefi or bios (legacy).
	Boot string `yaml:"boot" json:"boot"`
	// SecureBoot is whether UEFI Secure Boot is on. Empty when it couldn't be read.
	SecureBoot *bool `yaml:"secureBoot,omitempty" json:"secureBoot,omitempty"`
	// SetupMode is whether the firmware has no platform key yet, so keys (Talos's own,
	// with Secure Boot) can be enrolled.
	SetupMode *bool `yaml:"setupMode,omitempty" json:"setupMode,omitempty"`
}

// CPU is the processors, all alike as far as Talos cares.
type CPU struct {
	Vendor    string `yaml:"vendor,omitempty" json:"vendor,omitempty"`
	Model     string `yaml:"model,omitempty" json:"model,omitempty"`
	Sockets   int    `yaml:"sockets,omitempty" json:"sockets,omitempty"`
	Cores     int    `yaml:"cores,omitempty" json:"cores,omitempty"`
	Threads   int    `yaml:"threads" json:"threads"`
	Microcode string `yaml:"microcode,omitempty" json:"microcode,omitempty"`
	// Level is the x86-64 microarchitecture level (x86-64-v1 to v4); empty on arm64.
	Level string `yaml:"level,omitempty" json:"level,omitempty"`
	// Virtualisation is vmx (Intel VT-x) or svm (AMD-V) when the CPU offers it to the OS.
	Virtualisation string `yaml:"virtualisation,omitempty" json:"virtualisation,omitempty"`
}

// Memory is the RAM, its modules and their error correction.
type Memory struct {
	Total string `yaml:"total" json:"total"`
	Bytes uint64 `yaml:"bytes" json:"bytes"`
	// ECC is the error correction SMBIOS says the memory array has.
	ECC     string   `yaml:"ecc,omitempty" json:"ecc,omitempty"`
	Modules []Module `yaml:"modules,omitempty" json:"modules,omitempty"`
	// EDAC is the kernel's memory error counters: there is one controller here only when
	// ECC is on and the kernel has a driver for it.
	EDAC []EDAC `yaml:"edac,omitempty" json:"edac,omitempty"`
}

// Module is one memory module.
type Module struct {
	Locator      string `yaml:"locator" json:"locator"`
	Size         string `yaml:"size" json:"size"`
	Type         string `yaml:"type,omitempty" json:"type,omitempty"`
	Speed        string `yaml:"speed,omitempty" json:"speed,omitempty"`
	Manufacturer string `yaml:"manufacturer,omitempty" json:"manufacturer,omitempty"`
	PartNumber   string `yaml:"partNumber,omitempty" json:"partNumber,omitempty"`
	Serial       string `yaml:"serial,omitempty" json:"serial,omitempty"`
}

// EDAC is one memory controller's error counts.
type EDAC struct {
	Controller string `yaml:"controller" json:"controller"`
	Name       string `yaml:"name" json:"name"`
	Corrected  uint64 `yaml:"corrected" json:"corrected"`
	// Uncorrected errors are lost data: replace the memory.
	Uncorrected uint64 `yaml:"uncorrected" json:"uncorrected"`
}

// TPM is the TPM, what it is and what it can do.
type TPM struct {
	// Version is 2.0 or 1.2. Talos's disk encryption and Secure Boot need 2.0.
	Version         string `yaml:"version" json:"version"`
	Device          string `yaml:"device,omitempty" json:"device,omitempty"`
	Manufacturer    string `yaml:"manufacturer,omitempty" json:"manufacturer,omitempty"`
	Vendor          string `yaml:"vendor,omitempty" json:"vendor,omitempty"`
	FirmwareVersion string `yaml:"firmwareVersion,omitempty" json:"firmwareVersion,omitempty"`
	// PCRBanks are the active PCR banks. Talos seals keys to sha256.
	PCRBanks []string `yaml:"pcrBanks,omitempty" json:"pcrBanks,omitempty"`
	// Algorithms the TPM takes (TPM2_TestParms), and those it refuses.
	Algorithms []string `yaml:"algorithms,omitempty" json:"algorithms,omitempty"`
	Refuses    []string `yaml:"refuses,omitempty" json:"refuses,omitempty"`
}

// Disk is one disk, as Talos's disk.* selectors see it, with its SMART health.
type Disk struct {
	// ID is the kernel's name for it here (nvme0n1, sda). The kernel numbers disks in the
	// order it finds them, which can differ under Talos and between boots: select by
	// model, serial, wwid or bus_path, never by this.
	ID             string `yaml:"id" json:"id"`
	block.DiskSpec `yaml:",inline" json:",inline"`
	// RunningOS marks a disk this Linux has mounted: most likely the medium it booted from.
	RunningOS bool `yaml:"running_os,omitempty" json:"running_os,omitempty"`
	// Holds is what Talos finds on it: partitions by their labels, else filesystems. Free is
	// what is left beside its partitions, where Talos can make a volume.
	Holds []string `yaml:"holds,omitempty" json:"holds,omitempty"`
	Free  uint64   `yaml:"free,omitempty" json:"free,omitempty"`
	SMART *SMART   `yaml:"smart,omitempty" json:"smart,omitempty"`
}

// SMART is a disk's health: what Talos's smart resources show, and more for NVMe.
type SMART struct {
	block.SMARTStatusSpec `yaml:",inline" json:",inline"`

	// NVMe only.
	DataRead            string   `yaml:"data_read,omitempty" json:"data_read,omitempty"`
	DataWritten         string   `yaml:"data_written,omitempty" json:"data_written,omitempty"`
	UnsafeShutdowns     uint64   `yaml:"unsafe_shutdowns,omitempty" json:"unsafe_shutdowns,omitempty"`
	ErrorLogEntries     uint64   `yaml:"error_log_entries,omitempty" json:"error_log_entries,omitempty"`
	WarningTempMinutes  uint32   `yaml:"warning_temperature_minutes,omitempty" json:"warning_temperature_minutes,omitempty"`
	CriticalTempMinutes uint32   `yaml:"critical_temperature_minutes,omitempty" json:"critical_temperature_minutes,omitempty"`
	Sensors             []uint32 `yaml:"sensors,omitempty" json:"sensors,omitempty"`
	// WarningTemperature and CriticalTemperature are the drive's own limits, in °C.
	WarningTemperature  uint32 `yaml:"warning_temperature,omitempty" json:"warning_temperature,omitempty"`
	CriticalTemperature uint32 `yaml:"critical_temperature,omitempty" json:"critical_temperature,omitempty"`

	// Error is why SMART couldn't be read.
	Error string `yaml:"error,omitempty" json:"error,omitempty"`
}

// Link is one physical network link, as Talos's link.* selectors see it: the field
// names are those of the selectors. MACs are written as text; in a selector, compare
// them with mac(link.permanent_addr) == "00:11:22:33:44:55".
type Link struct {
	// Name is this Linux's name for it. Talos names links the same predictable way
	// (enp1s0), but select by bus_path or permanent_addr, not by name.
	Name             string `yaml:"name" json:"name"`
	Type             string `yaml:"type" json:"type"`
	HardwareAddr     string `yaml:"hardware_addr,omitempty" json:"hardware_addr,omitempty"`
	PermanentAddr    string `yaml:"permanent_addr,omitempty" json:"permanent_addr,omitempty"`
	MTU              uint32 `yaml:"mtu,omitempty" json:"mtu,omitempty"`
	OperationalState string `yaml:"operational_state,omitempty" json:"operational_state,omitempty"`
	BusPath          string `yaml:"bus_path,omitempty" json:"bus_path,omitempty"`
	PCIID            string `yaml:"pciid,omitempty" json:"pciid,omitempty"`
	Driver           string `yaml:"driver,omitempty" json:"driver,omitempty"`
	DriverVersion    string `yaml:"driver_version,omitempty" json:"driver_version,omitempty"`
	FirmwareVersion  string `yaml:"firmware_version,omitempty" json:"firmware_version,omitempty"`
	VendorID         string `yaml:"vendor_id,omitempty" json:"vendor_id,omitempty"`
	ProductID        string `yaml:"product_id,omitempty" json:"product_id,omitempty"`
	Vendor           string `yaml:"vendor,omitempty" json:"vendor,omitempty"`
	Product          string `yaml:"product,omitempty" json:"product,omitempty"`
	LinkState        bool   `yaml:"link_state" json:"link_state"`
	SpeedMegabits    int64  `yaml:"speed_megabits,omitempty" json:"speed_megabits,omitempty"`
	Duplex           string `yaml:"duplex,omitempty" json:"duplex,omitempty"`
	// Addresses are its IPv4 addresses, and Neighbours the switch and port at the other end of
	// its cable, if that announces itself (LLDP, since Talos 1.15). Only read from Talos.
	Addresses  []string `yaml:"addresses,omitempty" json:"addresses,omitempty"`
	Neighbours []string `yaml:"neighbours,omitempty" json:"neighbours,omitempty"`
}

// PCI is one PCI device: what it is, and the kernel driver this Linux bound to it.
type PCI struct {
	Address   string `yaml:"address" json:"address"`
	Class     string `yaml:"class,omitempty" json:"class,omitempty"`
	Subclass  string `yaml:"subclass,omitempty" json:"subclass,omitempty"`
	ClassID   string `yaml:"class_id" json:"class_id"`
	VendorID  string `yaml:"vendor_id" json:"vendor_id"`
	ProductID string `yaml:"product_id" json:"product_id"`
	Vendor    string `yaml:"vendor,omitempty" json:"vendor,omitempty"`
	Product   string `yaml:"product,omitempty" json:"product,omitempty"`
	Driver    string `yaml:"driver,omitempty" json:"driver,omitempty"`
}

// Watchdog is one hardware watchdog timer, for Talos's WatchdogTimerConfig.
type Watchdog struct {
	Device   string `yaml:"device" json:"device"`
	Identity string `yaml:"identity,omitempty" json:"identity,omitempty"`
	// Timeout and MaxTimeout are in seconds.
	Timeout    int `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	MaxTimeout int `yaml:"maxTimeout,omitempty" json:"maxTimeout,omitempty"`
}

// New is an empty report for a machine.
func New(name string) *Report {
	return &Report{
		TypeMeta: v1alpha1.TypeMeta{APIVersion: v1alpha1.APIVersion, Kind: Kind},
		Metadata: v1alpha1.ObjectMeta{Name: name},
	}
}

// Marshal is the report as YAML, with a header that says what it is.
func (r *Report) Marshal() ([]byte, error) {
	data, err := v1alpha1.Marshal(r)
	if err != nil {
		return nil, err
	}

	header := "# " + r.Metadata.Name + "'s hardware, read by thyra hardware report on " +
		r.Collected.At.UTC().Format("2006-01-02") + ".\n" +
		"# disks and links use the field names of Talos's selectors (disk.model, link.bus_path).\n"

	return append([]byte(header), data...), nil
}

// Load reads a report from a file.
func Load(path string) (*Report, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	return Parse(data)
}

// Parse reads a report.
func Parse(data []byte) (*Report, error) {
	var r Report

	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)

	if err := dec.Decode(&r); err != nil {
		return nil, err
	}

	switch {
	case r.APIVersion != v1alpha1.APIVersion:
		return nil, fmt.Errorf("apiVersion %q: want %s", r.APIVersion, v1alpha1.APIVersion)
	case r.Kind != Kind:
		return nil, fmt.Errorf("kind %q: want %s", r.Kind, Kind)
	case r.Metadata.Name == "":
		return nil, errors.New("metadata.name is empty")
	}

	return &r, nil
}

// placeholder is the text firmware leaves in a field nobody filled in.
func placeholder(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "default string", "to be filled by o.e.m.", "system serial number", "system product name",
		"system manufacturer", "system version", "not specified", "not applicable", "none", "0", "0123456789":
		return ""
	}

	return strings.TrimSpace(s)
}
