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

	if h.HasFactory() {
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

func TestOlder(t *testing.T) {
	for _, tc := range []struct {
		version, other string
		want           bool
	}{
		{"v1.14.7", "v1.14.8", true},
		{"v1.14.8", "v1.14.7", false},
		{"v1.15.0", "v1.15.0", false},
		{"v1.15.0-rc.0", "v1.15.0", true},
		{"v1.15.0-beta.1", "v1.15.0-rc.0", true},
		{"v1.15.0-heimdall.3", "v1.15.0-heimdall.10", true},
		{"v1.15.0-heimdall.3", "v1.15.0", false},
		{"v1.15.0", "v1.15.0-heimdall.3", false},
		{"v1.15.0-heimdall.3", "v1.15.1", true},
	} {
		if got := Older(tc.version, tc.other); got != tc.want {
			t.Errorf("Older(%s, %s) = %v", tc.version, tc.other, got)
		}
	}
}
