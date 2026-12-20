package distro

import "testing"

func TestGet(t *testing.T) {
	d, err := Get("")
	if err != nil || d.Name != Talos || !d.HasFactory() {
		t.Fatalf("Get(\"\") = %+v, %v: want Talos with a Factory", d, err)
	}

	h, err := Get(HeimdallOS)
	if err != nil {
		t.Fatal(err)
	}

	if h.HasFactory() || h.FactoryURL() != "" {
		t.Errorf("HeimdallOS has no Image Factory, got %q", h.Factory)
	}

	if got, want := h.Imager("v1.15.0-heimdall.3"), "ghcr.io/heimdallos/imager:v1.15.0-heimdall.3"; got != want {
		t.Errorf("Imager = %s, want %s", got, want)
	}

	if got, want := d.InstallerBase("v1.15.0"), "ghcr.io/siderolabs/installer-base:v1.15.0"; got != want {
		t.Errorf("InstallerBase = %s, want %s", got, want)
	}

	if _, err := Get("flatcar"); err == nil {
		t.Error("Get(flatcar): want an error")
	}
}
