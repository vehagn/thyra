package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/workspace"
)

func TestParseDisk(t *testing.T) {
	d, ok := parseDisk("disk6\t62625000000\tMassStorageClass (USB)\n")
	if !ok || d.name != "disk6" || d.bytes != 62625000000 || d.label != "MassStorageClass (USB)" {
		t.Errorf("%+v %v", d, ok)
	}

	for _, bad := range []string{"", "disk6\tlots\tUSB", "disk6\t1"} {
		if _, ok := parseDisk(bad); ok {
			t.Errorf("%q parsed", bad)
		}
	}
}

func TestHumanSize(t *testing.T) {
	for n, want := range map[int64]string{242528256: "243 MB", 1_500_000_000: "1.5 GB", 62_625_000_000: "63 GB"} {
		if got := humanSize(n); got != want {
			t.Errorf("humanSize(%d) = %s, want %s", n, got, want)
		}
	}
}

// flash.sh takes its steps, and refuses what it doesn't know.
func TestFlashScriptSteps(t *testing.T) {
	if _, err := flashStep("list"); err != nil {
		t.Errorf("list: %v", err)
	}

	if _, err := flashStep("check", "/nonexistent.iso", "disk9"); err == nil || !strings.Contains(err.Error(), "no file") {
		t.Errorf("check of a missing image: %v", err)
	}

	if _, err := flashStep("erase"); err == nil || !strings.Contains(err.Error(), "usage") {
		t.Errorf("an unknown step: %v", err)
	}

	if !strings.Contains(imager.FlashScript, "sudo -n") {
		t.Error("write and verify must not ask for a password: thyra asks first")
	}
}

// The disk picked from the list is one flash.sh knows by the name it gave it: sdb is /dev/sdb.
func TestFlashDiskNames(t *testing.T) {
	disks, _ := filepath.Glob("/sys/class/block/*/device")
	if len(disks) == 0 {
		t.Skip("no disk here")
	}

	name := filepath.Base(filepath.Dir(disks[0]))
	if _, err := os.Stat("/dev/" + name); err != nil {
		t.Skip(err)
	}

	image := filepath.Join(t.TempDir(), "image.iso")
	if err := os.WriteFile(image, []byte("an image"), 0o600); err != nil {
		t.Fatal(err)
	}

	answer := func(disk string) string {
		out, err := flashStep("check", image, disk)

		return fmt.Sprint(out, err)
	}

	if got, want := answer(name), answer("/dev/"+name); got != want {
		t.Errorf("check of %s: %s\nof /dev/%s: %s", name, got, name, want)
	}
}

// An ISO's fingerprint changes with what the machine reads from it: URL, token, CA.
func TestISOInputs(t *testing.T) {
	w := &workspace.Workspace{Root: t.TempDir(), Context: &v1alpha1.Context{}}
	b := &imager.Build{Distribution: "heimdallos", TalosVersion: "v1.15.0-heimdall.3", Arch: "amd64", Kind: imager.SecureBootISO,
		Args: []string{"--extra-kernel-arg", "talos.config=https://10.144.12.11:8443/v1/config?token=x"}}

	before := isoInputs(w, b)
	if isoInputs(w, b) != before {
		t.Fatal("not stable")
	}

	b.Args[1] = "talos.config=https://192.168.1.50:8443/v1/config?token=x"
	if isoInputs(w, b) == before {
		t.Error("a new URL kept the fingerprint")
	}
}
