package imager

import (
	"context"
	"os"
	"strings"
	"testing"
)

func TestInsecure(t *testing.T) {
	for ref, want := range map[string]bool{
		"ghcr.io/example/installer":     false,
		"10.0.0.1:5000/talos/installer": true,
		"registry.lan:5000/installer":   true,
		"localhost/installer":           false,
	} {
		if got := Insecure(ref); got != want {
			t.Errorf("Insecure(%q) = %v, want %v", ref, got, want)
		}
	}
}

func TestFile(t *testing.T) {
	for kind, want := range map[string]string{
		ISO: "metal-arm64.iso", SecureBootISO: "metal-arm64-secureboot.iso",
		Installer: "installer-arm64.tar", SecureBootInstaller: "installer-arm64-secureboot.tar",
	} {
		b := Build{Kind: kind, Arch: "arm64"}
		if got := b.File(); got != want {
			t.Errorf("%s: %s, want %s", kind, got, want)
		}
	}
}

// TestExtensionImages asks ghcr.io: set THYRA_TEST_NETWORK=1 to run it.
func TestExtensionImages(t *testing.T) {
	if os.Getenv("THYRA_TEST_NETWORK") == "" {
		t.Skip("set THYRA_TEST_NETWORK=1 to look in the real catalog")
	}

	refs, err := ExtensionImages(context.Background(), "v1.14.7", []string{"siderolabs/util-linux-tools"})
	if err != nil {
		t.Fatal(err)
	}

	if len(refs) != 1 || !strings.HasPrefix(refs[0], "ghcr.io/siderolabs/util-linux-tools:") || !strings.Contains(refs[0], "@sha256:") {
		t.Fatalf("refs = %v", refs)
	}

	if _, err := ExtensionImages(context.Background(), "v1.14.7", []string{"siderolabs/nope"}); err == nil {
		t.Fatal("an unknown extension was found")
	}
}
