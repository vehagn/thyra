//go:build linux

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/vehagn/thyra/thyra/bootmedium/protocol"
)

// disk is one with an installed Talos on it.
type disk struct {
	protocol.Disk

	parts []part
}

type part struct {
	dev, label, uuid string
	number           uint32
	start, sectors   uint64 // of 512 bytes
}

func (d disk) String() string {
	return strings.Join(slices.DeleteFunc([]string{d.Name, d.Model}, func(s string) bool { return s == "" }), ", ")
}

func names(disks []disk) string {
	s := make([]string, len(disks))
	for i, d := range disks {
		s[i] = d.String()
	}

	return strings.Join(s, " and ")
}

// installed are the disks that Talos takes for its own: those with a partition labelled META.
func installed(sys string) ([]disk, error) {
	dirs, err := filepath.Glob(filepath.Join(sys, "block", "*"))
	if err != nil {
		return nil, err
	}

	var out []disk

	for _, dir := range dirs {
		name := filepath.Base(dir)
		d := disk{Disk: protocol.Disk{
			Name: name, Model: read(dir, "device", "model"), Serial: read(dir, "device", "serial"), Bytes: number(read(dir, "size")) * 512,
		}}

		entries, err := os.ReadDir(dir)
		if err != nil {
			continue // it's gone again
		}

		for _, e := range entries {
			at := filepath.Join(dir, e.Name())
			if read(at, "partition") == "" {
				continue
			}

			env := uevent(at)
			d.parts = append(d.parts, part{
				dev: e.Name(), label: env["PARTNAME"], uuid: strings.ToLower(env["PARTUUID"]),
				number: uint32(number(read(at, "partition"))), start: number(read(at, "start")), sectors: number(read(at, "size")), //nolint:gosec // small
			})
		}

		if slices.ContainsFunc(d.parts, func(p part) bool { return p.label == "META" }) {
			out = append(out, d)
		}
	}

	return out, nil
}

func read(path ...string) string {
	data, _ := os.ReadFile(filepath.Join(path...))

	return strings.TrimSpace(string(data))
}

func number(s string) uint64 {
	n, _ := strconv.ParseUint(s, 10, 64)

	return n
}

func uevent(dir string) map[string]string {
	env := map[string]string{}

	for line := range strings.SplitSeq(read(dir, "uevent"), "\n") {
		k, v, _ := strings.Cut(line, "=")
		env[k] = v
	}

	return env
}

// wipe wipes a disk: its partitions first, so that nothing finds an old filesystem where the next install puts a
// partition.
func wipe(d disk) error {
	for _, p := range d.parts {
		if err := clearEnds("/dev/" + p.dev); err != nil {
			return err
		}
	}

	return clearEnds("/dev/" + d.Name)
}

// ends is how much is overwritten at either end of a disk or partition, where partition tables,
// superblocks and other signatures are.
const ends = 4 << 20

func clearEnds(dev string) error {
	f, err := os.OpenFile(dev, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()

	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}

	// What the drive no longer has to keep. Not every one can, and it may still read as it was.
	area := [2]uint64{0, uint64(size)}                                                              //nolint:gosec // sizes are positive
	_, _, _ = unix.Syscall(unix.SYS_IOCTL, f.Fd(), unix.BLKDISCARD, uintptr(unsafe.Pointer(&area))) //nolint:gosec // that's its interface

	n := min(size, ends)
	zeros := make([]byte, n)

	for _, at := range []int64{0, size - n} {
		if _, err := f.WriteAt(zeros, at); err != nil {
			return fmt.Errorf("%s: %w", dev, err)
		}
	}

	return errors.Join(f.Sync(), f.Close())
}
