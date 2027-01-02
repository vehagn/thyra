// Package bootstrap installs Talos on new machines and makes a cluster of them, and looks after its machines
// later: thyra bootstrap, and thyra node add, replace, remove, address and reset.
//
// A new cluster, and a machine that joins, leaves or is replaced, are made of the same steps, so they all go
// through the bootstrapper. Each thing that it settles has a file: the disks, the roles, the network.
package bootstrap

import (
	"context"
	"errors"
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
	flag "github.com/spf13/pflag"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/bootmedium/protocol"
	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/cmd/cluster"
	"github.com/vehagn/thyra/thyra/cmd/flash"
	"github.com/vehagn/thyra/thyra/cmd/images"
	"github.com/vehagn/thyra/thyra/cmd/registry"
	"github.com/vehagn/thyra/thyra/cmd/setup"
	"github.com/vehagn/thyra/thyra/enrol"
	"github.com/vehagn/thyra/thyra/git"
	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/internal/clusterdir"
	"github.com/vehagn/thyra/thyra/internal/host"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/manifests"
	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/state"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
	"github.com/vehagn/thyra/thyra/zot"
)

// Usage is the help of thyra bootstrap.
const Usage = `thyra bootstrap [folder] [flags]: bring up a cluster from scratch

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

// Cmd is thyra bootstrap: it sets the repository up if thyra init hasn't, and brings up the cluster.
func Cmd(fs *flag.FlagSet) cli.Run {
	var o options

	setup.Flags(fs, &o.Options)
	o.controlPlaneNodesFlag(fs)
	o.classFlag(fs)
	o.enrolFlags(fs)
	fs.StringVar(&o.Nodes, "nodes", "", "the names of the machines, comma-separated, or how many there are (node-1, node-2, and so on). Those already in machines/ are left as they are (we ask if you leave this out, and with --yes it's 1 for a new cluster, or else none)")
	fs.StringVar(&o.RestoreEtcd, "restore-etcd", "", "restore etcd from this snapshot, when the machines in the cluster are gone or have been wiped. You need the cluster's keys as well, which you can get back with thyra restore")

	return func(ctx context.Context, args []string) error {
		if err := o.Settle(fs, args); err != nil {
			return err
		}

		o.KeepSettings = o.RestoreEtcd != "" // the snapshot goes with these

		return runBootstrap(ctx, &o)
	}
}

func runBootstrap(ctx context.Context, o *options) error {
	p := ui.NewPrompter(o.Yes)

	if err := canBootstrap(o); err != nil {
		return err
	}

	if err := canRestore(o); err != nil {
		return err
	}

	w, written, err := setup.InitWorkspace(p, &o.Options)
	if err != nil {
		return err
	}

	if len(written) > 0 && p.Interactive() {
		ui.Box("Before the bootstrap",
			"You can edit "+clusterdir.ClusterFile(w)+" and "+w.Path()+"/ before we start. If your machines need an",
			"extension to be able to boot, e.g. firmware for a network card, add",
			"it to cluster.yaml now. We suggest the other extensions, and ask for",
			"the install disk, once we've seen the hardware of each machine.",
		)

		p.ForgetTyped()

		if ok, err := p.Confirm("Start the bootstrap?"); err != nil || !ok {
			if err == nil {
				ui.Say("\nRun %s when you're ready.", ui.Code("thyra bootstrap"))
			}

			return err
		}
	}

	b := newBootstrapper(w, p, o, bootstrapCommand, o.again()...)
	defer func() { b.stopThyra() }()

	unlock, err := b.checkout.Lock()
	if err != nil {
		return err
	}
	defer unlock()

	host.StayAwake()

	return b.run(ctx)
}

// canBootstrap finds what would stop a bootstrap half way, before we ask anything.
func canBootstrap(o *options) error {
	if err := canCommit(o.Folder); err != nil {
		return err
	}

	// Without a machine yet, there's an ISO to build.
	if files, _ := filepath.Glob(filepath.Join(o.Folder, o.Path, render.MachinesFolder, "*.yaml")); len(files) > 0 {
		return nil
	}

	return imager.Ready(context.Background())
}

// canRestore checks that a snapshot of etcd is there, and the keys that the cluster in it had:
// with others, nothing in Kubernetes could be read.
func canRestore(o *options) error {
	if o.RestoreEtcd == "" {
		return nil
	}

	if _, err := os.Stat(o.RestoreEtcd); err != nil {
		return fmt.Errorf("couldn't find the snapshot of etcd: %w", err)
	}

	if w, err := workspace.Open(o.Folder); err != nil || !w.Has(workspace.SecretsBundle) {
		return errors.New("a snapshot of etcd only works together with the keys from the same cluster, and they aren't here. If you have a backup, you can restore them with thyra restore <backup>")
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

	return fmt.Errorf("etcd is still running on %s, so we can't restore the snapshot. If you want to go back to it anyway, first wipe every control plane node with thyra node reset <name> --graceful=false --reboot", on)
}

// etcdStarter starts the cluster's etcd, new or from a snapshot.
func (b *bootstrapper) etcdStarter() (*rollout.Bootstrapper, error) {
	bundle, err := b.w.Bundle()
	if err != nil {
		return nil, err
	}

	machines, err := rollout.AdminMachines(bundle)
	if err != nil {
		return nil, err
	}

	return &rollout.Bootstrapper{
		Machines: machines, Snapshot: b.o.RestoreEtcd, Wait: 10 * time.Minute, Log: slog.New(ui.LogHandler()),
	}, nil
}

// canCommit checks that git knows who you are: it refuses to commit otherwise.
func canCommit(folder string) error {
	if !workspace.Exists(folder) {
		folder = "."
	}

	if _, err := (git.Repo{Dir: folder}).Run("var", "GIT_COMMITTER_IDENT"); err != nil {
		return errors.New(`we need to make commits, but git doesn't know who you are yet. You can fix that with git config --global user.name "<your name>" and git config --global user.email <your address>`)
	}

	return nil
}

const bootstrapCommand = "thyra bootstrap"

// bootstrapper is one run of thyra bootstrap after init, or of thyra node add, remove or
// replace, which are made of the same steps.
type bootstrapper struct {
	o *options
	p *ui.Prompter
	w *workspace.Workspace
	g git.Repo
	// cmd is the command that runs, for its commits, and args its arguments: with those it
	// goes on where a run stopped.
	cmd, args string
	// checkout reaches the repository and the cluster.
	checkout *cluster.Checkout

	inv *render.Inventory
	// store has the machines that ask for a config, and stopThyra stops what they ask.
	store     *enrol.Store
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
	// leaving take a machine that doesn't answer, and comes back, out of the cluster before it's
	// installed again, by name. agreed are the disks that you've let us wipe.
	leaving map[string]func(context.Context) error
	agreed  []protocol.Disk
	// written: this run has written its new machines to git, so no commit follows.
	written bool
	// adding: this is node add, so a new machine may differ from the ones that are there.
	adding bool
	// kubernetes is the version that the running cluster has, if there is one: new machines get
	// that rather than cluster.yaml's.
	kubernetes string
	// partitioned: this run has asked about the partitions.
	partitioned bool

	// serve has s answer the machines, until stop.
	serve func(s *enrol.Server) (stop func(), err error)
	// reached checks that the machines' way to Thyra leads here.
	reached func(ctx context.Context) error
	// picked is what you've picked for each new machine before its ISO was built (pickClasses).
	picked map[string]settings
	// cached: this run has seen to the registry cache.
	cached bool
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
	// buildISO builds a machine's boot ISO, medium finds the one disk of a running machine that
	// holds one, and flash writes a new one there.
	buildISO func(ctx context.Context, iso *images.ISO) (string, error)
	medium   func(ctx context.Context, keys *secrets.Bundle, m render.Machine, isoBytes int64) (flash.Medium, error)
	system   func(ctx context.Context, keys *secrets.Bundle, m render.Machine) (id, words string)
	flash    func(ctx context.Context, keys *secrets.Bundle, endpoint string, m render.Machine, iso string) error
}

// newBootstrapper is a run of cmd in a workspace.
func newBootstrapper(w *workspace.Workspace, p *ui.Prompter, o *options, cmd string, args ...string) *bootstrapper {
	b := &bootstrapper{
		o: o, p: p, w: w, g: git.Repo{Dir: w.Root}, cmd: cmd, args: strings.Join(args, " "),
		checkout: &cluster.Checkout{Workspace: w}, store: enrol.NewStore(256), stopThyra: func() {}, back: map[string]*v1alpha1.Machine{},
		picked:  map[string]settings{},
		leaving: map[string]func(context.Context) error{},
		serve: func(s *enrol.Server) (func(), error) {
			return s.Start(listenAddress(w), w.File(workspace.CADir, keys.ServerCert), w.File(workspace.CADir, keys.ServerKey))
		},
		buildISO: func(ctx context.Context, iso *images.ISO) (string, error) { return iso.Build(ctx, "") },
		look:     readHardware, apply: applyConfig, try: tryConfig, installed: installStatus, wipeDisk: wipeDisk, volumes: readVolumes,
		medium: flash.BootMedium, system: flash.SystemDisk, flash: flash.InPlace,
	}
	b.reached = b.reachThyra

	return b
}

// again is the command line that goes on where this run stops.
func (b *bootstrapper) again() string { return strings.TrimSpace(b.cmd + " " + b.args) }

func (b *bootstrapper) run(ctx context.Context) error {
	if err := b.reload(); err != nil {
		return err
	}

	if b.o.RestoreEtcd != "" {
		if err := b.notRunning(ctx); err != nil {
			return err
		}
	}

	if err := b.checkClasses(); err != nil {
		return err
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

	if err := b.pickClasses(names); err != nil {
		return err
	}

	if len(b.missing(names))+len(b.waiting) > 0 {
		if err := b.canInstall(ctx); err != nil {
			return err
		}
	}

	if done, err := b.addNetworks(ctx); err != nil || done && len(names) == 0 {
		return err
	}

	if err := b.askKubernetes(ctx, names); err != nil {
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

	ui.Section("Thyra")

	if err := b.startThyra(); err != nil {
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

	ui.Section("Install")
	ui.Hint("%s machine gets its config, installs Talos, and reboots", ui.Plural(len(b.waiting), "The", "Each"))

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
	if spec == nil || b.cached {
		return nil
	}

	b.cached = true

	ui.Section("Registry cache")
	ui.Hint("The machines pull their images through zot, or straight from the registries if zot is down")

	name, _, err := zot.SplitAddress(spec.Address)
	if err != nil {
		return err
	}

	if host.IsLocal(name) {
		return registry.StartZot(ctx, b.w)
	}

	pw, err := b.w.ReadSecret(filepath.Join(workspace.ZotDir, "machine-password"))
	if err != nil {
		return err
	}

	if status, err := registry.AskZot(ctx, b.w, spec.Address, "/v2/", zot.MachineUser, pw, nil); err != nil || status != http.StatusOK {
		if registry.InZot(b.w, b.inv.Spec.OS.Installer) {
			ui.Warn("zot at %s doesn't answer. Until it does, no machine can install, since the installer is only there", spec.Address)
		} else {
			ui.Warn("zot at %s doesn't answer. Until it does, the machines pull straight from the registries", spec.Address)
		}

		ui.Hint("%s", registry.ZotFix(b.w))

		return nil
	}

	ui.OK("zot answers at %s", spec.Address)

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
// installer of our own (Secure Boot, or spec.os.installer) built and pushed when its
// registry doesn't have it, one per schematic; the Image Factory's registered.
func (b *bootstrapper) installer(ctx context.Context) error {
	spec := &b.inv.Spec
	if spec.OS.Installer == "" {
		ui.Section("Image Factory")
		ui.Hint("We tell it which extensions the machines need, so that it can build their installers")

		targets, err := images.InstallerTargets(b.inv)
		if err != nil {
			return err
		}

		for _, t := range targets {
			if err := t.Register(ctx, images.FactoryURL()); err != nil {
				ui.Warn("%s", ui.Capitalise(err.Error()))
				ui.Hint("Make sure to run %s before the machines install", ui.Code("thyra os schematic --register"))
			}
		}

		return nil
	}

	return images.EnsureInstallers(ctx, b.w, b.inv, images.InstallerOptions{Unreachable: b.o.UnreachableInstaller})
}

// etcd starts etcd, waits for Kubernetes, and writes your own access.
func (b *bootstrapper) etcd(ctx context.Context) error {
	ui.Section("etcd and Kubernetes")

	starter, err := b.etcdStarter()
	if err != nil {
		return err
	}

	name, err := starter.Bootstrap(ctx, b.inv)

	switch {
	case errors.Is(err, rollout.ErrAlreadyBootstrapped) && b.o.RestoreEtcd == "":
		ui.OK("%s", ui.Capitalise(err.Error()))
	case err != nil:
		return err
	case b.o.RestoreEtcd != "":
		ui.OK("etcd is running on %s, and Kubernetes is back to how it was when the snapshot was created", name)
	default:
		ui.OK("etcd is running on %s", name)
	}

	if len(b.withRole(render.RoleControlPlane)) > 1 && err == nil {
		ui.Hint("The other control plane nodes join it by themselves")
	}

	// Workers answer once a control plane node has signed their certificates, and they ask one
	// at the endpoint: with a virtual IP there, that takes etcd.
	if err := b.install(ctx, b.withRole(render.RoleWorker)); err != nil {
		return err
	}

	bundle, err := b.w.Bundle()
	if err != nil {
		return err
	}

	runner, done, err := b.checkout.Runner(ctx, bundle, b.inv)
	if err != nil {
		return err
	}
	defer done()

	names := make([]string, len(b.inv.Machines))
	for i, m := range b.inv.Machines {
		names[i] = m.Name
	}

	if err := waitNodes(ctx, runner.Kube, names, false, b.o.Timeout); err != nil {
		return err
	}

	if b.o.RestoreEtcd != "" {
		if err := waitBack(ctx, runner, b.inv.Machines, b.o.Timeout); err != nil {
			return err
		}
	}

	run := moduleRun{b, bundle}
	if err := run.kubernetes(ctx); err != nil {
		return err
	}

	if err := b.applyBootstrap(ctx, run); err != nil {
		return err
	}

	// Without a CNI, which that folder has, no node is ever Ready.
	if err := waitNodes(ctx, runner.Kube, names, true, b.o.Timeout); err != nil {
		return err
	}

	if len(b.withRole(render.RoleControlPlane)) > 1 {
		if err := waitEtcd(ctx, runner.Gates, b.o.Timeout); err != nil {
			return err
		}
	}

	return cluster.WriteAccess(b.w)
}

// applyBootstrap applies the repository's bootstrap folder once, as soon as
// Kubernetes answers.
func (b *bootstrapper) applyBootstrap(ctx context.Context, run moduleRun) error {
	folder := scaffold.BootstrapPath(b.w.Path())
	dir := filepath.Join(b.w.Root, folder)
	if _, err := os.Stat(dir); err != nil {
		return nil
	}

	rc, err := rollout.AdminKubeConfigFor(run.bundle, b.inv.Cluster.Endpoint, time.Hour)
	if err != nil {
		return err
	}

	a, err := manifests.NewApplier(rc, b.o.Timeout)
	if err != nil {
		return err
	}

	a.Ready = run.ready

	ui.Hint("We apply each file in %s/ once, in alphabetical order. After that, it's up to Flux or you to keep what they've installed up to date", folder)

	return a.ApplyFolder(ctx, dir)
}

// known are the machines that a sync has found installed, by the state folder.
func (b *bootstrapper) known() ([]string, error) {
	dir, err := b.checkout.State()
	if err != nil {
		return nil, err
	}

	st, err := dir.Load()
	if err != nil {
		return nil, err
	}

	return slices.Sorted(maps.Keys(st.Machines)), nil
}

// forgetWaiting drops the machines that are about to install from the state folder. One that was
// wiped without Thyra, e.g. from its ISO's boot menu, is still there with what it had before, so
// thyra plan would want to upgrade it to what it runs already.
func (b *bootstrapper) forgetWaiting() error {
	dir, err := b.checkout.State()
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
		s := ui.Begin("Syncing %s", list)

		err := b.syncOnly(ctx, mine)

		switch {
		case ctx.Err() != nil:
			s.End()

			return ctx.Err()
		case err != nil:
			s.Fail("Couldn't sync %s: %v", list, err)
			ui.Hint("Try again with %s", ui.Code("thyra sync "+strings.Join(mine, " ")))
		case !slices.ContainsFunc(mine, func(n string) bool { _, ok := b.inv.Machine(n); return ok }):
			s.Succeed("Thyra no longer keeps track of %s", list)
		default:
			s.Succeed("%s %s in sync", list, ui.Plural(len(mine), "is", "are"))
		}
	}

	if len(others) > 0 {
		ui.Info("Git also has changes for %s. Take a look at them with %s, and apply them with %s", strings.Join(others, ", "), ui.Code("thyra plan"), ui.Code("thyra sync"))
	}

	return nil
}

// changes are the machines for which git and the state folder differ: those that are new or
// gone, among names if there are any, and the others.
func (b *bootstrapper) changes(ctx context.Context, names []string) (mine, others []string, err error) {
	planner, err := b.checkout.Planner()
	if err != nil {
		return nil, nil, err
	}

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

	ro, err := b.checkout.Sync(ctx, cluster.SyncOptions{Log: slog.New(slog.NewJSONHandler(log, nil)), Machines: machines})
	if err == nil && ro.Phase != state.PhaseDone {
		err = fmt.Errorf("the rollout is %s", ro.Phase)
	}

	return err
}

func (b *bootstrapper) done() {
	ui.Section("Done")
	ui.OK("Cluster %s is up", ui.Style(ui.Bold, b.inv.Cluster.Name))

	ui.Box("Next",
		"You can use talosctl and kubectl for the next 12 hours by running",
		"  `export TALOSCONFIG="+b.w.File(workspace.TalosConfig)+" KUBECONFIG="+b.w.File(workspace.KubeConfig)+"`",
		"After that, you can create new files with `thyra talosconfig` and `thyra kubeconfig`.",
		"",
		"Make sure to create a backup with `thyra backup`, and copy it somewhere else. The cluster's",
		"keys aren't in git, and without them you can no longer manage the machines, only wipe them.",
		"",
		"To change something, edit it, commit the change, and run `thyra sync`, which shows what",
		"would change before it asks you to confirm. Use `thyra status` to see how the cluster is doing.",
		"",
		"To add a machine, run `thyra node add <name>`.",
	)

	if !b.inv.Spec.Network.Static() {
		ui.Box("Addresses",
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

		if registry.InZot(b.w, b.inv.Spec.OS.Installer) {
			lines = append(lines,
				"",
				"The installer is only in zot ("+b.inv.Spec.OS.Installer+"),",
				"so make sure zot is running (`thyra zot up`) for new machines and upgrades.",
			)
		}

		lines = append(lines,
			"",
			"You can also run zot somewhere else, with",
			"  `thyra zot bundle <folder> --address <host>` on another host, e.g. a NAS",
			"  `thyra zot cluster --address <IP>` in the cluster",
			"Next, push the installer there with `thyra os installer`, commit, and run",
			"`thyra sync`.",
		)

		ui.Box("Registry cache (zot)", lines...)
	}
}
