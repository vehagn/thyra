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
	runtimeres "github.com/siderolabs/talos/pkg/machinery/resources/runtime"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/state"
	"github.com/vehagn/thyra/thyra/workspace"
	"github.com/vehagn/thyra/thyra/zot"
)

const bootstrapUsage = `thyra bootstrap [folder] [flags]: bring up a cluster from nothing

Runs thyra init, which keeps the settings that are there unless you start over. Then, each
step skipped when it is done already, so it can be run again after an interruption:
  1. commits the folder and pushes it (with your git and its settings)
  2. builds the boot ISOs (the Talos imager, in podman or docker) into .thyra/iso/
  3. runs Thyra here, holding the secrets, and waits for the machines you boot
  4. shows each machine's hardware, and asks which disk to install on and what else depends
     on it. No disk is touched before you say yes
  5. adds a Machine for each to <path>/machines/, commits and pushes
  6. gives each machine its config, and they install
  7. starts etcd, waits for Kubernetes, writes .thyra/talosconfig and .thyra/kubeconfig
Then Thyra stops: thyra node add brings more machines, and thyra sync applies changes.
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

	addresses := "DHCP (reserve one per machine)"
	if spec.Network.Static() {
		addresses = "static (asked for each machine)"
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

	w, written, err := initWorkspace(p, &o)
	if err != nil {
		return err
	}

	if len(written) > 0 && p.interactive() {
		box("Before the bootstrap",
			"You can edit "+w.Path()+"/ now. If your machines need an extension",
			"to boot at all (firmware for a network card, say), add it to",
			"cluster.yaml. Bootstrap suggests the others, and asks for the",
			"install disk, once it has seen each machine's hardware.",
		)

		if ok, err := p.confirm("Start the bootstrap?"); err != nil || !ok {
			if err == nil {
				say("\nRun %s when you are ready.", code("thyra bootstrap"))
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

	return b.run(ctx)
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

	// look reads the hardware of the machine at an address, apply gives it a config, and
	// installed says how far its install is. All go through its Talos API, with keys that
	// open it; tests replace them.
	look      func(ctx context.Context, keys *secrets.Bundle, name, address string) (*machineHardware, error)
	apply     func(ctx context.Context, keys *secrets.Bundle, address string, config []byte) error
	installed func(ctx context.Context, keys *secrets.Bundle, address string) (*runtimeres.UnattendedInstallStatusSpec, error)
}

// newBootstrapper is a run of cmd in a workspace whose settings are in the environment
// (applyWorkspace).
func newBootstrapper(w *workspace.Workspace, p *prompter, o *bootstrapOptions, cmd string, args ...string) *bootstrapper {
	return &bootstrapper{
		o: o, p: p, w: w, g: gitRepo{dir: w.Root}, cmd: cmd, args: strings.Join(args, " "),
		opts:   addGitFlags(flag.NewFlagSet(cmd, flag.ContinueOnError)),
		client: localClient(w), stopThyra: func() {}, back: map[string]*v1alpha1.Machine{},
		look: readHardware, apply: applyConfig, installed: installStatus,
	}
}

// again is the command line that goes on where this run stops.
func (b *bootstrapper) again() string { return strings.TrimSpace(b.cmd + " " + b.args) }

func (b *bootstrapper) run(ctx context.Context) error {
	if err := b.reload(); err != nil {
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
	hintf("Each machine gets its config, installs Talos and reboots")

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
		hintf("Telling it which extensions the machines need, so that it builds their installers")

		targets, err := installerTargets(b.inv)
		if err != nil {
			return err
		}

		for _, t := range targets {
			if err := registerTarget(ctx, env("TALOS_FACTORY_URL", defaultFactory), b.inv, t); err != nil {
				warnf("%v. Run thyra talos schematic --register before the machines install", err)
			}
		}

		return nil
	}

	return ensureInstallers(ctx, b.w, b.inv, installerOptions{unreachable: b.o.unreachableInstaller})
}

// etcd starts etcd, waits for Kubernetes, and writes your own access.
func (b *bootstrapper) etcd(ctx context.Context) error {
	section("etcd and Kubernetes")

	if err := cmdEtcdBootstrap([]string{"--wait", "10m"}); err != nil {
		return err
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

	kube, err := adminKube(bundle, b.inv)
	if err != nil {
		return err
	}

	names := make([]string, len(b.inv.Machines))
	for i, m := range b.inv.Machines {
		names[i] = m.Name
	}

	if err := waitNodes(ctx, kube, names, false, b.o.timeout); err != nil {
		return err
	}

	// Flux's read access first: the Flux the bootstrap folder starts reads the repository.
	if err := b.fluxSecret(ctx, bundle); err != nil {
		return err
	}

	if err := b.applyBootstrap(ctx, bundle); err != nil {
		return err
	}

	// Without a CNI, which that folder has, no node is ever Ready.
	if err := waitNodes(ctx, kube, names, true, b.o.timeout); err != nil {
		return err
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

	hintf("The files in %s/ are applied once, in order of name. After that, what they installed is up to Flux or you", scaffold.BootstrapPath)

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
			s.fail("Syncing %s: %v", list, err)
			hintf("Try it again with %s", code("thyra sync "+strings.Join(mine, " ")))
		default:
			s.succeed("%s in sync", list)
		}
	}

	if len(others) > 0 {
		infof("Git has changes for %s too. %s shows them, and %s applies them", strings.Join(others, ", "), code("thyra plan"), code("thyra sync"))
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

	if res.Plan.Phase == state.PhaseRefused {
		return nil, nil, errors.New(res.Plan.Error)
	}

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

	ro, err := syncHead(ctx, b.opts, env("THYRA_REGISTRY_AUTH", ""), slog.New(slog.NewJSONHandler(log, nil)), machines)
	if err == nil && ro.Phase != state.PhaseDone {
		err = fmt.Errorf("the rollout is %s", ro.Phase)
	}

	return err
}

func (b *bootstrapper) done() {
	section("Done")
	okf("Cluster %s is up", ui.style(styleBold, b.inv.Cluster.Name))

	box("Next",
		"To use talosctl and kubectl for the next 12 hours (`thyra talosconfig` and",
		"`thyra kubeconfig` make new files after that):",
		"  `export TALOSCONFIG="+b.w.File(workspace.TalosConfig)+" KUBECONFIG="+b.w.File(workspace.KubeConfig)+"`",
		"To change something: edit it, commit, `thyra plan`, then `thyra sync`",
		"To add a machine: `thyra node add <name>`. `thyra node list` shows them all",
	)

	if !b.inv.Spec.Network.Static() {
		box("Addresses",
			"The machines got their addresses from DHCP, and have to keep them.",
			"Reserve each one in your DHCP server, or make it static with",
			"`thyra node address <name>`.",
		)
	}

	if z := b.w.Context.Spec.Zot; z != nil {
		lines := []string{
			"The machines pull their images through zot at " + z.Address + ".",
			"If it is down they pull straight from the registries, which is slower,",
			"but nothing stops.",
		}

		if inZot(b.w, b.inv.Spec.Talos.Installer) {
			lines = append(lines,
				"",
				"The installer is only in zot ("+b.inv.Spec.Talos.Installer+"),",
				"so new machines and upgrades need it running: `thyra zot up`.",
			)
		}

		lines = append(lines,
			"",
			"To run zot elsewhere: `thyra zot bundle <folder> --address <host>` (a NAS,",
			"say) or `thyra zot cluster --address <IP>` (in the cluster). Then push the",
			"installer there with `thyra talos installer`, commit, and run `thyra sync`.",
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
