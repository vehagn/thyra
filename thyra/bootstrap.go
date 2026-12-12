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

	"golang.org/x/crypto/ssh"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/source"
	"github.com/vehagn/thyra/thyra/workspace"
)

const initUsage = `thyra init [folder] [flags]: start a cluster repository, or add Thyra to one

Makes, in the folder's git checkout (git init or --clone first, when there is none):
  .thyra/               this workstation's Context and the cluster's secrets, git-ignored
  <path>/cluster.yaml   the Cluster, and Talos documents in common/, controlplane/, worker/
  <flux path>/          with --flux-operator: the folder Flux syncs
and the secrets: the Talos bundle, Thyra's admin token, a private CA (--tls private-ca)
and Secure Boot keys (--secure-boot). What exists is kept. Nothing is committed: edit
cluster.yaml for your hardware, then run thyra bootstrap.
`

const bootstrapUsage = `thyra bootstrap [folder] [flags]: bring up a cluster from nothing

Runs thyra init when needed, then, each step skipped when it is done already, so it can
be run again after an interruption:
  1. commits the folder with a signed commit, and pushes it (git, signed as you sign)
  2. builds the boot ISOs (the Talos imager, in podman or docker) into .thyra/iso/
  3. runs Thyra here, and waits for the machines you boot from the ISOs
  4. adds a Machine for each to <path>/machines/, commits and pushes
  5. lends Thyra the secrets: it hands out configs, the machines install
  6. starts etcd, waits for Kubernetes, writes .thyra/talosconfig and .thyra/kubeconfig
Then Thyra stops; thyra serve runs it again (more machines), thyra sync applies changes.
`

// bootstrapOptions are the flags of thyra init and thyra bootstrap.
type bootstrapOptions struct {
	folder       string
	clone        string
	branch       string
	newBranch    bool
	path         string
	repoURL      string
	name         string
	talosVersion string
	arch         string
	thyraURL     string
	tlsMode      string
	acmeEmail    string
	secureBoot   bool
	installer    string
	flux         bool
	fluxPath     string
	yes          bool

	// bootstrap only
	nodes         string
	controlPlanes int
	sharedISO     bool
	noPush        bool
	timeout       time.Duration
}

func bootstrapFlags(name, usage string, o *bootstrapOptions, full bool) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), usage+"\nFlags:\n")
		fs.PrintDefaults()
	}

	fs.StringVar(&o.clone, "clone", "", "clone this repository into the folder first (it may be empty)")
	fs.StringVar(&o.branch, "branch", "", "the branch Thyra follows (default: the checked-out one, or main)")
	fs.BoolVar(&o.newBranch, "new-branch", false, "create --branch from what is checked out")
	fs.StringVar(&o.path, "path", workspace.DefaultPath, "folder in the repository for cluster.yaml and the Talos documents")
	fs.StringVar(&o.repoURL, "repo-url", "", "URL Thyra in the cluster and Flux fetch the repository from (default: origin's)")
	fs.StringVar(&o.name, "name", "", "the cluster's name (default: the folder's)")
	fs.StringVar(&o.talosVersion, "talos-version", defaultTalosVersion(), "Talos version")
	fs.StringVar(&o.arch, "arch", "amd64", "amd64 or arm64")
	fs.StringVar(&o.thyraURL, "thyra-url", "", "where machines reach Thyra (default https://<this machine's address>:8443)")
	fs.StringVar(&o.tlsMode, "tls", "", "Thyra's certificate: private-ca (a CA of your own) or acme (Let's Encrypt through Cloudflare DNS; set CF_DNS_API_TOKEN). Default: private-ca for an IP, acme for a name")
	fs.StringVar(&o.acmeEmail, "acme-email", os.Getenv("ACME_EMAIL"), "Let's Encrypt account email (acme)")
	fs.BoolVar(&o.secureBoot, "secure-boot", false, "Secure Boot with keys of your own: signed boot media and installer (set --installer)")
	fs.StringVar(&o.installer, "installer", "", "repository of your own installer, without a tag (Secure Boot needs one)")
	fs.BoolVar(&o.flux, "flux-operator", false, "add the Flux Operator and a FluxInstance that syncs --flux-path")
	fs.StringVar(&o.fluxPath, "flux-path", "", "folder Flux syncs (default clusters/<name>)")
	fs.BoolVar(&o.yes, "yes", false, "ask nothing: take every default and confirm every step")

	if full {
		fs.StringVar(&o.nodes, "nodes", "", "machine names, comma-separated, or how many (node-1, node-2, ...); default 1")
		fs.IntVar(&o.controlPlanes, "controlplanes", 0, "how many of them are control planes (default: up to 3; the rest are workers)")
		fs.BoolVar(&o.sharedISO, "shared-iso", false, "one ISO, with one token, for every machine; they are named in the order of their addresses")
		fs.BoolVar(&o.noPush, "no-push", false, "commit, but don't push")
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

	if o.newBranch && o.branch == "" {
		return errors.New("--new-branch needs --branch")
	}

	return nil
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

	return "v1.14.7"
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

	step("Next")
	if len(written) > 0 {
		say("Edit %s for your hardware: the schematic (extensions your NICs and CPU need) in cluster.yaml,", w.Path())
		say("and the install disk in common/install.yaml. Then: thyra bootstrap")
	} else {
		say("thyra bootstrap")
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

	step("Repository: %s", root)

	if err := ensureCheckout(g, o); err != nil {
		return nil, nil, err
	}

	w, created, err := ensureContext(p, g, o)
	if err != nil {
		return nil, nil, err
	}

	if !created {
		say("   .thyra/context.yaml is there: its settings stand (edit it to change them)")
	}

	// The scaffold: the cluster's folder, and Flux's.
	inv, err := render.LoadInventory(w.ClusterDir())
	if err == nil {
		say("   %s/cluster.yaml is there: cluster %s, Talos %s", w.Path(), inv.Cluster.Name, inv.Spec.Talos.Version)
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

	if err := ensureSecrets(p, w, &inv.Spec); err != nil {
		return nil, nil, err
	}

	return w, written, nil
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
			say("   git clone %s", o.clone)

			if err := (gitRepo{dir: filepath.Dir(g.dir)}).interactive("clone", "-q", o.clone, g.dir); err != nil {
				return err
			}
		} else {
			branch := orDefault(o.branch, workspace.DefaultBranch)
			say("   git init (branch %s)", branch)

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
		say("   git switch -c %s", o.branch)

		if _, err := g.run("switch", "-q", "-c", o.branch); err != nil {
			return err
		}
	case g.branchExists(o.branch):
		say("   git switch %s", o.branch)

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
		if thyraURL, err = p.ask("Where machines reach Thyra (this machine, as they see it)", "https://"+localAddress()+":8443"); err != nil {
			return nil, false, err
		}
	}

	u, err := url.Parse(thyraURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return nil, false, fmt.Errorf("--thyra-url %q: want https://<address or name>:<port>", thyraURL)
	}

	if u.Port() == "" {
		u.Host = net.JoinHostPort(u.Hostname(), "8443")
	}

	tlsMode := o.tlsMode
	if tlsMode == "" {
		tlsMode = v1alpha1.TLSACME
		if net.ParseIP(u.Hostname()) != nil {
			tlsMode = v1alpha1.TLSPrivateCA
		}
	}

	switch tlsMode {
	case v1alpha1.TLSPrivateCA:
	case v1alpha1.TLSACME:
		if o.acmeEmail == "" {
			return nil, false, errors.New("--tls acme needs --acme-email (or ACME_EMAIL), and CF_DNS_API_TOKEN for Cloudflare DNS")
		}
	default:
		return nil, false, fmt.Errorf("--tls %q: private-ca or acme", tlsMode)
	}

	repoURL := orDefault(o.repoURL, g.remoteURL())

	ctx := v1alpha1.NewContext("local", v1alpha1.ContextSpec{
		Repository: v1alpha1.RepositorySpec{URL: repoURL, Branch: orDefault(g.branch(), workspace.DefaultBranch), Path: o.path},
		Thyra:      v1alpha1.ThyraSpec{URL: u.String(), TLS: tlsMode, ACMEEmail: o.acmeEmail},
	})

	w, err := workspace.Create(g.dir, ctx)
	if err != nil {
		return nil, false, err
	}

	say("   .thyra/ made (git ignores it): Thyra follows %s of this checkout, folder %s", w.Branch(), w.Path())

	if repoURL == "" {
		say("   No remote yet: add one (git remote add origin <url>) before Thyra moves into the cluster.")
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
		if name, err = p.ask("The cluster's name", def); err != nil {
			return nil, err
		}
	}

	if o.secureBoot && o.installer == "" {
		return nil, errors.New("--secure-boot needs --installer: the repository your signed installer goes to, e.g. ghcr.io/<you>/talos-installer")
	}

	v := scaffold.Values{
		Name: name, TalosVersion: o.talosVersion, Arch: o.arch, EnrolmentURL: w.Context.Spec.Thyra.URL,
		Installer: o.installer, SecureBoot: o.secureBoot, TalosPath: w.Path(),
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

	say("   wrote %s", strings.Join(written, ", "))

	return written, nil
}

// ensureSecrets makes what is missing in .thyra: the bundle, the admin token, the
// private CA's certificate, the Secure Boot keys, the repository token.
func ensureSecrets(p *prompter, w *workspace.Workspace, spec *v1alpha1.ClusterSpec) error {
	step("Secrets in .thyra/ (back them up; git never sees them)")

	if !w.Has(workspace.SecretsBundle) {
		data, err := keys.ClusterBundle(spec.Talos.Version)
		if err != nil {
			return err
		}

		if err := workspace.WritePrivate(w.File(workspace.SecretsBundle), data); err != nil {
			return err
		}

		say("   cluster-secrets.yaml: the cluster's Talos secrets bundle")
	}

	if _, created, err := w.EnsureToken(workspace.AdminToken); err != nil {
		return err
	} else if created {
		say("   admin-token: for Thyra's admin API")
	}

	// From the environment once, then kept: a token in a flag would show in the process list.
	for file, envVar := range map[string]string{workspace.RepoToken: "THYRA_REPO_TOKEN", workspace.CloudflareToken: "CF_DNS_API_TOKEN"} {
		if v := os.Getenv(envVar); v != "" && !w.Has(file) {
			if err := workspace.WritePrivate(w.File(file), []byte(v+"\n")); err != nil {
				return err
			}

			say("   %s: from %s", file, envVar)
		}
	}

	thyra := w.Context.Spec.Thyra
	if thyra.TLS == v1alpha1.TLSPrivateCA {
		host := ""
		if u, err := url.Parse(thyra.URL); err == nil {
			host = u.Hostname()
		}

		if err := checkServerCert(w.File(workspace.CADir, keys.ServerCert), thyra.URL); err != nil || !w.Has(workspace.CADir, keys.ServerCert) {
			if err := keys.PrivateCA(w.File(workspace.CADir), defaultCertNames(thyra.URL)...); err != nil {
				return err
			}

			say("   ca/: a private CA, and Thyra's certificate for %s (boot media trust the CA)", host)
		}
	}

	if thyra.TLS == v1alpha1.TLSACME && !w.Has(workspace.CloudflareToken) {
		say("   For a Let's Encrypt certificate, put a Cloudflare API token (Zone:DNS:Edit) in %s", w.File(workspace.CloudflareToken))
	}

	if spec.Talos.SecureBoot && !w.Has(workspace.SecureBootDir, keys.UKISigningKey) {
		if err := keys.SecureBootKeys(w.File(workspace.SecureBootDir), "Talos Secure Boot"); err != nil {
			return err
		}

		say("   secureboot/: Secure Boot signing keys (machines that enrol them boot nothing else)")
	}

	if !w.Has(workspace.PasswordHash) && p.interactive() {
		pw, err := p.password("A password for Thyra's web login, user admin (12 to 72 characters; empty: no web login)")
		if err != nil {
			return err
		}

		if pw != "" {
			h, err := bcryptHash(pw)
			if err != nil {
				return err
			}

			if err := workspace.WritePrivate(w.File(workspace.PasswordHash), []byte(h+"\n")); err != nil {
				return err
			}
		}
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
		say("\nThe scaffold is in %s. Now is the time to edit it for your hardware: the schematic in", w.Path())
		say("cluster.yaml (extensions your NICs and CPU need) and the install disk in common/install.yaml.")

		if ok, err := p.confirm("Go on with the bootstrap?"); err != nil || !ok {
			if err == nil {
				say("Run thyra bootstrap again when you are ready.")
			}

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

	if err := b.signing(); err != nil {
		return err
	}

	if err := b.commitAndPush("thyra bootstrap: cluster " + b.inv.Cluster.Name); err != nil {
		return err
	}

	if err := b.installer(ctx); err != nil {
		return err
	}

	names, err := b.nodeNames()
	if err != nil {
		return err
	}

	isos, err := b.isos(ctx, names)
	if err != nil {
		return err
	}

	step("Thyra")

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

func (b *bootstrapper) reload() error {
	inv, err := render.LoadInventory(b.w.ClusterDir())
	if err != nil {
		return err
	}

	b.inv = inv

	return nil
}

// signing makes sure git signs commits with an SSH key, and that Thyra trusts it.
func (b *bootstrapper) signing() error {
	step("Signing: Thyra acts only on commits signed by a key in your allowed_signers")

	key, err := b.g.signingKey()
	if err != nil {
		return err
	}

	file := env("THYRA_ALLOWED_SIGNERS", allowedSignersDefault())

	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(key))
	if err != nil {
		return fmt.Errorf("your signing key %q: %w", truncate(key, 40), err)
	}

	if signers, err := source.LoadSigners(file); err == nil {
		for _, s := range signers {
			if s.Key != nil && bytes.Equal(s.Key.Marshal(), pub.Marshal()) {
				say("   %s trusts your signing key", file)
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

	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}

	f, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()

	if _, err := f.WriteString(line); err != nil {
		return err
	}

	os.Setenv("THYRA_ALLOWED_SIGNERS", file)
	say("   added to %s: Thyra trusts commits signed with it", file)

	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}

	return s[:n] + "..."
}

// commitAndPush commits the cluster's folders, signed, and pushes them.
func (b *bootstrapper) commitAndPush(message string) error {
	paths := []string{b.w.Path(), ".gitignore"}

	for _, f := range []string{"clusters"} {
		if _, err := os.Stat(filepath.Join(b.w.Root, f)); err == nil {
			paths = append(paths, f)
		}
	}

	committed, err := b.g.commit(message, paths...)
	if err != nil {
		return err
	}

	if committed {
		say("   signed commit: %s", message)
	}

	if b.o.noPush || b.g.remoteURL() == "" {
		return nil
	}

	if ahead, _ := b.g.run("rev-list", "--count", "@{upstream}..HEAD"); ahead == "0" {
		return nil
	}

	say("   git push origin %s", b.w.Branch())

	return b.g.interactive("push", "-q", "-u", "origin", b.w.Branch())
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

		step("Image Factory: registering the schematic, so it serves the installer")

		id, err := registerSchematic(ctx, env("TALOS_FACTORY_URL", defaultFactory), spec)
		if err != nil {
			say("   could not register it (%v): run thyra talos schematic --register before machines install", err)
		} else {
			say("   schematic %s", id)
		}

		return nil
	}

	step("Installer: %s:%s", spec.Talos.Installer, spec.Talos.Version)

	ref := spec.Talos.Installer + ":" + spec.Talos.Version

	askCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	ok, err := imager.Exists(askCtx, ref)

	switch {
	case err != nil:
		say("   could not ask the registry (%v): push it with thyra talos installer before machines install", err)
	case ok:
		say("   the registry has it")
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
		if spec, err = b.p.ask("How many machines, or their names (comma-separated)", "1"); err != nil {
			return nil, err
		}
	}

	if n, err := strconv.Atoi(spec); err == nil {
		if n < 1 || n > 64 {
			return nil, fmt.Errorf("--nodes %d: 1 to 64", n)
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
			return nil, fmt.Errorf("--nodes: %q is not a name, or is there twice", n)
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

	step("Boot media")

	if b.o.sharedISO {
		missing = []string{sharedToken}
	}

	for _, n := range missing {
		path := isoPath(b.w, n, b.inv.Spec.Talos.Version)
		isos[n] = path

		if _, err := os.Stat(path); err == nil {
			say("   %s is there (delete it to build it again)", path)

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
		say("   Thyra answers at %s already: using it", b.client.base)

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

	say("   Thyra runs here until the bootstrap ends, at %s (log: %s)", b.w.Context.Spec.Thyra.URL, logFile)

	return stop, nil
}

// localClient talks to Thyra on this machine: at 127.0.0.1 and the URL's port, checking
// the certificate against the URL's host, so it works before the network machines reach
// it at exists (a lab bridge) and with a Let's Encrypt certificate.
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
		say("   every machine is in %s/machines already", b.w.Path())

		return nil
	}

	step("Boot %d machine(s) from the boot media", len(missing))

	paths := make([]string, 0, len(isos))
	for _, p := range isos {
		paths = append(paths, p)
	}

	slices.Sort(paths)

	for _, p := range paths {
		say("   %s", p)
	}

	say("Write each to its boot medium (a USB stick, an SD card, an eMMC in an adapter), in another")
	say("terminal: thyra node flash <name> <disk>. Then boot the machine from it, with the empty install")
	say("disk before it in the boot order.")
	say("Waiting for %s (up to %s)...", strings.Join(missing, ", "), b.o.timeout)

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
					say("   %s: uuid %s, seen from %s", n, m.UUID, m.RemoteAddr)
				}
			case !seen[m.UUID]:
				seen[m.UUID] = true
				say("   %s (seen from %s) has a token this bootstrap did not make: left alone", m.UUID, m.RemoteAddr)
			}
		}

		if shared != "" && len(sharedSeen) >= len(missing) {
			sortByAddress(sharedSeen)

			for i, n := range missing {
				found[n] = sharedSeen[i]
				say("   %s: uuid %s, seen from %s", n, sharedSeen[i].UUID, sharedSeen[i].RemoteAddr)
			}
		}

		if len(found) == len(missing) {
			break
		}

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
	step("Machines in %s/machines", b.w.Path())

	controlPlanes := b.o.controlPlanes
	if controlPlanes == 0 {
		controlPlanes = 3
	}

	cps := 0
	for _, m := range b.inv.Machines {
		if m.Role == render.RoleControlPlane {
			cps++
		}
	}

	var firstCP string

	for _, n := range names {
		m := found[n]
		role := v1alpha1.RoleWorker

		if cps < controlPlanes {
			role = v1alpha1.RoleControlPlane
			cps++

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

		say("   %s: %s at %s", filepath.Join(render.MachinesFolder, n+".yaml"), role, m.RemoteAddr)
	}

	if b.inv.Cluster.Endpoint == "" && firstCP != "" {
		if err := setEndpoint(filepath.Join(b.w.ClusterDir(), render.ClusterFile), "https://"+net.JoinHostPort(firstCP, "6443")); err != nil {
			return err
		}

		say("   cluster.yaml: endpoint https://%s (the first control plane; put a VIP here later)", net.JoinHostPort(firstCP, "6443"))
	}

	if err := b.commitAndPush("thyra bootstrap: enrol " + strings.Join(names, ", ")); err != nil {
		return err
	}

	return b.reload()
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

// install lends Thyra the secrets and waits until every machine answers on the Talos API
// as a member of the cluster.
func (b *bootstrapper) install(ctx context.Context) error {
	step("Install: Thyra hands out the configs while it holds the secrets")

	data, err := os.ReadFile(b.w.File(workspace.SecretsBundle))
	if err != nil {
		return err
	}

	if _, err := b.client.do(http.MethodPut, "/v1/unlock?ttl="+url.QueryEscape(b.o.timeout.String()), strings.NewReader(string(data))); err != nil {
		return err
	}

	clear(data)

	say("   unlocked for %s: the machines fetch their configs, install and reboot", b.o.timeout)

	bundle, err := loadBundle(b.w.File(workspace.SecretsBundle))
	if err != nil {
		return err
	}

	return waitTalos(ctx, bundle, b.inv, b.o.timeout)
}

// etcd starts etcd, waits for Kubernetes, and writes your own access.
func (b *bootstrapper) etcd(ctx context.Context) error {
	step("etcd and Kubernetes")

	if err := cmdEtcdBootstrap([]string{"--wait", "10m"}); err != nil {
		return err
	}

	bundle, err := loadBundle(b.w.File(workspace.SecretsBundle))
	if err != nil {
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

	if err := b.fluxSecret(ctx, bundle); err != nil {
		return err
	}

	if _, err := b.client.do(http.MethodDelete, "/v1/unlock", nil); err != nil {
		say("   could not take the secrets back: %v", err)
	}

	return nil
}

func (b *bootstrapper) done() {
	step("Done: cluster %s is up", b.inv.Cluster.Name)
	say("   export TALOSCONFIG=%s KUBECONFIG=%s   (12 hours; thyra talosconfig|kubeconfig --out mints more)",
		b.w.File(workspace.TalosConfig), b.w.File(workspace.KubeConfig))
	say("   Later changes: commit signed, push, thyra plan, then thyra sync.")
	say("   More machines: thyra serve, thyra node iso <name>, and a Machine in %s/machines.", b.w.Path())
	say("   Thyra into the cluster: helm install it (charts/thyra), then thyra handover.")
}
