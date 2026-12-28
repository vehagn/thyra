package bootstrap

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/resources/block"

	"github.com/vehagn/thyra/thyra/cmd/setup"
	"github.com/vehagn/thyra/thyra/enrol"
	"github.com/vehagn/thyra/thyra/hardware"
	"github.com/vehagn/thyra/thyra/internal/clusterdir"
	"github.com/vehagn/thyra/thyra/internal/testkit"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/workspace"
)

// Answers about the partitions, in the order they're asked. The Kingston comes first among the
// disks, where it has room left, and then the Micron, which holds an OSD.
const (
	onKingston = "1"
	onMicron   = "2"
	wipeMicron = "y"
	allOfIt    = ""
	filesystem = ""
	raw        = "raw"
)

// askLater is what thyra init --advanced leaves for bootstrap to ask about.
const askLater = "# later\n"

// wantVolumes checks what a machine's disks hold, and the volumes that Talos made.
func wantVolumes(t *testing.T, m *bootedMachine, kingston, micron string) {
	t.Helper()

	if got := strings.Join(m.disk("nvme1n1").Holds, " "); got != kingston {
		t.Errorf("the Kingston at %s holds %q, want %q", m.address, got, kingston)
	}

	if got := strings.Join(m.disk("nvme0n1").Holds, " "); got != micron {
		t.Errorf("the Micron at %s holds %q, want %q", m.address, got, micron)
	}

	for label, s := range m.volumes {
		if s.Phase != block.VolumePhaseReady {
			t.Errorf("%s at %s: %s", label, m.address, s.ErrorMessage)
		}
	}
}

// thyra init --advanced leaves the partitions to bootstrap, which asks about them on the first
// machine. Every machine gets them, each that has another disk's contents to lose is asked, and
// one without the room goes on without.
func TestVolumes(t *testing.T) {
	t.Parallel()

	l := newLab(t, false, 2)
	l.write("machineconfig/"+clusterdir.VolumesFile, "# thyra bootstrap asks about the partitions once the first machine has booted, and writes them here.\n")

	b, err := l.run([]string{"node-1", "node-2"},
		commitCluster, theKingston,
		"100", "5GB", "300GB", "100GB",
		"da ta", "data", onKingston, allOfIt, filesystem,
		"data", "ceph-osd", wipeMicron, "400GB", raw, "still-ceph", "osd", // on the only disk with room
		"wal", "20GB", raw, noVolume,
		fromTheList, nameLAN, nameCeph, // node-1
		wipeMicron, // node-2
		noExtension, noWatchdog, wipe, commitMachines)
	if err != nil {
		t.Fatal(err)
	}

	l.wantInstalled()

	for _, m := range l.machines {
		wantVolumes(t, m, "META STATE EPHEMERAL u-data", "r-wal r-osd")

		if !slices.Equal(m.cleared, []string{"nvme0n1"}) {
			t.Errorf("the machine at %s wiped %v, too", m.address, m.cleared)
		}
	}

	const want = `---
# Talos's own partition: container images, logs, and etcd's data.
apiVersion: v1alpha1
kind: VolumeConfig
name: EPHEMERAL
provisioning:
  maxSize: 100GB
---
# Pods find it in /var/mnt/data. Without a maxSize it gets all that's left.
apiVersion: v1alpha1
kind: UserVolumeConfig
name: data
provisioning:
  diskSelector:
    match: system_disk
  minSize: 1GB
---
# A partition without a filesystem, at /dev/disk/by-partlabel/r-osd.
apiVersion: v1alpha1
kind: RawVolumeConfig
name: osd
provisioning:
  diskSelector:
    match: disk.transport == "nvme" && disk.model == "Micron_7450_MTFDKBA480TFR"
  minSize: 400GB
  maxSize: 400GB
---
`
	if got := b.read(t, clusterdir.VolumesFile); !strings.Contains(got, want) {
		t.Errorf("%s:\n%s", clusterdir.VolumesFile, got)
	}

	// Again, also with --advanced: it only asks about the networks.
	const noNetworks = "n"

	b = l.bootstrapper("thyra bootstrap", noNetworks)
	b.o.Advanced = true

	if err := l.steps(b, []string{"node-1", "node-2"}); err != nil {
		t.Fatal(err)
	}

	if err := b.record(context.Background(), nil); err != nil {
		t.Fatal(err)
	}

	// This one's Micron is too small, so it goes on without what doesn't fit.
	m := l.machine("node-3", uuid3, "192.0.2.103")
	m.disk("nvme0n1").Size = 200_000_000_000
	l.switchOn(m)

	const worker, goOn = "", ""

	if err := l.add([]string{"node-3"}, worker, likeTheOthers, wipeMicron, goOn, noExtension, wipe, commitMachines); err != nil {
		t.Fatal(err)
	}

	wantVolumes(t, m, "META STATE EPHEMERAL u-data", "r-wal")

	if got := b.read(t, "machines/node-3.yaml"); !strings.Contains(got, "kind: RawVolumeConfig\n      name: osd\n      $patch: delete\n") {
		t.Errorf("node-3:\n%s", got)
	}

	// The one that takes its place has the room.
	l.next = append(l.next, l.machine("node-3", "4c4c4544-0042-3510-8052-b4c04f4d3234", "192.0.2.104"))

	const another, takeOut, commitTakeOut = "2", "y", "y"

	if err := l.replace("node-3", another, takeOut, commitTakeOut, wipeMicron, noExtension, wipe, commitMachines); err != nil {
		t.Fatal(err)
	}

	wantVolumes(t, l.machines[len(l.machines)-1], "META STATE EPHEMERAL u-data", "r-wal r-osd")
}

// Picking the disks again asks about the partitions again, too, and wipes nothing for the ones
// that you no longer want.
func TestVolumesAreAskedAgain(t *testing.T) {
	t.Parallel()

	const pickAgain, theSame = "p", ""

	l := newLab(t, false, 1)
	l.write("machineconfig/"+clusterdir.VolumesFile, askLater)

	if _, err := l.run([]string{"node-1"}, commitCluster, theKingston,
		allForTalos, "data", wipeMicron, allOfIt, filesystem,
		fromTheList, nameLAN, nameCeph, noExtension, noWatchdog,
		pickAgain, theSame, allForTalos, noVolume, wipe, commitMachines); err != nil {
		t.Fatal(err)
	}

	l.wantInstalled()
	wantVolumes(t, l.machines[0], "META STATE EPHEMERAL", "bluestore")

	if workspace.Exists(filepath.Join(l.dir, "machineconfig", clusterdir.VolumesFile)) {
		t.Error(clusterdir.VolumesFile + " is there")
	}
}

// Installed again, a machine still has its volume on the disk that isn't Talos's, and what's on it.
func TestVolumesStay(t *testing.T) {
	const keepMicron = "n"

	l := newLab(t, false, 1)
	l.write("machineconfig/"+clusterdir.VolumesFile, askLater)

	if _, err := l.run([]string{"node-1"}, commitCluster, theKingston,
		allForTalos, "data", keepMicron, "data", wipeMicron, allOfIt, filesystem,
		fromTheList, nameLAN, nameCeph, noExtension, noWatchdog, wipe, commitMachines); err != nil {
		t.Fatal(err)
	}

	m := l.machines[0]
	wantVolumes(t, m, "META STATE EPHEMERAL", "u-data")

	l.reset(m)

	out := testkit.CaptureUI(t)

	if _, err := l.run(nil, noExtension, noWatchdog, wipe); err != nil {
		t.Fatal(err)
	}

	l.wantInstalled()
	wantVolumes(t, m, "META STATE EPHEMERAL", "u-data")

	if !strings.Contains(out.String(), "data is already on nvme0n1, and keeps what's on it") || !slices.Equal(m.cleared, []string{"nvme0n1"}) {
		t.Errorf("the machine wiped %v, and bootstrap said\n%s", m.cleared, out)
	}
}

// A volume with a filesystem is encrypted like Talos's own data. A raw one isn't: its software
// gets the partition as it is.
func TestVolumesAreEncrypted(t *testing.T) {
	t.Parallel()

	const encryption = `apiVersion: v1alpha1
kind: VolumeConfig
name: EPHEMERAL
encryption:
  provider: luks2
  keys:
    - slot: 0
      tpm:
        checkSecurebootStatusOnEnroll: true
      lockToState: true
`

	b := testHome(t, strings.Join([]string{theKingston, "100GB", "data", onKingston, "50GB", filesystem, "osd", onKingston, allOfIt, raw, noVolume}, "\n")+"\n")
	b.o.Advanced = true

	if err := os.WriteFile(b.w.ClusterDir("common/encryption.yaml"), []byte(encryption), 0o644); err != nil {
		t.Fatal(err)
	}

	w := b.waitingH5(t, "node-1", render.RoleControlPlane)
	if err := b.settleDisks(w, true, false); err != nil {
		t.Fatal(err)
	}

	cfg, err := b.config(w)
	if err != nil {
		t.Fatal(err)
	}

	talos, _ := cfg.Volumes().ByName("EPHEMERAL")
	if size, _ := talos.Provisioning().MaxSize().Get(); size != 100_000_000_000 || talos.Encryption() == nil || !talos.Encryption().Keys()[0].LockToSTATE() {
		t.Errorf("Talos gets %d bytes, encrypted with %v", size, talos.Encryption())
	}

	if e := cfg.UserVolumeConfigs()[0].Encryption(); e == nil || len(e.Keys()) != 1 || e.Keys()[0].TPM() == nil || e.Keys()[0].LockToSTATE() {
		t.Errorf("data is encrypted with %v", e) // it outlives the installation on another disk
	}

	if e := cfg.RawVolumeConfigs()[0].Encryption(); e != nil {
		t.Errorf("osd is encrypted with %v", e)
	}
}

// A machine that can't encrypt its disks is found out before they're wiped.
func TestCanEncrypt(t *testing.T) {
	t.Parallel()

	yes, no := new(true), new(false)

	for _, tc := range []struct {
		name            string
		encrypt         bool
		tpm, secureBoot *bool
		want            string
	}{
		{"both", true, yes, yes, ""},
		{"it doesn't say", true, nil, nil, ""},
		{"no TPM", true, no, yes, "node-1 can't do that, since it has no TPM 2.0"},
		{"no Secure Boot", true, yes, no, "node-1 can't do that, since Secure Boot is off"},
		{"neither, and it doesn't matter", false, no, no, ""},
	} {
		dir := t.TempDir()
		if _, err := scaffold.Write(dir, scaffold.Values{Name: "home", TalosVersion: "v1.15.0", Arch: "amd64", EnrolmentURL: "https://192.0.2.5:8443",
			TalosPath: "machineconfig", SecureBoot: true, EncryptDisks: tc.encrypt, Installer: "192.0.2.5:5443/talos/installer"}); err != nil {
			t.Fatal(err)
		}

		b := &bootstrapper{w: testkit.NewWorkspace(t, dir, "main"), o: &setup.Options{}}
		if err := b.reload(); err != nil {
			t.Fatal(err)
		}

		w := b.waitingH5(t, "node-1", render.RoleControlPlane)
		w.hw.report.TPM, w.hw.report.SecureBoot = tc.tpm, tc.secureBoot

		if err := b.canEncrypt(w); (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
}

// With --yes no disk but the one to install on is wiped: a machine goes on without a volume that
// you wrote yourself, if there's no room.
func TestVolumesWithYes(t *testing.T) {
	t.Parallel()

	b := testHome(t, "")
	b.p.Yes = true

	for file, data := range map[string]string{
		installFile: "apiVersion: v1alpha1\nkind: UnattendedInstallConfig\nprovisioning:\n  diskSelector:\n    match: disk.model.startsWith(\"KINGSTON\")\n",
		"common/storage.yaml": "apiVersion: v1alpha1\nkind: UserVolumeConfig\nname: data\nprovisioning:\n  diskSelector:\n    match: disk.model.startsWith(\"Micron\")\n  maxSize: 50%\n" +
			"---\napiVersion: v1alpha1\nkind: SwapVolumeConfig\nname: swap\nprovisioning:\n  diskSelector:\n    match: system_disk\n  maxSize: 8GB\n" +
			"---\napiVersion: v1alpha1\nkind: VolumeConfig\nname: EPHEMERAL\nprovisioning:\n  maxSize: 100GB\n",
	} {
		if err := os.WriteFile(b.w.ClusterDir(file), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	w := b.waitingH5(t, "node-1", render.RoleControlPlane)
	w.hw.report.Disks[1].Free = 1 << 20

	if err := b.settleDisks(w, true, false); err != nil || len(w.hw.wipe) > 0 {
		t.Fatalf("wipes %v, %v", w.hw.wipe, err)
	}

	cfg, err := b.config(w)
	if err != nil {
		t.Fatal(err)
	}

	if volumes := hardware.Volumes(cfg); len(volumes) != 1 || volumes[0].Name != "swap" {
		t.Errorf("volumes %+v", volumes)
	}
}

// Only the disk that you said yes to is wiped.
func TestWipeDisks(t *testing.T) {
	t.Parallel()

	b := testHome(t, "")
	b.store = enrol.NewStore(1)

	w := b.waitingH5(t, "node-1", render.RoleControlPlane)
	w.hw.wipe = []wipedDisk{{w.hw.report.Disks[1], "data"}}

	var wiped []string

	b.wipeDisk = func(_ context.Context, _ *secrets.Bundle, _, disk string) error {
		wiped = append(wiped, disk)

		return nil
	}

	if err := b.wipeDisks(context.Background(), []*waitingMachine{w}); err != nil || !slices.Equal(wiped, []string{"nvme0n1"}) {
		t.Errorf("wiped %v, %v", wiped, err)
	}

	w.hw.wipe[0].disk.Holds = []string{"photos"} // what nvme0n1 held when you said yes

	if err := b.wipeDisks(context.Background(), []*waitingMachine{w}); err == nil || !strings.Contains(err.Error(), "left as it is") || len(wiped) != 1 {
		t.Errorf("wiped %v, %v", wiped, err)
	}
}

// A volume that doesn't come is a warning with Talos's reason: the machine runs without it.
func TestCheckVolumes(t *testing.T) {
	const config = "apiVersion: v1alpha1\nkind: UserVolumeConfig\nname: data\nprovisioning:\n  diskSelector:\n    match: system_disk\n  minSize: 1GB\n"

	b, out := testHome(t, ""), testkit.CaptureUI(t)
	b.o.Timeout = 0
	b.volumes = func(context.Context, *secrets.Bundle, string) (map[string]block.VolumeStatusSpec, error) {
		return map[string]block.VolumeStatusSpec{"u-data": {Phase: block.VolumePhaseFailed, ErrorMessage: "not enough space"}}, nil
	}

	if err := b.checkVolumes(context.Background(), nil, render.Machine{Name: "node-1", Address: "192.0.2.101"}, []byte(config)); err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(out.String(), "The volume data isn't ready on node-1 (failed: not enough space)") {
		t.Errorf("said\n%s", out)
	}
}

func TestCheckSize(t *testing.T) {
	t.Parallel()

	for v, want := range map[string]uint64{
		"100GB": 100_000_000_000, "100 gb": 100_000_000_000, "1.5GiB": 1_610_612_736, "200G": 200_000_000_000,
		"100": 0, "1,5GB": 0, "-20GB": 0, "50%": 0, "": 0, "all": 0, // no size with a unit
		"999MB": 0, "201GB": 0, // too small, and more than there is
	} {
		if got, err := checkSize(v, 1_000_000_000, 200_000_000_000, "nvme1n1"); got != want || (err == nil) != (want > 0) {
			t.Errorf("%q: %d, %v, want %d", v, got, err, want)
		}
	}
}
