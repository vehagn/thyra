package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/bootmedium"
	"github.com/vehagn/thyra/thyra/render"
)

// An ISO has its machine report to Thyra. One from before that is still current, as it may be
// on a boot medium.
func TestISOReports(t *testing.T) {
	b := newLab(t, false, 0).bootstrapper("thyra bootstrap")
	if err := b.reload(); err != nil {
		t.Fatal(err)
	}

	// The imager, which puts what it is asked for in the ISO. We first ask the engine if it runs.
	engine := filepath.Join(t.TempDir(), "engine")
	writeScript(t, engine, `case $1 in
info | rm) ;;
create) echo 123 ;;
cp) printf '\050\265\057\375%s' "$2" > "$3" ;;
*)
  printf '%s\n' "$@" > "${5%:/out}/metal-amd64.iso"
  for a; do case $a in *:/usr/install/*:ro) cp "${a%%:*}" "$INITRAMFS" ;; esac; done
  ;;
esac`)

	initramfs := filepath.Join(t.TempDir(), "initramfs")
	t.Setenv("INITRAMFS", initramfs)

	t.Setenv("CONTAINER_CLI", engine)

	ctx, spec, dir := context.Background(), &b.inv.Spec, b.w.ClusterDir()

	iso, err := buildISO(ctx, b.w, spec, dir, "node-1", "")
	if err != nil {
		t.Fatal(err)
	}

	if data, _ := os.ReadFile(iso); !strings.Contains(string(data), "\n--extra-kernel-arg\ntalos.events.sink=192.0.2.5:8443\n") {
		t.Errorf("the ISO doesn't have the machine report to Thyra:\n%s", data)
	}

	if data, _ := os.ReadFile(iso); !strings.Contains(string(data), "\n--extra-kernel-arg\ntalos.hostname=node-1-boot-iso\n") {
		t.Errorf("the ISO doesn't say which machine it's for:\n%s", data)
	}

	if bootmedium.Ready("amd64") == nil { // else we've only warned
		data, _ := os.ReadFile(iso)
		if !strings.Contains(string(data), "\n--extra-kernel-arg\n"+bootmedium.KernelArg+"\n") {
			t.Errorf("the ISO doesn't have the machine ask what to do once it's installed:\n%s", data)
		}

		// Talos's own comes first, since the imager looks there for its kernel modules. Ours has the token.
		token, err := b.w.NodeToken("node-1")
		if err != nil {
			t.Fatal(err)
		}

		data, _ = os.ReadFile(initramfs)

		ours, ok := bytes.CutPrefix(data, []byte("\x28\xb5\x2f\xfd123:/usr/install/amd64/initramfs.xz"))

		z, err := zstd.NewReader(bytes.NewReader(ours))
		if err != nil {
			t.Fatal(err)
		}
		defer z.Close()

		if archive, err := io.ReadAll(z); !ok || err != nil || !bytes.HasPrefix(archive, []byte("070701")) || !bytes.Contains(archive, []byte(token)) {
			t.Errorf("the ISO has another initramfs, of %d bytes: %v", len(data), err)
		}

		if left, _ := filepath.Glob(filepath.Join(filepath.Dir(iso), "*initramfs*")); len(left) > 0 {
			t.Errorf("it left %s behind", left)
		}
	}

	before, err := isoBuild(ctx, b.w, spec, dir, "node-1")
	if err != nil {
		t.Fatal(err)
	}

	if data, _ := os.ReadFile(iso + ".inputs"); strings.TrimSpace(string(data)) != isoInputs(b.w, before) {
		t.Error("the fingerprint has what the ISO reports to in it: ISOs from before are built again")
	}

	if current, err := isoCurrent(ctx, b.w, spec, dir, "node-1", iso); err != nil || !current {
		t.Errorf("a new ISO is current: %v, %v", current, err)
	}
}

// Bootstrap says of each machine that stopped why, and what to do, once each time it stops.
func TestSayStopped(t *testing.T) {
	l := newCluster(t, false, 1, 1)

	b := l.bootstrapper("thyra bootstrap")
	if err := b.reload(); err != nil {
		t.Fatal(err)
	}

	out := captureUI(t)

	const (
		old   = "The machine at 192.0.2.109 stopped, since there's an old install on one of its disks"
		order = "node-1 started from its boot medium instead of the disk it's installed on"
	)

	l.store.MarkStopped("192.0.2.109")
	b.pending()

	if out.Len() > 0 {
		t.Errorf("it may still ask what to do, but we said\n%s", out)
	}

	later := func() { l.now = l.now.Add(stoppedFor) }
	later()

	for i, step := range []struct {
		do         func()
		old, order int
	}{
		{func() {}, 1, 0},
		{func() {}, 1, 0},
		{func() { l.store.MarkStopped(l.machines[0].address); later() }, 1, 1},
		{func() { l.now = l.now.Add(time.Minute); l.store.MarkStopped("192.0.2.109"); later() }, 2, 1},
		{func() { l.store.UnmarkStopped("192.0.2.109") }, 2, 1},
	} {
		step.do()

		b.pending()

		if o, r := strings.Count(out.String(), old), strings.Count(out.String(), order); o != step.old || r != step.order {
			t.Errorf("step %d: said %d and %d times, want %d and %d:\n%s", i, o, r, step.old, step.order, out)
		}

		// It could be one of the cluster's at an address that Thyra doesn't know it by.
		if n := strings.Count(out.String(), "If it's one of the cluster's machines, take the medium out"); n != step.old {
			t.Errorf("step %d: said %d times not to wipe one of the cluster's, want %d:\n%s", i, n, step.old, out)
		}
	}
}

func TestMediumHostname(t *testing.T) {
	long := strings.Repeat("a", 53)

	for name, want := range map[string]string{
		"node-1":           "node-1-boot-iso",
		sharedToken:        "thyra-boot-iso",
		long + "-and-more": long + "-boot-iso", // up to 63, and no two dashes in a row
	} {
		if got := mediumHostname(name); got != want || len(got) > 63 {
			t.Errorf("%s: %s, want %s", name, got, want)
		}
	}
}

// A machine waits as long as its Machine says, else as long as the Cluster does.
func TestWaitForThyra(t *testing.T) {
	l := newCluster(t, false, 1, 1)
	b := l.bootstrapper("thyra bootstrap")
	dir, spec := b.w.ClusterDir(), &v1alpha1.ClusterSpec{}

	check := func(when, want string) {
		t.Helper()

		got := ""
		if d, err := waitForThyra(b.w, spec, dir, "node-1"); err != nil {
			t.Fatal(err)
		} else if d != nil {
			got = time.Duration(*d).String()
		}

		if got != want {
			t.Errorf("%s: %q, want %q", when, got, want)
		}
	}

	check("nobody says", "")

	minutes := v1alpha1.Duration(3 * time.Minute)
	spec.Enrolment.WaitForThyra = &minutes

	check("the Cluster says", "3m0s")

	file := filepath.Join(dir, render.MachinesFolder, "node-1.yaml")

	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(file, bytes.Replace(data, []byte("spec:\n"), []byte("spec:\n  waitForThyra: 0\n"), 1), 0o644); err != nil {
		t.Fatal(err)
	}

	check("the Machine says", "0s")
}
