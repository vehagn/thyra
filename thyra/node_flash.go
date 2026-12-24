package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/blang/semver/v4"
	flag "github.com/spf13/pflag"

	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/workspace"
)

const flashUsage = `usage: thyra node flash <name or image file> [disk]
       thyra node flash <name> --in-place [--disk <disk>] [--confirm <disk>]

Write a machine's boot ISO, or any other image, to a USB stick, an SD card, or an eMMC in an
adapter, and read it back to make sure it's all there.

  · If you don't name a disk, we list the external ones for you to pick from. You can also name
    it yourself, e.g. disk4 on macOS (diskutil list external), or /dev/sdb or
    /dev/disk/by-id/usb-... on Linux
  · --in-place writes to the boot medium inside a machine in the running cluster, through a
    privileged pod on its node. --disk is then a disk on that machine`

// cmdFlash writes a machine's ISO (or any image file) to a boot medium and reads it back,
// refusing internal, mounted and oversized disks and asking before it erases. Without a
// disk it offers the external ones. The checks and the writing are imager/flash.sh's.
// With --in-place the medium stays in the machine (cmdFlashInPlace).
func cmdFlash(fs *flag.FlagSet) run {
	inPlace := fs.Bool("in-place", false, "write to the boot medium inside a machine in the running cluster, through a privileged pod on its node")
	onDisk := fs.String("disk", "", "with --in-place, the disk on the machine, e.g. mmcblk0, /dev/sda, or a /dev/disk/by-id name (default: the one that holds a boot ISO)")
	confirm := fs.String("confirm", "", "with --in-place, the name of the disk to erase, so that you don't have to type it (for scripts)")

	return func(ctx context.Context, args []string) error {
		if *inPlace {
			if len(args) != 1 {
				return whichMachine(flashUsage)
			}

			return cmdFlashInPlace(ctx, args[0], *onDisk, *confirm)
		}

		if *onDisk != "" || *confirm != "" {
			return errors.New("--disk and --confirm only work with --in-place. For a disk on this machine, name it after the image")
		}

		if len(args) < 1 || len(args) > 2 {
			return missing("the name of a machine, or an image file", flashUsage)
		}

		image, err := flashImage(args[0])
		if err != nil {
			return err
		}

		p := newPrompter(false)

		disk := ""
		if len(args) == 2 {
			disk = args[1]
		} else if disk, err = pickDisk(p); err != nil {
			return err
		}

		out, err := flashStep("check", image, disk)
		if err != nil {
			return err
		}

		d, ok := parseDisk(out)
		if !ok {
			return fmt.Errorf("flash.sh check: %q", out)
		}

		st, err := os.Stat(image)
		if err != nil {
			return err
		}

		section("Flash %s", d.name)
		say("     %s %s %s", ui.style(styleDim, "image"), image, ui.style(styleDim, "("+humanSize(st.Size())+")"))
		say("     %s  %s, %s", ui.style(styleDim, "disk"), d.name, d.label+", "+humanSize(d.bytes))

		if !p.interactive() {
			return fmt.Errorf("we need your OK to erase %s. Run it on a terminal", d.name)
		}

		answer, err := p.ask("Write the image to "+d.name+"? (Disk will be erased. Type its name to confirm)", "")
		if err != nil {
			return err
		}

		if strings.TrimPrefix(strings.TrimSpace(answer), "/dev/") != d.name {
			infof("Stopped, and nothing was written")

			return nil
		}

		if err := sudoFirst(); err != nil {
			return err
		}

		s := begin("Writing %s to %s", filepath.Base(image), d.name)
		if _, err := flashStep("write", image, disk, strings.TrimRight(out, "\n")); err != nil {
			s.fail("Couldn't write to %s", d.name)

			return err
		}

		s.succeed("Wrote %s to %s", filepath.Base(image), d.name)

		s = begin("Reading it back")
		if _, err := flashStep("verify", image, disk); err != nil {
			s.fail("What we read back from %s isn't what we wrote", d.name)

			return err
		}

		sum, err := fileSHA256(image)
		if err != nil {
			return err
		}

		s.succeed("%s holds the image, sha256 %s", d.name, sum)

		if _, err := flashStep("finish", disk); err != nil {
			warnf("%s", capitalise(err.Error()))
		}

		okf("You can unplug %s now", d.name)

		return nil
	}
}

// flashImage is the image file: the argument when it is a file, else the ISO of the machine of
// that name for the cluster's version, or the newest one.
func flashImage(arg string) (string, error) {
	if _, err := os.Stat(arg); err == nil {
		return arg, nil
	}

	w, err := workspace.Find(".")
	if err != nil {
		return "", fmt.Errorf("there's no file %s, and %w", arg, err)
	}

	matches, _ := filepath.Glob(w.File(workspace.ISODir, arg+"-v*.iso"))
	if len(matches) == 0 {
		return "", fmt.Errorf("there's no ISO for %s in %s. Build one with thyra node iso %s", arg, w.File(workspace.ISODir), arg)
	}

	if inv, err := render.LoadInventory(w.ClusterDir()); err == nil && slices.Contains(matches, isoPath(w, arg, inv.Spec.Talos.Version)) {
		return isoPath(w, arg, inv.Spec.Talos.Version), nil
	}

	return slices.MaxFunc(matches, func(a, b string) int {
		version := func(file string) semver.Version {
			v, _ := semver.ParseTolerant(strings.TrimSuffix(strings.TrimPrefix(filepath.Base(file), arg+"-"), ".iso"))

			return v
		}

		return version(a).Compare(version(b))
	}), nil
}

// flashDisk is a disk flash.sh lists or checks.
type flashDisk struct {
	name, label string
	bytes       int64
}

func parseDisk(line string) (flashDisk, bool) {
	f := strings.Split(strings.TrimSpace(line), "\t")
	if len(f) != 3 {
		return flashDisk{}, false
	}

	n, err := strconv.ParseInt(f[1], 10, 64)
	if err != nil {
		return flashDisk{}, false
	}

	return flashDisk{name: f[0], bytes: n, label: f[2]}, true
}

// pickDisk lists the external disks and asks which one, by number or name.
func pickDisk(p *prompter) (string, error) {
	out, err := flashStep("list")
	if err != nil {
		return "", err
	}

	var options []choice

	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		if d, ok := parseDisk(line); ok {
			options = append(options, choice{d.name, d.label + ", " + humanSize(d.bytes)})
		}
	}

	if len(options) == 0 {
		return "", errors.New("found no external disk. Plug in the USB stick, SD card, or eMMC adapter, and run it again")
	}

	if !p.interactive() {
		return "", errors.New("name the disk to write to, as in thyra node flash <name or image file> <disk>")
	}

	return p.choose("Write to which disk? (Disk will be erased)", options, options[0].name)
}

// sudoFirst asks for sudo's password before the spinners start, saying what it is for.
func sudoFirst() error {
	if os.Geteuid() == 0 {
		return nil
	}

	if exec.Command("sudo", "-n", "true").Run() == nil {
		return nil // sudo remembers you
	}

	hintf("Writing to a disk needs root, so sudo asks for your password on this machine")

	cmd := exec.Command("sudo", "-v", "-p", "   "+ui.style(styleBold, "Password for sudo")+": ")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stderr, os.Stderr

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("sudo: %w", err)
	}

	return nil
}

// flashStep runs a step of imager/flash.sh and returns what it printed; its complaint is
// the error.
func flashStep(args ...string) (string, error) {
	cmd := exec.Command("bash", append([]string{"-c", imager.FlashScript, "thyra-node-flash"}, args...)...)

	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr

	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", errors.New(msg)
		}

		return "", fmt.Errorf("%s: %w", args[0], err)
	}

	return stdout.String(), nil
}

func fileSHA256(file string) (string, error) {
	f, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}

// humanSize writes a size as people read a disk's: 62.6 GB, 243 MB.
func humanSize(n int64) string {
	const (
		mb = 1000 * 1000
		gb = 1000 * mb
	)

	switch {
	case n >= 10*gb:
		return fmt.Sprintf("%d GB", (n+gb/2)/gb)
	case n >= gb:
		return fmt.Sprintf("%.1f GB", float64(n)/gb)
	default:
		return fmt.Sprintf("%d MB", (n+mb/2)/mb)
	}
}
