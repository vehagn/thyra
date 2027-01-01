package render

import "testing"

func TestInstallerImageVar(t *testing.T) {
	doc := Document{Name: "install.yaml", Data: []byte("image: ${OS_INSTALLER_IMAGE}\n")}

	for _, tc := range []struct {
		vars map[string]string
		want string
	}{
		{map[string]string{"OS_VERSION": "v1.14.7", "SCHEMATIC_ID": "abc"}, "image: factory.talos.dev/metal-installer/abc:v1.14.7\n"},
		{map[string]string{"OS_VERSION": "v1.14.7", "SCHEMATIC_ID": "abc", "OS_INSTALLER": "ghcr.io/me/installer"}, "image: ghcr.io/me/installer/abc:v1.14.7\n"},
		{map[string]string{"OS_VERSION": "v1.14.7", "OS_INSTALLER_IMAGE": "pinned:1"}, "image: pinned:1\n"},
	} {
		out, err := (&Renderer{Vars: tc.vars}).substitute(doc)
		if err != nil || string(out) != tc.want {
			t.Errorf("%v: %q, %v; want %q", tc.vars, out, err, tc.want)
		}
	}
}

// The built-in variables started with TALOS_ until Thyra 0.4, and documents with those names work as before.
func TestOldNamesOfVariables(t *testing.T) {
	vars := map[string]string{VarVersion: "v1.15.0", VarSchematicID: "abc", VarInstaller: "zot.example/talos", VarArch: "arm64"}
	vars[VarInstallerImage] = InstallerImage(vars)

	render := func(vars map[string]string, doc string) string {
		t.Helper()

		out, err := (&Renderer{Vars: vars}).substitute(Document{Name: "a.yaml", Data: []byte(doc)})
		if err != nil {
			t.Fatal(err)
		}

		return string(out)
	}

	const old, now = "${TALOS_VERSION} ${TALOS_INSTALLER} ${TALOS_INSTALLER_IMAGE} ${TALOS_ARCH}", "${OS_VERSION} ${OS_INSTALLER} ${OS_INSTALLER_IMAGE} ${OS_ARCH}"

	want := "v1.15.0 zot.example/talos zot.example/talos/abc:v1.15.0 arm64"
	if a, b := render(vars, old), render(vars, now); a != want || b != want {
		t.Errorf("old names %q, new names %q, want %q", a, b, want)
	}

	// A machine with extensions of its own gets its own image by either name.
	own := MachineVars(vars, Machine{Name: "node-1", SchematicID: "def", Extensions: []string{"siderolabs/i915"}})
	if got := render(own, "${TALOS_INSTALLER_IMAGE} ${OS_INSTALLER_IMAGE}"); got != "zot.example/talos/def:v1.15.0 zot.example/talos/def:v1.15.0" {
		t.Errorf("a machine's own image: %q", got)
	}
}
