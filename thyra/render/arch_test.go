package render

import (
	"slices"
	"strings"
	"testing"

	"github.com/vehagn/thyra/thyra/internal/testdocs"
)

// A machine has the Cluster's architecture unless it says another one, and the installer that the machines
// share is for both.
func TestArch(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "cluster.yaml", testdocs.Cluster("https://192.0.2.10:6443", "v1.15.0", "installer: zot.example/talos/installer"))
	write(t, dir, "machines/m.yaml", testdocs.Machines(
		testdocs.M{Name: "a", Role: "controlplane", UUID: "u1"},
		testdocs.M{Name: "b", Role: "worker", UUID: "u2", Arch: "arm64"},
		testdocs.M{Name: "c", Role: "worker", UUID: "u3", Arch: "arm64", Extensions: []string{"siderolabs/zfs"}},
	))

	inv, err := LoadInventory(dir)
	if err != nil {
		t.Fatal(err)
	}

	vars, err := inv.Vars()
	if err != nil {
		t.Fatal(err)
	}

	for name, want := range map[string]string{"a": "amd64", "b": "arm64", "c": "arm64"} {
		m, _ := inv.Machine(name)
		if got := MachineVars(vars, m)[VarArch]; m.Arch != want || got != want {
			t.Errorf("%s is %s, and its documents get %s, want %s", name, m.Arch, got, want)
		}
	}

	if vars[VarArch] != "amd64" {
		t.Errorf("the cluster's own is now %s", vars[VarArch])
	}

	s, err := inv.Schematics()
	if err != nil || len(s) != 2 {
		t.Fatalf("schematics %+v: %v", s, err)
	}

	// New machines get the Cluster's schematic, so it's for the Cluster's architecture as well.
	if got := strings.Join(s[0].Arches, ","); got != "amd64,arm64" || !slices.Equal(s[1].Arches, []string{"arm64"}) {
		t.Errorf("the schematics are for %v and %v", s[0].Arches, s[1].Arches)
	}
}
