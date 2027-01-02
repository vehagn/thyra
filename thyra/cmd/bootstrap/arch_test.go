package bootstrap

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/vehagn/thyra/thyra/workspace"
)

// asWorker takes the default: with two control plane nodes etcd stops when either does.
const asWorker = ""

// An arm64 machine joins an amd64 cluster. Its ISO is for arm64, also when it's installed again, until one
// with the cluster's own architecture takes its place.
func TestNodeAddArch(t *testing.T) {
	t.Parallel()

	l := newCluster(t, false, 1, 1)

	arm := l.machine("node-2", uuid2, "192.0.2.102")
	arm.arch = "arm64"
	l.switchOn(arm)

	// Its ISO isn't built yet.
	if err := os.Remove(filepath.Join(l.dir, ".thyra/iso/node-2-v1.15.0.iso")); err != nil {
		t.Fatal(err)
	}

	// with runs a command with --arch.
	with := func(arch, cmd string, answers []string, run func(context.Context, *bootstrapper) error) {
		t.Helper()

		l.isoFiles = nil

		if err := l.node(cmd, answers, func(ctx context.Context, b *bootstrapper) error {
			b.o.Arch = arch

			return run(ctx, b)
		}); err != nil {
			t.Fatal(err)
		}
	}

	want := func(arch string, isos ...string) {
		t.Helper()
		l.wantInstalled()

		if m := l.machineDoc("node-2"); m.Arch != arch {
			t.Errorf("node-2 is %s, want %s", m.Arch, arch)
		}

		if says := strings.Contains(l.git("show", "HEAD:machineconfig/machines/node-2.yaml"), "arch: "); says != (arch != "amd64") {
			t.Errorf("its Machine says its architecture: %t, and it's %s", says, arch)
		}

		if !slices.Equal(l.isoFiles, isos) {
			t.Errorf("we built %v, want %v", l.isoFiles, isos)
		}
	}

	with("arm64", "add", []string{asWorker, likeTheOthers, noExtension, wipe, commitMachines}, func(ctx context.Context, b *bootstrapper) error {
		return b.add(ctx, []string{"node-2"})
	})
	want("arm64", "node-2-v1.15.0.iso for arm64")

	replace := func(ctx context.Context, b *bootstrapper) error { return b.replace(ctx, "node-2") }

	with("", "replace", []string{"1", "y", "y", noExtension, wipe, commitMachines}, replace)
	want("arm64", "node-2-v1.15.0.iso for arm64")

	l.next = []*bootedMachine{{uuid: uuid3, iso: "node-2", address: "192.0.2.103", dhcp: "192.0.2.103", disks: h5Disks(t)}}

	with("amd64", "replace", []string{"2", "y", "y", noExtension, wipe, commitMachines}, replace)
	want("amd64", "node-2-v1.15.0.iso for amd64")
}

// What a machine says itself goes into its Machine, if it's another architecture than we were told.
func TestArchFromMachine(t *testing.T) {
	t.Parallel()

	l := newCluster(t, false, 1, 1)
	l.isoFiles = nil

	arm := l.machine(workspace.SharedToken, uuid2, "192.0.2.102")
	arm.arch = "arm64"
	l.switchOn(arm)

	if err := l.node("add", []string{asWorker, likeTheOthers, noExtension, wipe, commitMachines}, func(ctx context.Context, b *bootstrapper) error {
		b.o.SharedISO = true

		return b.add(ctx, []string{"node-2"})
	}); err != nil {
		t.Fatal(err)
	}

	if m := l.machineDoc("node-2"); m.Arch != "arm64" {
		t.Errorf("node-2 is %s", m.Arch)
	}
}

// Machines only share an ISO with those of the same architecture.
func TestSharedISOForEachArch(t *testing.T) {
	t.Parallel()

	l := newCluster(t, false, 1, 1)
	l.isoFiles = nil

	b := l.bootstrapper("thyra node add")
	b.o.SharedISO, b.o.Arch = true, "arm64"

	if err := b.reload(); err != nil {
		t.Fatal(err)
	}

	isos, err := b.isos(context.Background(), []string{"node-2", "node-3"})
	if err != nil {
		t.Fatal(err)
	}

	if len(isos) != 1 || !strings.HasSuffix(isos["shared-arm64"], "/shared-arm64-v1.15.0.iso") || !slices.Equal(l.isoFiles, []string{"shared-arm64-v1.15.0.iso for arm64"}) {
		t.Errorf("they boot from %v, and we built %v", isos, l.isoFiles)
	}
}
