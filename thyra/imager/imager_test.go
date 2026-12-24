package imager

import (
	"context"
	"os"
	"slices"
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

// The same build in a container of its own, and in the imager's own container.
func TestCommand(t *testing.T) {
	t.Setenv("VERSION", "v1.15.0")

	b := Build{Engine: "docker", TalosVersion: "v1.15.0", Arch: "amd64", Kind: SecureBootInstaller, Args: []string{"--extra-kernel-arg", "quiet"}}

	for _, x := range []struct {
		binary, keys string
		want         []string
	}{
		{"", "/k", []string{"docker", "run", "--rm", "--privileged", "-v", "/o:/out", "-v", "/k:/secureboot:ro", b.Image(),
			SecureBootInstaller, "--arch", "amd64", "--extra-kernel-arg", "quiet"}},
		{"", "", []string{"docker", "run", "--rm", "--privileged", "-v", "/o:/out", b.Image(),
			SecureBootInstaller, "--arch", "amd64", "--extra-kernel-arg", "quiet"}},
		{"/bin/imager", "/secureboot", []string{"/bin/imager", SecureBootInstaller, "--arch", "amd64", "--extra-kernel-arg", "quiet", "--output", "/o"}},
	} {
		b.Binary = x.binary

		if got, err := b.command("/o", x.keys); err != nil || !slices.Equal(got, x.want) {
			t.Errorf("%v, %v, want %v", got, err, x.want)
		}
	}

	// The imager of another version would build that one, whatever we call it.
	b.TalosVersion = "v1.15.1"
	if _, err := b.command("/o", "/secureboot"); err == nil || !strings.Contains(err.Error(), "v1.15.1") {
		t.Errorf("built with the imager of another version: %v", err)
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
