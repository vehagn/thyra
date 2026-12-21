package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"

	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/workspace"
	"github.com/vehagn/thyra/thyra/zot"
)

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

	cni := cniSummary(w)

	addresses := "DHCP (reserve one per machine)"
	if spec.Network.Static() {
		addresses = "static, asked as each machine enrols"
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
		{"endpoint", orDefault(spec.Endpoint, "set when the first control plane enrols")},
		{"runs", runs},
		{"installer", installer},
		{"Secure Boot", secureBoot},
		{"CNI", cni},
		{"addresses", addresses},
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
	hintf("the machines pull through zot first, and straight from the registries when it doesn't answer")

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

// install waits until every machine answers on the Talos API as a member of the cluster:
// Thyra, holding the secrets, hands each machine in git its config.
func (b *bootstrapper) install(ctx context.Context) error {
	section("Install")
	hintf("Thyra hands out the configs while it holds the secrets: the machines fetch them, install and reboot")

	bundle, err := secrets.LoadBundle(b.w.File(workspace.SecretsBundle))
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

	bundle, err := secrets.LoadBundle(b.w.File(workspace.SecretsBundle))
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

	// Flux's file starts a Flux that pulls the repository from origin: not before the
	// commit is there.
	a.ready = func(name string) (bool, error) {
		if !strings.Contains(name, "flux") {
			return true, nil
		}

		return b.fluxCanPull()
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

	if !b.inv.Spec.Network.Static() {
		box("Addresses",
			"The machines keep the addresses DHCP gave them, and Thyra and the",
			"endpoint reach them there: reserve each one in your DHCP server,",
			"or make one static with `thyra node address <name>`.",
		)
	}

	if z := b.w.Context.Spec.Zot; z != nil {
		lines := []string{
			"Every pull tries zot at " + z.Address + " first; when it doesn't",
			"answer, the machines go to the registry itself (docker.io, ghcr.io, ...).",
			"So zot down costs speed, never a running machine or a reboot.",
		}

		if inZot(b.w, b.inv.Spec.Talos.Installer) {
			lines = append(lines,
				"",
				"The installer lives only there ("+b.inv.Spec.Talos.Installer+"): new",
				"machines and upgrades need zot up (`thyra zot up`; bootstrap starts it).",
			)
		}

		lines = append(lines,
			"",
			"To move it off this machine: `thyra zot bundle <folder> --address <host>`",
			"(a NAS) or `thyra zot cluster --address <IP>`, then `thyra talos installer`",
			"to push the installer there, a signed commit and `thyra sync`.",
		)

		box("Registry cache (zot)", lines...)
	}
}

// cniSummary says which CNI the repository sets up, by the files that do it.
func cniSummary(w *workspace.Workspace) string {
	for _, f := range []string{
		filepath.Join(w.Root, scaffold.BootstrapPath, "10-cilium.yaml"),
		filepath.Join(w.ClusterDir(), "controlplane", "cni.yaml"),
		filepath.Join(w.ClusterDir(), "controlplane", "cilium-install.yaml"), // before bootstrap/
	} {
		if _, err := os.Stat(f); err == nil {
			rel, _ := filepath.Rel(w.Root, f)

			return "Cilium (" + filepath.ToSlash(rel) + ")"
		}
	}

	return "Flannel and kube-proxy (Talos's own)"
}
