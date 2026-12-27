//go:build linux

package main

import (
	"bytes"
	"encoding/binary"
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
	"unicode/utf16"

	"golang.org/x/sys/unix"

	"github.com/vehagn/thyra/thyra/bootmedium/protocol"
)

const (
	efivars = "/sys/firmware/efi/efivars"
	// global is what UEFI's own variables go by, and ours what Thyra's do.
	global = "8be4df61-93ca-11d2-aa0d-00e098032b8c"
	ours   = "6d5a1f0e-3f0b-4a59-9d3c-7c1d9a7e4b52"
	// Non-volatile, and for the firmware as well as for Linux.
	attributes = 7
)

// startNext has the firmware start a disk the next time, and only then. It returns the boot
// entry's name.
func startNext(d disk, conf *protocol.Config) (string, error) {
	// The kernel makes this folder when it was started with UEFI.
	if _, err := os.Stat(filepath.Dir(efivars)); errors.Is(err, fs.ErrNotExist) {
		return "", errors.New("the machine wasn't started with UEFI")
	}

	if err := unix.Mount("efivarfs", efivars, "efivarfs", unix.MS_NOSUID, ""); err != nil {
		return "", fmt.Errorf("can't get at the firmware's variables: %w", err)
	}

	// Talos has them mounted as well, and only to be read.
	if err := unix.Mount("efivarfs", efivars, "efivarfs", unix.MS_REMOUNT|unix.MS_NOSUID, ""); err != nil {
		return "", fmt.Errorf("can't change the firmware's variables: %w", err)
	}

	f := firmware{dir: efivars, each: time.Duration(conf.RestartAfter) * time.Second}
	if conf.Wait != nil {
		f.each += time.Duration(max(*conf.Wait, 0)) * time.Second
	}

	return f.startNext(d, time.Now())
}

type firmware struct {
	dir string
	// each is how long a start takes because you've asked for it.
	each time.Duration
}

func (f firmware) startNext(d disk, now time.Time) (string, error) {
	// Don't rely on BootCurrent, since not every firmware has it.
	if some, _ := filepath.Glob(filepath.Join(f.dir, "*-"+global)); len(some) == 0 {
		return "", errors.New("the firmware shows none of its variables")
	}

	i := slices.IndexFunc(d.parts, func(p part) bool { return p.label == "EFI" && p.uuid != "" })
	if i < 0 {
		return "", errors.New("there's no EFI partition on it")
	}

	if err := f.notInCircles(now); err != nil {
		return "", err
	}

	n, name, err := f.entry(d.parts[i])
	if err != nil {
		return "", err
	}

	if err := f.write("BootNext", global, binary.LittleEndian.AppendUint16(nil, n)); err != nil {
		return "", fmt.Errorf("BootNext: %w", err)
	}

	return name, nil
}

const (
	// circle is how often we may have the firmware start the disk within a time, before we take it that it
	// starts the boot medium all the same.
	circle       = 5
	circleWithin = 15 * time.Minute
)

// notInCircles counts how often we got here lately.
func (f firmware) notInCircles(now time.Time) error {
	const name = "ThyraStarts"

	count, since := uint32(0), now.Unix()
	within := circleWithin + circle*f.each

	if data, err := f.read(name, ours); err == nil && len(data) == 12 {
		n, t := binary.LittleEndian.Uint32(data), int64(binary.LittleEndian.Uint64(data[4:])) //nolint:gosec // a time
		if age := now.Unix() - t; age >= 0 && age < int64(within.Seconds()) {
			count, since = n, t
		}
	}

	if count >= circle {
		return fmt.Errorf("the firmware has started the boot medium %d times in %d minutes, though we asked it to start the disk. Put the disk first in its boot order", count+1, int(within.Minutes()))
	}

	data := binary.LittleEndian.AppendUint32(nil, count+1)

	return f.write(name, ours, binary.LittleEndian.AppendUint64(data, uint64(since))) //nolint:gosec // a time
}

// entry is the boot entry that starts a disk from its EFI partition: one that is there, else a new
// one.
func (f firmware) entry(esp part) (uint16, string, error) {
	files, err := filepath.Glob(filepath.Join(f.dir, "Boot[0-9A-F][0-9A-F][0-9A-F][0-9A-F]-"+global))
	if err != nil {
		return 0, "", err
	}

	taken := map[uint16]bool{}

	// Linux stops listing variables if the firmware repeats one, so there may be more entries than we see.
	if order, err := f.read("BootOrder", global); err == nil {
		for ; len(order) >= 2; order = order[2:] {
			taken[binary.LittleEndian.Uint16(order)] = true
		}
	}

	for _, file := range files {
		id := filepath.Base(file)[4:8]

		n, err := strconv.ParseUint(id, 16, 16)
		if err != nil {
			continue
		}

		taken[uint16(n)] = true

		data, err := f.read("Boot"+id, global)
		if err != nil {
			continue
		}

		if name, on := parseEntry(data); on == esp.uuid {
			return uint16(n), "Boot" + id + ", " + name, nil
		}
	}

	for n := uint16(0); n < 0xffff; n++ {
		if taken[n] {
			continue
		}

		entry, err := newEntry(esp)
		if err != nil {
			return 0, "", err
		}

		id := fmt.Sprintf("Boot%04X", n)

		return n, id + ", " + entryName, f.write(id, global, entry)
	}

	return 0, "", errors.New("the firmware has no room for another boot entry")
}

const entryName = "Talos (Thyra)"

// newEntry is an EFI_LOAD_OPTION for the boot loader on an EFI partition.
func newEntry(esp part) ([]byte, error) {
	guid, err := guidBytes(esp.uuid)
	if err != nil {
		return nil, err
	}

	loader := map[string]string{"arm64": `\EFI\BOOT\BOOTAA64.EFI`}[runtime.GOARCH]
	if loader == "" {
		loader = `\EFI\BOOT\BOOTX64.EFI`
	}

	hd := binary.LittleEndian.AppendUint32(nil, esp.number)
	hd = binary.LittleEndian.AppendUint64(hd, esp.start)
	hd = binary.LittleEndian.AppendUint64(hd, esp.sectors)
	hd = append(append(hd, guid...), 2, 2) // GPT, and its signature is a GUID

	path := slices.Concat(node(4, 1, hd), node(4, 4, utf16le(loader)), node(0x7f, 0xff, nil))

	out := binary.LittleEndian.AppendUint32(nil, 1) // active
	out = binary.LittleEndian.AppendUint16(out, uint16(len(path)))

	return slices.Concat(out, utf16le(entryName), path), nil
}

// node is one of a device path's.
func node(kind, sub byte, data []byte) []byte {
	return append(binary.LittleEndian.AppendUint16([]byte{kind, sub}, uint16(len(data)+4)), data...) //nolint:gosec // short
}

// parseEntry reads the name of an EFI_LOAD_OPTION, and the UUID of the GPT partition that it starts
// from, if it says.
func parseEntry(data []byte) (name, uuid string) {
	if len(data) < 6 {
		return "", ""
	}

	length, data := int(binary.LittleEndian.Uint16(data[4:])), data[6:]

	var text []uint16

	for {
		if len(data) < 2 {
			return "", ""
		}

		c := binary.LittleEndian.Uint16(data)
		data = data[2:]

		if c == 0 {
			break
		}

		text = append(text, c)
	}

	name = string(utf16.Decode(text))

	for path := data[:min(length, len(data))]; len(path) >= 4; {
		size := int(binary.LittleEndian.Uint16(path[2:]))
		if size < 4 || size > len(path) || path[0] == 0x7f {
			break
		}

		if path[0] == 4 && path[1] == 1 && size == 42 && path[40] == 2 && path[41] == 2 {
			return name, guidString(path[24:40])
		}

		path = path[size:]
	}

	return name, ""
}

func utf16le(s string) []byte {
	var out []byte
	for _, c := range append(utf16.Encode([]rune(s)), 0) {
		out = binary.LittleEndian.AppendUint16(out, c)
	}

	return out
}

// A GUID has its first three numbers the other way round.
func guidString(b []byte) string {
	return fmt.Sprintf("%08x-%04x-%04x-%x-%x", binary.LittleEndian.Uint32(b), binary.LittleEndian.Uint16(b[4:]), binary.LittleEndian.Uint16(b[6:]), b[8:10], b[10:16])
}

func guidBytes(s string) ([]byte, error) {
	var (
		a    uint32
		b, c uint16
		rest []byte
	)

	if _, err := fmt.Sscanf(strings.Replace(s, "-", " ", 3), "%8x %4x %4x", &a, &b, &c); err != nil || len(s) != 36 {
		return nil, fmt.Errorf("%q isn't a UUID", s)
	}

	if _, err := fmt.Sscanf(strings.ReplaceAll(s[19:], "-", ""), "%x", &rest); err != nil || len(rest) != 8 {
		return nil, fmt.Errorf("%q isn't a UUID", s)
	}

	out := binary.LittleEndian.AppendUint32(nil, a)
	out = binary.LittleEndian.AppendUint16(out, b)

	return append(binary.LittleEndian.AppendUint16(out, c), rest...), nil
}

func (f firmware) read(name, vendor string) ([]byte, error) {
	data, err := os.ReadFile(filepath.Join(f.dir, name+"-"+vendor))
	if err != nil {
		return nil, err
	}

	if len(data) < 4 {
		return nil, errors.New("too short")
	}

	return data[4:], nil
}

// write sets a variable in one go, as efivarfs wants it.
func (f firmware) write(name, vendor string, data []byte) error {
	path := filepath.Join(f.dir, name+"-"+vendor)
	all := append(binary.LittleEndian.AppendUint32(nil, attributes), data...)

	if have, err := os.ReadFile(path); err == nil {
		if bytes.Equal(have, all) {
			return nil
		}

		changeable(path)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	return os.WriteFile(path, all, 0o644)
}

// immutable is FS_IMMUTABLE_FL, which x/sys/unix doesn't have.
const immutable = 0x10

// changeable takes away the flag that keeps a variable that Linux doesn't know from being changed by
// accident.
func changeable(path string) {
	file, err := os.Open(path)
	if err != nil {
		return
	}
	defer file.Close()

	fd := int(file.Fd()) //nolint:gosec // a file descriptor
	if flags, err := unix.IoctlGetInt(fd, unix.FS_IOC_GETFLAGS); err == nil && flags&immutable != 0 {
		_ = unix.IoctlSetPointerInt(fd, unix.FS_IOC_SETFLAGS, flags&^immutable)
	}
}
