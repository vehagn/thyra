package render

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/config/machine"
)

const talosVersion = "v1.14.7"

// repoTalos is the real talos/ folder, so the tests also check the committed documents.
const repoTalos = "../../talos"

func newRenderer(t *testing.T, dir string) *Renderer {
	t.Helper()

	contract, err := config.ParseContractFromVersion(talosVersion)
	if err != nil {
		t.Fatal(err)
	}

	sb, err := secrets.NewBundle(secrets.NewFixedClock(time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)), contract)
	if err != nil {
		t.Fatal(err)
	}

	return &Renderer{
		TalosDir:     dir,
		TalosVersion: talosVersion,
		Secrets:      sb,
		Vars: map[string]string{
			"TALOS_VERSION":             talosVersion,
			"SCHEMATIC_ID":              strings.Repeat("a", 64),
			"THYRA_ADMIN_TOKEN_SHA256":  strings.Repeat("b", 64),
			"THYRA_ADMIN_PASSWORD_HASH": "$2a$12$abcdefghijklmnopqrstuuabcdefghijklmnopqrstuvwxyz01234",
			"CF_DNS_API_TOKEN":          "cf-token",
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

func TestCoordinator(t *testing.T) {
	r := newRenderer(t, repoTalos)
	r.CoordinatorExtras = []Document{EtcFile("extra/key.pem", []byte("line one\nline two\n"), 0o600)}

	res, err := r.Coordinator()
	if err != nil {
		t.Fatal(err)
	}

	cfg := load(t, res.Config)

	if got := len(cfg.ContainerConfigs()); got != 2 {
		t.Errorf("containers: got %d, want zot and thyra", got)
	}

	if cfg.Machine().Type() != machine.TypeControlPlane {
		t.Errorf("machine type: %s", cfg.Machine().Type())
	}

	if !strings.Contains(string(res.Config), "cluster: {}") {
		t.Error("the coordinator should have no Kubernetes cluster section")
	}

	if !strings.Contains(string(res.Config), "    line one\n    line two\n") {
		t.Error("the etc file document is missing or misindented")
	}

	if strings.Contains(string(res.Config), "${") && !strings.Contains(string(res.Config), "${uuid}") {
		t.Error("an unfilled ${VAR} is left in the config")
	}
}

func TestMachine(t *testing.T) {
	dir := t.TempDir()
	copyDir(t, filepath.Join(repoTalos, "common"), filepath.Join(dir, "common"))
	write(t, dir, "cluster.yaml", "name: test\nendpoint: https://10.0.10.10:6443\n")
	write(t, dir, "machines.yaml", "machines:\n  - {name: h5-01, role: controlplane, uuid: 03000200-0400-0500-0006-000700080009}\n")
	write(t, dir, "nodes/h5-01/install.yaml", "apiVersion: v1alpha1\nkind: UnattendedInstallConfig\ninstaller:\n  image: factory.talos.dev/metal-installer/${SCHEMATIC_ID}:${TALOS_VERSION}\nprovisioning:\n  diskSelector:\n    match: disk.model.contains(\"DC2000B\")\n")

	inv, err := LoadInventory(dir)
	if err != nil {
		t.Fatal(err)
	}

	m, _ := inv.Machine("h5-01")

	res, err := newRenderer(t, dir).Machine(inv.Cluster, m)
	if err != nil {
		t.Fatal(err)
	}

	cfg := load(t, res.Config)

	if name := cfg.K8sClusterConfig().ClusterName(); name != "test" {
		t.Errorf("cluster name: %q", name)
	}

	if cfg.NetworkHostnameConfig() == nil || cfg.NetworkHostnameConfig().Hostname() != "h5-01" {
		t.Error("hostname should be the machine's name")
	}

	if !strings.Contains(string(res.Config), "metal-installer/"+strings.Repeat("a", 64)+":"+talosVersion) {
		t.Error("variables were not filled in from the node folder")
	}
}

func TestMissingVariable(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "coordinator/x.yaml", "apiVersion: v1alpha1\nkind: HostnameConfig\nhostname: ${NOT_SET}\n")

	_, err := newRenderer(t, dir).Coordinator()
	if err == nil || !strings.Contains(err.Error(), "NOT_SET") {
		t.Fatalf("want an error naming NOT_SET, got %v", err)
	}
}

func TestInventoryRejects(t *testing.T) {
	for name, machines := range map[string]string{
		"bad role":       "  - {name: a, role: boss, uuid: u1}\n",
		"duplicate name": "  - {name: a, role: worker, uuid: u1}\n  - {name: a, role: worker, uuid: u2}\n",
		"duplicate uuid": "  - {name: a, role: worker, uuid: u1}\n  - {name: b, role: worker, uuid: u1}\n",
		"no uuid":        "  - {name: a, role: worker}\n",
		"coordinator":    "  - {name: coordinator, role: worker, uuid: u1}\n",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, dir, "cluster.yaml", "name: test\nendpoint: https://x:6443\n")
			write(t, dir, "machines.yaml", "machines:\n"+machines)

			if _, err := LoadInventory(dir); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestRepoInventory(t *testing.T) {
	if _, err := LoadInventory(repoTalos); err != nil {
		t.Fatal(err)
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
