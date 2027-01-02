// Package flux is the module for Flux, which the Flux Operator installs and keeps up to date.
package flux

import (
	"cmp"
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path"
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

// OperatorVersion is what the install Job installs, and the version of the chart that Flux takes over with.
// renovate: datasource=github-releases depName=controlplaneio-fluxcd/flux-operator
const OperatorVersion = "v0.66.0"

// namespace is Flux's, and the name of the Secret that it reads a private repository with.
const namespace = "flux-system"

type data struct {
	OperatorVersion, ChartVersion string
	// URL and Branch are what it syncs.
	URL, Branch string
	// PullSecret names the Secret with its SSH key, or with the token for a private repository.
	PullSecret string

	cluster *modules.Cluster
}

// ClusterBuilds says that Flux also reads the machines' folder. The module that decides comes after this one.
func (d *data) ClusterBuilds() bool { return d.cluster != nil && d.cluster.ClusterBuilds }

// New is the module.
func New() *modules.Module {
	content, _ := fs.Sub(files, "files")
	// The folder is --flux-path, and answer what you typed instead of the default.
	folder, answer, d := "", "", &data{OperatorVersion: OperatorVersion, ChartVersion: strings.TrimPrefix(OperatorVersion, "v")}
	key := &keyChoice{}

	return &modules.Module{
		Name: "flux", Title: "Flux (the Flux Operator)", Stage: modules.Addons,
		Flag:  "flux-operator",
		Usage: "add the Flux Operator and a FluxInstance that syncs --flux-path",
		Flags: func(fs *flag.FlagSet) {
			fs.StringVar(&folder, "flux-path", folder, "the folder Flux syncs, with infrastructure/ next to its clusters/ (default: clusters/<name>)")
			fs.BoolVar(&key.on, "flux-ssh-key", key.on, "create an SSH key for Flux, which you add to the repository as a deploy key. Flux otherwise pulls over HTTPS")
		},
		Question: func(c *modules.Cluster) (string, bool) {
			if folder != "" {
				return "Add the Flux Operator? (Flux then syncs " + folder + "/)", false
			}

			return "Add the Flux Operator? (Flux then applies what's in a folder in the repository)", false
		},
		Setup: func(ui modules.UI, c *modules.Cluster) error {
			if folder == "" {
				var err error
				if answer, err = askFolder(ui, c, answer); err != nil {
					return err
				}
			} else if err := checkFolder(folder, c); err != nil {
				return fmt.Errorf("--flux-path: %w", err)
			}

			c.FluxPath, d.Branch = cmp.Or(folder, answer, defaultFolder(c)), c.Workspace.Branch()

			d.cluster = c

			return d.setURL(ui, c, key)
		},
		Summary: func(c *modules.Cluster) string { return "Flux, which syncs " + c.FluxPath + "/ from " + d.URL },
		Files:   content, Data: d,
		Secrets:    makeKey,
		Kubernetes: pullSecret,
		// It pulls the repository from origin, so not before the commit is there.
		Ready: func(b modules.Bootstrap) (bool, error) {
			if ok, err := b.Pushed("Flux"); !ok || err != nil {
				return false, err
			}

			return keyReady(b)
		},
	}
}

// keyChoice is whether Flux gets an SSH key, and if you've answered that.
type keyChoice struct{ on, asked bool }

// ask asks for it if your own remote is over SSH, and you haven't given Flux a token.
func (k *keyChoice) ask(ui modules.UI, c *modules.Cluster, from string, token bool) (err error) {
	to := SSHURL(from)

	if ui.Given("flux-ssh-key") {
		if k.on && to == "" {
			return fmt.Errorf("--flux-ssh-key needs a repository that Flux can reach over SSH, e.g. git@github.com:<you>/<repository>.git, and not %s", from)
		}

		return nil
	}

	if !ui.Interactive() || token || to == "" || strings.HasPrefix(from, "http") {
		k.on = false

		return nil
	}

	ui.Hint("Your remote is over SSH, and Flux needs a key of its own for that. We can make one that you add to the")
	ui.Hint("repository. Otherwise Flux pulls over HTTPS, which works without a login if the repository is public")

	k.on, err = ui.YesNo("Create an SSH key for Flux?", k.on || !k.asked && c.Workspace.Has(workspace.FluxSSHDir, identity))
	k.asked = true

	return err
}

func defaultFolder(c *modules.Cluster) string { return "clusters/" + c.Name }

// askFolder asks which folder Flux syncs. It's empty for the default, which follows the cluster's name.
func askFolder(ui modules.UI, c *modules.Cluster, before string) (string, error) {
	def := defaultFolder(c)

	if ui.Interactive() {
		ui.Hint("What Flux installs goes in infrastructure/, next to clusters/. To keep them in a folder of their own, type")
		ui.Hint("e.g. flux/%s, which also gives you flux/infrastructure/", def)
	}

	folder, err := ui.Ask("Which folder should Flux sync?", cmp.Or(before, def), func(s string) error { return checkFolder(s, c) })
	if folder = path.Clean(filepath.ToSlash(folder)); err != nil || folder == def {
		return "", err
	}

	return folder, nil
}

// checkFolder checks the folder that Flux syncs. Flux applies all of it, so the machines' configuration
// and bootstrap/ have to be outside.
func checkFolder(s string, c *modules.Cluster) error {
	folder := path.Clean(filepath.ToSlash(s))

	if first, _, _ := strings.Cut(folder, "/"); !filepath.IsLocal(s) || first == workspace.DirName || first == ".git" {
		return fmt.Errorf("Flux can't sync %q. Use a folder in the repository, e.g. %s", s, defaultFolder(c))
	}

	for _, other := range []string{path.Clean(filepath.ToSlash(c.TalosPath)), scaffold.BootstrapPath(c.TalosPath)} {
		if other != "." && (within(folder, other) || within(other, folder)) {
			return fmt.Errorf("Flux can't sync %s, since it would then apply what's in %s/ too. Use another folder, e.g. %s", s, other, defaultFolder(c))
		}
	}

	return nil
}

// within reports whether folder is outer, or inside of it.
func within(folder, outer string) bool {
	return outer == "." || folder == outer || strings.HasPrefix(folder, outer+"/")
}

func (d *data) setURL(ui modules.UI, c *modules.Cluster, key *keyChoice) error {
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

	token := c.Workspace.Has(workspace.RepoToken) || os.Getenv("THYRA_REPO_TOKEN") != ""

	if err := key.ask(ui, c, from, token); err != nil {
		return err
	}

	d.PullSecret = ""
	if token || key.on {
		d.PullSecret = namespace
	}

	if key.on {
		d.URL = SSHURL(from)

		return nil
	}

	if d.URL = URL(from); d.URL != from {
		ui.Info("Flux will pull from %s instead of %s. If the repository is private, Flux needs a token for that", d.URL, from)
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

// login is what Flux reads the repository with: its SSH key, or else the token in .thyra/repo-token.
// It's empty without one of them.
func login(ui modules.UI, w *workspace.Workspace) (data map[string]string, about string, err error) {
	if from := keyURL(w); from != "" {
		if ok, err := trustHost(ui, w, from); err != nil || !ok {
			return nil, "", err
		}

		data = map[string]string{}

		for _, f := range []string{identity, publicKey, knownHosts} {
			content, err := os.ReadFile(w.File(workspace.FluxSSHDir, f))
			if err != nil {
				return nil, "", err
			}

			data[f] = string(content)
		}

		return data, "the SSH key that Flux reads the repository with (from .thyra/" + workspace.FluxSSHDir + "/)", nil
	}

	token, err := w.ReadSecret(workspace.RepoToken)
	if errors.Is(err, os.ErrNotExist) || err == nil && token == "" {
		return nil, "", nil
	}

	return map[string]string{"username": cmp.Or(os.Getenv("THYRA_REPO_USER"), "git"), "password": token},
		"Flux's read access to the repository (from .thyra/repo-token)", err
}

// pullSecret gives Flux its login for the repository, in the Secret that its FluxInstance names.
func pullSecret(ctx context.Context, b modules.Bootstrap) error {
	data, about, err := login(b.UI(), b.Workspace())
	if err != nil || len(data) == 0 {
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

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: namespace, Namespace: namespace},
		StringData: data,
	}

	_, err = kube.CoreV1().Secrets(namespace).Create(ctx, secret, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		_, err = kube.CoreV1().Secrets(namespace).Update(ctx, secret, metav1.UpdateOptions{})
	}

	if err == nil {
		b.Done(namespace+"/"+namespace, about)
	}

	return err
}

// URL is the address Flux fetches a repository from without an SSH key. A public repository needs
// no login over HTTPS, and a token only works there, so an SSH remote becomes https://host/owner/repo.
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
		_, host, path, _ = scp(remote)
	}

	if host == "" || path == "" {
		return remote
	}

	return "https://" + host + "/" + strings.TrimPrefix(path, "/")
}
