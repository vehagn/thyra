package bootstrap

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

	"github.com/vehagn/thyra/thyra/cmd/setup"
	"github.com/vehagn/thyra/thyra/internal/clusterdir"
	"github.com/vehagn/thyra/thyra/modules"
	"github.com/vehagn/thyra/thyra/netdocs"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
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
	v6             *ipv6      // nil without IPv6

	// running: the cluster runs already, so its pods and services stay where they are.
	running bool
	// beside is an address that no machine has, on the network of Kubernetes.
	beside netip.Addr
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

// wantsNetworks reports whether to ask about the networks: with --advanced, unless common/ sets
// up links already, or because thyra init --advanced left the file for them.
func (b *bootstrapper) wantsNetworks() (bool, error) {
	if !b.p.Interactive() || clusterdir.Settled(b.w, clusterdir.NetworksFile) {
		return false, nil
	}

	docs, err := netdocs.ReadLinks(b.w.ClusterDir(), nil)

	return b.o.Advanced && len(docs) == 0 || workspace.Exists(b.w.ClusterDir(clusterdir.NetworksFile)), err
}

// askNetworks asks about the networks, by the links of the first of these machines, which have
// names by now. The answers hold for every machine.
func (b *bootstrapper) askNetworks(machines []*waitingMachine) (*networks, error) {
	p, hw := b.p, machines[0].hw

	lan := &clusterNetwork{name: hw.aliases[hw.lease.Link], subnet: machines[0].main().Masked()}
	lan.dhcp = !b.inv.Spec.Network.Static() || slices.ContainsFunc(machines, func(w *waitingMachine) bool { return w.static() == nil })

	ui.Section("Networks")

	if lan.name == "" {
		ui.Warn("The port that reached Thyra doesn't have a name yet. Give it one in %s, and run %s again to set up the networks",
			linksFile, ui.Code(b.cmd+" --advanced"))

		return nil, nil
	}

	ui.Hint("So far there's one network, %s (%s, with %s)", lan.name, lan.subnet, map[bool]string{true: "addresses from DHCP", false: "static addresses"}[lan.dhcp])
	ui.Hint("Every machine gets the same networks, so that VMs can move between them")

	n := &networks{list: []*clusterNetwork{lan}, kube: lan, running: len(b.inv.Machines) > 0}
	if n.running {
		ui.Hint("Nothing changes on the machines until you run %s", ui.Code("thyra sync"))
	}

	shared, err := n.now(b, machines[0])
	if err != nil {
		return nil, err
	}

	if lan.vms, err = p.YesNo("Should VMs be able to join "+lan.name+"? (They then get addresses of their own there)", false); err != nil {
		return nil, err
	}

	if lan.vms {
		ui.Hint("The machines keep their addresses, though they move to a bridge, %s", lan.link())

		if shared != "" {
			ui.Warn("The control planes share %s on %s. Make sure to change the link of that Layer2VIPConfig to %s before you commit", shared, lan.name, lan.link())
		}
	}

	var links []ui.Choice // that can carry a VLAN, lan first

	for _, l := range hw.ports() {
		name := hw.aliases[l.Name]
		if name == "" {
			continue
		}

		links = append(links, ui.Choice{Name: name, About: "network port " + l.Name})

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

	if n.running {
		return n, nil
	}

	if err := n.askSubnets(p); err != nil {
		return nil, err
	}

	n.beside = beside(machines[0], n.kube.subnet)

	return n, n.askIPv6(p)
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
func (n *networks) add(p *ui.Prompter, x *clusterNetwork, def string) error {
	options := []ui.Choice{
		{Name: "machines", About: "each machine gets an address there, e.g. for storage"},
		{Name: "vms", About: "VMs join through a bridge, " + bridgePrefix + x.name},
		{Name: "both", About: "the machines as well as VMs"},
	}
	if x.vlan == 0 {
		options = append(options, ui.Choice{Name: "nobody", About: "it's not in use for now"})
	}

	who, err := p.Choose("Who should use "+x.name+"?", options, def)
	if err != nil {
		return err
	}

	x.vms = who == "vms" || who == "both"

	if who == "machines" || who == "both" {
		answer, err := p.AskValid("Which subnet should the machines have on "+x.name+"? (e.g. 10.10.10.0/24, or dhcp)", "", func(v string) error {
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
func (n *networks) askVLANs(p *ui.Prompter, links []ui.Choice) error {
	const none = "Enter: no more"

	for {
		id, err := p.AskValid("Add a VLAN? (Type its ID)", none, func(v string) error {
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
		if x.name, err = p.AskValid(question, "", func(v string) error { return checkAlias(v, n.names(links)) }); err != nil {
			return err
		}

		x.parent = n.list[0].name
		if len(links) > 1 {
			if x.parent, err = p.Choose("Which port should carry "+x.name+"?", links, x.parent); err != nil {
				return err
			}
		}

		if err := n.add(p, x, "vms"); err != nil {
			return err
		}
	}
}

// names are those that are taken, by links and networks.
func (n *networks) names(links []ui.Choice) (names []string) {
	for _, l := range links {
		names = append(names, l.Name)
	}

	for _, x := range n.list {
		names = append(names, x.name)
	}

	return names
}

// askKubernetes asks which network Kubernetes and etcd use, if there are several.
func (n *networks) askKubernetes(p *ui.Prompter) error {
	var known []ui.Choice

	for _, x := range n.list {
		if x.subnet.IsValid() {
			known = append(known, ui.Choice{Name: x.name, About: x.subnet.String()})
		}
	}

	if len(known) < 2 {
		return nil
	}

	known[0].About += ", where Thyra reaches the machines"

	name, err := p.Choose("Which network should Kubernetes and etcd use?", known, n.list[0].name)
	if err != nil {
		return err
	}

	n.kube = n.list[slices.IndexFunc(n.list, func(x *clusterNetwork) bool { return x.name == name })]

	return nil
}

// askShared asks for an address for the Kubernetes API that the control planes share.
func (n *networks) askShared(p *ui.Prompter, machines []*waitingMachine, endpoint string) error {
	lan := n.list[0]

	own := "Enter: " + machines[0].name() + "'s own"
	if endpoint != "" {
		own = "Enter: keep " + endpoint
	}

	ui.Hint("The control planes can share an address for the Kubernetes API, so that it stays reachable when one")
	ui.Hint("of them is down. Pick a free one on %s that your DHCP server doesn't hand out", lan.name)

	taken := map[netip.Addr]string{}

	for _, w := range machines {
		taken[w.hw.lease.Address.Addr()], taken[w.main().Addr()], taken[w.hw.lease.Gateway] = w.name(), w.name(), "The gateway"
		if s := w.static(); s != nil {
			taken[s.Gateway] = "The gateway"
		}
	}

	vip, err := p.AskValid("Which address should the Kubernetes API have?", own, func(v string) error {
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
func (n *networks) askSubnets(p *ui.Prompter) (err error) {
	ui.Hint("Pods and services each need a subnet that nothing else uses. They're hard to change later")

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
func (n *networks) askSubnet(p *ui.Prompter, question string, shortest, longest int, defs ...string) (netip.Prefix, error) {
	check := func(v string) error { return n.checkSubnet(v, shortest, longest) }

	def := ""
	if i := slices.IndexFunc(defs, func(v string) bool { return check(v) == nil }); i >= 0 {
		def = defs[i]
	}

	answer, err := p.AskValid(question, def, check)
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
		about, routes := "# "+x.about()+"\n", ""
		if x == n.kube && n.v6 != nil {
			about = "# " + x.about() + " and " + n.v6.machines.String() + "\n"

			if n.v6.gateway.IsValid() {
				routes = fmt.Sprintf("routes:\n  - gateway: %s\n", n.v6.gateway)
			}
		}

		add := func(format string, args ...any) {
			docs = append(docs, about+"apiVersion: v1alpha1\nkind: "+fmt.Sprintf(format, args...))
			about = ""
		}

		if x.vlan > 0 {
			vlan := fmt.Sprintf("VLANConfig\nname: %s\nvlanID: %d\nparent: %s\n", x.name, x.vlan, x.parent)
			if !x.vms { // else they're the bridge's
				vlan += routes
			}

			add("%s", vlan)
		}

		switch {
		case x.vms:
			add("BridgeConfig\nname: %s\nlinks: [%s]\n%s", x.link(), x.name, routes)
		case x.vlan == 0 && i > 0 && (x.machines() || carries(x.name)):
			add("LinkConfig\nname: %s\nup: true\n# mtu: 9000 # for jumbo frames, if your switch supports them\n%s", x.name, routes)
		case i == 0 && routes != "":
			add("LinkConfig\nname: %s\n%s", x.name, routes)
		}

		switch {
		case x.dhcp && i == 0:
			add("DHCPv4Config\nname: %s\n", x.link())
		case x.dhcp:
			add("DHCPv4Config\nname: %s\nignoreRoutes: true # the default route stays on %s\n", x.link(), n.list[0].name)
		}
	}

	nodes, pods, services := n.kube.subnet.String(), n.pods.String(), n.services.String()
	uses := "the machine's address on " + n.kube.name

	if n.v6 != nil {
		nodes, pods, services = nodes+", "+hosts(n.v6.machines).String(), pods+", "+n.v6.pods.String(), services+", "+n.v6.services.String()
		uses = "the machine's addresses on " + n.kube.name + ". For IPv6 this is only the start of the subnet,\n# to leave out the address that a machine makes up itself if your router announces it"
	}

	if n.several() || n.v6 != nil {
		docs = append(docs, fmt.Sprintf("# Kubernetes uses %s.\napiVersion: v1alpha1\nkind: KubeNodeConfig\nnodeIP:\n  validSubnets: [%s]\n", uses, nodes))
	}

	if !n.running {
		docs = append(docs, fmt.Sprintf("# These are hard to change once the cluster is up.\napiVersion: v1alpha1\nkind: KubeNetworkConfig\npodSubnets: [%s]\nserviceSubnets: [%s]\n",
			pods, services))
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

	ui.Item(b.w.Path(clusterdir.NetworksFile), strings.Join(names, ", "))

	write := func(file, doc, what string) error {
		if workspace.Exists(b.w.ClusterDir(file)) {
			ui.Warn("%s is already there, and is left as it is. For these networks it needs to say:", b.w.Path(file))
			ui.Say("%s", indent(doc))

			return nil
		}

		return clusterdir.WriteDoc(b.w, file, []byte(doc), what)
	}

	if n.several() || n.v6 != nil {
		if err := write(clusterdir.EtcdFile, fmt.Sprintf("# etcd uses the machine's address on %s.\napiVersion: v1alpha1\nkind: EtcdMemberConfig\nadvertisedSubnets: [%s]\n",
			n.kube.name, n.kube.subnet), "etcd uses "+n.kube.name); err != nil {
			return err
		}
	}

	if n.vip.IsValid() {
		lan := n.list[0]

		if err := write(clusterdir.VIPFile, fmt.Sprintf("# The control planes share this address for the Kubernetes API (the endpoint in cluster.yaml).\n"+
			"# One of them has it at a time, and another takes over when that one stops.\napiVersion: v1alpha1\nkind: Layer2VIPConfig\nname: %s\nlink: %s\n",
			n.vip, lan.link()), n.vip.String()+" on "+lan.link()); err != nil {
			return err
		}

		if n.issuer != "" {
			if err := write(clusterdir.IssuerFile, fmt.Sprintf("# The cluster's pods have tokens from this endpoint. If the endpoint in cluster.yaml changes, the\n"+
				"# API server only accepts them as long as this one is named here.\napiVersion: v1alpha1\nkind: KubeServiceAccountConfig\nissuer:\n  issuerURL: %s\n",
				n.issuer), "keeps the pods' tokens valid when the endpoint changes"); err != nil {
				return err
			}
		}

		if !n.running { // else Thyra wouldn't reach Kubernetes until a control plane has it (next)
			if err := clusterdir.SetEndpoint(b.w.ClusterDir(render.ClusterFile), n.endpoint()); err != nil {
				return err
			}

			ui.Item(b.w.Path(render.ClusterFile), "endpoint "+n.endpoint())
		}
	}

	for _, x := range n.changes(b.w) {
		if x.ControlPlane != "" {
			if err := write("controlplane/"+x.of.Name+".yaml", x.ControlPlane, x.of.Title+"'s settings for the networks"); err != nil {
				return err
			}
		}
	}

	if err := n.setValues(b); err != nil {
		return err
	}

	return b.reload()
}

// endpoint is the Kubernetes API's, at the shared address.
func (n *networks) endpoint() string { return fmt.Sprintf("https://%s:6443", n.vip) }

// changes are what the cluster's modules need for these networks, e.g. the values that Cilium does.
func (n *networks) changes(w *workspace.Workspace) (out []moduleChange) {
	about := modules.Networks{VMsOnMain: n.list[0].vms, IPv6: n.v6 != nil}
	if about.IPv6 {
		about.Beside = n.beside
	}

	for _, x := range n.list {
		about.VMs = about.VMs || x.vms

		if x.vms && x.machines() {
			about.Bridges = append(about.Bridges, x.link())
		}
	}

	for _, m := range setup.Installed(w) {
		if m.Networks == nil {
			continue
		}

		if change := m.Networks(about); change != (modules.NetworkChange{}) {
			out = append(out, moduleChange{m, change})
		}
	}

	return out
}

type moduleChange struct {
	of *modules.Module
	modules.NetworkChange
}

// indent is text that stands out from what is said around it.
func indent(text string) string {
	return "    " + strings.ReplaceAll(strings.TrimSuffix(text, "\n"), "\n", "\n    ")
}

// topKeys are the keys at the top of a YAML document.
var topKeys = regexp.MustCompile(`(?m)^(\w+):`)

// setValues puts the values that modules need into their file in bootstrap/, or shows them where
// that isn't what installs them, or has such values already. A cluster that runs needs them by hand
// (next).
func (n *networks) setValues(b *bootstrapper) error {
	const at = "  values.yaml: |\n"

	for _, x := range n.changes(b.w) {
		if x.Values == "" {
			continue
		}

		file := x.of.BootstrapFile(b.w.Path())
		data, err := os.ReadFile(filepath.Join(b.w.Root, file))

		if err != nil || strings.Count(string(data), at) != 1 || slices.ContainsFunc(topKeys.FindAllStringSubmatch(x.Values, -1), func(key []string) bool {
			return strings.Contains(string(data), "\n    "+key[1]+":")
		}) {
			if !n.running {
				ui.Warn("%s needs these values for the networks. Add them where you keep its other values:", x.of.Title)
				ui.Say("%s", indent(x.Values))
			}

			continue
		}

		ui.Item(file, x.of.Title+"'s values for the networks")

		if err := os.WriteFile(filepath.Join(b.w.Root, file), []byte(strings.Replace(string(data), at, at+indent(x.Values)+"\n", 1)), 0o644); err != nil {
			return err
		}
	}

	return nil
}
