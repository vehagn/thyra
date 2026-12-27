package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/workspace"
)

// sharedToken names the token of a --shared-iso.
const sharedToken = "shared"

// isos builds the boot ISOs that are not there yet: one per machine that is not in
// machines/ yet, or one shared. An ISO that exists is used as it is: delete it to have it
// built again (after a change to the schematic, say).
func (b *bootstrapper) isos(ctx context.Context, names []string) (map[string]string, error) {
	missing := b.missing(names)

	isos := map[string]string{}
	if len(missing) == 0 {
		return isos, nil
	}

	section("Boot media")

	if b.o.sharedISO {
		missing = []string{sharedToken}
	}

	for _, n := range missing {
		path, err := b.iso(ctx, n)
		if err != nil {
			return nil, err
		}

		isos[n] = path
	}

	return isos, nil
}

// iso is the boot ISO of a machine, which is built unless it's there already.
func (b *bootstrapper) iso(ctx context.Context, name string) (string, error) {
	path := isoPath(b.w, name, b.inv.Spec.Talos.Version)

	current, err := isoCurrent(ctx, b.w, &b.inv.Spec, b.w.ClusterDir(), name, path)
	if err != nil {
		return "", err
	}

	if current {
		okf("Using the existing %s %s", path, ui.style(styleDim, "(delete it to build it again)"))

		return path, nil
	}

	if _, err := os.Stat(path); err == nil {
		infof("%s was built with other settings, so we build it again. Make sure to write the new one to the boot medium", filepath.Base(path))
	}

	return b.buildISO(ctx, b.w, &b.inv.Spec, b.w.ClusterDir(), name, path)
}

// startThyra has the machines' requests answered from here on, until stopThyra.
func (b *bootstrapper) startThyra() error {
	log, err := b.openLog()
	if err != nil {
		return err
	}

	stop, err := b.serve(&Server{store: b.store, log: slog.New(slog.NewJSONHandler(log, nil))})
	if err != nil {
		log.Close()

		if errors.Is(err, syscall.EADDRINUSE) {
			return fmt.Errorf("%w. Is another thyra bootstrap or thyra node add running?", err)
		}

		return err
	}

	b.stopThyra = func() {
		stop()
		log.Close()
	}

	okf("Thyra is running at %s until %s is done", ui.style(styleBold, b.w.Context.Spec.Thyra.URL), b.cmd)
	hintf("Its log is in %s", log.Name())

	return nil
}

// listenAddress is where Thyra listens: at the port of its URL, unless the workspace says
// otherwise.
func listenAddress(w *workspace.Workspace) string {
	if l := w.Context.Spec.Thyra.Listen; l != "" {
		return l
	}

	u, err := url.Parse(w.Context.Spec.Thyra.URL)
	if err != nil {
		return ":8443"
	}

	return ":" + cmp.Or(u.Port(), "8443")
}

// openLog opens the log of what a run does in the background.
func (b *bootstrapper) openLog() (*os.File, error) {
	file := b.w.File(workspace.StateDir, "thyra.log")
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return nil, err
	}

	return os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
}

// sayBoot says how the machines get to start from their boot media.
func (b *bootstrapper) sayBoot(names []string, isos map[string]string) {
	flash := make([]string, 0, len(isos))
	for _, iso := range sortedKeys(isos) {
		flash = append(flash, "thyra node flash "+iso)
	}

	if b.o.reboot && len(b.leaving) > 0 { // it's still installed
		infof("Restart %s, and start it from its boot medium. We ask before we wipe anything", strings.Join(names, ", "))
		hintf("If its screen says \"already installed to disk\" and nothing happens here, its ISO is an older one. Restart it,")
		hintf("and pick Reset system disk in the boot menu (it waits 10 seconds), which wipes its disk right away")

		return
	}

	// The machine that node replace has just wiped, or those that come back.
	if b.o.reboot || !slices.ContainsFunc(names, func(n string) bool { return b.back[n] == nil }) {
		infof("Boot %s from the same boot medium as before. No disk is touched before you say yes", strings.Join(names, ", "))
		hintf("If %s doesn't start from it, the firmware may still be trying the wiped disk. Pick the medium", plural(len(names), "the machine", "a machine"))
		hintf("in its boot menu instead. To write a new one, use %s", code(strings.Join(flash, ", ")))

		return
	}

	steps := []string{
		"In another terminal, write " + plural(len(flash), "the ISO to a", "each ISO to its") + " boot medium (e.g. a USB stick,",
		"an SD card, or an eMMC in an adapter) by running",
	}

	for _, f := range flash {
		steps = append(steps, "  `"+f+"`")
	}

	steps = append(steps, "Next, boot "+plural(len(names), "the", "each")+" machine from it. Put the disk you want to install on first",
		"in the firmware's boot order. As long as that disk is empty, the machine",
		"starts from the boot medium. No disk is touched before you say yes.")
	box("Your turn", steps...)
}

// enrol waits until each machine that isn't there yet asks for a config, and makes it one
// that waits.
func (b *bootstrapper) enrol(ctx context.Context, names []string, isos map[string]string) error {
	missing := b.missing(names)
	if len(missing) == 0 {
		okf("No new machines to wait for")

		return nil
	}

	section("Boot %d %s", len(missing), plural(len(missing), "machine", "machines"))

	b.sayBoot(missing, isos)

	limit := ui.style(styleDim, "(up to "+shortly(b.o.timeout)+")")

	waiting := begin("Waiting for %s to boot %s", strings.Join(missing, ", "), limit)
	defer func() { waiting.end() }()

	// A machine goes by its own token where they share an ISO, too: thyra node flash
	// --in-place may have given it one of its own since.
	hashes := map[string]string{} // token hash → machine name
	for _, n := range missing {
		t, err := b.w.NodeToken(n)
		if err != nil {
			return err
		}

		hashes[workspace.SHA256(t)] = n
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
	for _, m := range b.machines() {
		known[m.UUID] = true
	}

	back := map[string]string{} // UUID → machine name
	for n, m := range b.back {
		back[m.Spec.UUID] = n
	}

	// nameOf is the name that a machine boots for, if it's one of those we wait for. One that has the shared
	// token and isn't known yet has none before it's found.
	nameOf := func(uuid, tokenSHA256 string) string {
		if known[uuid] {
			return ""
		}

		if shared != "" && tokenSHA256 == shared {
			return back[uuid]
		}

		return hashes[tokenSHA256]
	}

	// A new machine with the shared token gets its name later on.
	someNew := shared != "" && slices.ContainsFunc(missing, func(n string) bool { return b.back[n] == nil })

	b.store.Expect(func(uuid, tokenSHA256 string) bool {
		return nameOf(uuid, tokenSHA256) != "" || someNew && tokenSHA256 == shared && !known[uuid]
	})
	defer b.store.Expect(nil)

	found := map[string]Machine{} // name → machine
	seen := map[string]bool{}
	start, explained := time.Now(), false

	for len(found) < len(missing) {
		var sharedSeen []Machine

		for _, m := range b.pending() {
			if known[m.UUID] {
				continue
			}

			switch n := nameOf(m.UUID, m.TokenSHA256); {
			case n == "" && shared != "" && m.TokenSHA256 == shared:
				sharedSeen = append(sharedSeen, m)
			case n != "":
				if found[n].UUID == "" {
					found[n] = m
					sayFound(n, m)
				}
			case !seen[m.UUID]:
				seen[m.UUID] = true
				warnf("Ignored a machine at %s (UUID %s), since its boot medium isn't for any of these", m.RemoteAddr, m.UUID)
			}
		}

		unnamed := slices.DeleteFunc(slices.Clone(missing), func(n string) bool { return found[n].UUID != "" })
		if len(sharedSeen) >= len(unnamed) {
			sortByAddress(sharedSeen)

			for i, n := range unnamed {
				found[n] = sharedSeen[i]
				sayFound(n, sharedSeen[i])
			}
		}

		if len(found) == len(missing) {
			break
		}

		for _, a := range b.store.Asking() {
			waiting.end()

			if err := b.mayWipe(ctx, nameOf(a.uuid, a.tokenSHA256), a); err != nil {
				return err
			}

			waiting, start, explained = begin("Waiting for %s to boot %s", strings.Join(unnamed, ", "), limit), time.Now(), true
		}

		waiting.update("Waiting for %s to boot %s", strings.Join(unnamed, ", "), limit)

		if silent := time.Since(start); silent > b.o.timeout {
			return fmt.Errorf("gave up after %s with no sign of %s. Run %s again to keep waiting", shortly(b.o.timeout), strings.Join(unnamed, ", "), b.again())
		} else if silent > 2*time.Minute && !explained && len(b.stopped) < len(unnamed) {
			explained = true

			b.explainSilence(unnamed)
		}

		if err := rollout.Sleep(ctx, 5*time.Second); err != nil {
			return err
		}
	}

	for _, n := range missing {
		if err := b.leaves(ctx, n); err != nil {
			return err
		}

		if err := b.hold(n, b.roles[n], found[n]); err != nil {
			return err
		}
	}

	return nil
}

// explainSilence says why a machine that is on may not have asked, as far as Thyra can't know:
// it can't be reached, or an ISO from an older Thyra keeps it from saying that it stopped.
func (b *bootstrapper) explainSilence(names []string) {
	warnf("Nothing from %s yet. If it's turned on, take a look at its screen. If that says", strings.Join(names, ", "))
	hintf("\"already installed to disk\", there's an old install on one of its disks. Restart it, and pick Reset")
	hintf("system disk in the boot menu (it waits 10 seconds), which wipes the disk with the old install. If it")
	hintf("stops again, another disk has one as well")
	hintf("\"failed to download config\", it can't reach %s. Check its cable, and the firewall on this machine", b.w.Context.Spec.Thyra.URL)
}

// stoppedFor is how long a machine that stopped may take to ask us what to do.
const stoppedFor = 10 * time.Second

// sayStopped says once of each machine that it stopped, why, and how to get it going.
func (b *bootstrapper) sayStopped(stopped map[string]time.Time) {
	for _, addr := range sortedKeys(stopped) {
		if stopped[addr].Equal(b.stopped[addr]) {
			continue
		}

		// One with a newer ISO asks us what to do at about the same time.
		if b.store.now().Sub(stopped[addr]) < stoppedFor || b.store.AsksBoot(addr) {
			delete(stopped, addr)

			continue
		}

		if name := b.installedAt(addr); name != "" {
			warnf("%s started from its boot medium instead of the disk it's installed on, and stopped there", name)
			hintf("Take the medium out, or put the disk first in the firmware's boot order, before you restart it. With a")
			hintf("new ISO, it starts the disk by itself. You can write one with %s", code("thyra node flash "+name+" --in-place"))

			continue
		}

		warnf("The machine at %s stopped, since there's an old install on one of its disks", addr)
		hintf("Restart it, and pick Reset system disk in the boot menu (it waits 10 seconds), which wipes the disk")
		hintf("with the old install. If it stops again, another disk has one as well")

		comesBack := slices.ContainsFunc(sortedKeys(b.back), func(n string) bool { return b.back[n].Spec.Address == addr })
		if len(b.inv.Machines) > 0 && !comesBack { // one of those may have another address on its boot medium
			hintf("If it's one of the cluster's machines, take the medium out instead, and restart it")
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

func sayFound(name string, m Machine) {
	okf("Found %s at %s %s", ui.style(styleBold, name), m.RemoteAddr, ui.style(styleDim, "(UUID "+m.UUID+")"))
}

// shortly is a duration without its zeros: 1h, not 1h0m0s.
func shortly(d time.Duration) string {
	s := d.String()
	for _, z := range []string{"m0s", "h0m"} {
		if strings.HasSuffix(s, z) {
			s = s[:len(s)-2]
		}
	}

	return s
}

// pending are the machines that have asked for a config and have none. It says which others
// stopped before they asked.
func (b *bootstrapper) pending() []Machine {
	b.sayStopped(b.store.Stopped())

	return slices.DeleteFunc(b.store.List(), func(m Machine) bool { return m.State != StatePending })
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

var endpointLine = regexp.MustCompile(`(?m)^(\s*endpoint:)\s*.*$`)

// setEndpoint sets spec.endpoint in cluster.yaml, keeping the comments.
func setEndpoint(file, endpoint string) error {
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}

	if !endpointLine.Match(data) {
		return fmt.Errorf("%s has no endpoint line for us to fill in. Set spec.endpoint to %s", file, endpoint)
	}

	data = endpointLine.ReplaceAll(data, []byte("${1} "+endpoint))

	return os.WriteFile(file, data, 0o644)
}
