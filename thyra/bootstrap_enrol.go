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
			okf("%s is there %s", path, ui.style(styleDim, "(delete it to build it again)"))

			continue
		}

		if _, err := os.Stat(path); err == nil {
			infof("%s was built with other settings (URL, CA, token, schematic or keys): building it again; flash the new one", filepath.Base(path))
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
		okf("Thyra answers at %s already: using it", b.client.base)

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

			return fmt.Errorf("Thyra stopped (its log: %s): %w", log.Name(), err)
		case <-time.After(time.Second):
		}

		if time.Now().After(deadline) {
			stop()

			return fmt.Errorf("Thyra did not answer at %s (its log: %s)", b.client.base, log.Name())
		}
	}

	b.stopThyra = stop

	okf("Thyra runs here until %s ends, at %s", b.cmd, ui.style(styleBold, b.w.Context.Spec.Thyra.URL))
	hintf("its log: %s", log.Name())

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
		infof("%s: the boot medium from before will do, and no disk is touched until you say so", strings.Join(names, ", "))
		hintf("if it isn't the one that starts, the firmware may still try the wiped disk first: pick the medium in the")
		hintf("boot menu, or write a new one and boot from that: %s", code(strings.Join(flash, ", ")))

		return
	}

	steps := []string{"In another terminal, write each to its boot medium (a USB stick,", "an SD card, an eMMC in an adapter):"}
	for _, f := range flash {
		steps = append(steps, "  `"+f+"`")
	}

	steps = append(steps, "Then boot each machine from it, with the empty install disk", "before it in the boot order. No disk is touched until you say", "which one Talos installs on.")
	box("Your turn", steps...)
}

// enrol waits until each machine that isn't there yet asks for a config, and makes it one
// that waits.
func (b *bootstrapper) enrol(ctx context.Context, names []string, isos map[string]string) error {
	missing := b.missing(names)
	if len(missing) == 0 {
		okf("no new machine to wait for")

		return nil
	}

	section("Boot %d machine(s) from the boot media", len(missing))

	b.sayBoot(missing, isos)

	waiting := begin("waiting for %s to ask for a config %s", strings.Join(missing, ", "), ui.style(styleDim, "(up to "+b.o.timeout.String()+")"))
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
					okf("%s asked: uuid %s, seen from %s", ui.style(styleBold, n), m.UUID, m.RemoteAddr)
				}
			case !seen[m.UUID]:
				seen[m.UUID] = true
				warnf("%s (seen from %s) has another token than the machines awaited here: left alone", m.UUID, m.RemoteAddr)
			}
		}

		unnamed := slices.DeleteFunc(slices.Clone(missing), func(n string) bool { return found[n].UUID != "" })
		if len(sharedSeen) >= len(unnamed) {
			sortByAddress(sharedSeen)

			for i, n := range unnamed {
				found[n] = sharedSeen[i]
				okf("%s asked: uuid %s, seen from %s", ui.style(styleBold, n), sharedSeen[i].UUID, sharedSeen[i].RemoteAddr)
			}
		}

		if len(found) == len(missing) {
			waiting.succeed("all %d machine(s) asked", len(missing))

			break
		}

		waiting.update("waiting for the machines to ask for a config: %d of %d %s", len(found), len(missing), ui.style(styleDim, "(up to "+b.o.timeout.String()+")"))

		if silent := time.Since(start); silent > b.o.timeout {
			return fmt.Errorf("gave up after %s: %d of %d machines showed up (%s again goes on waiting)", b.o.timeout, len(found), len(missing), b.again())
		} else if silent > 2*time.Minute && !explained {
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

// explainSilence says why a machine that is on may not have asked. Thyra can't know: one that
// an old install stops does nothing on the network, and only its screen says so.
func (b *bootstrapper) explainSilence(names []string) {
	warnf("nothing from %s yet. If it is on, its own screen says why:", strings.Join(names, ", "))
	hintf("\"already installed to disk\": an old install stops it. Restart it, and choose Reset system disk in")
	hintf("the boot menu, which waits 10 seconds: that wipes the disk with the old install. If it stops again,")
	hintf("another disk has one too")
	hintf("\"failed to download config\": it doesn't reach %s. Check its cable, and the firewall here", b.w.Context.Spec.Thyra.URL)
}

func (b *bootstrapper) pending() ([]Machine, error) {
	out, err := b.client.do(http.MethodGet, "/v1/machines", nil)
	if err != nil {
		return nil, err
	}

	var list struct{ Machines []Machine }
	if err := json.Unmarshal(out, &list); err != nil {
		return nil, err
	}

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
			section("Static addresses")
			hintf("reserve each in your DHCP server, or pick one outside its pool")

			said = true
		}

		switch {
		case l.link == "":
			warnf("couldn't read %s's network: give it one later with %s", w.name(), code("thyra node address "+w.name()))

			continue
		case l.mac == "":
			warnf("%s: no MAC to name its link by: write its patches by hand (machines/README.md)", w.name())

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
			okf("%s takes over %s, on %s", w.name(), s.address, l.link)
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
		return fmt.Errorf("%s: no endpoint line to fill in: set spec.endpoint to %s", file, endpoint)
	}

	data = endpointLine.ReplaceAll(data, []byte("${1} "+endpoint))

	return os.WriteFile(file, data, 0o644)
}
