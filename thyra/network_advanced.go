package main

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/types/k8s"
	"github.com/siderolabs/talos/pkg/machinery/constants"

	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/workspace"
)

// Files with the machines' networks, in the cluster's folder. What only control planes get of
// them is in the last three.
const (
	networksFile = "common/networks.yaml"
	etcdFile     = "controlplane/etcd.yaml"
	vipFile      = "controlplane/vip.yaml"
	issuerFile   = "controlplane/issuer.yaml"
)

// bridgePrefix is what the bridge that VMs join a network by has before the network's name.
const bridgePrefix = "br-"

// networks are what bootstrap --advanced asks about, on the first machine of a cluster: who
// uses its links, the VLANs on them, and what Kubernetes makes of it all.
type networks struct {
	list           []*clusterNetwork // the one that Thyra reaches the machines on first
	kube           *clusterNetwork   // the one that Kubernetes and etcd use
	pods, services netip.Prefix
	vip            netip.Addr // the Kubernetes API's, if the control planes share one

	// running: the cluster runs already, so its pods and services stay where they are.
	running bool
	// issuer is the endpoint that a running cluster's pods have tokens from.
	issuer string
}

// clusterNetwork is a network that every machine has: a link of its own, or a VLAN on one.
type clusterNetwork struct {
	name   string
	vlan   int    // the VLAN's ID
	parent string // the link that carries it
	// vms join the network through a bridge. The machines have addresses there themselves if
	// they get them from DHCP, or else if there is a subnet.
	vms    bool
	dhcp   bool
	subnet netip.Prefix
}

// link is the one that has the machines' addresses.
func (n *clusterNetwork) link() string {
	if n.vms {
		return bridgePrefix + n.name
	}

	return n.name
}

func (n *clusterNetwork) machines() bool { return n.dhcp || n.subnet.IsValid() }

// about says who uses the network, for a comment.
func (n *clusterNetwork) about() string {
	s := n.name
	if n.vlan > 0 {
		s += fmt.Sprintf(", VLAN %d on %s", n.vlan, n.parent)
	}

	switch {
	case n.machines() && n.vms:
		s += ": the machines and VMs"
	case n.vms:
		s += ": VMs"
	case n.machines():
		s += ": the machines"
	default:
		return s + ": only carries VLANs"
	}

	if n.subnet.IsValid() {
		s += ", " + n.subnet.String()
	}

	return s
}

// networksSettled reports whether the cluster's networks are written down already.
func networksSettled(w *workspace.Workspace) bool {
	data, err := os.ReadFile(filepath.Join(w.ClusterDir(), networksFile))

	return err == nil && !render.OnlyComments(data)
}

// askForNetworks has thyra init --advanced ask whether you want any, with the default no. The
// questions themselves need a machine's links, so bootstrap asks them: until then the file is
// there with only a comment.
func askForNetworks(p *prompter, w *workspace.Workspace, o *bootstrapOptions) error {
	if !o.advanced || networksSettled(w) {
		return nil
	}

	want, err := p.yesNo("Set up VLANs, bridges for VMs, or a storage network? (We go through the details during the bootstrap)", false)
	if err != nil || !want {
		return err
	}

	item(filepath.Join(w.Path(), networksFile), "we fill this in during the bootstrap")

	return os.WriteFile(filepath.Join(w.ClusterDir(), networksFile),
		[]byte("# thyra bootstrap asks about the networks once the first machine has booted, and writes them here.\n"), 0o644)
}

// wantsNetworks reports whether to ask about the networks: with --advanced, unless common/ sets
// up links already, or because thyra init --advanced left the file for them.
func (b *bootstrapper) wantsNetworks() (bool, error) {
	if !b.p.interactive() || networksSettled(b.w) {
		return false, nil
	}

	docs, err := readLinkDocs(b.w.ClusterDir(), nil)

	return b.o.advanced && len(docs) == 0 || fileExists(filepath.Join(b.w.ClusterDir(), networksFile)), err
}

// askNetworks asks about the networks, by the links of the first of these machines, which have
// names by now. The answers hold for every machine.
func (b *bootstrapper) askNetworks(machines []*waitingMachine) (*networks, error) {
	p, hw := b.p, machines[0].hw

	lan := &clusterNetwork{name: hw.aliases[hw.lease.link], subnet: hw.main().Masked()}
	lan.dhcp = !b.inv.Spec.Network.Static() || slices.ContainsFunc(machines, func(w *waitingMachine) bool {
		return w.hw.static == nil && staticOf(w.doc) == nil
	})

	section("Networks")

	if lan.name == "" {
		warnf("The port that reached Thyra doesn't have a name yet. Give it one in %s, and run %s again to set up the networks",
			linksFile, code(b.cmd+" --advanced"))

		return nil, nil
	}

	hintf("So far there's one network, %s (%s, with %s)", lan.name, lan.subnet, map[bool]string{true: "addresses from DHCP", false: "static addresses"}[lan.dhcp])
	hintf("Every machine gets the same networks, so that VMs can move between them")

	n := &networks{list: []*clusterNetwork{lan}, kube: lan, running: len(b.inv.Machines) > 0}
	if n.running {
		hintf("Nothing changes on the machines until you run %s", code("thyra sync"))
	}

	shared, err := n.now(b, machines[0])
	if err != nil {
		return nil, err
	}

	if lan.vms, err = p.yesNo("Should VMs be able to join "+lan.name+"? (They then get addresses of their own there)", false); err != nil {
		return nil, err
	}

	if lan.vms {
		hintf("The machines keep their addresses, though they move to a bridge, %s", lan.link())

		if shared != "" {
			warnf("The control planes share %s on %s. Make sure to change the link of that Layer2VIPConfig to %s before you commit", shared, lan.name, lan.link())
		}
	}

	var links []choice // that can carry a VLAN, lan first

	for _, l := range hw.ports() {
		name := hw.aliases[l.Name]
		if name == "" {
			continue
		}

		links = append(links, choice{name, "network port " + l.Name})

		if name == lan.name {
			continue
		}

		def := "machines"
		if !l.LinkState {
			def = "nobody"
		}

		if err := n.add(p, &clusterNetwork{name: name}, def); err != nil {
			return nil, err
		}
	}

	if err := n.askVLANs(p, links); err != nil {
		return nil, err
	}

	if !n.running {
		if err := n.askKubernetes(p); err != nil {
			return nil, err
		}
	}

	if shared == "" {
		if err := n.askShared(p, machines, b.inv.Cluster.Endpoint); err != nil {
			return nil, err
		}
	}

	if !n.running {
		return n, n.askSubnets(p)
	}

	return n, nil
}

// now reads what the config of a machine says of the networks so far: the address that the
// control planes share, if they do, and for a running cluster where its pods and services are,
// and the endpoint that its pods have tokens from.
func (n *networks) now(b *bootstrapper, w *waitingMachine) (shared string, err error) {
	cfg, err := b.config(w)
	if err != nil {
		return "", err
	}

	for _, v := range cfg.NetworkVirtualIPConfigs() {
		if v.Link() == n.list[0].name {
			shared = v.VIP().String()
		}
	}

	if !n.running {
		return shared, nil
	}

	if k := cfg.K8sNetworkConfig(); k != nil {
		n.pods, n.services = firstIPv4(k.PodCIDRs()), firstIPv4(k.ServiceCIDRs())
	}

	if s, ok := cfg.K8sServiceAccountConfig().(*k8s.KubeServiceAccountConfigV1Alpha1); ok && s.IssuerURL() == b.inv.Cluster.Endpoint {
		n.issuer = s.IssuerURL()
	}

	return shared, nil
}

func firstIPv4(subnets []netip.Prefix) netip.Prefix {
	for _, s := range subnets {
		if s.Addr().Is4() {
			return s
		}
	}

	return netip.Prefix{}
}

// add asks who uses a network, and adds it.
func (n *networks) add(p *prompter, x *clusterNetwork, def string) error {
	options := []choice{
		{"machines", "each machine gets an address there, e.g. for storage"},
		{"vms", "VMs join through a bridge, " + bridgePrefix + x.name},
		{"both", "the machines as well as VMs"},
	}
	if x.vlan == 0 {
		options = append(options, choice{"nobody", "it's not in use for now"})
	}

	who, err := p.choose("Who should use "+x.name+"?", options, def)
	if err != nil {
		return err
	}

	x.vms = who == "vms" || who == "both"

	if who == "machines" || who == "both" {
		answer, err := p.askValid("Which subnet should the machines have on "+x.name+"? (e.g. 10.10.10.0/24, or dhcp)", "", func(v string) error {
			if v == "dhcp" {
				return nil
			}

			return n.checkSubnet(v, 8, 30)
		})
		if err != nil {
			return err
		}

		if x.dhcp = answer == "dhcp"; !x.dhcp {
			x.subnet = netip.MustParsePrefix(answer).Masked()
		}
	}

	n.list = append(n.list, x)

	return nil
}

// askVLANs asks for VLANs, one after the other. links are the ones that can carry them.
func (n *networks) askVLANs(p *prompter, links []choice) error {
	const none = "Enter: no more"

	for {
		id, err := p.askValid("Add a VLAN? (Type its ID)", none, func(v string) error {
			id, err := strconv.Atoi(v)
			if v != none && (err != nil || id < 1 || id > 4094) {
				return errors.New("Type a VLAN ID from 1 to 4094")
			}

			for _, x := range n.list {
				if x.vlan > 0 && x.vlan == id {
					return fmt.Errorf("VLAN %d is already there, as %s", id, x.name)
				}
			}

			return nil
		})
		if err != nil || id == none {
			return err
		}

		x := &clusterNetwork{}
		x.vlan, _ = strconv.Atoi(id)

		question := "What should VLAN " + id + " be called? (e.g. iot)"
		if x.name, err = p.askValid(question, "", func(v string) error { return checkAlias(v, n.names(links)) }); err != nil {
			return err
		}

		x.parent = n.list[0].name
		if len(links) > 1 {
			if x.parent, err = p.choose("Which port should carry "+x.name+"?", links, x.parent); err != nil {
				return err
			}
		}

		if err := n.add(p, x, "vms"); err != nil {
			return err
		}
	}
}

// names are those that are taken, by links and networks.
func (n *networks) names(links []choice) (names []string) {
	for _, l := range links {
		names = append(names, l.name)
	}

	for _, x := range n.list {
		names = append(names, x.name)
	}

	return names
}

// askKubernetes asks which network Kubernetes and etcd use, if there are several.
func (n *networks) askKubernetes(p *prompter) error {
	var known []choice

	for _, x := range n.list {
		if x.subnet.IsValid() {
			known = append(known, choice{x.name, x.subnet.String()})
		}
	}

	if len(known) < 2 {
		return nil
	}

	known[0].about += ", where Thyra reaches the machines"

	name, err := p.choose("Which network should Kubernetes and etcd use?", known, n.list[0].name)
	if err != nil {
		return err
	}

	n.kube = n.list[slices.IndexFunc(n.list, func(x *clusterNetwork) bool { return x.name == name })]

	return nil
}

// askShared asks for an address for the Kubernetes API that the control planes share.
func (n *networks) askShared(p *prompter, machines []*waitingMachine, endpoint string) error {
	lan := n.list[0]

	own := "Enter: " + machines[0].name() + "'s own"
	if endpoint != "" {
		own = "Enter: keep " + endpoint
	}

	hintf("The control planes can share an address for the Kubernetes API, so that it stays reachable when one")
	hintf("of them is down. Pick a free one on %s that your DHCP server doesn't hand out", lan.name)

	taken := map[netip.Addr]string{}

	for _, w := range machines {
		taken[w.hw.lease.address.Addr()], taken[w.hw.main().Addr()], taken[w.hw.lease.gateway] = w.name(), w.name(), "The gateway"
		if s := w.hw.static; s != nil {
			taken[s.gateway] = "The gateway"
		}
	}

	vip, err := p.askValid("Which address should the Kubernetes API have?", own, func(v string) error {
		if v == own {
			return nil
		}

		if err := checkHost(v, lan.subnet, taken); err != nil {
			return err
		}

		if inUse(v) {
			return fmt.Errorf("%s is already in use, since something answers there", v)
		}

		return nil
	})
	if err != nil {
		return err
	}

	if vip != own {
		n.vip = netip.MustParseAddr(vip)
	}

	return nil
}

// askSubnets asks for the pods' and the services' subnets.
func (n *networks) askSubnets(p *prompter) (err error) {
	hintf("Pods and services each need a subnet that nothing else uses. They're hard to change later")

	if n.pods, err = n.askSubnet(p, "Which subnet should the pods use?", 8, 22, constants.DefaultIPv4PodCIDR, "10.42.0.0/16", "172.30.0.0/16"); err != nil {
		return err
	}

	n.services, err = n.askSubnet(p, "Which subnet should the services use?", 12, 24, constants.DefaultIPv4ServiceCIDR, "10.43.0.0/16", "172.31.0.0/16")

	return err
}

// inUse reports whether a host has the address, as far as this machine can tell: also one that
// has nothing on that port refuses the connection.
func inUse(address string) bool {
	c, err := net.DialTimeout("tcp", net.JoinHostPort(address, "6443"), 2*time.Second)
	if err == nil {
		c.Close()
	}

	return err == nil || errors.Is(err, syscall.ECONNREFUSED)
}

// askSubnet asks for a subnet with the first free one of defs as the default.
func (n *networks) askSubnet(p *prompter, question string, shortest, longest int, defs ...string) (netip.Prefix, error) {
	check := func(v string) error { return n.checkSubnet(v, shortest, longest) }

	def := ""
	if i := slices.IndexFunc(defs, func(v string) bool { return check(v) == nil }); i >= 0 {
		def = defs[i]
	}

	answer, err := p.askValid(question, def, check)
	if err != nil {
		return netip.Prefix{}, err
	}

	return netip.MustParsePrefix(answer).Masked(), nil
}

// checkSubnet accepts an IPv4 subnet with a prefix length from shortest to longest, if it
// overlaps no other one.
func (n *networks) checkSubnet(v string, shortest, longest int) error {
	s, err := netip.ParsePrefix(v)

	switch {
	case err != nil || !s.Addr().Is4():
		return errors.New("Type an IPv4 subnet, e.g. 10.10.10.0/24")
	case s.Bits() < shortest || s.Bits() > longest:
		return fmt.Errorf("The prefix length has to be from /%d to /%d", shortest, longest)
	case n == nil:
		return nil
	case n.pods.IsValid() && n.pods.Overlaps(s):
		return fmt.Errorf("%s overlaps with the pods' subnet, %s", s, n.pods)
	case n.services.IsValid() && n.services.Overlaps(s):
		return fmt.Errorf("%s overlaps with the services' subnet, %s", s, n.services)
	}

	for _, x := range n.list {
		if x.subnet.IsValid() && x.subnet.Overlaps(s) {
			return fmt.Errorf("%s overlaps with %s, %s", s, x.name, x.subnet)
		}
	}

	return nil
}

// subnets adds the ones that each machine gets an address of its own in, by link.
func (n *networks) subnets(to map[string]*others) {
	for _, x := range n.list[1:] {
		if !x.subnet.IsValid() {
			continue
		}

		if to[x.link()] == nil {
			to[x.link()] = &others{}
		}

		to[x.link()].subnet = x.subnet
	}
}

const networksHead = `# The machines' networks, as you answered in thyra bootstrap --advanced. These are plain Talos
# documents, so to change them, edit this file, commit it, and run thyra sync. Each machine
# tries its new networks first, and doesn't reboot. Its own addresses are in its file in machines/.
#
# With any of these, Talos only runs DHCP where a DHCPv4Config says so. VMs join a network
# through its bridge, which you name in a NetworkAttachmentDefinition (Multus) of type bridge.
`

// common are the documents that every machine gets.
func (n *networks) common() []byte {
	if n == nil {
		return nil
	}

	var docs []string

	carries := func(link string) bool {
		return slices.ContainsFunc(n.list, func(x *clusterNetwork) bool { return x.parent == link })
	}

	for i, x := range n.list {
		about := "# " + x.about() + "\n"
		add := func(format string, args ...any) {
			docs = append(docs, about+"apiVersion: v1alpha1\nkind: "+fmt.Sprintf(format, args...))
			about = ""
		}

		if x.vlan > 0 {
			add("VLANConfig\nname: %s\nvlanID: %d\nparent: %s\n", x.name, x.vlan, x.parent)
		}

		switch {
		case x.vms:
			add("BridgeConfig\nname: %s\nlinks: [%s]\n", x.link(), x.name)
		case x.vlan == 0 && i > 0 && (x.machines() || carries(x.name)):
			add("LinkConfig\nname: %s\nup: true\n# mtu: 9000 # for jumbo frames, if your switch supports them\n", x.name)
		}

		switch {
		case x.dhcp && i == 0:
			add("DHCPv4Config\nname: %s\n", x.link())
		case x.dhcp:
			add("DHCPv4Config\nname: %s\nignoreRoutes: true # the default route stays on %s\n", x.link(), n.list[0].name)
		}
	}

	if n.several() {
		docs = append(docs, fmt.Sprintf("# Kubernetes uses the machine's address on %s.\napiVersion: v1alpha1\nkind: KubeNodeConfig\nnodeIP:\n  validSubnets: [%s]\n",
			n.kube.name, n.kube.subnet))
	}

	if !n.running {
		docs = append(docs, fmt.Sprintf("# These are hard to change once the cluster is up.\napiVersion: v1alpha1\nkind: KubeNetworkConfig\npodSubnets: [%s]\nserviceSubnets: [%s]\n",
			n.pods, n.services))
	}

	return []byte(networksHead + "---\n" + strings.Join(docs, "---\n"))
}

// several reports whether the machines have addresses on more than one network. Kubernetes and
// etcd would each take the first that Talos comes across.
func (n *networks) several() bool {
	count := 0

	for _, x := range n.list {
		if x.machines() {
			count++
		}
	}

	return count > 1
}

// keep writes what else comes of the networks.
func (n *networks) keep(b *bootstrapper) error {
	names := make([]string, len(n.list))
	for i, x := range n.list {
		names[i] = x.link()
	}

	item(filepath.Join(b.w.Path(), networksFile), strings.Join(names, ", "))

	write := func(file, doc, what string) error {
		if fileExists(filepath.Join(b.w.ClusterDir(), file)) {
			warnf("%s is already there, and is left as it is. For these networks it needs to say:", filepath.Join(b.w.Path(), file))
			say("%s", indent(doc))

			return nil
		}

		item(filepath.Join(b.w.Path(), file), what)

		return os.WriteFile(filepath.Join(b.w.ClusterDir(), file), []byte(doc), 0o644)
	}

	if n.several() {
		if err := write(etcdFile, fmt.Sprintf("# etcd uses the machine's address on %s.\napiVersion: v1alpha1\nkind: EtcdMemberConfig\nadvertisedSubnets: [%s]\n",
			n.kube.name, n.kube.subnet), "etcd uses "+n.kube.name); err != nil {
			return err
		}
	}

	if n.vip.IsValid() {
		lan := n.list[0]

		if err := write(vipFile, fmt.Sprintf("# The control planes share this address for the Kubernetes API (the endpoint in cluster.yaml).\n"+
			"# One of them has it at a time, and another takes over when that one stops.\napiVersion: v1alpha1\nkind: Layer2VIPConfig\nname: %s\nlink: %s\n",
			n.vip, lan.link()), n.vip.String()+" on "+lan.link()); err != nil {
			return err
		}

		if n.issuer != "" {
			if err := write(issuerFile, fmt.Sprintf("# The cluster's pods have tokens from this endpoint. If the endpoint in cluster.yaml changes, the\n"+
				"# API server only accepts them as long as this one is named here.\napiVersion: v1alpha1\nkind: KubeServiceAccountConfig\nissuer:\n  issuerURL: %s\n",
				n.issuer), "keeps the pods' tokens valid when the endpoint changes"); err != nil {
				return err
			}
		}

		if !n.running { // else Thyra wouldn't reach Kubernetes until a control plane has it (next)
			if err := setEndpoint(filepath.Join(b.w.ClusterDir(), render.ClusterFile), n.endpoint()); err != nil {
				return err
			}

			item(filepath.Join(b.w.Path(), render.ClusterFile), "endpoint "+n.endpoint())
		}
	}

	if err := n.setCilium(b); err != nil {
		return err
	}

	return b.reload()
}

// endpoint is the Kubernetes API's, at the shared address.
func (n *networks) endpoint() string { return fmt.Sprintf("https://%s:6443", n.vip) }

// cilium are the values that Cilium needs for these networks, if that is the CNI.
func (n *networks) cilium(w *workspace.Workspace) string {
	if !strings.HasPrefix(cniSummary(w), "Cilium") {
		return ""
	}

	var s string

	if slices.ContainsFunc(n.list, func(x *clusterNetwork) bool { return x.vms }) {
		s = `bpf:
  vlanBypass: [0] # lets the VMs' VLANs through
cni:
  exclusive: false # leaves Multus's configuration alone
socketLB:
  hostNamespaceOnly: true # lets KubeVirt's VMs reach Services
`
	}

	var bridges []string

	for _, x := range n.list {
		if x.vms && x.machines() {
			bridges = append(bridges, x.link())
		}
	}

	if len(bridges) > 0 {
		s += "devices: " + strings.Join(bridges, ",") + " # Cilium skips bridges otherwise\nforceDeviceDetection: true # still finds the other ports\n"
	}

	return s
}

// indent is text that stands out from what is said around it.
func indent(text string) string {
	return "    " + strings.ReplaceAll(strings.TrimSuffix(text, "\n"), "\n", "\n    ")
}

var ciliumValues = regexp.MustCompile(`(?m)^ {4}(bpf|cni|socketLB|devices|forceDeviceDetection):`)

// setCilium puts these values into bootstrap/10-cilium.yaml, or shows them where that isn't
// what installs Cilium, or has such values already. One that runs needs them by hand (next).
func (n *networks) setCilium(b *bootstrapper) error {
	values := n.cilium(b.w)
	if values == "" {
		return nil
	}

	const at = "  values.yaml: |\n"

	name := filepath.Join(scaffold.BootstrapPath, "10-cilium.yaml")
	file := filepath.Join(b.w.Root, name)

	data, err := os.ReadFile(file)
	if err != nil || strings.Count(string(data), at) != 1 || ciliumValues.Match(data) {
		if !n.running {
			warnf("Cilium needs these values for the networks. Add them where you keep its other values:")
			say("%s", indent(values))
		}

		return nil
	}

	item(name, "Cilium's values for the networks")

	return os.WriteFile(file, []byte(strings.Replace(string(data), at, at+indent(values)+"\n", 1)), 0o644)
}
