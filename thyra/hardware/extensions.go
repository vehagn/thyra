package hardware

import (
	"slices"
	"strings"
)

// Hint is a Talos system extension this hardware probably wants, and why.
type Hint struct {
	Extension string `yaml:"extension" json:"extension"`
	Why       string `yaml:"why" json:"why"`
}

// driverExtensions are official extensions that carry a driver, or the firmware a driver
// loads, which Talos's own kernel and initramfs don't. Keyed by the kernel driver a
// general-purpose Linux bound to the device. Hints only: check the extension's own notes.
var driverExtensions = map[string][]string{
	"i915":          {"siderolabs/i915"},
	"xe":            {"siderolabs/xe"},
	"amdgpu":        {"siderolabs/amdgpu"},
	"nvidia":        {"siderolabs/nvidia-open-gpu-kernel-modules-production", "siderolabs/nvidia-container-toolkit-production"},
	"nouveau":       {"siderolabs/nvidia-open-gpu-kernel-modules-production", "siderolabs/nvidia-container-toolkit-production"},
	"r8169":         {"siderolabs/realtek-firmware"},
	"r8125":         {"siderolabs/realtek-firmware"},
	"r8126":         {"siderolabs/realtek-firmware"},
	"rtw88_pci":     {"siderolabs/realtek-firmware"},
	"rtw89_pci":     {"siderolabs/realtek-firmware"},
	"bnx2":          {"siderolabs/bnx2-bnx2x"},
	"bnx2x":         {"siderolabs/bnx2-bnx2x"},
	"ice":           {"siderolabs/intel-ice-firmware"},
	"qla2xxx":       {"siderolabs/qlogic-firmware"},
	"qede":          {"siderolabs/qlogic-firmware"},
	"qed":           {"siderolabs/qlogic-firmware"},
	"cxgb4":         {"siderolabs/chelsio-firmware", "siderolabs/chelsio-drivers"},
	"ena":           {"siderolabs/amazon-ena"},
	"thunderbolt":   {"siderolabs/thunderbolt"},
	"apex":          {"siderolabs/gasket-driver"},
	"hailo_pci":     {"siderolabs/hailort"},
	"mei_me":        {"siderolabs/mei"},
	"intel_vpu":     {"siderolabs/intel-npu"},
	"amdxdna":       {"siderolabs/amd-npu"},
	"snd_hda_intel": {"siderolabs/intel-hd-audio"},
}

// vendorExtensions catch devices a live Linux has no driver bound to.
var vendorExtensions = map[string]struct {
	class string // the class ID's prefix, empty for any
	ext   []string
	what  string
}{
	"0x10de": {"0x03", driverExtensions["nvidia"], "an NVIDIA GPU"},
	// Talos's own kernel binds no driver to an Intel GPU: i915 comes as an extension.
	"0x8086": {"0x03", driverExtensions["i915"], "an Intel GPU"},
	"0x1ac1": {"", driverExtensions["apex"], "a Google Coral TPU"},
	"0x1e60": {"", driverExtensions["hailo_pci"], "a Hailo accelerator"},
}

// Hints are the official extensions this hardware probably wants: CPU microcode, and the
// drivers and firmware of its devices. Optional ones (sound, the Management Engine) are
// left out: add them when something on the machine uses them.
func (r *Report) Hints() []Hint {
	var hints []Hint

	add := func(ext, why string) {
		if !slices.ContainsFunc(hints, func(h Hint) bool { return h.Extension == ext }) {
			hints = append(hints, Hint{Extension: ext, Why: why})
		}
	}

	switch r.CPU.Vendor {
	case "GenuineIntel":
		add("siderolabs/intel-ucode", "an Intel CPU: microcode updates")
	case "AuthenticAMD":
		add("siderolabs/amd-ucode", "an AMD CPU: microcode updates")
	}

	for _, p := range r.PCI {
		if p.Driver == "mei_me" || p.Driver == "snd_hda_intel" {
			continue // optional: only for those who use them
		}

		what := strings.TrimSpace(p.Vendor + " " + p.Product)
		if what == "" {
			what = p.VendorID + ":" + p.ProductID
		}

		if exts, ok := driverExtensions[p.Driver]; ok {
			for _, e := range exts {
				add(e, p.Address+" "+what+" (driver "+p.Driver+")")
			}

			continue
		}

		if v, ok := vendorExtensions[p.VendorID]; ok && p.Driver == "" && strings.HasPrefix(p.ClassID, v.class) {
			for _, e := range v.ext {
				add(e, p.Address+" "+what+": "+v.what)
			}
		}
	}

	// A NIC's driver shows on its link too, also where the PCI list lacks it.
	for _, l := range r.Links {
		for _, e := range driverExtensions[l.Driver] {
			add(e, l.Name+" "+strings.TrimSpace(l.Vendor+" "+l.Product)+" (driver "+l.Driver+")")
		}
	}

	return hints
}
