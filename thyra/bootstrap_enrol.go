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
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/workspace"
	"go.yaml.in/yaml/v4"
)

// nodeNames are the machines to wait for, from --nodes.
func (b *bootstrapper) nodeNames() ([]string, error) {
	spec := b.o.nodes
	if spec == "" {
		var err error
		if spec, err = b.p.askValid("How many machines, or their names (comma-separated)", "1", func(s string) error {
			_, err := parseNodes(s)

			return err
		}); err != nil {
			return nil, err
		}
	}

	return parseNodes(spec)
}

// parseNodes reads --nodes: a count, or names.
func parseNodes(spec string) ([]string, error) {
	if n, err := strconv.Atoi(spec); err == nil {
		if n < 1 || n > 64 {
			return nil, fmt.Errorf("%d machines: 1 to 64, please", n)
		}

		names := make([]string, n)
		for i := range names {
			names[i] = fmt.Sprintf("node-%d", i+1)
		}

		return names, nil
	}

	var names []string

	for n := range strings.SplitSeq(spec, ",") {
		n = strings.TrimSpace(n)
		if !regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`).MatchString(n) || slices.Contains(names, n) {
			return nil, fmt.Errorf("%q is not a machine name (lower case, digits and -), or is there twice", n)
		}

		names = append(names, n)
	}

	return names, nil
}

// sharedToken names the token of a --shared-iso.
const sharedToken = "shared"

// isos builds the boot ISOs that are not there yet: one per machine that is not in
// machines/ yet, or one shared. An ISO that exists is used as it is: delete it to have it
// built again (after a change to the schematic, say).
func (b *bootstrapper) isos(ctx context.Context, names []string) (map[string]string, error) {
	var missing []string

	for _, n := range names {
		if _, enrolled := b.inv.Machine(n); !enrolled {
			missing = append(missing, n)
		}
	}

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
// (thyra serve in another terminal). It returns how to stop it.
func (b *bootstrapper) startThyra(ctx context.Context) (func(), error) {
	b.client = b.localClient()

	if _, err := b.client.do(http.MethodGet, "/v1/machines", nil); err == nil {
		okf("Thyra answers at %s already: using it", b.client.base)

		return func() {}, nil
	}

	logFile := b.w.File(workspace.StateDir, "thyra.log")
	if err := os.MkdirAll(filepath.Dir(logFile), 0o700); err != nil {
		return nil, err
	}

	log, err := os.OpenFile(logFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}

	setDefault("THYRA_INTERVAL", "10s")
	setDefault("THYRA_HOLD", (b.o.timeout + 30*time.Minute).String())

	srvCtx, cancel := context.WithCancel(ctx)
	errc := make(chan error, 1)

	go func() { errc <- serveContext(srvCtx, nil, log) }()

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

			return nil, fmt.Errorf("Thyra stopped (its log: %s): %w", logFile, err)
		case <-time.After(time.Second):
		}

		if time.Now().After(deadline) {
			stop()

			return nil, fmt.Errorf("Thyra did not answer at %s (its log: %s)", b.client.base, logFile)
		}
	}

	okf("Thyra runs here until the bootstrap ends, at %s", ui.style(styleBold, b.w.Context.Spec.Thyra.URL))
	hintf("its log: %s", logFile)

	return stop, nil
}

// localClient talks to Thyra on this machine: at 127.0.0.1 and the URL's port, checking
// the certificate against the URL's host, so it works before the network machines reach
// it at exists (a lab bridge).
func (b *bootstrapper) localClient() *client {
	u, _ := url.Parse(b.w.Context.Spec.Thyra.URL)
	port := orDefault(u.Port(), "8443")

	if l := b.w.Context.Spec.Thyra.Listen; l != "" {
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
	token, _ := b.w.ReadSecret(workspace.AdminToken)

	return &client{base: "https://" + net.JoinHostPort("127.0.0.1", port), token: token,
		http: &http.Client{Timeout: 30 * time.Second, Transport: transport}}
}

// enrol waits for the machines that are not in machines/ yet, adds a Machine for each,
// and commits.
func (b *bootstrapper) enrol(ctx context.Context, names []string, isos map[string]string) error {
	var missing []string

	for _, n := range names {
		if _, ok := b.inv.Machine(n); !ok {
			missing = append(missing, n)
		}
	}

	if len(missing) == 0 {
		okf("every machine is in %s/machines already", b.w.Path())

		return nil
	}

	section("Boot %d machine(s) from the boot media", len(missing))

	paths := make([]string, 0, len(isos))
	for _, p := range isos {
		paths = append(paths, p)
	}

	slices.Sort(paths)

	steps := []string{"In another terminal, write each to its boot medium (a USB stick,", "an SD card, an eMMC in an adapter):"}
	for _, p := range paths {
		steps = append(steps, "  `thyra node flash "+strings.TrimSuffix(filepath.Base(p), "-"+b.inv.Spec.Talos.Version+".iso")+"`")
	}

	steps = append(steps, "Then boot each machine from it, with the empty install disk", "before it in the boot order.")
	box("Your turn", steps...)

	waiting := begin("waiting for %s to ask for a config %s", strings.Join(missing, ", "), ui.style(styleDim, "(up to "+b.o.timeout.String()+")"))
	defer waiting.end()

	hashes := map[string]string{} // token hash → machine name
	if !b.o.sharedISO {
		for _, n := range missing {
			t, err := b.w.NodeToken(n)
			if err != nil {
				return err
			}

			hashes[workspace.SHA256(t)] = n
		}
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
	for _, m := range b.inv.Machines {
		known[m.UUID] = true
	}

	found := map[string]Machine{} // name → machine
	seen := map[string]bool{}
	deadline := time.Now().Add(b.o.timeout)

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

			switch {
			case shared != "" && m.TokenSHA256 == shared:
				sharedSeen = append(sharedSeen, m)
			case hashes[m.TokenSHA256] != "":
				if n := hashes[m.TokenSHA256]; found[n].UUID == "" {
					found[n] = m
					okf("%s asked: uuid %s, seen from %s", ui.style(styleBold, n), m.UUID, m.RemoteAddr)
				}
			case !seen[m.UUID]:
				seen[m.UUID] = true
				warnf("%s (seen from %s) has a token this bootstrap did not make: left alone", m.UUID, m.RemoteAddr)
			}
		}

		if shared != "" && len(sharedSeen) >= len(missing) {
			sortByAddress(sharedSeen)

			for i, n := range missing {
				found[n] = sharedSeen[i]
				okf("%s asked: uuid %s, seen from %s", ui.style(styleBold, n), sharedSeen[i].UUID, sharedSeen[i].RemoteAddr)
			}
		}

		if len(found) == len(missing) {
			waiting.succeed("all %d machine(s) asked", len(missing))

			break
		}

		waiting.update("waiting for the machines to ask for a config: %d of %d %s", len(found), len(missing), ui.style(styleDim, "(up to "+b.o.timeout.String()+")"))

		if time.Now().After(deadline) {
			return fmt.Errorf("gave up after %s: %d of %d machines showed up (thyra bootstrap again goes on waiting)", b.o.timeout, len(found), len(missing))
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}

	return b.addMachines(ctx, missing, found)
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

// addMachines writes a Machine for each, sets the endpoint to the first control plane's
// address if there is none, and commits.
func (b *bootstrapper) addMachines(ctx context.Context, names []string, found map[string]Machine) error {
	cps := 0
	for _, m := range b.inv.Machines {
		if m.Role == render.RoleControlPlane {
			cps++
		}
	}

	add := newControlPlanes(cps, len(b.inv.Machines), len(names), b.o.controlPlanes)

	roles := make(map[string]string, len(names))
	for _, n := range names {
		roles[n] = v1alpha1.RoleWorker
		if add > 0 {
			roles[n] = v1alpha1.RoleControlPlane
			add--
		}
	}

	hw, err := b.hardwareStep(ctx, names, roles, found)
	if err != nil {
		return err
	}

	static, err := b.staticAddresses(ctx, names, found, hw)
	if err != nil {
		return err
	}

	section("Machines in %s/machines", b.w.Path())

	var firstCP string

	for _, n := range names {
		m := found[n]
		role := roles[n]

		address := m.RemoteAddr

		var (
			patches []yaml.Node
			exts    []string
		)

		if h := hw[n]; h != nil {
			patches = append(patches, h.patches...)
			exts = h.extensions
		}

		if s, ok := static[n]; ok {
			address = s.address.Addr().String()

			more, err := staticPatches(n, s)
			if err != nil {
				return err
			}

			patches = append(patches, more...)
		}

		if role == v1alpha1.RoleControlPlane && firstCP == "" {
			firstCP = address
		}

		doc := v1alpha1.NewMachine(n, v1alpha1.MachineSpec{
			Role: role, UUID: m.UUID, Serial: m.Serial, MAC: m.MAC, TokenSHA256: m.TokenSHA256, Address: address,
			Extensions: exts, Patches: patches,
		})

		data, err := v1alpha1.Marshal(doc)
		if err != nil {
			return err
		}

		file := filepath.Join(b.w.ClusterDir(), render.MachinesFolder, n+".yaml")
		if err := os.WriteFile(file, data, 0o644); err != nil {
			return err
		}

		what := fmt.Sprintf("%s at %s", role, address)
		if s, ok := static[n]; ok {
			what = fmt.Sprintf("%s at %s, static (gateway %s)", role, s.address, s.gateway)
		}

		if len(exts) > 0 {
			what += ", its own " + strings.Join(exts, ", ")
		}

		item(filepath.Join(render.MachinesFolder, n+".yaml"), what)
	}

	if b.inv.Cluster.Endpoint == "" && firstCP != "" {
		if err := setEndpoint(filepath.Join(b.w.ClusterDir(), render.ClusterFile), "https://"+net.JoinHostPort(firstCP, "6443")); err != nil {
			return err
		}

		item("cluster.yaml", fmt.Sprintf("endpoint https://%s (the first control plane; put a VIP here later)", net.JoinHostPort(firstCP, "6443")))
	}

	if err := b.commitAndPush("thyra bootstrap: enrol " + strings.Join(names, ", ")); err != nil {
		return err
	}

	if err := b.reload(); err != nil {
		return err
	}

	// A machine with extensions of its own installs its own installer: there before it
	// fetches its config.
	if slices.ContainsFunc(names, func(n string) bool { return hw[n] != nil && len(hw[n].extensions) > 0 }) {
		return b.installer(ctx)
	}

	return nil
}

// staticAddresses asks each new machine's static address, when the cluster wants them:
// the defaults are what DHCP gave it on the link it reached Thyra from, which Talos in
// maintenance mode tells without a certificate.
func (b *bootstrapper) staticAddresses(ctx context.Context, names []string, found map[string]Machine, hw map[string]*machineHardware) (map[string]staticNet, error) {
	if !b.inv.Spec.Network.Static() {
		return nil, nil
	}

	section("Static addresses")
	hintf("each machine keeps the address it gets here: reserve it in your DHCP server, or pick one outside its pool")

	out := map[string]staticNet{}

	var prev *staticNet

	for _, n := range names {
		m := found[n]

		ip, err := netip.ParseAddr(m.RemoteAddr)
		if err != nil {
			return nil, fmt.Errorf("%s: address %q: %w", n, m.RemoteAddr, err)
		}

		var l lease

		if h := hw[n]; h != nil && h.lease.link != "" {
			l = h.lease
		} else if l, err = maintenanceLease(ctx, ip); err != nil {
			warnf("couldn't read %s's network from its Talos API (%v): guessing /24 on the link with MAC %s", n, err, m.MAC)
			l = lease{mac: m.MAC, address: netip.PrefixFrom(ip, 24)}
		}

		// The link's own name (common/links.yaml), else one the patches name by MAC.
		if h := hw[n]; h != nil {
			l.alias = h.aliases[l.link]
		}

		if l.mac == "" {
			return nil, fmt.Errorf("%s: no MAC to name its link by: write its patches by hand (machines/README.md)", n)
		}

		s, err := askStatic(b.p, n, l, prev)
		if err != nil {
			return nil, err
		}

		if h := hw[n]; h != nil && s.alias == "" && slices.Contains(slices.Collect(maps.Values(h.aliases)), staticLink) {
			s.aliasName = "static0"
		}

		out[n], prev = s, &s
	}

	return out, nil
}

// newControlPlanes is how many of the new machines become control planes. --controlplanes
// says how many there should be in all; by default three once there are three machines,
// else one, and never an even number: etcd with two members stops when either does,
// which is worse than one.
func newControlPlanes(have, machines, adding, want int) int {
	if want > 0 {
		return max(0, min(want-have, adding))
	}

	want = 1
	if machines+adding >= 3 {
		want = 3
	}

	add := max(0, min(want-have, adding))
	if (have+add)%2 == 0 && add > 0 {
		add--
	}

	return add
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
