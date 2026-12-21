package render

import (
	"strings"
	"testing"

	"github.com/vehagn/thyra/thyra/internal/testdocs"
)

// A machine's own extensions give it its own schematic and installer; the rest share
// the Cluster's.
func TestMachineExtensions(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "cluster.yaml", testdocs.Cluster("https://192.0.2.10:6443", "v1.15.0", "installer: zot.example/talos/installer"))
	write(t, dir, "machines/m.yaml", testdocs.Machines(
		testdocs.M{Name: "a", Role: "controlplane", UUID: "u1"},
		testdocs.M{Name: "b", Role: "worker", UUID: "u2", Extensions: []string{"siderolabs/zfs"}},
		testdocs.M{Name: "c", Role: "worker", UUID: "u3", Extensions: []string{"siderolabs/zfs"}},
	))

	inv, err := LoadInventory(dir)
	if err != nil {
		t.Fatal(err)
	}

	vars, err := inv.Vars()
	if err != nil {
		t.Fatal(err)
	}

	a, _ := inv.Machine("a")
	b, _ := inv.Machine("b")

	if a.SchematicID != vars[VarSchematicID] || b.SchematicID == a.SchematicID {
		t.Fatalf("schematics a %s b %s cluster %s", a.SchematicID, b.SchematicID, vars[VarSchematicID])
	}

	if got := MachineVars(vars, b)[VarInstallerImage]; got != "zot.example/talos/installer/"+b.SchematicID+":v1.15.0" {
		t.Errorf("b's installer %s", got)
	}

	if got := MachineVars(vars, a)[VarInstallerImage]; got != vars[VarInstallerImage] {
		t.Errorf("a's installer %s", got)
	}

	s, err := inv.Schematics()
	if err != nil || len(s) != 2 || strings.Join(s[0].Machines, ",") != "a" || strings.Join(s[1].Machines, ",") != "b,c" {
		t.Fatalf("schematics %+v: %v", s, err)
	}

	for bad, want := range map[string]string{
		"zfs":                            "official one's name",
		"siderolabs/zfs, siderolabs/zfs": "twice",
		"siderolabs/util-linux-tools":    "every machine has already",
	} {
		write(t, dir, "cluster.yaml", testdocs.Cluster("https://192.0.2.10:6443", "v1.15.0",
			"schematic:\n      customization:\n        systemExtensions:\n          officialExtensions: [siderolabs/util-linux-tools]"))
		write(t, dir, "machines/m.yaml", testdocs.Machines(testdocs.M{Name: "b", Role: "worker", UUID: "u2", Extensions: strings.Split(bad, ", ")}))

		if _, err := LoadInventory(dir); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", bad, err)
		}
	}
}
