package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/resources/block"
	runtimeres "github.com/siderolabs/talos/pkg/machinery/resources/runtime"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/state"
	"github.com/vehagn/thyra/thyra/workspace"
	"github.com/vehagn/thyra/thyra/zot"
)

const bootstrapUsage = `thyra bootstrap [folder] [flags]: bring up a cluster from scratch

We start with thyra init, which keeps the settings that are already here unless you want to
start over. Next, we

  1. commit the folder, and push it if you want to (with your own git and its settings)
  2. build the boot ISOs into .thyra/iso/ (with the Talos imager, in podman or docker)
  3. run Thyra on this machine, and wait for the machines you boot
  4. show the hardware of each machine, and ask which disk to install on, as well as what else
     depends on the hardware. No disk is touched before you say yes
  5. add a file for each machine to <path>/machines/, and commit it
  6. hand each machine its config, so that it installs Talos
  7. start etcd, wait for Kubernetes, and write .thyra/talosconfig and .thyra/kubeconfig

If it's interrupted, you can run it again to continue. Steps that are already done are skipped.
Once the cluster is up, use thyra node add for more machines, and thyra sync to apply changes.
`

// showSettings shows what thyra goes by where .thyra/context.yaml and cluster.yaml are there
// already.
func showSettings(w *workspace.Workspace, inv *render.Inventory) {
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

	addresses := "DHCP (reserve one for each machine)"
	if spec.Network.Static() {
		addresses = "static (we ask for each machine)"
	}

	machines := "none yet"
	if n := len(inv.Machines); n > 0 {
		names := make([]string, n)
		for i, m := range inv.Machines {
			names[i] = m.Name
		}

		machines = strings.Join(names, ", ")
	}

	files := w.Path() + "/" + render.ClusterFile
	if w.Has(workspace.ContextFile) { // a clone has none yet
		files += " and .thyra/" + workspace.ContextFile
	}

	section("Settings")
	hintf("Detected existing %s with config:", files)

	for _, row := range [][2]string{
		{"cluster", inv.Cluster.Name},
		{"endpoint", orDefault(spec.Endpoint, "the first control plane, once it has booted")},
		{"OS", runs},
		{"installer", installer},
		{"Secure Boot", secureBoot},
		{"CNI", cni},
		{"addresses", addresses},
		{"machines", machines},
		{"Thyra", orDefault(spec.Enrolment.URL, orDefault(w.Context.Spec.Thyra.URL, "not set"))},
		{"git", "branch " + w.Branch() + ", folder " + w.Path() + "/"},
		{"zot", zot},
	} {
		say("     %s %s", ui.style(styleDim, fmt.Sprintf("%-12s", row[0])), row[1])
	}
}

func cmdBootstrap(args []string) error {
	var o bootstrapOptions

	fs := bootstrapFlags("bootstrap", bootstrapUsage, &o, true)
	if err := parseBootstrap(fs, &o, args); err != nil {
		return err
	}

	p := newPrompter(o.yes)

	if err := canBootstrap(&o); err != nil {
		return err
	}

	if err := canRestore(&o); err != nil {
		return err
	}

	w, written, err := initWorkspace(p, &o)
	if err != nil {
		return err
	}

	if len(written) > 0 && p.interactive() {
		box("Before the bootstrap",
			"You can edit "+w.Path()+"/ before we start. If your machines need an",
			"extension to be able to boot, e.g. firmware for a network card, add",
			"it to cluster.yaml now. We suggest the other extensions, and ask for",
			"the install disk, once we've seen the hardware of each machine.",
		)

		if ok, err := p.confirm("Start the bootstrap?"); err != nil || !ok {
			if err == nil {
				say("\nRun %s when you're ready.", code("thyra bootstrap"))
			}

			return err
		}
	}

	// From here on the workspace's settings are the defaults of every command.
	os.Setenv("THYRA_WORKSPACE", w.Root)

	if err := applyWorkspace(); err != nil {
		return err
	}

	// Each wait has its own timeout (--timeout): the time you take to answer isn't one.
	ctx, stop := signalContext()
	defer stop()

	b := newBootstrapper(w, p, &o, bootstrapCommand)
	defer func() { b.stopThyra() }()

	stayAwake()

	return b.run(ctx)
}

// canBootstrap finds what would stop a bootstrap half way, before we ask anything.
func canBootstrap(o *bootstrapOptions) error {
	if err := canCommit(o.folder); err != nil {
		return err
	}

	// Without a machine yet, there's an ISO to build.
	if files, _ := filepath.Glob(filepath.Join(o.folder, o.path, render.MachinesFolder, "*.yaml")); len(files) > 0 {
		return nil
	}

	return imager.Ready(context.Background())
}

// canRestore checks that a snapshot of etcd is there, and the keys that the cluster in it had:
// with others, nothing in Kubernetes could be read.
func canRestore(o *bootstrapOptions) error {
	if o.restoreEtcd == "" {
		return nil
	}

	if _, err := os.Stat(o.restoreEtcd); err != nil {
		return fmt.Errorf("the snapshot of etcd isn't there: %w", err)
	}

	if w, err := workspace.Open(o.folder); err != nil || !w.Has(workspace.SecretsBundle) {
		return errors.New("a snapshot of etcd only works with the keys of the cluster that it's from, and they aren't here. If you have a backup, get them back with thyra restore <backup>")
	}

	return nil
}

// notRunning makes sure that no etcd is in the way of the one we restore.
func (b *bootstrapper) notRunning(ctx context.Context) error {
	starter, err := b.etcdStarter()
	if err != nil {
		return err
	}

	on, err := starter.Running(ctx, b.inv)
	if err != nil || on == "" {
		return err
	}

	return fmt.Errorf("etcd still runs on %s, and a snapshot can only be restored without it. To go back to the snapshot anyway, wipe each control plane first with thyra node reset <name> --graceful=false --reboot", on)
}

// etcdStarter starts the cluster's etcd, new or from a snapshot.
func (b *bootstrapper) etcdStarter() (*rollout.Bootstrapper, error) {
	bundle, err := secrets.LoadBundle(b.w.File(workspace.SecretsBundle))
	if err != nil {
		return nil, err
	}

	cfg, err := rollout.AdminTalosConfig(bundle, b.inv.ControlPlaneAddresses())
	if err != nil {
		return nil, err
	}

	return &rollout.Bootstrapper{
		Machines: &rollout.TalosMachines{Config: cfg}, Snapshot: b.o.restoreEtcd, Wait: 10 * time.Minute, Log: slog.New(logHandler()),
	}, nil
}

// canCommit checks that git knows who you are: it refuses to commit otherwise.
func canCommit(folder string) error {
	if !fileExists(folder) {
		folder = "."
	}

	if _, err := (gitRepo{dir: folder}).run("var", "GIT_COMMITTER_IDENT"); err != nil {
		return errors.New(`git doesn't know who you are yet, and we make commits. Tell it with git config --global user.name "<your name>" and git config --global user.email <your address>`)
	}

	return nil
}

const bootstrapCommand = "thyra bootstrap"

// bootstrapper is one run of thyra bootstrap after init, or of thyra node add, remove or
// replace, which are made of the same steps.
type bootstrapper struct {
	o *bootstrapOptions
	p *prompter
	w *workspace.Workspace
	g gitRepo
	// cmd is the command that runs, for its commits, and args its arguments: with those it
	// goes on where a run stopped.
	cmd, args string
	// opts reach the repository and the cluster, with the workspace's settings.
	opts *gitOptions

	inv *render.Inventory
	// client talks to the Thyra on this machine, and stopThyra stops the one this run
	// started, if it did.
	client    *client
	stopThyra func()
	// stopped are the machines that this run has said to have stopped, by address.
	stopped map[string]time.Time
	// roles are the roles settled for the machines this run adds, by name.
	roles map[string]string
	// waiting are the machines that have asked for a config and don't have their real one.
	waiting []*waitingMachine
	// back are the machines that comeBack found: in machines/, but not installed. Until each is
	// settled, inv is without it.
	back map[string]*v1alpha1.Machine
	// offers are the configs to hand to machines that ask, by UUID.
	offers map[string]offer
	// partitioned: this run has asked about the partitions.
	partitioned bool

	// look reads the hardware of the machine at an address, apply gives it a config, try one
	// with another network, and installed says how far its install is. All go through its
	// Talos API, with keys that open it; tests replace them.
	look      func(ctx context.Context, keys *secrets.Bundle, name, address string) (*machineHardware, error)
	apply     func(ctx context.Context, keys *secrets.Bundle, address string, config []byte) error
	try       func(ctx context.Context, keys *secrets.Bundle, address string, m render.Machine, config []byte) error
	installed func(ctx context.Context, keys *secrets.Bundle, address string) (*runtimeres.UnattendedInstallStatusSpec, error)
	// wipeDisk wipes a disk that the machine doesn't use, and volumes says what has become of
	// its volumes.
	wipeDisk func(ctx context.Context, keys *secrets.Bundle, address, disk string) error
	volumes  func(ctx context.Context, keys *secrets.Bundle, address string) (map[string]block.VolumeStatusSpec, error)
}

// newBootstrapper is a run of cmd in a workspace whose settings are in the environment
// (applyWorkspace).
func newBootstrapper(w *workspace.Workspace, p *prompter, o *bootstrapOptions, cmd string, args ...string) *bootstrapper {
	return &bootstrapper{
		o: o, p: p, w: w, g: gitRepo{dir: w.Root}, cmd: cmd, args: strings.Join(args, " "),
		opts:   addGitFlags(flag.NewFlagSet(cmd, flag.ContinueOnError)),
		client: localClient(w), stopThyra: func() {}, back: map[string]*v1alpha1.Machine{},
		look: readHardware, apply: applyConfig, try: tryConfig, installed: installStatus, wipeDisk: wipeDisk, volumes: readVolumes,
	}
}

// again is the command line that goes on where this run stops.
func (b *bootstrapper) again() string { return strings.TrimSpace(b.cmd + " " + b.args) }

func (b *bootstrapper) run(ctx context.Context) error {
	if err := b.reload(); err != nil {
		return err
	}

	if b.o.restoreEtcd != "" {
		if err := b.notRunning(ctx); err != nil {
			return err
		}
	}

	// Every question before the slow steps, so nobody waits for an installer build to be
	// asked how many machines there are.
	if err := b.resume(); err != nil {
		return err
	}

	names, err := b.nodeNames()
	if err != nil {
		return err
	}

	if err := b.settleRoles(names); err != nil {
		return err
	}

	if names, err = b.comeBack(ctx, names, true); err != nil {
		return err
	}

	if done, err := b.addNetworks(ctx); err != nil || done && len(names) == 0 {
		return err
	}

	if err := b.checkConfigs(); err != nil {
		return err
	}

	if err := b.commitCluster(); err != nil {
		return err
	}

	if err := b.enlist(ctx, names); err != nil {
		return err
	}

	if err := b.install(ctx, b.withRole(render.RoleControlPlane)); err != nil {
		return err
	}

	if err := b.etcd(ctx); err != nil {
		return err
	}

	if err := b.record(ctx, nil); err != nil {
		return err
	}

	b.done()

	return nil
}

// enlist takes new machines to where they only have to install: with a boot ISO for each,
// it runs Thyra, waits until they ask it for a config, settles what depends on their
// hardware, and writes their Machines.
func (b *bootstrapper) enlist(ctx context.Context, names []string) error {
	if err := b.registryCache(ctx); err != nil {
		return err
	}

	isos, err := b.isos(ctx, names)
	if err != nil {
		return err
	}

	section("Thyra")

	if err := b.startThyra(ctx); err != nil {
		return err
	}

	if err := b.enrol(ctx, names, isos); err != nil {
		return err
	}

	if err := b.settle(ctx); err != nil {
		return err
	}

	// Now that the extensions are settled, and with zot up, where it may live.
	if err := b.installer(ctx); err != nil {
		return err
	}

	section("Install")
	hintf("%s machine gets its config, installs Talos, and reboots", plural(len(b.waiting), "The", "Each"))

	return nil
}

// withRole are the machines in machines/ with a role.
func (b *bootstrapper) withRole(role string) []render.Machine {
	return slices.DeleteFunc(slices.Clone(b.inv.Machines), func(m render.Machine) bool { return m.Role != role })
}

// registryCache runs zot here when the cluster has one at this machine's address, and
// otherwise checks that the one elsewhere answers.
func (b *bootstrapper) registryCache(ctx context.Context) error {
	spec := b.w.Context.Spec.Zot
	if spec == nil {
		return nil
	}

	section("Registry cache")
	hintf("The machines pull their images through zot, or straight from the registries if zot is down")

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
		warnf("zot at %s doesn't answer. Until it does, the machines pull straight from the registries", spec.Address)
		hintf("To run it there, make a folder with all it needs with %s", code("thyra zot bundle <folder>"))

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

	b.inv = without(inv, slices.Collect(maps.Keys(b.back))...)

	return nil
}

// installer makes sure the installers the machines install from are there: an
// installer of our own (Secure Boot, or spec.talos.installer) built and pushed when its
// registry doesn't have it, one per schematic; the Image Factory's registered.
func (b *bootstrapper) installer(ctx context.Context) error {
	spec := &b.inv.Spec
	if spec.Talos.Installer == "" {
		section("Image Factory")
		hintf("We tell it which extensions the machines need, so that it can build their installers")

		targets, err := installerTargets(b.inv)
		if err != nil {
			return err
		}

		for _, t := range targets {
			if err := registerTarget(ctx, env("TALOS_FACTORY_URL", defaultFactory), b.inv, t); err != nil {
				warnf("%s", capitalise(err.Error()))
				hintf("Make sure to run %s before the machines install", code("thyra talos schematic --register"))
			}
		}

		return nil
	}

	return ensureInstallers(ctx, b.w, b.inv, installerOptions{unreachable: b.o.unreachableInstaller})
}

// etcd starts etcd, waits for Kubernetes, and writes your own access.
func (b *bootstrapper) etcd(ctx context.Context) error {
	section("etcd and Kubernetes")

	starter, err := b.etcdStarter()
	if err != nil {
		return err
	}

	name, err := starter.Bootstrap(ctx, b.inv)

	switch {
	case errors.Is(err, rollout.ErrAlreadyBootstrapped) && b.o.restoreEtcd == "":
		okf("%s", capitalise(err.Error()))
	case err != nil:
		return err
	case b.o.restoreEtcd != "":
		okf("etcd runs on %s, with what Kubernetes knew when the snapshot was made", name)
	default:
		okf("etcd runs on %s", name)
	}

	if len(b.withRole(render.RoleControlPlane)) > 1 && err == nil {
		hintf("The other control planes join it by themselves")
	}

	// Workers answer once a control plane has signed their certificates, and they ask one
	// at the endpoint: with a virtual IP there, that takes etcd.
	if err := b.install(ctx, b.withRole(render.RoleWorker)); err != nil {
		return err
	}

	bundle, err := secrets.LoadBundle(b.w.File(workspace.SecretsBundle))
	if err != nil {
		return err
	}

	runner, done, err := b.opts.syncTargets(ctx, bundle, b.inv)
	if err != nil {
		return err
	}
	defer done()

	names := make([]string, len(b.inv.Machines))
	for i, m := range b.inv.Machines {
		names[i] = m.Name
	}

	if err := waitNodes(ctx, runner.Kube, names, false, b.o.timeout); err != nil {
		return err
	}

	if b.o.restoreEtcd != "" {
		if err := waitBack(ctx, runner, b.inv.Machines, b.o.timeout); err != nil {
			return err
		}
	}

	// Flux's read access first: the Flux the bootstrap folder starts reads the repository.
	if err := b.fluxSecret(ctx, bundle); err != nil {
		return err
	}

	if err := b.applyBootstrap(ctx, bundle); err != nil {
		return err
	}

	// Without a CNI, which that folder has, no node is ever Ready.
	if err := waitNodes(ctx, runner.Kube, names, true, b.o.timeout); err != nil {
		return err
	}

	if len(b.withRole(render.RoleControlPlane)) > 1 {
		if err := waitEtcd(ctx, runner.Gates, b.o.timeout); err != nil {
			return err
		}
	}

	return b.accessFiles()
}

// accessFiles writes your own access into .thyra/: with the control planes as they are now.
func (b *bootstrapper) accessFiles() error {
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
// Kubernetes answers.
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

	hintf("We apply the files in %s/ once, in order of name. After that, what they install is up to Flux or you", scaffold.BootstrapPath)

	return a.applyFolder(ctx, dir)
}

// known are the machines that a sync has found installed, by the state folder.
func (b *bootstrapper) known() ([]string, error) {
	dir, err := state.Open(b.opts.stateDir)
	if err != nil {
		return nil, err
	}

	st, err := dir.Load()
	if err != nil {
		return nil, err
	}

	return sortedKeys(st.Machines), nil
}

// forgetWaiting drops the machines that are about to install from the state folder. One that was
// wiped without Thyra, e.g. from its ISO's boot menu, is still there with what it had before, so
// thyra plan would want to upgrade it to what it runs already.
func (b *bootstrapper) forgetWaiting() error {
	dir, err := state.Open(b.opts.stateDir)
	if err != nil {
		return err
	}

	for _, w := range b.waiting {
		if _, err := dir.Forget(w.name()); err != nil {
			return err
		}
	}

	return nil
}

// record has the state folder, which thyra plan compares git with, know the machines that
// this run brought or took away: those among names, or all of them without names. It is
// thyra sync for these alone. What git has for the others waits for a sync of yours, and
// so does this if it fails.
func (b *bootstrapper) record(ctx context.Context, names []string) error {
	mine, others, err := b.changes(ctx, names)
	if err != nil {
		return err
	}

	if len(mine) > 0 {
		list := strings.Join(mine, ", ")
		s := begin("Syncing %s", list)

		err := b.syncOnly(ctx, mine)

		switch {
		case ctx.Err() != nil:
			s.end()

			return ctx.Err()
		case err != nil:
			s.fail("Couldn't sync %s: %v", list, err)
			hintf("Try again with %s", code("thyra sync "+strings.Join(mine, " ")))
		case !slices.ContainsFunc(mine, func(n string) bool { _, ok := b.inv.Machine(n); return ok }):
			s.succeed("Thyra no longer keeps track of %s", list)
		default:
			s.succeed("%s %s in sync", list, plural(len(mine), "is", "are"))
		}
	}

	if len(others) > 0 {
		infof("Git also has changes for %s. Take a look at them with %s, and apply them with %s", strings.Join(others, ", "), code("thyra plan"), code("thyra sync"))
	}

	return nil
}

// changes are the machines for which git and the state folder differ: those that are new or
// gone, among names if there are any, and the others.
func (b *bootstrapper) changes(ctx context.Context, names []string) (mine, others []string, err error) {
	planner, err := b.opts.planner(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer planner.Source.Close()

	res, err := planner.Make(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer res.Cleanup()

	for _, m := range res.Plan.Machines {
		ours := m.Action == plan.ActionInstall || m.Action == plan.ActionRemove

		switch {
		case m.Action == plan.ActionNone:
		case ours && (len(names) == 0 || slices.Contains(names, m.Name)):
			mine = append(mine, m.Name)
		default:
			others = append(others, m.Name)
		}
	}

	return mine, others, nil
}

// syncOnly syncs machines alone, with its log in Thyra's.
func (b *bootstrapper) syncOnly(ctx context.Context, machines []string) error {
	log, err := b.openLog()
	if err != nil {
		return err
	}
	defer log.Close()

	ro, err := syncHead(ctx, b.opts, syncOptions{registryAuth: env("THYRA_REGISTRY_AUTH", ""), log: slog.New(slog.NewJSONHandler(log, nil)), machines: machines})
	if err == nil && ro.Phase != state.PhaseDone {
		err = fmt.Errorf("the rollout is %s", ro.Phase)
	}

	return err
}

func (b *bootstrapper) done() {
	section("Done")
	okf("Cluster %s is up", ui.style(styleBold, b.inv.Cluster.Name))

	box("Next",
		"You can use talosctl and kubectl for the next 12 hours by running",
		"  `export TALOSCONFIG="+b.w.File(workspace.TalosConfig)+" KUBECONFIG="+b.w.File(workspace.KubeConfig)+"`",
		"After that, `thyra talosconfig` and `thyra kubeconfig` make new files.",
		"",
		"Run `thyra backup`, and copy the file somewhere else. It has the cluster's keys, which",
		"git ignores. Without them you can't manage the machines any more, only wipe them.",
		"",
		"To change something, edit it, commit it, and run `thyra sync`, which shows what",
		"would change and asks first. `thyra status` shows how the cluster is doing.",
		"",
		"To add a machine, run `thyra node add <name>`.",
	)

	if !b.inv.Spec.Network.Static() {
		box("Addresses",
			"The machines got their addresses from DHCP, and need to keep them. Make",
			"sure to reserve each one in your DHCP server, or make it static with",
			"`thyra node address <name>`.",
		)
	}

	if z := b.w.Context.Spec.Zot; z != nil {
		lines := []string{
			"The machines pull their images through zot at " + z.Address + ".",
			"If it's down, they pull straight from the registries instead, which is",
			"slower, though nothing stops.",
		}

		if inZot(b.w, b.inv.Spec.Talos.Installer) {
			lines = append(lines,
				"",
				"The installer is only in zot ("+b.inv.Spec.Talos.Installer+"),",
				"so make sure zot is running (`thyra zot up`) for new machines and upgrades.",
			)
		}

		lines = append(lines,
			"",
			"You can also run zot somewhere else, with",
			"  `thyra zot bundle <folder> --address <host>` on another host, e.g. a NAS",
			"  `thyra zot cluster --address <IP>` in the cluster",
			"Next, push the installer there with `thyra talos installer`, commit, and run",
			"`thyra sync`.",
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

	return "Flannel with kube-proxy (the Talos default)"
}
