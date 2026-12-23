package main

import (
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/workspace"
)

const initUsage = `thyra init [folder] [flags]: set up a repository for a new cluster

We set up the following in the folder's git checkout. If it isn't one yet, we run git init, or
clone the repository you give with --clone.

  .thyra/               the settings for this machine and the cluster's secrets. Git ignores it
  <path>/cluster.yaml   the cluster, with Talos documents in common/, controlplane/, and worker/
  bootstrap/            what we install once Kubernetes answers, e.g. Cilium
  clusters/<name>/      the folder Flux syncs, and infrastructure/ with what it installs from
                        there (with --flux-operator)

The secrets are the Talos bundle, Thyra's admin token, a private CA for Thyra's certificate, and
the Secure Boot keys (with --secure-boot). Before we write anything, we show all the settings, and
you can go through the questions again. Nothing is committed yet. Take a look at <path>/
before you run thyra bootstrap, which asks for what depends on the hardware.

If there's already a cluster here, we show its settings, and ask if you want to keep them or start
over. If you start over, we also ask if you want to keep the keys. With --yes, everything is kept.
`

func cmdInit(args []string) error {
	var o bootstrapOptions

	fs := bootstrapFlags("init", initUsage, &o, false)
	if err := parseBootstrap(fs, &o, args); err != nil {
		return err
	}

	p := newPrompter(o.yes)

	w, written, err := initWorkspace(p, &o)
	if err != nil {
		return err
	}

	if err := askForLater(p, w, &o); err != nil {
		return err
	}

	if len(written) > 0 {
		box("Next",
			"Take a look at "+w.Path()+"/. If your machines need an extension to be able",
			"to boot, e.g. firmware for a network card, add it to cluster.yaml now.",
			"",
			"Next, run `thyra bootstrap`. We then commit it, build the boot ISOs, and",
			"go through each machine once it has booted.",
		)
	} else {
		box("Next", "Run `thyra bootstrap`")
	}

	return nil
}

// initWorkspace makes or completes the checkout, the .thyra folder, the scaffold and the
// secrets. It returns the files of the scaffold it wrote.
func initWorkspace(p *prompter, o *bootstrapOptions) (*workspace.Workspace, []string, error) {
	root, err := filepath.Abs(o.folder)
	if err != nil {
		return nil, nil, err
	}

	g := gitRepo{dir: root}

	if ui.styled {
		ui.print(strings.TrimSuffix(banner(true), "\n"))
	}

	section("Repository %s", root)

	if err := ensureCheckout(g, o); err != nil {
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

	if fileExists(filepath.Join(w.ClusterDir(), render.ClusterFile)) {
		ignoredFlags(o, w.Path()+"/cluster.yaml is already there. Edit that instead", slices.DeleteFunc(slices.Concat([]string{
			"name", "distribution", "addresses", "talos-version", "extensions-version", "kubernetes-version", "arch", "secure-boot",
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
			infof("Using the existing .thyra/context.yaml (edit it to change its settings)")
		}

		c, err := askSettings(p, w, o, known)
		if err != nil {
			return nil, nil, err
		}

		if p.interactive() {
			section("Files")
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
		if o.explicit["advanced"] && settled(w, x.file) {
			infof("We don't ask about %s, since %s/%s is already there. Edit that instead", x.about, w.Path(), x.file)
		}
	}

	inv, err := render.LoadInventory(w.ClusterDir())
	if err != nil {
		return nil, nil, err
	}

	if err := ensureSecrets(p, w, &inv.Spec, keys.KeyType(o.keyType), o.pqc); err != nil {
		return nil, nil, err
	}

	return w, written, nil
}

// keysElsewhere stops before it makes new keys for machines that have others: in a clone, git has
// the machines, and .thyra/ with their keys is still on the computer that they were set up from.
func keysElsewhere(p *prompter, g gitRepo, o *bootstrapOptions) error {
	folder := o.path

	if w, err := workspace.Open(g.dir); err == nil {
		folder = w.Path()

		if w.Has(workspace.SecretsBundle) {
			return nil
		}
	}

	files, _ := filepath.Glob(filepath.Join(g.dir, folder, render.MachinesFolder, "*.yaml"))

	// thyra reset has just moved them aside, on request.
	moved, _ := filepath.Glob(filepath.Join(g.dir, workspace.DirName+".reset-*", workspace.DirName, workspace.SecretsBundle))
	if len(files) == 0 || len(moved) > 0 {
		return nil
	}

	names := make([]string, len(files))
	for i, f := range files {
		names[i] = strings.TrimSuffix(filepath.Base(f), ".yaml")
	}

	keys := path.Join(workspace.DirName, workspace.SecretsBundle)
	copyIt := fmt.Sprintf("copy the whole %s/ folder from the computer that you set the cluster up on, or restore it from a backup with thyra restore, and run this again", workspace.DirName)

	if !p.interactive() {
		return fmt.Errorf("the repository has %s, but the keys aren't here (%s), since git ignores them. To use them, %s", listed(names, "machines"), keys, copyIt)
	}

	warnf("The repository has %s, but the keys aren't here (%s), since git ignores them", listed(names, "machines"), keys)
	hintf("To use them, %s", copyIt)
	hintf("If you create new keys, we can't reach those machines any more, and you have to wipe each one from its boot medium")

	ok, err := p.yesNo("Create new keys?", false)
	if err == nil && !ok {
		err = errNoOK
	}

	return err
}

// ignoredFlags warns about flags given for what exists already, and so changes nothing.
func ignoredFlags(o *bootstrapOptions, how string, flags ...string) {
	var given []string

	for _, f := range flags {
		if o.explicit[f] {
			given = append(given, "--"+f)
		}
	}

	if len(given) > 0 {
		warnf("Ignored %s, since %s", strings.Join(given, ", "), how)
	}
}

// ensureCheckout clones or inits the folder when it is no checkout, and switches to the
// branch to follow.
func ensureCheckout(g gitRepo, o *bootstrapOptions) error {
	if !g.isCheckout() {
		if entries, err := os.ReadDir(g.dir); err == nil && len(entries) > 0 && o.clone != "" {
			return fmt.Errorf("%s isn't empty. Clone into a new folder instead", g.dir)
		}

		if err := os.MkdirAll(g.dir, 0o755); err != nil {
			return err
		}

		if o.clone != "" {
			okf("git clone %s", o.clone)

			if err := (gitRepo{dir: filepath.Dir(g.dir)}).interactive("clone", "-q", o.clone, g.dir); err != nil {
				return err
			}
		} else {
			branch := orDefault(o.branch, workspace.DefaultBranch)
			okf("git init (branch %s)", branch)

			if _, err := g.run("init", "-q", "-b", branch); err != nil {
				return err
			}
		}
	}

	// An empty clone has no branch yet: start the one to follow.
	if !g.hasCommits() {
		branch := orDefault(o.branch, orDefault(g.branch(), workspace.DefaultBranch))
		if _, err := g.run("symbolic-ref", "HEAD", "refs/heads/"+branch); err != nil {
			return err
		}
	}

	switch {
	case o.branch == "" || o.branch == g.branch():
	case o.newBranch && !g.branchExists(o.branch):
		okf("git switch -c %s", o.branch)

		if _, err := g.run("switch", "-q", "-c", o.branch); err != nil {
			return err
		}
	case g.branchExists(o.branch):
		okf("git switch %s", o.branch)

		if _, err := g.run("switch", "-q", o.branch); err != nil {
			return err
		}
	default:
		return fmt.Errorf("there's no branch %s. Add --new-branch to create it", o.branch)
	}

	return nil
}

var clusterName = regexp.MustCompile(`[^a-z0-9-]+`)

// ensureSecrets makes what is missing in .thyra: the bundle, the admin token, the
// private CA's certificate, the Secure Boot keys, the repository token.
// kt is the key type a new private CA gets; empty is the default.
// pqc makes a new bundle's Talos API CA post-quantum.
func ensureSecrets(p *prompter, w *workspace.Workspace, spec *v1alpha1.ClusterSpec, kt keys.KeyType, pqc bool) error {
	said := false
	made := func(file, what string) {
		if !said {
			said = true

			section("Secrets in .thyra/")
			hintf("Make sure to back these up with thyra backup, since git ignores them")
		}

		item(file, what)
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
		warnf("Ignored --pqc, since .thyra/cluster-secrets.yaml is already there, and the machines trust its CA")
	} else if has && !keys.PQCSupported(spec.Talos.Version) {
		return fmt.Errorf("the Talos secrets in .thyra/ are post-quantum, which Talos %s doesn't support. Set spec.talos.version in %s/cluster.yaml to 1.15 or later, or get new ones with thyra reset --keep-keys=false",
			spec.Talos.Version, w.Path())
	}

	if _, created, err := w.EnsureToken(workspace.AdminToken); err != nil {
		return err
	} else if created {
		made("admin-token", "for Thyra's admin API")
	}

	// From the environment once, then kept: a token in a flag would show in the process list.
	for file, envVar := range map[string]string{workspace.RepoToken: "THYRA_REPO_TOKEN"} {
		if v := os.Getenv(envVar); v != "" && !w.Has(file) {
			if err := workspace.WritePrivate(w.File(file), []byte(v+"\n")); err != nil {
				return err
			}

			made(file, "from "+envVar)
		}
	}

	thyra := w.Context.Spec.Thyra
	if thyra.TLS != "" && thyra.TLS != v1alpha1.TLSPrivateCA {
		return fmt.Errorf("spec.thyra.tls is %q in %s, though Thyra only takes a certificate from a private CA now. Set it to %s",
			thyra.TLS, w.File(workspace.ContextFile), v1alpha1.TLSPrivateCA)
	}

	{
		if have := keys.CAKeyType(w.File(workspace.CADir)); have != "" && kt != "" && have != kt {
			warnf("Ignored --key-type, since the CA in .thyra/ca already has an %s key, and the boot media trust it", have)
		}

		host := ""
		if u, err := url.Parse(thyra.URL); err == nil {
			host = u.Hostname()
		}

		if err := checkServerCert(w.File(workspace.CADir, keys.ServerCert), thyra.URL); err != nil || !w.Has(workspace.CADir, keys.ServerCert) {
			if err := keys.PrivateCA(w.File(workspace.CADir), kt, defaultCertNames(thyra.URL)...); err != nil {
				return err
			}

			made("ca/", "a private CA, which the boot media trust, and Thyra's certificate for "+host)
		}
	}

	if spec.Talos.SecureBoot && !w.Has(workspace.SecureBootDir, keys.UKISigningKey) {
		if err := keys.SecureBootKeys(w.File(workspace.SecureBootDir), "Talos Secure Boot"); err != nil {
			return err
		}

		made("secureboot/", "Secure Boot signing keys. Machines that enrol them only boot what they've signed")
	}

	return nil
}

// defaultInstallerPath is where in zot the installer thyra builds goes: /talos/installer,
// or /<distribution>/installer for another distribution.
func defaultInstallerPath(o *bootstrapOptions) string {
	if o.distribution == "" || o.distribution == distro.Talos {
		return "/talos/installer"
	}

	return "/" + o.distribution + "/installer"
}
