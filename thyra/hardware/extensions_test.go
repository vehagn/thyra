package hardware

import (
	"slices"
	"testing"
)

func TestHints(t *testing.T) {
	r := &Report{
		CPU:   CPU{Vendor: "AuthenticAMD"},
		Links: []Link{{Name: "enp1s0", Driver: "r8169"}, {Name: "enp2s0", Driver: "igc"}},
		PCI: []PCI{
			{Address: "0000:00:02.0", ClassID: "0x030000", VendorID: "0x8086", ProductID: "0x46d0", Driver: "i915"},
			{Address: "0000:00:1f.3", ClassID: "0x040300", VendorID: "0x8086", ProductID: "0x54c8", Driver: "snd_hda_intel"}, // sound: up to you
			{Address: "0000:01:00.0", ClassID: "0x020000", VendorID: "0x10ec", ProductID: "0x8127", Driver: "r8169"},
			{Address: "0000:03:00.0", ClassID: "0x030200", VendorID: "0x10de"},
		},
	}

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
