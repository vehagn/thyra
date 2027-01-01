package setup

import (
	"bufio"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	flag "github.com/spf13/pflag"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/internal/testdocs"
	"github.com/vehagn/thyra/thyra/internal/testkit"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/modules"
	"github.com/vehagn/thyra/thyra/modules/cilium"
	"github.com/vehagn/thyra/thyra/modules/flux"
	"github.com/vehagn/thyra/thyra/modules/tuppr"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// everyModule is a repository with every module that has files, for one of the distributions.
func everyModule(t *testing.T, distribution string) (root string, written []string) {
	t.Helper()

	root = t.TempDir()
	o := &Options{}
	o.modules = NewModules(o)
	c := &modules.Cluster{Workspace: &workspace.Workspace{Root: root, Context: v1alpha1.NewContext("local", v1alpha1.ContextSpec{
		Repository: v1alpha1.RepositorySpec{URL: "https://github.com/example/home.git", Branch: "main"},
	})}}
	c.Values = scaffold.Values{
		Name: "home", Distribution: distribution, TalosVersion: "v1.14.7", KubernetesVersion: "v1.35.2", Arch: "amd64",
		EnrolmentURL: "https://192.0.2.5:8443", TalosPath: "machineconfig", Installer: "ghcr.io/you/talos-installer",
	}
	c.OwnInstaller = true

	for _, m := range o.modules {
		if m.Setup != nil {
			if err := m.Setup(moduleUI{&ui.Prompter{Yes: true}, o}, c); err != nil {
				t.Fatal(err)
			}
		}
	}

	written, err := scaffold.Write(root, c.Values, o.modules.parts()...)
	if err != nil {
		t.Fatal(err)
	}

	return root, written
}

// TestModulesRender writes a cluster with every module, and renders a control plane
// and a worker from it: every document must be valid Talos config.
func TestModulesRender(t *testing.T) {
	t.Parallel()

	root, written := everyModule(t, distro.Talos)

	for _, want := range []string{"cluster.yaml", "machineconfig/common/install.yaml", "machineconfig/machines/README.md",
		"bootstrap/README.md", "bootstrap/10-cilium.yaml", "bootstrap/20-flux.yaml", "machineconfig/controlplane/cni.yaml",
		"clusters/home/flux-system/flux-instance.yaml", "clusters/home/README.md", "clusters/home/kustomization.yaml",
		"machineconfig/controlplane/tuppr-talos-api-access.yaml", "infrastructure/tuppr/controller/flux-ks.yaml",
		"infrastructure/tuppr/controller/tuppr.yaml", "infrastructure/tuppr/config/kubernetes-upgrade.yaml"} {
		if !strings.Contains(strings.Join(written, "\n"), want) {
			t.Errorf("%s not written: %v", want, written)
		}
	}

	// tuppr's upgrade starts on the Cluster's version, its chart is pinned, and the Flux
	// Kustomizations point at where it went.
	for file, want := range map[string]string{
		"infrastructure/tuppr/config/kubernetes-upgrade.yaml": "version: v1.35.2",
		"infrastructure/tuppr/controller/tuppr.yaml":          "tag: " + tuppr.ChartVersion,
		"infrastructure/tuppr/config/flux-ks.yaml":            "path: ./infrastructure/tuppr/config",
		"clusters/home/kustomization.yaml": "resources:\n  - flux-system/flux-instance.yaml\n" +
			"\n  - ../../infrastructure/installer-builder/flux-ks.yaml\n\n  - ../../infrastructure/tuppr/controller/flux-ks.yaml\n" +
			"  - ../../infrastructure/tuppr/config/flux-ks.yaml\n",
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

	bundle, err := testkit.Secrets()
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

	// bootstrap/: plain Kubernetes objects, pinned, and Flux started with the FluxInstance
	// Flux then keeps.
	instance, err := os.ReadFile(filepath.Join(root, "clusters/home/flux-system/flux-instance.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	for file, wants := range map[string][]string{
		"bootstrap/10-cilium.yaml": {"--version=" + cilium.Version, "quay.io/cilium/cilium-cli:" + cilium.CLIVersion},
		"bootstrap/20-flux.yaml":   {"flux-operator-cli:" + flux.OperatorVersion, "--instance-file=/instance/flux-instance.yaml"},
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

// TestModules: what every module has to have, so that a new one works with the rest.
func TestModules(t *testing.T) {
	t.Parallel()

	o := &Options{}
	names, files := map[string]bool{}, map[string]string{}

	for _, m := range NewModules(o) {
		if m.Name == "" || m.Title == "" || names[m.Name] {
			t.Errorf("%q needs a name of its own, and a title (%q)", m.Name, m.Title)
		}

		names[m.Name] = true

		switch {
		case m.Choice != "":
			if moduleChoices[m.Choice].question == "" || m.About == "" || m.Usage == "" {
				t.Errorf("%s: a module to pick needs About, Usage, and its Choice %q in moduleChoices", m.Name, m.Choice)
			}
		case m.Question == nil && m.Ask == nil:
			t.Errorf("%s: nothing asks about it", m.Name)
		case len(m.FlagNames()) == 0 || m.Flag != "" && m.Usage == "":
			t.Errorf("%s: a script needs a flag for it, with a Usage", m.Name)
		}

		if m.Files == nil {
			continue
		}

		entries, err := fs.ReadDir(m.Files, ".")
		if err != nil {
			t.Fatal(err)
		}

		for _, e := range entries {
			if !slices.Contains([]string{"machineconfig", "bootstrap", "flux", "infrastructure"}, e.Name()) {
				t.Errorf("%s: %s/ goes nowhere", m.Name, e.Name())
			}
		}

		for _, f := range m.Part().Paths(scaffold.Values{TalosPath: "machineconfig", FluxPath: "clusters/home"}) {
			if files[f] != "" {
				t.Errorf("%s and %s both have %s", files[f], m.Name, f)
			}

			files[f] = m.Name
		}

		if m.Ready != nil && m.BootstrapFile("machineconfig") == "" {
			t.Errorf("%s: Ready is about its file in bootstrap/, and it has none", m.Name)
		}
	}

	// A repository says which ones it has.
	root, _ := everyModule(t, distro.Talos)
	w := &workspace.Workspace{Root: root, Context: v1alpha1.NewContext("local", v1alpha1.ContextSpec{})}

	for _, m := range NewModules(o) {
		if m.Files != nil && !Installed(w).has(m.Name) {
			t.Errorf("%s isn't found in a repository that has it", m.Name)
		}
	}

	if Installed(w).has("flannel") || !Installed(&workspace.Workspace{Root: t.TempDir(), Context: w.Context}).has("flannel") {
		t.Error("Flannel is there only without another CNI")
	}

	if got := fluxFiles("machineconfig", "clusters/home"); !slices.Contains(got, "infrastructure/tuppr/controller/tuppr.yaml") ||
		!slices.Contains(got, "clusters/home/README.md") || slices.Contains(got, "bootstrap/20-flux.yaml") {
		t.Errorf("Flux applies %v", got)
	}
}

// tuppr runs talosctl from Talos's own image for the version that the machines run. Another
// distribution's versions aren't among those.
func TestTupprsTalosctl(t *testing.T) {
	t.Parallel()

	for distribution, want := range map[string]int{distro.Talos: 0, distro.HeimdallOS: 1} {
		root, _ := everyModule(t, distribution)

		data, err := os.ReadFile(filepath.Join(root, "infrastructure/tuppr/config/kubernetes-upgrade.yaml"))
		if err != nil {
			t.Fatal(err)
		}

		if got := strings.Count(string(data), "\n      tag: "+distro.DefaultTalosVersion()+"\n"); got != want {
			t.Errorf("%s: the tag is there %d times, want %d:\n%s", distribution, got, want, data)
		}
	}
}

// initOptions are the options of thyra init with args.
func initOptions(args ...string) (*Options, *flag.FlagSet, error) {
	fs, o := flag.NewFlagSet("init", flag.ContinueOnError), &Options{}
	Flags(fs, o, false)

	if err := fs.Parse(args); err != nil {
		return o, fs, err
	}

	return o, fs, o.Settle(fs, fs.Args())
}

// settle answers the questions of thyra init, for a repository that has a remote or not.
func settle(t *testing.T, remote, answers string, args ...string) (*Options, *modules.Cluster, string) {
	t.Helper()

	o, _, err := initOptions(append(args, t.TempDir())...)
	if err != nil {
		t.Fatal(err)
	}

	var out strings.Builder

	p := &ui.Prompter{Yes: o.Yes, In: bufio.NewReader(strings.NewReader(answers)), Out: &out, TTY: true}
	w := &workspace.Workspace{Root: o.Folder, Context: v1alpha1.NewContext("local", v1alpha1.ContextSpec{
		Repository: v1alpha1.RepositorySpec{URL: remote, Branch: "main"},
	})}

	c, err := askSettings(p, w, o, false)
	if err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}

	if left, _ := io.ReadAll(p.In); len(left) > 0 {
		t.Errorf("not asked for %q:\n%s", left, out.String())
	}

	if entries, _ := os.ReadDir(o.Folder); len(entries) > 0 {
		t.Errorf("it wrote %v before the end", entries)
	}

	return o, c, out.String()
}

const enter = "\n"

// Enter all the way is a cluster with HeimdallOS, Cilium, and zot here with the installer in it.
func TestAskDefaults(t *testing.T) {
	t.Parallel()

	o, c, _ := settle(t, "", enter+"home\n"+strings.Repeat(enter, 10))

	if !slices.Equal(moduleNames(o.modules.on()), []string{"cilium", "zot"}) || c.Name != "home" || !o.pqc || o.zot != "here" ||
		o.installer != zotAddress(c.Workspace, o)+"/heimdallos/installer" {
		t.Errorf("modules %v, %+v, zot %q, installer %q", moduleNames(o.modules.on()), c.Values, o.zot, o.installer)
	}

	// The same in a script.
	yes, _, _ := settle(t, "", "", "--yes", "--name", "home")
	if !slices.Equal(moduleNames(yes.modules.on()), moduleNames(o.modules.on())) || yes.installer != o.installer || yes.pqc != o.pqc {
		t.Errorf("--yes differs: %v, %s", moduleNames(yes.modules.on()), yes.installer)
	}
}

func moduleNames(l Modules) []string {
	var names []string
	for _, m := range l {
		names = append(names, m.Name)
	}

	return names
}

// A no to all of it asks again, with what you answered as the defaults, so that one mistake
// doesn't cost you the rest.
func TestAskAgain(t *testing.T) {
	t.Parallel()

	first := "\nhoem\n\ntalos\nstatic\nhttps://192.0.2.6\nflannel\ny\nn\nelsewhere\nnas.example.com\ny\n\nn\nn\nn\n"
	o, c, out := settle(t, "https://git.example.com/home.git", first+"\nhome\n"+strings.Repeat(enter, 14))

	if !slices.Equal(moduleNames(o.modules.on()), []string{"flannel", "zot", "flux"}) || c.Name != "home" || !c.StaticAddresses || !c.SecureBoot || c.EncryptDisks ||
		c.EnrolmentURL != "https://192.0.2.6:8443" || c.Installer != "nas.example.com:5443/talos/installer" || c.FluxPath != "clusters/home" {
		t.Errorf("modules %v, %+v\n%s", moduleNames(o.modules.on()), c.Values, out)
	}
}

// Saying yes to the advanced settings is the same as --advanced, and a no the second time leaves them
// as you answered them.
func TestAskAboutAdvanced(t *testing.T) {
	t.Parallel()

	const settings = "home\n\ntalos\n1.15.1\n\n\n\n\nntp.example.com\n\n\n\n\n\n\n\nn\n\n\n"

	o, c, out := settle(t, "", "y\n"+settings+"\n")
	if !o.Advanced || c.TalosVersion != "v1.15.1" || !slices.Equal(c.NTPServers, []string{"ntp.example.com"}) || !c.NoControlPlaneWorkloads {
		t.Errorf("%+v\n%s", c.Values, out)
	}

	o, c, out = settle(t, "", "y\n"+settings+"n\n"+"n\n"+strings.Repeat(enter, 11))
	if o.Advanced || c.TalosVersion != "v1.15.1" || !c.NoControlPlaneWorkloads {
		t.Errorf("the second time: %+v\n%s", c.Values, out)
	}
}

// machineconfig/ and bootstrap/ go in the folder you type, and Flux's own go where you want them.
func TestAskFolders(t *testing.T) {
	t.Parallel()

	const rest = "talos\n\n\n\n\n\n" // up to Flux

	for _, tc := range []struct {
		name, answers string
		args          []string
		path, flux    string
		folders       []string
	}{
		{"the defaults", "\nhome\n\n" + rest + "y\n\n\n\n", nil, "machineconfig", "clusters/home",
			[]string{"machineconfig/", "bootstrap/", "clusters/home/", "infrastructure/"}},
		{"one for each tool", "\nhome\nthyra\n" + rest + "y\nflux/clusters/home\n\n\n", nil, "thyra/machineconfig", "flux/clusters/home",
			[]string{"thyra/machineconfig/", "thyra/bootstrap/", "flux/clusters/home/", "flux/infrastructure/"}},
		{"machineconfig/ typed out", "\nhome\n./thyra/machineconfig/\n" + rest + "\n\n\n", nil, "thyra/machineconfig", "",
			[]string{"thyra/machineconfig/", "thyra/bootstrap/"}},
		{"only machineconfig", "\nhome\nmachineconfig\n" + rest + "\n\n\n", nil, "machineconfig", "", []string{"machineconfig/", "bootstrap/"}},
		{"ones that don't work", "\nhome\n/thyra\n../thyra\n.thyra\nthyra\n" + rest + "y\n.\nthyra\nthyra/bootstrap/flux\n/flux\nflux\n\n\n", nil,
			"thyra/machineconfig", "flux", []string{"thyra/machineconfig/", "thyra/bootstrap/", "flux/", "infrastructure/"}},
		{"by flag", "\nhome\n" + rest + "y\n\n\n", []string{"--path", "k8s/talos", "--flux-path", "k8s/clusters/home"}, "k8s/talos", "k8s/clusters/home",
			[]string{"k8s/talos/", "k8s/bootstrap/", "k8s/clusters/home/", "k8s/infrastructure/"}},
		// The default follows the name, and a folder that you typed stays.
		{"again", "\nhoem\nthyra\n" + rest + "y\n\n\nn\n" + "\nhome\n\n\n\n\n\n\n\n\n\n\n\n", nil, "thyra/machineconfig", "clusters/home",
			[]string{"thyra/machineconfig/", "thyra/bootstrap/", "clusters/home/", "infrastructure/"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			o, c, out := settle(t, "https://git.example.com/home.git", tc.answers, tc.args...)
			a := &asker{o: o, c: c}

			if c.TalosPath != tc.path || c.Workspace.Path() != tc.path || c.FluxPath != tc.flux || !slices.Equal(a.folders(), tc.folders) {
				t.Errorf("%s in the files, %s in .thyra/, Flux syncs %s, and the list says %v\n%s", c.TalosPath, c.Workspace.Path(), c.FluxPath, a.folders(), out)
			}
		})
	}

	// A folder that has a cluster already isn't for a new one.
	dir := t.TempDir()
	if err := workspace.WritePrivate(filepath.Join(dir, "thyra/cluster.yaml"), nil); err != nil {
		t.Fatal(err)
	}

	o := &Options{Path: workspace.DefaultPath, set: map[string]bool{}}
	a := &asker{o: o, w: &workspace.Workspace{Root: dir, Context: &v1alpha1.Context{}}, p: &ui.Prompter{
		In: bufio.NewReader(strings.NewReader("thyra\nthyra/home\n")), Out: io.Discard, TTY: true,
	}}

	if err := a.folder(); err != nil || o.Path != "thyra/home/machineconfig" {
		t.Errorf("%s, %v", o.Path, err)
	}
}

// Without a remote, Flux can still be picked: it needs to know where it will pull from. tuppr
// follows it.
func TestAskFluxWithoutRemote(t *testing.T) {
	t.Parallel()

	o, c, _ := settle(t, "", "\nhome\n\ntalos\n\n\n\n\n\n"+"y\n\n\ngit@github.com:example/home.git\n\n\n\n")

	if !slices.Equal(moduleNames(o.modules.on()), []string{"cilium", "flux", "tuppr"}) || c.Installer != "" {
		t.Errorf("modules %v, installer %q", moduleNames(o.modules.on()), c.Installer)
	}

	written, err := scaffold.Write(c.Workspace.Root, c.Values, o.modules.on().parts()...)
	if err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(filepath.Join(c.Workspace.Root, "clusters/home/flux-system/flux-instance.yaml"))
	if err != nil || !strings.Contains(string(data), "url: https://github.com/example/home.git") {
		t.Errorf("%v, %v:\n%s", written, err, data)
	}
}

// With an SSH remote, Flux can have an SSH key. It's made with the other secrets, and not before.
func TestAskSSHKey(t *testing.T) {
	t.Parallel()

	const ssh, https = "ssh://git@github.com/example/home.git", "https://github.com/example/home.git"

	for _, tc := range []struct {
		name, remote, answer, url string
		args                      []string
	}{
		{"yes", "git@github.com:example/home.git", "y\n", ssh, nil},
		{"Enter", "git@github.com:example/home.git", "\n", https, nil},
		{"over HTTPS, it isn't asked about", https, "", https, nil},
		{"by flag", https, "", ssh, []string{"--flux-ssh-key"}},
		{"not by flag", "git@github.com:example/home.git", "", https, []string{"--flux-ssh-key=false"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			o, c, out := settle(t, tc.remote, "\nhome\n\ntalos\n\n\n\n\n\n"+"y\n\n"+tc.answer+"\n\n", tc.args...)

			if _, err := scaffold.Write(c.Workspace.Root, c.Values, o.modules.on().parts()...); err != nil {
				t.Fatal(err)
			}

			data := readFile(t, filepath.Join(c.Workspace.Root, "clusters/home/flux-system/flux-instance.yaml"))
			if !strings.Contains(data, "url: "+tc.url+"\n") || strings.Contains(data, "pullSecret: flux-system") != (tc.url == ssh) {
				t.Errorf("%s\n%s", data, out)
			}
		})
	}

	// In a script, it's only made if you ask for it.
	_, c, _ := settle(t, "git@github.com:example/home.git", "", "--yes", "--flux-operator")
	if c.Workspace.Has(workspace.FluxSSHDir) {
		t.Error("there's a key already")
	}

	o, _, err := initOptions("--yes", "--flux-operator", "--flux-ssh-key", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	w := &workspace.Workspace{Root: o.Folder, Context: v1alpha1.NewContext("local", v1alpha1.ContextSpec{Repository: v1alpha1.RepositorySpec{URL: "/srv/git/home.git"}})}
	if _, err := askSettings(&ui.Prompter{Yes: true}, w, o, false); err == nil || !strings.Contains(err.Error(), "--flux-ssh-key needs a repository that Flux can reach over SSH") {
		t.Errorf("a folder: %v", err)
	}
}

// Only Flux installs tuppr, so without it tuppr doesn't get its access to the machines, unless you
// ask for it.
func TestTupprWithoutFlux(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		want bool
		args []string
	}{
		{false, nil}, {true, []string{"--tuppr"}}, {true, []string{"--flux-operator"}}, {false, []string{"--flux-operator", "--tuppr=false"}},
	} {
		o, _, _ := settle(t, "https://git.example.com/home.git", "", append(tc.args, "--yes")...)
		if got := o.modules.on().has("tuppr"); got != tc.want {
			t.Errorf("%v: %t, want %t", tc.args, got, tc.want)
		}
	}
}

// An installer of your own elsewhere: no cache by default, and the machines may need a login.
func TestAskInstallerElsewhere(t *testing.T) {
	t.Parallel()

	o, c, _ := settle(t, "", "\nhome\n\n\n\n\n\n\nnone\nghcr.io/you/talos\n\n\n\n\n")

	if c.Installer != "ghcr.io/you/talos" || !o.installerLogin || o.modules.on().has("zot") {
		t.Errorf("installer %q, login %t, modules %v", c.Installer, o.installerLogin, moduleNames(o.modules.on()))
	}
}

// --advanced asks for more in each part.
func TestAskAdvanced(t *testing.T) {
	t.Parallel()

	o, c, out := settle(t, "", "home\n\ntalos\n1.15.1\n1.35.3\narm64\n"+ // the cluster
		"\n\nntp.example.com\n\ny\n"+ // network
		"\nn\n2\n"+ // security
		"\n"+ // no cache
		"\nn\n"+ // machines
		"\n\n\n", "--advanced")

	if o.pqc || o.keyType != "ecdsa-p256" || c.TalosVersion != "v1.15.1" || c.KubernetesVersion != "v1.35.3" || c.Arch != "arm64" ||
		!slices.Equal(c.NTPServers, []string{"ntp.example.com"}) || !c.NoControlPlaneWorkloads {
		t.Errorf("%+v, pqc %t, key %s\n%s", c.Values, o.pqc, o.keyType, out)
	}

	if e := ciliumEncryption(t, o, c); e["enabled"] != true || e["type"] != "wireguard" {
		t.Errorf("Cilium's encryption is %v\n%s", e, out)
	}
}

// ciliumEncryption is what Cilium's values say about it, once the files are written.
func ciliumEncryption(t *testing.T, o *Options, c *modules.Cluster) map[string]any {
	t.Helper()

	if _, err := scaffold.Write(c.Workspace.Root, c.Values, o.modules.on().parts()...); err != nil {
		t.Fatal(err)
	}

	encryption, _ := testkit.CiliumValues(t, c.Workspace.Root)["encryption"].(map[string]any)

	return encryption
}

// Traffic between pods is only encrypted if you ask for it, and only Cilium can.
func TestPodEncryption(t *testing.T) {
	t.Parallel()

	o, c, _ := settle(t, "", "", "--yes", "--pod-encryption")
	if e := ciliumEncryption(t, o, c); e["enabled"] != true || e["type"] != "wireguard" {
		t.Errorf("--pod-encryption: %v", e)
	}

	o, c, _ = settle(t, "", "", "--yes", "--advanced")
	if e := ciliumEncryption(t, o, c); e != nil {
		t.Errorf("nobody asked for it: %v", e)
	}

	// With Flannel, there's one question less.
	o, _, out := settle(t, "", "home\n\ntalos\n\n\n\n"+"\n\n\nflannel\n"+strings.Repeat(enter, 9), "--advanced")
	if !o.modules.on().has("flannel") || strings.Contains(out, "Encrypt the traffic") {
		t.Errorf("modules %v\n%s", moduleNames(o.modules.on()), out)
	}

	bad, _, err := initOptions("--yes", "--cni", "flannel", "--pod-encryption", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	w := &workspace.Workspace{Root: bad.Folder, Context: v1alpha1.NewContext("local", v1alpha1.ContextSpec{})}
	if _, err := askSettings(&ui.Prompter{Yes: true}, w, bad, false); err == nil || !strings.Contains(err.Error(), "--pod-encryption only works with --cni cilium") {
		t.Errorf("with Flannel: %v", err)
	}
}

// The disks are encrypted with Secure Boot unless you say no, and never without it.
func TestEncryptDisks(t *testing.T) {
	t.Parallel()

	const file = "machineconfig/common/encryption.yaml"

	for _, tc := range []struct {
		want    bool
		answers string
		args    []string
	}{
		{false, "", []string{"--yes"}},
		{true, "", []string{"--yes", "--secure-boot"}},
		{false, "", []string{"--yes", "--secure-boot", "--encrypt-disks=false"}},
		{false, "\nhome\n" + strings.Repeat(enter, 10), nil},
		{true, "\nhome\n\n\n\n\n\ny\n" + strings.Repeat(enter, 5), nil},
		{false, "\nhome\n\n\n\n\n\ny\nn\n" + strings.Repeat(enter, 4), nil},
	} {
		o, c, out := settle(t, "", tc.answers, tc.args...)

		written, err := scaffold.Write(c.Workspace.Root, c.Values, o.modules.on().parts()...)
		if err != nil {
			t.Fatal(err)
		}

		if c.EncryptDisks != tc.want || slices.Contains(written, file) != tc.want {
			t.Errorf("%v %q: encrypted %t, want %t, and it wrote %v\n%s", tc.args, tc.answers, c.EncryptDisks, tc.want, written, out)
		}
	}

	o, _, err := initOptions("--yes", "--encrypt-disks", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	w := &workspace.Workspace{Root: o.Folder, Context: v1alpha1.NewContext("local", v1alpha1.ContextSpec{})}
	if _, err := askSettings(&ui.Prompter{Yes: true}, w, o, false); err == nil || !strings.Contains(err.Error(), "--encrypt-disks needs Secure Boot") {
		t.Errorf("without Secure Boot: %v", err)
	}
}

// Secure Boot is the default where you've kept its keys, and you can still say no. Without a
// terminal, it's only on if you ask for it.
func TestSecureBootWithKeptKeys(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		want, tty bool
		answers   string
	}{
		{true, true, "\nhome\n" + strings.Repeat(enter, 11)},
		{false, true, "\nhome\n\n\n\n\n\nn\n" + strings.Repeat(enter, 4)},
		{false, false, ""},
	} {
		o, _, err := initOptions(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}

		w := &workspace.Workspace{Root: o.Folder, Context: v1alpha1.NewContext("local", v1alpha1.ContextSpec{})}
		if err := workspace.WritePrivate(w.File(workspace.SecureBootDir, keys.UKISigningKey), []byte("old\n")); err != nil {
			t.Fatal(err)
		}

		p := &ui.Prompter{In: bufio.NewReader(strings.NewReader(tc.answers)), Out: io.Discard, TTY: tc.tty}

		c, err := askSettings(p, w, o, false)
		if err != nil {
			t.Fatal(err)
		}

		if left, _ := io.ReadAll(p.In); c.SecureBoot != tc.want || len(left) > 0 {
			t.Errorf("%q: Secure Boot %t, want %t, and not asked for %q", tc.answers, c.SecureBoot, tc.want, left)
		}
	}
}

func TestChoiceFlag(t *testing.T) {
	t.Parallel()

	_, fs, err := initOptions("--cni", "calico")
	if err == nil || !strings.Contains(err.Error(), "cilium or flannel") {
		t.Errorf("--cni calico: %v", err)
	}

	if got := fs.Lookup("cni").DefValue; got != "cilium" {
		t.Errorf("the default is %q", got)
	}
}

// The settings say which CNI by the files that install one.
func TestCNISummary(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "machineconfig"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, testdocs.ClusterPath), []byte(testdocs.Cluster("https://192.0.2.10:6443", "v1.14.7")), 0o644); err != nil {
		t.Fatal(err)
	}

	w := testkit.NewWorkspace(t, dir, "main")

	cni := func() string { return moduleFile(w, Installed(w).choice("cni")[0]) }

	if got := cni(); !strings.HasPrefix(got, "Flannel") {
		t.Errorf("no Cilium files: %s", got)
	}

	if err := os.MkdirAll(filepath.Join(dir, "bootstrap"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, "bootstrap", "10-cilium.yaml"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if got := cni(); got != "Cilium (bootstrap/10-cilium.yaml)" {
		t.Errorf("with bootstrap/10-cilium.yaml: %s", got)
	}
}

// HeimdallOS is what init writes unless told otherwise, each with its own versions.
func TestDistributionDefaults(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		args                []string
		dist, version, exts string
	}{
		{nil, distro.HeimdallOS, distro.DefaultHeimdallOSVersion, distro.DefaultHeimdallOSExtensions},
		{[]string{"--distribution", "talos"}, distro.Talos, distro.DefaultTalosVersion(), ""},
		{[]string{"--os-version", "v1.15.0-heimdall.9"}, distro.HeimdallOS, "v1.15.0-heimdall.9", distro.DefaultHeimdallOSExtensions},
		// Its name until Thyra 0.4
		{[]string{"--talos-version", "v1.15.0-heimdall.9"}, distro.HeimdallOS, "v1.15.0-heimdall.9", distro.DefaultHeimdallOSExtensions},
	} {
		o, _, err := initOptions(tc.args...)
		if err != nil {
			t.Fatal(err)
		}

		if o.distribution != tc.dist || o.talosVersion != tc.version || o.extensions != tc.exts {
			t.Errorf("%v: %s %s %s", tc.args, o.distribution, o.talosVersion, o.extensions)
		}
	}
}
