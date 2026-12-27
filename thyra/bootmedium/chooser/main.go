//go:build linux

// Command chooser is on Thyra's boot media, and decides what a machine starts that Talos is
// already installed on: the disk, unless Thyra says otherwise.
//
// The ISO is Talos's own, which stops if it finds an installed Talos (talos.halt_if_installed). By
// then it has set up the network. The kernel starts this in place of Talos's /init (rdinit=). It leaves
// a copy of itself running beside Talos, and starts Talos as if nothing had happened. That copy waits
// for an installed Talos and for the network, and asks Thyra. If there's no answer, it has the firmware start
// the disk next, and restarts the machine. A machine without an installed Talos is left to Talos, which asks for its config.
//
// If anything goes wrong, Talos stops as it would without this, and its screen says why.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// root is where the copy has its own mounts, and becomes its /. Talos empties the initramfs.
const root = "/thyra/root"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "stay" {
		stay()

		return
	}

	if err := leave(); err != nil {
		fmt.Fprintln(os.Stderr, "thyra:", err)
	}

	err := unix.Exec("/init", []string{"/init"}, os.Environ())
	fmt.Fprintln(os.Stderr, "thyra: couldn't start Talos:", err)
	os.Exit(1)
}

// leave starts the copy that stays, in a mount namespace of its own, and waits until it no
// longer needs the initramfs.
func leave() error {
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	defer r.Close()

	cmd := exec.Command("/thyra/init", "stay")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.ExtraFiles = []*os.File{w}
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWNS, Setsid: true}

	err = cmd.Start()
	w.Close()

	if err != nil {
		return err
	}

	_ = r.SetReadDeadline(time.Now().Add(10 * time.Second))
	_, _ = r.Read(make([]byte, 1)) // or the end of it, if it failed

	return nil
}

func stay() {
	ready := os.NewFile(3, "ready")

	conf, err := readConfig("/thyra/boot.json")
	if err == nil {
		err = settleIn()
	}

	if err != nil {
		fmt.Fprintln(os.Stderr, "thyra:", err)

		return
	}

	kmsg, err := os.OpenFile("/dev/kmsg", os.O_WRONLY, 0)
	if err != nil {
		return
	}

	_, _ = ready.Write([]byte{1})
	ready.Close()

	say := func(format string, args ...any) { fmt.Fprintf(kmsg, "<4>[thyra] "+format+"\n", args...) }

	cmdline, _ := os.ReadFile("/proc/cmdline")
	if strings.Contains(string(cmdline), "talos.experimental.wipe=") {
		return // Reset system disk was picked in the boot menu
	}

	if err := choose(conf, say); err != nil {
		say("%v", err)
	}
}

// settleIn gives this process a / of its own with what it reads from the kernel.
func settleIn() error {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}

	if err := unix.Mount("tmpfs", root, "tmpfs", 0, "mode=0755"); err != nil {
		return fmt.Errorf("tmpfs: %w", err)
	}

	for _, m := range []struct{ fs, at string }{{"proc", "/proc"}, {"sysfs", "/sys"}, {"devtmpfs", "/dev"}} {
		if err := os.MkdirAll(root+m.at, 0o755); err != nil {
			return err
		}

		if err := unix.Mount(m.fs, root+m.at, m.fs, unix.MS_NOSUID, ""); err != nil {
			return fmt.Errorf("%s: %w", m.fs, err)
		}
	}

	// Not there without UEFI, and then we can't pick what the firmware starts.
	_ = unix.Mount("efivarfs", root+efivars, "efivarfs", unix.MS_NOSUID, "")

	// Talos answers DNS queries here.
	if err := os.MkdirAll(root+"/etc", 0o755); err != nil {
		return err
	}

	if err := os.WriteFile(root+"/etc/resolv.conf", []byte("nameserver 127.0.0.53\n"), 0o644); err != nil {
		return err
	}

	// As switch_root does it: not even / is a folder that Talos then removes.
	if err := unix.Chdir(root); err != nil {
		return err
	}

	if err := unix.Mount(root, "/", "", unix.MS_MOVE, ""); err != nil {
		return fmt.Errorf("moving /: %w", err)
	}

	if err := unix.Chroot("."); err != nil {
		return err
	}

	return unix.Chdir("/")
}
