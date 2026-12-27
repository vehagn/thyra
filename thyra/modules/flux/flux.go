// Package flux is the module for Flux, which the Flux Operator installs and keeps up to date.
package flux

import (
	"context"
	"embed"
	"errors"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	flag "github.com/spf13/pflag"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/vehagn/thyra/thyra/modules"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/workspace"
)

//go:embed files
var files embed.FS

// OperatorVersion is what the install Job installs.
// renovate: datasource=github-releases depName=controlplaneio-fluxcd/flux-operator
const OperatorVersion = "v0.65.0"

// namespace is Flux's, and the name of the Secret that it reads a private repository with.
const namespace = "flux-system"

type data struct {
	OperatorVersion string
	// URL and Branch are what it syncs.
	URL, Branch string
	// PullSecret names the Secret with read access to a private repository.
	PullSecret string
}

// New is the module.
func New() *modules.Module {
	content, _ := fs.Sub(files, "files")
	folder, d := "", &data{OperatorVersion: OperatorVersion}

	return &modules.Module{
		Name: "flux", Title: "Flux (the Flux Operator)", Stage: modules.Addons,
		Flag:  "flux-operator",
		Usage: "add the Flux Operator and a FluxInstance that syncs --flux-path",
		Flags: func(fs *flag.FlagSet) {
			fs.StringVar(&folder, "flux-path", folder, "the folder Flux syncs, with infrastructure/ next to its clusters/ (default: clusters/<name>)")
		},
		Question: func(c *modules.Cluster) (string, bool) {
			return "Add the Flux Operator? (Flux then syncs " + path(folder, c) + "/)", false
		},
		Setup: func(ui modules.UI, c *modules.Cluster) error {
			c.FluxPath, d.Branch = path(folder, c), c.Workspace.Branch()

			return d.setURL(ui, c)
		},
		Summary: func(c *modules.Cluster) string { return "Flux, which syncs " + c.FluxPath + "/ from " + d.URL },
		Files:   content, Data: d,
		Kubernetes: pullSecret,
		// It pulls the repository from origin, so not before the commit is there.
		Ready: func(b modules.Bootstrap) (bool, error) { return b.Pushed("Flux") },
	}
}

func path(folder string, c *modules.Cluster) string {
	if folder == "" {
		return "clusters/" + c.Name
	}

	return folder
}

func (d *data) setURL(ui modules.UI, c *modules.Cluster) error {
	from := c.Workspace.Context.Spec.Repository.URL
	if from == "" {
		if ui.Interactive() {
			ui.Hint("Flux pulls the repository from a remote, and this one has none yet. Once you've made one, add it")
			ui.Hint("with git remote add origin <url>")
		}

		var err error
		if from, err = ui.Ask("Where can Flux pull the repository from? (e.g. https://github.com/<you>/<repository>)", "", func(v string) error {
			if v == "" {
				return errors.New("Flux needs to know where it can pull the repository from. Add a remote (origin), or set --repo-url")
			}

			return nil
		}); err != nil {
			return err
		}
	}

	if d.URL = URL(from); d.URL != from {
		ui.Info("Flux will pull from %s instead of %s. If the repository is private, Flux needs a token for that", d.URL, from)
	}

	d.PullSecret = ""
	if c.Workspace.Has(workspace.RepoToken) || os.Getenv("THYRA_REPO_TOKEN") != "" {
		d.PullSecret = namespace
	}

	return nil
}

// SyncPath is the folder that Flux syncs in a repository, by the FluxInstance that bootstrap/ starts
// it with. Empty without one.
func SyncPath(w *workspace.Workspace) string {
	data, err := os.ReadFile(filepath.Join(w.Root, scaffold.BootstrapPath(w.Path()), "20-flux.yaml"))
	if err != nil {
		return ""
	}

	if m := syncPath.FindSubmatch(data); m != nil {
		return string(m[1])
	}

	return ""
}

var syncPath = regexp.MustCompile(`(?m)^\s+path: (\S+)$`)

// pullSecret gives Flux read access to a private repository: the Secret its FluxInstance names,
// from .thyra/repo-token. Nothing to do without that.
func pullSecret(ctx context.Context, b modules.Bootstrap) error {
	token, err := b.Workspace().ReadSecret(workspace.RepoToken)
	if errors.Is(err, os.ErrNotExist) || err == nil && token == "" {
		return nil
	}

	if err != nil {
		return err
	}

	kube, err := b.Kubernetes()
	if err != nil {
		return err
	}

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
	if _, err := kube.CoreV1().Namespaces().Create(ctx, ns, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}

	user := os.Getenv("THYRA_REPO_USER")
	if user == "" {
		user = "git"
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: namespace, Namespace: namespace},
		StringData: map[string]string{"username": user, "password": token},
	}

	_, err = kube.CoreV1().Secrets(namespace).Create(ctx, secret, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		_, err = kube.CoreV1().Secrets(namespace).Update(ctx, secret, metav1.UpdateOptions{})
	}

	if err == nil {
		b.Done(namespace+"/"+namespace, "Flux's read access to the repository (from .thyra/repo-token)")
	}

	return err
}

// URL is the address Flux fetches a repository from. Flux takes only http(s):// and
// ssh:// URLs, never git's scp-like git@host:owner/repo, and over SSH it needs a deploy
// key Thyra doesn't make. The pull secret Thyra writes is a token, which is https: so an
// SSH remote becomes https://host/owner/repo.
func URL(remote string) string {
	remote = strings.TrimSpace(remote)

	var host, path string

	switch {
	case strings.HasPrefix(remote, "http://"), strings.HasPrefix(remote, "https://"):
		return remote
	case strings.Contains(remote, "://"):
		u, err := url.Parse(remote)
		if err != nil || (u.Scheme != "ssh" && u.Scheme != "git+ssh" && u.Scheme != "git") {
			return remote
		}

		host, path = u.Hostname(), u.Path
	default:
		// [user@]host:path, as long as no slash comes before the colon (git's rule).
		i := strings.Index(remote, ":")
		if i < 0 || strings.Contains(remote[:i], "/") {
			return remote
		}

		host, path = remote[:i], remote[i+1:]
		if at := strings.LastIndex(host, "@"); at >= 0 {
			host = host[at+1:]
		}
	}

	if host == "" || path == "" {
		return remote
	}

	return "https://" + host + "/" + strings.TrimPrefix(path, "/")
}
