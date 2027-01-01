package render

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"

	"github.com/vehagn/thyra/thyra/internal/testdocs"
)

const talosVersion = "v1.14.7"

// repoTalos is the scaffold thyra bootstrap writes, so the tests also check its documents.
const repoTalos = "../scaffold/files/machineconfig"

func newRenderer(t *testing.T, dir string) *Renderer {
	t.Helper()

	contract, err := config.ParseContractFromVersion(talosVersion)
	if err != nil {
		t.Fatal(err)
	}

	sb, err := secrets.NewBundle(secrets.NewFixedClock(time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)), contract, secrets.WithECDSAServiceAccountKey())
	if err != nil {
		t.Fatal(err)
	}

	return &Renderer{
		Dir:          dir,
		TalosVersion: talosVersion,
		Secrets:      sb,
		Vars: map[string]string{
			"OS_VERSION":   talosVersion,
			"SCHEMATIC_ID": strings.Repeat("a", 64),
		},
	}
}

func load(t *testing.T, data []byte) config.Provider {
	t.Helper()

	cfg, err := configloader.NewFromBytes(data)
	if err != nil {
		t.Fatal(err)
	}

	return cfg
}

func TestMachine(t *testing.T) {
	dir := t.TempDir()
	copyDir(t, filepath.Join(repoTalos, "common"), filepath.Join(dir, "common"))
	write(t, dir, "cluster.yaml", testdocs.Cluster("https://192.0.2.10:6443", talosVersion))
	write(t, dir, "machines/node-1.yaml", testdocs.Machines(testdocs.M{Name: "node-1", Role: "controlplane", UUID: "03000200-0400-0500-0006-000700080009",
		Patches: "# its own install disk\n- apiVersion: v1alpha1\n  kind: UnattendedInstallConfig\n  installer:\n    image: factory.talos.dev/metal-installer/${SCHEMATIC_ID}:${OS_VERSION}\n  provisioning:\n    diskSelector:\n      match: disk.model.contains(\"DC2000B\")\n" +
			"- apiVersion: v1alpha1\n  kind: TimeSyncConfig\n  ntp:\n    servers: [time.example.com]\n"}))

	inv, err := LoadInventory(dir)
	if err != nil {
		t.Fatal(err)
	}

	m, _ := inv.Machine("node-1")

	res, err := newRenderer(t, dir).Machine(inv.Cluster, m)
	if err != nil {
		t.Fatal(err)
	}

	cfg := load(t, res.Config)

	if name := cfg.K8sClusterConfig().ClusterName(); name != "test" {
		t.Errorf("cluster name: %q", name)
	}

	if cfg.NetworkHostnameConfig() == nil || cfg.NetworkHostnameConfig().Hostname() != "node-1" {
		t.Error("hostname should be the machine's name")
	}

	if !strings.Contains(string(res.Config), "metal-installer/"+strings.Repeat("a", 64)+":"+talosVersion) {
		t.Error("variables were not filled in from spec.patches")
	}

	if !strings.Contains(string(res.Config), "DC2000B") || !strings.Contains(string(res.Config), "time.example.com") {
		t.Error("spec.patches were not applied")
	}
}

// TestClasses: a class's documents go after the role's and before the Machine's own, in
// the order the Machine lists its classes.
func TestClasses(t *testing.T) {
	dir := t.TempDir()
	copyDir(t, filepath.Join(repoTalos, "common"), filepath.Join(dir, "common"))
	write(t, dir, "cluster.yaml", testdocs.Cluster("https://192.0.2.10:6443", talosVersion))
	write(t, dir, "worker/time.yaml", "apiVersion: v1alpha1\nkind: TimeSyncConfig\nntp:\n  servers: [role.example.com]\n")
	write(t, dir, "classes/gpu/time.yaml", "apiVersion: v1alpha1\nkind: TimeSyncConfig\nntp:\n  servers: [gpu.example.com]\n")
	write(t, dir, "classes/rack-2/time.yaml", "apiVersion: v1alpha1\nkind: TimeSyncConfig\nntp:\n  servers: [rack.example.com]\n")
	write(t, dir, "classes/rack-2/sysctl.yaml", "machine:\n  sysctls:\n    vm.nr_hugepages: \"64\"\n")
	write(t, dir, "machines/m.yaml", testdocs.Machines(
		testdocs.M{Name: "plain", Role: "worker", UUID: "u1"},
		testdocs.M{Name: "both", Role: "worker", UUID: "u2", Classes: []string{"rack-2", "gpu"}},
		testdocs.M{Name: "own", Role: "worker", UUID: "u3", Classes: []string{"gpu"},
			Patches: "- apiVersion: v1alpha1\n  kind: TimeSyncConfig\n  ntp:\n    servers: [own.example.com]\n"},
	))

	inv, err := LoadInventory(dir)
	if err != nil {
		t.Fatal(err)
	}

	// Talos merges lists by appending, so the servers show the order of the documents.
	for name, want := range map[string]string{
		"plain": "role",
		"both":  "role rack gpu",
		"own":   "role gpu own",
	} {
		m, _ := inv.Machine(name)

		res, err := newRenderer(t, dir).Machine(inv.Cluster, m)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		cfg := load(t, res.Config)
		var got []string

		for _, s := range cfg.NetworkTimeSyncConfig().Servers() {
			if before, ok := strings.CutSuffix(s, ".example.com"); ok {
				got = append(got, before)
			}
		}

		if strings.Join(got, " ") != want {
			t.Errorf("%s: time servers in the order %v, want %s", name, got, want)
		}

		if hugepages := cfg.Machine().Sysctls()["vm.nr_hugepages"]; (name == "both") != (hugepages == "64") {
			t.Errorf("%s: vm.nr_hugepages %q", name, hugepages)
		}
	}
}

func TestMissingVariable(t *testing.T) {
	dir := t.TempDir()
	m := Machine{Name: "node-1", Role: RoleWorker, UUID: "u1",
		Patches: []Document{{Name: "patch", Data: []byte("apiVersion: v1alpha1\nkind: TimeSyncConfig\nntp:\n  servers: [${NOT_SET}]\n")}}}

	_, err := newRenderer(t, dir).Machine(Cluster{Name: "test", Endpoint: "https://x:6443"}, m)
	if err == nil || !strings.Contains(err.Error(), "NOT_SET") {
		t.Fatalf("want an error naming NOT_SET, got %v", err)
	}
}

func TestInventoryRejects(t *testing.T) {
	a := testdocs.M{Name: "a", Role: "worker", UUID: "u1"}
	cluster := testdocs.Cluster("https://x:6443", talosVersion)

	for name, files := range map[string]map[string]string{
		"bad role":       {"machines/m.yaml": testdocs.Machines(testdocs.M{Name: "a", Role: "boss", UUID: "u1"})},
		"duplicate name": {"machines/m.yaml": testdocs.Machines(a, testdocs.M{Name: "a", Role: "worker", UUID: "u2"})},
		"duplicate uuid": {"machines/m.yaml": testdocs.Machines(a, testdocs.M{Name: "b", Role: "worker", UUID: "u1"})},
		"no uuid":        {"machines/m.yaml": testdocs.Machines(testdocs.M{Name: "a", Role: "worker"})},
		"bad name":       {"machines/m.yaml": testdocs.Machines(testdocs.M{Name: "Node_01", Role: "worker", UUID: "u1"})},
		"bad address":    {"machines/m.yaml": testdocs.Machines(testdocs.M{Name: "a", Role: "worker", UUID: "u1", Address: "'not an address'"})},
		"unknown field":  {"machines/m.yaml": testdocs.Machines(a) + "  rack: 3\n"},
		"wrong kind":     {"machines/m.yaml": strings.Replace(testdocs.Machines(a), "kind: Machine", "kind: Cluster", 1)},
		"old apiVersion": {"machines/m.yaml": strings.Replace(testdocs.Machines(a), "thyroros.dev/v1alpha1", "v1", 1)},
		"no cluster":     {"cluster.yaml": ""},
		"two clusters":   {"cluster.yaml": cluster + "---\n" + cluster},
		"bad version":    {"cluster.yaml": testdocs.Cluster("https://x:6443", "1.14")},
		"bad arch":       {"cluster.yaml": testdocs.Cluster("https://x:6443", talosVersion, "arch: riscv64")},
		"bad own arch":   {"machines/m.yaml": testdocs.Machines(testdocs.M{Name: "a", Role: "worker", UUID: "u1", Arch: "x86"})},
		"long restart":   {"cluster.yaml": testdocs.Cluster("https://x:6443", talosVersion) + "\n  enrolment: {restartAfter: 10m}\n"},
		"bad schematic":  {"cluster.yaml": testdocs.Cluster("https://x:6443", talosVersion, "schematic:\n  customisation: {}")},
		"bad distro":     {"cluster.yaml": testdocs.Cluster("https://x:6443", talosVersion, "distribution: flatcar")},
		// HeimdallOS has no Image Factory, and no extensions of its own.
		"heimdallos without installer": {"cluster.yaml": testdocs.Cluster("https://x:6443", heimdallVersion, "distribution: heimdallos")},
		"heimdallos from the factory": {"cluster.yaml": testdocs.Cluster("https://x:6443", heimdallVersion,
			"distribution: heimdallos", "installer: factory.talos.dev/metal-installer/abc")},
		"heimdallos extensions without a release": {"cluster.yaml": testdocs.Cluster("https://x:6443", heimdallVersion,
			"distribution: heimdallos", "installer: zot.example:5000/heimdallos/installer", heimdallExtensions)},
		"bad extensions version": {"cluster.yaml": testdocs.Cluster("https://x:6443", talosVersion, "extensionsVersion: latest")},
		"no such class":          {"machines/m.yaml": testdocs.Machines(testdocs.M{Name: "a", Role: "worker", UUID: "u1", Classes: []string{"gpu"}})},
		"bad class":              {"machines/m.yaml": testdocs.Machines(testdocs.M{Name: "a", Role: "worker", UUID: "u1", Classes: []string{"GPU"}}), "classes/GPU/x.yaml": "machine: {}\n"},
		"class twice":            {"machines/m.yaml": testdocs.Machines(testdocs.M{Name: "a", Role: "worker", UUID: "u1", Classes: []string{"gpu", "gpu"}}), "classes/gpu/x.yaml": "machine: {}\n"},
		"patch a string":         {"machines/m.yaml": testdocs.Machines(testdocs.M{Name: "a", Role: "worker", UUID: "u1", Patches: "- not a document"})},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, dir, "cluster.yaml", cluster)

			for name, content := range files {
				write(t, dir, name, content)
			}

			if _, err := LoadInventory(dir); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestVars(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "cluster.yaml", testdocs.Cluster("https://x:6443", talosVersion,
		"schematic:\n  customization:\n    systemExtensions:\n      officialExtensions: [siderolabs/intel-ucode, siderolabs/i915, siderolabs/realtek-firmware]")+
		"  variables:\n    NTP_SERVER: time.example.com\n")

	inv, err := LoadInventory(dir)
	if err != nil {
		t.Fatal(err)
	}

	vars, err := inv.Vars()
	if err != nil {
		t.Fatal(err)
	}

	const id = "611c46fd514a0cbc412c3945e3a9b1c8ff49f3408a9ada6c170e936ad97cbe6d"
	if vars[VarSchematicID] != id || vars[VarInstallerImage] != "factory.talos.dev/metal-installer/"+id+":"+talosVersion ||
		vars["NTP_SERVER"] != "time.example.com" || vars[VarClusterName] != "test" || vars[VarArch] != "amd64" {
		t.Errorf("vars: %v", vars)
	}

	for _, name := range []string{"OS_VERSION", "TALOS_VERSION"} {
		write(t, dir, "cluster.yaml", testdocs.Cluster("https://x:6443", talosVersion)+"  variables:\n    "+name+": v0.0.1\n")

		if inv, err = LoadInventory(dir); err != nil {
			t.Fatal(err)
		}

		if _, err := inv.Vars(); err == nil {
			t.Errorf("a variable may not replace the built-in %s", name)
		}
	}
}

// A Thyra document among the Talos documents is a mistake, not a patch.
func TestThyraDocumentInTalosFolder(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "worker/machine.yaml", testdocs.Machines(testdocs.M{Name: "node-1", Role: "worker", UUID: "u1"}))

	_, err := newRenderer(t, dir).Machine(Cluster{Name: "test", Endpoint: "https://x:6443"}, Machine{Name: "node-1", Role: RoleWorker, UUID: "u1"})
	if err == nil || !strings.Contains(err.Error(), "belongs in") {
		t.Fatalf("want an error, got %v", err)
	}

	write(t, dir, "machines/node-1.yaml", testdocs.Machines(testdocs.M{Name: "node-1", Role: "worker", UUID: "u1",
		Patches: "- apiVersion: thyroros.dev/v1alpha1\n  kind: Machine\n  metadata: {name: x}\n"}))
	os.Remove(filepath.Join(dir, "worker/machine.yaml"))
	write(t, dir, "cluster.yaml", testdocs.Cluster("https://x:6443", talosVersion))

	inv, err := LoadInventory(dir)
	if err != nil {
		t.Fatal(err)
	}

	m, _ := inv.Machine("node-1")
	if _, err := newRenderer(t, dir).Machine(inv.Cluster, m); err == nil || !strings.Contains(err.Error(), "not a Talos document") {
		t.Fatalf("want an error for a Thyra document in spec.patches, got %v", err)
	}
}

// A file with only comments waits to be filled in. An empty one is more likely a mistake.
func TestOnlyComments(t *testing.T) {
	for data, want := range map[string]bool{"# later\n\n  # more\n": true, "---\n# later\n": false, "": false, "\n": false, "# later\nkind: X\n": false} {
		if got := OnlyComments([]byte(data)); got != want {
			t.Errorf("%q: %v, want %v", data, got, want)
		}
	}

	dir := t.TempDir()
	write(t, dir, "common/networks.yaml", "# later\n")

	if docs, err := newRenderer(t, dir).folderDocs("common"); err != nil || len(docs) > 0 {
		t.Errorf("%v, %v", docs, err)
	}
}

func write(t *testing.T, dir, name, content string) {
	t.Helper()

	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func copyDir(t *testing.T, from, to string) {
	t.Helper()

	entries, err := os.ReadDir(from)
	if err != nil {
		t.Fatal(err)
	}

	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(from, e.Name()))
		if err != nil {
			t.Fatal(err)
		}

		write(t, to, e.Name(), string(data))
	}
}

// Registry logins come with the secrets, from outside git, and every machine gets them.
func TestSecretDocuments(t *testing.T) {
	docs, err := ParseSecretDocuments("auth", []byte("apiVersion: v1alpha1\nkind: RegistryAuthConfig\nname: ghcr.io\nusername: me\npassword: s3cret\n"))
	if err != nil || len(docs) != 1 {
		t.Fatalf("docs %v, err %v", docs, err)
	}

	if _, err := ParseSecretDocuments("auth", []byte("apiVersion: v1alpha1\nkind: TimeSyncConfig\nntp:\n  servers: [x]\n")); err == nil {
		t.Error("a TimeSyncConfig went with the secrets")
	}

	dir := t.TempDir()
	copyDir(t, filepath.Join(repoTalos, "common"), filepath.Join(dir, "common"))

	r := newRenderer(t, dir)
	r.SecretDocs = docs

	res, err := r.Machine(Cluster{Name: "test", Endpoint: "https://192.0.2.10:6443"}, Machine{Name: "node-1", Role: RoleWorker, UUID: "u1"})
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(res.Config), "kind: RegistryAuthConfig") || !strings.Contains(string(res.Config), "s3cret") {
		t.Error("the registry login is not in the config")
	}
}

const (
	heimdallVersion    = "v1.15.0-heimdall.3"
	heimdallExtensions = "schematic:\n  customization:\n    systemExtensions:\n      officialExtensions: [siderolabs/i915]"
)

// TestHeimdallOS: a HeimdallOS cluster with its own installer and the extensions release
// built for its kernel loads, and its installer image is the one named, with its version.
func TestHeimdallOS(t *testing.T) {
	dir := t.TempDir()
	copyDir(t, filepath.Join(repoTalos, "common"), filepath.Join(dir, "common"))
	write(t, dir, "cluster.yaml", testdocs.Cluster("https://x:6443", heimdallVersion, "distribution: heimdallos",
		"extensionsVersion: v1.15.0-rc.0", "installer: zot.example:5000/heimdallos/installer", heimdallExtensions))

	inv, err := LoadInventory(dir)
	if err != nil {
		t.Fatal(err)
	}

	if got := inv.Spec.OS.ExtensionsVersionOrDefault(); got != "v1.15.0-rc.0" {
		t.Errorf("extensions version %s", got)
	}

	vars, err := inv.Vars()
	if err != nil {
		t.Fatal(err)
	}

	if got, want := vars[VarInstallerImage], "zot.example:5000/heimdallos/installer/"+vars[VarSchematicID]+":"+heimdallVersion; got != want {
		t.Errorf("installer image %s, want %s", got, want)
	}

	r := newRenderer(t, dir)
	r.TalosVersion, r.Vars = heimdallVersion, vars

	res, err := r.Machine(inv.Cluster, Machine{Name: "a", Role: RoleControlPlane, UUID: "u1"})
	if err != nil {
		t.Fatalf("render: %v", err)
	}

	// The scaffold's install.yaml takes ${OS_INSTALLER_IMAGE}.
	if !strings.Contains(string(res.Config), "zot.example:5000/heimdallos/installer/"+vars[VarSchematicID]+":"+heimdallVersion) {
		t.Errorf("the installer is not HeimdallOS's own:\n%s", res.Config)
	}
}

// What looks like a document but isn't where we look is named, and what isn't one is left alone.
func TestUnread(t *testing.T) {
	dir := t.TempDir()

	for _, name := range []string{
		"cluster.yaml", "common/README.md", "common/a.yaml", "worker/a.yaml", "classes/gpu/a.yaml", "machines/node-1.yaml", "other/a.yml",
		"common/b.yml", "common/more/a.yaml", "controlplane/a.json", "classes/a.yaml", "classes/gpu/more/a.yaml", "machines/more/node-2.yaml",
	} {
		write(t, dir, name, "a: 1\n")
	}

	want := []string{"common/b.yml", "common/more/a.yaml", "controlplane/a.json", "classes/a.yaml", "classes/gpu/more/a.yaml", "machines/more/node-2.yaml"}
	if got, err := Unread(dir); err != nil || !slices.Equal(got, want) {
		t.Errorf("%q, %v; want %q", got, err, want)
	}
}

// cluster.yaml is beside the folder, or in it in an older repository. What's above the repository isn't
// ours, and neither is another tool's cluster.yaml.
func TestWhereTheClusterIs(t *testing.T) {
	cluster := func(name string) string {
		return strings.Replace(testdocs.Cluster("https://x:6443", talosVersion), "name: test", "name: "+name, 1)
	}
	theirs := "apiVersion: cluster.x-k8s.io/v1beta2\nkind: Cluster\n"

	for name, x := range map[string]struct {
		folder string
		files  map[string]string
		// where ClusterPath says it is, and want the name of the cluster, or what the error says.
		where, want string
	}{
		"beside":              {"a/conf", map[string]string{"a/cluster.yaml": cluster("new")}, "a/cluster.yaml", "new"},
		"in it":               {"a/conf", map[string]string{"a/conf/cluster.yaml": cluster("old")}, "a/conf/cluster.yaml", "old"},
		"both":                {"a/conf", map[string]string{"a/cluster.yaml": cluster("new"), "a/conf/cluster.yaml": cluster("old")}, "a/conf/cluster.yaml", "both in conf/ and next to it"},
		"another tool's":      {"conf", map[string]string{"cluster.yaml": theirs, "conf/cluster.yaml": cluster("old")}, "conf/cluster.yaml", "old"},
		"only another tool's": {"conf", map[string]string{"cluster.yaml": theirs}, "conf/cluster.yaml", "no cluster.yaml"},
		"none":                {"conf", map[string]string{"conf/common/x.yaml": ""}, "cluster.yaml", "no cluster.yaml"},
		"the repository":      {".", map[string]string{".git/HEAD": "", "cluster.yaml": cluster("new"), "../cluster.yaml": cluster("above")}, "cluster.yaml", "new"},
	} {
		t.Run(name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "repository")
			for file, data := range x.files {
				write(t, root, file, data)
			}

			if got := ClusterPath(root, x.folder); got != x.where {
				t.Errorf("it's in %s, want %s", got, x.where)
			}

			got := ""
			if inv, err := LoadInventory(filepath.Join(root, x.folder)); err != nil {
				got = err.Error()
			} else {
				got = inv.Cluster.Name
			}

			if !strings.Contains(got, x.want) {
				t.Errorf("got %q, want %q", got, x.want)
			}
		})
	}
}
