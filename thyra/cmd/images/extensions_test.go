package images

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/internal/clusterdir"
	"github.com/vehagn/thyra/thyra/internal/testdocs"
	"github.com/vehagn/thyra/thyra/internal/testkit"
	"github.com/vehagn/thyra/thyra/internal/yamldoc"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/scaffold"
)

// Extensions for every machine land in cluster.yaml, a machine's own in its Machine with
// what they need in its spec.patches; each set has its own installer, and removing
// undoes it.
func TestChangeExtensions(t *testing.T) {
	root := t.TempDir()

	v := scaffold.Values{Name: "home", TalosVersion: "v1.15.0", KubernetesVersion: "v1.35.2", Arch: "amd64",
		EnrolmentURL: "https://192.0.2.5:8443", TalosPath: "machineconfig", Installer: "zot.example:5443/talos/installer"}
	if _, err := scaffold.Write(root, v); err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(root, "machineconfig")
	for i, n := range []string{"hilbert", "germain"} {
		data, err := yamldoc.Marshal(v1alpha1.NewMachine(n, v1alpha1.MachineSpec{
			Role: v1alpha1.RoleControlPlane, UUID: "00000000-0000-0000-0000-00000000000" + string(rune('1'+i)), Address: "192.168.1.1" + string(rune('0'+i)),
		}))
		if err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(dir, render.MachinesFolder, n+".yaml"), append([]byte("# "+n+"\n"), data...), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if err := clusterdir.SetEndpoint(filepath.Join(filepath.Dir(dir), render.ClusterFile), "https://192.168.1.10:6443"); err != nil {
		t.Fatal(err)
	}

	extensionCatalogue = func(context.Context, string) ([]string, error) {
		return []string{"siderolabs/i915", "siderolabs/intel-ucode", "siderolabs/lldpd", "siderolabs/zfs"}, nil
	}
	t.Cleanup(func() { extensionCatalogue = nil })

	w := testkit.NewWorkspace(t, root, "main")
	ctx := context.Background()
	o := &extensionsOptions{noBuild: true}

	before, err := render.LoadInventory(dir)
	if err != nil {
		t.Fatal(err)
	}

	// germain alone gets zfs, and its module config with it.
	if err := changeExtensions(ctx, w, []string{"zfs"}, nil, &extensionsOptions{machine: "germain", noBuild: true}); err != nil {
		t.Fatal(err)
	}

	// Every machine gets i915 and lldpd, and lldpd's config in common/.
	if err := changeExtensions(ctx, w, []string{"i915", "siderolabs/lldpd"}, nil, o); err != nil {
		t.Fatal(err)
	}

	inv, err := render.LoadInventory(dir)
	if err != nil {
		t.Fatal(err)
	}

	if got := inv.Spec.OS.Schematic.Customization.SystemExtensions.OfficialExtensions; !slices.Equal(got, []string{"siderolabs/i915", "siderolabs/lldpd"}) {
		t.Errorf("cluster's: %v", got)
	}

	g, _ := inv.Machine("germain")
	h, _ := inv.Machine("hilbert")

	if !slices.Equal(g.Extensions, []string{"siderolabs/zfs"}) || len(h.Extensions) != 0 || g.SchematicID == h.SchematicID {
		t.Fatalf("germain %v %s, hilbert %v %s", g.Extensions, g.SchematicID, h.Extensions, h.SchematicID)
	}

	if got := reinstalled(before, inv); !slices.Equal(got, []string{"germain", "hilbert"}) {
		t.Errorf("reinstalled %v", got)
	}

	gm, _ := os.ReadFile(filepath.Join(dir, render.MachinesFolder, "germain.yaml"))
	if !strings.HasPrefix(string(gm), "# germain\n") || !strings.Contains(string(gm), "kind: KernelModuleConfig") {
		t.Errorf("germain.yaml:\n%s", gm)
	}

	if _, err := os.Stat(filepath.Join(dir, "common", "lldpd.yaml")); err != nil {
		t.Error(err)
	}

	targets, err := InstallerTargets(inv)
	if err != nil || len(targets) != 2 || targets[1].ref != "zot.example:5443/talos/installer/"+g.SchematicID+":v1.15.0" ||
		!slices.Equal(targets[1].machines, []string{"germain"}) {
		t.Fatalf("targets %+v: %v", targets, err)
	}

	// Both render, germain with its own installer and its module.
	vars, err := inv.Vars()
	if err != nil {
		t.Fatal(err)
	}

	bundle, err := render.ThrowawaySecrets(inv.Spec.OS.Version)
	if err != nil {
		t.Fatal(err)
	}

	r := &render.Renderer{Dir: dir, TalosVersion: inv.Spec.OS.Version, Secrets: bundle, Vars: vars}

	res, err := r.Machine(inv.Cluster, g)
	if err != nil {
		t.Fatal(err)
	}

	if cfg := string(res.Config); !strings.Contains(cfg, targets[1].ref) || !strings.Contains(cfg, "name: zfs") {
		t.Errorf("germain's config lacks its installer or zfs:\n%s", cfg)
	}

	// zfs for every machine: germain's own list goes.
	if err := changeExtensions(ctx, w, []string{"zfs"}, nil, o); err != nil {
		t.Fatal(err)
	}

	if inv, err = render.LoadInventory(dir); err != nil {
		t.Fatal(err)
	}

	if g, _ := inv.Machine("germain"); len(g.Extensions) != 0 {
		t.Errorf("germain keeps %v", g.Extensions)
	}

	// Removing: by its short name; one every machine has needs no --machine.
	if err := changeExtensions(ctx, w, nil, []string{"zfs"}, &extensionsOptions{machine: "hilbert", noBuild: true}); err == nil ||
		!strings.Contains(err.Error(), "leave out --machine") {
		t.Errorf("remove zfs from hilbert alone: %v", err)
	}

	if err := changeExtensions(ctx, w, nil, []string{"zfs", "i915", "lldpd"}, o); err != nil {
		t.Fatal(err)
	}

	cluster, _ := os.ReadFile(filepath.Join(filepath.Dir(dir), render.ClusterFile))
	if strings.Contains(string(cluster), "officialExtensions") || !strings.Contains(string(cluster), "# The Kubernetes API endpoint") {
		t.Errorf("cluster.yaml:\n%s", cluster)
	}

	if _, err := render.LoadInventory(dir); err != nil {
		t.Fatal(err)
	}

	// A typo says what was meant.
	if err := changeExtensions(ctx, w, []string{"intel-ucod"}, nil, o); err == nil || !strings.Contains(err.Error(), "siderolabs/intel-ucode") {
		t.Errorf("typo: %v", err)
	}
}

// Extensions go where an older cluster.yaml has them.
func TestAddExtensionsToOldCluster(t *testing.T) {
	root := t.TempDir()
	w := testkit.NewWorkspace(t, root, "main")
	file := clusterdir.ClusterFilePath(w)

	doc := strings.Replace(testdocs.Cluster("https://192.0.2.10:6443", "v1.15.0"), "\n  os:\n", "\n  talos:\n", 1)
	if err := os.WriteFile(file, []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(w.ClusterDir(), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := AddClusterExtensions(w, []string{"siderolabs/i915"}); err != nil {
		t.Fatal(err)
	}

	inv, err := render.LoadInventory(w.ClusterDir())
	if err != nil {
		t.Fatal(err)
	}

	if got := inv.Spec.OS.Schematic.Customization.SystemExtensions.OfficialExtensions; !slices.Equal(got, []string{"siderolabs/i915"}) {
		t.Errorf("extensions %v", got)
	}
}

// A class has its extensions in its Class, and their documents beside it. Its machines install from the same
// installer as if every machine had them.
func TestChangeClassExtensions(t *testing.T) {
	root := t.TempDir()

	if _, err := scaffold.Write(root, scaffold.Values{Name: "home", TalosVersion: "v1.15.0", KubernetesVersion: "v1.35.2", Arch: "amd64",
		EnrolmentURL: "https://192.0.2.5:8443", TalosPath: "machineconfig", Installer: "zot.example:5443/talos/installer"}); err != nil {
		t.Fatal(err)
	}

	extensionCatalogue = func(context.Context, string) ([]string, error) {
		return []string{"siderolabs/i915", "siderolabs/lldpd", "siderolabs/realtek-firmware"}, nil
	}
	t.Cleanup(func() { extensionCatalogue = nil })

	w := testkit.NewWorkspace(t, root, "main")
	change := func(add, remove string) error {
		return changeExtensions(t.Context(), w, strings.Fields(add), strings.Fields(remove), &extensionsOptions{class: "nas", noBuild: true})
	}

	if err := change("i915", ""); err == nil || !strings.Contains(err.Error(), "Make the folder machineconfig/classes/nas/ for it first") {
		t.Errorf("without the class: %v", err)
	}

	if err := os.MkdirAll(w.ClusterDir(render.ClassesFolder, "nas"), 0o755); err != nil {
		t.Fatal(err)
	}

	class := func() string {
		data, err := os.ReadFile(classFile(w, "nas"))
		if err != nil {
			t.Fatal(err)
		}

		_, spec, _ := strings.Cut(string(data), "  name: nas\n\n")

		return spec
	}

	for _, c := range []struct{ add, remove, want string }{
		{"realtek-firmware i915", "", "spec:\n  extensions:\n    - siderolabs/realtek-firmware\n    - siderolabs/i915\n"},
		{"", "i915 realtek-firmware", "spec: {}\n"},
		{"lldpd i915", "", "spec:\n  extensions:\n    - siderolabs/lldpd\n    - siderolabs/i915\n"},
	} {
		if err := change(c.add, c.remove); err != nil {
			t.Fatal(err)
		}

		if got := class(); got != c.want {
			t.Errorf("after +%s -%s:\n%s", c.add, c.remove, got)
		}
	}

	if _, err := os.Stat(w.ClusterDir(render.ClassesFolder, "nas", "lldpd.yaml")); err != nil {
		t.Error(err)
	}

	if err := changeExtensions(t.Context(), w, nil, []string{"i915"}, &extensionsOptions{noBuild: true}); err == nil || !strings.Contains(err.Error(), "use --class nas") {
		t.Errorf("removing it from every machine: %v", err)
	}

	// The ISO has the same.
	inv, err := render.LoadInventory(w.ClusterDir())
	if err != nil {
		t.Fatal(err)
	}

	if got := ISOSpec(inv, "node-1", "amd64", []string{"nas"}).OS.Schematic.Customization.SystemExtensions.OfficialExtensions; !slices.Equal(got, []string{"siderolabs/lldpd", "siderolabs/i915"}) {
		t.Errorf("its ISO has %v", got)
	}
}
