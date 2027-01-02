package setup

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/cmd/images"
	"github.com/vehagn/thyra/thyra/cmd/registry"
	"github.com/vehagn/thyra/thyra/internal/yamldoc"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/modules"
	"github.com/vehagn/thyra/thyra/modules/installerbuilder"
	"github.com/vehagn/thyra/thyra/modules/tuppr"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
	"github.com/vehagn/thyra/thyra/zot"
)

// installerModule is the module for building the installers in the cluster.
func installerModule() *modules.Module {
	m := installerbuilder.New(imageVersion())
	m.Here = func(w *workspace.Workspace) (string, bool) { return "", images.ClusterBuilds(w) }
	m.Generated = func(fluxPath string) []string { return []string{installerbuilder.Machines(fluxPath)} }
	m.Written = func(c *modules.Cluster) ([]string, error) {
		file, err := images.WriteMachineList(c.Workspace)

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

	if err := applySecret(ctx, kube, installerbuilder.Name, installerbuilder.SecretName, data); err != nil {
		return err
	}

	done(installerbuilder.Name+"/"+installerbuilder.SecretName, "the keys and the login that the cluster builds the installers with")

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

	if inv.Spec.OS.SecureBoot && !w.Has(workspace.SecureBootDir) {
		return nil, fmt.Errorf("the keys for Secure Boot aren't in %s/%s. Restore them from a backup with thyra restore", workspace.DirName, workspace.SecureBootDir)
	}

	// It signs with the same key as we do here.
	if _, _, err := keys.EnsureImageSigningKey(w.File(workspace.ImageSigningDir)); err != nil {
		return nil, err
	}

	data := map[string][]byte{}

	for _, k := range installerbuilder.Keys {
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

	if !registry.InZot(w, inv.Spec.OS.Installer) {
		data["zot-admin-password"] = nil

		if host := registry.Host(inv.Spec.OS.Installer); !hasPushLogin(w, host) {
			ui.Warn("The cluster has no login to push the installers to %s with. Add one with %s, and run %s",
				host, ui.Code("thyra os registry-login --push "+host), ui.Code("thyra os cluster-builds"))
		}
	}

	push, err := loginsIn(w.File(workspace.RegistryPush))
	if err != nil {
		return nil, err
	}

	data[installerbuilder.DockerConfig], err = dockerConfig(push)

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

// loginsIn are the logins in one of our files, by registry.
func loginsIn(file string) (map[string]zot.Login, error) {
	data, err := readIfThere(file)
	if err != nil {
		return nil, err
	}

	return registry.ParseLogins(data)
}
