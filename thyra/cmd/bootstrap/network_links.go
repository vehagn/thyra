package bootstrap

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"

	netconfig "github.com/siderolabs/talos/pkg/machinery/config/types/network"
	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/hardware"
	"github.com/vehagn/thyra/thyra/netdocs"
	"github.com/vehagn/thyra/thyra/ui"
)

// linkCalled is the machine's link with that name, its own or the one it got.
func (hw *machineHardware) linkCalled(name string) *hardware.Link {
	for i, l := range hw.report.Links {
		if l.Name == name || hw.aliases[l.Name] == name {
			return &hw.report.Links[i]
		}
	}

	return nil
}

// others are the machines with an address in subnet, which isn't the one Thyra reaches them at.
type others struct {
	subnet netip.Prefix
	names  map[netip.Addr]string
}

// subnets are the networks where the other machines have such an address, by link: those in
// machines/, and the ones settled in this run. six are the machines' IPv6 addresses.
func (b *bootstrapper) subnets(settled []*waitingMachine) (out map[string]*others, six map[netip.Addr]string, err error) {
	out, six = map[string]*others{}, map[netip.Addr]string{}

	note := func(name, address string, p *yaml.Node) {
		d := netdocs.ReadDoc(p)

		for _, a := range d.Addresses {
			x, err := netip.ParsePrefix(a.Address)
			if err != nil || !d.IsLink() || x.Addr().String() == address {
				continue
			}

			if x.Addr().Is6() {
				six[x.Addr()] = name

				continue
			}

			if out[d.Name] == nil {
				out[d.Name] = &others{subnet: x.Masked(), names: map[netip.Addr]string{}}
			}

			out[d.Name].names[x.Addr()] = name
		}
	}

	for _, m := range b.inv.Machines {
		for _, p := range m.Patches {
			var n yaml.Node
			if err := yaml.Unmarshal(p.Data, &n); err != nil {
				return nil, nil, fmt.Errorf("%s: %w", p.Name, err)
			}

			note(m.Name, m.Address, &n)
		}
	}

	for _, o := range settled {
		m, err := o.machine()
		if err != nil {
			return nil, nil, err
		}

		for i := range m.Spec.Patches {
			note(o.name(), m.Spec.Address, &m.Spec.Patches[i])
		}
	}

	return out, six, nil
}

// ownLinks settles what a machine has to itself on the links that common/ sets up: an address
// on each where the other machines have one, or nets gives them one, and on a bridge that
// has an address the MAC of its card. Without that, the bridge would take the one of a VM that
// joins it, and lose its lease.
func (b *bootstrapper) ownLinks(w *waitingMachine, settled []*waitingMachine, nets *networks) error {
	docs, err := netdocs.ReadLinks(b.w.ClusterDir(), nets.common())
	if err != nil || w.hw.lease.Link == "" {
		return err
	}

	subnets, six, err := b.subnets(settled)
	if err != nil {
		return err
	}

	nodes, err := netdocs.NodeSubnets(b.w.ClusterDir(), nets.common())
	if err != nil {
		return err
	}

	l := &machineLinks{
		b: b, w: w, docs: docs, subnets: subnets, six: six,
		main: docs.Over(cmp.Or(w.hw.aliases[w.hw.lease.Link], w.hw.lease.Link)),
	}

	w.hw.links = nil
	if nets != nil { // which may not be the ones of the last run
		w.tried = nil
	}

	if err := l.settleMain(); err != nil {
		return err
	}

	m, err := w.machine()
	if err != nil {
		return err
	}

	switch previous, err := b.previous(w.name()); {
	case err != nil:
		return err
	case nets != nil:
		nets.subnets(subnets)
	case len(b.inv.Machines)+len(settled) == 0 && previous == nil && w.tried == nil: // nor an earlier run
		if err := b.askLostSubnets(docs, l.main, subnets); err != nil {
			return err
		}
	}

	l.findIPv6(nodes)

	for _, link := range l.withAddresses() {
		own, err := l.settle(link, m.Spec.Patches)
		if err != nil {
			return err
		}

		if own.HardwareAddr == "" && own.Addresses == nil {
			continue
		}

		var n yaml.Node
		if err := n.Encode(own); err != nil {
			return err
		}

		w.hw.links = append(w.hw.links, n)
	}

	return nil
}

// machineLinks are the links of a machine, while we settle what it has to itself on them.
type machineLinks struct {
	b *bootstrapper
	w *waitingMachine
	// docs are what common/ says of the links, and main the one that has the machine's main address.
	docs netdocs.Links
	main string
	// subnets are where the other machines have addresses too, by link.
	subnets map[string]*others
	// own6 is where the machines have IPv6 addresses, on the link kube. six are the ones taken.
	own6 netip.Prefix
	kube string
	six  map[netip.Addr]string
}

// mac is that of the machine's port under a link. It's empty if the machine doesn't have that port.
func (l *machineLinks) mac(link string) string {
	if port := l.w.hw.linkCalled(l.docs.Under(link)); port != nil {
		return port.PermanentAddr
	}

	return ""
}

// settleMain has the machine's main address on the link that common/ puts it on.
func (l *machineLinks) settleMain() error {
	if l.w.hw.static == nil {
		if err := l.w.moveLan(l.docs, l.main); err != nil {
			return err
		}
	}

	if s := l.w.hw.static; s != nil {
		if kind := l.docs.Kind(l.main); kind != netconfig.LinkKind {
			s.Alias, s.Kind, s.MAC = l.main, kind, cmp.Or(l.mac(l.main), s.MAC)
		}

		s.NoDHCP = l.docs.DHCP(l.main)
	}

	return nil
}

// findIPv6 finds out where the machines have IPv6 addresses as well, if the cluster has them: on the
// network of Kubernetes, which nodes are the subnets of.
func (l *machineLinks) findIPv6(nodes []netip.Prefix) {
	l.kube, l.own6 = l.main, ownIPv6(nodes)

	if !l.own6.IsValid() || nodes[0].Contains(l.w.main().Addr()) {
		return
	}

	for link, o := range l.subnets {
		if o.subnet.Overlaps(nodes[0]) {
			l.kube = link
		}
	}
}

// withAddresses are the links that the machine has an address on, the main one first.
func (l *machineLinks) withAddresses() []string {
	all := []string{l.main}
	for _, d := range l.docs {
		all = append(all, d.Name)
	}

	all = append(all, slices.Sorted(maps.Keys(l.subnets))...)

	var out []string

	for _, link := range all {
		has := link == l.main || l.subnets[link] != nil || l.docs.DHCP(link)
		if has && !slices.Contains(out, link) {
			out = append(out, link)
		}
	}

	return out
}

// settle is what the machine has to itself on a link, besides what its documents say already.
func (l *machineLinks) settle(link string, patches []yaml.Node) (own netdocs.LinkPatch, err error) {
	own = netdocs.LinkPatch{APIVersion: "v1alpha1", Kind: l.docs.Kind(link), Name: link}
	has := netdocs.LinkPatch{}

	for i := range patches {
		if d := netdocs.ReadDoc(&patches[i]); d.IsLink() && d.Name == link {
			has.HardwareAddr = cmp.Or(has.HardwareAddr, d.HardwareAddr)
			has.Addresses = append(has.Addresses, d.Addresses...)
		}
	}

	mac := l.mac(link)
	if own.Kind == netconfig.BridgeKind && has.HardwareAddr == "" {
		own.HardwareAddr = mac
	}

	ask := func(where *others, bits int) error {
		a, err := l.b.askOwnAddress(l.w, link, where)
		if err == nil {
			own.Addresses = append(own.Addresses, netdocs.LinkAddress{Address: netip.PrefixFrom(a, bits).String()})
		}

		return err
	}

	has4, has6 := has.Families()

	if subnet := l.subnets[link]; subnet != nil && !has4 {
		if mac == "" {
			ui.Warn("%s doesn't have a network port %s, so it doesn't get an address in %s", l.w.name(), l.docs.Under(link), subnet.subnet)

			return netdocs.LinkPatch{}, nil
		}

		if err := ask(subnet, subnet.subnet.Bits()); err != nil {
			return own, err
		}
	}

	if l.own6.IsValid() && link == l.kube && !has6 {
		if d := l.docs.Find(link); d != nil {
			for _, gateway := range d.Gateways() {
				l.six[gateway] = "The gateway"
			}
		}

		err = ask(&others{subnet: l.own6, names: l.six}, machineBits)
	}

	return own, err
}

// ownIPv6 is where the machines have IPv6 addresses that we give them, among the subnets that
// Kubernetes goes by. Those of a cluster that leaves this to the router have more room.
func ownIPv6(nodes []netip.Prefix) netip.Prefix {
	if len(nodes) == 2 && nodes[0].Addr().Is4() && nodes[1].Addr().Is6() && nodes[1].Bits() >= hostBits {
		return nodes[1]
	}

	return netip.Prefix{}
}

// moveLan has what a machine's own documents say of its main address written anew, where
// common/ makes something else of the network by now. A static address goes to the bridge over
// its port, or without the DHCP that other machines use there. DHCP goes to the bridge with the
// document that every machine gets.
func (w *waitingMachine) moveLan(docs netdocs.Links, main string) error {
	var ports []string // of the bridge
	if d := docs.Find(main); d != nil {
		ports = d.Links
	}

	s := w.static()
	if s != nil {
		moved := len(ports) == 0 || s.AliasName == main
		noDHCP := slices.ContainsFunc(w.patches(), func(p yaml.Node) bool {
			d := netdocs.ReadDoc(&p)

			return d.Kind == netconfig.DHCPv4Kind && d.Name == main && d.Patch == "delete"
		})

		if moved && (noDHCP || !docs.DHCP(main)) {
			return nil
		}

		s.Alias, s.MAC, s.DNS = s.AliasName, w.hw.lease.MAC, nil // its DNS servers stay as they are
	}

	rest := []yaml.Node{}

	for _, p := range w.patches() {
		d := netdocs.ReadDoc(&p)
		moves := d.Kind == netconfig.DHCPv4Kind && slices.Contains(ports, d.Name) || s != nil && s.Replaces(&p) && d.Kind != netconfig.ResolverKind
		_, six := d.Families()

		switch {
		case !moves && !(six && slices.Contains(ports, d.Name)):
			rest = append(rest, p)
		case six || !netdocs.IsPlain(&p) || len(d.Addresses) > 0 && d.Addresses[0].Address != s.Address.String():
			return fmt.Errorf("%s has a %s for %s with more in it than we know how to move. Set up the networks by hand (see https://github.com/vehagn/thyra/blob/main/docs/networks-and-disks.md#networks)", w.name(), d.Kind, d.Name)
		}
	}

	if s != nil {
		s.Alias = main
	}

	w.hw.static, w.hw.before = s, rest

	return nil
}

// askOwnAddress asks a machine's address on a link, with the host part of its main one as the
// default.
func (b *bootstrapper) askOwnAddress(w *waitingMachine, link string, o *others) (netip.Addr, error) {
	check := func(v string) error { return checkHost(v, o.subnet, o.names) }

	kind, def := "address", ""
	if o.subnet.Addr().Is6() {
		kind = "IPv6 address"

		if a, err := hostIn6(o.subnet, w.main()); err == nil {
			def = a.String()
		}
	} else {
		def = hostIn(o.subnet, w.main().Addr()).String()
	}

	if check(def) != nil {
		def = ""
	}

	v, err := b.p.AskValid(fmt.Sprintf("Which %s should %s have on %s?", kind, w.name(), strings.TrimPrefix(link, bridgePrefix)), def, check)
	if err != nil {
		return netip.Addr{}, err
	}

	return netip.ParseAddr(v)
}

// checkHost accepts an address of a host in subnet that none of taken has.
func checkHost(v string, subnet netip.Prefix, taken map[netip.Addr]string) error {
	a, err := netip.ParseAddr(v)
	six := subnet.Addr().Is6()

	switch {
	case six && (err != nil || !a.Is6()):
		return fmt.Errorf("Type an IPv6 address in %s, e.g. %s11", subnet, subnet.Masked().Addr())
	case !six && (err != nil || !a.Is4()):
		return fmt.Errorf("Type an address in %s, e.g. %s", subnet, hostIn(subnet, netip.MustParseAddr("0.0.0.11")))
	case !subnet.Contains(a):
		return fmt.Errorf("%s is outside %s", a, subnet)
	case six && a == subnet.Masked().Addr():
		return fmt.Errorf("%s can't be a machine's address in %s", a, subnet)
	case !six && (a == hostIn(subnet, netip.IPv4Unspecified()) || a == hostIn(subnet, netip.AddrFrom4([4]byte{255, 255, 255, 255}))):
		return fmt.Errorf("%s can't be a machine's address in %s", a, subnet)
	case taken[a] != "":
		return fmt.Errorf("%s already has %s", taken[a], a)
	}

	return nil
}

// hostIn is the address in subnet with the host part of a.
func hostIn(subnet netip.Prefix, a netip.Addr) netip.Addr {
	net, host, mask := subnet.Masked().Addr().As4(), a.As4(), uint32(1)<<(32-subnet.Bits())-1

	var out [4]byte

	binary.BigEndian.PutUint32(out[:], binary.BigEndian.Uint32(net[:])|binary.BigEndian.Uint32(host[:])&mask)

	return netip.AddrFrom4(out)
}

// askLostSubnets asks for the machines' subnet on each link that common/ sets up without
// DHCP or an address. The other machines' addresses would say it, but there are none: the only
// machine was taken out of machines/, to be enrolled anew.
func (b *bootstrapper) askLostSubnets(docs netdocs.Links, main string, subnets map[string]*others) error {
	const none = "Enter: none"

	for _, d := range docs {
		if !d.IsLink() || d.Name == main || len(d.Addresses) > 0 || docs.DHCP(d.Name) || docs.Over(d.Name) != d.Name {
			continue
		}

		v, err := b.p.AskValid("Which subnet do the machines use on "+d.Name+"? (If they have addresses there)", none, func(v string) error {
			if v == none {
				return nil
			}

			return (*networks)(nil).checkSubnet(v, 8, 30)
		})
		if err != nil {
			return err
		}

		if v != none {
			subnets[d.Name] = &others{subnet: netip.MustParsePrefix(v).Masked()}
		}
	}

	return nil
}
