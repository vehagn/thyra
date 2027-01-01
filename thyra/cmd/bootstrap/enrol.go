package bootstrap

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/vehagn/thyra/thyra/cmd/images"
	"github.com/vehagn/thyra/thyra/cmd/registry"
	"github.com/vehagn/thyra/thyra/enrol"
	"github.com/vehagn/thyra/thyra/internal/host"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// isos builds the boot ISOs that are not there yet, by their names: one per machine that is not in
// machines/ yet, or one that those of the same architecture share. An ISO that exists is used as it is: delete it to have it
// built again (after a change to the schematic, say).
func (b *bootstrapper) isos(ctx context.Context, names []string) (map[string]string, error) {
	missing := b.missing(names)

	isos := map[string]string{}
	if len(missing) == 0 {
		return isos, nil
	}

	ui.Section("Boot media")

	for _, n := range missing {
		arch := b.archFor(n)
		if b.o.SharedISO {
			n = workspace.SharedToken
		}

		iso := images.ISOName(n, arch)
		if isos[iso] != "" {
			continue
		}

		path, err := b.iso(ctx, n, arch)
		if err != nil {
			return nil, err
		}

		isos[iso] = path
	}

	return isos, nil
}

// iso is the boot ISO of a machine with an architecture, which is built unless it's there already. It has
// the extensions of the machine's classes too.
func (b *bootstrapper) iso(ctx context.Context, name, arch string) (string, error) {
	classes, err := b.isoClasses(name, arch)
	if err != nil {
		return "", err
	}

	spec := images.ISOSpec(b.inv, name, arch, classes)
	path := images.ISOPath(b.w, images.ISOName(name, arch), spec.OS.Version)

	current, err := images.ISOCurrent(ctx, b.w, spec, b.w.ClusterDir(), name, path)
	if err != nil {
		return "", err
	}

	if current {
		ui.OK("Using the existing %s %s", path, ui.Style(ui.Dim, "(delete it to build it again)"))

		return path, nil
	}

	if _, err := os.Stat(path); err == nil {
		ui.Info("%s was built with other settings, so we build it again. Make sure to write the new one to the boot medium", filepath.Base(path))
	}

	return b.buildISO(ctx, b.w, spec, b.w.ClusterDir(), name, path)
}

// isoClasses are the classes of the machines that an ISO is for: all of them if they share it, also those
// that started from it before, so that the next machine doesn't need another one.
func (b *bootstrapper) isoClasses(name, arch string) ([]string, error) {
	names := []string{name}

	var out []string

	if name == workspace.SharedToken {
		shared, err := images.SharedClasses(b.w, b.inv, arch)
		if err != nil {
			return nil, err
		}

		names, out = slices.Sorted(maps.Keys(b.roles)), shared
	}

	for _, n := range names {
		doc, err := b.newMachine(n, b.roles[n], enrol.Machine{})
		if err == nil {
			err = b.addClasses(doc)
		}

		if err != nil {
			return nil, err
		}

		out = append(out, doc.Spec.Classes...)
	}

	return out, nil
}

// startThyra has the machines' requests answered from here on, until stopThyra.
func (b *bootstrapper) startThyra() error {
	log, err := b.openLog()
	if err != nil {
		return err
	}

	stop, err := b.serve(&enrol.Server{Store: b.store, Log: slog.New(slog.NewJSONHandler(log, nil))})
	if err != nil {
		log.Close()

		return portInUse(err)
	}

	b.stopThyra = func() {
		stop()
		log.Close()
	}

	ui.OK("Thyra is running at %s until %s is done", ui.Style(ui.Bold, b.w.Context.Spec.Thyra.URL), b.cmd)
	ui.Hint("Its log is in %s", log.Name())

	return nil
}

// canInstall checks what new machines need from this computer, while nothing has been written or
// wiped yet: that they can reach Thyra, and the registry with the installer. A machine that is wiped
// without them has nowhere to go.
func (b *bootstrapper) canInstall(ctx context.Context) error {
	if err := images.CheckArch(ctx, &b.inv.Spec.WithArch(b.o.Arch).OS); err != nil {
		return err
	}

	if err := b.reached(ctx); err != nil {
		if ctx.Err() != nil || !b.p.Interactive() {
			return err
		}

		// Some networks only let others in at that address.
		ui.Warn("%s", ui.Capitalise(err.Error()))
		b.p.ForgetTyped()

		ok, askErr := b.p.YesNo("Continue anyway? (Only if you know that the machines can reach it)", false)
		if askErr != nil || !ok {
			return errors.Join(askErr, errors.New("stopped before anything was installed or wiped"))
		}
	}

	if err := b.registryCache(ctx); err != nil || b.o.UnreachableInstaller {
		return err
	}

	return images.CheckRegistry(ctx, b.w, b.inv)
}

// reachThyra runs Thyra for a moment, and asks it something at the address that the machines have.
func (b *bootstrapper) reachThyra(ctx context.Context) error {
	base := cmp.Or(b.inv.Spec.Enrolment.URL, b.w.Context.Spec.Thyra.URL)

	u, err := url.Parse(base)
	if err != nil {
		return err
	}

	pool, err := x509.SystemCertPool()
	if err != nil {
		pool = x509.NewCertPool()
	}

	ca, err := os.ReadFile(b.w.File(workspace.CADir, keys.CACert))
	if err != nil {
		return err
	}

	pool.AppendCertsFromPEM(ca)

	stop, err := b.serve(&enrol.Server{Store: enrol.NewStore(1), Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		return portInUse(err)
	}
	defer stop()

	c := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}, DisableKeepAlives: true,
	}}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base, nil)
	if err != nil {
		return err
	}

	resp, err := c.Do(req)
	if err == nil {
		return resp.Body.Close()
	}

	fix := "Make sure that the address leads to this computer"
	if moved := registry.Moved(b.w, u.Hostname()); moved != "" {
		fix = moved
	} else if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		fix = "You can make another certificate with thyra ca " + u.Hostname()
	}

	return fmt.Errorf("the machines can't reach Thyra at %s (%s). %s", base, host.DialError(err), fix)
}

// portInUse says what may have Thyra's port, if that's why it doesn't start.
func portInUse(err error) error {
	if errors.Is(err, syscall.EADDRINUSE) {
		return fmt.Errorf("%w. Is another thyra bootstrap or thyra node add running?", err)
	}

	return err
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
	for _, iso := range slices.Sorted(maps.Keys(isos)) {
		flash = append(flash, "thyra node flash "+iso)
	}

	if b.o.Reboot && len(b.leaving) > 0 { // it's still installed
		ui.Info("Restart %s, and start it from its boot medium. We ask before we wipe anything", strings.Join(names, ", "))
		ui.Hint("If its screen says \"already installed to disk\" and nothing happens here, its ISO is an older one. Restart it,")
		ui.Hint("and pick Reset system disk in the boot menu (it waits 10 seconds), which wipes its disk right away")

		return
	}

	// The machine that node replace has just wiped, or those that come back.
	if b.o.Reboot || !slices.ContainsFunc(names, func(n string) bool { return b.back[n] == nil }) {
		ui.Info("Boot %s from the same boot medium as before. No disk is touched before you say yes", strings.Join(names, ", "))
		ui.Hint("If %s doesn't start from it, the firmware may still be trying the wiped disk. Pick the medium", ui.Plural(len(names), "the machine", "a machine"))
		ui.Hint("in its boot menu instead. To write a new one, use %s", ui.Code(strings.Join(flash, ", ")))

		return
	}

	steps := []string{
		"In another terminal, write " + ui.Plural(len(flash), "the ISO to a", "each ISO to its") + " boot medium (e.g. a USB stick,",
		"an SD card, or an eMMC in an adapter) by running",
	}

	for _, f := range flash {
		steps = append(steps, "  `"+f+"`")
	}

	steps = append(steps, "Next, boot "+ui.Plural(len(names), "the", "each")+" machine from it. Put the disk you want to install on first",
		"in the firmware's boot order. As long as that disk is empty, the machine",
		"starts from the boot medium. No disk is touched before you say yes.")
	ui.Box("Your turn", steps...)
}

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

	limit := ui.Style(ui.Dim, "(up to "+ui.Duration(b.o.Timeout)+")")

	waiting := ui.Begin("Waiting for %s to boot %s", strings.Join(missing, ", "), limit)
	defer func() { waiting.End() }()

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
	if b.o.SharedISO {
		t, err := b.w.NodeToken(workspace.SharedToken)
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

	found := map[string]enrol.Machine{} // name → machine
	seen := map[string]bool{}
	start, explained := time.Now(), false

	for len(found) < len(missing) {
		var sharedSeen []enrol.Machine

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
				ui.Warn("Ignored a machine at %s (UUID %s), since its boot medium isn't for any of these", m.RemoteAddr, m.UUID)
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
			waiting.End()

			if err := b.mayWipe(ctx, nameOf(a.UUID, a.TokenSHA256), a); err != nil {
				return err
			}

			waiting, start, explained = ui.Begin("Waiting for %s to boot %s", strings.Join(unnamed, ", "), limit), time.Now(), true
		}

		waiting.Update("Waiting for %s to boot %s", strings.Join(unnamed, ", "), limit)

		if silent := time.Since(start); silent > b.o.Timeout {
			return fmt.Errorf("gave up after %s with no sign of %s. Run %s again to keep waiting", ui.Duration(b.o.Timeout), strings.Join(unnamed, ", "), b.again())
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

func sayFound(name string, m enrol.Machine) {
	ui.OK("Found %s at %s %s", ui.Style(ui.Bold, name), m.RemoteAddr, ui.Style(ui.Dim, "(UUID "+m.UUID+")"))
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
