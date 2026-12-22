package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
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

Makes, in the folder's git checkout (git init or --clone first, when there is none):
  .thyra/               this workstation's Context and the cluster's secrets, git-ignored
  <path>/cluster.yaml   the Cluster, and Talos documents in common/, controlplane/, worker/
  <flux path>/          with --flux-operator: the folder Flux syncs
  infrastructure/tuppr/ with --tuppr and --flux-operator: tuppr, which upgrades Talos and
                        Kubernetes, and its TalosUpgrade and KubernetesUpgrade
and the secrets: the Talos bundle, Thyra's admin token, a private CA for Thyra's
certificate, and Secure Boot keys (--secure-boot). Nothing is committed: look through
<path>/, then run thyra bootstrap, which asks for what depends on the hardware.

Where a cluster is set up already, it shows the settings and asks whether to keep them, the
default, or to start over, and then whether the keys stay. With --yes it keeps what is there.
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

	if len(written) > 0 {
		box("Next",
			"1. Look through "+w.Path()+"/. An extension the boot medium itself needs (firmware for",
			"   a network card, say) goes into the schematic in cluster.yaml now",
			"2. Run `thyra bootstrap`: it commits, builds boot media and enrols. It asks for the",
			"   install disk and the rest once each machine has shown its hardware",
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

	w, created, err := ensureContext(p, g, o)
	if err != nil {
		return nil, nil, err
	}

	if !created {
		infof(".thyra/context.yaml is there: its settings stand (edit it to change them)")
		ignoredFlags(o, ".thyra/context.yaml is there, so edit it instead", "thyra-url", "repo-url")
	}

	// The scaffold: the cluster's folder, and Flux's.
	var written []string

	if fileExists(filepath.Join(w.ClusterDir(), render.ClusterFile)) {
		ignoredFlags(o, w.Path()+"/cluster.yaml is there, so edit it instead",
			"name", "distribution", "cni", "addresses", "talos-version", "extensions-version", "kubernetes-version", "arch", "secure-boot",
			"installer", "flux-operator", "flux-path", "tuppr", "ntp", "install-disk", "control-plane-workloads", "advanced")
		ignoredFlags(o, "the cluster exists, so set zot up with thyra zot config instead", "zot")
	} else if written, err = writeScaffold(p, w, o); err != nil {
		return nil, nil, err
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

// ignoredFlags warns about flags given for what exists already, and so changes nothing.
func ignoredFlags(o *bootstrapOptions, how string, flags ...string) {
	var given []string

	for _, f := range flags {
		if o.explicit[f] {
			given = append(given, "--"+f)
		}
	}

	if len(given) > 0 {
		warnf("%s changed nothing: %s", strings.Join(given, ", "), how)
	}
}

// ensureCheckout clones or inits the folder when it is no checkout, and switches to the
// branch to follow.
func ensureCheckout(g gitRepo, o *bootstrapOptions) error {
	if !g.isCheckout() {
		if entries, err := os.ReadDir(g.dir); err == nil && len(entries) > 0 && o.clone != "" {
			return fmt.Errorf("%s is not empty: clone into a new folder", g.dir)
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
		return fmt.Errorf("there is no branch %s: --new-branch creates it", o.branch)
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
			hintf("the machines must reach this address from their network; this machine has %s", addrs)
		}

		def := "https://" + net.JoinHostPort(localAddress(), freePortSaid("8443", "Thyra"))
		if thyraURL, err = p.askValid("Where machines reach Thyra (this machine, as they see it)", def, checkThyraURL); err != nil {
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

	item(".thyra/", "made, and git ignores it")
	infof("Thyra follows branch %s of this checkout, folder %s", ui.style(styleBold, w.Branch()), ui.style(styleBold, w.Path()+"/"))

	if repoURL == "" {
		warnf("no remote yet: add one (git remote add origin <url>), for Flux to pull from and to have a copy elsewhere")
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
		if name, err = p.askValid("The cluster's name", def, checkClusterName); err != nil {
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
		why := "Secure Boot"
		if d := distro.MustGet(o.distribution); !d.HasFactory() {
			why = d.Title + " (no Image Factory)"
		}

		if zotAddress(w, o) == "" {
			o.zot = "here"
			infof("%s without --installer: a registry cache (zot) here keeps the installer thyra builds (--installer names another registry)", why)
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
			infof("--tuppr without --flux-operator: tuppr gets the Talos API; install its chart and upgrades yourself (tuppr.home-operations.com/quickstart)")
		}
	}

	if o.flux {
		repoURL := w.Context.Spec.Repository.URL
		if repoURL == "" {
			return nil, errors.New("--flux-operator needs the URL Flux fetches the repository from: add a remote (origin), or set --repo-url")
		}

		syncURL := fluxURL(repoURL)
		if syncURL != repoURL {
			infof("Flux fetches %s over https (%s): its pull secret, if any, is a token", syncURL, repoURL)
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
		if o.distribution, err = p.choose("Which distribution", []choice{
			{distro.HeimdallOS, "HeimdallOS: the community fork, same API and machine configuration; no Image Factory, so thyra builds its installer here"},
			{distro.Talos, "Talos Linux: from Sidero Labs, with the Image Factory"},
		}, o.distribution); err != nil {
			return err
		}

		o.versionDefaults()

		if o.distribution == distro.HeimdallOS {
			infof("HeimdallOS %s, with the extensions of siderolabs/extensions %s", o.talosVersion, o.extensions)
		} else {
			infof("Talos Linux %s", o.talosVersion)
		}
	}

	if !o.set["cni"] && p.interactive() {
		if o.cni, err = p.choose("Which CNI", []choice{
			{cniCilium, "Cilium " + scaffold.CiliumVersion + ", which bootstrap installs once; replaces kube-proxy"},
			{cniFlannel, "Flannel and kube-proxy, Talos's own"},
		}, o.cni); err != nil {
			return err
		}
	}

	if !o.set["addresses"] && p.interactive() {
		if o.addresses, err = p.choose("How do the machines get their addresses", []choice{
			{v1alpha1.AddressesDHCP, "DHCP: reserve one per machine in your DHCP server"},
			{v1alpha1.AddressesStatic, "Static: bootstrap asks each machine's address before it installs, and writes it into its config"},
		}, o.addresses); err != nil {
			return err
		}
	}

	if err := askAdvancedVersions(p, o); err != nil {
		return err
	}

	if !o.set["secure-boot"] {
		if o.secureBoot, err = p.yesNo("Secure Boot, with signing keys of your own? Machines then boot only what you sign", false); err != nil {
			return err
		}
	}

	if !o.set["pqc"] && !w.Has(workspace.SecretsBundle) && keys.PQCSupported(o.talosVersion) {
		hintf("post-quantum: the Talos API's CA, and every certificate it signs, use ML-DSA-65;")
		hintf("talosctl must be 1.15 or later to reach the machines (etcd and Kubernetes stay ECDSA)")

		if o.pqc, err = p.yesNo("A post-quantum Talos API?", true); err != nil {
			return err
		}
	}

	if !o.set["zot"] && w.Context.Spec.Zot == nil && p.interactive() {
		hintf("a registry cache (zot) keeps every image the machines pull, so installs and upgrades")
		hintf("don't fetch them again; the machines fall back to the registries when it's down")

		if o.ownInstaller() {
			hintf("it can hold the installer thyra builds too, so you need no registry account")
		}

		cache, err := p.yesNo("Run a registry cache (zot) for the machines?", o.ownInstaller())
		if err != nil {
			return err
		}

		if cache {
			hintf("here: this machine runs it with podman or docker; for a NAS or another host,")
			hintf("give its address, and %s writes a folder that runs it there", code("thyra zot bundle"))

			if o.zot, err = p.askValid("Where the machines reach it, host[:port], or here", "here", checkZotAddress); err != nil {
				return err
			}
		}
	}

	cache := zotAddress(w, o)

	if o.ownInstaller() && o.installer == "" && p.interactive() {
		hintf("the installer is the image machines install and upgrade Talos from; thyra builds it")
		if o.secureBoot {
			hintf("signed with your keys and pushes it to a repository in any OCI registry:")
		} else {
			hintf("with the schematic's extensions and pushes it to a repository in any OCI registry:")
		}
		hintf("zot, Harbor, ghcr.io/<you>/talos-installer, docker.io/<you>/talos-installer, ...")

		def := ""
		if cache != "" {
			def = cache + defaultInstallerPath(o)
		}

		for o.installer == "" {
			if o.installer, err = p.askValid("Registry repository for it, without a tag", def, checkRepository); err != nil {
				return err
			}
		}
	}

	if o.installer != "" {
		host := registryHost(o.installer)

		switch {
		case host == cache:
			okf("the installer lives in zot: thyra pushes it with zot's admin login, the machines pull it with theirs")
		default:
			if p.interactive() && !hasRegistryLogin(w, host) {
				private, err := p.yesNo("Is it private, so the machines need a login to pull it?", host == "ghcr.io")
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
		if o.flux, err = p.yesNo("Add the Flux Operator, with a FluxInstance that syncs "+path+"/?", false); err != nil {
			return err
		}
	}

	if !o.set["tuppr"] {
		q := "Let tuppr upgrade Talos and Kubernetes? It gets os:admin on the Talos API from its namespace"
		if o.flux {
			q += ", and Flux installs it"
		}

		if o.tuppr, err = p.yesNo(q, true); err != nil {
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

	s := begin("checking that you can push to %s", repo)

	if err := imager.CanPush(ctx, repo); err != nil {
		host, _, _ := strings.Cut(repo, "/")
		s.fail("can't push to %s yet", repo)
		hintf("%s", truncate(err.Error(), 160))
		warnf("log in before thyra bootstrap pushes the installer there: docker login %s (or podman login %s)", host, host)
	} else {
		s.succeed("you can push to %s", repo)
	}

	switch {
	case login:
		okf("the machines pull it with the login in .thyra/%s", workspace.RegistryAuth)
	case strings.HasPrefix(repo, "ghcr.io/"):
		warnf("a new ghcr.io package starts private: make it public in its package settings once")
		warnf("thyra has pushed it, or keep a login for the machines: thyra talos registry-login ghcr.io")
	}
}

// ensureSecrets makes what is missing in .thyra: the bundle, the admin token, the
// private CA's certificate, the Secure Boot keys, the repository token.
// kt is the key type a new private CA gets; empty is the default.
// pqc makes a new bundle's Talos API CA post-quantum.
func ensureSecrets(p *prompter, w *workspace.Workspace, spec *v1alpha1.ClusterSpec, kt keys.KeyType, pqc bool) error {
	section("Secrets in .thyra/")
	hintf("back them up; git never sees them")

	if !w.Has(workspace.SecretsBundle) {
		data, err := keys.ClusterBundle(spec.Talos.Version, pqc)
		if err != nil {
			return err
		}

		if err := workspace.WritePrivate(w.File(workspace.SecretsBundle), data); err != nil {
			return err
		}

		what := "the cluster's Talos secrets bundle"
		if pqc {
			what += ", with a post-quantum (ML-DSA-65) Talos API CA"
		}

		item("cluster-secrets.yaml", what)
	} else if has := keys.BundleIsPQC(w.File(workspace.SecretsBundle)); pqc && !has {
		warnf("--pqc changed nothing: .thyra/cluster-secrets.yaml is there, and the machines trust its CA")
	} else if has && !keys.PQCSupported(spec.Talos.Version) {
		return fmt.Errorf("the Talos secrets in .thyra/ are post-quantum, and Talos %s can't use those: set spec.talos.version in %s/cluster.yaml to 1.15 or later, or get new ones with thyra reset --keep-keys=false",
			spec.Talos.Version, w.Path())
	}

	if _, created, err := w.EnsureToken(workspace.AdminToken); err != nil {
		return err
	} else if created {
		item("admin-token", "for Thyra's admin API")
	}

	// From the environment once, then kept: a token in a flag would show in the process list.
	for file, envVar := range map[string]string{workspace.RepoToken: "THYRA_REPO_TOKEN"} {
		if v := os.Getenv(envVar); v != "" && !w.Has(file) {
			if err := workspace.WritePrivate(w.File(file), []byte(v+"\n")); err != nil {
				return err
			}

			item(file, "from "+envVar)
		}
	}

	thyra := w.Context.Spec.Thyra
	if thyra.TLS != "" && thyra.TLS != v1alpha1.TLSPrivateCA {
		return fmt.Errorf("spec.thyra.tls %q in %s: Thyra's certificate comes from a private CA only now; set it to %s",
			thyra.TLS, w.File(workspace.ContextFile), v1alpha1.TLSPrivateCA)
	}

	{
		if have := keys.CAKeyType(w.File(workspace.CADir)); have != "" && kt != "" && have != kt {
			warnf("--key-type changed nothing: the CA in .thyra/ca has an %s key, and boot media trust it", have)
		}

		host := ""
		if u, err := url.Parse(thyra.URL); err == nil {
			host = u.Hostname()
		}

		if err := checkServerCert(w.File(workspace.CADir, keys.ServerCert), thyra.URL); err != nil || !w.Has(workspace.CADir, keys.ServerCert) {
			if err := keys.PrivateCA(w.File(workspace.CADir), kt, defaultCertNames(thyra.URL)...); err != nil {
				return err
			}

			item("ca/", "a private CA, and Thyra's certificate for "+host+" (boot media trust the CA)")
		}
	}

	if spec.Talos.SecureBoot && !w.Has(workspace.SecureBootDir, keys.UKISigningKey) {
		if err := keys.SecureBootKeys(w.File(workspace.SecureBootDir), "Talos Secure Boot"); err != nil {
			return err
		}

		item("secureboot/", "Secure Boot signing keys (machines that enrol them boot nothing else)")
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
