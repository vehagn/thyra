package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/workspace"
)

const flashUsage = "usage: thyra node flash <name or image file> [disk]\n" +
	"       thyra node flash <name> --in-place [--disk <disk on the machine>] [--confirm <disk>]\n" +
	"  disk: disk4 on macOS (diskutil list external), /dev/sdb or /dev/disk/by-id/usb-... on Linux;\n" +
	"  without it, thyra lists the external disks to pick from\n" +
	"  --in-place: rewrite the boot medium of a machine in the cluster, through Kubernetes"

// cmdFlash writes a machine's ISO (or any image file) to a boot medium and reads it back,
// refusing internal, mounted and oversized disks and asking before it erases. Without a
// disk it offers the external ones. The checks and the writing are imager/flash.sh's.
// With --in-place the medium stays in the machine (cmdFlashInPlace).
func cmdFlash(args []string) error {
	fs := flag.NewFlagSet("node flash", flag.ContinueOnError)
	inPlace := fs.Bool("in-place", false, "write the boot medium inside a machine that runs in the cluster, through a privileged pod on its node")
	onDisk := fs.String("disk", "", "with --in-place: the disk on the machine (mmcblk0, /dev/sda or a /dev/disk/by-id name); default the one disk holding a boot ISO")
	confirm := fs.String("confirm", "", "with --in-place: the name of the disk it will erase, instead of typing it (for scripts)")

	args, err := parseArgs(fs, args)
	if err != nil {
		return err
	}

	if *inPlace {
		if len(args) != 1 {
			return errors.New(flashUsage)
		}

		return cmdFlashInPlace(args[0], *onDisk, *confirm)
	}

	if *onDisk != "" || *confirm != "" {
		return errors.New("--disk and --confirm go with --in-place; for a disk on this machine, name it after the image")
	}

	if len(args) < 1 || len(args) > 2 {
		return errors.New(flashUsage)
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
		return errors.New("thyra node flash erases a disk: run it on a terminal, to confirm")
	}

	answer, err := p.ask("Erase "+d.name+" and write the image to it? Type the disk's name to confirm", "")
	if err != nil {
		return err
	}

	if strings.TrimPrefix(strings.TrimSpace(answer), "/dev/") != d.name {
		hintf("nothing written")

		return nil
	}

	if err := sudoFirst(); err != nil {
		return err
	}

	s := begin("writing %s to %s", filepath.Base(image), d.name)
	if _, err := flashStep("write", image, disk); err != nil {
		s.fail("writing to %s", d.name)

		return err
	}

	s.succeed("wrote %s to %s", filepath.Base(image), d.name)

	s = begin("reading it back")
	if _, err := flashStep("verify", image, disk); err != nil {
		s.fail("%s doesn't hold what was written", d.name)

		return err
	}

	sum, err := fileSHA256(image)
	if err != nil {
		return err
	}

	s.succeed("%s holds the image, sha256 %s", d.name, sum)

	if _, err := flashStep("finish", disk); err != nil {
		warnf("%v", err)
	}

	okf("%s can be removed", d.name)

	return nil
}

// flashImage is the image file: the argument when it is a file, else the newest ISO of
// the machine of that name.
func flashImage(arg string) (string, error) {
	if _, err := os.Stat(arg); err == nil {
		return arg, nil
	}

	w, err := needWorkspace()
	if err != nil {
		return "", fmt.Errorf("%s: no such file, and %w", arg, err)
	}

	matches, _ := filepath.Glob(w.File(workspace.ISODir, arg+"-v*.iso"))
	if len(matches) == 0 {
		return "", fmt.Errorf("no ISO for %s in %s: thyra node iso %s", arg, w.File(workspace.ISODir), arg)
	}

	slices.Sort(matches)

	return matches[len(matches)-1], nil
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
		return "", errors.New("no external disk here: plug in the USB stick, SD card or eMMC adapter, " +
			"and run it again (or name the disk: " + strings.TrimPrefix(flashUsage, "usage: ") + ")")
	}

	if !p.interactive() {
		return "", errors.New("name the disk: " + strings.TrimPrefix(flashUsage, "usage: "))
	}

	return p.choose("Which disk? It is erased", options, options[0].name)
}

// sudoFirst asks for sudo's password before the spinners start, saying what it is for.
func sudoFirst() error {
	if os.Geteuid() == 0 {
		return nil
	}

	if exec.Command("sudo", "-n", "true").Run() == nil {
		return nil // sudo remembers you
	}

	hintf("writing to a disk needs root: sudo asks for your password (your login's, on this machine)")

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
