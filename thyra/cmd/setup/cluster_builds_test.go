package setup

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/cmd/images"
	"github.com/vehagn/thyra/thyra/cmd/registry"
	"github.com/vehagn/thyra/thyra/internal/testkit"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/modules"
	"github.com/vehagn/thyra/thyra/modules/installer"
	"github.com/vehagn/thyra/thyra/modules/tuppr"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// buildingCluster is a repository whose cluster builds its installers, with Secure Boot.
func buildingCluster(t *testing.T, args ...string) *workspace.Workspace {
	t.Helper()

	o, _, err := initOptions(append(append([]string{
		"--yes", "--name", "home", "--secure-boot", "--thyra-url", "https://192.0.2.5:8443", "--flux-operator",
		"--repo-url", "https://git.example.com/home.git", "--build-in-cluster", "--tuppr",
	}, args...), t.TempDir())...)
	if err != nil {
		t.Fatal(err)
	}

	w, err := workspace.Create(o.Folder, v1alpha1.NewContext("local", v1alpha1.ContextSpec{
		Repository: v1alpha1.RepositorySpec{URL: o.repoURL, Branch: "main", Path: o.Path}, Thyra: v1alpha1.ThyraSpec{URL: o.thyraURL},
	}))
	if err != nil {
		t.Fatal(err)
	}

	p := &ui.Prompter{Yes: true}

	c, err := askSettings(p, w, o, true)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := writeSettings(p, w, o, c); err != nil {
		t.Fatal(err)
	}

	if err := keys.SecureBootKeys(w.File(workspace.SecureBootDir), "test"); err != nil {
		t.Fatal(err)
	}

	return w
}

func readFile(t *testing.T, elem ...string) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(elem...))
	if err != nil {
		t.Fatal(err)
	}

	return string(data)
}

// The Secret has to be a .thyra/ that thyra os installer can use, from files alone.
func TestBuildInCluster(t *testing.T) {
	w := buildingCluster(t, "--installer", "registry.example.com/talos")
	if got := readFile(t, filepath.Join(w.Root, "clusters/home/README.md")); !strings.Contains(got, "Flux only uses `machineconfig/` for the installer") {
		t.Errorf("Flux's README:\n%s", got)
	}

	if !images.ClusterBuilds(w) || !images.TupprUpgradesTalos(w) || !Installed(w).has(installer.Name) {
		t.Fatal("the cluster doesn't build its installers, or tuppr doesn't upgrade to them")
	}

	// The machines also use the logins that you have for all your clusters, so tuppr has to as well.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	for file, login := range map[string]string{w.File(workspace.RegistryPush): "robot", registry.UserLogins(): "reader"} {
		if err := registry.SaveLogin(file, "registry.example.com", login, "hunter2"); err != nil {
			t.Fatal(err)
		}
	}

	kube := fake.NewClientset()

	// Twice, since you do it again when the keys have changed.
	for range 2 {
		if err := applyInstallerSecrets(t.Context(), kube, w, func(string, string) {}); err != nil {
			t.Fatal(err)
		}
	}

	secret := func(namespace, name string) *corev1.Secret {
		s, err := kube.CoreV1().Secrets(namespace).Get(t.Context(), name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}

		return s
	}

	s := secret(installer.Name, installer.SecretName)
	pod := t.TempDir()

	for _, k := range installer.Keys {
		data, ok := s.Data[k.Key]
		if !ok {
			t.Errorf("no %s, so the pod wouldn't start", k.Key)
		}

		if err := workspace.WritePrivate(filepath.Join(pod, workspace.DirName, k.Path), data); err != nil {
			t.Fatal(err)
		}
	}

	in, err := workspace.Open(pod)
	if err != nil {
		t.Fatal(err)
	}

	if in.Path() != w.Path() || in.Context.Spec.Repository.URL != "" || in.Context.Spec.Thyra.URL != "" {
		t.Errorf("the settings in the pod: %+v", in.Context.Spec)
	}

	for _, f := range []string{"uki-signing-key.pem", "uki-signing-cert.pem", "pcr-signing-key.pem"} {
		if want := readFile(t, w.File(workspace.SecureBootDir, f)); want == "" || readFile(t, in.File(workspace.SecureBootDir, f)) != want || string(s.Data[f]) != want {
			t.Errorf("%s isn't the one in .thyra/", f)
		}
	}

	// The folder is read-only there, so nothing may be written.
	if err := os.Chmod(in.File(workspace.ImageSigningDir, keys.ImageSigningPub), 0o400); err != nil {
		t.Fatal(err)
	}

	before, _ := os.Stat(in.File(workspace.ImageSigningDir, keys.ImageSigningPub))

	key, made, err := keys.EnsureImageSigningKey(in.File(workspace.ImageSigningDir))
	if err != nil || made {
		t.Errorf("made another key to sign with: %t, %v", made, err)
	}

	if after, _ := os.Stat(in.File(workspace.ImageSigningDir, keys.ImageSigningPub)); !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
		t.Error("it wrote the public key again")
	}

	if own, _, err := keys.EnsureImageSigningKey(w.File(workspace.ImageSigningDir)); err != nil || !own.Equal(key) {
		t.Errorf("it signs with another key than we do: %v", err)
	}

	// The build can push, and tuppr can only read.
	for _, x := range []struct {
		data []byte
		want string
	}{
		{s.Data[installer.DockerConfig], "cm9ib3Q6aHVudGVyMg=="},
		{secret(tuppr.Namespace, tuppr.RegistrySecret).Data["config.json"], "cmVhZGVyOmh1bnRlcjI="},
	} {
		var cfg struct {
			Auths map[string]struct{ Auth string }
		}
		if err := json.Unmarshal(x.data, &cfg); err != nil || len(cfg.Auths) != 1 || cfg.Auths["registry.example.com"].Auth != x.want {
			t.Errorf("logins %s, %v", x.data, err)
		}
	}
}

// With the installer in zot, the build gets zot's own login, and tuppr the machines'.
func TestBuildInClusterWithZot(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	w := buildingCluster(t, "--zot", "nas.example.com")
	if !images.ClusterBuilds(w) || !images.TupprUpgradesTalos(w) || !workspace.Exists(filepath.Join(w.Root, "infrastructure/tuppr/config/os-upgrade.yaml")) {
		t.Fatal("the cluster doesn't build its installers, or tuppr doesn't upgrade to them")
	}

	data, err := buildSecret(w)
	if err != nil {
		t.Fatal(err)
	}

	if string(data["zot-admin-password"]) != readFile(t, w.File(workspace.ZotDir, "admin-password")) || !strings.Contains(string(data["context.yaml"]), "nas.example.com:5443") {
		t.Errorf("the build can't push to zot: %s", data["context.yaml"])
	}

	kube := fake.NewClientset()
	if err := applyInstallerSecrets(t.Context(), kube, w, func(string, string) {}); err != nil {
		t.Fatal(err)
	}

	s, err := kube.CoreV1().Secrets(tuppr.Namespace).Get(t.Context(), tuppr.RegistrySecret, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}

	pw, err := w.ReadSecret(filepath.Join(workspace.ZotDir, "machine-password"))
	if err != nil {
		t.Fatal(err)
	}

	login := base64.StdEncoding.EncodeToString([]byte("talos:" + pw))
	if want := `{"auths":{"nas.example.com:5443":{"auth":"` + login + `"}}}`; string(s.Data["config.json"]) != want || string(s.Data[keys.CACert]) != readFile(t, w.File(workspace.CADir, keys.CACert)) {
		t.Errorf("tuppr can't look for installers in zot: %s", s.Data["config.json"])
	}

	if fix := images.InstallerFix(w, "x"); !strings.Contains(fix, "The cluster builds it") {
		t.Error(fix)
	}
}

// kustomize needs every file by its name, so the list follows the machines.
func TestListMachines(t *testing.T) {
	t.Parallel()

	w := buildingCluster(t, "--installer", "registry.example.com/talos")
	list := func() string {
		if _, err := images.WriteMachineList(w); err != nil {
			t.Fatal(err)
		}

		return readFile(t, w.Root, installer.Machines(w.Root, "clusters/home"))
	}

	if got := list(); !strings.Contains(got, "files: []") {
		t.Errorf("without machines:\n%s", got)
	}

	for _, n := range []string{"node-2", "node-1"} {
		if err := os.WriteFile(w.ClusterDir(render.MachinesFolder, n+".yaml"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	got := list()
	for _, n := range []string{"node-1", "node-2"} {
		file := "../../../machineconfig/machines/" + n + ".yaml"
		if !strings.Contains(got, "- "+file+"\n") || !workspace.Exists(filepath.Join(w.Root, filepath.Dir(installer.Machines(w.Root, "clusters/home")), file)) {
			t.Errorf("no %s:\n%s", file, got)
		}
	}

	if strings.Contains(got, "README") {
		t.Errorf("not only machines:\n%s", got)
	}

	// A class only if it has a Class. One that was written by hand isn't in the list until we've written that again.
	for _, f := range []string{"gpu/class.yaml", "gpu/install.yaml", "big/install.yaml"} {
		file := w.ClusterDir(render.ClassesFolder, f)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(file, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if fix := images.InstallerFix(w, "x"); !strings.Contains(fix, "doesn't have the class gpu. Run thyra os cluster-builds to add it") {
		t.Error(fix)
	}

	if got := list(); !strings.Contains(got, "- class.gpu.yaml=../../../machineconfig/classes/gpu/class.yaml\n") || strings.Contains(got, "big") || strings.Contains(got, "install") {
		t.Errorf("the classes:\n%s", got)
	}

	if fix := images.InstallerFix(w, "x"); !strings.Contains(fix, "The cluster builds it") {
		t.Error(fix)
	}

	// Not in a repository that has no use for it.
	other := &workspace.Workspace{Root: t.TempDir(), Context: w.Context}
	if file, err := images.WriteMachineList(other); file != "" || err != nil || workspace.Exists(filepath.Join(other.Root, installer.Machines(w.Root, "clusters/home"))) {
		t.Errorf("wrote %q, %v", file, err)
	}
}

// It's only for those who have an installer of their own, and Flux to start the builds.
func TestBuildInClusterNeeds(t *testing.T) {
	t.Parallel()

	for want, args := range map[string][]string{
		"needs Flux":        {"--secure-boot"},
		"the Image Factory": {"--distribution", "talos", "--flux-operator", "--repo-url", "https://git.example.com/home.git"},
	} {
		o, _, err := initOptions(append(append([]string{"--yes", "--build-in-cluster"}, args...), t.TempDir())...)
		if err != nil {
			t.Fatal(err)
		}

		w := &workspace.Workspace{Root: o.Folder, Context: v1alpha1.NewContext("local", v1alpha1.ContextSpec{
			Repository: v1alpha1.RepositorySpec{URL: o.repoURL, Branch: "main"},
		})}
		if _, err := askSettings(&ui.Prompter{Yes: true}, w, o, false); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: %v", args, err)
		}
	}
}

// The keys only leave .thyra/ after a yes, from someone who has heard what comes with it.
func TestBuildInClusterAsks(t *testing.T) {
	var asked strings.Builder

	said := testkit.CaptureUI(t)
	w := buildingCluster(t, "--installer", "registry.example.com/talos", "--build-in-cluster=false")
	t.Chdir(w.Root)

	if images.ClusterBuilds(w) || strings.Contains(said.String(), "get hold of the keys") {
		t.Errorf("it isn't optional:\n%s", said.String())
	}

	if err := testkit.Run(CmdClusterBuilds); err == nil || !strings.Contains(err.Error(), "needs a yes from you") || images.ClusterBuilds(w) {
		t.Errorf("went on without a yes: %v", err)
	}

	if !strings.Contains(said.String(), "firmware of every machine") {
		t.Errorf("doesn't say what may happen:\n%s", said.String())
	}

	for name, x := range map[string]struct {
		secureBoot bool
		answer     string
		on         bool
	}{"enter": {true, "\n", false}, "yes": {false, "y\n", true}} {
		said.Reset()

		o := &Options{}
		m := installerModule()
		c := &modules.Cluster{OwnInstaller: true, Values: scaffold.Values{FluxPath: "clusters/home", SecureBoot: x.secureBoot, Distribution: "talos"}}
		p := &ui.Prompter{In: bufio.NewReader(strings.NewReader(x.answer)), Out: &asked, TTY: true}

		on, err := m.Ask(moduleUI{p, o}, c, false)
		if err != nil || on != x.on {
			t.Errorf("%s: %t, %v", name, on, err)
		}

		if err := m.Setup(moduleUI{p, o}, c); err != nil {
			t.Fatal(err)
		}

		if n := strings.Count(said.String(), "get hold of the keys"); n != 1 || strings.Contains(said.String(), "firmware") != x.secureBoot {
			t.Errorf("%s: said it %d times:\n%s", name, n, said.String())
		}
	}
}

// A cluster that has tuppr already keeps the file with its version and settings, which may not do for
// Talos, so we have to say so. Without the file, it gets what a new cluster does.
func TestBuildInClusterKeepsTuppr(t *testing.T) {
	w := buildingCluster(t, "--installer", "registry.example.com:5000/talos", "--build-in-cluster=false")
	t.Chdir(w.Root)

	chart := filepath.Join(w.Root, tuppr.ChartFile("clusters/home"))
	before := readFile(t, chart)
	said := testkit.CaptureUI(t)

	// There's no cluster to give the keys to, so it stops once the files are there.
	run := func() string {
		said.Reset()

		if err := testkit.Run(CmdClusterBuilds, "--yes"); err == nil {
			t.Fatal("gave the keys to a cluster that isn't there")
		}

		return said.String()
	}

	if got := run(); !images.TupprUpgradesTalos(w) || readFile(t, chart) != before || !strings.Contains(got, "delete the file") {
		t.Errorf("tuppr upgrades Talos with a file that's\n%s\nand Thyra said\n%s", readFile(t, chart), got)
	}

	if err := os.Remove(chart); err != nil {
		t.Fatal(err)
	}

	if got := run(); !strings.Contains(readFile(t, chart), "DOCKER_CONFIG") || strings.Contains(got, "delete the file") {
		t.Errorf("tuppr's new file is\n%s\nand Thyra said\n%s", readFile(t, chart), got)
	}
}

// A repository from before config/ keeps its upgrades where they are, and so does one where you've moved
// them, since tuppr can't have two of them. What's in config/ gets Talos if you haven't changed it.
func TestBuildInClusterUpgrades(t *testing.T) {
	const (
		folder     = "infrastructure/tuppr/config/"
		kubernetes = folder + "kubernetes-upgrade.yaml"
		talos      = folder + "os-upgrade.yaml"
		list       = folder + "kustomization.yaml"
		flux       = folder + "flux-ks.yaml"
	)

	for name, x := range map[string]struct {
		change func(t *testing.T, root string)
		talos  string
		// has and lacks are what's in the list and in flux-ks.yaml after it.
		has, lacks []string
		warns      bool
	}{
		"as init wrote it": {talos: talos, has: []string{"- kubernetes-upgrade.yaml", "- os-upgrade.yaml", "- name: installer-builder"}},
		"changed": {
			change: func(t *testing.T, root string) {
				write(t, filepath.Join(root, list), "# Mine\n"+readFile(t, root, list))
			},
			talos: talos, has: []string{"# Mine", "- name: installer-builder"}, lacks: []string{"os-upgrade.yaml"}, warns: true,
		},
		"Kubernetes elsewhere": {
			change: func(t *testing.T, root string) {
				move(t, root, kubernetes, "infrastructure/tuppr/upgrades/kubernetes-upgrade.yaml")
				remove(t, root, list, flux)
			},
			talos: talos, has: []string{"- os-upgrade.yaml"}, lacks: []string{"kubernetes-upgrade.yaml", "version of Kubernetes"},
		},
		"both elsewhere": {
			change: func(t *testing.T, root string) {
				move(t, root, kubernetes, "clusters/home/tuppr/kubernetes-upgrade.yaml")
				remove(t, root, list, flux)
				write(t, filepath.Join(root, "infrastructure/tuppr/talos/talos-upgrade.yaml"), "kind: TalosUpgrade\n")
			},
			talos: "infrastructure/tuppr/talos/talos-upgrade.yaml",
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := buildingCluster(t, "--installer", "registry.example.com/talos", "--build-in-cluster=false")
			t.Chdir(w.Root)

			if images.TupprUpgradesTalos(w) || strings.Contains(readFile(t, w.Root, list)+readFile(t, w.Root, flux), "nstaller") {
				t.Fatal("tuppr upgrades Talos without builds in the cluster")
			}

			if x.change != nil {
				x.change(t, w.Root)
			}

			said := testkit.CaptureUI(t)

			// There's no cluster to give the keys to, so it stops once the files are there.
			for range 2 {
				if err := testkit.Run(CmdClusterBuilds, "--yes"); err == nil {
					t.Fatal("gave the keys to a cluster that isn't there")
				}
			}

			if file, err := tuppr.TalosFile(w.Root, "clusters/home"); file != x.talos || err != nil || !images.TupprUpgradesTalos(w) {
				t.Errorf("the upgrade of Talos is in %q, want %q (%v)", file, x.talos, err)
			}

			if got := strings.Contains(said.String(), "since you've changed it"); got != x.warns {
				t.Errorf("warns: %v, want %v:\n%s", got, x.warns, said)
			}

			if x.has == nil {
				if workspace.Exists(filepath.Join(w.Root, folder)) {
					t.Error("there's a config/ with nothing to do")
				}

				return
			}

			got := readFile(t, w.Root, list) + readFile(t, w.Root, flux)

			for _, want := range x.has {
				if !strings.Contains(got, want) {
					t.Errorf("no %q in\n%s", want, got)
				}
			}

			for _, no := range x.lacks {
				if strings.Contains(got, no) {
					t.Errorf("%q in\n%s", no, got)
				}
			}
		})
	}
}

// A repository that calls the build talos-installer keeps it, and tuppr waits for that one.
func TestBuildInClusterOldName(t *testing.T) {
	w := buildingCluster(t, "--installer", "registry.example.com/talos", "--build-in-cluster=false")
	t.Chdir(w.Root)

	job := filepath.Join(w.Root, "infrastructure/talos-installer/job.yaml")
	write(t, job, "kind: Job\n")

	if err := testkit.Run(CmdClusterBuilds, "--yes"); err == nil {
		t.Fatal("gave the keys to a cluster that isn't there")
	}

	if workspace.Exists(filepath.Join(w.Root, "infrastructure", installer.Name)) || readFile(t, job) != "kind: Job\n" || !images.ClusterBuilds(w) {
		t.Error("there are two builds")
	}

	if file, err := images.WriteMachineList(w); err != nil || file != "infrastructure/talos-installer/machines/kustomization.yaml" {
		t.Errorf("the list is in %q, %v", file, err)
	}

	if got := readFile(t, w.Root, "infrastructure/tuppr/config/flux-ks.yaml"); !strings.Contains(got, "- name: talos-installer\n") {
		t.Errorf("tuppr doesn't wait for the build:\n%s", got)
	}

	if _, applied := initDocuments(w); !slices.Contains(applied, "infrastructure/talos-installer/job.yaml") {
		t.Errorf("a reset leaves the old build: %v", applied)
	}
}

func write(t *testing.T, file, data string) {
	t.Helper()

	if err := workspace.WritePrivate(file, []byte(data)); err != nil {
		t.Fatal(err)
	}
}

// move moves a file in root, with its folder if that's empty after it.
func move(t *testing.T, root, from, to string) {
	t.Helper()
	write(t, filepath.Join(root, to), readFile(t, root, from))
	remove(t, root, from)
}

func remove(t *testing.T, root string, files ...string) {
	t.Helper()

	for _, f := range files {
		if err := os.Remove(filepath.Join(root, f)); err != nil {
			t.Fatal(err)
		}

		for dir := filepath.Dir(f); os.Remove(filepath.Join(root, dir)) == nil; {
			dir = filepath.Dir(dir)
		}
	}
}

func TestImageVersion(t *testing.T) {
	was := cli.Version
	defer func() { cli.Version = was }()

	for v, want := range map[string]string{
		"dev": "main", "v0.2.0": "v0.2.0", "v0.2.0-rc.1": "v0.2.0-rc.1", "v0.2.0-5-g0123abc": "main", "dev-0123456789ab": "main",
	} {
		if cli.Version = v; imageVersion() != want {
			t.Errorf("%s: %s, want %s", v, imageVersion(), want)
		}
	}
}

// The login that pushes is the cluster's only, so the machines never get it.
func TestRegistryLoginPush(t *testing.T) {
	w := buildingCluster(t, "--installer", "registry.example.com/talos")
	t.Chdir(w.Root)

	in, out, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	stdin := os.Stdin
	os.Stdin = in

	defer func() { os.Stdin = stdin }()

	if _, err := out.WriteString("hunter2\n"); err != nil {
		t.Fatal(err)
	}

	out.Close()

	if err := testkit.Run(registry.CmdLogin, "--push", "--username", "robot", "--password-stdin", "registry.example.com"); err != nil {
		t.Fatal(err)
	}

	if l, err := loginsIn(w.File(workspace.RegistryPush)); err != nil || l["registry.example.com"].Username != "robot" || l["registry.example.com"].Password != "hunter2" {
		t.Errorf("logins %v, %v", l, err)
	}

	if workspace.Exists(w.File(workspace.RegistryAuth)) {
		t.Error("the machines got the login that pushes")
	}

	if err := testkit.Run(registry.CmdLogin, "--push", "--user", "registry.example.com"); err == nil {
		t.Error("--push and --user go together")
	}
}

// The build in the cluster can't tell that a registry goes without TLS, so it's turned down here.
func TestBuildNeedsTLS(t *testing.T) {
	t.Parallel()

	w := buildingCluster(t, "--installer", "registry.lan:5000/talos")
	if err := buildsOverTLS(w, "registry.lan:5000/talos"); err != nil {
		t.Fatal(err)
	}

	mirror := "apiVersion: v1alpha1\nkind: RegistryMirrorConfig\nname: registry.lan:5000\nendpoints: [{url: 'http://registry.lan:5000'}]\n"
	if err := os.WriteFile(w.ClusterDir("common", "registry.yaml"), []byte(mirror), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := buildsOverTLS(w, "registry.lan:5000/talos"); err == nil || !strings.Contains(err.Error(), "doesn't use TLS") {
		t.Errorf("err %v", err)
	}
}

// With a folder for each tool, bootstrap/ and infrastructure/ go along, and everything that points at
// a file still finds it. What Flux syncs may be a list of yours already.
func TestFolderPerTool(t *testing.T) {
	t.Parallel()

	w := buildingCluster(t, "--installer", "registry.example.com/talos", "--path", "thyra/machineconfig", "--flux-path", "flux/clusters/home")
	if !images.ClusterBuilds(w) || !images.TupprUpgradesTalos(w) || !Installed(w).has("flux") {
		t.Fatal("Thyra doesn't find its own files")
	}

	if err := os.WriteFile(w.ClusterDir(render.MachinesFolder, "node-1.yaml"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := images.WriteMachineList(w); err != nil {
		t.Fatal(err)
	}

	for _, gone := range []string{"bootstrap", "infrastructure", "clusters", "machineconfig"} {
		if workspace.Exists(filepath.Join(w.Root, gone)) {
			t.Errorf("%s/ is at the root", gone)
		}
	}

	upwards, kustomization := regexp.MustCompile(`(?m)^\s+- (\.\./\S+)$`), regexp.MustCompile(`(?m)^  path: (\S+)$`)
	seen := 0

	for _, file := range there(t, w.Root) {
		if !strings.HasPrefix(file, "flux/") {
			continue
		}

		from := map[string]*regexp.Regexp{filepath.Dir(filepath.Join(w.Root, file)): upwards}
		if filepath.Base(file) == scaffold.FluxKustomization {
			from[w.Root] = kustomization
		}

		for dir, re := range from {
			for _, m := range re.FindAllStringSubmatch(readFile(t, w.Root, file), -1) {
				if seen++; !workspace.Exists(filepath.Join(dir, m[1])) {
					t.Errorf("%s points at %s, which isn't there", file, m[1])
				}
			}
		}
	}

	if seen < 10 {
		t.Errorf("only %d files are pointed at", seen)
	}

	own, applied := initDocuments(w)
	if !slices.Equal(own, []string{"thyra/machineconfig", "thyra/cluster.yaml", "thyra/bootstrap"}) || !slices.Contains(applied, "flux/infrastructure/tuppr/controller/tuppr.yaml") {
		t.Errorf("starting over moves %v and %v", own, applied)
	}
}
