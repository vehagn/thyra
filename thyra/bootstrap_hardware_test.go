package main

import (
	"bufio"
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/siderolabs/talos/pkg/machinery/nethelpers"
	"github.com/siderolabs/talos/pkg/machinery/resources/block"
	talosHW "github.com/siderolabs/talos/pkg/machinery/resources/hardware"
	"github.com/siderolabs/talos/pkg/machinery/resources/network"

	"github.com/vehagn/thyra/thyra/hardware"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/scaffold"
)

// h5 is an Odroid H5 in maintenance mode, as Talos shows it: two NVMe drives, the eMMC,
// two Realtek NICs (r8169 bound), an Intel GPU with no driver (i915 is an extension).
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
		"nvme0n1": {Transport: "nvme", Model: "Micron_7450_MTFDKBA480TFR", PrettySize: "480 GB"},
		"nvme1n1": {Transport: "nvme", Model: "KINGSTON SEDC2000BYM8240G", PrettySize: "240 GB"},
		"mmcblk0": {Transport: "mmc", PrettySize: "58 GB"},
	} {
		d := block.NewDisk(block.NamespaceName, id)
		*d.TypedSpec() = spec
		must(st.Create(ctx, d))
	}

	for _, l := range []struct{ name, mac, bus string }{{"enp1s0", "00:1e:06:45:e4:93", "0000:01:00.0"}, {"enp2s0", "00:1e:06:45:e1:44", "0000:02:00.0"}} {
		r := network.NewLinkStatus(network.NamespaceName, l.name)
		hw, _ := net.ParseMAC(l.mac)
		s := r.TypedSpec()
		s.Type, s.PermanentAddr, s.HardwareAddr, s.BusPath, s.Driver = nethelpers.LinkEther, nethelpers.HardwareAddr(hw), nethelpers.HardwareAddr(hw), l.bus, "r8169"
		s.LinkState, s.SpeedMegabits = true, 10000
		must(st.Create(ctx, r))
	}

	lo := network.NewLinkStatus(network.NamespaceName, "lo")
	lo.TypedSpec().Type = nethelpers.LinkLoopbck
	must(st.Create(ctx, lo))

	gpu := talosHW.NewPCIDeviceInfo("0000:00:02.0")
	*gpu.TypedSpec() = talosHW.PCIDeviceSpec{ClassID: "0x03", VendorID: "0x8086", ProductID: "0x46d0", Vendor: "Intel Corporation"}
	must(st.Create(ctx, gpu))

	return st
}

func TestFromTalosHints(t *testing.T) {
	rep, err := hardware.FromTalos(context.Background(), h5(t), "hilbert")
	if err != nil {
		t.Fatal(err)
	}

	if rep.CPU.Vendor != "GenuineIntel" || len(rep.Disks) != 3 || len(rep.Links) != 2 || rep.Links[0].Speed() != "10G" {
		t.Fatalf("report: cpu %+v, %d disks, links %+v", rep.CPU, len(rep.Disks), rep.Links)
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

// The first machine: pick the Kingston by number, name the links, take the extensions
// and the watchdog. The files it writes make a config that installs on the Kingston alone.
func TestHardwareStepAsks(t *testing.T) {
	dir := t.TempDir()

	v := scaffold.Values{Name: "home", TalosVersion: "v1.15.0", KubernetesVersion: "v1.35.2", Arch: "amd64",
		EnrolmentURL: "https://192.0.2.5:8443", TalosPath: "machineconfig"}
	if _, err := scaffold.Write(dir, v); err != nil {
		t.Fatal(err)
	}

	rep, err := hardware.FromTalos(context.Background(), h5(t), "hilbert")
	if err != nil {
		t.Fatal(err)
	}

	// Talos took the Micron (nvme0n1): the default selector picks both NVMe drives.
	hw := &machineHardware{report: rep, aliases: map[string]string{}, lease: lease{link: "enp2s0"}, installedOn: "nvme0n1"}

	// The default selector picks both NVMe drives: 9 is no disk, 3 the Kingston (after
	// mmcblk0 and nvme0n1). Then
	// enp1s0 "ceph", enp2s0 the default (lan, since it reached Thyra).
	in := "9\n3\nceph\n\n"
	b := &bootstrapper{p: &prompter{in: bufio.NewReader(strings.NewReader(in)), out: io.Discard, tty: true}, w: newTestWorkspace(t, dir, "main")}

	if err := b.reload(); err != nil {
		t.Fatal(err)
	}

	if err := b.pickInstallDisk("hilbert", render.RoleControlPlane, "", hw); err != nil {
		t.Fatal(err)
	}

	if err := b.nameLinks("hilbert", hw); err != nil {
		t.Fatal(err)
	}

	install, _ := os.ReadFile(filepath.Join(dir, "machineconfig", installFile))
	if !strings.Contains(string(install), `match: disk.transport == "nvme" && disk.model == "KINGSTON SEDC2000BYM8240G"`) {
		t.Errorf("install.yaml:\n%s", install)
	}

	if hw.aliases["enp1s0"] != "ceph" || hw.aliases["enp2s0"] != "lan" {
		t.Errorf("aliases = %v", hw.aliases)
	}

	known, err := readLinkAliases(filepath.Join(dir, "machineconfig", linksFile))
	if err != nil || known["ceph"] != "0000:01:00.0" || known["lan"] != "0000:02:00.0" {
		t.Errorf("links.yaml read back: %v, %v", known, err)
	}

	// The next machine asks nothing: its links get the same names by bus path.
	next := &machineHardware{report: rep, aliases: map[string]string{}}
	b.p = &prompter{yes: true}

	if err := b.nameLinks("germain", next); err != nil || next.aliases["enp2s0"] != "lan" {
		t.Errorf("germain: %v, %v", next.aliases, err)
	}

	if err := addExtensions(filepath.Join(dir, "machineconfig", render.ClusterFile), []string{"siderolabs/intel-ucode", "siderolabs/i915"}); err != nil {
		t.Fatal(err)
	}

	cluster, _ := os.ReadFile(filepath.Join(dir, "machineconfig", render.ClusterFile))
	if !strings.Contains(string(cluster), "# The Kubernetes API endpoint") {
		t.Error("cluster.yaml lost its comments")
	}

	if err := b.reload(); err != nil {
		t.Fatal(err)
	}

	if got := b.inv.Spec.Talos.Schematic.Customization.SystemExtensions.OfficialExtensions; strings.Join(got, ",") != "siderolabs/intel-ucode,siderolabs/i915" {
		t.Errorf("extensions = %v", got)
	}

	// Static addresses on the named link: no alias of their own.
	s := staticNet{alias: "lan", mac: "00:1e:06:45:e1:44"}
	s.address, s.gateway = mustPrefix("192.168.1.203/24"), mustAddr("192.168.1.1")

	patches, err := staticPatches("hilbert", s)
	if err != nil || len(patches) != 2 || !isStaticPatch(&patches[0]) {
		t.Fatalf("patches: %d, %v", len(patches), err)
	}

	// The selector now picks the Kingston, and Talos runs from it.
	hw.installedOn = "nvme1n1"
	if err := b.checkInstallDisk("hilbert", render.RoleControlPlane, "", hw); err != nil {
		t.Error(err)
	}
}

func TestCheckAlias(t *testing.T) {
	for v, ok := range map[string]bool{"": true, "lan": true, "ceph-10g": true, "eth0": false, "enp1s0": false, "LAN": false, "averyveryverylongname": false, "lo": false} {
		if err := checkAlias(v, []string{"taken"}); (err == nil) != ok {
			t.Errorf("checkAlias(%q): %v", v, err)
		}
	}

	if checkAlias("taken", []string{"taken"}) == nil {
		t.Error("a name twice")
	}
}
