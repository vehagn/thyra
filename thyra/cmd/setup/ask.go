package setup

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/cmd/images"
	"github.com/vehagn/thyra/thyra/cmd/registry"
	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/git"
	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/internal/host"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/modules"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
	"github.com/vehagn/thyra/thyra/zot"
)

// asker goes through the questions of thyra init for a new cluster. Each one keeps quiet when its
// flag was given, and its default is what we write without it. With --advanced, each part asks for
// more. Nothing is written before you've said yes to all of it.
type asker struct {
	p *ui.Prompter
	w *workspace.Workspace
	o *Options
	c *modules.Cluster
	// known says that .thyra/context.yaml was there already.
	known bool
	// plainDisks is set once you've said no to encrypted disks.
	plainDisks bool
	// again is set when you go through the questions once more: what you answered is the default.
	again bool
}

// askSettings settles what the new cluster should be.
func askSettings(p *ui.Prompter, w *workspace.Workspace, o *Options, known bool) (*modules.Cluster, error) {
	a := &asker{p: p, w: w, o: o, known: known}

	for ; ; a.again = true {
		a.c = &modules.Cluster{Workspace: w}

		for _, part := range []func() error{a.cluster, a.network, a.security, a.images, a.machines, a.addons} {
			if err := part(); err != nil {
				return nil, err
			}
		}

		if !p.Interactive() {
			return a.c, nil
		}

		ui.Section("Settings")
		a.show()

		ok, err := p.YesNo("Use these settings? (Nothing is written yet, and n takes you through the questions again)", true)
		if err != nil || ok {
			return a.c, err
		}
	}
}

// part starts a part of the questions, unless flags answer all of them.
func (a *asker) part(title string, flags ...string) {
	if a.p.Interactive() && slices.ContainsFunc(flags, func(f string) bool { return !a.o.given[f] }) {
		ui.Section("%s", title)
	}
}

// more reports whether to ask about a flag that only --advanced asks for.
func (a *asker) more(flag string) bool { return a.o.more(a.p, flag) }

func (o *Options) more(p *ui.Prompter, flag string) bool {
	return o.Advanced && p.Interactive() && !o.given[flag]
}

func (a *asker) cluster() (err error) {
	flags := []string{"advanced", "name", "distribution"}
	if !a.known {
		flags = append(flags, "path")
	}

	a.part("The cluster", flags...)

	o, p := a.o, a.p

	if !o.given["advanced"] {
		if o.Advanced, err = p.YesNo("Go through the advanced settings too? (E.g. versions, install disk, and networks. The defaults are fine for most clusters)", o.Advanced); err != nil {
			return err
		}
	}

	if !o.given["name"] {
		def := o.name
		if def == "" {
			def = strings.Trim(clusterName.ReplaceAllString(strings.ToLower(filepath.Base(a.w.Root)), "-"), "-")
		}

		if o.name, err = p.AskValid("What should the cluster be called?", cmp.Or(def, "cluster"), checkClusterName); err != nil {
			return err
		}
	}

	if err := checkClusterName(o.name); err != nil {
		return fmt.Errorf("--name: %w", err)
	}

	if err := a.folder(); err != nil {
		return err
	}

	if !o.given["distribution"] && p.Interactive() {
		var options []ui.Choice
		for _, d := range distro.All() {
			options = append(options, ui.Choice{Name: d.Name, About: d.About})
		}

		before := o.distribution
		if o.distribution, err = p.Choose("Which distribution?", options, before); err != nil {
			return err
		}

		if o.distribution != before {
			o.versionDefaults()
		}
	}

	if err := a.versions(); err != nil {
		return err
	}

	a.c.Values = scaffold.Values{
		Name: o.name, TalosVersion: o.talosVersion, Arch: o.arch, TalosPath: a.w.Path(),
		Distribution: o.distribution, ExtensionsVersion: o.extensions, KubernetesVersion: withV(cmp.Or(o.kubeVersion, render.DefaultKubernetesVersion())),
	}

	return nil
}

// folder asks where machineconfig/ and bootstrap/ go. They're always beside each other, so it's the
// folder with both. --path is the one for machineconfig/ itself, which may have another name.
func (a *asker) folder() error {
	if a.known { // .thyra/context.yaml has it
		return nil
	}

	o := a.o

	if !o.given["path"] && a.p.Interactive() {
		name := workspace.DefaultPath
		if clean := path.Clean(filepath.ToSlash(o.Path)); clean != "." {
			name = path.Base(clean)
		}

		ui.Hint("The cluster's settings go in cluster.yaml, the machines' configuration in %s/, and what we install", name)
		ui.Hint("once Kubernetes answers in bootstrap/.")
		ui.Hint("To keep them in a folder of their own, type e.g. thyra. This gives you thyra/cluster.yaml, thyra/%s/,", name)
		ui.Hint("and thyra/bootstrap/")

		before := path.Dir(filepath.ToSlash(o.Path))
		in := func(folder string) string {
			folder = path.Clean(filepath.ToSlash(folder))
			if path.Base(folder) == name { // thyra/machineconfig is fine, too
				folder = path.Dir(folder)
			}

			if folder == before {
				return o.Path
			}

			return path.Join(folder, name)
		}

		folder, err := a.p.AskValid("Which folder should they go in? (A dot is the top of the repository)", before, func(s string) error {
			if err := checkFolder(s, "thyra"); err != nil {
				return err
			}

			if to := in(s); workspace.Exists(filepath.Join(a.w.Root, render.ClusterPath(to))) {
				return fmt.Errorf("there's already a cluster in %s/. To use that one, press Ctrl-C and run thyra init --path %[1]s", to)
			}

			return nil
		})
		if err != nil {
			return err
		}

		o.Path = in(folder)
	}

	a.w.Context.Spec.Repository.Path = o.Path

	return nil
}

func (a *asker) versions() (err error) {
	o, p, d := a.o, a.p, distro.MustGet(a.o.distribution)

	if a.more("os-version") {
		if o.talosVersion, err = p.AskValid("Which "+d.Title+" version?", o.talosVersion, checkTalosVersion); err != nil {
			return err
		}

		o.talosVersion = withV(o.talosVersion)
	}

	if d.Extensions != "" && a.more("extensions-version") {
		ui.Hint("The system extensions come from siderolabs/extensions, and the release has to fit the kernel")

		if o.extensions, err = p.AskValid("Which siderolabs/extensions release?", o.extensions, checkVersion); err != nil {
			return err
		}

		o.extensions = withV(o.extensions)
	}

	if a.more("kubernetes-version") {
		if o.kubeVersion, err = p.AskValid("Which Kubernetes version? (For new machines)", withV(o.kubeVersion), checkVersion); err != nil {
			return err
		}
	}

	if len(d.Architectures) > 1 && a.more("arch") {
		about := map[string]string{"amd64": "most PCs and servers (x86-64)", "arm64": "e.g. a Raspberry Pi, or an Ampere server"}

		ui.Hint("You can add machines of another architecture later")

		var options []ui.Choice
		for _, arch := range d.Architectures {
			options = append(options, ui.Choice{Name: arch, About: about[arch]})
		}

		if o.arch, err = p.Choose("Which architecture do the machines have?", options, o.arch); err != nil {
			return err
		}
	}

	if !slices.Contains(d.Architectures, o.arch) {
		ui.Warn("%s only has images for %s so far", d.Title, strings.Join(d.Architectures, " and "))
	}

	return nil
}

func (a *asker) network() (err error) {
	flags := []string{"addresses", "cni"}
	if !a.known {
		flags = append(flags, "thyra-url")
	}

	a.part("Network", flags...)

	o, p := a.o, a.p

	if !o.given["addresses"] && p.Interactive() {
		if o.addresses, err = p.Choose("How should the machines get their addresses?", []ui.Choice{
			{Name: v1alpha1.AddressesDHCP, About: "from your DHCP server, where you reserve one for each machine"},
			{Name: v1alpha1.AddressesStatic, About: "you give each machine its address during the bootstrap, before it installs"},
		}, o.addresses); err != nil {
			return err
		}
	}

	a.c.StaticAddresses = o.addresses == v1alpha1.AddressesStatic

	if !a.known {
		if a.w.Context.Spec.Thyra.URL, err = a.thyraURL(); err != nil {
			return err
		}
	}

	a.c.EnrolmentURL = a.w.Context.Spec.Thyra.URL

	if a.more("ntp") {
		if o.ntp, err = p.AskValid("Which NTP servers? (Comma-separated. One on your own network is best)", o.ntp, checkNTP); err != nil {
			return err
		}
	}

	a.c.NTPServers = ui.SplitList(o.ntp)

	return o.modules.Ask(ModuleUI(p, o), a.c, modules.Network, a.again)
}

// thyraURL asks where the machines reach Thyra.
func (a *asker) thyraURL() (string, error) {
	answer := a.o.thyraURL

	if !a.o.given["thyra-url"] {
		if a.p.Interactive() {
			ui.Hint("Thyra runs on this machine while the others install. This address goes in their boot media, so it")
			ui.Hint("should stay the same. We have %s here", cmp.Or(host.DescribeAddresses(), "none that we can see"))
		}

		if answer == "" {
			answer = "https://" + net.JoinHostPort(host.Address(), host.FreePortSaid("8443", "Thyra"))
		}

		var err error
		if answer, err = a.p.AskValid("Which address can the machines reach Thyra at?", answer, checkThyraURL); err != nil {
			return "", err
		}

		a.o.thyraURL = answer
	}

	return withThyraPort(answer)
}

// withThyraPort is a URL for Thyra with its port, which is 8443 if it says none.
func withThyraPort(s string) (string, error) {
	if err := checkThyraURL(s); err != nil {
		return "", fmt.Errorf("--thyra-url: %w", err)
	}

	u, err := url.Parse(s)
	if err != nil {
		return "", err
	}

	if u.Port() == "" {
		u.Host = net.JoinHostPort(u.Hostname(), "8443")
	}

	return u.String(), nil
}

func (a *asker) security() (err error) {
	a.part("Security", "secure-boot", "encrypt-disks")

	o, p := a.o, a.p

	if !o.given["secure-boot"] {
		yes := o.secureBoot

		// They were kept when you started over, and an unsigned ISO doesn't boot where they're enrolled.
		if p.Interactive() && !a.again && a.w.Has(workspace.SecureBootDir, keys.UKISigningKey) {
			ui.Hint("You already have Secure Boot keys in .thyra/%s/. Machines that have enrolled them only boot what they've signed", workspace.SecureBootDir)

			yes = true
		}

		if o.secureBoot, err = p.YesNo("Use Secure Boot with your own keys? (The machines then only boot what you've signed)", yes); err != nil {
			return err
		}
	}

	a.c.SecureBoot = o.secureBoot

	if err := a.encryption(); err != nil {
		return err
	}

	// A post-quantum Talos API is what Talos itself does from 1.15 on, so only --advanced asks.
	if newKeys := !a.w.Has(workspace.SecretsBundle); newKeys && keys.PQCSupported(o.talosVersion) && !o.given["pqc"] {
		o.pqc = o.pqc || !a.again

		if a.more("pqc") {
			ui.Hint("Post-quantum certificates (ML-DSA-65) need talosctl 1.15 or later (etcd and Kubernetes stay on ECDSA)")

			if o.pqc, err = p.YesNo("Use post-quantum certificates for the Talos API?", o.pqc); err != nil {
				return err
			}
		}
	} else if !o.given["pqc"] {
		o.pqc = false
	}

	if !a.w.Has(workspace.CADir) && a.more("key-type") {
		if o.keyType, err = p.Choose("Which key type for the private CA? (It signs Thyra's and zot's certificates)", []ui.Choice{
			{Name: string(keys.ECDSAP384), About: "ECDSA P-384, as Talos uses"},
			{Name: string(keys.ECDSAP256), About: "ECDSA P-256, for clients that don't support P-384"},
		}, cmp.Or(o.keyType, string(keys.DefaultKeyType))); err != nil {
			return err
		}
	}

	return nil
}

// encryption asks whether to encrypt the disks. That takes Secure Boot: without it, the TPM hands the
// key to whatever the machine is started with.
func (a *asker) encryption() error {
	o, given := a.o, a.o.given["encrypt-disks"]

	switch {
	case !o.secureBoot && given && o.encryptDisks:
		return errors.New("--encrypt-disks needs Secure Boot (--secure-boot). Without it, the TPM gives the key to any operating system that the machine is started with")
	case !o.secureBoot:
		o.encryptDisks = false
	case !given:
		if a.p.Interactive() {
			ui.Hint("The key is kept in each machine's TPM, which you may have to turn on in the firmware first. It can't")
			ui.Hint("be changed later without reinstalling the machines")
		}

		yes, err := a.p.YesNo("Encrypt the disks? (Nobody can then read them outside of the machine they're in)", !a.plainDisks)
		if err != nil {
			return err
		}

		o.encryptDisks, a.plainDisks = yes, !yes
	}

	a.c.EncryptDisks = o.encryptDisks

	return nil
}

// images settles where the machines get their images from, and which installer they use.
func (a *asker) images() error {
	flags := []string{"zot"}
	if a.w.Context.Spec.Zot != nil {
		flags = nil
	}

	o, p := a.o, a.p
	if o.ownInstaller() {
		flags = append(flags, "installer")
	}

	a.part("Images", flags...)

	a.c.OwnInstaller = o.ownInstaller()

	if err := o.modules.Ask(ModuleUI(p, o), a.c, modules.Images, a.again); err != nil {
		return err
	}

	cache := zotAddress(a.w, o)

	if !o.given["installer"] {
		before := o.installer
		o.installer = ""

		// In the cache, unless you want it elsewhere.
		if o.ownInstaller() && cache != "" {
			o.installer = cache + distro.MustGet(o.distribution).InstallerPath()
			before = o.installer
		}

		if o.ownInstaller() && (o.installer == "" || a.more("installer")) {
			with := "with your system extensions"
			if o.secureBoot {
				with += ", signed with your keys"
			}

			ui.Hint("The installer is the image that machines install and upgrade from. We build it")
			ui.Hint("%s, and push it to a registry of yours", with)

			var err error
			if o.installer, err = p.AskValid("Which repository should the installer go to? (e.g. ghcr.io/<you>/talos-installer)", before, checkRepository); err != nil {
				return err
			}
		}
	}

	a.c.Installer = o.installer

	if o.installer == "" {
		return nil
	}

	if err := checkRepository(o.installer); err != nil {
		return fmt.Errorf("--installer: %w", err)
	}

	host := registry.Host(o.installer)

	o.installerLogin = false
	if host == cache || !p.Interactive() || registry.HasLogin(a.w, host) {
		return nil
	}

	var err error
	o.installerLogin, err = p.YesNo("Is that repository private? (The machines then need a login, which we ask for later)", host == "ghcr.io")

	return err
}

// machines asks for what every machine's config gets. Only --advanced does.
func (a *asker) machines() (err error) {
	o, p := a.o, a.p

	if o.Advanced {
		a.part("Machines", "install-disk", "control-plane-workloads")
	}

	if a.more("install-disk") {
		def := "pick"
		if o.installDisk != scaffold.DefaultInstallDisk {
			def = "selector"
		}

		how, err := p.Choose("How should the install disk be chosen?", []ui.Choice{
			{Name: "pick", About: "you pick it from the machine's own list during the bootstrap. Others with the same disk then use that as well"},
			{Name: "selector", About: "by a Talos disk selector that you write now"},
		}, def)
		if err != nil {
			return err
		}

		if how == "selector" {
			ui.Hint("The disk it matches will be wiped, so make sure it doesn't match the boot medium or a data disk")
			ui.Hint(`E.g. disk.transport == "nvme" && disk.size < 300u * GB`)

			if o.installDisk, err = p.AskValid("Which disk selector?", o.installDisk, checkDiskSelector); err != nil {
				return err
			}
		} else {
			o.installDisk = scaffold.DefaultInstallDisk
		}
	}

	if a.more("control-plane-workloads") {
		if o.cpWorkloads, err = p.YesNo("Let control plane nodes run ordinary pods too? (Good for a small cluster)", o.cpWorkloads); err != nil {
			return err
		}
	}

	a.c.InstallDisk, a.c.NoControlPlaneWorkloads = o.installDisk, !o.cpWorkloads

	return nil
}

func (a *asker) addons() error {
	var flags []string

	for _, m := range a.o.modules {
		if m.Stage == modules.Addons {
			flags = append(flags, cmp.Or(m.Flag, m.Name))
		}
	}

	a.part("Add-ons", flags...)

	return a.o.modules.Ask(ModuleUI(a.p, a.o), a.c, modules.Addons, a.again)
}

// show lists what was settled, defaults included.
func (a *asker) show() {
	o, d := a.o, distro.MustGet(a.o.distribution)

	runs := d.Title + " " + o.talosVersion
	if o.extensions != "" {
		runs += ", extensions " + o.extensions
	}

	addresses := "DHCP (reserve one for each machine)"
	if a.c.StaticAddresses {
		addresses = "static (we ask for each machine)"
	}

	rows := [][2]string{
		{"cluster", o.name},
		{"folders", strings.Join(a.folders(), ", ")},
		{"OS", runs},
		{"Kubernetes", a.c.KubernetesVersion},
		{"addresses", addresses},
		{"Thyra", a.c.EnrolmentURL},
		{"NTP", strings.Join(a.c.NTPServers, ", ")},
		{"Secure Boot", secureBootWords(o.secureBoot, o.encryptDisks)},
		{"installer", cmp.Or(o.installer, "the Image Factory")},
	}

	if o.pqc {
		rows = append(rows, [2]string{"Talos API", "post-quantum certificates, so you need talosctl 1.15 or later"})
	}

	// Without the advanced settings, they may still come from a flag, or from your answers before.
	if o.Advanced || o.installDisk != scaffold.DefaultInstallDisk || !o.cpWorkloads {
		disk := "you pick it for each machine"
		if o.installDisk != scaffold.DefaultInstallDisk {
			disk = o.installDisk
		}

		rows = append(rows, [2]string{"disk", disk}, [2]string{"pods", "on workers only"})
		if o.cpWorkloads {
			rows[len(rows)-1][1] = "on control plane nodes too"
		}
	}

	showRows(append(rows, moduleRows(o.modules, func(m *modules.Module) string {
		if m.Summary != nil {
			return m.Summary(a.c)
		}

		return m.Title
	})...))
}

// folders are where the files go in the repository, for those that the cluster gets.
func (a *asker) folders() []string {
	talos, synced := a.c.TalosPath, a.c.FluxPath
	to := []string{talos + "/"}

	var files []string
	for _, m := range a.o.modules.On() {
		files = append(files, m.Part().Paths(a.c.Values)...)
	}

	others := []string{scaffold.BootstrapPath(talos)}
	if synced != "" {
		others = append(others, synced, scaffold.InfrastructurePath(synced))
	}

	for _, f := range others {
		if f = path.Clean(f) + "/"; slices.ContainsFunc(files, func(file string) bool { return strings.HasPrefix(file, f) }) {
			to = append(to, f)
		}
	}

	return to
}

// writeSettings writes the new cluster's files. It returns those it wrote.
func writeSettings(p *ui.Prompter, w *workspace.Workspace, o *Options, c *modules.Cluster) ([]string, error) {
	on := o.modules.On()

	written, err := scaffold.Write(w.Root, c.Values, on.Parts()...)
	if err != nil {
		return written, err
	}

	for _, m := range on {
		if m.Written == nil {
			continue
		}

		more, err := m.Written(c)
		if err != nil {
			return written, err
		}

		written = append(written, more...)
	}

	ui.FileTree(written)

	if o.installer == "" {
		return written, nil
	}

	host := registry.Host(o.installer)
	if registry.InZot(w, o.installer) {
		ui.OK("We keep the installer in zot, and the machines pull it from there")

		return written, nil
	}

	if o.installerLogin {
		if err := registry.AskPullLogin(p, w.File(workspace.RegistryAuth), host); err != nil {
			return written, err
		}
	}

	if images.ClusterBuilds(w) {
		if err := buildsOverTLS(w, o.installer); err != nil {
			return written, err
		}

		if err := askPushLogin(p, w, o.installer); err != nil {
			return written, err
		}
	}

	checkInstallerRepo(w, o.installer, registry.HasLogin(w, host))

	return written, nil
}

// openWorkspace reads .thyra/context.yaml. Without one, it's what a new one will say, but for
// Thyra's address, and known is false.
func openWorkspace(g git.Repo, o *Options) (w *workspace.Workspace, known bool, err error) {
	w, err = workspace.Open(g.Dir)

	switch {
	case err == nil:
		return w, true, OnBranch(g, w)
	case !errors.Is(err, os.ErrNotExist):
		return nil, false, err
	}

	return &workspace.Workspace{Root: g.Dir, Context: v1alpha1.NewContext("local", v1alpha1.ContextSpec{
		Repository: v1alpha1.RepositorySpec{
			URL: cmp.Or(o.repoURL, g.RemoteURL()), Branch: cmp.Or(g.Branch(), workspace.DefaultBranch), Path: o.Path,
		},
	})}, false, nil
}

// OnBranch checks that the branch Thyra follows is checked out, since our commits go there.
func OnBranch(g git.Repo, w *workspace.Workspace) error {
	if b := g.Branch(); b != w.Branch() {
		return fmt.Errorf("Thyra follows %s here (.thyra/context.yaml), but %s is checked out. Switch to %s with git switch, and try again", w.Branch(), cmp.Or(b, "no branch"), w.Branch())
	}

	return nil
}

// makeWorkspace writes .thyra/context.yaml.
func makeWorkspace(w *workspace.Workspace) error {
	made, err := workspace.Create(w.Root, w.Context)
	if err != nil {
		return err
	}

	*w = *made

	ui.Item(".thyra/", "created. Git ignores it")
	ui.Info("Thyra uses branch %s of this checkout, and its folder %s", ui.Style(ui.Bold, w.Branch()), ui.Style(ui.Bold, w.Path()+"/"))

	if w.Context.Spec.Repository.URL == "" {
		ui.Warn("This repository has no remote yet. Add one as a backup, and for Flux to pull from, with git remote add origin <url>")
	}

	return nil
}

// zotAddress is where the machines reach the registry cache, host:port: the one --zot
// or the wizard chose, else the workspace's; empty without one.
func zotAddress(w *workspace.Workspace, o *Options) string {
	address := o.zot

	if address == "here" {
		if o.zotHere == "" {
			o.zotHere = registry.ZotHere()
		}

		address = o.zotHere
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
func checkInstallerRepo(w *workspace.Workspace, repo string, login bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	s := ui.Begin("Checking that you can push to %s", repo)

	if err := imager.CanPush(ctx, repo, registry.Options(w, repo)...); err != nil {
		host, _, _ := strings.Cut(repo, "/")
		s.Fail("You can't push to %s yet", repo)
		ui.Hint("%s", ui.Capitalise(ui.Truncate(err.Error(), 240)))

		if errors.Is(err, imager.ErrNotAllowed) {
			ui.Warn("Log in with docker login %s (or podman login %s) before you run thyra bootstrap, which pushes the installer there", host, host)
		}
	} else {
		s.Succeed("You can push to %s", repo)
	}

	switch {
	case login:
		ui.OK("The machines pull it with the login in .thyra/%s", workspace.RegistryAuth)
	case strings.HasPrefix(repo, "ghcr.io/"):
		ui.Warn("New packages on ghcr.io are private. Make this one public in its settings once we've pushed it,")
		ui.Warn("or give the machines a login with thyra os registry-login ghcr.io")
	}
}
