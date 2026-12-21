package hardware

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/siderolabs/talos/pkg/machinery/resources/block"

	"github.com/vehagn/thyra/thyra/internal/testdocs"
	"github.com/vehagn/thyra/thyra/render"
)

const talosVersion = "v1.15.0-rc.0"

// sample is a two-NVMe, two-port machine booted from a USB stick.
func sample() *Report {
	r := New("node-1")
	r.System = System{Arch: "amd64", UUID: "4c4c4544-0042-3510-8051-b4c04f4e3232", Serial: "Default string"}
	r.Firmware = Firmware{Boot: "uefi"}
	r.CPU = CPU{Vendor: "GenuineIntel", Model: "Example CPU", Threads: 8}

	disk := func(id, model, transport, serial string, size uint64, running bool) Disk {
		d := Disk{ID: id, RunningOS: running, DiskSpec: block.DiskSpec{
			DevPath: "/dev/" + id, Model: model, Transport: transport, Serial: serial,
		}}
		d.SetSize(size)

		return d
	}

	r.Disks = []Disk{
		disk("nvme0n1", "EXAMPLE DATA 480G", "nvme", "D1", 480e9, false),
		disk("nvme1n1", "EXAMPLE OS 240G", "nvme", "O1", 240e9, false),
		disk("sda", "USB Stick", "usb", "U1", 32e9, true),
	}
	r.Disks[0].SMART = &SMART{SMARTStatusSpec: block.SMARTStatusSpec{Healthy: true, Temperature: 50, PowerOnHours: 19}}
	r.Disks[1].SMART = &SMART{SMARTStatusSpec: block.SMARTStatusSpec{Healthy: false, CriticalWarning: 2}}

	r.Links = []Link{
		{Name: "enp1s0", Type: "ether", HardwareAddr: "02:00:00:00:00:02", PermanentAddr: "02:00:00:00:00:02", BusPath: "0000:01:00.0", Driver: "r8169", LinkState: true, SpeedMegabits: 10000},
		{Name: "enp2s0", Type: "ether", HardwareAddr: "02:00:00:00:00:01", PermanentAddr: "02:00:00:00:00:01", BusPath: "0000:02:00.0", Driver: "r8169"},
	}
	r.PCI = []PCI{
		{Address: "0000:00:02.0", ClassID: "0x030000", VendorID: "0x8086", ProductID: "0x46d0", Driver: "i915"},
		{Address: "0000:01:00.0", ClassID: "0x020000", VendorID: "0x10ec", ProductID: "0x8127", Driver: "r8169"},
	}

	return r
}

const installDoc = `apiVersion: v1alpha1
kind: UnattendedInstallConfig
installer:
  image: ${TALOS_INSTALLER_IMAGE}
provisioning:
  diskSelector:
    match: %s
  wipe: true
`

const linksDoc = `apiVersion: v1alpha1
kind: LinkAliasConfig
name: lan
selector:
  match: link.bus_path == "0000:02:00.0"
---
apiVersion: v1alpha1
kind: LinkAliasConfig
name: fast
selector:
  match: %s
`

// rendered is node-1's config from a cluster folder with these install and link selectors.
func rendered(t *testing.T, installMatch, linkMatch string, machine *testdocs.M) []byte {
	t.Helper()

	dir := t.TempDir()
	write := func(name, data string) {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write("cluster.yaml", testdocs.Cluster("https://192.0.2.10:6443", talosVersion, "installer: registry.example.com/installer"))
	drop, err := os.ReadFile("../scaffold/files/machineconfig/common/00-drop-generated-hostname.yaml")
	if err != nil {
		t.Fatal(err)
	}

	write("common/00-drop-generated-hostname.yaml", string(drop))
	write("common/install.yaml", strings.Replace(installDoc, "%s", installMatch, 1))
	write("common/links.yaml", strings.Replace(linksDoc, "%s", linkMatch, 1))

	if machine != nil {
		write("machines/node-1.yaml", testdocs.Machines(*machine))
	}

	inv, err := render.LoadInventory(dir)
	if err != nil {
		t.Fatal(err)
	}

	vars, err := inv.Vars()
	if err != nil {
		t.Fatal(err)
	}

	r := &render.Renderer{Dir: dir, TalosVersion: talosVersion, Vars: vars}
	if r.Secrets, err = render.ThrowawaySecrets(talosVersion); err != nil {
		t.Fatal(err)
	}

	m, ok := inv.Machine("node-1")
	if !ok {
		m = render.Machine{Name: "node-1", Role: render.RoleControlPlane}
	}

	res, err := r.Machine(inv.Cluster, m)
	if err != nil {
		t.Fatal(err)
	}

	return res.Config
}

// find is the first finding of a topic whose text contains s.
func find(fs []Finding, topic, s string) (Finding, bool) {
	i := slices.IndexFunc(fs, func(f Finding) bool { return f.Topic == topic && strings.Contains(f.Text, s) })
	if i < 0 {
		return Finding{}, false
	}

	return fs[i], true
}

func mustFind(t *testing.T, fs []Finding, l Level, topic, s string) Finding {
	t.Helper()

	f, ok := find(fs, topic, s)
	if !ok || f.Level != l {
		for _, f := range fs {
			t.Logf("%d %s: %s %v", f.Level, f.Topic, f.Text, f.Detail)
		}

		t.Fatalf("want a level-%d %s finding with %q, got %+v (found %v)", l, topic, s, f, ok)
	}

	return f
}

func TestCheckSelectors(t *testing.T) {
	cfg := rendered(t, `disk.transport == "nvme" && disk.model.startsWith("EXAMPLE OS")`, `link.speed_megabits >= 10000`, nil)

	fs, err := Check(sample(), Target{Config: cfg, Extensions: []string{"siderolabs/intel-ucode"}})
	if err != nil {
		t.Fatal(err)
	}

	f := mustFind(t, fs, OK, "install disk", "wipes and installs on nvme1n1")
	if len(f.Detail) != 1 || !strings.Contains(f.Detail[0], "EXAMPLE OS 240G") {
		t.Errorf("detail: %v", f.Detail)
	}

	mustFind(t, fs, OK, "links", "alias lan is enp2s0")
	mustFind(t, fs, OK, "links", "alias fast is enp1s0")
	mustFind(t, fs, Info, "links", "lan (enp2s0) has no link")
	mustFind(t, fs, OK, "extensions", "siderolabs/intel-ucode")
	mustFind(t, fs, Warn, "extensions", "siderolabs/i915 is not in the schematic")
	mustFind(t, fs, Warn, "extensions", "siderolabs/realtek-firmware is not in the schematic")
	mustFind(t, fs, Error, "health", "nvme1n1 (EXAMPLE OS 240G): SMART says unhealthy")
	mustFind(t, fs, OK, "health", "nvme0n1")
}

func TestCheckAmbiguous(t *testing.T) {
	// Both NVMe drives match, and both links have a MAC under 02:00:00:00:00:ff.
	cfg := rendered(t, `disk.transport == "nvme"`, `glob("02:00:00:00:00:*", mac(link.permanent_addr))`, nil)

	fs, err := Check(sample(), Target{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}

	f := mustFind(t, fs, Error, "install disk", "matches 2 disks")
	if len(f.Detail) != 2 {
		t.Errorf("detail: %v", f.Detail)
	}

	mustFind(t, fs, Error, "links", "alias fast matches 2 links, so Talos skips it")
}

func TestCheckNoMatch(t *testing.T) {
	cfg := rendered(t, `disk.model == "NOT THERE"`, `link.driver == "ixgbe"`, nil)

	fs, err := Check(sample(), Target{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}

	f := mustFind(t, fs, Error, "install disk", "matches no disk")
	if len(f.Detail) != 3 {
		t.Errorf("should list every disk it didn't match: %v", f.Detail)
	}

	mustFind(t, fs, Error, "links", "alias fast matches no link")
}

func TestCheckBootMedium(t *testing.T) {
	cfg := rendered(t, `disk.transport == "usb"`, `link.bus_path == "0000:01:00.0"`, nil)

	fs, err := Check(sample(), Target{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}

	mustFind(t, fs, Warn, "install disk", "sda is the medium this Linux booted from")
}

func TestCheckIdentity(t *testing.T) {
	cfg := rendered(t, `disk.serial == "O1"`, `link.bus_path == "0000:01:00.0"`, nil)

	r := sample()
	fs, err := Check(r, Target{Name: "node-1", UUID: "00000000-0000-0000-0000-00000000aaaa", Config: cfg, EnrolmentSerial: true, Arch: "arm64"})
	if err != nil {
		t.Fatal(err)
	}

	mustFind(t, fs, Error, "identity", "but machines/node-1.yaml says")
	mustFind(t, fs, Info, "identity", "set the Cluster's enrolment.serial: false")
	mustFind(t, fs, Error, "platform", "the machine is amd64, the Cluster is arm64")

	r.System.UUID = "03000200-0400-0500-0006-000700080009"

	fs, err = Check(r, Target{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}

	mustFind(t, fs, Error, "identity", "firmware placeholder")
}

func TestCheckSecureBoot(t *testing.T) {
	cfg := rendered(t, `disk.serial == "O1"`, `link.bus_path == "0000:01:00.0"`, nil)

	r := sample()
	yes := true
	r.Firmware.SetupMode = &yes
	r.TPM = &TPM{Version: "2.0", PCRBanks: []string{"sha256"}, Algorithms: []string{"rsa2048"}}

	fs, err := Check(r, Target{Config: cfg, SecureBoot: true})
	if err != nil {
		t.Fatal(err)
	}

	mustFind(t, fs, OK, "secure boot", "Setup Mode")
	mustFind(t, fs, OK, "tpm", "TPM 2.0")

	r.Firmware.Boot = "bios"
	r.TPM = nil

	fs, err = Check(r, Target{Config: cfg, SecureBoot: true})
	if err != nil {
		t.Fatal(err)
	}

	mustFind(t, fs, Error, "secure boot", "switch the firmware to UEFI")
	mustFind(t, fs, Warn, "tpm", "no TPM found")
}

func TestReportRoundTrip(t *testing.T) {
	r := sample()

	data, err := r.Marshal()
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{"kind: HardwareReport", "model: EXAMPLE OS 240G", `bus_path: "0000:01:00.0"`, "running_os: true", "pretty_size: 240 GB"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("no %q in\n%s", want, data)
		}
	}

	back, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}

	if back.Disks[1].Model != "EXAMPLE OS 240G" || back.Links[0].PermanentAddr != "02:00:00:00:00:02" || back.System.UUID != r.System.UUID {
		t.Errorf("round trip: %+v", back)
	}

	if _, err := Parse([]byte("apiVersion: thyroros.dev/v1alpha1\nkind: Machine\nmetadata:\n  name: x\n")); err == nil {
		t.Error("a Machine is no report")
	}
}

func TestParseCPUInfo(t *testing.T) {
	x86 := `processor	: 0
vendor_id	: GenuineIntel
model name	: Intel(R) Core(TM) i3-N300
physical id	: 0
core id		: 0
microcode	: 0x1a
flags		: fpu lm vmx cx16 lahf_lm popcnt sse4_1 sse4_2 ssse3 avx avx2 bmi1 bmi2 f16c fma abm movbe xsave

processor	: 1
vendor_id	: GenuineIntel
model name	: Intel(R) Core(TM) i3-N300
physical id	: 0
core id		: 1
flags		: fpu lm vmx cx16 lahf_lm popcnt sse4_1 sse4_2 ssse3 avx avx2 bmi1 bmi2 f16c fma abm movbe xsave
`

	c := parseCPUInfo(x86)
	if c.Vendor != "GenuineIntel" || c.Model != "Intel(R) Core(TM) i3-N300" || c.Threads != 2 || c.Cores != 2 || c.Sockets != 1 ||
		c.Level != "x86-64-v3" || c.Virtualisation != "vmx" || c.Microcode != "0x1a" {
		t.Errorf("x86: %+v", c)
	}

	arm := "processor\t: 0\nBogoMIPS\t: 108.00\nCPU implementer\t: 0x41\n\nprocessor\t: 1\nCPU implementer\t: 0x41\n"

	c = parseCPUInfo(arm)
	if c.Vendor != "ARM" || c.Threads != 2 || c.Level != "" {
		t.Errorf("arm: %+v", c)
	}
}

func TestHints(t *testing.T) {
	r := sample()
	r.CPU.Vendor = "AuthenticAMD"
	r.PCI = append(r.PCI, PCI{Address: "0000:03:00.0", ClassID: "0x030200", VendorID: "0x10de"})

	var got []string
	for _, h := range r.Hints() {
		got = append(got, h.Extension)
	}

	want := []string{"siderolabs/amd-ucode", "siderolabs/i915", "siderolabs/realtek-firmware",
		"siderolabs/nvidia-open-gpu-kernel-modules-production", "siderolabs/nvidia-container-toolkit-production"}
	if !slices.Equal(got, want) {
		t.Errorf("hints:\n got %v\nwant %v", got, want)
	}
}
