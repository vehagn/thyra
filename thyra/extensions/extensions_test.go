package extensions

import (
	"strings"
	"testing"

	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
)

var catalogue = []string{"siderolabs/i915", "siderolabs/intel-ucode", "siderolabs/lldpd", "siderolabs/realtek-firmware", "siderolabs/xe", "siderolabs/zfs"}

func TestResolve(t *testing.T) {
	got, err := Resolve(catalogue, []string{"i915", "siderolabs/lldpd", "I915"})
	if err != nil || strings.Join(got, ",") != "siderolabs/i915,siderolabs/lldpd" {
		t.Fatalf("%v %v", got, err)
	}

	if _, err := Resolve(catalogue, []string{"intel-ucod"}); err == nil || !strings.Contains(err.Error(), "Did you mean siderolabs/intel-ucode") {
		t.Fatalf("typo: %v", err)
	}

	if _, err := Resolve(catalogue, []string{"realtek"}); err == nil || !strings.Contains(err.Error(), "siderolabs/realtek-firmware") {
		t.Fatalf("part: %v", err)
	}

	if _, err := Resolve(catalogue, []string{"nvidia"}); err == nil || strings.Contains(err.Error(), "did you mean") {
		t.Fatalf("nothing close: %v", err)
	}
}

func TestConfigAndREADME(t *testing.T) {
	if c, ok := ConfigFor("siderolabs/lldpd"); !ok || c.Secret || !strings.Contains(c.Docs, "kind: ExtensionServiceConfig") {
		t.Fatalf("lldpd: %+v", c)
	}

	if _, ok := ConfigFor("siderolabs/i915"); ok {
		t.Fatal("i915 needs nothing")
	}

	if got := README("siderolabs/lldpd", "v1.15.0-rc.0"); got != "https://github.com/siderolabs/extensions/blob/v1.15.0-rc.0/network/lldpd/README.md" {
		t.Fatal(got)
	}

	if got := README("siderolabs/i915", "v1.15.0"); got != "" {
		t.Fatal(got)
	}
}

// Each document that an extension needs is one that Talos knows, with a comment on what it's for.
func TestConfigs(t *testing.T) {
	entries, err := files.ReadDir("files/siderolabs")
	if err != nil || len(entries) == 0 {
		t.Fatal(entries, err)
	}

	for _, e := range entries {
		name := "siderolabs/" + strings.TrimSuffix(e.Name(), ".yaml")

		c, ok := ConfigFor(name)
		if !ok || !strings.HasPrefix(c.Docs, "# ") {
			t.Errorf("%s: %v %q", name, ok, c.Docs)
		}

		if _, err := configloader.NewFromBytes([]byte(c.Docs)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	for name, secret := range map[string]bool{"lldpd": false, "zfs": false, "nut-client": true, "tailscale": true, "cloudflared": true} {
		if c, _ := ConfigFor("siderolabs/" + name); c.Secret != secret {
			t.Errorf("%s needs a secret: %v", name, c.Secret)
		}
	}
}
