package render

import (
	"slices"
	"strings"
	"testing"

	"github.com/vehagn/thyra/thyra/internal/testdocs"
)

const gpuClass = "apiVersion: thyroros.dev/v1alpha1\nkind: Class\nmetadata:\n  name: gpu\nspec:\n  extensions: [siderolabs/zfs, siderolabs/i915]\n"

// The extensions of a class come after the Cluster's in the order they're written in, and before a
// machine's own. So it doesn't matter for the installer whether they're in the class or the Cluster.
func TestClassExtensions(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cluster := func(extensions string) {
		write(t, dir, "cluster.yaml", testdocs.Cluster("https://192.0.2.10:6443", "v1.15.0", "installer: zot.example/talos/installer",
			"schematic:\n  customization:\n    systemExtensions:\n      officialExtensions: ["+extensions+"]"))
	}
	load := func() *Inventory {
		t.Helper()

		inv, err := LoadInventory(dir)
		if err != nil {
			t.Fatal(err)
		}

		return inv
	}

	cluster("siderolabs/zfs, siderolabs/i915")

	want, err := load().Spec.OS.SchematicID()
	if err != nil {
		t.Fatal(err)
	}

	cluster("")
	write(t, dir, "classes/gpu/class.yaml", gpuClass)
	write(t, dir, "classes/gpu/sysctl.yaml", "apiVersion: v1alpha1\nkind: SysctlConfig\nparams:\n  vm.swappiness: \"10\"\n")
	write(t, dir, "classes/plain/class.yaml", "apiVersion: v1alpha1\nkind: SysctlConfig\nparams:\n  vm.swappiness: \"20\"\n")
	write(t, dir, "machines/m.yaml", testdocs.Machines(
		testdocs.M{Name: "a", Role: "controlplane", UUID: "u1", Classes: []string{"gpu", "plain"}},
		testdocs.M{Name: "b", Role: "worker", UUID: "u2", Classes: []string{"gpu"}, Extensions: []string{"siderolabs/lldpd", "siderolabs/i915", "siderolabs/btrfs"}},
	))

	inv := load()
	a, _ := inv.Machine("a")
	b, _ := inv.Machine("b")

	if a.SchematicID != want || !slices.Equal(b.Extensions, []string{"siderolabs/zfs", "siderolabs/i915", "siderolabs/btrfs", "siderolabs/lldpd"}) || len(b.OwnExtensions) != 3 {
		t.Errorf("a has the schematic %s, want %s, and b has %v", a.SchematicID, want, b.Extensions)
	}

	// Nobody would install the Cluster's own.
	s, err := inv.Schematics()
	if err != nil || len(s) != 2 || s[0].ID == s[1].ID || len(s[0].Machines) != 1 || len(s[1].Machines) != 1 {
		t.Errorf("schematics %+v: %v", s, err)
	}

	docs, err := (&Renderer{Dir: dir}).folderDocs("classes/gpu", "classes/plain")
	if err != nil || len(docs) != 2 {
		t.Errorf("the Talos documents are %+v: %v", docs, err)
	}

	// What a class shares with the Cluster only counts once.
	cluster("siderolabs/i915")
	write(t, dir, "machines/m.yaml", testdocs.Machines(testdocs.M{Name: "a", Role: "controlplane", UUID: "u1", Classes: []string{"gpu"}}))

	if a, _ := load().Machine("a"); !slices.Equal(a.Extensions, []string{"siderolabs/zfs"}) {
		t.Errorf("a has %v on top of i915", a.Extensions)
	}
}

// Machines with the same classes install from the same installer, whatever order those are in.
func TestClassOrder(t *testing.T) {
	t.Parallel()

	classes := ClassSpecs{"gpu": {Extensions: []string{"siderolabs/zfs", "siderolabs/i915"}}, "h5": {Extensions: []string{"siderolabs/i915", "siderolabs/btrfs"}}}
	want := []string{"siderolabs/zfs", "siderolabs/i915", "siderolabs/btrfs"}

	for _, order := range [][]string{{"gpu", "h5"}, {"h5", "gpu"}} {
		if got := classes.Extensions(order); !slices.Equal(got, want) {
			t.Errorf("%v have %v, want %v", order, got, want)
		}
	}
}

// The build in the cluster gets the Classes in the same folder as the machines.
func TestClassesForTheBuild(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	write(t, dir, "cluster.yaml", testdocs.Cluster("https://192.0.2.10:6443", "v1.15.0"))
	write(t, dir, "machines/"+BuildClass("gpu"), gpuClass)
	write(t, dir, "machines/a.yaml", testdocs.Machines(testdocs.M{Name: "a", Role: "controlplane", UUID: "u1", Classes: []string{"gpu"}}))

	inv, err := LoadMachines(dir)
	if err != nil {
		t.Fatal(err)
	}

	if a, _ := inv.Machine("a"); !slices.Equal(a.Extensions, []string{"siderolabs/zfs", "siderolabs/i915"}) {
		t.Errorf("a has %v", a.Extensions)
	}
}

func TestBadClasses(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct{ file, doc, want string }{
		"another name": {"classes/big/class.yaml", gpuClass, "metadata.name is gpu, and has to be big"},
		"twice":        {"classes/gpu/class.yaml", strings.Replace(gpuClass, "zfs", "i915", 1), "classes/gpu/class.yaml lists extension siderolabs/i915 twice"},
		"short name":   {"classes/gpu/class.yaml", strings.Replace(gpuClass, "siderolabs/zfs", "zfs", 1), "official one's name"},
		"a typo":       {"classes/gpu/class.yaml", strings.Replace(gpuClass, "extensions", "extension", 1), "extension"},
		"another kind": {"classes/gpu/class.yaml", strings.Replace(gpuClass, "Class", "Machine", 1), "want thyroros.dev/v1alpha1 Class"},
		"another file": {"classes/gpu/gpu.yaml", gpuClass, "belongs in classes/<class>/class.yaml"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			write(t, dir, "cluster.yaml", testdocs.Cluster("https://192.0.2.10:6443", "v1.15.0"))
			write(t, dir, c.file, c.doc)

			_, err := LoadInventory(dir)
			if err == nil {
				_, err = (&Renderer{Dir: dir}).folderDocs("classes/gpu")
			}

			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%v, want %q", err, c.want)
			}
		})
	}
}
