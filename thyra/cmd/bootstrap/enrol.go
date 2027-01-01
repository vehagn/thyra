package bootstrap

import (
	"context"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/vehagn/thyra/thyra/enrol"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// enrol waits until each machine that isn't there yet asks for a config, and makes it one
// that waits.
func (b *bootstrapper) enrol(ctx context.Context, names []string, isos map[string]string) error {
	missing := b.missing(names)
	if len(missing) == 0 {
		ui.OK("No new machines to wait for")

		return nil
	}

	ui.Section("Boot %d %s", len(missing), ui.Plural(len(missing), "machine", "machines"))

	b.sayBoot(missing, isos)

	e, err := b.newEnrolment(missing)
	if err != nil {
		return err
	}

	if err := e.wait(ctx); err != nil {
		return err
	}

	for _, n := range missing {
		if err := b.leaves(ctx, n); err != nil {
			return err
		}

		if err := b.hold(n, b.roles[n], e.found[n]); err != nil {
			return err
		}
	}

	return nil
}

// enrolment tells the machines apart that ask for a config, by the tokens on their boot media.
type enrolment struct {
	b *bootstrapper
	// names are the machines that we wait for, and found those that have asked.
	names []string
	found map[string]enrol.Machine
	// byToken are the names by the hash of the machine's own token. shared is the hash of the one that
	// machines share, if they do.
	byToken map[string]string
	shared  string
	// known are the UUIDs of the machines that we have already, and back the names of those that come back.
	known map[string]bool
	back  map[string]string
	// someNew says that not all of them come back, so the shared token may bring one without a name yet.
	someNew bool
	// ignored are the UUIDs of the machines that we've said not to wait for.
	ignored map[string]bool
}

func (b *bootstrapper) newEnrolment(names []string) (*enrolment, error) {
	e := &enrolment{
		b: b, names: names, found: map[string]enrol.Machine{},
		byToken: map[string]string{}, known: map[string]bool{}, back: map[string]string{}, ignored: map[string]bool{},
		someNew: slices.ContainsFunc(names, func(n string) bool { return b.back[n] == nil }),
	}

	// A machine goes by its own token where they share an ISO, too: thyra node flash
	// --in-place may have given it one of its own since.
	for _, n := range names {
		t, err := b.w.NodeToken(n)
		if err != nil {
			return nil, err
		}

		e.byToken[workspace.SHA256(t)] = n
	}

	if b.o.SharedISO {
		t, err := b.w.NodeToken(workspace.SharedToken)
		if err != nil {
			return nil, err
		}

		e.shared = workspace.SHA256(t)
	}

	for _, m := range b.machines() {
		e.known[m.UUID] = true
	}

	for n, m := range b.back {
		e.back[m.Spec.UUID] = n
	}

	return e, nil
}

// nameOf is the name that a machine boots for, if it's one of those we wait for. One that has the shared
// token and isn't known yet has none before it's found.
func (e *enrolment) nameOf(uuid, tokenSHA256 string) string {
	switch {
	case e.known[uuid]:
		return ""
	case e.isShared(tokenSHA256):
		return e.back[uuid]
	default:
		return e.byToken[tokenSHA256]
	}
}

func (e *enrolment) isShared(tokenSHA256 string) bool {
	return e.shared != "" && tokenSHA256 == e.shared
}

// expects reports whether we wait for a machine, also if it gets its name later on. The server asks this while
// wait runs, so it only reads what newEnrolment has settled.
func (e *enrolment) expects(uuid, tokenSHA256 string) bool {
	return e.nameOf(uuid, tokenSHA256) != "" || e.someNew && e.isShared(tokenSHA256) && !e.known[uuid]
}

// missing are the machines that haven't asked yet.
func (e *enrolment) missing() []string {
	return slices.DeleteFunc(slices.Clone(e.names), func(n string) bool { return e.found[n].UUID != "" })
}

func (e *enrolment) find(name string, m enrol.Machine) {
	e.found[name] = m
	ui.OK("Found %s at %s %s", ui.Style(ui.Bold, name), m.RemoteAddr, ui.Style(ui.Dim, "(UUID "+m.UUID+")"))
}

// look goes through the machines that have asked. Those with the shared token get their names once all of
// them have, in the order of their addresses.
func (e *enrolment) look() {
	var unnamed []enrol.Machine

	for _, m := range e.b.pending() {
		if e.known[m.UUID] {
			continue
		}

		switch n := e.nameOf(m.UUID, m.TokenSHA256); {
		case n != "":
			if e.found[n].UUID == "" {
				e.find(n, m)
			}
		case e.isShared(m.TokenSHA256):
			unnamed = append(unnamed, m)
		case !e.ignored[m.UUID]:
			e.ignored[m.UUID] = true
			ui.Warn("Ignored a machine at %s (UUID %s), since its boot medium isn't for any of these", m.RemoteAddr, m.UUID)
		}
	}

	if missing := e.missing(); len(unnamed) >= len(missing) {
		sortByAddress(unnamed)

		for i, n := range missing {
			e.find(n, unnamed[i])
		}
	}
}

// Without a word from any machine for this long, we say what may be wrong.
const silentFor = 2 * time.Minute

// wait waits until all of them have asked. Meanwhile, it asks you about those that Talos is installed on.
func (e *enrolment) wait(ctx context.Context) error {
	b := e.b

	b.store.Expect(e.expects)
	defer b.store.Expect(nil)

	words := func() string {
		return "Waiting for " + strings.Join(e.missing(), ", ") + " to boot " + ui.Style(ui.Dim, "(up to "+ui.Duration(b.o.Timeout)+")")
	}

	waiting := ui.Begin("%s", words())
	defer func() { waiting.End() }()

	start, explained := time.Now(), false

	for {
		e.look()

		missing := e.missing()
		if len(missing) == 0 {
			return nil
		}

		for _, a := range b.store.Asking() {
			waiting.End()

			if err := b.mayWipe(ctx, e.nameOf(a.UUID, a.TokenSHA256), a); err != nil {
				return err
			}

			waiting, start, explained = ui.Begin("%s", words()), time.Now(), true
		}

		waiting.Update("%s", words())

		switch silent := time.Since(start); {
		case silent > b.o.Timeout:
			return fmt.Errorf("gave up after %s with no sign of %s. Run %s again to keep waiting", ui.Duration(b.o.Timeout), strings.Join(missing, ", "), b.again())
		case silent > silentFor && !explained && len(b.stopped) < len(missing):
			explained = true

			b.explainSilence(missing)
		}

		if err := rollout.Sleep(ctx, 5*time.Second); err != nil {
			return err
		}
	}
}

// explainSilence says why a machine that is on may not have asked, as far as Thyra can't know:
// it can't be reached, or an ISO from an older Thyra keeps it from saying that it stopped.
func (b *bootstrapper) explainSilence(names []string) {
	ui.Warn("Nothing from %s yet. If it's turned on, take a look at its screen. If that says", strings.Join(names, ", "))
	ui.Hint("\"already installed to disk\", there's an old install on one of its disks. Restart it, and pick Reset")
	ui.Hint("system disk in the boot menu (it waits 10 seconds), which wipes the disk with the old install. If it")
	ui.Hint("stops again, another disk has one as well")
	ui.Hint("\"failed to download config\", it can't reach %s. Check its cable, and the firewall on this machine", b.w.Context.Spec.Thyra.URL)
}

// stoppedFor is how long a machine that stopped may take to ask us what to do.
const stoppedFor = 10 * time.Second

// sayStopped says once of each machine that it stopped, why, and how to get it going.
func (b *bootstrapper) sayStopped(stopped map[string]time.Time) {
	for _, addr := range slices.Sorted(maps.Keys(stopped)) {
		if stopped[addr].Equal(b.stopped[addr]) {
			continue
		}

		// One with a newer ISO asks us what to do at about the same time.
		if b.store.Now().Sub(stopped[addr]) < stoppedFor || b.store.AsksBoot(addr) {
			delete(stopped, addr)

			continue
		}

		if name := b.installedAt(addr); name != "" {
			ui.Warn("%s started from its boot medium instead of the disk it's installed on, and stopped there", name)
			ui.Hint("Take the medium out, or put the disk first in the firmware's boot order, before you restart it. With a")
			ui.Hint("new ISO, it starts the disk by itself. You can write one with %s", ui.Code("thyra node flash "+name+" --in-place"))

			continue
		}

		ui.Warn("The machine at %s stopped, since there's an old install on one of its disks", addr)
		ui.Hint("Restart it, and pick Reset system disk in the boot menu (it waits 10 seconds), which wipes the disk")
		ui.Hint("with the old install. If it stops again, another disk has one as well")

		comesBack := slices.ContainsFunc(slices.Sorted(maps.Keys(b.back)), func(n string) bool { return b.back[n].Spec.Address == addr })
		if len(b.inv.Machines) > 0 && !comesBack { // one of those may have another address on its boot medium
			ui.Hint("If it's one of the cluster's machines, take the medium out instead, and restart it")
		}
	}

	b.stopped = stopped
}

// installedAt is the machine that runs at addr, or installs there, as far as git knows.
func (b *bootstrapper) installedAt(addr string) string {
	for _, w := range b.waiting {
		if w.doc.Spec.Address == addr && w.given {
			return w.name()
		}
	}

	for _, m := range b.machines() {
		if m.Address == addr {
			return m.Name
		}
	}

	return ""
}

// pending are the machines that have asked for a config and have none. It says which others
// stopped before they asked.
func (b *bootstrapper) pending() []enrol.Machine {
	b.sayStopped(b.store.Stopped())

	return slices.DeleteFunc(b.store.List(), func(m enrol.Machine) bool { return m.State != enrol.StatePending })
}

func sortByAddress(ms []enrol.Machine) {
	slices.SortFunc(ms, func(a, b enrol.Machine) int {
		ia, ib := net.ParseIP(a.RemoteAddr), net.ParseIP(b.RemoteAddr)
		if ia == nil || ib == nil {
			return strings.Compare(a.RemoteAddr, b.RemoteAddr)
		}

		return slices.Compare(ia.To16(), ib.To16())
	})
}
