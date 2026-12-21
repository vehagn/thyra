package scaffold

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/config/machine"

	"github.com/vehagn/thyra/thyra/render"
)

func values() Values {
	return Values{
		Name: "home", TalosVersion: "v1.14.7", KubernetesVersion: "v1.35.2", Arch: "amd64", EnrolmentURL: "https://192.0.2.5:8443",
		TalosPath: "talos",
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

	for _, want := range []string{"talos/cluster.yaml", "talos/common/install.yaml", "talos/machines/README.md",
		"talos/controlplane/flux-operator.yaml", "talos/controlplane/flux-instance.yaml", "clusters/home/README.md",
		"talos/controlplane/tuppr-talos-api-access.yaml", "clusters/home/tuppr.yaml",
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

	inv, err := render.LoadInventory(filepath.Join(root, "talos"))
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

	r := &render.Renderer{Dir: filepath.Join(root, "talos"), TalosVersion: "v1.14.7", Vars: vars, Secrets: bundle}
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
		if m.Role == render.RoleControlPlane != strings.Contains(cfg, "kind: FluxInstance") {
			t.Errorf("%s: FluxInstance only on control planes:\n%s", m.Name, cfg)
		}

		if m.Role == render.RoleControlPlane != strings.Contains(cfg, "kind: KubeTalosAPIAccessConfig") {
			t.Errorf("%s: tuppr's Talos API access only on control planes", m.Name)
		}

		// Cilium in place of Flannel and kube-proxy, installed by a Job on control planes.
		if m.Role == render.RoleControlPlane {
			for _, want := range []string{"name: cilium-install", "--version=" + CiliumVersion, "quay.io/cilium/cilium-cli:" + CiliumCLIVersion} {
				if !strings.Contains(cfg, want) {
					t.Errorf("%s: no %q", m.Name, want)
				}
			}

			if strings.Contains(cfg, "kind: KubeFlannelCNIConfig") {
				t.Errorf("%s: Flannel is still there:\n%s", m.Name, cfg)
			}

			if !regexp.MustCompile(`kind: KubeProxyConfig\nenabled: false\n`).MatchString(cfg) {
				t.Errorf("%s: kube-proxy not disabled", m.Name)
			}
		}

		if m.Role == render.RoleControlPlane && !strings.Contains(cfg, "flux-operator/releases/download/"+FluxOperatorVersion+"/install.yaml") {
			t.Errorf("%s: no pinned flux-operator URL", m.Name)
		}
	}

	_ = machine.TypeControlPlane
}

func TestWriteKeepsExisting(t *testing.T) {
	root := t.TempDir()
	mine := filepath.Join(root, "talos", "common", "time.yaml")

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
		"talos/cluster.yaml": {"distribution: heimdallos", "version: v1.15.0-heimdall.3", "extensionsVersion: v1.15.0-rc.0",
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

	inv, err := render.LoadInventory(filepath.Join(root, "talos"))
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

	data, err := os.ReadFile(filepath.Join(root, "talos/cluster.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	if s := string(data); strings.Contains(s, "distribution:") || strings.Contains(s, "extensionsVersion:") ||
		!strings.Contains(s, "depName=siderolabs/talos") || !strings.Contains(s, "Empty: the Image Factory's installer") {
		t.Errorf("cluster.yaml:\n%s", s)
	}
}
