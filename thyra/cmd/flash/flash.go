// Package flash writes boot ISOs: to a USB stick or an eMMC in this computer, or to the boot medium of a running
// machine, over the network.
package flash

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

	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/cmd/images"
	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// Usage is the help of thyra node flash.
const Usage = `usage: thyra node flash <name or image file> [disk]
       thyra node flash <name> --in-place [--disk <disk>] [--confirm <disk>]

Write a machine's boot ISO, or any other image, to a USB stick, an SD card, or an eMMC in an
adapter, and read it back to make sure it's all there.

  · If you don't name a disk, we list the external ones for you to pick from. You can also name
    it yourself, e.g. disk4 on macOS (diskutil list external), or /dev/sdb or
    /dev/disk/by-id/usb-... on Linux
  · --in-place writes to the boot medium inside a machine in the running cluster, through a
    privileged job on its node, and the log of it stays for a week. --disk is
    then a disk on that machine`

// Cmd writes a machine's ISO (or any image file) to a boot medium and reads it back,
// refusing internal, mounted and oversized disks and asking before it erases. Without a
// disk it offers the external ones. The checks and the writing are imager/flash.sh's.
// With --in-place the medium stays in the machine (cmdFlashInPlace).
func Cmd(fs *flag.FlagSet) cli.Run {
	inPlace := fs.Bool("in-place", false, "write to the boot medium inside a machine in the running cluster, through a privileged job on its node")
	onDisk := fs.String("disk", "", "with --in-place, the disk on the machine, e.g. mmcblk0, /dev/sda, or a /dev/disk/by-id name (default: the one that holds a boot ISO)")
	confirm := fs.String("confirm", "", "with --in-place, the name of the disk to erase, so that you don't have to type it (for scripts)")

	return func(ctx context.Context, args []string) error {
		if *inPlace {
			if len(args) != 1 {
				return cli.WhichMachine(Usage)
			}

			return cmdFlashInPlace(ctx, args[0], *onDisk, *confirm)
		}

		if *onDisk != "" || *confirm != "" {
			return errors.New("--disk and --confirm only work with --in-place. For a disk on this machine, name it after the image")
		}

		if len(args) < 1 || len(args) > 2 {
			return cli.Missing("the name of a machine, or an image file", Usage)
		}

		image, err := flashImage(args[0])
		if err != nil {
			return err
		}

		p := ui.NewPrompter(false)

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

		ui.Section("Flash %s", d.name)
		ui.Say("     %s %s %s", ui.Style(ui.Dim, "image"), image, ui.Style(ui.Dim, "("+HumanSize(st.Size())+")"))
		ui.Say("     %s  %s, %s", ui.Style(ui.Dim, "disk"), d.name, d.label+", "+HumanSize(d.bytes))

		if !p.Interactive() {
			return fmt.Errorf("we need your OK to erase %s. Run it on a terminal", d.name)
		}

		answer, err := p.Ask("Write the image to "+d.name+"? (Disk will be erased. Type its name to confirm)", "")
		if err != nil {
			return err
		}

		if strings.TrimPrefix(strings.TrimSpace(answer), "/dev/") != d.name {
			ui.Info("Stopped, and nothing was written")

			return nil
		}

		if err := sudoFirst(); err != nil {
			return err
		}

		s := ui.Begin("Writing %s to %s", filepath.Base(image), d.name)
		if _, err := flashStep("write", image, disk, strings.TrimRight(out, "\n")); err != nil {
			s.Fail("Couldn't write to %s", d.name)

			return err
		}

		s.Succeed("Wrote %s to %s", filepath.Base(image), d.name)

		s = ui.Begin("Reading it back")
		if _, err := flashStep("verify", image, disk); err != nil {
			s.Fail("What we read back from %s isn't what we wrote", d.name)

			return err
		}

		sum, err := fileSHA256(image)
		if err != nil {
			return err
		}

		s.Succeed("%s holds the image, sha256 %s", d.name, sum)

		if _, err := flashStep("finish", disk); err != nil {
			ui.Warn("%s", ui.Capitalise(err.Error()))
		}

		ui.OK("You can unplug %s now", d.name)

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

	if inv, err := render.LoadInventory(w.ClusterDir()); err == nil && slices.Contains(matches, images.ISOPath(w, arg, inv.Spec.Talos.Version)) {
		return images.ISOPath(w, arg, inv.Spec.Talos.Version), nil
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
func pickDisk(p *ui.Prompter) (string, error) {
	out, err := flashStep("list")
	if err != nil {
		return "", err
	}

	var options []ui.Choice

	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		if d, ok := parseDisk(line); ok {
			options = append(options, ui.Choice{Name: d.name, About: d.label + ", " + HumanSize(d.bytes)})
		}
	}

	if len(options) == 0 {
		return "", errors.New("found no external disk. Plug in the USB stick, SD card, or eMMC adapter, and run it again")
	}

	if !p.Interactive() {
		return "", errors.New("name the disk to write to, as in thyra node flash <name or image file> <disk>")
	}

	return p.Choose("Write to which disk? (Disk will be erased)", options, options[0].Name)
}

// sudoFirst asks for sudo's password before the spinners start, saying what it is for.
func sudoFirst() error {
	if os.Geteuid() == 0 {
		return nil
	}

	if exec.Command("sudo", "-n", "true").Run() == nil {
		return nil // sudo remembers you
	}

	ui.Hint("Writing to a disk needs root, so sudo asks for your password on this machine")

	cmd := exec.Command("sudo", "-v", "-p", "   "+ui.Style(ui.Bold, "Password for sudo")+": ")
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

// HumanSize writes a size as people read a disk's: 62.6 GB, 243 MB.
func HumanSize(n int64) string {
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
