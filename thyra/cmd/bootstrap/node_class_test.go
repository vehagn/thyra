package bootstrap

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/siderolabs/talos/pkg/machinery/config/configloader"

	"github.com/vehagn/thyra/thyra/hardware"
	"github.com/vehagn/thyra/thyra/internal/clusterdir"
	"github.com/vehagn/thyra/thyra/internal/testkit"
	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/render"
)

const uuid4 = "4c4c4544-0042-3510-8052-b4c04f4d3234"

// newMixedCluster is a cluster whose machines all have a volume, and a limit for Talos.
func newMixedCluster(t *testing.T) *lab {
	t.Helper()

	l := newCluster(t, false, 1, 1)
	l.write("machineconfig/"+clusterdir.VolumesFile, `apiVersion: v1alpha1
kind: VolumeConfig
name: EPHEMERAL
provisioning:
  maxSize: 100GB
---
apiVersion: v1alpha1
kind: UserVolumeConfig
name: data
provisioning:
  diskSelector:
    match: system_disk
  minSize: 1GB
  maxSize: 5GB
`)
	l.write("machineconfig/common/networks.yaml", "apiVersion: v1alpha1\nkind: VLANConfig\nname: iot\nvlanID: 20\nparent: ceph\n---\n"+
		"apiVersion: v1alpha1\nkind: DHCPv4Config\nname: lan\n")
	l.git("add", ".")
	l.git("commit", "-qm", "volumes")

	return l
}

// other is a machine with other disks than the lab's own: no Kingston, and a big SATA disk.
func (l *lab) other(name, uuid, address string) *bootedMachine {
	m := l.machine(name, uuid, address)
	m.disks = slices.DeleteFunc(m.disks, func(d hardware.Disk) bool { return d.ID == "nvme1n1" })

	sda := m.disks[0]
	sda.ID, sda.Model, sda.Transport, sda.Serial, sda.BusPath, sda.Size = "sda", "Samsung SSD 870", "sata", "S1", "/pci0000:00/0000:00:17.0/ata1", 2_000_000_000_000
	m.disks = append(m.disks, sda)
	m.fill("sda")

	return m
}

// linksOf are the names that a machine's ports get by its config, as "bus name".
func linksOf(t *testing.T, m *bootedMachine) (out []string) {
	t.Helper()

	cfg, err := configloader.NewFromBytes(m.config)
	if err != nil {
		t.Fatal(err)
	}

	for _, a := range cfg.NetworkLinkAliasConfigs() {
		out = append(out, a.Name()+" "+a.LinkSelector().String())
	}

	return out
}

const (
	theSamsung    = "sda"
	otherVolumes  = "n"
	onlyThisOne   = ""
	nameStorage   = "storage"
	sameVolumes   = ""
	anyWorker     = ""
	onTheInstall  = ""
	aFilesystem   = ""
	withoutLimits = ""
)

// A machine with other hardware gets its own disk, partitions and port names, which go into a
// class. The next one like it only has to name that, and the other machines keep what they have.
func TestNodeAddDifferent(t *testing.T) {
	l := newMixedCluster(t)
	l.switchOn(l.other("node-2", uuid2, "192.0.2.102"))

	out := testkit.CaptureUI(t)

	if err := l.add([]string{"node-2"}, anyWorker, ownSettings,
		theSamsung, otherVolumes, "500GB", "data", onTheInstall, allOfIt, aFilesystem, noVolume,
		fromTheList, nameLAN, nameStorage,
		"same", "GPU", "n", "gpu",
		noExtension, wipe, commitMachines); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}

	m := l.machines[1]
	if !slices.Equal(m.wiped, []string{"sda"}) || len(m.cleared) > 0 {
		t.Errorf("it wiped %v and %v", m.wiped, m.cleared)
	}

	check := func(name string, m *bootedMachine) {
		t.Helper()

		if got := l.machineDoc(name); !slices.Equal(got.Classes, []string{"gpu"}) || len(got.Patches) > 0 {
			t.Errorf("%s has the classes %v and %d patches", name, got.Classes, len(got.Patches))
		}

		if got, want := linksOf(t, m), []string{`lan link.bus_path == "0000:02:00.0"`, `storage link.bus_path == "0000:01:00.0"`}; !slices.Equal(got, want) {
			t.Errorf("%s's ports are %q, want %q", name, got, want)
		}

		if got := m.disk("sda").Holds; !slices.Equal(got, []string{"META", "STATE", "EPHEMERAL", "u-data"}) {
			t.Errorf("%s's disk has %v", name, got)
		}

		for _, want := range []string{"maxSize: 500GB\n", "minSize: 1GB\n", `disk.model == "Samsung SSD 870"`} {
			if !strings.Contains(string(m.config), want) {
				t.Errorf("%s's config lacks %q", name, want)
			}
		}

		if strings.Contains(string(m.config), "maxSize: 5GB\n") {
			t.Errorf("%s's volume still has the size of the others'", name)
		}
	}

	check("node-2", m)

	if s := out.String(); !strings.Contains(s, "node-2 doesn't have a port with that name, so it can't join it") {
		t.Errorf("it doesn't say that iot is out of reach:\n%s", s)
	}

	if s := l.git("status", "--porcelain"); s != "" {
		t.Errorf("not committed:\n%s", s)
	}

	// Another one like it, and one more by --class.
	l.switchOn(l.other("node-3", uuid3, "192.0.2.103"))

	if err := l.add([]string{"node-3"}, anyWorker, "gpu", noExtension, wipe, commitMachines); err != nil {
		t.Fatal(err)
	}

	check("node-3", l.machines[2])

	if s := out.String(); !strings.Contains(s, "2. gpu        machineconfig/classes/gpu/, like node-2\n") {
		t.Errorf("it doesn't offer the class:\n%s", s)
	}

	l.switchOn(l.other("node-4", uuid4, "192.0.2.104"))

	if err := l.node("add", []string{anyWorker, noExtension, wipe, commitMachines}, func(ctx context.Context, b *bootstrapper) error {
		b.o.Classes = []string{"gpu"}

		return b.add(ctx, []string{"node-4"})
	}); err != nil {
		t.Fatal(err)
	}

	check("node-4", l.machines[3])

	l.wantPlan(map[string]string{"node-1": plan.ActionApply, "node-2": plan.ActionNone, "node-3": plan.ActionNone, "node-4": plan.ActionNone})
}

// Without a name for its type, a machine's own settings are its Machine's patches. Another one
// that takes its place keeps those that don't go by the hardware.
func TestNodeAddDifferentAlone(t *testing.T) {
	t.Parallel()

	l := newMixedCluster(t)
	l.switchOn(l.other("node-2", uuid2, "192.0.2.102"))

	const pickAgain = "p"

	if err := l.add([]string{"node-2"}, anyWorker, ownSettings,
		theSamsung, otherVolumes, withoutLimits, noVolume,
		fromTheList, nameLAN, "",
		onlyThisOne, noExtension,
		pickAgain, theSamsung, otherVolumes, "1TB", "scratch", onTheInstall, allOfIt, aFilesystem, noVolume,
		wipe, commitMachines); err != nil {
		t.Fatal(err)
	}

	m := l.machines[1]

	if got := m.disk("sda").Holds; !slices.Equal(got, []string{"META", "STATE", "EPHEMERAL", "u-scratch"}) {
		t.Errorf("its disk has %v", got)
	}

	if got := linksOf(t, m); len(got) != 2 {
		t.Errorf("its ports are %q, want those of the others", got)
	}

	if got := l.machineDoc("node-2"); len(got.Classes) > 0 || len(got.Patches) != 4 {
		t.Errorf("it has the classes %v and %d patches, want its disk, no data, its limit and scratch:\n%s", got.Classes, len(got.Patches), l.git("show", "HEAD"))
	}
}

// Picking the disk again writes the class again.
func TestNodeAddDifferentAgain(t *testing.T) {
	t.Parallel()

	l := newMixedCluster(t)
	l.switchOn(l.other("node-2", uuid2, "192.0.2.102"))

	const pickAgain, theMicron = "p", "nvme0n1"

	if err := l.add([]string{"node-2"}, anyWorker, ownSettings,
		theSamsung, otherVolumes, "500GB", noVolume,
		fromTheList, nameLAN, nameCeph,
		"gpu", noExtension,
		pickAgain, theMicron, sameVolumes,
		wipe, commitMachines); err != nil {
		t.Fatal(err)
	}

	if m := l.machines[1]; !slices.Equal(m.wiped, []string{"nvme0n1"}) {
		t.Errorf("it wiped %v", m.wiped)
	}

	classes, err := render.Classes(l.dir + "/machineconfig")
	if err != nil || !slices.Equal(classes, []string{"gpu"}) {
		t.Errorf("classes %v, %v", classes, err)
	}

	if files := strings.Fields(l.git("ls-files", "machineconfig/classes")); !slices.Equal(files, []string{"machineconfig/classes/gpu/install.yaml"}) {
		t.Errorf("the class has %v", files)
	}
}

// A class that isn't there stops node add before anything is built.
func TestNodeAddUnknownClass(t *testing.T) {
	t.Parallel()

	l := newCluster(t, false, 1, 1)

	if err := l.node("add", nil, func(ctx context.Context, b *bootstrapper) error {
		b.o.Classes = []string{"gpu"}

		return b.add(ctx, []string{"node-2"})
	}); err == nil || !strings.Contains(err.Error(), "there's no class gpu, since machineconfig/classes/ has none yet") {
		t.Errorf("err %v", err)
	}
}
