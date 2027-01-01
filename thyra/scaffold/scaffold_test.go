package scaffold

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/vehagn/thyra/thyra/render"
)

func values() Values {
	return Values{
		Name: "home", TalosVersion: "v1.14.7", KubernetesVersion: "v1.35.2", Arch: "amd64", EnrolmentURL: "https://192.0.2.5:8443",
		TalosPath: "machineconfig",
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
		"cluster.yaml": {"distribution: heimdallos", "version: v1.15.0-heimdall.3", "extensionsVersion: v1.15.0-rc.0",
			"depName=HeimdallOS/heimdall", "It has no Image Factory"},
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

	if inv.Spec.OS.Distribution != "heimdallos" || inv.Spec.OS.ExtensionsVersion != "v1.15.0-rc.0" {
		t.Errorf("talos = %+v", inv.Spec.OS)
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

	data, err := os.ReadFile(filepath.Join(root, "cluster.yaml"))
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

// TestParts: a module's files go where their folder says, those for Flux only with Flux, and a
// template can have another file in it.
func TestParts(t *testing.T) {
	part := Part{Name: "example", Data: map[string]string{"Version": "v1"}, Files: fstest.MapFS{
		"machineconfig/common/example.yaml":  {Data: []byte("plain [[ .Name ]]")},
		"bootstrap/30-example.yaml.tmpl":     {Data: []byte(`[[ .Name ]] [[ .Module.Version ]]: [[ include "flux/example.yaml.tmpl" ]]`)},
		"flux/example.yaml.tmpl":             {Data: []byte("in [[ .TalosPath ]]")},
		"infrastructure/controller/one.yaml": {Data: []byte("one")},
	}}

	for flux, want := range map[string][]string{
		"":              {"bootstrap/30-example.yaml", "machineconfig/common/example.yaml"},
		"clusters/home": {"bootstrap/30-example.yaml", "clusters/home/example.yaml", "infrastructure/example/controller/one.yaml", "machineconfig/common/example.yaml"},
	} {
		root, v := t.TempDir(), values()
		v.FluxPath = flux

		if got := part.Paths(v); !slices.Equal(got, want) {
			t.Errorf("Flux in %q: Paths is %v, want %v", flux, got, want)
		}

		written, err := Write(root, v, part)
		if err != nil {
			t.Fatal(err)
		}

		for _, file := range append(want, "bootstrap/README.md") {
			if !slices.Contains(written, file) {
				t.Errorf("Flux in %q: %s isn't written: %v", flux, file, written)
			}
		}

		if slices.ContainsFunc(written, func(f string) bool { return flux == "" && strings.Contains(f, "infrastructure") }) {
			t.Errorf("without Flux: %v", written)
		}

		if data, _ := os.ReadFile(filepath.Join(root, "bootstrap/30-example.yaml")); string(data) != "home v1: in machineconfig" {
			t.Errorf("the template is %q", data)
		}

		if data, _ := os.ReadFile(filepath.Join(root, "machineconfig/common/example.yaml")); string(data) != "plain [[ .Name ]]" {
			t.Errorf("a file that's no template changed: %q", data)
		}
	}

	if _, err := Write(t.TempDir(), values(), Part{Name: "broken", Files: fstest.MapFS{"bootstrap/x.yaml.tmpl": {Data: []byte("[[ .Module.Nothing ]]")}}, Data: struct{}{}}); err == nil ||
		!strings.Contains(err.Error(), "broken") {
		t.Errorf("a template with a mistake: %v", err)
	}
}

// A template can leave its file out, and a running cluster only gets what the parts have.
func TestWriteParts(t *testing.T) {
	root := t.TempDir()
	p := Part{Name: "x", Files: fstest.MapFS{
		"infrastructure/always.yaml":     {Data: []byte("a: b\n")},
		"infrastructure/never.yaml.tmpl": {Data: []byte("[[ if .SecureBoot ]]a: b[[ end ]]\n")},
	}}

	v := values()
	v.FluxPath = "clusters/home"

	written, err := WriteParts(root, v, p)
	if err != nil {
		t.Fatal(err)
	}

	if want := []string{"infrastructure/x/always.yaml"}; !slices.Equal(written, want) {
		t.Errorf("wrote %v, want %v", written, want)
	}

	v.SecureBoot = true

	if written, err = WriteParts(root, v, p); err != nil || !slices.Equal(written, []string{"infrastructure/x/never.yaml"}) {
		t.Errorf("wrote %v, %v", written, err)
	}
}

func TestFolders(t *testing.T) {
	for talos, want := range map[string]string{
		"machineconfig": "bootstrap", ".": "bootstrap", "./machineconfig/": "bootstrap", "thyra/machineconfig": "thyra/bootstrap",
	} {
		if got := BootstrapPath(talos); got != want {
			t.Errorf("BootstrapPath(%q) = %q, want %q", talos, got, want)
		}
	}

	for flux, want := range map[string]string{
		"": "infrastructure/x", "clusters/home": "infrastructure/x", "flux/clusters/home/": "flux/infrastructure/x", "kubernetes/home": "infrastructure/x",
	} {
		if got := InfrastructurePath(flux, "x"); got != want {
			t.Errorf("InfrastructurePath(%q) = %q, want %q", flux, got, want)
		}
	}
}

// Flux only applies what a kustomization.yaml lists, so ours have to be in there too.
func TestAddResources(t *testing.T) {
	files := []string{"clusters/home/README.md", "clusters/home/flux-system/flux-instance.yaml", "clusters/home/tuppr.yaml", "infrastructure/tuppr/flux-ks.yaml"}

	for name, x := range map[string]struct{ before, after string }{
		"a list":        {"# Mine\nresources:\n  # The network\n  - cilium.yaml\n", "# Mine\nresources:\n  # The network\n  - cilium.yaml\n  - flux-system/flux-instance.yaml\n  - tuppr.yaml\n\n  - ../../infrastructure/tuppr/flux-ks.yaml\n"},
		"listed":        {"resources: [./tuppr.yaml, flux-system/, ../../infrastructure/tuppr/flux-ks.yaml]\n", "resources: [./tuppr.yaml, flux-system/, ../../infrastructure/tuppr/flux-ks.yaml]\n"},
		"an empty list": {"kind: Kustomization\nresources: []\n", "kind: Kustomization\nresources:\n  - flux-system/flux-instance.yaml\n  - tuppr.yaml\n\n  - ../../infrastructure/tuppr/flux-ks.yaml\n"},
		"no list":       {"kind: Kustomization\n", "kind: Kustomization\nresources:\n  - flux-system/flux-instance.yaml\n  - tuppr.yaml\n\n  - ../../infrastructure/tuppr/flux-ks.yaml\n"},
	} {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "clusters/home"), 0o755); err != nil {
			t.Fatal(err)
		}

		file := filepath.Join(root, "clusters/home/kustomization.yaml")
		if err := os.WriteFile(file, []byte(x.before), 0o644); err != nil {
			t.Fatal(err)
		}

		changed, err := AddResources(root, "clusters/home", files...)
		if err != nil || (changed != "") != (x.before != x.after) {
			t.Errorf("%s: %q, %v", name, changed, err)
		}

		if data, _ := os.ReadFile(file); string(data) != x.after {
			t.Errorf("%s:\n%s", name, data)
		}
	}
}

// fluxPart is a module that Flux applies from infrastructure/.
func fluxPart(name string) Part {
	ks := "apiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata:\n  name: " + name + "\n"

	return Part{Name: name, Files: fstest.MapFS{
		"infrastructure/flux-ks.yaml":       {Data: []byte(ks)},
		"infrastructure/kustomization.yaml": {Data: []byte("resources:\n  - app.yaml\n")},
		"infrastructure/app.yaml":           {Data: []byte("a: b\n")},
	}}
}

// A new folder for Flux gets a list with each flux-ks.yaml. One that's there already without a list doesn't
// get one, since Flux then stops applying what isn't in it.
func TestFluxLists(t *testing.T) {
	v := values()
	v.FluxPath = "clusters/home"

	flux := Part{Name: "flux", Files: fstest.MapFS{
		"flux/flux-system/flux-instance.yaml": {Data: []byte("a: b\n")},
		"flux/kustomization.yaml":             {Data: []byte("resources:\n  - flux-system/flux-instance.yaml\n")},
	}}

	const old = "apiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata:\n  name: one\n"

	for _, x := range []struct {
		name   string
		before map[string]string
		want   map[string]string // empty if it isn't there
	}{
		{"new", nil, map[string]string{
			"clusters/home/kustomization.yaml": "resources:\n  - flux-system/flux-instance.yaml\n\n  - ../../infrastructure/one/flux-ks.yaml\n\n  - ../../infrastructure/two/flux-ks.yaml\n",
		}},
		{"yours without a list", map[string]string{"clusters/home/apps.yaml": "a: b\n"}, map[string]string{
			"clusters/home/kustomization.yaml": "",
			"clusters/home/thyra/kustomization.yaml": "# What Flux applies from the folders in infrastructure/\napiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n" +
				"\nresources:\n  - ../../../infrastructure/one/flux-ks.yaml\n\n  - ../../../infrastructure/two/flux-ks.yaml\n",
		}},
		{"from before flux-ks.yaml", map[string]string{"clusters/home/one.yaml": old, "infrastructure/one/app.yaml": "mine: too\n"}, map[string]string{
			"clusters/home/kustomization.yaml":      "",
			"infrastructure/one/flux-ks.yaml":       "",
			"infrastructure/one/kustomization.yaml": "",
			"infrastructure/one/app.yaml":           "mine: too\n",
			"clusters/home/thyra/kustomization.yaml": "# What Flux applies from the folders in infrastructure/\napiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n" +
				"\nresources:\n  - ../../../infrastructure/two/flux-ks.yaml\n",
		}},
		{"moved", map[string]string{"clusters/home/kustomization.yaml": "resources:\n  - one/flux.yaml\n", "clusters/home/one/flux.yaml": old}, map[string]string{
			"infrastructure/one/flux-ks.yaml":       "",
			"infrastructure/one/kustomization.yaml": "resources:\n  - app.yaml\n",
			"clusters/home/kustomization.yaml":      "resources:\n  - one/flux.yaml\n  - flux-system/flux-instance.yaml\n\n  - ../../infrastructure/two/flux-ks.yaml\n",
		}},
	} {
		t.Run(x.name, func(t *testing.T) {
			root := t.TempDir()

			for f, data := range x.before {
				if _, err := writeNew(filepath.Join(root, f), []byte(data)); err != nil {
					t.Fatal(err)
				}
			}

			// The second time there's nothing left to do.
			for i := range 2 {
				written, err := WriteParts(root, v, flux, fluxPart("one"), fluxPart("two"))
				if err != nil || (len(written) > 0) != (i == 0) {
					t.Errorf("run %d wrote %v, %v", i+1, written, err)
				}
			}

			for f, want := range x.want {
				if data, _ := os.ReadFile(filepath.Join(root, f)); string(data) != want {
					t.Errorf("%s:\n%s\nwant:\n%s", f, data, want)
				}
			}
		})
	}
}

func TestDropResources(t *testing.T) {
	files := []string{"clusters/home/flux-system/flux-instance.yaml", "infrastructure/one/flux-ks.yaml"}

	const list = "clusters/home/kustomization.yaml"

	for name, x := range map[string]struct {
		before, after string
		only          bool
	}{
		"ours":       {"kind: Kustomization\nresources:\n  - flux-system/flux-instance.yaml\n  - ../../infrastructure/one/flux-ks.yaml\n", "kind: Kustomization\nresources: []\n", true},
		"yours too":  {"resources:\n  # Mine\n  - apps.yaml\n  - ../../infrastructure/one/flux-ks.yaml\n", "resources:\n  # Mine\n  - apps.yaml\n", false},
		"a patch":    {"resources:\n  - flux-system/flux-instance.yaml\npatches: []\n", "resources: []\npatches: []\n", false},
		"only yours": {"resources: [apps.yaml]\n", "resources: [apps.yaml]\n", false},
	} {
		root := t.TempDir()
		if _, err := writeNew(filepath.Join(root, list), []byte(x.before)); err != nil {
			t.Fatal(err)
		}

		if got := ListsOnly(root, list, files); got != x.only {
			t.Errorf("%s: only ours %v, want %v", name, got, x.only)
		}

		if err := DropResources(root, list, files); err != nil {
			t.Errorf("%s: %v", name, err)
		}

		if data, _ := os.ReadFile(filepath.Join(root, list)); string(data) != x.after {
			t.Errorf("%s:\n%s", name, data)
		}
	}
}

// Flux's build copies the version out of cluster.yaml, so it has to know what an older one calls it.
func TestOSField(t *testing.T) {
	root := t.TempDir()
	part := Part{Name: "x", Files: fstest.MapFS{"bootstrap/x.yaml.tmpl": {Data: []byte("[[ .OSField ]].version")}}}
	v := values()

	if _, err := Write(root, v); err != nil {
		t.Fatal(err)
	}

	for key, want := range map[string]string{"os": "spec.os.version", "talos": "spec.talos.version"} {
		data, err := os.ReadFile(filepath.Join(root, "cluster.yaml"))
		if err != nil {
			t.Fatal(err)
		}

		data = regexp.MustCompile(`(?m)^  (os|talos):$`).ReplaceAll(data, []byte("  "+key+":"))
		if err := os.WriteFile(filepath.Join(root, "cluster.yaml"), data, 0o644); err != nil {
			t.Fatal(err)
		}

		os.Remove(filepath.Join(root, "bootstrap/x.yaml"))

		if _, err := WriteParts(root, v, part); err != nil {
			t.Fatal(err)
		}

		if got, err := os.ReadFile(filepath.Join(root, "bootstrap/x.yaml")); err != nil || string(got) != want {
			t.Errorf("%s: %q, want %q: %v", key, got, want, err)
		}
	}
}

// cluster.yaml only has the architecture if it isn't the usual one.
func TestScaffoldArch(t *testing.T) {
	for arch, want := range map[string]string{"": "", "amd64": "", "arm64": "arm64"} {
		root := t.TempDir()
		v := values()
		v.Arch = arch

		if _, err := Write(root, v); err != nil {
			t.Fatal(err)
		}

		inv, err := render.LoadInventory(filepath.Join(root, v.TalosPath))
		if err != nil {
			t.Fatal(err)
		}

		if got := inv.Spec.OS.Arch; got != want {
			t.Errorf("%q: arch is %q in cluster.yaml, want %q", arch, got, want)
		}
	}
}
