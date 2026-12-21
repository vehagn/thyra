package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"golang.org/x/crypto/ssh"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/source"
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
certificate, and Secure Boot keys (--secure-boot). What exists is kept. Nothing is committed: edit
cluster.yaml for your hardware, then run thyra bootstrap.
`

const bootstrapUsage = `thyra bootstrap [folder] [flags]: bring up a cluster from nothing

Runs thyra init when needed, then, each step skipped when it is done already, so it can
be run again after an interruption:
  1. commits the folder with a signed commit, and pushes it (git, signed as you sign)
  2. builds the boot ISOs (the Talos imager, in podman or docker) into .thyra/iso/
  3. runs Thyra here, holding the secrets, and waits for the machines you boot
  4. adds a Machine for each to <path>/machines/, commits and pushes
  5. Thyra hands each its config, and the machines install
  6. starts etcd, waits for Kubernetes, writes .thyra/talosconfig and .thyra/kubeconfig
Then Thyra stops; thyra serve runs it again (more machines), thyra sync applies changes.
`

// reviewSettings shows what a bootstrap goes by when .thyra/context.yaml and cluster.yaml
// were there already, so it asked nothing, and asks whether to go on.
func reviewSettings(p *prompter, w *workspace.Workspace) (bool, error) {
	inv, err := render.LoadInventory(w.ClusterDir())
	if err != nil {
		return false, err
	}

	spec, t := inv.Spec, inv.Spec.Talos

	runs := t.Version
	if d, err := distro.Get(t.Distribution); err == nil {
		runs = d.Title + " " + t.Version
	}

	if t.ExtensionsVersion != "" {
		runs += ", extensions " + t.ExtensionsVersion
	}

	installer := t.Installer
	if installer == "" {
		installer = "the Image Factory"
	}

	secureBoot := "no"
	if t.SecureBoot {
		secureBoot = "yes"
	}

	zot := "none"
	if z := w.Context.Spec.Zot; z != nil {
		zot = z.Address
	}

	cni := "Flannel and kube-proxy (Talos's own)"
	if _, err := os.Stat(filepath.Join(w.ClusterDir(), "controlplane", "cilium-install.yaml")); err == nil {
		cni = "Cilium (controlplane/cilium-install.yaml)"
	}

	machines := "none yet"
	if n := len(inv.Machines); n > 0 {
		names := make([]string, n)
		for i, m := range inv.Machines {
			names[i] = m.Name
		}

		machines = strings.Join(names, ", ")
	}

	section("Settings")
	hintf("from %s/cluster.yaml and .thyra/context.yaml, which were there; edit them to change these", w.Path())

	for _, row := range [][2]string{
		{"cluster", inv.Cluster.Name},
		{"endpoint", spec.Endpoint},
		{"runs", runs},
		{"installer", installer},
		{"Secure Boot", secureBoot},
		{"CNI", cni},
		{"machines", machines},
		{"enrolment", orDefault(spec.Enrolment.URL, orDefault(w.Context.Spec.Thyra.URL, "not set"))},
		{"git", "branch " + w.Branch() + ", folder " + w.Path() + "/"},
		{"zot", zot},
	} {
		say("     %s %s", ui.style(styleDim, fmt.Sprintf("%-12s", row[0])), row[1])
	}

	if !p.interactive() {
		return true, nil
	}

	ok, err := p.yesNo("Go on with these?", true)
	if err == nil && !ok {
		say("\nEdit %s/cluster.yaml (and .thyra/context.yaml), then run %s again.", w.Path(), code("thyra bootstrap"))
	}

	return ok, err
}

// bootstrapOptions are the flags of thyra init and thyra bootstrap.
type bootstrapOptions struct {
	folder       string
	clone        string
	branch       string
	newBranch    bool
	path         string
	repoURL      string
	name         string
	distribution string
	cni          string
	talosVersion string
	extensions   string
	arch         string
	thyraURL     string
	secureBoot   bool
	installer    string
	flux         bool
	fluxPath     string
	tuppr        bool
	kubeVersion  string
	zot          string
	yes          bool
	set          map[string]bool // the flags given, or set by ~/.config/thyra
	explicit     map[string]bool // the flags given on the command line

	// bootstrap only
	nodes         string
	controlPlanes int
	sharedISO     bool
	noPush        bool
	keyType       string
	pqc           bool
	// unreachableInstaller goes on when this machine can't reach the installer's registry.
	unreachableInstaller bool
	timeout              time.Duration
}

func bootstrapFlags(name, usage string, o *bootstrapOptions, full bool) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)

	fs.StringVar(&o.clone, "clone", "", "clone this repository into the folder first (it may be empty)")
	fs.StringVar(&o.branch, "branch", "", "the branch Thyra follows (default: the checked-out one, or main)")
	fs.BoolVar(&o.newBranch, "new-branch", false, "create --branch from what is checked out")
	fs.StringVar(&o.path, "path", workspace.DefaultPath, "folder in the repository for cluster.yaml and the Talos documents")
	fs.StringVar(&o.repoURL, "repo-url", "", "URL Thyra in the cluster and Flux fetch the repository from (default: origin's)")
	fs.StringVar(&o.name, "name", "", "the cluster's name (default: the folder's)")
	fs.StringVar(&o.distribution, "distribution", distro.HeimdallOS, "which Talos: heimdallos (HeimdallOS, a community fork of Talos Linux with the same API; it has no Image Factory, so thyra builds its installer and keeps it in --installer, else in zot here) or talos (Talos Linux, from Sidero Labs)")
	fs.StringVar(&o.cni, "cni", "cilium", "the cluster's CNI: cilium (a Job Talos applies installs it, and it replaces kube-proxy) or flannel (Talos's own, with kube-proxy)")
	fs.StringVar(&o.talosVersion, "talos-version", "", "Talos version (default: "+distro.DefaultHeimdallOSVersion+" for HeimdallOS, "+defaultTalosVersion()+" for Talos Linux)")
	fs.StringVar(&o.extensions, "extensions-version", "", "the siderolabs/extensions release the schematic's official extensions come from (default: the Talos version; with --distribution heimdallos: "+distro.DefaultHeimdallOSExtensions+")")
	fs.StringVar(&o.arch, "arch", "amd64", "amd64 or arm64")
	fs.StringVar(&o.thyraURL, "thyra-url", "", "where machines reach Thyra (default https://<this machine's address>:8443)")
	fs.BoolVar(&o.secureBoot, "secure-boot", false, "Secure Boot with signing keys of your own: thyra makes the keys and signs the boot ISOs and the installer with them (the installer goes to --installer, else to zot here)")
	fs.StringVar(&o.installer, "installer", "", "registry repository for your own Talos installer, the image machines install and upgrade Talos from, in any OCI registry, e.g. ghcr.io/you/talos-installer (no tag: the Talos version is the tag). With --secure-boot the installer is signed with your keys and needs a repository: with --zot it defaults to <zot>/talos/installer. Without it, machines use the Image Factory's")
	fs.BoolVar(&o.flux, "flux-operator", false, "add the Flux Operator and a FluxInstance that syncs --flux-path")
	fs.StringVar(&o.fluxPath, "flux-path", "", "folder Flux syncs (default clusters/<name>)")
	fs.BoolVar(&o.tuppr, "tuppr", false, "let tuppr (github.com/home-operations/tuppr) upgrade Talos and Kubernetes: grant it the Talos API, and with --flux-operator install it with a TalosUpgrade and a KubernetesUpgrade")
	fs.StringVar(&o.kubeVersion, "kubernetes-version", render.DefaultKubernetesVersion(), "Kubernetes version new machines get, written into cluster.yaml")
	fs.StringVar(&o.zot, "zot", "", "a registry cache (zot) the machines pull every image through: here (this machine; thyra bootstrap runs it), or host[:port] of the host that will run it (thyra zot bundle). Without it, the machines pull straight from the registries")
	fs.StringVar(&o.keyType, "key-type", "", "key of a new private CA and of the certificates it signs (Thyra's, zot's): ecdsa-p384 (default, as Talos makes its own CAs) or ecdsa-p256")
	fs.BoolVar(&o.pqc, "pqc", false, "post-quantum Talos API: its CA, and every certificate it signs, ML-DSA-65 (Talos 1.15 and later; etcd and Kubernetes stay ECDSA). The default from Talos 1.15 on; --pqc=false for the classic P-384 CA")
	fs.BoolVar(&o.yes, "yes", false, "ask nothing: take every default and confirm every step")

	if full {
		fs.StringVar(&o.nodes, "nodes", "", "machine names, comma-separated, or how many (node-1, node-2, ...); default 1")
		fs.IntVar(&o.controlPlanes, "controlplanes", 0, "how many control planes there should be (default: 3 once there are three machines, else 1, never 2; the rest are workers)")
		fs.BoolVar(&o.sharedISO, "shared-iso", false, "one ISO, with one token, for every machine; they are named in the order of their addresses")
		fs.BoolVar(&o.noPush, "no-push", false, "commit, but don't push")
		fs.BoolVar(&o.unreachableInstaller, "allow-unreachable-installer", false, "go on when this machine can't reach the installer's registry but the machines can (the installer must be there already)")
		fs.DurationVar(&o.timeout, "timeout", time.Hour, "how long to wait for machines and the cluster")
	}

	return fs
}

func parseBootstrap(fs *flag.FlagSet, o *bootstrapOptions, args []string) error {
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}

	switch len(pos) {
	case 0:
		o.folder = "."
	case 1:
		o.folder = pos[0]
	default:
		return errors.New("name one folder")
	}

	o.set, o.explicit = map[string]bool{}, map[string]bool{}
	fs.Visit(func(f *flag.Flag) { o.set[f.Name], o.explicit[f.Name] = true, true })

	if o.newBranch && o.branch == "" {
		return errors.New("--new-branch needs --branch")
	}

	if o.keyType != "" {
		if _, err := keys.ParseKeyType(o.keyType); err != nil {
			return fmt.Errorf("--key-type: %w", err)
		}
	}

	if _, err := distro.Get(o.distribution); err != nil {
		return fmt.Errorf("--%w", err)
	}

	if o.cni != cniCilium && o.cni != cniFlannel {
		return fmt.Errorf("--cni %q: want %s or %s", o.cni, cniCilium, cniFlannel)
	}

	o.versionDefaults()

	return nil
}

// The CNIs thyra init offers.
const (
	cniCilium  = "cilium"
	cniFlannel = "flannel"
)

// versionDefaults fills in the versions no flag gave, for the distribution. HeimdallOS's
// are its own: the Talos library's is no HeimdallOS release, and its extensions come from
// the siderolabs/extensions release built for its kernel.
func (o *bootstrapOptions) versionDefaults() {
	heimdall := o.distribution == distro.HeimdallOS

	if !o.set["talos-version"] {
		o.talosVersion = defaultTalosVersion()
		if heimdall {
			o.talosVersion = distro.DefaultHeimdallOSVersion
		}
	}

	if !o.set["extensions-version"] {
		o.extensions = ""
		if heimdall {
			o.extensions = distro.DefaultHeimdallOSExtensions
		}
	}
}

// ownInstaller reports whether the cluster needs an installer of its own: for Secure
// Boot, or for a distribution without an Image Factory.
func (o *bootstrapOptions) ownInstaller() bool {
	return o.secureBoot || !distro.MustGet(o.distribution).HasFactory()
}

// defaultTalosVersion is the Talos version Thyra was built against.
func defaultTalosVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, d := range info.Deps {
			if d.Path == "github.com/siderolabs/talos/pkg/machinery" && strings.HasPrefix(d.Version, "v") {
				return d.Version
			}
		}
	}

	return "v1.15.0-rc.0"
}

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
			"1. Edit "+w.Path()+"/ for your hardware:",
			"   · the schematic in cluster.yaml: extensions your NICs and CPU need",
			"   · the install disk in common/install.yaml",
			"2. Run `thyra bootstrap`: it commits, builds boot media and enrols",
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

	w, created, err := ensureContext(p, g, o)
	if err != nil {
		return nil, nil, err
	}

	if !created {
		infof(".thyra/context.yaml is there: its settings stand (edit it to change them)")
		ignoredFlags(o, ".thyra/context.yaml is there, so edit it instead", "thyra-url", "repo-url")
	}

	// The scaffold: the cluster's folder, and Flux's.
	inv, err := render.LoadInventory(w.ClusterDir())
	if err == nil {
		infof("%s/cluster.yaml is there: cluster %s, Talos %s", w.Path(), inv.Cluster.Name, inv.Spec.Talos.Version)
		ignoredFlags(o, w.Path()+"/cluster.yaml is there, so edit it instead",
			"name", "distribution", "cni", "talos-version", "extensions-version", "kubernetes-version", "arch", "secure-boot",
			"installer", "flux-operator", "flux-path", "tuppr")
		ignoredFlags(o, "the cluster exists, so set zot up with thyra zot config instead", "zot")
	}

	var written []string

	if err != nil {
		if _, statErr := os.Stat(filepath.Join(w.ClusterDir(), render.ClusterFile)); statErr == nil {
			return nil, nil, err // there, but broken: don't paper over it
		}

		if written, err = writeScaffold(p, w, o); err != nil {
			return nil, nil, err
		}

		if inv, err = render.LoadInventory(w.ClusterDir()); err != nil {
			return nil, nil, err
		}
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
		if thyraURL, err = p.askValid("Where machines reach Thyra (this machine, as they see it)", "https://"+localAddress()+":8443", checkThyraURL); err != nil {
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
		warnf("no remote yet: add one (git remote add origin <url>) before Thyra moves into the cluster")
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

		v.Flux = &scaffold.Flux{URL: repoURL, Branch: w.Branch(), Path: orDefault(o.fluxPath, "clusters/"+name)}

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
		if address == "here" {
			address = localAddress()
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
		if o.distribution, err = p.choose("Which Talos", []choice{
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
			{cniCilium, "Cilium " + scaffold.CiliumVersion + ", installed once by a Job Talos applies; replaces kube-proxy"},
			{cniFlannel, "Flannel and kube-proxy, Talos's own"},
		}, o.cni); err != nil {
			return err
		}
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

	return nil
}

// zotAddress is where the machines reach the registry cache, host:port: the one --zot
// or the wizard chose, else the workspace's; empty without one.
func zotAddress(w *workspace.Workspace, o *bootstrapOptions) string {
	address := o.zot
	if address == "here" {
		address = localAddress()
	}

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
	} else if pqc && !keys.BundleIsPQC(w.File(workspace.SecretsBundle)) {
		warnf("--pqc changed nothing: .thyra/cluster-secrets.yaml is there, and the machines trust its CA")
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

func cmdBootstrap(args []string) error {
	var o bootstrapOptions

	fs := bootstrapFlags("bootstrap", bootstrapUsage, &o, true)
	if err := parseBootstrap(fs, &o, args); err != nil {
		return err
	}

	p := newPrompter(o.yes)

	w, written, err := initWorkspace(p, &o)
	if err != nil {
		return err
	}

	if len(written) > 0 && p.interactive() {
		box("Before the bootstrap",
			"Now is the time to edit "+w.Path()+"/ for your hardware:",
			"· the schematic in cluster.yaml: extensions your NICs and CPU need",
			"· the install disk in common/install.yaml",
		)

		if ok, err := p.confirm("Go on with the bootstrap?"); err != nil || !ok {
			if err == nil {
				say("\nRun %s again when you are ready.", code("thyra bootstrap"))
			}

			return err
		}
	} else if len(written) == 0 {
		// Nothing asked: the settings come from files there already. Show them, and on a
		// terminal ask, so a stale cluster.yaml is caught before it is committed.
		if ok, err := reviewSettings(p, w); err != nil || !ok {
			return err
		}
	}

	// From here on the workspace's settings are the defaults of every command.
	os.Setenv("THYRA_WORKSPACE", w.Root)

	if err := applyWorkspace(); err != nil {
		return err
	}

	ctx, stop := signalContext()
	defer stop()

	ctx, cancel := context.WithTimeout(ctx, o.timeout+30*time.Minute)
	defer cancel()

	b := &bootstrapper{o: &o, p: p, w: w, g: gitRepo{dir: w.Root}}

	return b.run(ctx)
}

// bootstrapper is one run of thyra bootstrap after init.
type bootstrapper struct {
	o *bootstrapOptions
	p *prompter
	w *workspace.Workspace
	g gitRepo

	inv    *render.Inventory
	client *client
}

func (b *bootstrapper) run(ctx context.Context) error {
	if err := b.reload(); err != nil {
		return err
	}

	// Every question before the slow steps, so nobody waits for an installer build to be
	// asked how many machines there are.
	names, err := b.nodeNames()
	if err != nil {
		return err
	}

	if err := b.signing(); err != nil {
		return err
	}

	if err := b.commitAndPush("thyra bootstrap: cluster " + b.inv.Cluster.Name); err != nil {
		return err
	}

	// zot first: the installer may live in it.
	if err := b.registryCache(ctx); err != nil {
		return err
	}

	if err := b.installer(ctx); err != nil {
		return err
	}

	isos, err := b.isos(ctx, names)
	if err != nil {
		return err
	}

	section("Thyra")

	stopServer, err := b.startThyra(ctx)
	if err != nil {
		return err
	}
	defer stopServer()

	if err := b.enrol(ctx, names, isos); err != nil {
		return err
	}

	if err := b.install(ctx); err != nil {
		return err
	}

	if err := b.etcd(ctx); err != nil {
		return err
	}

	b.done()

	return nil
}

// registryCache runs zot here when the cluster has one at this machine's address, and
// otherwise checks that the one elsewhere answers.
func (b *bootstrapper) registryCache(ctx context.Context) error {
	spec := b.w.Context.Spec.Zot
	if spec == nil {
		return nil
	}

	section("Registry cache")

	host, _, err := zot.SplitAddress(spec.Address)
	if err != nil {
		return err
	}

	if isLocalAddress(host) {
		return startZot(ctx, b.w)
	}

	pw, err := b.w.ReadSecret(filepath.Join(workspace.ZotDir, "machine-password"))
	if err != nil {
		return err
	}

	if status, err := zotGet(ctx, b.w, spec.Address, "/v2/", zot.MachineUser, pw, nil); err != nil || status != http.StatusOK {
		warnf("zot at %s doesn't answer yet: the machines pull straight from the registries until it does", spec.Address)
		hintf("%s writes a folder that runs it there", code("thyra zot bundle <folder>"))

		return nil
	}

	okf("zot answers at %s", spec.Address)

	return nil
}

func (b *bootstrapper) reload() error {
	inv, err := render.LoadInventory(b.w.ClusterDir())
	if err != nil {
		return err
	}

	b.inv = inv

	return nil
}

// signing makes sure git signs commits with an SSH or OpenPGP key, and that Thyra
// trusts it.
func (b *bootstrapper) signing() error {
	section("Signing")
	hintf("Thyra acts only on commits signed by a key in your allowed_signers or allowed_pgp_keys.asc")

	key, err := b.g.signingKey()
	if err != nil {
		return err
	}

	if key.format == "openpgp" {
		return b.trustPGP(key)
	}

	return b.trustSSH(key.ssh)
}

func (b *bootstrapper) trustSSH(key string) error {
	file := env("THYRA_ALLOWED_SIGNERS", allowedSignersDefault())

	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(key))
	if err != nil {
		return fmt.Errorf("your signing key %q: %w", truncate(key, 40), err)
	}

	if signers, err := source.LoadSigners(file); err == nil {
		for _, s := range signers {
			if s.Key != nil && bytes.Equal(s.Key.Marshal(), pub.Marshal()) {
				okf("%s trusts your signing key", file)
				os.Setenv("THYRA_ALLOWED_SIGNERS", file)

				return nil
			}
		}
	}

	key = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))

	email := orDefault(b.g.config("user.email"), "you")
	line := fmt.Sprintf("%s namespaces=\"git\" %s\n", email, key)

	if ok, err := b.p.confirm(fmt.Sprintf("Add your signing key (%s) to %s?", truncate(key, 40), file)); err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("add your SSH signing key to %s first: %s", file, strings.TrimSpace(line))
	}

	if err := appendPrivate(file, []byte(line)); err != nil {
		return err
	}

	os.Setenv("THYRA_ALLOWED_SIGNERS", file)
	okf("added to %s: Thyra trusts commits signed with it", file)

	return nil
}

// trustPGP is trustSSH for a GnuPG key: the file holds armored public keys, and the key
// counts as there when every key gpg exported for it is, by fingerprint.
func (b *bootstrapper) trustPGP(key signingKey) error {
	file := env("THYRA_ALLOWED_PGP_KEYS", allowedPGPKeysDefault())

	mine, err := source.ParsePGPKeys(key.pgp)
	if err != nil {
		return fmt.Errorf("your OpenPGP key %s: %w", key.id, err)
	}

	fingerprints := make([]string, len(mine))
	for i, e := range mine {
		fingerprints[i] = fmt.Sprintf("%X", e.PrimaryKey.Fingerprint)
	}

	if trusted, err := source.LoadPGPKeys(file); err == nil {
		have := map[string]bool{}
		for _, e := range trusted {
			have[fmt.Sprintf("%X", e.PrimaryKey.Fingerprint)] = true
		}

		all := true
		for _, f := range fingerprints {
			all = all && have[f]
		}

		if all {
			okf("%s trusts your OpenPGP key", file)
			os.Setenv("THYRA_ALLOWED_PGP_KEYS", file)

			return nil
		}
	}

	what := "key " + strings.Join(fingerprints, ", ")
	if len(fingerprints) > 1 {
		what = fmt.Sprintf("%d keys gpg has for %s (%s)", len(fingerprints), key.id, strings.Join(fingerprints, ", "))
	}

	if ok, err := b.p.confirm(fmt.Sprintf("Add your OpenPGP %s to %s?", what, file)); err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("add your OpenPGP key to %s first: gpg --armor --export %s >> %s", file, key.id, file)
	}

	if err := appendPrivate(file, key.pgp); err != nil {
		return err
	}

	os.Setenv("THYRA_ALLOWED_PGP_KEYS", file)
	okf("added to %s: Thyra trusts commits signed with it", file)

	return nil
}

// appendPrivate appends data to a file only you can read, making it and its folder.
func appendPrivate(file string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}

	f, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}

	if _, err := f.Write(data); err != nil {
		f.Close()

		return err
	}

	return f.Close()
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}

	return s[:n] + "..."
}

// commitAndPush commits the cluster's folders, signed, and pushes them. It shows what
// the commit holds first and, on a terminal without --yes, asks.
func (b *bootstrapper) commitAndPush(message string) error {
	paths := []string{b.w.Path(), ".gitignore"}

	for _, f := range []string{scaffold.BootstrapPath, "clusters", scaffold.TupprPath} {
		if _, err := os.Stat(filepath.Join(b.w.Root, f)); err == nil {
			paths = append(paths, f)
		}
	}

	changed, err := b.g.stage(paths...)
	if err != nil {
		return err
	}

	push := !b.o.noPush && b.g.remoteURL() != ""

	if changed {
		ok, err := b.previewCommit(message, push, paths)
		if err != nil {
			return err
		}

		if !ok {
			return fmt.Errorf("stopped before committing: the changes stay staged (git diff --cached; git restore --staged %s undoes that). "+
				"Run thyra bootstrap again to commit them", strings.Join(paths, " "))
		}

		if err := b.g.commitStaged(message); err != nil {
			return err
		}

		okf("signed commit: %s", ui.style(styleBold, message))
	}

	if !push {
		return nil
	}

	if ahead, _ := b.g.run("rev-list", "--count", "@{upstream}..HEAD"); ahead == "0" {
		return nil
	}

	infof("git push origin %s", b.w.Branch())

	if err := b.g.push(b.w.Branch()); err != nil {
		return err
	}

	okf("pushed to %s: Thyra follows this branch as it is, no pull request needed", ui.style(styleBold, b.w.Branch()))

	return nil
}

// previewCommit shows what the commit would hold and asks whether to make it: d shows
// the whole diff, then asks again. With --yes, or not on a terminal, it only shows.
func (b *bootstrapper) previewCommit(message string, push bool, paths []string) (bool, error) {
	summary, err := b.g.stagedSummary(paths...)
	if err != nil {
		return false, err
	}

	infof("the commit %s, on branch %s:", ui.style(styleBold, message), ui.style(styleBold, b.w.Branch()))

	// git indents each line by one space; run trims the first one's.
	for _, l := range strings.Split(summary, "\n") {
		say("       %s", strings.TrimPrefix(l, " "))
	}

	if !b.p.interactive() {
		return true, nil
	}

	question := "Commit it, signed"
	if push {
		question += ", and push to origin"
	}

	question += "? (d: show the diff)"

	for {
		fmt.Fprint(b.p.out, promptLine(question, "Y/n/d"))

		line, err := b.p.readLine()
		if err != nil && !errors.Is(err, io.EOF) {
			return false, err
		}

		switch strings.ToLower(strings.TrimSpace(line)) {
		case "", "y", "yes":
			return true, nil
		case "n", "no":
			return false, nil
		case "d", "diff":
			if err := b.g.showStaged(paths...); err != nil {
				return false, err
			}
		}

		if errors.Is(err, io.EOF) {
			return false, nil
		}
	}
}

// installer pushes the installer of our own (Secure Boot, or spec.talos.installer)
// when its registry doesn't have it yet, and registers the schematic with the Image
// Factory otherwise.
func (b *bootstrapper) installer(ctx context.Context) error {
	spec := &b.inv.Spec
	if spec.Talos.Installer == "" {
		if len(spec.Talos.Schematic.Customization.SystemExtensions.OfficialExtensions) == 0 &&
			len(spec.Talos.Schematic.Customization.ExtraKernelArgs) == 0 {
			return nil
		}

		section("Image Factory")
		hintf("registering the schematic, so it serves the installer")

		id, err := registerSchematic(ctx, env("TALOS_FACTORY_URL", defaultFactory), spec)
		if err != nil {
			warnf("could not register it (%v): run thyra talos schematic --register before machines install", err)
		} else {
			okf("schematic %s", id)
		}

		return nil
	}

	section("Installer %s:%s", spec.Talos.Installer, spec.Talos.Version)

	ref := spec.Talos.Installer + ":" + spec.Talos.Version

	askCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	ok, err := imager.Exists(askCtx, ref, registryOptions(b.w, spec.Talos.Installer)...)

	switch {
	case err != nil && b.o.unreachableInstaller:
		warnf("can't reach %s from here (%v): the machines must find %s there", registryHost(spec.Talos.Installer), err, ref)
	case err != nil:
		// The machines install from it: without it, every install would fail later, at
		// the machines, where it is harder to see why.
		hint := "check the address and your login, then run thyra bootstrap again"
		if inZot(b.w, spec.Talos.Installer) {
			hint = "start zot there first (thyra zot bundle <folder> writes what runs it), then run thyra bootstrap again"
		}

		return fmt.Errorf("can't reach %s to put the installer there, and the machines install from it: %s; "+
			"--allow-unreachable-installer goes on if only the machines reach it and the installer is there already (%w)",
			registryHost(spec.Talos.Installer), hint, err)
	case ok:
		okf("the registry has it")
	default:
		if _, err := buildInstaller(ctx, b.w, spec, ""); err != nil {
			return err
		}
	}

	return nil
}

// nodeNames are the machines to wait for, from --nodes.
func (b *bootstrapper) nodeNames() ([]string, error) {
	spec := b.o.nodes
	if spec == "" {
		var err error
		if spec, err = b.p.askValid("How many machines, or their names (comma-separated)", "1", func(s string) error {
			_, err := parseNodes(s)

			return err
		}); err != nil {
			return nil, err
		}
	}

	return parseNodes(spec)
}

// parseNodes reads --nodes: a count, or names.
func parseNodes(spec string) ([]string, error) {
	if n, err := strconv.Atoi(spec); err == nil {
		if n < 1 || n > 64 {
			return nil, fmt.Errorf("%d machines: 1 to 64, please", n)
		}

		names := make([]string, n)
		for i := range names {
			names[i] = fmt.Sprintf("node-%d", i+1)
		}

		return names, nil
	}

	var names []string

	for n := range strings.SplitSeq(spec, ",") {
		n = strings.TrimSpace(n)
		if !regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`).MatchString(n) || slices.Contains(names, n) {
			return nil, fmt.Errorf("%q is not a machine name (lower case, digits and -), or is there twice", n)
		}

		names = append(names, n)
	}

	return names, nil
}

// sharedToken names the token of a --shared-iso.
const sharedToken = "shared"

// isos builds the boot ISOs that are not there yet: one per machine that is not in
// machines/ yet, or one shared. An ISO that exists is used as it is: delete it to have it
// built again (after a change to the schematic, say).
func (b *bootstrapper) isos(ctx context.Context, names []string) (map[string]string, error) {
	var missing []string

	for _, n := range names {
		if _, enrolled := b.inv.Machine(n); !enrolled {
			missing = append(missing, n)
		}
	}

	isos := map[string]string{}
	if len(missing) == 0 {
		return isos, nil
	}

	section("Boot media")

	if b.o.sharedISO {
		missing = []string{sharedToken}
	}

	for _, n := range missing {
		path := isoPath(b.w, n, b.inv.Spec.Talos.Version)
		isos[n] = path

		if _, err := os.Stat(path); err == nil {
			okf("%s is there %s", path, ui.style(styleDim, "(delete it to build it again)"))

			continue
		}

		if _, err := buildISO(ctx, b.w, &b.inv.Spec, b.w.ClusterDir(), n, path); err != nil {
			return nil, err
		}
	}

	return isos, nil
}

// startThyra runs Thyra in this process, unless one answers at the Context's URL already
// (thyra serve in another terminal). It returns how to stop it.
func (b *bootstrapper) startThyra(ctx context.Context) (func(), error) {
	b.client = b.localClient()

	if _, err := b.client.do(http.MethodGet, "/v1/machines", nil); err == nil {
		okf("Thyra answers at %s already: using it", b.client.base)

		return func() {}, nil
	}

	logFile := b.w.File(workspace.StateDir, "thyra.log")
	if err := os.MkdirAll(filepath.Dir(logFile), 0o700); err != nil {
		return nil, err
	}

	log, err := os.OpenFile(logFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}

	setDefault("THYRA_INTERVAL", "10s")
	setDefault("THYRA_HOLD", (b.o.timeout + 30*time.Minute).String())

	srvCtx, cancel := context.WithCancel(ctx)
	errc := make(chan error, 1)

	go func() { errc <- serveContext(srvCtx, nil, log) }()

	stop := func() {
		cancel()
		<-errc
		log.Close()
	}

	deadline := time.Now().Add(2 * time.Minute)

	for {
		if _, err := b.client.do(http.MethodGet, "/v1/machines", nil); err == nil {
			break
		}

		select {
		case err := <-errc:
			log.Close()
			cancel()

			return nil, fmt.Errorf("Thyra stopped (its log: %s): %w", logFile, err)
		case <-time.After(time.Second):
		}

		if time.Now().After(deadline) {
			stop()

			return nil, fmt.Errorf("Thyra did not answer at %s (its log: %s)", b.client.base, logFile)
		}
	}

	okf("Thyra runs here until the bootstrap ends, at %s", ui.style(styleBold, b.w.Context.Spec.Thyra.URL))
	hintf("its log: %s", logFile)

	return stop, nil
}

// localClient talks to Thyra on this machine: at 127.0.0.1 and the URL's port, checking
// the certificate against the URL's host, so it works before the network machines reach
// it at exists (a lab bridge).
func (b *bootstrapper) localClient() *client {
	u, _ := url.Parse(b.w.Context.Spec.Thyra.URL)
	port := orDefault(u.Port(), "8443")

	if l := b.w.Context.Spec.Thyra.Listen; l != "" {
		if _, p, err := net.SplitHostPort(l); err == nil && p != "" {
			port = p
		}
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	tlsConfig := &tls.Config{ServerName: u.Hostname(), MinVersion: tls.VersionTLS12}

	if ca := os.Getenv("THYRA_CA_CERT"); ca != "" {
		if pem, err := os.ReadFile(ca); err == nil {
			pool, _ := x509.SystemCertPool()
			if pool == nil {
				pool = x509.NewCertPool()
			}

			pool.AppendCertsFromPEM(pem)
			tlsConfig.RootCAs = pool
		}
	}

	transport.TLSClientConfig = tlsConfig
	token, _ := b.w.ReadSecret(workspace.AdminToken)

	return &client{base: "https://" + net.JoinHostPort("127.0.0.1", port), token: token,
		http: &http.Client{Timeout: 30 * time.Second, Transport: transport}}
}

// enrol waits for the machines that are not in machines/ yet, adds a Machine for each,
// and commits.
func (b *bootstrapper) enrol(ctx context.Context, names []string, isos map[string]string) error {
	var missing []string

	for _, n := range names {
		if _, ok := b.inv.Machine(n); !ok {
			missing = append(missing, n)
		}
	}

	if len(missing) == 0 {
		okf("every machine is in %s/machines already", b.w.Path())

		return nil
	}

	section("Boot %d machine(s) from the boot media", len(missing))

	paths := make([]string, 0, len(isos))
	for _, p := range isos {
		paths = append(paths, p)
	}

	slices.Sort(paths)

	steps := []string{"In another terminal, write each to its boot medium (a USB stick,", "an SD card, an eMMC in an adapter):"}
	for _, p := range paths {
		steps = append(steps, "  `thyra node flash "+strings.TrimSuffix(filepath.Base(p), "-"+b.inv.Spec.Talos.Version+".iso")+" <disk>`")
	}

	steps = append(steps, "Then boot each machine from it, with the empty install disk", "before it in the boot order.")
	box("Your turn", steps...)

	waiting := begin("waiting for %s to ask for a config %s", strings.Join(missing, ", "), ui.style(styleDim, "(up to "+b.o.timeout.String()+")"))
	defer waiting.end()

	hashes := map[string]string{} // token hash → machine name
	if !b.o.sharedISO {
		for _, n := range missing {
			t, err := b.w.NodeToken(n)
			if err != nil {
				return err
			}

			hashes[workspace.SHA256(t)] = n
		}
	}

	shared := ""
	if b.o.sharedISO {
		t, err := b.w.NodeToken(sharedToken)
		if err != nil {
			return err
		}

		shared = workspace.SHA256(t)
	}

	known := map[string]bool{}
	for _, m := range b.inv.Machines {
		known[m.UUID] = true
	}

	found := map[string]Machine{} // name → machine
	seen := map[string]bool{}
	deadline := time.Now().Add(b.o.timeout)

	for len(found) < len(missing) {
		pending, err := b.pending()
		if err != nil {
			return err
		}

		var sharedSeen []Machine

		for _, m := range pending {
			if known[m.UUID] {
				continue
			}

			switch {
			case shared != "" && m.TokenSHA256 == shared:
				sharedSeen = append(sharedSeen, m)
			case hashes[m.TokenSHA256] != "":
				if n := hashes[m.TokenSHA256]; found[n].UUID == "" {
					found[n] = m
					okf("%s asked: uuid %s, seen from %s", ui.style(styleBold, n), m.UUID, m.RemoteAddr)
				}
			case !seen[m.UUID]:
				seen[m.UUID] = true
				warnf("%s (seen from %s) has a token this bootstrap did not make: left alone", m.UUID, m.RemoteAddr)
			}
		}

		if shared != "" && len(sharedSeen) >= len(missing) {
			sortByAddress(sharedSeen)

			for i, n := range missing {
				found[n] = sharedSeen[i]
				okf("%s asked: uuid %s, seen from %s", ui.style(styleBold, n), sharedSeen[i].UUID, sharedSeen[i].RemoteAddr)
			}
		}

		if len(found) == len(missing) {
			waiting.succeed("all %d machine(s) asked", len(missing))

			break
		}

		waiting.update("waiting for the machines to ask for a config: %d of %d %s", len(found), len(missing), ui.style(styleDim, "(up to "+b.o.timeout.String()+")"))

		if time.Now().After(deadline) {
			return fmt.Errorf("gave up after %s: %d of %d machines showed up (thyra bootstrap again goes on waiting)", b.o.timeout, len(found), len(missing))
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}

	return b.addMachines(missing, found)
}

func (b *bootstrapper) pending() ([]Machine, error) {
	out, err := b.client.do(http.MethodGet, "/v1/machines", nil)
	if err != nil {
		return nil, err
	}

	var list struct{ Machines []Machine }
	if err := json.Unmarshal(out, &list); err != nil {
		return nil, err
	}

	var pending []Machine

	for _, m := range list.Machines {
		if m.State == StatePending {
			pending = append(pending, m)
		}
	}

	return pending, nil
}

func sortByAddress(ms []Machine) {
	slices.SortFunc(ms, func(a, b Machine) int {
		ia, ib := net.ParseIP(a.RemoteAddr), net.ParseIP(b.RemoteAddr)
		if ia == nil || ib == nil {
			return strings.Compare(a.RemoteAddr, b.RemoteAddr)
		}

		return slices.Compare(ia.To16(), ib.To16())
	})
}

// addMachines writes a Machine for each, sets the endpoint to the first control plane's
// address if there is none, and commits.
func (b *bootstrapper) addMachines(names []string, found map[string]Machine) error {
	section("Machines in %s/machines", b.w.Path())

	cps := 0
	for _, m := range b.inv.Machines {
		if m.Role == render.RoleControlPlane {
			cps++
		}
	}

	add := newControlPlanes(cps, len(b.inv.Machines), len(names), b.o.controlPlanes)

	var firstCP string

	for _, n := range names {
		m := found[n]
		role := v1alpha1.RoleWorker

		if add > 0 {
			role = v1alpha1.RoleControlPlane
			add--

			if firstCP == "" {
				firstCP = m.RemoteAddr
			}
		}

		doc := v1alpha1.NewMachine(n, v1alpha1.MachineSpec{
			Role: role, UUID: m.UUID, Serial: m.Serial, MAC: m.MAC, TokenSHA256: m.TokenSHA256, Address: m.RemoteAddr,
		})

		data, err := v1alpha1.Marshal(doc)
		if err != nil {
			return err
		}

		file := filepath.Join(b.w.ClusterDir(), render.MachinesFolder, n+".yaml")
		if err := os.WriteFile(file, data, 0o644); err != nil {
			return err
		}

		item(filepath.Join(render.MachinesFolder, n+".yaml"), fmt.Sprintf("%s at %s", role, m.RemoteAddr))
	}

	if b.inv.Cluster.Endpoint == "" && firstCP != "" {
		if err := setEndpoint(filepath.Join(b.w.ClusterDir(), render.ClusterFile), "https://"+net.JoinHostPort(firstCP, "6443")); err != nil {
			return err
		}

		item("cluster.yaml", fmt.Sprintf("endpoint https://%s (the first control plane; put a VIP here later)", net.JoinHostPort(firstCP, "6443")))
	}

	if err := b.commitAndPush("thyra bootstrap: enrol " + strings.Join(names, ", ")); err != nil {
		return err
	}

	return b.reload()
}

// newControlPlanes is how many of the new machines become control planes. --controlplanes
// says how many there should be in all; by default three once there are three machines,
// else one, and never an even number: etcd with two members stops when either does,
// which is worse than one.
func newControlPlanes(have, machines, adding, want int) int {
	if want > 0 {
		return max(0, min(want-have, adding))
	}

	want = 1
	if machines+adding >= 3 {
		want = 3
	}

	add := max(0, min(want-have, adding))
	if (have+add)%2 == 0 && add > 0 {
		add--
	}

	return add
}

var endpointLine = regexp.MustCompile(`(?m)^(\s*endpoint:)\s*.*$`)

// setEndpoint sets spec.endpoint in cluster.yaml, keeping the comments.
func setEndpoint(file, endpoint string) error {
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}

	if !endpointLine.Match(data) {
		return fmt.Errorf("%s: no endpoint line to fill in: set spec.endpoint to %s", file, endpoint)
	}

	data = endpointLine.ReplaceAll(data, []byte("${1} "+endpoint))

	return os.WriteFile(file, data, 0o644)
}

// install waits until every machine answers on the Talos API as a member of the cluster:
// Thyra, holding the secrets, hands each machine in git its config.
func (b *bootstrapper) install(ctx context.Context) error {
	section("Install")
	hintf("Thyra hands out the configs while it holds the secrets: the machines fetch them, install and reboot")

	bundle, err := loadBundle(b.w.File(workspace.SecretsBundle))
	if err != nil {
		return err
	}

	return waitTalos(ctx, bundle, b.inv, b.o.timeout)
}

// etcd starts etcd, waits for Kubernetes, and writes your own access.
func (b *bootstrapper) etcd(ctx context.Context) error {
	section("etcd and Kubernetes")

	if err := cmdEtcdBootstrap([]string{"--wait", "10m"}); err != nil {
		return err
	}

	bundle, err := loadBundle(b.w.File(workspace.SecretsBundle))
	if err != nil {
		return err
	}

	if err := waitNodes(ctx, bundle, b.inv, b.o.timeout); err != nil {
		return err
	}

	// Flux's read access first: the Flux the bootstrap folder starts reads the repository.
	if err := b.fluxSecret(ctx, bundle); err != nil {
		return err
	}

	if err := b.applyBootstrap(ctx, bundle); err != nil {
		return err
	}

	if err := waitKubernetes(ctx, bundle, b.inv, b.o.timeout); err != nil {
		return err
	}

	for _, f := range []struct {
		cmd  func([]string) error
		file string
	}{{cmdTalosConfig, workspace.TalosConfig}, {cmdKubeConfig, workspace.KubeConfig}} {
		if err := f.cmd([]string{"--out", b.w.File(f.file)}); err != nil {
			return err
		}
	}

	return nil
}

// applyBootstrap applies the repository's bootstrap folder (Cilium, Flux) once, as soon as
// Kubernetes answers: before the nodes are Ready, since without a CNI they never are.
func (b *bootstrapper) applyBootstrap(ctx context.Context, bundle *secrets.Bundle) error {
	dir := filepath.Join(b.w.Root, scaffold.BootstrapPath)
	if _, err := os.Stat(dir); err != nil {
		return nil
	}

	rc, err := rollout.AdminKubeConfigFor(bundle, b.inv.Cluster.Endpoint, time.Hour)
	if err != nil {
		return err
	}

	a, err := newManifestApplier(rc, b.o.timeout)
	if err != nil {
		return err
	}

	hintf("%s/: applied once, in name order; Flux, or you, own what they install from then on", scaffold.BootstrapPath)

	return a.applyFolder(ctx, dir)
}

func (b *bootstrapper) done() {
	section("Done")
	okf("cluster %s is up", ui.style(styleBold, b.inv.Cluster.Name))

	box("Next",
		"Your access, for 12 hours (thyra talosconfig|kubeconfig mints more):",
		"  `export TALOSCONFIG="+b.w.File(workspace.TalosConfig)+" KUBECONFIG="+b.w.File(workspace.KubeConfig)+"`",
		"Later changes: commit signed, push, `thyra plan`, then `thyra sync`",
		"More machines: `thyra bootstrap --nodes <more names>` enrols the new ones",
	)
}

// defaultInstallerPath is where in zot the installer thyra builds goes: /talos/installer,
// or /<distribution>/installer for another distribution.
func defaultInstallerPath(o *bootstrapOptions) string {
	if o.distribution == "" || o.distribution == distro.Talos {
		return "/talos/installer"
	}

	return "/" + o.distribution + "/installer"
}
