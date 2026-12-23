package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/workspace"
	"github.com/vehagn/thyra/thyra/zot"
)

const initUsage = `thyra init [folder] [flags]: start a cluster repository, or add Thyra to one

We set up the following in the folder's git checkout. If it isn't one yet, we run git init, or
clone the repository you give with --clone.

  .thyra/               the settings for this machine and the cluster's secrets. Git ignores it
  <path>/cluster.yaml   the cluster, with Talos documents in common/, controlplane/, and worker/
  <flux path>/          the folder Flux syncs (with --flux-operator)
  infrastructure/tuppr/ tuppr, which upgrades Talos and Kubernetes (with --tuppr and
                        --flux-operator)

The secrets are the Talos bundle, Thyra's admin token, a private CA for Thyra's certificate, and
the Secure Boot keys (with --secure-boot). Nothing is committed yet. Take a look at <path>/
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

	w, created, err := ensureContext(p, g, o)
	if err != nil {
		return nil, nil, err
	}

	if !created {
		ignoredFlags(o, ".thyra/context.yaml is already there. Edit that instead", "thyra-url", "repo-url")
	}

	// The scaffold: the cluster's folder, and Flux's.
	var written []string

	if fileExists(filepath.Join(w.ClusterDir(), render.ClusterFile)) {
		ignoredFlags(o, w.Path()+"/cluster.yaml is already there. Edit that instead",
			"name", "distribution", "cni", "addresses", "talos-version", "extensions-version", "kubernetes-version", "arch", "secure-boot",
			"installer", "flux-operator", "flux-path", "tuppr", "ntp", "install-disk", "control-plane-workloads")
		ignoredFlags(o, "the cluster is already there. Set up zot with thyra zot config instead", "zot")
	} else {
		if !created {
			infof("Using the existing .thyra/context.yaml (edit it to change its settings)")
		}

		if written, err = writeScaffold(p, w, o); err != nil {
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
	copyIt := fmt.Sprintf("copy the whole %s/ here from the computer that you set the cluster up on, or get it back from a backup with thyra restore, and run this again", workspace.DirName)

	if !p.interactive() {
		return fmt.Errorf("git has %s, though their keys aren't here (%s), since git ignores those. To use them, %s", listed(names, "machines"), keys, copyIt)
	}

	warnf("Git has %s, though their keys aren't here (%s), since git ignores those", listed(names, "machines"), keys)
	hintf("To use them, %s", copyIt)
	hintf("With new keys, we can't reach those machines any more. You'd have to wipe each one from its boot medium")

	ok, err := p.yesNo("Make new keys?", false)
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

// ensureContext reads .thyra/context.yaml, or makes it from the flags.
func ensureContext(p *prompter, g gitRepo, o *bootstrapOptions) (*workspace.Workspace, bool, error) {
	if w, err := workspace.Open(g.dir); err == nil {
		if b := g.branch(); b != w.Branch() {
			return nil, false, fmt.Errorf("Thyra follows %s here (.thyra/context.yaml), but %s is checked out", w.Branch(), b)
		}

		return w, false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, false, err
	}

	thyraURL := o.thyraURL
	if thyraURL == "" {
		var err error
		if addrs := describeAddresses(); addrs != "" {
			hintf("Thyra runs on this machine, which has %s", addrs)
		}

		def := "https://" + net.JoinHostPort(localAddress(), freePortSaid("8443", "Thyra"))
		if thyraURL, err = p.askValid("Which address can the machines reach Thyra at?", def, checkThyraURL); err != nil {
			return nil, false, err
		}
	}

	if err := checkThyraURL(thyraURL); err != nil {
		return nil, false, fmt.Errorf("--thyra-url: %w", err)
	}

	u, _ := url.Parse(thyraURL)

	if u.Port() == "" {
		u.Host = net.JoinHostPort(u.Hostname(), "8443")
	}

	repoURL := orDefault(o.repoURL, g.remoteURL())

	ctx := v1alpha1.NewContext("local", v1alpha1.ContextSpec{
		Repository: v1alpha1.RepositorySpec{URL: repoURL, Branch: orDefault(g.branch(), workspace.DefaultBranch), Path: o.path},
		Thyra:      v1alpha1.ThyraSpec{URL: u.String(), TLS: v1alpha1.TLSPrivateCA},
	})

	w, err := workspace.Create(g.dir, ctx)
	if err != nil {
		return nil, false, err
	}

	item(".thyra/", "created. Git ignores it")
	infof("Thyra uses branch %s of this checkout, and its folder %s", ui.style(styleBold, w.Branch()), ui.style(styleBold, w.Path()+"/"))

	if repoURL == "" {
		warnf("This repository has no remote yet. Add one as a backup, and for Flux to pull from, with git remote add origin <url>")
	}

	return w, true, nil
}

var clusterName = regexp.MustCompile(`[^a-z0-9-]+`)

func writeScaffold(p *prompter, w *workspace.Workspace, o *bootstrapOptions) ([]string, error) {
	name := o.name
	if name == "" {
		def := strings.Trim(clusterName.ReplaceAllString(strings.ToLower(filepath.Base(w.Root)), "-"), "-")
		if def == "" {
			def = "cluster"
		}

		var err error
		if name, err = p.askValid("What should the cluster be called?", def, checkClusterName); err != nil {
			return nil, err
		}
	}

	if err := checkClusterName(name); err != nil {
		return nil, fmt.Errorf("--name: %w", err)
	}

	if o.installer != "" {
		if err := checkRepository(o.installer); err != nil {
			return nil, fmt.Errorf("--installer: %w", err)
		}
	}

	if o.zot != "" {
		if err := checkZotAddress(o.zot); err != nil {
			return nil, fmt.Errorf("--zot: %w", err)
		}
	}

	if err := askImageOptions(p, w, o, name); err != nil {
		return nil, err
	}

	// Secure Boot, and a distribution without an Image Factory, need an installer of our
	// own. Without a repository for it, zot here keeps it, as the wizard offers by default.
	if o.ownInstaller() && o.installer == "" {
		why := "Secure Boot needs an installer signed with your keys"
		if d := distro.MustGet(o.distribution); !d.HasFactory() {
			why = d.Title + " has no Image Factory"
		}

		if zotAddress(w, o) == "" {
			o.zot = "here"
			infof("%s, so we build the installer and keep it in a registry cache (zot) on this machine. Use --installer to pick another registry", why)
		}

		o.installer = zotAddress(w, o) + defaultInstallerPath(o)
	}

	v := scaffold.Values{
		Name: name, TalosVersion: o.talosVersion, Arch: o.arch, EnrolmentURL: w.Context.Spec.Thyra.URL,
		Installer: o.installer, SecureBoot: o.secureBoot, TalosPath: w.Path(),
		Distribution: o.distribution, ExtensionsVersion: o.extensions,
		NTPServers: splitList(o.ntp), InstallDisk: o.installDisk, NoControlPlaneWorkloads: !o.cpWorkloads,
		StaticAddresses:   o.addresses == v1alpha1.AddressesStatic,
		KubernetesVersion: "v" + strings.TrimPrefix(orDefault(o.kubeVersion, render.DefaultKubernetesVersion()), "v"),
	}

	if o.cni == cniCilium {
		v.Cilium = &scaffold.Cilium{}
	}

	if o.tuppr {
		v.Tuppr = &scaffold.Tuppr{}

		if !o.flux {
			infof("tuppr gets access to the Talos API. Without Flux, you need to install tuppr yourself (see tuppr.home-operations.com/quickstart)")
		}
	}

	if o.flux {
		repoURL := w.Context.Spec.Repository.URL
		if repoURL == "" {
			return nil, errors.New("--flux-operator needs to know where Flux can pull the repository from. Add a remote (origin), or set --repo-url")
		}

		syncURL := fluxURL(repoURL)
		if syncURL != repoURL {
			infof("Flux will pull from %s instead of %s. If the repository is private, Flux needs a token for that", syncURL, repoURL)
		}

		v.Flux = &scaffold.Flux{URL: syncURL, Branch: w.Branch(), Path: orDefault(o.fluxPath, "clusters/"+name)}

		if w.Has(workspace.RepoToken) || os.Getenv("THYRA_REPO_TOKEN") != "" {
			v.Flux.PullSecret = "flux-system"
		}
	}

	written, err := scaffold.Write(w.Root, v)
	if err != nil {
		return written, err
	}

	// zot: a new one, or the one .thyra has already, whose mirrors the new scaffold needs.
	if address := o.zot; address != "" || w.Context.Spec.Zot != nil {
		// zot's certificate comes from the private CA: make it first with the key type
		// asked for, or zot's would make it with the default.
		if err := keys.EnsureCA(w.File(workspace.CADir), keys.KeyType(o.keyType)); err != nil {
			return written, err
		}

		if address == "here" {
			address = zotHere()
		}

		if w.Context.Spec.Zot != nil {
			address = ""
		}

		if _, err := configureZotQuietly(w, address); err != nil {
			return written, err
		}

		written = append(written, filepath.ToSlash(filepath.Join(w.Path(), "common", mirrorsFile)))
	}

	fileTree(written)

	return written, nil
}

// askImageOptions asks, when no flag said, for Secure Boot, a registry cache, the
// installer's repository (in the cache, by default), the Flux Operator and tuppr, and checks
// that the installer can be pushed.
func askImageOptions(p *prompter, w *workspace.Workspace, o *bootstrapOptions, name string) error {
	var err error

	if !o.set["distribution"] && p.interactive() {
		if o.distribution, err = p.choose("Which distribution?", []choice{
			{distro.HeimdallOS, "HeimdallOS, a community fork of Talos Linux. It has no Image Factory, so we build the installer here"},
			{distro.Talos, "Talos Linux from Sidero Labs, with its Image Factory"},
		}, o.distribution); err != nil {
			return err
		}

		o.versionDefaults()

		if o.distribution == distro.HeimdallOS {
			infof("HeimdallOS %s, with system extensions from siderolabs/extensions %s", o.talosVersion, o.extensions)
		} else {
			infof("Talos Linux %s", o.talosVersion)
		}
	}

	if !o.set["cni"] && p.interactive() {
		if o.cni, err = p.choose("Which CNI? (The network between pods)", []choice{
			{cniCilium, "Cilium " + scaffold.CiliumVersion + ", which also replaces kube-proxy"},
			{cniFlannel, "Flannel with kube-proxy, as Talos does by default"},
		}, o.cni); err != nil {
			return err
		}
	}

	if !o.set["addresses"] && p.interactive() {
		if o.addresses, err = p.choose("How should the machines get their addresses?", []choice{
			{v1alpha1.AddressesDHCP, "from your DHCP server, where you reserve one for each machine"},
			{v1alpha1.AddressesStatic, "you give each machine its address during the bootstrap, before it installs"},
		}, o.addresses); err != nil {
			return err
		}
	}

	if err := askAdvancedVersions(p, o); err != nil {
		return err
	}

	if !o.set["secure-boot"] {
		if o.secureBoot, err = p.yesNo("Use Secure Boot with your own keys? (The machines then only boot what you've signed)", false); err != nil {
			return err
		}
	}

	if !o.set["pqc"] && !w.Has(workspace.SecretsBundle) && keys.PQCSupported(o.talosVersion) {
		hintf("Post-quantum certificates (ML-DSA-65) need talosctl 1.15 or later (etcd and Kubernetes stay on ECDSA)")

		if o.pqc, err = p.yesNo("Use post-quantum certificates for the Talos API?", true); err != nil {
			return err
		}
	}

	if !o.set["zot"] && w.Context.Spec.Zot == nil && p.interactive() {
		hintf("A registry cache (zot) keeps a copy of every image, so the machines only download each one once.")
		hintf("If it's down, they pull straight from the registries")

		if o.ownInstaller() {
			hintf("It can also hold the installer we build, so that you don't need an account at a registry")
		}

		cache, err := p.yesNo("Run a registry cache (zot) for the machines?", o.ownInstaller())
		if err != nil {
			return err
		}

		if cache {
			hintf("Press Enter to run it on this machine, with podman or docker. For another host, e.g. a NAS, type its")
			hintf("address instead. %s then makes a folder with all it needs there", code("thyra zot bundle"))

			if o.zot, err = p.askValid("Where should it run? (here, or host[:port])", "here", checkZotAddress); err != nil {
				return err
			}
		}
	}

	cache := zotAddress(w, o)

	if o.ownInstaller() && o.installer == "" && p.interactive() {
		with := "with your system extensions"
		if o.secureBoot {
			with += ", signed with your keys"
		}

		hintf("The installer is the image that machines install and upgrade Talos from. We build it")
		hintf("%s, and push it to a registry of yours", with)

		def := ""
		if cache != "" {
			def = cache + defaultInstallerPath(o)
		}

		for o.installer == "" {
			if o.installer, err = p.askValid("Which repository should the installer go to? (e.g. ghcr.io/<you>/talos-installer)", def, checkRepository); err != nil {
				return err
			}
		}
	}

	if o.installer != "" {
		host := registryHost(o.installer)

		switch {
		case host == cache:
			okf("We keep the installer in zot, and the machines pull it from there")
		default:
			if p.interactive() && !hasRegistryLogin(w, host) {
				private, err := p.yesNo("Is that repository private? (The machines then need a login)", host == "ghcr.io")
				if err != nil {
					return err
				}

				if private {
					if err := askRegistryLogin(p, w.File(workspace.RegistryAuth), host); err != nil {
						return err
					}
				}
			}

			checkInstallerRepo(o.installer, hasRegistryLogin(w, host))
		}
	}

	if !o.set["flux-operator"] && w.Context.Spec.Repository.URL != "" {
		path := orDefault(o.fluxPath, "clusters/"+name)
		if o.flux, err = p.yesNo("Add the Flux Operator? (Flux then syncs "+path+"/)", false); err != nil {
			return err
		}
	}

	if !o.set["tuppr"] {
		q := "Let tuppr upgrade Talos and Kubernetes? (It gets full access to the Talos API"
		if o.flux {
			q += ". Flux installs it"
		}

		if o.tuppr, err = p.yesNo(q+")", true); err != nil {
			return err
		}
	}

	return askAdvancedMachines(p, w, o)
}

// zotHere is where the machines reach a zot this machine runs: its address, and zot's
// port, or the next free one when another program holds it.
func zotHere() string {
	return net.JoinHostPort(localAddress(), freePortSaid(zot.DefaultPort, "zot"))
}

// zotAddress is where the machines reach the registry cache, host:port: the one --zot
// or the wizard chose, else the workspace's; empty without one.
func zotAddress(w *workspace.Workspace, o *bootstrapOptions) string {
	if o.zot == "here" {
		o.zot = zotHere()
	}

	address := o.zot

	if address == "" && w.Context.Spec.Zot != nil {
		address = w.Context.Spec.Zot.Address
	}

	if address == "" {
		return ""
	}

	if a, err := zot.Address(address); err == nil {
		return a
	}

	return address
}

// checkInstallerRepo checks that the installer can be pushed, and reminds that machines
// must be able to pull it.
func checkInstallerRepo(repo string, login bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	s := begin("Checking that you can push to %s", repo)

	if err := imager.CanPush(ctx, repo); err != nil {
		host, _, _ := strings.Cut(repo, "/")
		s.fail("You can't push to %s yet", repo)
		hintf("%s", truncate(err.Error(), 160))
		warnf("Log in with docker login %s (or podman login %s) before you run thyra bootstrap, which pushes the installer there", host, host)
	} else {
		s.succeed("You can push to %s", repo)
	}

	switch {
	case login:
		okf("The machines pull it with the login in .thyra/%s", workspace.RegistryAuth)
	case strings.HasPrefix(repo, "ghcr.io/"):
		warnf("New packages on ghcr.io are private. Make this one public in its settings once we've pushed it,")
		warnf("or give the machines a login with thyra talos registry-login ghcr.io")
	}
}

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
			hintf("Make sure to back these up, since git ignores them")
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
