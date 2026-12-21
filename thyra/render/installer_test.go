package render

import "testing"

func TestInstallerImageVar(t *testing.T) {
	doc := Document{Name: "install.yaml", Data: []byte("image: ${TALOS_INSTALLER_IMAGE}\n")}

	for _, tc := range []struct {
		vars map[string]string
		want string
	}{
		{map[string]string{"TALOS_VERSION": "v1.14.7", "SCHEMATIC_ID": "abc"}, "image: factory.talos.dev/metal-installer/abc:v1.14.7\n"},
		{map[string]string{"TALOS_VERSION": "v1.14.7", "SCHEMATIC_ID": "abc", "TALOS_INSTALLER": "ghcr.io/me/installer"}, "image: ghcr.io/me/installer/abc:v1.14.7\n"},
		{map[string]string{"TALOS_VERSION": "v1.14.7", "TALOS_INSTALLER_IMAGE": "pinned:1"}, "image: pinned:1\n"},
	} {
		out, err := (&Renderer{Vars: tc.vars}).substitute(doc)
		if err != nil || string(out) != tc.want {
			t.Errorf("%v: %q, %v; want %q", tc.vars, out, err, tc.want)
		}
	}
}
