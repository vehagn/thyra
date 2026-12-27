package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/modules"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/workspace"
	"github.com/vehagn/thyra/thyra/zot"
)

// asker goes through the questions of thyra init for a new cluster. Each one keeps quiet when its
// flag was given, and its default is what we write without it. With --advanced, each part asks for
// more. Nothing is written before you've said yes to all of it.
type asker struct {
	p *prompter
	w *workspace.Workspace
	o *bootstrapOptions
	c *modules.Cluster
	// known says that .thyra/context.yaml was there already.
	known bool
	// again is set when you go through the questions once more: what you answered is the default.
	again bool
}

// askSettings settles what the new cluster should be.
func askSettings(p *prompter, w *workspace.Workspace, o *bootstrapOptions, known bool) (*modules.Cluster, error) {
	a := &asker{p: p, w: w, o: o, known: known}

	for ; ; a.again = true {
		a.c = &modules.Cluster{Workspace: w}

		for _, part := range []func() error{a.cluster, a.network, a.security, a.images, a.machines, a.addons} {
			if err := part(); err != nil {
				return nil, err
			}
		}

		if !p.interactive() {
			return a.c, nil
		}

		section("Settings")
		a.show()

		ok, err := p.yesNo("Use these settings? (Nothing is written yet, and n takes you through the questions again)", true)
		if err != nil || ok {
			return a.c, err
		}
	}
}

// part starts a part of the questions, unless flags answer all of them.
func (a *asker) part(title string, flags ...string) {
	if a.p.interactive() && slices.ContainsFunc(flags, func(f string) bool { return !a.o.set[f] }) {
		section("%s", title)
	}
}

// more reports whether to ask about a flag that only --advanced asks for.
func (a *asker) more(flag string) bool { return a.o.more(a.p, flag) }

func (o *bootstrapOptions) more(p *prompter, flag string) bool {
	return o.advanced && p.interactive() && !o.set[flag]
}

func (a *asker) cluster() (err error) {
	a.part("The cluster", "name", "distribution")

	o, p := a.o, a.p

	if !o.set["name"] {
		def := o.name
		if def == "" {
			def = strings.Trim(clusterName.ReplaceAllString(strings.ToLower(filepath.Base(a.w.Root)), "-"), "-")
		}

		if o.name, err = p.askValid("What should the cluster be called?", orDefault(def, "cluster"), checkClusterName); err != nil {
			return err
		}
	}

	if err := checkClusterName(o.name); err != nil {
		return fmt.Errorf("--name: %w", err)
	}

	if !o.set["distribution"] && p.interactive() {
		var options []choice
		for _, d := range distro.All() {
			options = append(options, choice{d.Name, d.About})
		}

		before := o.distribution
		if o.distribution, err = p.choose("Which distribution?", options, before); err != nil {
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
		Distribution: o.distribution, ExtensionsVersion: o.extensions, KubernetesVersion: withV(orDefault(o.kubeVersion, render.DefaultKubernetesVersion())),
	}

	return nil
}

func (a *asker) versions() (err error) {
	o, p, d := a.o, a.p, distro.MustGet(a.o.distribution)

	if a.more("talos-version") {
		if o.talosVersion, err = p.askValid("Which "+d.Title+" version?", o.talosVersion, checkTalosVersion); err != nil {
			return err
		}

		o.talosVersion = withV(o.talosVersion)
	}

	if d.Extensions != "" && a.more("extensions-version") {
		hintf("The system extensions come from siderolabs/extensions, and the release has to fit the kernel")

		if o.extensions, err = p.askValid("Which siderolabs/extensions release?", o.extensions, checkVersion); err != nil {
			return err
		}

		o.extensions = withV(o.extensions)
	}

	if a.more("kubernetes-version") {
		if o.kubeVersion, err = p.askValid("Which Kubernetes version? (For new machines)", withV(o.kubeVersion), checkVersion); err != nil {
			return err
		}
	}

	if len(d.Architectures) > 1 && a.more("arch") {
		about := map[string]string{"amd64": "x86-64 machines", "arm64": "arm64 machines"}

		var options []choice
		for _, arch := range d.Architectures {
			options = append(options, choice{arch, about[arch]})
		}

		if o.arch, err = p.choose("Which architecture?", options, o.arch); err != nil {
			return err
		}
	}

	if !slices.Contains(d.Architectures, o.arch) {
		warnf("%s only has images for %s so far", d.Title, strings.Join(d.Architectures, " and "))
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

	if !o.set["addresses"] && p.interactive() {
		if o.addresses, err = p.choose("How should the machines get their addresses?", []choice{
			{v1alpha1.AddressesDHCP, "from your DHCP server, where you reserve one for each machine"},
			{v1alpha1.AddressesStatic, "you give each machine its address during the bootstrap, before it installs"},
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
		if o.ntp, err = p.askValid("Which NTP servers? (Comma-separated. One on your own network is best)", o.ntp, checkNTP); err != nil {
			return err
		}
	}

	a.c.NTPServers = splitList(o.ntp)

	return o.modules.ask(p, o, a.c, modules.Network, a.again)
}

// thyraURL asks where the machines reach Thyra.
func (a *asker) thyraURL() (string, error) {
	answer := a.o.thyraURL

	if !a.o.set["thyra-url"] {
		if a.p.interactive() {
			hintf("Thyra runs on this machine while the others install. This address goes in their boot media, so it")
			hintf("should stay the same. We have %s here", orDefault(describeAddresses(), "none that we can see"))
		}

		if answer == "" {
			answer = "https://" + net.JoinHostPort(localAddress(), freePortSaid("8443", "Thyra"))
		}

		var err error
		if answer, err = a.p.askValid("Which address can the machines reach Thyra at?", answer, checkThyraURL); err != nil {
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
	a.part("Security", "secure-boot")

	o, p := a.o, a.p

	if !o.set["secure-boot"] {
		if o.secureBoot, err = p.yesNo("Use Secure Boot with your own keys? (The machines then only boot what you've signed)", o.secureBoot); err != nil {
			return err
		}
	}

	a.c.SecureBoot = o.secureBoot

	// A post-quantum Talos API is what Talos itself does from 1.15 on, so only --advanced asks.
	if newKeys := !a.w.Has(workspace.SecretsBundle); newKeys && keys.PQCSupported(o.talosVersion) && !o.set["pqc"] {
		o.pqc = o.pqc || !a.again

		if a.more("pqc") {
			hintf("Post-quantum certificates (ML-DSA-65) need talosctl 1.15 or later (etcd and Kubernetes stay on ECDSA)")

			if o.pqc, err = p.yesNo("Use post-quantum certificates for the Talos API?", o.pqc); err != nil {
				return err
			}
		}
	} else if !o.set["pqc"] {
		o.pqc = false
	}

	if !a.w.Has(workspace.CADir) && a.more("key-type") {
		if o.keyType, err = p.choose("Which key type for the private CA? (It signs Thyra's and zot's certificates)", []choice{
			{string(keys.ECDSAP384), "ECDSA P-384, as Talos uses"},
			{string(keys.ECDSAP256), "ECDSA P-256, for clients that don't support P-384"},
		}, orDefault(o.keyType, string(keys.DefaultKeyType))); err != nil {
			return err
		}
	}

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

	if err := o.modules.ask(p, o, a.c, modules.Images, a.again); err != nil {
		return err
	}

	cache := zotAddress(a.w, o)

	if !o.set["installer"] {
		before := o.installer
		o.installer = ""

		// In the cache, unless you want it elsewhere.
		if o.ownInstaller() && cache != "" {
			o.installer = cache + defaultInstallerPath(o)
			before = o.installer
		}

		if o.ownInstaller() && (o.installer == "" || a.more("installer")) {
			with := "with your system extensions"
			if o.secureBoot {
				with += ", signed with your keys"
			}

			hintf("The installer is the image that machines install and upgrade Talos from. We build it")
			hintf("%s, and push it to a registry of yours", with)

			var err error
			if o.installer, err = p.askValid("Which repository should the installer go to? (e.g. ghcr.io/<you>/talos-installer)", before, checkRepository); err != nil {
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

	host := registryHost(o.installer)

	o.installerLogin = false
	if host == cache || !p.interactive() || hasRegistryLogin(a.w, host) {
		return nil
	}

	var err error
	o.installerLogin, err = p.yesNo("Is that repository private? (The machines then need a login, which we ask for later)", host == "ghcr.io")

	return err
}

// machines asks for what every machine's config gets. Only --advanced does.
func (a *asker) machines() (err error) {
	o, p := a.o, a.p

	if o.advanced {
		a.part("Machines", "install-disk", "control-plane-workloads")
	}

	if a.more("install-disk") {
		def := "pick"
		if o.installDisk != scaffold.DefaultInstallDisk {
			def = "selector"
		}

		how, err := p.choose("How should the install disk be chosen?", []choice{
			{"pick", "you pick it from each machine's own list during the bootstrap. If there's only one NVMe disk, we use that without asking"},
			{"selector", "by a Talos disk selector that you write now"},
		}, def)
		if err != nil {
			return err
		}

		if how == "selector" {
			hintf("The disk it matches will be wiped, so make sure it doesn't match the boot medium or a data disk")
			hintf(`E.g. disk.transport == "nvme" && disk.size < 300u * GB`)

			if o.installDisk, err = p.askValid("Which disk selector?", o.installDisk, checkDiskSelector); err != nil {
				return err
			}
		} else {
			o.installDisk = scaffold.DefaultInstallDisk
		}
	}

	if a.more("control-plane-workloads") {
		if o.cpWorkloads, err = p.yesNo("Let control planes run ordinary pods too? (Good for a small cluster)", o.cpWorkloads); err != nil {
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
			flags = append(flags, orDefault(m.Flag, m.Name))
		}
	}

	a.part("Add-ons", flags...)

	return a.o.modules.ask(a.p, a.o, a.c, modules.Addons, a.again)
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
		{"OS", runs},
		{"Kubernetes", a.c.KubernetesVersion},
		{"addresses", addresses},
		{"Thyra", a.c.EnrolmentURL},
		{"NTP", strings.Join(a.c.NTPServers, ", ")},
		{"Secure Boot", yesOrNo(o.secureBoot)},
		{"installer", orDefault(o.installer, "the Image Factory")},
	}

	if o.pqc {
		rows = append(rows, [2]string{"Talos API", "post-quantum certificates, so you need talosctl 1.15 or later"})
	}

	if o.advanced {
		disk := "you pick it for each machine"
		if o.installDisk != scaffold.DefaultInstallDisk {
			disk = o.installDisk
		}

		rows = append(rows, [2]string{"disk", disk}, [2]string{"pods", "on workers only"})
		if o.cpWorkloads {
			rows[len(rows)-1][1] = "on control planes too"
		}
	}

	showRows(append(rows, o.modules.rows(func(m *modules.Module) string {
		if m.Summary != nil {
			return m.Summary(a.c)
		}

		return m.Title
	})...))
}

func yesOrNo(yes bool) string {
	if yes {
		return "yes"
	}

	return "no"
}

// rows say for each module, or list of them to pick from, what the cluster has.
func (l moduleList) rows(about func(*modules.Module) string) [][2]string {
	var rows [][2]string

	for _, m := range l {
		short, _, _ := strings.Cut(m.Title, " (")

		switch {
		case m.On && m.Choice != "":
			rows = append(rows, [2]string{moduleChoices[m.Choice].title, about(m)})
		case m.On:
			rows = append(rows, [2]string{short, about(m)})
		case m.Choice == "":
			rows = append(rows, [2]string{short, "no"})
		}
	}

	return rows
}

func showRows(rows [][2]string) {
	for _, row := range rows {
		say("     %s %s", ui.style(styleDim, fmt.Sprintf("%-12s", row[0])), row[1])
	}
}

// writeSettings writes the new cluster's files. It returns those it wrote.
func writeSettings(p *prompter, w *workspace.Workspace, o *bootstrapOptions, c *modules.Cluster) ([]string, error) {
	on := o.modules.on()

	written, err := scaffold.Write(w.Root, c.Values, on.parts()...)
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

	fileTree(written)

	if o.installer == "" {
		return written, nil
	}

	host := registryHost(o.installer)
	if inZot(w, o.installer) {
		okf("We keep the installer in zot, and the machines pull it from there")

		return written, nil
	}

	if o.installerLogin {
		if err := askRegistryLogin(p, w.File(workspace.RegistryAuth), host); err != nil {
			return written, err
		}
	}

	if clusterBuilds(w) {
		if err := buildsOverTLS(w, o.installer); err != nil {
			return written, err
		}

		if err := askPushLogin(p, w, o.installer); err != nil {
			return written, err
		}
	}

	checkInstallerRepo(w, o.installer, hasRegistryLogin(w, host))

	return written, nil
}

// openWorkspace reads .thyra/context.yaml. Without one, it's what a new one will say, but for
// Thyra's address, and known is false.
func openWorkspace(g gitRepo, o *bootstrapOptions) (w *workspace.Workspace, known bool, err error) {
	w, err = workspace.Open(g.dir)

	switch {
	case err == nil:
		return w, true, onBranch(g, w)
	case !errors.Is(err, os.ErrNotExist):
		return nil, false, err
	}

	return &workspace.Workspace{Root: g.dir, Context: v1alpha1.NewContext("local", v1alpha1.ContextSpec{
		Repository: v1alpha1.RepositorySpec{
			URL: orDefault(o.repoURL, g.remoteURL()), Branch: orDefault(g.branch(), workspace.DefaultBranch), Path: o.path,
		},
	})}, false, nil
}

// onBranch checks that the branch Thyra follows is checked out, since our commits go there.
func onBranch(g gitRepo, w *workspace.Workspace) error {
	if b := g.branch(); b != w.Branch() {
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

	item(".thyra/", "created. Git ignores it")
	infof("Thyra uses branch %s of this checkout, and its folder %s", ui.style(styleBold, w.Branch()), ui.style(styleBold, w.Path()+"/"))

	if w.Context.Spec.Repository.URL == "" {
		warnf("This repository has no remote yet. Add one as a backup, and for Flux to pull from, with git remote add origin <url>")
	}

	return nil
}

// zotHere is where the machines reach a zot this machine runs: its address, and zot's
// port, or the next free one when another program holds it.
func zotHere() string {
	return net.JoinHostPort(localAddress(), freePortSaid(zot.DefaultPort, "zot"))
}

// zotAddress is where the machines reach the registry cache, host:port: the one --zot
// or the wizard chose, else the workspace's; empty without one.
func zotAddress(w *workspace.Workspace, o *bootstrapOptions) string {
	address := o.zot

	if address == "here" {
		if o.zotHere == "" {
			o.zotHere = zotHere()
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

	s := begin("Checking that you can push to %s", repo)

	if err := imager.CanPush(ctx, repo, registryOptions(w, repo)...); err != nil {
		host, _, _ := strings.Cut(repo, "/")
		s.fail("You can't push to %s yet", repo)
		hintf("%s", capitalise(truncate(err.Error(), 240)))

		if errors.Is(err, imager.ErrNotAllowed) {
			warnf("Log in with docker login %s (or podman login %s) before you run thyra bootstrap, which pushes the installer there", host, host)
		}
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
