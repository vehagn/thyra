package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/resources/block"
	runtimeres "github.com/siderolabs/talos/pkg/machinery/resources/runtime"
	"github.com/siderolabs/talos/pkg/machinery/role"
	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/enrol"
	"github.com/vehagn/thyra/thyra/hardware"
	"github.com/vehagn/thyra/thyra/internal/yamldoc"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// waitingMachine is a new machine before it installs. When it first asks for a config it
// gets one to wait with (render.Waiting): it goes on running from its boot medium, touches
// no disk, and answers on its Talos API to keys made for it alone. There bootstrap reads its
// hardware, you settle its install disk, and it tries its network. Then it gets its real
// config, through that API, and installs once.
type waitingMachine struct {
	// doc is its Machine as it goes into machines/, before anything is settled. Its
	// address is where it answers while it waits.
	doc *v1alpha1.Machine
	// keys open its Talos API while it waits: a secrets bundle that nothing else uses.
	keys *secrets.Bundle
	// hw is what was read from it there, and what you settled on that.
	hw *machineHardware
	// tried are the links in hw once it has tried them, maybe in an earlier run: those aren't
	// asked about again.
	tried []yaml.Node

	// given says that it has its real config; notGiven is why it couldn't be handed over.
	given    bool
	notGiven error
}

func (w *waitingMachine) name() string { return w.doc.Metadata.Name }

// machine is its Machine with what is settled so far.
func (w *waitingMachine) machine() (*v1alpha1.Machine, error) {
	doc := *w.doc
	if w.hw == nil {
		return &doc, nil
	}

	doc.Spec.Extensions = slices.Concat(doc.Spec.Extensions, w.hw.extensions)
	doc.Spec.Patches = slices.Concat(w.patches(), w.hw.patches)
	doc.Spec.Classes = slices.Concat(doc.Spec.Classes, w.hw.classes)

	if w.hw.made != "" {
		doc.Spec.Classes = append(doc.Spec.Classes, w.hw.made)
	} else {
		own, err := w.hw.ownPatches()
		if err != nil {
			return nil, err
		}

		doc.Spec.Patches = append(doc.Spec.Patches, own...)
	}

	if w.hw.install != nil {
		doc.Spec.Patches = append(doc.Spec.Patches, *w.hw.install)
	}

	doc.Spec.Patches = slices.Concat(doc.Spec.Patches, w.hw.without, w.tried, w.hw.links)

	if s := w.hw.static; s != nil {
		patches, err := staticPatches(w.name(), *s)
		if err != nil {
			return nil, err
		}

		doc.Spec.Patches = append(doc.Spec.Patches, patches...)
	}

	doc.Spec.Address = cmp.Or(w.hw.address, doc.Spec.Address)

	return &doc, nil
}

// patches are those that the machine keeps from before, if it was in machines/ already.
func (w *waitingMachine) patches() []yaml.Node {
	if w.hw.before != nil {
		return w.hw.before
	}

	return w.doc.Spec.Patches
}

// static is the static address that the machine gets, or has from before, or nil.
func (w *waitingMachine) static() *staticNet {
	if w.hw.static != nil {
		return w.hw.static
	}

	return staticOf(&v1alpha1.Machine{Spec: v1alpha1.MachineSpec{Address: cmp.Or(w.hw.address, w.doc.Spec.Address), Patches: w.patches()}})
}

// main is the address that Thyra reaches the machine at once it has its own network.
func (w *waitingMachine) main() netip.Prefix {
	if s := w.static(); s != nil {
		return s.address
	}

	return w.hw.lease.address
}

// Files of a waiting machine, in .thyra/waiting/<name>/.
const (
	waitingMachineFile = "machine.yaml"
	waitingKeysFile    = "keys.yaml"
	waitingTriedFile   = "tried.yaml"
)

// hold makes a machine that asked for a config one that waits. It is kept in .thyra/
// before it gets the config it waits with, since it asks for no other one after that: a
// bootstrap that is interrupted finds it there again (resume).
func (b *bootstrapper) hold(name, role string, m enrol.Machine) error {
	keys, err := render.ThrowawaySecrets(b.inv.Spec.Talos.Version)
	if err != nil {
		return err
	}

	doc, err := b.newMachine(name, role, m)
	if err != nil {
		return err
	}

	w := &waitingMachine{keys: keys, doc: doc}

	data, err := yamldoc.Marshal(keys)
	if err != nil {
		return err
	}

	if err := workspace.WritePrivate(b.w.File(workspace.WaitingDir, name, waitingKeysFile), data); err != nil {
		return err
	}

	if m := b.back[name]; m != nil { // its Machine is in machines/, but it isn't settled yet
		if err := b.keepPrevious(m); err != nil {
			return err
		}
	}

	b.waiting = append(b.waiting, w)

	return b.saveWaiting(w)
}

// comeBack finds machines that are in machines/ but not installed, such as one that was
// reset: those among names, or with all every one. It returns names with them. Each goes
// through the steps of a new machine and keeps what its Machine says: nobody has looked at
// its disks since, and where its install selector picks several, Talos wipes the first.
// It asks about one that was installed: that may just be turned off.
func (b *bootstrapper) comeBack(ctx context.Context, names []string, all bool) ([]string, error) {
	known, err := b.known()
	if err != nil {
		return nil, err
	}

	bundle, err := b.w.Bundle()
	if err != nil {
		return nil, err
	}

	for _, m := range b.inv.Machines {
		named := slices.Contains(names, m.Name)

		if m.TokenSHA256 == "" || b.waits(m.Name) != nil || !all && !named {
			continue
		}

		callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, err := b.installed(callCtx, bundle, m.Address)
		cancel()

		if err == nil { // it runs with the cluster's keys: another checkout installed it, say
			continue
		}

		if slices.Contains(known, m.Name) {
			b.p.ForgetTyped()

			wiped, err := b.p.YesNo(fmt.Sprintf("%s doesn't answer at %s. Was it wiped? (We then install it again, like a new machine)", m.Name, m.Address), b.o.restoreEtcd != "")
			if err != nil {
				return nil, err
			}

			if !wiped {
				continue
			}
		}

		if err := b.returns(m); err != nil {
			return nil, err
		}

		ui.Info("%s is in %s, but isn't installed. We set it up like a new machine, with the settings it has there", m.Name, b.machinePath(m.Name))

		if !named {
			names = append(names, m.Name)
		}
	}

	return names, b.reload()
}

// returns makes a machine in machines/ one that comes back.
func (b *bootstrapper) returns(m render.Machine) error {
	doc, err := b.ownFile(m.Name)
	if err != nil {
		return err
	}

	if b.roles == nil {
		b.roles = map[string]string{}
	}

	b.back[m.Name], b.roles[m.Name] = doc, m.Role
	b.o.sharedISO = b.o.sharedISO || b.hasSharedToken(doc)

	return nil
}

// newMachine is the Machine of a machine that asked for a config, before anything about it is
// settled. One that takes the place of another has what that one had.
func (b *bootstrapper) newMachine(name, role string, m enrol.Machine) (*v1alpha1.Machine, error) {
	doc := v1alpha1.NewMachine(name, v1alpha1.MachineSpec{
		Role: role, UUID: m.UUID, Serial: m.Serial, MAC: m.MAC, TokenSHA256: m.TokenSHA256, Address: m.RemoteAddr,
	})

	previous, err := b.previous(name)
	if previous != nil {
		inherit(doc, previous)
	}

	return doc, err
}

// saveWaiting keeps a machine that waits for a later run.
func (b *bootstrapper) saveWaiting(w *waitingMachine) error {
	files := map[string]any{waitingMachineFile: w.doc}
	if w.tried != nil {
		files[waitingTriedFile] = w.tried
	}

	for name, v := range files {
		data, err := yamldoc.Marshal(v)
		if err != nil {
			return err
		}

		if err := workspace.WritePrivate(b.w.File(workspace.WaitingDir, w.name(), name), data); err != nil {
			return err
		}
	}

	return nil
}

// forget drops a machine from those that wait; nil is none.
func (b *bootstrapper) forget(w *waitingMachine) error {
	if w == nil {
		return nil
	}

	b.waiting = slices.DeleteFunc(b.waiting, func(x *waitingMachine) bool { return x == w })

	return os.RemoveAll(b.w.File(workspace.WaitingDir, w.name()))
}

// turnAway drops a machine that waits, and leaves its name to another: that one still takes
// the place of the machine in previousFile, if there is one.
func (b *bootstrapper) turnAway(w *waitingMachine) error {
	if b.back[w.name()] != nil { // its Machine is in machines/ all along
		delete(b.back, w.name())

		return errors.Join(b.forget(w), b.reload())
	}

	previous, err := b.previous(w.name())
	if err != nil {
		return err
	}

	if err := b.forget(w); err != nil || previous == nil {
		return err
	}

	return b.keepPrevious(previous)
}

// resume finds the machines that an earlier run left waiting, and asks whether to go on
// with the ones whose install disk isn't settled: those aren't in machines/ yet.
func (b *bootstrapper) resume() error {
	files, err := filepath.Glob(b.w.File(workspace.WaitingDir, "*", waitingMachineFile))
	if err != nil {
		return err
	}

	for _, f := range files {
		doc, err := readMachine(f)
		if err != nil {
			return err
		}

		keys, err := secrets.LoadBundle(filepath.Join(filepath.Dir(f), waitingKeysFile))
		if err != nil {
			return err
		}

		w := &waitingMachine{doc: doc, keys: keys}
		b.waiting = append(b.waiting, w)

		if data, err := os.ReadFile(filepath.Join(filepath.Dir(f), waitingTriedFile)); err == nil {
			if err := yaml.Unmarshal(data, &w.tried); err != nil {
				return err
			}
		}

		switch m, ok := b.inv.Machine(w.name()); {
		case !ok:
		case m.UUID != doc.Spec.UUID: // another machine has its name by now: this one is no longer awaited
			if err := b.forget(w); err != nil {
				return err
			}
		case fileExists(b.w.File(workspace.WaitingDir, w.name(), previousFile)): // it came back, and nothing was settled
			if err := b.returns(m); err != nil {
				return err
			}

			// With what its Machine says now.
			if w.doc, err = b.newMachine(w.name(), m.Role, enrol.Machine{
				UUID: m.UUID, Serial: doc.Spec.Serial, MAC: doc.Spec.MAC, TokenSHA256: doc.Spec.TokenSHA256, RemoteAddr: doc.Spec.Address,
			}); err != nil {
				return err
			}
		}
	}

	if err := b.reload(); err != nil {
		return err
	}

	open := b.unsettled()
	if len(open) == 0 {
		return nil
	}

	names := make([]string, len(open))
	for i, w := range open {
		names[i] = w.name()
	}

	ok, err := b.p.YesNo(fmt.Sprintf("Continue with %s from the last run? (Booted, but not installed yet)", strings.Join(names, ", ")), true)
	if err != nil || ok {
		return err
	}

	ui.Hint("Turn them off and on, and Thyra finds them again")

	for _, w := range open {
		if err := b.turnAway(w); err != nil {
			return err
		}
	}

	return nil
}

// readMachine reads a file that holds one Machine.
func readMachine(file string) (*v1alpha1.Machine, error) {
	docs, err := v1alpha1.DecodeFile(file, v1alpha1.KindMachine, func() *v1alpha1.Machine { return &v1alpha1.Machine{} })
	if err != nil {
		return nil, err
	}

	if len(docs) != 1 {
		return nil, fmt.Errorf("%s should have one Machine, not %d", file, len(docs))
	}

	return docs[0], nil
}

// waits is the machine that waits under a name, or nil.
func (b *bootstrapper) waits(name string) *waitingMachine {
	for _, w := range b.waiting {
		if w.name() == name {
			return w
		}
	}

	return nil
}

// unsettled are the machines that wait and aren't in machines/ yet: a Machine is written
// only once everything about it is settled.
func (b *bootstrapper) unsettled() []*waitingMachine {
	var out []*waitingMachine

	for _, w := range b.waiting {
		if _, settled := b.inv.Machine(w.name()); !settled {
			out = append(out, w)
		}
	}

	return out
}

// machines are the machines in machines/, and the ones that wait to get there.
func (b *bootstrapper) machines() []render.Machine {
	out := slices.Clone(b.inv.Machines)
	for _, w := range b.unsettled() {
		out = append(out, render.Machine{Name: w.name(), Role: w.doc.Spec.Role, UUID: w.doc.Spec.UUID})
	}

	return out
}

// missing are the names among names of machines that haven't asked for a config yet.
func (b *bootstrapper) missing(names []string) []string {
	have := b.machines()

	return slices.DeleteFunc(slices.Clone(names), func(n string) bool {
		return slices.ContainsFunc(have, func(m render.Machine) bool { return m.Name == n })
	})
}

// renderer renders configs from the cluster's folder as it stands, with keys for secrets.
func (b *bootstrapper) renderer(keys *secrets.Bundle) (*render.Renderer, render.Cluster, error) {
	vars, err := b.inv.Vars()

	cluster := b.inv.Cluster
	if cluster.Endpoint == "" { // until the first control plane is settled
		cluster.Endpoint = "https://192.0.2.10:6443"
	}

	if b.kubernetes != "" {
		cluster.KubernetesVersion = b.kubernetes
	}

	return &render.Renderer{Dir: b.w.ClusterDir(), TalosVersion: b.inv.Spec.Talos.Version, Vars: vars, Secrets: keys}, cluster, err
}

// waitingConfig is the config a machine waits with, or with network the one it then tries.
func (b *bootstrapper) waitingConfig(doc *v1alpha1.Machine, keys *secrets.Bundle, network bool) ([]byte, error) {
	r, cluster, err := b.renderer(keys)
	if err != nil {
		return nil, err
	}

	m, err := render.Flatten(&b.inv.Spec, doc, render.MachinesFolder)
	if err != nil {
		return nil, err
	}

	res, err := r.Waiting(cluster, m, network)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", m.Name, err)
	}

	return res.Config, nil
}

// checkConfigs renders a config for each machine to come, so a mistake in the documents
// shows before anything is built and booted.
func (b *bootstrapper) checkConfigs() error {
	keys, err := render.ThrowawaySecrets(b.inv.Spec.Talos.Version)
	if err != nil {
		return err
	}

	for _, name := range sortedKeys(b.roles) {
		doc, err := b.newMachine(name, b.roles[name], enrol.Machine{})
		if err == nil {
			err = b.addClasses(doc)
		}

		if err != nil {
			return err
		}

		if _, err := b.waitingConfig(doc, keys, true); err != nil {
			return err
		}
	}

	return nil
}

// offer is a config for the machine that asks with a UUID and this token.
type offer struct {
	tokenSHA256 string
	config      []byte
}

// answer hands each machine that asks for a config the one on offer for it. A machine that
// waits, or installs, asks again when it is switched off and on.
func (b *bootstrapper) answer() error {
	for _, m := range b.pending() {
		o, ok := b.offers[m.UUID]
		if !ok || m.TokenSHA256 != o.tokenSHA256 {
			continue
		}

		// A copy, since it's wiped once the machine has it, and the machine may ask again.
		b.store.Approve(m.UUID, bytes.Clone(o.config), o.tokenSHA256, enrol.ApprovalTTL)

		// It may have come back at another address.
		for _, w := range b.waiting {
			if w.doc.Spec.UUID == m.UUID && m.RemoteAddr != "" && w.doc.Spec.Address != m.RemoteAddr {
				w.doc.Spec.Address = m.RemoteAddr

				if err := b.saveWaiting(w); err != nil {
					return err
				}
			}
		}
	}

	return nil
}

// meet hands each machine the config it waits with, and reads its hardware once it
// answers.
func (b *bootstrapper) meet(ctx context.Context, machines []*waitingMachine) error {
	b.offers = map[string]offer{}

	for _, w := range machines {
		config, err := b.waitingConfig(w.doc, w.keys, false)
		if err != nil {
			return err
		}

		b.offers[w.doc.Spec.UUID] = offer{w.doc.Spec.TokenSHA256, config}
	}

	for _, w := range machines {
		var err error
		if w.hw, err = b.answers(ctx, w); err != nil {
			return err
		}
	}

	return nil
}

// answers waits until a machine that waits answers, and reads its hardware.
func (b *bootstrapper) answers(ctx context.Context, w *waitingMachine) (hw *machineHardware, err error) {
	err = poll(ctx, w.name()+" answers", b.o.timeout, 5*time.Second, func(ctx context.Context) (bool, error) {
		if err := b.answer(); err != nil {
			return false, err
		}

		hw, err = b.look(ctx, w.keys, w.name(), w.doc.Spec.Address)

		return err == nil, err
	})
	if err != nil {
		err = fmt.Errorf("%w. Run %s again to continue with %s, and turn it off and on if that doesn't help", err, ui.Code(b.again()), w.name())
	}

	return hw, err
}

// install gives the machines that wait their real configs, and waits until each of machines
// runs from the disk it installed on.
func (b *bootstrapper) install(ctx context.Context, machines []render.Machine) error {
	bundle, err := b.w.Bundle()
	if err != nil {
		return err
	}

	if err := b.offerReal(bundle); err != nil {
		return err
	}

	if err := b.forgetWaiting(); err != nil {
		return err
	}

	for _, m := range machines {
		if m.Address == "" {
			return fmt.Errorf("there's no address for %s in git", m.Name)
		}

		w := b.waits(m.Name) // nil for one that is installed
		failure := ""

		err := poll(ctx, m.Name+" runs from its install disk", b.o.timeout, 10*time.Second, func(ctx context.Context) (bool, error) {
			if err := b.answer(); err != nil {
				return false, err
			}

			b.handOver(ctx)

			st, err := b.installed(ctx, bundle, m.Address)
			if err != nil {
				if w != nil && !w.given {
					err = w.notGiven
				}

				return false, err
			}

			if w != nil { // it takes the cluster's keys: it has its config, also if the answer to that got lost
				w.given = true
			}

			if st.Phase == runtimeres.UnattendedInstallPhaseFailed && st.Error != failure {
				failure = st.Error
				ui.Warn("%s couldn't install: %s", m.Name, failure)
				ui.Hint("Talos tries again by itself if it hasn't touched the disk yet. If not, turn the machine off and on")
			}

			return st.Phase == runtimeres.UnattendedInstallPhaseInstalled, errors.New(st.Phase.String() + prefixed(": ", st.Error))
		})
		if err != nil {
			return err
		}

		if w != nil {
			if err := b.checkVolumes(ctx, bundle, m, b.offers[m.UUID].config); err != nil {
				return err
			}
		}

		if err := b.forget(w); err != nil {
			return err
		}
	}

	return nil
}

// offerReal puts real configs on offer, in place of the ones that machines wait with. An
// installed machine that asks is left to you.
func (b *bootstrapper) offerReal(bundle *secrets.Bundle) error {
	r, cluster, err := b.renderer(bundle)
	if err != nil {
		return err
	}

	if r.SecretDocs, err = readRegistryAuth(b.w); err != nil {
		return err
	}

	b.offers = map[string]offer{}

	for _, w := range b.waiting {
		m, _ := b.inv.Machine(w.name())

		res, err := r.Machine(cluster, m)
		if err != nil {
			return fmt.Errorf("%s: %w", m.Name, err)
		}

		b.offers[m.UUID] = offer{m.TokenSHA256, res.Config}
	}

	return nil
}

// handOver gives each machine that waits its real config, through the API it waits on. All
// at once: one that is switched off holds up no other.
func (b *bootstrapper) handOver(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	var wg sync.WaitGroup

	for _, w := range b.waiting {
		if w.given {
			continue
		}

		m, _ := b.inv.Machine(w.name())
		config := b.offers[m.UUID].config

		wg.Go(func() {
			if w.notGiven = b.apply(ctx, w.keys, w.doc.Spec.Address, config); w.notGiven == nil {
				w.given = true

				ui.OK("%s has its config and is installing", w.name())
			}
		})
	}

	wg.Wait()
}

// talosAt is a client for the Talos API of the machine at address, with keys.
func talosAt(ctx context.Context, keys *secrets.Bundle, address string) (*talosclient.Client, context.Context, error) {
	cfg, err := rollout.TalosConfig(keys, []string{address}, role.Admin)
	if err != nil {
		return nil, nil, err
	}

	c, err := talosclient.New(ctx, talosclient.WithConfig(cfg), talosclient.WithEndpoints(address))

	return c, talosclient.WithNode(ctx, address), err
}

// reach is a machine in the cluster, once it has shown that it is that machine.
func reach(ctx context.Context, keys *secrets.Bundle, m render.Machine) (rollout.Node, error) {
	machines, err := rollout.AdminMachines(keys)
	if err != nil {
		return nil, err
	}

	node, _, err := rollout.Reach(ctx, machines, m)

	return node, err
}

// talosOf is a client for the Talos API of a machine in the cluster, once it has shown that it
// is that machine.
func talosOf(ctx context.Context, keys *secrets.Bundle, m render.Machine) (*talosclient.Client, context.Context, error) {
	node, err := reach(ctx, keys, m)
	if err != nil {
		return nil, nil, err
	}

	node.Close()

	return talosAt(ctx, keys, m.Address)
}

// readHardware asks a machine for its hardware, and for what DHCP gave it.
func readHardware(ctx context.Context, keys *secrets.Bundle, name, address string) (*machineHardware, error) {
	c, ctx, err := talosAt(ctx, keys, address)
	if err != nil {
		return nil, err
	}
	defer c.Close()

	// Its disks turn up one by one, and Talos says when it has them all: one that came later
	// could match the selector too.
	st, err := safe.StateGetByID[*block.DiscoveredVolumesStatus](ctx, c.State(), block.DiscoveredVolumesStatusID)
	if err != nil && !state.IsNotFoundError(err) {
		return nil, err
	}

	if err != nil || !st.TypedSpec().Ready {
		return nil, errors.New("it's still looking for its disks")
	}

	rep, err := hardware.FromTalos(ctx, c.State())
	if err != nil {
		return nil, err
	}

	if len(rep.Disks) == 0 {
		return nil, errors.New("it doesn't show any disks")
	}

	rep.Watchdogs = readWatchdogs(ctx, c)

	hw := &machineHardware{report: rep, aliases: map[string]string{}}

	if ip, err := netip.ParseAddr(address); err == nil {
		if l, err := readLease(ctx, c.State(), ip); err == nil {
			hw.lease = l
		}
	}

	return hw, nil
}

// readWatchdogs asks a machine for its hardware watchdogs. Talos has loaded their drivers by
// itself, the same ones while the machine waits as when it is installed.
func readWatchdogs(ctx context.Context, c *talosclient.Client) (found []hardware.Watchdog) {
	for i := 0; ; i++ {
		r, err := c.Read(ctx, fmt.Sprintf("/sys/class/watchdog/watchdog%d/identity", i))
		if err != nil {
			return found
		}

		identity, err := io.ReadAll(r)
		r.Close()

		if err != nil { // there is no such file
			return found
		}

		found = append(found, hardware.Watchdog{Device: fmt.Sprintf("/dev/watchdog%d", i), Identity: strings.TrimSpace(string(identity))})
	}
}

// applyConfig gives a machine a config, which it takes on without a reboot.
func applyConfig(ctx context.Context, keys *secrets.Bundle, address string, config []byte) error {
	machines, err := rollout.AdminMachines(keys)
	if err != nil {
		return err
	}

	node, err := machines.Node(ctx, address)
	if err != nil {
		return err
	}
	defer node.Close()

	return node.Apply(ctx, config)
}

// installStatus asks a machine how far its install is. It answers to the keys of its config
// before that is over: while it installs, and until it reboots into the disk.
func installStatus(ctx context.Context, keys *secrets.Bundle, address string) (*runtimeres.UnattendedInstallStatusSpec, error) {
	c, ctx, err := talosAt(ctx, keys, address)
	if err != nil {
		return nil, err
	}
	defer c.Close()

	st, err := safe.StateGetByID[*runtimeres.UnattendedInstallStatus](ctx, c.State(), runtimeres.UnattendedInstallStatusID)
	if err == nil {
		return st.TypedSpec(), nil
	}

	if !state.IsNotFoundError(err) {
		return nil, err
	}

	// An install the old way (machine.install) has no status: go by the disk it runs from.
	spec := &runtimeres.UnattendedInstallStatusSpec{Phase: runtimeres.UnattendedInstallPhaseInstalled}

	_, err = safe.StateGetByID[*block.SystemDisk](ctx, c.State(), block.SystemDiskID)
	if state.IsNotFoundError(err) {
		spec.Phase, err = runtimeres.UnattendedInstallPhaseInstalling, nil
	}

	return spec, err
}
