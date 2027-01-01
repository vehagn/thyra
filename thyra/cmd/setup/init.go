// Package setup is thyra init and thyra reset: the questions about a new cluster, what it has, and the files that
// come of it.
//
// It also has the commands that set up more in the repository later: thyra ca, thyra talos cluster-builds, and
// thyra zot cluster.
package setup

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	flag "github.com/spf13/pflag"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/git"
	"github.com/vehagn/thyra/thyra/internal/clusterdir"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// InitUsage is the help of thyra init.
const InitUsage = `thyra init [folder] [flags]: set up a repository for a new cluster

We set up the following in the folder's git checkout. If it isn't one yet, we run git init, or
clone the repository you give with --clone.

  .thyra/               the settings for this machine and the cluster's secrets. Git ignores it
  cluster.yaml          what the machines have in common, e.g. the version of Talos
  machineconfig/        Talos documents in common/, controlplane/, and worker/, and the machines
  bootstrap/            what we install once Kubernetes answers, e.g. Cilium
  clusters/<name>/      the folder Flux syncs, and infrastructure/ with what it installs from
                        there (with --flux-operator)

We ask which folder the first three of these should go in, and which one Flux should sync. With flags,
--path is the one for machineconfig/ itself, and cluster.yaml and bootstrap/ go next to it.

The secrets are the Talos bundle, a private CA for Thyra's certificate, and the Secure Boot keys
(with --secure-boot). Before we write anything, we show all the settings, and you can go through the
questions again. Nothing is committed yet. Take a look at machineconfig/ before you run thyra bootstrap,
which asks for what depends on the hardware.

If there's already a cluster here, we show its settings, and ask if you want to keep them or start
over. If you start over, we also ask if you want to keep the keys. With --yes, everything is kept.
`

// CmdInit asks about a new cluster, and writes its files to a repository.
func CmdInit(fs *flag.FlagSet) cli.Run {
	var o Options

	Flags(fs, &o, false)

	return func(_ context.Context, args []string) error {
		if err := o.Settle(fs, args); err != nil {
			return err
		}

		return runInit(&o)
	}
}

func runInit(o *Options) error {
	p := ui.NewPrompter(o.Yes)

	w, written, err := InitWorkspace(p, o)
	if err != nil {
		return err
	}

	if err := askForLater(p, w, o); err != nil {
		return err
	}

	if len(written) > 0 {
		ui.Box("Next",
			"Take a look at "+clusterdir.ClusterFile(w)+" and "+w.Path()+"/. If your machines need an",
			"extension to be able to boot, e.g. firmware for a network card, add it to cluster.yaml now.",
			"",
			"Next, run `thyra bootstrap`. We then commit it, build the boot ISOs, and",
			"go through each machine once it has booted.",
		)
	} else {
		ui.Box("Next", "Run `thyra bootstrap`")
	}

	return nil
}

// InitWorkspace makes or completes the checkout, the .thyra folder, the scaffold and the
// secrets. It returns the files of the scaffold it wrote.
func InitWorkspace(p *ui.Prompter, o *Options) (*workspace.Workspace, []string, error) {
	root, err := filepath.Abs(o.Folder)
	if err != nil {
		return nil, nil, err
	}

	g := git.Repo{Dir: root}

	if ui.Stderr.Styled {
		ui.Print(strings.TrimSuffix(cli.Banner(true), "\n"))
	}

	ui.Section("Repository %s", root)

	if err := ensureCheckout(g, o); err != nil {
		return nil, nil, err
	}

	if err := g.KeepsOut(); err != nil {
		return nil, nil, err
	}

	if err := keepOrRestart(p, g, o); err != nil {
		return nil, nil, err
	}

	if err := keysElsewhere(p, g, o); err != nil {
		return nil, nil, err
	}

	w, known, err := openWorkspace(g, o)
	if err != nil {
		return nil, nil, err
	}

	if known {
		ignoredFlags(o, ".thyra/context.yaml is already there. Edit that instead", "thyra-url", "repo-url")
	}

	var written []string

	if workspace.Exists(clusterdir.ClusterFilePath(w)) {
		ignoredFlags(o, clusterdir.ClusterFile(w)+" is already there. Edit that instead", slices.DeleteFunc(slices.Concat([]string{
			"name", "distribution", "addresses", "talos-version", "extensions-version", "kubernetes-version", "arch", "secure-boot", "encrypt-disks",
			"installer", "ntp", "install-disk", "control-plane-workloads",
		}, o.modules.flagNames()), func(f string) bool { return f == "zot" })...)
		ignoredFlags(o, "the cluster is already there. Set up zot with thyra zot config instead", "zot")

		if !known { // a clone
			if w.Context.Spec.Thyra.URL, err = (&asker{p: p, w: w, o: o}).thyraURL(); err != nil {
				return nil, nil, err
			}

			if err := makeWorkspace(w); err != nil {
				return nil, nil, err
			}
		}
	} else {
		if known {
			ui.Info("Using the existing .thyra/context.yaml (edit it to change its settings)")
		}

		c, err := askSettings(p, w, o, known)
		if err != nil {
			return nil, nil, err
		}

		if p.Interactive() {
			ui.Section("Files")
		}

		if !known {
			if err := makeWorkspace(w); err != nil {
				return nil, nil, err
			}
		}

		if written, err = writeSettings(p, w, o, c); err != nil {
			return nil, nil, err
		}
	}

	for _, x := range afterBoot {
		if o.explicit["advanced"] && clusterdir.Settled(w, x.file) {
			ui.Info("We don't ask about %s, since %s/%s is already there. Edit that instead", x.about, w.Path(), x.file)
		}
	}

	inv, err := render.LoadInventory(w.ClusterDir())
	if err != nil {
		return nil, nil, err
	}

	if err := g.IgnoresKeys(); err != nil {
		return nil, nil, err
	}

	if err := ensureSecrets(p, w, &inv.Spec, keys.KeyType(o.keyType), o.pqc); err != nil {
		return nil, nil, err
	}

	return w, written, nil
}

// keysElsewhere stops before it makes new keys for machines that have others: in a clone, git has
// the machines, and .thyra/ with their keys is still on the computer that they were set up from.
func keysElsewhere(p *ui.Prompter, g git.Repo, o *Options) error {
	folder := o.Path

	if w, err := workspace.Open(g.Dir); err == nil {
		folder = w.Path()

		if w.Has(workspace.SecretsBundle) {
			return nil
		}
	}

	files, _ := filepath.Glob(filepath.Join(g.Dir, folder, render.MachinesFolder, "*.yaml"))

	// thyra reset has just moved them aside, on request.
	moved, _ := filepath.Glob(filepath.Join(g.Dir, workspace.DirName+".reset-*", workspace.DirName, workspace.SecretsBundle))
	if len(files) == 0 || len(moved) > 0 {
		return nil
	}

	names := make([]string, len(files))
	for i, f := range files {
		names[i] = strings.TrimSuffix(filepath.Base(f), ".yaml")
	}

	keys := path.Join(workspace.DirName, workspace.SecretsBundle)
	copyIt := fmt.Sprintf("copy the whole %s/ folder from the computer that you set the cluster up on, or restore it from a backup with thyra restore, and run this again", workspace.DirName)

	if !p.Interactive() {
		return fmt.Errorf("the repository has %s, but the keys aren't here (%s), since git ignores them. To use them, %s", ui.List(names, "machines"), keys, copyIt)
	}

	ui.Warn("The repository has %s, but the keys aren't here (%s), since git ignores them", ui.List(names, "machines"), keys)
	ui.Hint("To use them, %s", copyIt)
	ui.Hint("If you create new keys, we can't reach those machines any more, and you have to wipe each one from its boot medium")

	ok, err := p.YesNo("Create new keys?", false)
	if err == nil && !ok {
		err = cli.ErrStopped
	}

	return err
}

// ignoredFlags warns about flags given for what exists already, and so changes nothing.
func ignoredFlags(o *Options, how string, flags ...string) {
	var given []string

	for _, f := range flags {
		if o.explicit[f] {
			given = append(given, "--"+f)
		}
	}

	if len(given) > 0 {
		ui.Warn("Ignored %s, since %s", strings.Join(given, ", "), how)
	}
}

// ensureCheckout clones or inits the folder when it is no checkout, and switches to the
// branch to follow.
func ensureCheckout(g git.Repo, o *Options) error {
	if !g.IsCheckout() {
		if entries, err := os.ReadDir(g.Dir); err == nil && len(entries) > 0 && o.clone != "" {
			return fmt.Errorf("%s isn't empty. Clone into a new folder instead", g.Dir)
		}

		if err := os.MkdirAll(g.Dir, 0o755); err != nil {
			return err
		}

		if o.clone != "" {
			ui.OK("git clone %s", o.clone)

			if err := (git.Repo{Dir: filepath.Dir(g.Dir)}).Interactive("clone", "-q", o.clone, g.Dir); err != nil {
				return err
			}
		} else {
			branch := cmp.Or(o.branch, workspace.DefaultBranch)
			ui.OK("git init (branch %s)", branch)

			if _, err := g.Run("init", "-q", "-b", branch); err != nil {
				return err
			}
		}
	}

	// An empty clone has no branch yet: start the one to follow.
	if !g.HasCommits() {
		branch := cmp.Or(o.branch, cmp.Or(g.Branch(), workspace.DefaultBranch))
		if _, err := g.Run("symbolic-ref", "HEAD", "refs/heads/"+branch); err != nil {
			return err
		}
	}

	switch {
	case o.branch == "" || o.branch == g.Branch():
	case o.newBranch && !g.BranchExists(o.branch):
		ui.OK("git switch -c %s", o.branch)

		if _, err := g.Run("switch", "-q", "-c", o.branch); err != nil {
			return err
		}
	case g.BranchExists(o.branch):
		ui.OK("git switch %s", o.branch)

		if _, err := g.Run("switch", "-q", o.branch); err != nil {
			return err
		}
	default:
		return fmt.Errorf("there's no branch %s. Add --new-branch to create it", o.branch)
	}

	return nil
}

var clusterName = regexp.MustCompile(`[^a-z0-9-]+`)

// ensureSecrets makes what is missing in .thyra: the bundle, the
// private CA's certificate, the Secure Boot keys, the repository token.
// kt is the key type a new private CA gets; empty is the default.
// pqc makes a new bundle's Talos API CA post-quantum.
func ensureSecrets(p *ui.Prompter, w *workspace.Workspace, spec *v1alpha1.ClusterSpec, kt keys.KeyType, pqc bool) error {
	said := false
	made := func(file, what string) {
		if !said {
			said = true

			ui.Section("Secrets in .thyra/")
			ui.Hint("Make sure to back these up with thyra backup, since git ignores them")
		}

		ui.Item(file, what)
	}

	if !w.Has(workspace.SecretsBundle) {
		data, err := keys.ClusterBundle(spec.Talos.Version, pqc)
		if err != nil {
			return err
		}

		if err := workspace.WritePrivate(w.File(workspace.SecretsBundle), data); err != nil {
			return err
		}

		what := "the cluster's keys"
		if pqc {
			what += ", post-quantum (ML-DSA-65) for the Talos API"
		}

		made("cluster-secrets.yaml", what)
	} else if has := keys.BundleIsPQC(w.File(workspace.SecretsBundle)); pqc && !has {
		ui.Warn("Ignored --pqc, since .thyra/cluster-secrets.yaml is already there, and the machines trust its CA")
	} else if has && !keys.PQCSupported(spec.Talos.Version) {
		return fmt.Errorf("the Talos secrets in .thyra/ are post-quantum, which Talos %s doesn't support. Set spec.talos.version in %s to 1.15 or later, or get new ones with thyra reset --keep-keys none",
			spec.Talos.Version, clusterdir.ClusterFile(w))
	}

	// From the environment once, then kept: a token in a flag would show in the process list.
	if v := os.Getenv("THYRA_REPO_TOKEN"); v != "" && !w.Has(workspace.RepoToken) {
		if err := workspace.WritePrivate(w.File(workspace.RepoToken), []byte(v+"\n")); err != nil {
			return err
		}

		made(workspace.RepoToken, "from THYRA_REPO_TOKEN")
	}

	if have := keys.CAKeyType(w.File(workspace.CADir)); have != "" && kt != "" && have != kt {
		ui.Warn("Ignored --key-type, since the CA in .thyra/ca already has an %s key, and the boot media trust it", have)
	}

	thyraURL := w.Context.Spec.Thyra.URL
	if err := keys.CheckServerCert(w.File(workspace.CADir, keys.ServerCert), thyraURL); err != nil || !w.Has(workspace.CADir, keys.ServerCert) {
		if err := keys.PrivateCA(w.File(workspace.CADir), kt, defaultCertNames(thyraURL)...); err != nil {
			return err
		}

		host := ""
		if u, err := url.Parse(thyraURL); err == nil {
			host = u.Hostname()
		}

		made("ca/", "a private CA, which the boot media trust, and Thyra's certificate for "+host)
	}

	if spec.Talos.SecureBoot && !w.Has(workspace.SecureBootDir, keys.UKISigningKey) {
		if err := keys.SecureBootKeys(w.File(workspace.SecureBootDir), "Talos Secure Boot"); err != nil {
			return err
		}

		made("secureboot/", "Secure Boot signing keys. Machines that enrol them only boot what they've signed")
	}

	for _, m := range Installed(w) {
		if m.Secrets == nil {
			continue
		}

		if err := m.Secrets(moduleUI{p, &Options{}}, w, made); err != nil {
			return fmt.Errorf("%s: %w", m.Title, err)
		}
	}

	return nil
}

// defaultInstallerPath is where in zot the installer thyra builds goes: /talos/installer,
// or /<distribution>/installer for another distribution.
func defaultInstallerPath(o *Options) string {
	if o.distribution == "" || o.distribution == distro.Talos {
		return "/talos/installer"
	}

	return "/" + o.distribution + "/installer"
}
