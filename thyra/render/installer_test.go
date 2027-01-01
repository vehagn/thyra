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

// A machine with extensions of its own gets its own image.
func TestMachineInstallerImage(t *testing.T) {
	vars := map[string]string{VarVersion: "v1.15.0", VarSchematicID: "abc", VarInstaller: "zot.example/talos", VarArch: "amd64"}
	vars[VarInstallerImage] = InstallerImage(vars)

	for want, m := range map[string]Machine{
		"zot.example/talos/abc:v1.15.0": {Name: "node-1"},
		"zot.example/talos/def:v1.15.0": {Name: "node-1", SchematicID: "def", Extensions: []string{"siderolabs/i915"}},
	} {
		if got := MachineVars(vars, m)[VarInstallerImage]; got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
