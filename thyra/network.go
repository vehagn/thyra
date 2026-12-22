package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strings"

	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	netconfig "github.com/siderolabs/talos/pkg/machinery/config/types/network"
	"github.com/siderolabs/talos/pkg/machinery/nethelpers"
	"github.com/siderolabs/talos/pkg/machinery/resources/network"
	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
)

// staticLink is the alias Thyra gives the link a machine's static address is on.
const staticLink = "lan"

// lease is what a machine got by DHCP on the link it reached Thyra from.
type lease struct {
	link    string
	alias   string // the name a LinkAliasConfig gave the link, if any
	kind    string // of the document that makes the link, if it is a bridge, VLAN or bond
	mac     string
	address netip.Prefix
	gateway netip.Addr
	dns     []netip.Addr
}

// staticNet is a machine's static address, and the gateway and DNS servers it uses.
type staticNet struct {
	// alias is the link's name of your own (common/links.yaml), or the name of the bridge,
	// VLAN or bond that a document of this kind makes; empty: the address's patches name it
	// themselves, aliasName by MAC.
	alias     string
	aliasName string
	kind      string
	mac       string
	address   netip.Prefix
	gateway   netip.Addr
	dns       []netip.Addr
	// noDHCP: every machine gets a DHCPv4Config for that link, and this one goes without.
	noDHCP bool
}

// linkName is the name its patches use for the link.
func (s *staticNet) linkName() string { return cmp.Or(s.alias, s.aliasName, staticLink) }

// readLease finds the link that holds ip, its MAC, the address's prefix, the default
// gateway out of that link and the DNS servers the machine uses.
func readLease(ctx context.Context, st state.State, ip netip.Addr) (lease, error) {
	addrs, err := safe.StateListAll[*network.AddressStatus](ctx, st)
	if err != nil {
		return lease{}, fmt.Errorf("couldn't read its addresses: %w", err)
	}

	var l lease

	for a := range addrs.All() {
		if a.TypedSpec().Address.Addr() == ip {
			l.link, l.address = a.TypedSpec().LinkName, a.TypedSpec().Address
		}
	}

	if l.link == "" {
		return lease{}, fmt.Errorf("none of its network ports has the address %s", ip)
	}

	link, err := safe.StateGetByID[*network.LinkStatus](ctx, st, l.link)
	if err != nil {
		return lease{}, fmt.Errorf("couldn't read its network port %s: %w", l.link, err)
	}

	l.alias = link.TypedSpec().Alias

	if l.kind = madeBy[link.TypedSpec().Kind]; l.kind != "" {
		l.alias = l.link
	}

	l.mac = macString(link.TypedSpec().PermanentAddr)
	if l.mac == "" {
		l.mac = macString(link.TypedSpec().HardwareAddr)
	}

	if routes, err := safe.StateListAll[*network.RouteStatus](ctx, st); err == nil {
		best := uint32(0)

		for r := range routes.All() {
			s := r.TypedSpec()
			if s.Family != nethelpers.FamilyInet4 || s.Destination.Bits() > 0 || !s.Gateway.IsValid() || s.OutLinkName != l.link {
				continue
			}

			if !l.gateway.IsValid() || s.Priority < best {
				l.gateway, best = s.Gateway, s.Priority
			}
		}
	}

	if r, err := safe.StateGetByID[*network.ResolverStatus](ctx, st, network.ResolverID); err == nil {
		for _, a := range r.TypedSpec().DNSServers {
			if a.Is4() {
				l.dns = append(l.dns, a)
			}
		}
	}

	return l, nil
}

// madeBy is the kind of document that makes a kind of link. The others are the machine's own.
var madeBy = map[string]string{
	network.LinkKindBridge: netconfig.BridgeKind,
	network.LinkKindVLAN:   netconfig.VLANKind,
	network.LinkKindBond:   netconfig.BondKind,
}

func macString(a nethelpers.HardwareAddr) string {
	if len(a) == 0 || bytes.Equal(a, make([]byte, len(a))) {
		return ""
	}

	return a.String()
}

// askStatic asks a machine's static address, gateway and DNS servers: the defaults are
// what DHCP gave it, else the answers for the machine before (prev).
func askStatic(p *prompter, name string, l lease, prev *staticNet) (staticNet, error) {
	s := staticNet{alias: l.alias, kind: l.kind, mac: l.mac, address: l.address, gateway: l.gateway, dns: l.dns}

	if prev != nil {
		if !s.gateway.IsValid() {
			s.gateway = prev.gateway
		}

		if len(s.dns) == 0 {
			s.dns = prev.dns
		}
	}

	where := ""
	if l.link != "" {
		where = fmt.Sprintf(" (On %s, with prefix length)", orDefault(l.alias, l.link))
	}

	answer, err := p.askValid(fmt.Sprintf("Which address should %s have?%s", name, where), prefixString(s.address), checkHostPrefix)
	if err != nil {
		return s, err
	}

	s.address = netip.MustParsePrefix(strings.TrimSpace(answer))

	return s, s.askGateway(p)
}

// askGateway asks the gateway and DNS servers that go with the address.
func (s *staticNet) askGateway(p *prompter) error {
	if !s.gateway.IsValid() || !s.address.Masked().Contains(s.gateway) {
		s.gateway = firstHost(s.address)
	}

	answer, err := p.askValid("Which gateway?", s.gateway.String(), func(v string) error { return checkGateway(v, s.address) })
	if err != nil {
		return err
	}

	s.gateway = netip.MustParseAddr(strings.TrimSpace(answer))

	if len(s.dns) == 0 {
		s.dns = []netip.Addr{s.gateway}
	}

	dns := make([]string, len(s.dns))
	for i, a := range s.dns {
		dns[i] = a.String()
	}

	if answer, err = p.askValid("Which DNS servers? (Comma-separated)", strings.Join(dns, ", "), checkAddrList); err != nil {
		return err
	}

	s.dns = nil
	for _, v := range splitList(answer) {
		s.dns = append(s.dns, netip.MustParseAddr(v))
	}

	return nil
}

func prefixString(p netip.Prefix) string {
	if !p.IsValid() {
		return ""
	}

	return p.String()
}

// firstHost is .1 of a prefix's network, the usual gateway.
func firstHost(p netip.Prefix) netip.Addr {
	return p.Masked().Addr().Next()
}

func checkHostPrefix(v string) error {
	p, err := netip.ParsePrefix(strings.TrimSpace(v))

	switch {
	case err != nil:
		return errors.New("Type the address with its prefix length, e.g. 192.168.1.20/24")
	case !p.Addr().Is4():
		return errors.New("Type an IPv4 address")
	case p.Bits() < 8 || p.Bits() > 30:
		return errors.New("The prefix length has to be from /8 to /30")
	case p.Addr() == p.Masked().Addr():
		return fmt.Errorf("%s is the address of the network itself. Type the machine's", p.Addr())
	}

	return nil
}

func checkGateway(v string, address netip.Prefix) error {
	a, err := netip.ParseAddr(strings.TrimSpace(v))

	switch {
	case err != nil:
		return errors.New("Type an IPv4 address, e.g. 192.168.1.1")
	case !address.Masked().Contains(a):
		return fmt.Errorf("%s is outside %s", a, address.Masked())
	case a == address.Addr():
		return errors.New("That's the machine's own address")
	}

	return nil
}

func checkAddrList(v string) error {
	list := splitList(v)
	if len(list) == 0 {
		return errors.New("Type at least one address")
	}

	for _, s := range list {
		if _, err := netip.ParseAddr(s); err != nil {
			return fmt.Errorf("%q isn't an IP address", s)
		}
	}

	return nil
}

// linkPatch is what a link has on one machine alone. Its kind is that of the document which
// makes the link, or LinkConfig.
type linkPatch struct {
	APIVersion   string        `yaml:"apiVersion"`
	Kind         string        `yaml:"kind"`
	Name         string        `yaml:"name"`
	HardwareAddr string        `yaml:"hardwareAddr,omitempty"`
	Addresses    []linkAddress `yaml:"addresses,omitempty"`
	Routes       []linkRoute   `yaml:"routes,omitempty"`
}

type linkAddress struct {
	Address string `yaml:"address"`
}

type linkRoute struct {
	Gateway string `yaml:"gateway"`
}

// staticPatches are the Talos documents for a static address: the link named by its MAC
// (link names differ between kernels and boards; the MAC doesn't), the address and
// default route on it, and the DNS servers. With any LinkConfig, Talos runs DHCP only on
// links with a DHCPv4Config.
func staticPatches(name string, s staticNet) ([]yaml.Node, error) {
	type selector struct {
		Match string `yaml:"match"`
	}

	type alias struct {
		APIVersion string   `yaml:"apiVersion"`
		Kind       string   `yaml:"kind"`
		Name       string   `yaml:"name"`
		Selector   selector `yaml:"selector"`
	}

	type dropped struct {
		APIVersion string `yaml:"apiVersion"`
		Kind       string `yaml:"kind"`
		Name       string `yaml:"name"`
		Patch      string `yaml:"$patch"`
	}

	type resolver struct {
		APIVersion  string        `yaml:"apiVersion"`
		Kind        string        `yaml:"kind"`
		Nameservers []linkAddress `yaml:"nameservers"`
	}

	nameservers := make([]linkAddress, len(s.dns))
	for i, a := range s.dns {
		nameservers[i] = linkAddress{a.String()}
	}

	linkName := s.linkName()

	var docs []any

	if s.alias == "" {
		docs = append(docs, alias{"v1alpha1", netconfig.LinkAliasKind, linkName, selector{fmt.Sprintf("mac(link.permanent_addr) == %q", s.mac)}})
	}

	link := linkPatch{
		APIVersion: "v1alpha1", Kind: cmp.Or(s.kind, netconfig.LinkKind), Name: linkName,
		Addresses: []linkAddress{{s.address.String()}}, Routes: []linkRoute{{s.gateway.String()}},
	}
	if s.kind == netconfig.BridgeKind {
		link.HardwareAddr = s.mac
	}

	docs = append(docs, link)

	if s.noDHCP {
		docs = append(docs, dropped{"v1alpha1", netconfig.DHCPv4Kind, linkName, "delete"})
	}

	if len(s.dns) > 0 {
		docs = append(docs, resolver{"v1alpha1", netconfig.ResolverKind, nameservers})
	}

	nodes := make([]yaml.Node, len(docs))

	for i, d := range docs {
		if err := nodes[i].Encode(d); err != nil {
			return nil, err
		}
	}

	nodes[0].HeadComment = fmt.Sprintf("%s's static address on %s (Talos doesn't run DHCP there), as well as its gateway\nand DNS servers, which you can change with thyra node address %s. Make sure to keep the\naddress out of your DHCP server's pool, or reserve it there.", name, linkName, name)

	return nodes, nil
}

// netPatch is what a document says of a link, or of the DNS servers.
type netPatch struct {
	linkPatch `yaml:",inline"`

	Links       []string      `yaml:"links"`  // a bridge's
	Parent      string        `yaml:"parent"` // a VLAN's
	Nameservers []linkAddress `yaml:"nameservers"`
	Selector    struct {
		Match string `yaml:"match"`
	} `yaml:"selector"`
	Patch string `yaml:"$patch"`
}

// isLink reports whether the document is one that a link's addresses go into.
func (d *netPatch) isLink() bool {
	return slices.Contains([]string{netconfig.LinkKind, netconfig.BridgeKind, netconfig.VLANKind, netconfig.BondKind}, d.Kind)
}

func readNetPatch(n *yaml.Node) netPatch {
	var d netPatch
	if err := n.Decode(&d); err != nil {
		return netPatch{} // some other document, with other fields under these names
	}

	return d
}

// patchNames are what patches are called: the kind and the name of a document, or the first
// key of a patch of v1alpha1.
func patchNames(patches []yaml.Node) []string {
	names := make([]string, len(patches))

	for i, p := range patches {
		d := readNetPatch(&p)
		if names[i] = strings.TrimSpace(d.Kind + " " + d.Name); names[i] == "" && len(p.Content) > 0 {
			names[i] = p.Content[0].Value
		}
	}

	return names
}

// replaces says whether a patch makes way for this static address: an earlier address on the
// same link, that link's name by MAC where the address brings its own, and the resolvers.
func (s *staticNet) replaces(n *yaml.Node) bool {
	d := readNetPatch(n)

	switch {
	case d.Kind == netconfig.LinkAliasKind:
		return s.alias == "" && d.Name == s.linkName() && strings.HasPrefix(d.Selector.Match, "mac(")
	case d.isLink():
		return d.Name == s.linkName() && (len(d.Addresses) > 0 || d.HardwareAddr != "")
	case d.Kind == netconfig.DHCPv4Kind:
		return d.Name == s.linkName() && d.Patch == "delete"
	}

	return d.Kind == netconfig.ResolverKind
}

// isPlain reports whether a patch that a static address replaces has no more to say than
// that, such as an MTU.
func isPlain(n *yaml.Node) bool {
	d := readNetPatch(n)

	for i := 0; i < len(n.Content); i += 2 {
		if !slices.Contains([]string{"apiVersion", "kind", "name", "selector", "hardwareAddr", "addresses", "routes", "nameservers", "$patch"}, n.Content[i].Value) {
			return false
		}
	}

	return len(d.Addresses) <= 1 && len(d.Routes) <= 1
}

// staticOf is the static address a Machine's patches give it, or nil: the one that Thyra
// reaches it at.
func staticOf(m *v1alpha1.Machine) *staticNet {
	if m == nil {
		return nil
	}

	var (
		s   *staticNet
		dns []netip.Addr
	)

	for i := range m.Spec.Patches {
		d := readNetPatch(&m.Spec.Patches[i])

		for _, a := range d.Addresses {
			if p, err := netip.ParsePrefix(a.Address); err == nil && d.isLink() && p.Addr().String() == m.Spec.Address {
				s = &staticNet{aliasName: d.Name, address: p}
			}
		}

		if s != nil && d.Name == s.aliasName {
			for _, r := range d.Routes {
				if gw, err := netip.ParseAddr(r.Gateway); err == nil && !s.gateway.IsValid() {
					s.gateway = gw
				}
			}
		}

		for _, a := range d.Nameservers {
			if ip, err := netip.ParseAddr(a.Address); err == nil {
				dns = append(dns, ip)
			}
		}
	}

	if s != nil {
		s.dns = dns
	}

	return s
}

// setMachineStatic writes a static address into a Machine file: its patches (in place of
// earlier ones for the same link) and spec.address.
func setMachineStatic(file, name string, s staticNet) error {
	patches, err := staticPatches(name, s)
	if err != nil {
		return err
	}

	return editMachine(file, func(spec, list *yaml.Node) {
		setScalar(spec, "address", s.address.Addr().String())

		list.Content = slices.DeleteFunc(list.Content, s.replaces)
		for i := range patches {
			list.Content = append(list.Content, &patches[i])
		}
	})
}

// editMachine changes the spec in a Machine file, and the list of patches there. The rest of
// the file, comments included, stays as it is.
func editMachine(file string, edit func(spec, patches *yaml.Node)) error {
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}

	if len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return fmt.Errorf("%s: want one Machine", file)
	}

	spec := mapValue(doc.Content[0], "spec")
	if spec == nil || spec.Kind != yaml.MappingNode {
		return fmt.Errorf("%s: no spec", file)
	}

	list := mapValue(spec, "patches")
	if list == nil {
		spec.Content = append(spec.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "patches"}, &yaml.Node{Kind: yaml.SequenceNode})
		list = spec.Content[len(spec.Content)-1]
	}

	edit(spec, list)

	var out bytes.Buffer

	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)

	if err := enc.Encode(&doc); err != nil {
		return err
	}

	if err := enc.Close(); err != nil {
		return err
	}

	return os.WriteFile(file, out.Bytes(), 0o644)
}

func mapValue(m *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}

	return nil
}

func setScalar(m *yaml.Node, key, value string) {
	if v := mapValue(m, key); v != nil {
		v.Kind, v.Tag, v.Value, v.Style = yaml.ScalarNode, "!!str", value, 0

		return
	}

	m.Content = append(m.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: key}, &yaml.Node{Kind: yaml.ScalarNode, Value: value})
}
