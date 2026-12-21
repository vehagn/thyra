package extensions

import (
	"strings"
	"testing"
)

var catalogue = []string{"siderolabs/i915", "siderolabs/intel-ucode", "siderolabs/lldpd", "siderolabs/realtek-firmware", "siderolabs/xe", "siderolabs/zfs"}

func TestResolve(t *testing.T) {
	got, err := Resolve(catalogue, []string{"i915", "siderolabs/lldpd", "I915"})
	if err != nil || strings.Join(got, ",") != "siderolabs/i915,siderolabs/lldpd" {
		t.Fatalf("%v %v", got, err)
	}

	if _, err := Resolve(catalogue, []string{"intel-ucod"}); err == nil || !strings.Contains(err.Error(), "did you mean siderolabs/intel-ucode") {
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
