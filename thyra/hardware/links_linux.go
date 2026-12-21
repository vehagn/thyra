//go:build linux

package hardware

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/safchain/ethtool"
	"github.com/siderolabs/go-pcidb/pkg/pcidb"
	"github.com/siderolabs/talos/pkg/machinery/nethelpers"
)

// collectLinks reads every physical network link the way Talos's link status controller
// does: sysfs for the bus path, PCI ID and driver; ethtool for the permanent MAC, the
// driver's version and the firmware's; the PCI database for the names.
func collectLinks(r *Report) {
	entries, err := os.ReadDir("/sys/class/net")
	if err != nil {
		r.note("links: %v", err)

		return
	}

	et, err := ethtool.NewEthtool()
	if err != nil {
		r.note("links: ethtool: %v", err)
	} else {
		defer et.Close()
	}

	for _, e := range entries {
		name := e.Name()
		sys := filepath.Join("/sys/class/net", name)

		if _, err := os.Stat(filepath.Join(sys, "device")); err != nil {
			continue // virtual: lo, bridges, VLANs, tunnels
		}

		l := Link{Name: name, HardwareAddr: readTrim(filepath.Join(sys, "address"))}

		if t, ok := readInt(filepath.Join(sys, "type")); ok {
			l.Type = nethelpers.LinkType(t).String()
		}

		if mtu, ok := readInt(filepath.Join(sys, "mtu")); ok {
			l.MTU = uint32(mtu)
		}

		l.OperationalState = readTrim(filepath.Join(sys, "operstate"))
		carrier, _ := readInt(filepath.Join(sys, "carrier"))
		l.LinkState = carrier == 1

		if l.LinkState {
			if speed, ok := readInt(filepath.Join(sys, "speed")); ok && speed > 0 {
				l.SpeedMegabits = speed
			}

			if d := readTrim(filepath.Join(sys, "duplex")); d == "full" || d == "half" {
				l.Duplex = strings.ToUpper(d[:1]) + d[1:]
			}
		}

		if info, err := nethelpers.GetDeviceInfo(name); err == nil && info != nil {
			l.BusPath, l.PCIID, l.Driver = info.BusPath, info.PCIID, info.Driver
		}

		var busInfo string

		if et != nil {
			if drv, err := et.DriverInfo(name); err == nil {
				busInfo = drv.BusInfo
				l.DriverVersion = drv.Version
				l.FirmwareVersion = drv.FwVersion

				if l.Driver == "" {
					l.Driver = drv.Driver
				}

				if l.BusPath == "" {
					l.BusPath = drv.BusInfo
				}
			}

			if perm, err := et.PermAddr(name); err == nil && perm != "" {
				l.PermanentAddr = perm
			}
		}

		// Talos looks the names up by ethtool's bus info; a USB adapter has none.
		if busInfo != "" {
			vendor, ok1 := readInt(fmt.Sprintf("/sys/bus/pci/devices/%s/vendor", busInfo))
			product, ok2 := readInt(fmt.Sprintf("/sys/bus/pci/devices/%s/device", busInfo))

			if ok1 && ok2 {
				l.VendorID = fmt.Sprintf("0x%04x", vendor)
				l.ProductID = fmt.Sprintf("0x%04x", product)
				l.Vendor, _ = pcidb.LookupVendor(uint16(vendor))
				l.Product, _ = pcidb.LookupProduct(uint16(vendor), uint16(product))
			}
		}

		r.Links = append(r.Links, l)
	}
}
