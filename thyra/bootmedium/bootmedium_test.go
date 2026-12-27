package bootmedium

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vehagn/thyra/thyra/bootmedium/protocol"
)

// The kernel has to find the chooser and its config, which nobody else may read.
func TestInitramfs(t *testing.T) {
	if _, err := Initramfs("riscv64", &protocol.Config{}); err == nil {
		t.Error("there's no chooser for riscv64")
	}

	for _, arch := range []string{"amd64", "arm64"} {
		if Ready(arch) != nil {
			t.Skip("run go generate ./bootmedium first")
		}

		archive, err := Initramfs(arch, &protocol.Config{URL: "https://thyra.example.com:8443", Token: "secret"})
		if err != nil {
			t.Fatal(err)
		}

		if len(archive)%4 != 0 {
			t.Errorf("%d bytes: another archive can't follow", len(archive))
		}

		if _, err := exec.LookPath("cpio"); err != nil {
			t.Skip("there's no cpio to read it with")
		}

		run := func(args ...string) string {
			t.Helper()

			cmd := exec.CommandContext(t.Context(), "cpio", args...)
			cmd.Stdin = strings.NewReader(string(archive))

			out, err := cmd.Output()
			if err != nil {
				t.Fatal(err)
			}

			return string(out)
		}

		var got []string

		for line := range strings.Lines(run("-tv", "--quiet")) {
			f := strings.Fields(line)
			got = append(got, f[0]+" "+filepath.ToSlash(f[len(f)-1]))
		}

		if s, want := strings.Join(got, ", "), "drwxr-xr-x thyra, -rwxr-xr-x thyra/init, -rw------- thyra/boot.json"; s != want {
			t.Errorf("it has %s, want %s", s, want)
		}

		if s := run("-i", "--quiet", "--to-stdout", "thyra/boot.json"); !strings.Contains(s, `"secret"`) || !strings.Contains(s, "https://thyra.example.com:8443") {
			t.Errorf("boot.json is %s", s)
		}
	}
}
