package setup

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	flag "github.com/spf13/pflag"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/cmd/images"
	"github.com/vehagn/thyra/thyra/cmd/registry"
	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/internal/yamldoc"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/modules"
	"github.com/vehagn/thyra/thyra/modules/flux"
	"github.com/vehagn/thyra/thyra/modules/installer"
	"github.com/vehagn/thyra/thyra/modules/tuppr"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
	"github.com/vehagn/thyra/thyra/zot"
)

// installerModule is the module for building the installers in the cluster.
func installerModule() *modules.Module {
	m := installer.New(imageVersion())
	m.Here = images.ClusterBuilds
	m.Written = func(c *modules.Cluster) ([]string, error) {
		file, err := WriteMachineList(c.Workspace)

		return []string{file}, err
	}
	m.Kubernetes = func(ctx context.Context, b modules.Bootstrap) error {
		kube, err := b.Kubernetes()
		if err != nil {
			return err
		}

		return applyInstallerSecrets(ctx, kube, b.Workspace(), b.Done)
	}

	return m
}

// WriteMachineList tells the build in the cluster which files the machines are in, since kustomize has to
// have each by its name. It returns the file with the list, or nothing if the cluster builds no
// installers.
func WriteMachineList(w *workspace.Workspace) (string, error) {
	if !images.ClusterBuilds(w) {
		return "", nil
	}

	files, err := filepath.Glob(w.ClusterDir(render.MachinesFolder, "*.yaml"))
	if err != nil {
		return "", err
	}

	machines := installer.Machines(w.Root, flux.SyncPath(w))
	up := strings.Repeat("../", strings.Count(machines, "/"))
	list := []string{}

	for _, f := range files {
		list = append(list, up+path.Join(filepath.ToSlash(w.Path()), render.MachinesFolder, filepath.Base(f)))
	}

	type generator struct {
		Name  string   `yaml:"name"`
		Files []string `yaml:"files"`
	}

	body, err := yamldoc.Marshal(struct {
		APIVersion string      `yaml:"apiVersion"`
		Kind       string      `yaml:"kind"`
		Generators []generator `yaml:"configMapGenerator"`
	}{"kustomize.config.k8s.io/v1beta1", "Kustomization", []generator{{"machines", list}}})
	if err != nil {
		return "", err
	}

	data := append([]byte("# The machines, some of which may have extensions of their own. Thyra writes this list each time it\n"+
		"# commits a machine. If you add or remove one by hand, change it here too.\n"), body...)
	data = bytes.Replace(data, []byte("\nconfigMapGenerator:"), []byte("\n\nconfigMapGenerator:"), 1)
	file := filepath.Join(w.Root, machines)

	if old, err := os.ReadFile(file); err == nil && bytes.Equal(old, data) {
		return machines, nil
	}

	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return "", err
	}

	return machines, os.WriteFile(file, data, 0o644)
}

// sayWhatConfigLacks warns if the files that list what's in tuppr's config/ don't have the upgrade of Talos,
// since we don't write over your changes to them. talos is the file with the upgrade.
func sayWhatConfigLacks(w *workspace.Workspace, synced, talos string) error {
	folder := tuppr.ConfigFolder(synced)
	if path.Dir(talos) != folder {
		return nil
	}

	for _, x := range [][2]string{{"kustomization.yaml", path.Base(talos)}, {scaffold.FluxKustomization, installer.NameIn(w.Root, synced)}} {
		file, needs := folder+"/"+x[0], x[1]

		data, err := os.ReadFile(filepath.Join(w.Root, filepath.FromSlash(file)))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}

		if err == nil && !bytes.Contains(data, []byte(needs)) {
			ui.Warn("We left %s as it was, since you've changed it, but tuppr can't upgrade Talos until it has %s in it", file, needs)
			ui.Hint("To get a new one, delete the file and run %s again", ui.Code("thyra talos cluster-builds"))
		}
	}

	return nil
}

// buildsOverTLS checks that the cluster can push to the installer's registry. The build doesn't get the
// configs of the machines, so it can't tell that a registry goes without TLS.
func buildsOverTLS(w *workspace.Workspace, repo string) error {
	if host := registry.Host(repo); registry.PlainHTTP(w, host) {
		return fmt.Errorf("the cluster can't push the installers it builds to %s, since that registry doesn't use TLS. Give it a certificate, or keep building them here", host)
	}

	return nil
}

// askPushLogin asks for that login, unless it has it, or zot keeps the installer.
func askPushLogin(p *ui.Prompter, w *workspace.Workspace, repo string) error {
	host := registry.Host(repo)
	if registry.InZot(w, repo) || hasPushLogin(w, host) || !p.Interactive() {
		return nil
	}

	ui.Info("The cluster needs a login of its own to push the installers it builds to %s", host)

	return registry.AskPushLogin(p, w.File(workspace.RegistryPush), host)
}

// applyInstallerSecrets gives the cluster what it needs to build the installers: the keys, and a login
// that can push. tuppr gets the machines' login, to see that an installer is there.
func applyInstallerSecrets(ctx context.Context, kube kubernetes.Interface, w *workspace.Workspace, done func(what, about string)) error {
	data, err := buildSecret(w)
	if err != nil {
		return err
	}

	namespace := installer.NameIn(w.Root, flux.SyncPath(w))
	if err := applySecret(ctx, kube, namespace, installer.SecretName, data); err != nil {
		return err
	}

	done(namespace+"/"+installer.SecretName, "the keys and the login that the cluster builds the installers with")

	if !images.TupprUpgradesTalos(w) {
		return nil
	}

	pull, err := registry.Logins(w.File(workspace.RegistryAuth))
	if err != nil {
		return err
	}

	logins, err := dockerConfig(pull)
	if err != nil {
		return err
	}

	ca, err := readIfThere(w.File(workspace.CADir, keys.CACert))
	if err != nil {
		return err
	}

	if err := applySecret(ctx, kube, tuppr.Namespace, tuppr.RegistrySecret, map[string][]byte{"config.json": logins, keys.CACert: ca}); err != nil {
		return err
	}

	done(tuppr.Namespace+"/"+tuppr.RegistrySecret, "the machines' login, which tuppr looks for the installers with")

	return nil
}

// buildSecret is what the build in the cluster gets of .thyra/.
func buildSecret(w *workspace.Workspace) (map[string][]byte, error) {
	inv, err := render.LoadMachines(w.ClusterDir())
	if err != nil {
		return nil, err
	}

	if inv.Spec.Talos.SecureBoot && !w.Has(workspace.SecureBootDir) {
		return nil, fmt.Errorf("the keys for Secure Boot aren't in %s/%s. Restore them from a backup with thyra restore", workspace.DirName, workspace.SecureBootDir)
	}

	// It signs with the same key as we do here.
	if _, _, err := keys.EnsureImageSigningKey(w.File(workspace.ImageSigningDir)); err != nil {
		return nil, err
	}

	data := map[string][]byte{}

	for _, k := range installer.Keys {
		if data[k.Key], err = readIfThere(w.File(filepath.FromSlash(k.Path))); err != nil {
			return nil, err
		}
	}

	// Only what it needs of the settings here, which has no secrets, but isn't the cluster's business.
	pod := v1alpha1.ContextSpec{Repository: v1alpha1.RepositorySpec{Path: w.Path()}}
	if z := w.Context.Spec.Zot; z != nil {
		pod.Zot = &v1alpha1.ZotSpec{Address: z.Address}
	}

	if data["context.yaml"], err = yamldoc.Marshal(v1alpha1.NewContext("cluster", pod)); err != nil {
		return nil, err
	}

	if !registry.InZot(w, inv.Spec.Talos.Installer) {
		data["zot-admin-password"] = nil

		if host := registry.Host(inv.Spec.Talos.Installer); !hasPushLogin(w, host) {
			ui.Warn("The cluster has no login to push the installers to %s with. Add one with %s, and run %s",
				host, ui.Code("thyra talos registry-login --push "+host), ui.Code("thyra talos cluster-builds"))
		}
	}

	push, err := loginsIn(w.File(workspace.RegistryPush))
	if err != nil {
		return nil, err
	}

	data[installer.DockerConfig], err = dockerConfig(push)

	return data, err
}

// released is a version that has a container image of its own, unlike a build between releases.
var released = regexp.MustCompile(`^v\d+\.\d+\.\d+(-(alpha|beta|rc)\.\d+)?$`)

// imageVersion is the tag of Thyra's container image that builds installers like this Thyra does.
func imageVersion() string {
	if released.MatchString(cli.Version) {
		return cli.Version
	}

	return "main"
}

// readIfThere reads a file, and nothing if it isn't there.
func readIfThere(file string) ([]byte, error) {
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return []byte{}, nil
	}

	return data, err
}

// dockerConfig is Docker's config.json with these logins, by registry.
func dockerConfig(logins map[string]zot.Login) ([]byte, error) {
	type auth struct {
		Auth string `json:"auth"`
	}

	auths := map[string]auth{}

	for host, l := range logins {
		if host == "docker.io" {
			host = "https://index.docker.io/v1/"
		}

		auths[host] = auth{base64.StdEncoding.EncodeToString([]byte(l.Username + ":" + l.Password))}
	}

	return json.Marshal(map[string]any{"auths": auths})
}

// hasPushLogin reports whether .thyra/ has a login for the cluster to push to host with.
func hasPushLogin(w *workspace.Workspace, host string) bool {
	logins, err := loginsIn(w.File(workspace.RegistryPush))
	_, ok := logins[host]

	return err == nil && ok
}

// applySecret makes a Secret, or changes the one that's there, and its namespace.
func applySecret(ctx context.Context, kube kubernetes.Interface, namespace, name string, data map[string][]byte) error {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
	if _, err := kube.CoreV1().Namespaces().Create(ctx, ns, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: map[string]string{"app.kubernetes.io/managed-by": "thyra"}},
		Data:       data,
	}

	_, err := kube.CoreV1().Secrets(namespace).Create(ctx, secret, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		_, err = kube.CoreV1().Secrets(namespace).Update(ctx, secret, metav1.UpdateOptions{})
	}

	return err
}

// ClusterBuildsUsage is the help of thyra talos cluster-builds.
const ClusterBuildsUsage = `usage: thyra talos cluster-builds

Have the cluster build its installers. When the version of Talos or the extensions change in git,
Flux starts a build of the installers that the registry doesn't have. They're signed with the same
keys as the ones you build here, so this copies those keys to a Secret in the cluster.

Everyone who can push to the repository, or who takes over the cluster, can then get hold of the keys,
and sign an operating system that your machines trust. That's why we ask first. If you don't want that,
keep building the installers here with thyra talos installer.

You need an installer of your own (spec.talos.installer), Flux, and a registry that's always running.
Run it again if you've changed the keys, the registry, or its login.`

// CmdClusterBuilds is thyra talos cluster-builds: have a cluster that's running build its installers,
// or give it the keys again.
func CmdClusterBuilds(fs *flag.FlagSet) cli.RunIn {
	yes := fs.Bool("yes", false, "don't ask before copying the keys to the cluster")

	return func(ctx context.Context, w *workspace.Workspace, _ []string) error {
		inv, err := render.LoadInventory(w.ClusterDir())
		if err != nil {
			return err
		}

		t := inv.Spec.Talos
		if t.Installer == "" {
			return errors.New("the machines install from the Image Factory, which builds the installers for you. This is for an installer of your own (spec.talos.installer in cluster.yaml)")
		}

		if err := buildsOverTLS(w, t.Installer); err != nil {
			return err
		}

		synced := flux.SyncPath(w)
		if synced == "" {
			return fmt.Errorf("this needs Flux, which starts the builds, and there's no %s/20-flux.yaml here", scaffold.BootstrapPath(w.Path()))
		}

		ui.Section("Installer builds in the cluster")

		c := &modules.Cluster{Workspace: w, OwnInstaller: true, ClusterBuilds: true, Values: scaffold.Values{
			Name: inv.Cluster.Name, TalosVersion: t.Version, KubernetesVersion: inv.Cluster.KubernetesVersion, Distribution: t.Distribution,
			DistributionTitle: distro.MustGet(t.Distribution).Title, Installer: t.Installer, TalosPath: w.Path(), FluxPath: synced,
			SecureBoot: t.SecureBoot,
		}}
		l := NewModules(&Options{})
		asker := moduleUI{ui.NewPrompter(true), &Options{}}

		// Only the first time: after that, the cluster has the keys already.
		if !images.ClusterBuilds(w) {
			installer.Warn(asker, t.SecureBoot)

			p := ui.NewPrompter(*yes)
			if !*yes && !p.Interactive() {
				return errors.New("this copies the keys to the cluster, so it needs a yes from you. Run it in a terminal, or add --yes")
			}

			if ok, err := p.YesNo("Copy the keys to the cluster?", *yes); err != nil {
				return err
			} else if !ok {
				ui.Info("Nothing has changed")

				return nil
			}
		}

		var written []string

		for _, m := range l {
			if m.Name != installer.Name && (m.Name != "tuppr" || !Installed(w).has("tuppr")) {
				continue
			}

			// Until now it only upgraded Kubernetes. Without changes of yours, the files that list what's in
			// config/ can be written again, with Talos in them too.
			if m.Name == "tuppr" {
				before := *c
				before.ClusterBuilds = false

				if err := m.Setup(asker, &before); err != nil {
					return err
				}

				if err := scaffold.RemoveUnchanged(w.Root, c.Values, m.Part(), tuppr.ConfigFolder(synced)+"/kustomization.yaml",
					tuppr.ConfigFolder(synced)+"/"+scaffold.FluxKustomization); err != nil {
					return err
				}
			}

			if err := m.Setup(asker, c); err != nil {
				return err
			}

			files, err := scaffold.WriteParts(w.Root, c.Values, m.Part())
			if err != nil {
				return err
			}

			written = append(written, files...)
		}

		if _, err := WriteMachineList(w); err != nil {
			return err
		}

		ui.FileTree(written)

		talos, err := tuppr.TalosFile(w.Root, synced)
		if err != nil {
			return err
		}

		// That file is from before tuppr had to look for installers: it has no login for a private registry,
		// and tuppr before 0.5.17 can't handle a port in the registry's address.
		if chart := tuppr.ChartFile(synced); slices.Contains(written, talos) && !slices.Contains(written, chart) {
			ui.Warn("We left %s as it was, but that tuppr may be too old to upgrade Talos, or have no login for the registry", chart)
			ui.Hint("To get a new one, delete the file and run %s again", ui.Code("thyra talos cluster-builds"))
		}

		if err := sayWhatConfigLacks(w, synced, talos); err != nil {
			return err
		}

		if err := askPushLogin(ui.NewPrompter(false), w, t.Installer); err != nil {
			return err
		}

		bundle, err := w.Bundle()
		if err != nil {
			return err
		}

		kube, err := rollout.AdminKube(bundle, inv.Cluster.Endpoint)
		if err != nil {
			return err
		}

		if err := applyInstallerSecrets(ctx, kube, w, ui.Item); err != nil {
			return fmt.Errorf("couldn't give the cluster the keys (%w). Once it answers, run thyra talos cluster-builds again", err)
		}

		if len(written) > 0 {
			ui.Box("Next", "Commit and push "+scaffold.InfrastructurePath(synced, "")+"/ and "+synced+"/.",
				"Flux then starts the first build, which has nothing to do if the installer is already there.")
		}

		return nil
	}
}

// loginsIn are the logins in one of our files, by registry.
func loginsIn(file string) (map[string]zot.Login, error) {
	data, err := readIfThere(file)
	if err != nil {
		return nil, err
	}

	return registry.ParseLogins(data)
}
