//go:build linux

package hardware

import (
	"bufio"
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	blkdev "github.com/siderolabs/go-blockdevice/v2/block"
	"github.com/siderolabs/talos/pkg/machinery/resources/block"
	"golang.org/x/sys/unix"
)

// collectDisks reads every disk as Talos's disks controller does: the same library, the
// same properties, the same serial fallback for ATA and SCSI disks.
func collectDisks(r *Report, withSMART bool) {
	entries, err := os.ReadDir("/sys/block")
	if err != nil {
		r.note("disks: %v", err)

		return
	}

	symlinks := diskSymlinks()
	mounted := mountedDisks()

	var (
		unopened []string
		openErr  error
	)

	for _, e := range entries {
		name := e.Name()

		// A live system's own loop and RAM disks aren't the machine's.
		if strings.HasPrefix(name, "loop") || strings.HasPrefix(name, "ram") || strings.HasPrefix(name, "zram") {
			continue
		}

		d, ok, err := readDisk(r, name)
		if !ok {
			continue
		}

		opened := err == nil
		if !opened {
			unopened = append(unopened, name)
			openErr = cmp.Or(openErr, err)
		}

		d.Symlinks = symlinks[name]
		d.RunningOS = mounted[name]

		if withSMART && opened && !d.CDROM {
			d.SMART = readSMART("/dev/"+name, d.Rotational)
		}

		r.Disks = append(r.Disks, d)
	}

	slices.SortFunc(r.Disks, func(a, b Disk) int { return strings.Compare(a.ID, b.ID) })

	if len(unopened) > 0 {
		r.note("disks: couldn't open %s (%v): only what sysfs shows, no SMART", strings.Join(unopened, ", "), openErr)
	}
}

// readDisk is one disk, and why it couldn't be opened if it couldn't. ok is false for what
// Talos doesn't list either: empty devices and device-mapper devices private to a tool.
func readDisk(r *Report, name string) (d Disk, ok bool, openErr error) {
	sys := filepath.Join("/sys/block", name)
	d = Disk{ID: name}
	d.DevPath = filepath.Join("/dev", name)

	bd, err := blkdev.NewFromPath(filepath.Join("/dev", name))
	if err != nil {
		// Not root: what anyone may read.
		sectors, _ := readInt(filepath.Join(sys, "size"))
		if sectors <= 0 {
			return d, false, err
		}

		d.SetSize(uint64(sectors) * 512)
		d.Model = readTrim(filepath.Join(sys, "device/model"))
		d.Serial = readTrim(filepath.Join(sys, "device/serial"))
		d.WWID = cmp.Or(readTrim(filepath.Join(sys, "wwid")), readTrim(filepath.Join(sys, "device/wwid")))
		rot, _ := readInt(filepath.Join(sys, "queue/rotational"))
		d.Rotational = rot == 1

		return d, true, err
	}

	defer bd.Close() //nolint:errcheck

	size, err := bd.GetSize()
	if err != nil || size == 0 {
		return d, false, nil
	}

	if private, _ := bd.IsPrivateDeviceMapper(); private { //nolint:errcheck
		return d, false, nil
	}

	cd := bd.IsCD()
	if cd && bd.IsCDNoMedia() {
		size = 0
	}

	spec := block.DiskSpec{DevPath: filepath.Join("/dev", name)}
	spec.SetSize(size)
	spec.IOSize, _ = bd.GetIOSize() //nolint:errcheck
	spec.SectorSize = bd.GetSectorSize()
	spec.Readonly, _ = bd.IsReadOnly() //nolint:errcheck
	spec.CDROM = cd

	props, err := bd.GetProperties()
	if err != nil {
		r.note("disk %s: %v", name, err)
	}

	if props != nil {
		spec.Model = props.Model
		spec.Serial = props.Serial
		spec.Modalias = props.Modalias
		spec.WWID = props.WWID
		spec.UUID = props.UUID
		spec.BusPath = props.BusPath
		spec.SubSystem = props.SubSystem
		spec.Transport = props.Transport
		spec.Rotational = props.Rotational
		spec.DeviceMapperName = props.DeviceMapperName
		spec.DeviceMapperUUID = props.DeviceMapperUUID
		spec.DeviceMapperKind = props.DeviceMapperKind
		spec.FirmwareVersion = props.FirmwareRevision

		// Talos asks udev's ata_id or scsi_id when the kernel has no serial; udev's
		// database holds what they said.
		if spec.Serial == "" && (props.Transport == "ata" || props.Transport == "scsi") {
			spec.Serial = udevSerial(sys)
		}
	}

	d.DiskSpec = spec

	return d, true, nil
}

// udevSerial is ID_SERIAL (else ID_SERIAL_SHORT) from udev's database, as Talos takes it.
func udevSerial(sys string) string {
	dev := readTrim(filepath.Join(sys, "dev")) // major:minor

	f, err := os.Open(filepath.Join("/run/udev/data", "b"+dev))
	if err != nil {
		return ""
	}
	defer f.Close() //nolint:errcheck

	env := map[string]string{}

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if kv, ok := strings.CutPrefix(sc.Text(), "E:"); ok {
			if k, v, ok := strings.Cut(kv, "="); ok {
				env[k] = v
			}
		}
	}

	return cmp.Or(env["ID_SERIAL"], env["ID_SERIAL_SHORT"])
}

// diskSymlinks are udev's stable names for each disk, by-id and by-path, as Talos's udev
// makes them too.
func diskSymlinks() map[string][]string {
	links := map[string][]string{}

	for _, dir := range []string{"/dev/disk/by-id", "/dev/disk/by-path"} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}

		for _, e := range entries {
			p := filepath.Join(dir, e.Name())

			target, err := filepath.EvalSymlinks(p)
			if err != nil {
				continue
			}

			name := filepath.Base(target)
			links[name] = append(links[name], p)
		}
	}

	return links
}

// mountedDisks are the disks this Linux has a filesystem of mounted: the one it booted
// from, most likely.
func mountedDisks() map[string]bool {
	out := map[string]bool{}

	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return out
	}
	defer f.Close() //nolint:errcheck

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 3 {
			continue
		}

		majMin := fields[2]
		if strings.HasPrefix(majMin, "0:") {
			continue // a virtual filesystem
		}

		for _, disk := range disksOf(majMin, 0) {
			out[disk] = true
		}
	}

	return out
}

// disksOf are the whole disks under a block device: itself, a partition's disk, or what a
// device-mapper or loop device sits on.
func disksOf(majMin string, depth int) []string {
	if depth > 4 {
		return nil
	}

	path, err := filepath.EvalSymlinks(filepath.Join("/sys/dev/block", majMin))
	if err != nil {
		return nil
	}

	if _, err := os.Stat(filepath.Join(path, "partition")); err == nil {
		path = filepath.Dir(path)
	}

	name := filepath.Base(path)

	var out []string

	slaves, _ := os.ReadDir(filepath.Join(path, "slaves"))
	for _, s := range slaves {
		if dev := readTrim(filepath.Join(path, "slaves", s.Name(), "dev")); dev != "" {
			out = append(out, disksOf(dev, depth+1)...)
		}
	}

	if backing := readTrim(filepath.Join(path, "loop/backing_file")); backing != "" {
		var st unix.Stat_t
		if err := unix.Stat(backing, &st); err == nil && st.Dev != 0 {
			out = append(out, disksOf(fmt.Sprintf("%d:%d", unix.Major(st.Dev), unix.Minor(st.Dev)), depth+1)...)
		}
	}

	if len(out) == 0 {
		out = append(out, name)
	}

	return out
}
