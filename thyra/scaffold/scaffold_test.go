package scaffold

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/config/machine"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"

	"github.com/vehagn/thyra/thyra/render"
)

func values() Values {
	return Values{
		Name: "home", TalosVersion: "v1.14.7", KubernetesVersion: "v1.35.2", Arch: "amd64", EnrolmentURL: "https://192.0.2.5:8443",
		TalosPath: "machineconfig",
		Flux:      &Flux{URL: "https://github.com/example/home.git", Branch: "main", Path: "clusters/home"},
		Tuppr:     &Tuppr{},
		Cilium:    &Cilium{},
	}
}

// TestScaffoldRenders writes the scaffold, Flux included, and renders a control plane
// and a worker from it: every document must be valid Talos config.
func TestScaffoldRenders(t *testing.T) {
	root := t.TempDir()

	written, err := Write(root, values())
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{"machineconfig/cluster.yaml", "machineconfig/common/install.yaml", "machineconfig/machines/README.md",
		"bootstrap/README.md", "bootstrap/10-cilium.yaml", "bootstrap/20-flux.yaml", "machineconfig/controlplane/cni.yaml",
		"clusters/home/flux-system/flux-instance.yaml", "clusters/home/README.md",
		"machineconfig/controlplane/tuppr-talos-api-access.yaml", "clusters/home/tuppr.yaml",
		"infrastructure/tuppr/controller/tuppr.yaml", "infrastructure/tuppr/upgrades/talos-upgrade.yaml",
		"infrastructure/tuppr/upgrades/kubernetes-upgrade.yaml"} {
		if !strings.Contains(strings.Join(written, "\n"), want) {
			t.Errorf("%s not written: %v", want, written)
		}
	}

	// tuppr's upgrades start on the Cluster's versions, its chart is pinned, and the Flux
	// Kustomizations point at where it went.
	for file, want := range map[string]string{
		"infrastructure/tuppr/upgrades/talos-upgrade.yaml":      "version: v1.14.7",
		"infrastructure/tuppr/upgrades/kubernetes-upgrade.yaml": "version: v1.35.2",
		"infrastructure/tuppr/controller/tuppr.yaml":            "tag: " + TupprChartVersion,
		"clusters/home/tuppr.yaml":                              "path: ./infrastructure/tuppr/upgrades",
	} {
		data, err := os.ReadFile(filepath.Join(root, file))
		if err != nil || !strings.Contains(string(data), want) {
			t.Errorf("%s: no %q (%v):\n%s", file, want, err, data)
		}
	}

	inv, err := render.LoadInventory(filepath.Join(root, "machineconfig"))
	if err != nil {
		t.Fatal(err)
	}

	if inv.Cluster.Name != "home" || inv.Spec.Enrolment.URL != "https://192.0.2.5:8443" || inv.Cluster.Endpoint != "" ||
		inv.Cluster.KubernetesVersion != "v1.35.2" {
		t.Fatalf("cluster = %+v, enrolment %q", inv.Cluster, inv.Spec.Enrolment.URL)
	}

	vars, err := inv.Vars()
	if err != nil {
		t.Fatal(err)
	}

	bundle, err := secrets.NewBundle(secrets.NewFixedClock(secrets.NewClock().Now()), nil)
	if err != nil {
		t.Fatal(err)
	}

	r := &render.Renderer{Dir: filepath.Join(root, "machineconfig"), TalosVersion: "v1.14.7", Vars: vars, Secrets: bundle}
	cluster := inv.Cluster
	cluster.Endpoint = "https://192.0.2.11:6443"

	for _, m := range []render.Machine{
		{Name: "node-1", Role: render.RoleControlPlane, UUID: "00000000-0000-0000-0000-000000000001"},
		{Name: "node-2", Role: render.RoleWorker, UUID: "00000000-0000-0000-0000-000000000002"},
	} {
		res, err := r.Machine(cluster, m)
		if err != nil {
			t.Fatalf("%s: %v", m.Name, err)
		}

		cfg := string(res.Config)
		// Flux and Cilium start from bootstrap/, not from Talos config.
		if strings.Contains(cfg, "FluxInstance") || strings.Contains(cfg, "flux-operator") || strings.Contains(cfg, "cilium-install") {
			t.Errorf("%s: Flux or Cilium in Talos config:\n%s", m.Name, cfg)
		}

		if m.Role == render.RoleControlPlane != strings.Contains(cfg, "kind: KubeTalosAPIAccessConfig") {
			t.Errorf("%s: tuppr's Talos API access only on control planes", m.Name)
		}

		// No Flannel and no kube-proxy: Cilium replaces them.
		if m.Role == render.RoleControlPlane {
			if strings.Contains(cfg, "kind: KubeFlannelCNIConfig") {
				t.Errorf("%s: Flannel is still there:\n%s", m.Name, cfg)
			}

			if !regexp.MustCompile(`kind: KubeProxyConfig\nenabled: false\n`).MatchString(cfg) {
				t.Errorf("%s: kube-proxy not disabled", m.Name)
			}
		}

	}

	_ = machine.TypeControlPlane

	// bootstrap/: plain Kubernetes objects, pinned, and Flux started with the FluxInstance
	// Flux then keeps.
	instance, err := os.ReadFile(filepath.Join(root, "clusters/home/flux-system/flux-instance.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	for file, wants := range map[string][]string{
		"bootstrap/10-cilium.yaml": {"--version=" + CiliumVersion, "quay.io/cilium/cilium-cli:" + CiliumCLIVersion},
		"bootstrap/20-flux.yaml":   {"flux-operator-cli:" + FluxOperatorVersion, "--instance-file=/instance/flux-instance.yaml"},
	} {
		data, err := os.ReadFile(filepath.Join(root, file))
		if err != nil {
			t.Fatal(err)
		}

		for _, want := range wants {
			if !strings.Contains(string(data), want) {
				t.Errorf("%s: no %q", file, want)
			}
		}

		dec := k8syaml.NewYAMLOrJSONDecoder(strings.NewReader(string(data)), 4096)

		var kinds []string

		for {
			var obj map[string]any
			if err := dec.Decode(&obj); err != nil {
				if err.Error() != "EOF" {
					t.Fatalf("%s: %v", file, err)
				}

				break
			}

			kinds = append(kinds, obj["kind"].(string))

			if obj["kind"] == "ConfigMap" && file == "bootstrap/20-flux.yaml" {
				got := obj["data"].(map[string]any)["flux-instance.yaml"].(string)
				if strings.TrimSpace(got) != strings.TrimSpace(string(instance)) {
					t.Errorf("the Job's FluxInstance differs from Flux's:\n%s\n---\n%s", got, instance)
				}
			}
		}

		if strings.Join(kinds, ",") != "ServiceAccount,ClusterRoleBinding,ConfigMap,Job" {
			t.Errorf("%s: %v", file, kinds)
		}
	}
}

func TestWriteKeepsExisting(t *testing.T) {
	root := t.TempDir()
	mine := filepath.Join(root, "machineconfig", "common", "time.yaml")

	if err := os.MkdirAll(filepath.Dir(mine), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(mine, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}

	v := values()
	v.Flux = nil

	written, err := Write(root, v)
	if err != nil {
		t.Fatal(err)
	}

	if data, _ := os.ReadFile(mine); string(data) != "mine" {
		t.Fatal("an existing file was overwritten")
	}

	for _, f := range written {
		if strings.Contains(f, "time.yaml") || strings.Contains(f, "flux") {
			t.Errorf("wrote %s", f)
		}
	}
}

// TestScaffoldHeimdallOS: a HeimdallOS cluster.yaml says its distribution and extensions
// release, Renovate follows HeimdallOS's releases, and it loads as written.
func TestScaffoldHeimdallOS(t *testing.T) {
	root := t.TempDir()
	v := values()
	v.Distribution, v.TalosVersion, v.ExtensionsVersion = "heimdallos", "v1.15.0-heimdall.3", "v1.15.0-rc.0"
	v.Installer = "192.0.2.5:5000/heimdallos/installer"

	if _, err := Write(root, v); err != nil {
		t.Fatal(err)
	}

	for file, wants := range map[string][]string{
		"machineconfig/cluster.yaml": {"distribution: heimdallos", "version: v1.15.0-heimdall.3", "extensionsVersion: v1.15.0-rc.0",
			"depName=HeimdallOS/heimdall", "It has no Image Factory"},
		"infrastructure/tuppr/upgrades/talos-upgrade.yaml": {"depName=HeimdallOS/heimdall", "version: v1.15.0-heimdall.3",
			"pushes 192.0.2.5:5000/heimdallos/installer:<version>"},
	} {
		data, err := os.ReadFile(filepath.Join(root, file))
		if err != nil {
			t.Fatal(err)
		}

		for _, want := range wants {
			if !strings.Contains(string(data), want) {
				t.Errorf("%s: no %q:\n%s", file, want, data)
			}
		}
	}

	inv, err := render.LoadInventory(filepath.Join(root, "machineconfig"))
	if err != nil {
		t.Fatal(err)
	}

	if inv.Spec.Talos.Distribution != "heimdallos" || inv.Spec.Talos.ExtensionsVersion != "v1.15.0-rc.0" {
		t.Errorf("talos = %+v", inv.Spec.Talos)
	}
}

// TestScaffoldTalosSaysNoDistribution: Talos, the default, writes no distribution line.
func TestScaffoldTalosSaysNoDistribution(t *testing.T) {
	root := t.TempDir()
	v := values()
	v.Distribution = "talos"

	if _, err := Write(root, v); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(filepath.Join(root, "machineconfig/cluster.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	if s := string(data); strings.Contains(s, "distribution:") || strings.Contains(s, "extensionsVersion:") ||
		!strings.Contains(s, "depName=siderolabs/talos") || !strings.Contains(s, "Empty: the Image Factory's installer") {
		t.Errorf("cluster.yaml:\n%s", s)
	}
}

// TestScaffoldMachineSettings: init --advanced's answers land in common/ and
// controlplane/, and the defaults leave the files as they are in the repository.
func TestScaffoldMachineSettings(t *testing.T) {
	root := t.TempDir()
	if _, err := Write(root, values()); err != nil {
		t.Fatal(err)
	}

	for _, f := range []string{"common/time.yaml", "common/install.yaml"} {
		got, _ := os.ReadFile(filepath.Join(root, "machineconfig", f))
		want, _ := files.ReadFile("files/machineconfig/" + f)

		if string(got) != string(want) {
			t.Errorf("%s with the defaults differs from the repository's:\n%s", f, got)
		}
	}

	root = t.TempDir()
	v := values()
	v.NTPServers = []string{"ntp.example.com", "192.0.2.1"}
	v.InstallDisk = `disk.transport == "nvme" && disk.size < 300u * GB`
	v.NoControlPlaneWorkloads = true

	written, err := Write(root, v)
	if err != nil {
		t.Fatal(err)
	}

	for file, want := range map[string]string{
		"machineconfig/common/time.yaml":    "  servers:\n    - ntp.example.com\n    - 192.0.2.1\n",
		"machineconfig/common/install.yaml": "    match: disk.transport == \"nvme\" && disk.size < 300u * GB\n",
	} {
		data, err := os.ReadFile(filepath.Join(root, file))
		if err != nil {
			t.Fatal(err)
		}

		if !strings.Contains(string(data), want) {
			t.Errorf("%s: no %q:\n%s", file, want, data)
		}
	}

	for _, f := range written {
		if strings.HasSuffix(f, "controlplane/scheduling.yaml") {
			t.Error("control planes keep their taint: no scheduling.yaml")
		}
	}

	inv, err := render.LoadInventory(filepath.Join(root, "machineconfig"))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := inv.Vars(); err != nil {
		t.Fatal(err)
	}
}
