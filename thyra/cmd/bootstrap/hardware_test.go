package bootstrap

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/nethelpers"
	"github.com/siderolabs/talos/pkg/machinery/resources/block"
	talosHW "github.com/siderolabs/talos/pkg/machinery/resources/hardware"
	"github.com/siderolabs/talos/pkg/machinery/resources/network"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/hardware"
	"github.com/vehagn/thyra/thyra/internal/testkit"
	"github.com/vehagn/thyra/thyra/netdocs"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// h5 is an Odroid H5 as Talos shows it: two NVMe drives, one of them Ceph's, the eMMC it
// booted from, two Realtek NICs (r8169 bound), an Intel GPU with no driver (i915 is an
// extension).
func h5(t *testing.T) state.State {
	t.Helper()

	ctx := context.Background()
	st := state.WrapCore(inmem.NewState())

	must := func(err error) {
		t.Helper()

		if err != nil {
			t.Fatal(err)
		}
	}

	si := talosHW.NewSystemInformation(talosHW.SystemInformationID)
	*si.TypedSpec() = talosHW.SystemInformationSpec{Manufacturer: "Hardkernel", ProductName: "ODROID-H5", BIOSVersion: "1.02"}
	must(st.Create(ctx, si))

	cpu := talosHW.NewProcessorInfo("0")
	*cpu.TypedSpec() = talosHW.ProcessorSpec{Manufacturer: "Intel(R) Corporation", ProductName: "Intel(R) Core(TM) i3-N305", CoreCount: 8, ThreadCount: 8}
	must(st.Create(ctx, cpu))

	for id, spec := range map[string]block.DiskSpec{
		"nvme0n1": {Transport: "nvme", Model: "Micron_7450_MTFDKBA480TFR", Size: 480103981056, PrettySize: "480 GB"},
		"nvme1n1": {Transport: "nvme", Model: "KINGSTON SEDC2000BYM8240G", Size: 240057409536, PrettySize: "240 GB"},
		"mmcblk0": {Transport: "mmc", Size: 58072236032, PrettySize: "58 GB"},
	} {
		d := block.NewDisk(block.NamespaceName, id)
		*d.TypedSpec() = spec
		must(st.Create(ctx, d))
	}

	for id, spec := range map[string]block.DiscoveredVolumeSpec{
		"nvme0n1":   {Name: "bluestore"},
		"nvme1n1":   {Name: "gpt"},
		"nvme1n1p1": {Parent: "nvme1n1", Name: "vfat", PartitionLabel: "EFI", Size: 1 << 30},
		"nvme1n1p2": {Parent: "nvme1n1", Name: "ext4", Size: 200 << 30},
		"mmcblk0":   {Name: "iso9660"},
	} {
		v := block.NewDiscoveredVolume(block.NamespaceName, id)
		*v.TypedSpec() = spec
		must(st.Create(ctx, v))
	}

	for _, l := range []struct{ name, mac, bus string }{{"enp1s0", "00:1e:06:45:e4:93", "0000:01:00.0"}, {"enp2s0", "00:1e:06:45:e1:44", "0000:02:00.0"}} {
		r := network.NewLinkStatus(network.NamespaceName, l.name)
		hw, _ := net.ParseMAC(l.mac)
		s := r.TypedSpec()
		s.Type, s.PermanentAddr, s.HardwareAddr, s.BusPath, s.Driver = nethelpers.LinkEther, nethelpers.HardwareAddr(hw), nethelpers.HardwareAddr(hw), l.bus, "r8169"
		s.LinkState, s.SpeedMegabits = true, 10000
		must(st.Create(ctx, r))
	}

	heard := network.NewLLDPNeighborStatus(network.NamespaceName, "enp1s0")
	heard.TypedSpec().Neighbors = []network.LLDPNeighborSpec{{ChassisID: "02:00:00:00:00:01", SystemName: "storage-switch", PortID: "0/3", PortDescription: "Port 3"}}
	must(st.Create(ctx, heard))

	at := network.NewAddressStatus(network.NamespaceName, "enp1s0/10.10.10.3/24")
	at.TypedSpec().LinkName, at.TypedSpec().Address = "enp1s0", netip.MustParsePrefix("10.10.10.3/24")
	must(st.Create(ctx, at))

	lo := network.NewLinkStatus(network.NamespaceName, "lo")
	lo.TypedSpec().Type = nethelpers.LinkLoopbck
	must(st.Create(ctx, lo))

	gpu := talosHW.NewPCIDeviceInfo("0000:00:02.0")
	*gpu.TypedSpec() = talosHW.PCIDeviceSpec{ClassID: "0x03", VendorID: "0x8086", ProductID: "0x46d0", Vendor: "Intel Corporation"}
	must(st.Create(ctx, gpu))

	return st
}

func TestFromTalosHints(t *testing.T) {
	t.Parallel()

	rep, err := hardware.FromTalos(context.Background(), h5(t))
	if err != nil {
		t.Fatal(err)
	}

	if rep.CPU.Vendor != "GenuineIntel" || len(rep.Disks) != 3 || len(rep.Links) != 2 || rep.Links[0].Speed() != "10G" {
		t.Fatalf("report: cpu %+v, %d disks, links %+v", rep.CPU, len(rep.Disks), rep.Links)
	}

	for i, want := range []string{"mmcblk0  (no model), 58 GB, mmc, holds iso9660", "nvme0n1  Micron_7450_MTFDKBA480TFR, 480 GB, nvme, holds bluestore",
		"nvme1n1  KINGSTON SEDC2000BYM8240G, 240 GB, nvme, holds EFI, ext4"} {
		if got := hardware.DescribeDisk(rep.Disks[i]); got != want {
			t.Errorf("disk %d: %q, want %q", i+1, got, want)
		}
	}

	if got, want := describeLink(rep.Links[0], false), "enp1s0  10G, 10.10.10.3/24, MAC 00:1e:06:45:e4:93, bus 0000:01:00.0, driver r8169, at storage-switch (Port 3)"; got != want {
		t.Errorf("link %q, want %q", got, want)
	}

	var got []string
	for _, h := range rep.Hints() {
		got = append(got, h.Extension)
	}

	for _, want := range []string{"siderolabs/intel-ucode", "siderolabs/i915", "siderolabs/realtek-firmware"} {
		if !strings.Contains(strings.Join(got, " "), want) {
			t.Errorf("hints %v: no %s", got, want)
		}
	}
}

// testHome is a new cluster's repository, and a bootstrap in it that gets answers.
func testHome(t *testing.T, answers string) *bootstrapper {
	t.Helper()

	dir := t.TempDir()

	v := scaffold.Values{Name: "home", TalosVersion: "v1.15.0", KubernetesVersion: "v1.35.2", Arch: "amd64",
		EnrolmentURL: "https://192.0.2.5:8443", TalosPath: "machineconfig"}
	if _, err := scaffold.Write(dir, v); err != nil {
		t.Fatal(err)
	}

	b := &bootstrapper{w: testkit.NewWorkspace(t, dir, "main"), o: &options{Timeout: time.Second},
		p: &ui.Prompter{In: bufio.NewReader(strings.NewReader(answers)), Out: io.Discard, TTY: true},
		look: func(context.Context, *secrets.Bundle, string, string) (*machineHardware, error) {
			return h5Hardware(t), nil
		}}

	if err := b.reload(); err != nil {
		t.Fatal(err)
	}

	return b
}

// h5Hardware is what bootstrap reads from an H5, which reached Thyra by enp2s0.
func h5Hardware(t *testing.T) *machineHardware {
	t.Helper()

	rep, err := hardware.FromTalos(context.Background(), h5(t))
	if err != nil {
		t.Fatal(err)
	}

	return &machineHardware{report: rep, aliases: map[string]string{}, lease: netdocs.Lease{Link: "enp2s0"}}
}

// waitingH5 is an H5 that waits, with its hardware read.
func (b *bootstrapper) waitingH5(t *testing.T, name, role string) *waitingMachine {
	t.Helper()

	keys, err := testkit.Secrets()
	if err != nil {
		t.Fatal(err)
	}

	w := &waitingMachine{keys: keys, doc: v1alpha1.NewMachine(name, v1alpha1.MachineSpec{Role: role, UUID: name}), hw: h5Hardware(t)}
	b.waiting = append(b.waiting, w)

	return w
}

func (b *bootstrapper) read(t *testing.T, file string) string {
	t.Helper()

	data, err := os.ReadFile(b.w.ClusterDir(file))
	if err != nil {
		t.Fatal(err)
	}

	return string(data)
}

// The first machine: pick the Kingston by number and name the links. What it writes makes a
// config that installs on the Kingston alone, on every machine built the same.
func TestHardwareStepAsks(t *testing.T) {
	// The default selector picks both NVMe drives: 9 is no disk and Enter none, 3 the
	// Kingston (after mmcblk0 and nvme0n1). Then the links from the list: enp2s0, which
	// reached Thyra, the default (lan), enp1s0 "ceph".
	b := testHome(t, "9\n\n3\nn\n\nceph\n")

	w := b.waitingH5(t, "hilbert", render.RoleControlPlane)
	if err := b.pickInstallDisk(w, false); err != nil {
		t.Fatal(err)
	}

	if err := b.nameLinks(context.Background(), w); err != nil {
		t.Fatal(err)
	}

	if got := b.read(t, installFile); !strings.Contains(got, `match: disk.transport == "nvme" && disk.model == "KINGSTON SEDC2000BYM8240G"`) {
		t.Errorf("install.yaml:\n%s", got)
	}

	if w.hw.disk.ID != "nvme1n1" || w.hw.aliases["enp1s0"] != "ceph" || w.hw.aliases["enp2s0"] != "lan" {
		t.Errorf("disk %s, aliases %v", w.hw.disk.ID, w.hw.aliases)
	}

	known, err := b.linkNames(w)
	if err != nil || known["ceph"] != "0000:01:00.0" || known["lan"] != "0000:02:00.0" {
		t.Errorf("links.yaml read back: %v, %v", known, err)
	}

	// The next machine asks nothing: the selector picks its Kingston, and its links get
	// the same names by bus path.
	next := b.waitingH5(t, "germain", render.RoleWorker)

	if err := b.pickInstallDisk(next, false); err != nil || next.hw.disk.ID != "nvme1n1" {
		t.Errorf("germain: %+v, %v", next.hw.disk, err)
	}

	out := testkit.CaptureUI(t)

	if err := b.nameLinks(context.Background(), next); err != nil || next.hw.aliases["enp2s0"] != "lan" {
		t.Errorf("germain: %v, %v", next.hw.aliases, err)
	}

	// The one that reached Thyra comes first.
	if said := out.String(); !strings.Contains(said, "enp2s0 is called lan\n   ✓ enp1s0 is called ceph\n") {
		t.Errorf("germain's names:\n%s", said)
	}

	// Static addresses on the named link: no alias of their own.
	s := netdocs.Static{Alias: "lan", MAC: "00:1e:06:45:e1:44"}
	s.Address, s.Gateway = netip.MustParsePrefix("192.168.1.203/24"), netip.MustParseAddr("192.168.1.1")

	patches, err := netdocs.StaticPatches("hilbert", s)
	if err != nil || len(patches) != 1 || !s.Replaces(&patches[0]) {
		t.Fatalf("patches: %d, %v", len(patches), err)
	}
}

// With --yes nothing is guessed: a selector that picks two disks stops it, with the disks as
// they were.
func TestPickInstallDiskYes(t *testing.T) {
	t.Parallel()

	b := testHome(t, "")
	b.p = &ui.Prompter{Yes: true}

	if err := b.pickInstallDisk(b.waitingH5(t, "node-1", render.RoleControlPlane), false); !errors.Is(err, errInstallDisk) {
		t.Errorf("err %v", err)
	}
}

// You're asked even if a machine has only one NVMe disk, which Enter takes. That settles it for the
// next machine with such a disk, though not for one with another disk.
func TestPickOnlyDisk(t *testing.T) {
	t.Parallel()

	const kingston = `disk.transport == "nvme" && disk.model == "KINGSTON SEDC2000BYM8240G"`

	one := func(b *bootstrapper, name, model string) *waitingMachine {
		w := b.waitingH5(t, name, render.RoleWorker)
		w.hw.report.Disks = slices.Delete(w.hw.report.Disks, 1, 2) // leaves the eMMC and the Kingston
		w.hw.report.Disks[1].Model = model

		return w
	}

	var asked strings.Builder

	b := testHome(t, "")
	b.p.Out = &asked

	for _, c := range []struct {
		name, model string
		asks        bool
	}{
		{"node-1", "KINGSTON SEDC2000BYM8240G", true},
		{"node-2", "KINGSTON SEDC2000BYM8240G", false},
		{"node-3", "Samsung", true},
	} {
		asked.Reset()

		w := one(b, c.name, c.model)
		if err := b.pickInstallDisk(w, false); err != nil || w.hw.disk.ID != "nvme1n1" {
			t.Errorf("%s: %+v, %v", c.name, w.hw.disk, err)
		}

		if got := strings.Contains(asked.String(), "Install on which disk?"); got != c.asks {
			t.Errorf("%s: asked %v, want %v", c.name, got, c.asks)
		}

		if got := b.read(t, installFile); !strings.Contains(got, "match: "+kingston+"\n") {
			t.Errorf("%s: install.yaml:\n%s", c.name, got)
		}
	}

	// Nobody is there to ask.
	b = testHome(t, "")
	b.p = &ui.Prompter{Yes: true}

	yes := one(b, "node-1", "KINGSTON SEDC2000BYM8240G")
	if err := b.pickInstallDisk(yes, false); err != nil || yes.hw.disk.ID != "nvme1n1" {
		t.Errorf("--yes: %+v, %v", yes.hw.disk, err)
	}

	if got := b.read(t, installFile); strings.Contains(got, "KINGSTON") {
		t.Errorf("--yes wrote a selector:\n%s", got)
	}
}

// The selector for the disk you pick goes into common/install.yaml, unless a machine would
// then install elsewhere than settled, or machines are installed by it already: then it goes
// into the one Machine.
func TestSelectDiskWhere(t *testing.T) {
	t.Parallel()

	const kingston = `disk.transport == "nvme" && disk.model == "KINGSTON SEDC2000BYM8240G"`

	for name, c := range map[string]struct {
		change func(t *testing.T, b *bootstrapper, second *waitingMachine)
		own    bool // the second machine gets its own selector
	}{
		"built the same": {func(*testing.T, *bootstrapper, *waitingMachine) {}, false},
		"another drive": {func(_ *testing.T, _ *bootstrapper, w *waitingMachine) {
			w.hw.report.Disks[2].Model = "Samsung"
		}, true},
		"a role's selector goes before the common one": {func(t *testing.T, b *bootstrapper, _ *waitingMachine) {
			doc := "apiVersion: v1alpha1\nkind: UnattendedInstallConfig\nprovisioning:\n  diskSelector:\n    match: disk.transport == \"nvme\"\n"
			if err := os.WriteFile(b.w.ClusterDir("worker/install.yaml"), []byte(doc), 0o644); err != nil {
				t.Fatal(err)
			}
		}, true},
		"machines installed already": {func(_ *testing.T, b *bootstrapper, w *waitingMachine) {
			b.inv.Machines = []render.Machine{{Name: "node-1", Role: render.RoleControlPlane}}
			w.hw.report.Disks[2].Model = "Samsung"
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			b := testHome(t, "3\n3\n")
			first, second := b.waitingH5(t, "node-1", render.RoleControlPlane), b.waitingH5(t, "node-2", render.RoleWorker)

			if err := b.pickInstallDisk(first, false); err != nil {
				t.Fatal(err)
			}

			c.change(t, b, second)

			if err := b.pickInstallDisk(second, false); err != nil {
				t.Fatal(err)
			}

			if got := b.read(t, installFile); !strings.Contains(got, "match: "+kingston+"\n") {
				t.Errorf("install.yaml:\n%s", got)
			}

			if own := second.hw.install != nil; own != c.own {
				t.Errorf("a selector of its own: %v, want %v", own, c.own)
			}

			for _, w := range []*waitingMachine{first, second} {
				if expr, picked, err := b.installDisks(w); err != nil || len(picked) != 1 || picked[0].ID != "nvme1n1" {
					t.Errorf("%s: %s picks %v, %v", w.name(), expr, picked, err)
				}
			}
		})
	}
}

// The wipe question: p picks the disks again, and only a yes goes on.
func TestConfirmInstalls(t *testing.T) {
	t.Parallel()

	b := testHome(t, "3\np\n2\ny\n")

	w := b.waitingH5(t, "node-1", render.RoleControlPlane)
	if err := b.pickInstallDisk(w, false); err != nil {
		t.Fatal(err)
	}

	if err := b.confirmInstalls(b.waiting); err != nil {
		t.Fatal(err)
	}

	if w.hw.disk.ID != "nvme0n1" || !strings.Contains(b.read(t, installFile), "Micron") {
		t.Errorf("disk %s, install.yaml:\n%s", w.hw.disk.ID, b.read(t, installFile))
	}

	for answer, p := range map[string]*ui.Prompter{
		"Enter":       {In: bufio.NewReader(strings.NewReader("\n")), Out: io.Discard, TTY: true},
		"no terminal": {In: bufio.NewReader(strings.NewReader("")), Out: io.Discard},
	} {
		if b.p = p; b.confirmInstalls(b.waiting) == nil {
			t.Errorf("%s wipes a disk", answer)
		}
	}

	if b.p = (&ui.Prompter{Yes: true}); b.confirmInstalls(b.waiting) != nil {
		t.Error("--yes doesn't go on")
	}
}

// What every machine of a new cluster wants goes into cluster.yaml, where the machines added
// later get it too. The rest goes to the machines that want it.
func TestSuggestExtensions(t *testing.T) {
	t.Parallel()

	const ucode, i915, nic = "siderolabs/intel-ucode", "siderolabs/i915", "siderolabs/realtek-firmware"

	for name, c := range map[string]struct {
		installed []render.Machine
		answers   string
		cluster   []string
		own       [2][]string
	}{
		"a new cluster":     {nil, "y\ny\n", []string{ucode, i915}, [2][]string{nil, {nic}}},
		"no, and no":        {nil, "n\nn\n", nil, [2][]string{}},
		"a running cluster": {[]render.Machine{{Name: "old"}}, "y\ny\n", nil, [2][]string{{ucode, i915}, {ucode, i915, nic}}},
	} {
		t.Run(name, func(t *testing.T) {
			b := testHome(t, c.answers)
			b.inv.Machines = c.installed
			first := b.waitingH5(t, "node-1", render.RoleControlPlane)
			second := b.waitingH5(t, "node-2", render.RoleWorker)

			for i := range first.hw.report.Links { // no Realtek NICs in this one
				first.hw.report.Links[i].Driver = "igc"
			}

			if err := b.suggestExtensions(b.waiting); err != nil {
				t.Fatal(err)
			}

			if err := b.reload(); err != nil {
				t.Fatal(err)
			}

			if got := b.inv.Spec.OS.Schematic.Extensions(); !slices.Equal(got, c.cluster) {
				t.Errorf("cluster.yaml: %v, want %v", got, c.cluster)
			}

			for i, w := range []*waitingMachine{first, second} {
				if !slices.Equal(w.hw.extensions, c.own[i]) {
					t.Errorf("%s: %v, want %v", w.name(), w.hw.extensions, c.own[i])
				}
			}
		})
	}
}

// What the machines of a class want goes there, also if that's every machine of a new cluster. With more
// than one class you say which, and a class that installed machines have is left alone.
func TestSuggestClassExtensions(t *testing.T) {
	t.Parallel()

	const ucode, i915, nic = "siderolabs/intel-ucode", "siderolabs/i915", "siderolabs/realtek-firmware"

	all, both := []string{ucode, i915, nic}, []string{ucode, i915}

	for name, c := range map[string]struct {
		installed []render.Machine
		classes   [2][]string
		answers   string
		cluster   []string
		h5, gpu   []string
		own       [2][]string
	}{
		// The network card is only in the second one, so that one is asked about on its own.
		"the same class":     {nil, [2][]string{{"h5"}, {"h5"}}, "y\ny\n", nil, both, nil, [2][]string{nil, {nic}}},
		"no":                 {nil, [2][]string{{"h5"}, {"h5"}}, "n\nn\n", nil, nil, nil, [2][]string{}},
		"a class each":       {nil, [2][]string{{"gpu"}, {"h5"}}, "y\ny\n", both, []string{nic}, nil, [2][]string{}},
		"only one has one":   {nil, [2][]string{nil, {"h5"}}, "y\ny\n", both, []string{nic}, nil, [2][]string{}},
		"the first of two":   {nil, [2][]string{{"h5", "gpu"}, {"h5", "gpu"}}, "\ny\n", nil, both, nil, [2][]string{nil, {nic}}},
		"the second of two":  {nil, [2][]string{{"h5", "gpu"}, {"h5", "gpu"}}, "gpu\ny\n", nil, nil, both, [2][]string{nil, {nic}}},
		"neither of two":     {nil, [2][]string{{"h5", "gpu"}, {"h5", "gpu"}}, "none\ny\n", nil, nil, nil, [2][]string{nil, {nic}}},
		"one more class":     {nil, [2][]string{{"h5"}, {"h5", "gpu"}}, "y\ny\n", nil, both, []string{nic}, [2][]string{}},
		"installed ones too": {[]render.Machine{{Name: "old", Classes: []string{"h5"}}}, [2][]string{{"h5"}, {"h5", "gpu"}}, "y\ny\n", nil, nil, all, [2][]string{both, nil}},
	} {
		t.Run(name, func(t *testing.T) {
			b := testHome(t, c.answers)

			for _, class := range []string{"h5", "gpu"} {
				if err := os.MkdirAll(b.w.ClusterDir(render.ClassesFolder, class), 0o755); err != nil {
					t.Fatal(err)
				}
			}

			b.inv.Machines = c.installed
			machines := []*waitingMachine{b.waitingH5(t, "node-1", render.RoleControlPlane), b.waitingH5(t, "node-2", render.RoleWorker)}

			for i, w := range machines {
				w.doc.Spec.Classes = c.classes[i]
			}

			for i := range machines[0].hw.report.Links { // no Realtek NICs in this one
				machines[0].hw.report.Links[i].Driver = "igc"
			}

			if err := b.suggestExtensions(b.waiting); err != nil {
				t.Fatal(err)
			}

			if err := b.reload(); err != nil {
				t.Fatal(err)
			}

			for _, x := range []struct {
				of        string
				got, want []string
			}{
				{"cluster.yaml", b.inv.Spec.OS.Schematic.Extensions(), c.cluster},
				{"h5", b.inv.Classes["h5"].Extensions, c.h5},
				{"gpu", b.inv.Classes["gpu"].Extensions, c.gpu},
				{"node-1", machines[0].hw.extensions, c.own[0]},
				{"node-2", machines[1].hw.extensions, c.own[1]},
			} {
				if !slices.Equal(x.got, x.want) {
					t.Errorf("%s: %v, want %v", x.of, x.got, x.want)
				}
			}
		})
	}
}

// Bootstrap asks about the watchdog only where it found one, and Talos takes what it writes.
func TestSuggestWatchdog(t *testing.T) {
	for name, c := range map[string]struct {
		has     [2]bool
		answers string
		says    string
		writes  bool
	}{
		"each has one": {[2]bool{true, true}, "\n", "node-2 has one (wdat_wdt)", true},
		"one has one":  {[2]bool{true, false}, "y\n", "Found none on node-2.", true},
		"no":           {[2]bool{true, true}, "n\n", "node-1 has one (wdat_wdt)", false},
		"none has one": {[2]bool{}, "", "Found none on node-1, node-2.", false},
	} {
		t.Run(name, func(t *testing.T) {
			out := testkit.CaptureUI(t)
			b := testHome(t, c.answers)

			for i, role := range []string{render.RoleControlPlane, render.RoleWorker} {
				if w := b.waitingH5(t, fmt.Sprintf("node-%d", i+1), role); c.has[i] {
					w.hw.report.Watchdogs = []hardware.Watchdog{{Device: "/dev/watchdog0", Identity: "wdat_wdt"}}
				}
			}

			if err := b.suggestWatchdog(b.waiting); err != nil {
				t.Fatal(err)
			}

			if !strings.Contains(out.String(), c.says) {
				t.Errorf("no %q in\n%s", c.says, out)
			}

			if workspace.Exists(b.w.ClusterDir(watchdogFile)) != c.writes {
				t.Fatalf("%s written: %v, want %v", watchdogFile, !c.writes, c.writes)
			}

			if !c.writes {
				return
			}

			cfg, err := configloader.NewFromBytes([]byte(b.read(t, watchdogFile)))
			if err != nil {
				t.Fatal(err)
			}

			if wd := cfg.Runtime().WatchdogTimer(); wd == nil || wd.Device() != "/dev/watchdog0" || wd.Timeout() != time.Minute {
				t.Errorf("the watchdog Talos reads from it: %+v", wd)
			}
		})
	}
}

func TestCheckAlias(t *testing.T) {
	t.Parallel()

	for v, ok := range map[string]bool{"": false, "lan": true, "ceph-10g": true, "eth0": false, "enp1s0": false, "LAN": false, "averyveryverylongname": false, "lo": false} {
		if err := checkAlias(v, []string{"taken"}); (err == nil) != ok {
			t.Errorf("checkAlias(%q): %v", v, err)
		}
	}

	if checkAlias("taken", []string{"taken"}) == nil {
		t.Error("a name twice")
	}
}
