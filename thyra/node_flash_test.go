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
	t.Parallel()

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
	t.Parallel()

	for n, want := range map[int64]string{242528256: "243 MB", 1_500_000_000: "1.5 GB", 62_625_000_000: "63 GB"} {
		if got := humanSize(n); got != want {
			t.Errorf("humanSize(%d) = %s, want %s", n, got, want)
		}
	}
}

// flash.sh takes its steps, and refuses what it doesn't know.
func TestFlashScriptSteps(t *testing.T) {
	t.Parallel()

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
	t.Parallel()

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

// The disk is checked again right before we write to it, and has to be the same one.
func TestFlashChecksAgain(t *testing.T) {
	bin := t.TempDir()
	image := filepath.Join(bin, "image.iso")

	if err := os.WriteFile(image, []byte("an image"), 0o600); err != nil {
		t.Fatal(err)
	}

	// A Mac, on which disk4 is what's in the file info. Whatever gets written goes to a file too.
	info := func(model string) {
		data := "   Device Location: External\n   Disk Size: 8.0 GB (8000000000 Bytes)\n   Device / Media Name: " + model + "\n   Protocol: USB\n"
		if err := os.WriteFile(filepath.Join(bin, "info"), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	writeScript(t, filepath.Join(bin, "uname"), "echo Darwin")
	writeScript(t, filepath.Join(bin, "diskutil"), `case "$*" in "info /") echo "  Part of Whole: disk1" ;; info*) cat "`+bin+`/info" ;; esac`)
	writeScript(t, filepath.Join(bin, "sudo"), `shift; "$@"`)
	writeScript(t, filepath.Join(bin, "dd"), `echo "$@" > "`+bin+`/written"`)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	info("Stick")

	checked, err := flashStep("check", image, "disk4")
	if err != nil {
		t.Fatal(err)
	}

	checked = strings.TrimSpace(checked)

	info("Holiday photos")

	if _, err := flashStep("write", image, "disk4", checked); err == nil || !strings.Contains(err.Error(), "disk4 isn't the disk it was a moment ago. It's now disk4 8000000000 Holiday photos (USB)") {
		t.Errorf("another disk: %v", err)
	}

	if fileExists(filepath.Join(bin, "written")) {
		t.Error("it wrote to the other disk")
	}

	info("Stick")

	if _, err := flashStep("write", image, "disk4", checked); err != nil || !fileExists(filepath.Join(bin, "written")) {
		t.Errorf("the same disk: %v", err)
	}
}

// The ISO is the one for the cluster's version, or else the newest, which isn't the last one by name.
func TestFlashImage(t *testing.T) {
	captureUI(t)

	repo := filepath.Join(t.TempDir(), "cluster")
	if err := dispatch([]string{"init", repo, "--yes", "--distribution", "talos", "--talos-version", "v1.15.9", "--thyra-url", "https://192.0.2.5:8443"}); err != nil {
		t.Fatal(err)
	}

	t.Chdir(repo)

	for _, step := range []struct{ version, want string }{
		{"v1.15.3-heimdall.3", "v1.15.3-heimdall.3"}, {"v1.15.3-heimdall.10", "v1.15.3-heimdall.10"}, {"v1.15.10", "v1.15.10"}, {"v1.15.9", "v1.15.9"},
	} {
		if err := workspace.WritePrivate(filepath.Join(repo, ".thyra/iso/node-1-"+step.version+".iso"), nil); err != nil {
			t.Fatal(err)
		}

		if got, err := flashImage("node-1"); err != nil || filepath.Base(got) != "node-1-"+step.want+".iso" {
			t.Errorf("with %s: %s, %v; want %s", step.version, got, err, step.want)
		}
	}
}

// An ISO's fingerprint changes with what the machine reads from it: URL, token, CA.
func TestISOInputs(t *testing.T) {
	t.Parallel()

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
