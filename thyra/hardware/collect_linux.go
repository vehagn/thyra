//go:build linux

package hardware

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/siderolabs/go-pcidb/pkg/pcidb"
	"github.com/siderolabs/go-smbios/smbios"
	"golang.org/x/sys/unix"
)

// Options say how to collect a report.
type Options struct {
	// Name is the machine's name in the report.
	Name string
	// Thyra is the version of thyra that collects it.
	Thyra string
	// SMART reads each disk's health. It only reads; it starts no self-test.
	SMART bool
}

// Supported is whether a report can be collected here: on Linux, yes.
const Supported = true

// Collect reads this machine's hardware. What it can't read goes in the report's notes;
// it fails only when the context ends.
func Collect(ctx context.Context, o Options) (*Report, error) {
	r := New(o.Name)
	r.Collected = Collected{At: time.Now().UTC().Truncate(time.Second), Thyra: o.Thyra, Root: os.Geteuid() == 0}

	if !r.Collected.Root {
		r.note("not run as root: the UUID, serial numbers, SMART and the TPM need root (sudo)")
	}

	r.Collected.OS = osRelease()

	var uts unix.Utsname
	if err := unix.Uname(&uts); err == nil {
		r.Collected.Kernel = unix.ByteSliceToString(uts.Release[:])
	}

	steps := []func(*Report){
		collectSystem, collectFirmware, collectCPU, collectMemory, collectTPM,
		func(r *Report) { collectDisks(r, o.SMART) }, collectLinks, collectPCI, collectWatchdogs,
	}

	for _, step := range steps {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		step(r)
	}

	return r, nil
}

func (r *Report) note(format string, a ...any) {
	r.Notes = append(r.Notes, fmt.Sprintf(format, a...))
}

// osRelease is the running Linux's PRETTY_NAME.
func osRelease() string {
	for _, p := range []string{"/etc/os-release", "/usr/lib/os-release"} {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}

		for line := range strings.Lines(string(data)) {
			if v, ok := strings.CutPrefix(strings.TrimSpace(line), "PRETTY_NAME="); ok {
				return strings.Trim(v, `"'`)
			}
		}
	}

	return ""
}

// readTrim is a sysfs file's contents without the newline, or "" if it can't be read.
func readTrim(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}

	return string(bytes.TrimSpace(bytes.TrimRight(data, "\x00")))
}

func readInt(path string) (int64, bool) {
	v, err := strconv.ParseInt(readTrim(path), 0, 64)

	return v, err == nil
}

func collectSystem(r *Report) {
	r.System.Arch = runtime.GOARCH

	s, err := smbios.New()
	if err != nil {
		r.note("SMBIOS: %v", err)
		collectSystemFallback(r)

		return
	}

	si := s.SystemInformation
	r.System.UUID = strings.ToLower(si.UUID)
	r.System.Serial = si.SerialNumber
	r.System.Manufacturer = si.Manufacturer
	r.System.Product = si.ProductName
	r.System.Version = si.Version
	r.System.Family = si.Family
	r.System.SKU = si.SKUNumber
	r.System.Board = Board{
		Manufacturer: s.BaseboardInformation.Manufacturer,
		Product:      s.BaseboardInformation.Product,
		Version:      s.BaseboardInformation.Version,
		Serial:       s.BaseboardInformation.SerialNumber,
	}
	r.System.BIOS = BIOS{
		Vendor:      s.BIOSInformation.Vendor,
		Version:     s.BIOSInformation.Version,
		ReleaseDate: s.BIOSInformation.ReleaseDate,
	}

	if ecc := s.PhysicalMemoryArray.MemoryErrorCorrection; ecc != 0 {
		r.Memory.ECC = strings.ToLower(ecc.String())
	}

	for _, m := range s.MemoryDevices {
		mb := m.Size.Megabytes()
		if m.Size == 0x7FFF {
			mb = int(m.ExtendedSize)
		}

		if m.Size == 0 || m.Size == 0xFFFF || mb == 0 {
			continue // an empty slot
		}

		locator := m.DeviceLocator
		if bank := placeholder(m.BankLocator); bank != "" {
			locator += " " + bank
		}

		mod := Module{
			Locator:      locator,
			Size:         humanize.IBytes(uint64(mb) << 20),
			Type:         m.MemoryType.String(),
			Manufacturer: placeholder(m.Manufacturer),
			PartNumber:   placeholder(m.PartNumber),
			Serial:       placeholder(m.SerialNumber),
		}

		if m.Speed != 0 && m.Speed != 0xFFFF {
			mod.Speed = m.Speed.String()
		}

		r.Memory.Modules = append(r.Memory.Modules, mod)
	}

	if r.System.UUID == "" {
		r.note("SMBIOS has no system UUID: Thyra and Talos tell machines apart by it")
	}
}

// collectSystemFallback reads what anyone may read of the DMI data, or a device tree.
func collectSystemFallback(r *Report) {
	dmi := func(f string) string { return readTrim(filepath.Join("/sys/class/dmi/id", f)) }

	r.System.Manufacturer = dmi("sys_vendor")
	r.System.Product = dmi("product_name")
	r.System.Version = dmi("product_version")
	r.System.Family = dmi("product_family")
	r.System.Board = Board{Manufacturer: dmi("board_vendor"), Product: dmi("board_name"), Version: dmi("board_version")}
	r.System.BIOS = BIOS{Vendor: dmi("bios_vendor"), Version: dmi("bios_version"), ReleaseDate: dmi("bios_date")}

	if m := readTrim("/proc/device-tree/model"); m != "" {
		r.System.Model = m
		r.System.Serial = readTrim("/proc/device-tree/serial-number")
	}
}

// The EFI global variable GUID: SecureBoot and SetupMode live under it.
const efiGlobal = "8be4df61-93ca-11d2-aa0d-00e098032b8c"

func collectFirmware(r *Report) {
	if _, err := os.Stat("/sys/firmware/efi"); err != nil {
		r.Firmware.Boot = "bios"

		return
	}

	r.Firmware.Boot = "uefi"
	r.Firmware.SecureBoot = efiBool("SecureBoot")
	r.Firmware.SetupMode = efiBool("SetupMode")
}

// efiBool reads a one-byte EFI variable: four bytes of attributes, then the value.
func efiBool(name string) *bool {
	data, err := os.ReadFile(filepath.Join("/sys/firmware/efi/efivars", name+"-"+efiGlobal))
	if err != nil || len(data) < 5 {
		return nil
	}

	v := data[4] == 1

	return &v
}

func collectCPU(r *Report) {
	data, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		r.note("cpu: %v", err)

		return
	}

	r.CPU = parseCPUInfo(string(data))

	if r.CPU.Model == "" {
		if m := readTrim("/proc/device-tree/compatible"); m != "" {
			r.CPU.Model = strings.ReplaceAll(m, "\x00", ", ")
		}
	}
}

func collectMemory(r *Report) {
	if f, err := os.Open("/proc/meminfo"); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			if v, ok := strings.CutPrefix(sc.Text(), "MemTotal:"); ok {
				kb, _ := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(v), " kB"), 10, 64)
				r.Memory.Bytes = kb << 10
				r.Memory.Total = humanize.IBytes(r.Memory.Bytes)
			}
		}

		f.Close()
	}

	mcs, _ := filepath.Glob("/sys/devices/system/edac/mc/mc[0-9]*")
	for _, mc := range mcs {
		ce, _ := readInt(filepath.Join(mc, "ce_count"))
		ue, _ := readInt(filepath.Join(mc, "ue_count"))
		r.Memory.EDAC = append(r.Memory.EDAC, EDAC{
			Controller:  filepath.Base(mc),
			Name:        readTrim(filepath.Join(mc, "mc_name")),
			Corrected:   uint64(ce),
			Uncorrected: uint64(ue),
		})
	}
}

func collectPCI(r *Report) {
	devs, err := filepath.Glob("/sys/bus/pci/devices/*")
	if err != nil {
		return
	}

	for _, d := range devs {
		vendor, ok1 := readInt(filepath.Join(d, "vendor"))
		product, ok2 := readInt(filepath.Join(d, "device"))
		class, ok3 := readInt(filepath.Join(d, "class"))

		if !ok1 || !ok2 || !ok3 {
			continue
		}

		p := PCI{
			Address:   filepath.Base(d),
			ClassID:   fmt.Sprintf("0x%06x", class),
			VendorID:  fmt.Sprintf("0x%04x", vendor),
			ProductID: fmt.Sprintf("0x%04x", product),
		}

		p.Class, _ = pcidb.LookupClass(uint8(class >> 16))
		p.Subclass, _ = pcidb.LookupSubclass(uint8(class>>16), uint8(class>>8))
		p.Vendor, _ = pcidb.LookupVendor(uint16(vendor))
		p.Product, _ = pcidb.LookupProduct(uint16(vendor), uint16(product))

		if drv, err := os.Readlink(filepath.Join(d, "driver")); err == nil {
			p.Driver = filepath.Base(drv)
		}

		r.PCI = append(r.PCI, p)
	}

	slices.SortFunc(r.PCI, func(a, b PCI) int { return strings.Compare(a.Address, b.Address) })
}

func collectWatchdogs(r *Report) {
	wds, _ := filepath.Glob("/sys/class/watchdog/watchdog[0-9]*")
	for _, wd := range wds {
		w := Watchdog{Device: "/dev/" + filepath.Base(wd), Identity: readTrim(filepath.Join(wd, "identity"))}

		if v, ok := readInt(filepath.Join(wd, "timeout")); ok {
			w.Timeout = int(v)
		}

		if v, ok := readInt(filepath.Join(wd, "max_timeout")); ok {
			w.MaxTimeout = int(v)
		}

		r.Watchdogs = append(r.Watchdogs, w)
	}
}

// exists is whether a path exists.
func exists(path string) bool {
	_, err := os.Stat(path)

	return !errors.Is(err, fs.ErrNotExist)
}
