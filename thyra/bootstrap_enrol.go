package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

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
		path := isoPath(b.w, n, b.inv.Spec.Talos.Version)
		isos[n] = path

		current, err := isoCurrent(ctx, b.w, &b.inv.Spec, b.w.ClusterDir(), n, path)
		if err != nil {
			return nil, err
		}

		if current {
			okf("Using the existing %s %s", path, ui.style(styleDim, "(delete it to build it again)"))

			continue
		}

		if _, err := os.Stat(path); err == nil {
			infof("%s was built with other settings, so we build it again. Make sure to write the new one to the boot medium", filepath.Base(path))
		}

		if _, err := buildISO(ctx, b.w, &b.inv.Spec, b.w.ClusterDir(), n, path); err != nil {
			return nil, err
		}
	}

	return isos, nil
}

// startThyra runs Thyra in this process, unless one answers at the Context's URL already
// (thyra serve in another terminal). It only takes the machines' requests: this run answers
// them, and what git has for other machines is left to thyra sync.
func (b *bootstrapper) startThyra(ctx context.Context) error {
	if _, err := b.client.do(http.MethodGet, "/v1/machines", nil); err == nil {
		okf("Using the Thyra that's already running at %s", b.client.base)

		return nil
	}

	log, err := b.openLog()
	if err != nil {
		return err
	}

	srvCtx, cancel := context.WithCancel(ctx)
	errc := make(chan error, 1)

	go func() { errc <- serveContext(srvCtx, []string{"--repo="}, log) }()

	stop := func() {
		cancel()
		<-errc
		log.Close()
	}

	deadline := time.Now().Add(2 * time.Minute)

	for {
		if _, err := b.client.do(http.MethodGet, "/v1/machines", nil); err == nil {
			break
		}

		select {
		case err := <-errc:
			log.Close()
			cancel()

			return fmt.Errorf("Thyra stopped: %w. Its log is in %s", err, log.Name())
		case <-time.After(time.Second):
		}

		if time.Now().After(deadline) {
			stop()

			return fmt.Errorf("Thyra didn't answer at %s. Its log is in %s", b.client.base, log.Name())
		}
	}

	b.stopThyra = stop

	okf("Thyra is running at %s until %s is done", ui.style(styleBold, b.w.Context.Spec.Thyra.URL), b.cmd)
	hintf("Its log is in %s", log.Name())

	return nil
}

// openLog opens the log of what a run does in the background.
func (b *bootstrapper) openLog() (*os.File, error) {
	file := b.w.File(workspace.StateDir, "thyra.log")
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return nil, err
	}

	return os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
}

// localClient talks to Thyra on this machine: at 127.0.0.1 and the URL's port, checking
// the certificate against the URL's host, so it works before the network machines reach
// it at exists (a lab bridge).
func localClient(w *workspace.Workspace) *client {
	u, _ := url.Parse(w.Context.Spec.Thyra.URL)
	port := orDefault(u.Port(), "8443")

	if l := w.Context.Spec.Thyra.Listen; l != "" {
		if _, p, err := net.SplitHostPort(l); err == nil && p != "" {
			port = p
		}
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	tlsConfig := &tls.Config{ServerName: u.Hostname(), MinVersion: tls.VersionTLS12}

	if ca := os.Getenv("THYRA_CA_CERT"); ca != "" {
		if pem, err := os.ReadFile(ca); err == nil {
			pool, _ := x509.SystemCertPool()
			if pool == nil {
				pool = x509.NewCertPool()
			}

			pool.AppendCertsFromPEM(pem)
			tlsConfig.RootCAs = pool
		}
	}

	transport.TLSClientConfig = tlsConfig
	token, _ := w.ReadSecret(workspace.AdminToken)

	return &client{base: "https://" + net.JoinHostPort("127.0.0.1", port), token: token,
		http: &http.Client{Timeout: 30 * time.Second, Transport: transport}}
}

// sayBoot says how the machines get to start from their boot media.
func (b *bootstrapper) sayBoot(names []string, isos map[string]string) {
	flash := make([]string, 0, len(isos))
	for _, iso := range sortedKeys(isos) {
		flash = append(flash, "thyra node flash "+iso)
	}

	// The machine that node replace has just wiped, or those that come back.
	if b.o.reboot || !slices.ContainsFunc(names, func(n string) bool { return b.back[n] == nil }) {
		infof("Boot %s from the same boot medium as before. No disk is touched until you've picked one", strings.Join(names, ", "))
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
		"starts from the boot medium. No disk is touched until you've picked one.")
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
	defer waiting.end()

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

	found := map[string]Machine{} // name → machine
	seen := map[string]bool{}
	start, explained := time.Now(), false

	for len(found) < len(missing) {
		pending, err := b.pending()
		if err != nil {
			return err
		}

		var sharedSeen []Machine

		for _, m := range pending {
			if known[m.UUID] {
				continue
			}

			n := hashes[m.TokenSHA256]
			if shared != "" && m.TokenSHA256 == shared {
				n = back[m.UUID]
			}

			switch {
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

		waiting.update("Waiting for %s to boot %s", strings.Join(unnamed, ", "), limit)

		if silent := time.Since(start); silent > b.o.timeout {
			return fmt.Errorf("gave up after %s with no sign of %s. Run %s again to keep waiting", shortly(b.o.timeout), strings.Join(unnamed, ", "), b.again())
		} else if silent > 2*time.Minute && !explained && len(b.stopped) < len(unnamed) {
			explained = true

			b.explainSilence(unnamed)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}

	for _, n := range missing {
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

// sayStopped says once of each machine that it stopped, why, and how to get it going.
func (b *bootstrapper) sayStopped(stopped map[string]time.Time) {
	for _, addr := range sortedKeys(stopped) {
		if stopped[addr].Equal(b.stopped[addr]) {
			continue
		}

		if name := b.installedAt(addr); name != "" {
			warnf("%s started from its boot medium instead of the disk it's installed on, and stopped there", name)
			hintf("Take the medium out, or put the disk first in the firmware's boot order, before you restart it")

			continue
		}

		warnf("The machine at %s stopped, since there's an old install on one of its disks", addr)
		hintf("Restart it, and pick Reset system disk in the boot menu (it waits 10 seconds), which wipes the disk")
		hintf("with the old install. If it stops again, another disk has one as well")

		if len(b.inv.Machines) > 0 { // one of those may have another address on its boot medium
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
func (b *bootstrapper) pending() ([]Machine, error) {
	out, err := b.client.do(http.MethodGet, "/v1/machines", nil)
	if err != nil {
		return nil, err
	}

	var list machineList
	if err := json.Unmarshal(out, &list); err != nil {
		return nil, err
	}

	b.sayStopped(list.Stopped)

	var pending []Machine

	for _, m := range list.Machines {
		if m.State == StatePending {
			pending = append(pending, m)
		}
	}

	return pending, nil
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

// staticAddresses asks each machine's static address, when the cluster wants them. The
// defaults are what DHCP gave the machine on the link it reached Thyra from. One that takes
// the place of a machine with a static address takes that over, on that link.
func (b *bootstrapper) staticAddresses(machines []*waitingMachine) error {
	var (
		prev *staticNet
		said bool
	)

	for _, w := range machines {
		l, p := w.hw.lease, b.p

		previous, err := b.previous(w.name())
		if err != nil {
			return err
		}

		old := staticOf(previous)

		switch {
		case old != nil && previous.Spec.UUID == w.doc.Spec.UUID: // the same machine, on the same link
			w.hw.address, w.hw.before = previous.Spec.Address, previous.Spec.Patches

			continue
		case old == nil && !b.inv.Spec.Network.Static():
			continue
		}

		if !said {
			section("%s", plural(len(machines), "Static address", "Static addresses"))

			if old == nil {
				hintf("%s", plural(len(machines), "Pick an address that your DHCP server doesn't hand out, or reserve it there",
					"Pick addresses that your DHCP server doesn't hand out, or reserve them there"))
			}

			said = true
		}

		switch {
		case l.link == "":
			warnf("Couldn't read %s's network. You can give it a static address later with %s", w.name(), code("thyra node address "+w.name()))

			continue
		case l.mac == "":
			warnf("%s's network port has no MAC address to go by, so write its address into its file by hand (see machines/README.md)", w.name())

			continue
		}

		if old != nil {
			l.address, l.gateway, l.dns = old.address, old.gateway, old.dns
			p = newPrompter(true) // nothing to ask
		}

		// The link's own name (common/links.yaml), else one the patches name by MAC.
		l.alias = w.hw.aliases[l.link]

		s, err := askStatic(p, w.name(), l, prev)
		if err != nil {
			return err
		}

		taken := slices.Collect(maps.Values(w.hw.aliases))

		switch {
		case s.alias != "":
		case old != nil && checkAlias(old.aliasName, taken) == nil: // other patches may use that name
			s.aliasName = old.aliasName
		case slices.Contains(taken, staticLink):
			s.aliasName = "static0"
		}

		if old != nil {
			okf("%s takes over %s on %s", w.name(), s.address, l.link)
		}

		w.hw.static, w.hw.address, prev = &s, s.address.Addr().String(), &s
	}

	return nil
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
