// Package netdocs is the network in a machine's documents: its links, and its address on them.
//
// It reads and writes the Talos documents, and asks for a static address. Which network a cluster
// should have is settled in package bootstrap.
package netdocs

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	netconfig "github.com/siderolabs/talos/pkg/machinery/config/types/network"
	"github.com/siderolabs/talos/pkg/machinery/nethelpers"
	"github.com/siderolabs/talos/pkg/machinery/resources/network"
	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/internal/clusterdir"
	"github.com/vehagn/thyra/thyra/internal/yamldoc"
	"github.com/vehagn/thyra/thyra/ui"
)

// DefaultLink is the alias Thyra gives the link a machine's static address is on.
const DefaultLink = "lan"

// Lease is what a machine got by DHCP on the link it reached Thyra from.
type Lease struct {
	Link    string
	Alias   string // the name a LinkAliasConfig gave the link, if any
	Kind    string // of the document that makes the link, if it is a bridge, VLAN or bond
	MAC     string
	Address netip.Prefix
	Gateway netip.Addr
	DNS     []netip.Addr
}

// Static is a machine's static address, and the gateway and DNS servers it uses.
type Static struct {
	// Alias is the link's name of your own (common/links.yaml), or the name of the bridge,
	// VLAN or bond that a document of this kind makes; empty: the address's patches name it
	// themselves, AliasName by MAC.
	Alias     string
	AliasName string
	Kind      string
	MAC       string
	Address   netip.Prefix
	Gateway   netip.Addr
	DNS       []netip.Addr
	// NoDHCP: every machine gets a DHCPv4Config for that link, and this one goes without.
	NoDHCP bool
}

// LinkName is the name its patches use for the link.
func (s *Static) LinkName() string { return cmp.Or(s.Alias, s.AliasName, DefaultLink) }

// ReadLease finds the link that holds ip, its MAC, the address's prefix, the default
// gateway out of that link and the DNS servers the machine uses.
func ReadLease(ctx context.Context, st state.State, ip netip.Addr) (Lease, error) {
	addrs, err := safe.StateListAll[*network.AddressStatus](ctx, st)
	if err != nil {
		return Lease{}, fmt.Errorf("couldn't read its addresses: %w", err)
	}

	var l Lease

	for a := range addrs.All() {
		if a.TypedSpec().Address.Addr() == ip {
			l.Link, l.Address = a.TypedSpec().LinkName, a.TypedSpec().Address
		}
	}

	if l.Link == "" {
		return Lease{}, fmt.Errorf("none of its network ports has the address %s", ip)
	}

	link, err := safe.StateGetByID[*network.LinkStatus](ctx, st, l.Link)
	if err != nil {
		return Lease{}, fmt.Errorf("couldn't read its network port %s: %w", l.Link, err)
	}

	l.Alias = link.TypedSpec().Alias

	if l.Kind = madeBy[link.TypedSpec().Kind]; l.Kind != "" {
		l.Alias = l.Link
	}

	l.MAC = MACString(link.TypedSpec().PermanentAddr)
	if l.MAC == "" {
		l.MAC = MACString(link.TypedSpec().HardwareAddr)
	}

	if routes, err := safe.StateListAll[*network.RouteStatus](ctx, st); err == nil {
		best := uint32(0)

		for r := range routes.All() {
			s := r.TypedSpec()
			if s.Family != nethelpers.FamilyInet4 || s.Destination.Bits() > 0 || !s.Gateway.IsValid() || s.OutLinkName != l.Link {
				continue
			}

			if !l.Gateway.IsValid() || s.Priority < best {
				l.Gateway, best = s.Gateway, s.Priority
			}
		}
	}

	if r, err := safe.StateGetByID[*network.ResolverStatus](ctx, st, network.ResolverID); err == nil {
		for _, a := range r.TypedSpec().DNSServers { //nolint:staticcheck // still filled in
			if a.Is4() {
				l.DNS = append(l.DNS, a)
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

// MACString is a MAC address as text; empty if the link has none.
func MACString(a nethelpers.HardwareAddr) string {
	if len(a) == 0 || bytes.Equal(a, make([]byte, len(a))) {
		return ""
	}

	return a.String()
}

// AskStatic asks a machine's static address, gateway and DNS servers: the defaults are
// what DHCP gave it, else the answers for the machine before (prev).
func AskStatic(p *ui.Prompter, name string, l Lease, prev *Static) (Static, error) {
	s := Static{Alias: l.Alias, Kind: l.Kind, MAC: l.MAC, Address: l.Address, Gateway: l.Gateway, DNS: l.DNS}

	if prev != nil {
		if !s.Gateway.IsValid() {
			s.Gateway = prev.Gateway
		}

		if len(s.DNS) == 0 {
			s.DNS = prev.DNS
		}
	}

	where := ""
	if l.Link != "" {
		where = fmt.Sprintf(" (On %s, with prefix length)", cmp.Or(l.Alias, l.Link))
	}

	answer, err := p.AskValid(fmt.Sprintf("Which address should %s have?%s", name, where), PrefixString(s.Address), checkHostPrefix)
	if err != nil {
		return s, err
	}

	s.Address = netip.MustParsePrefix(strings.TrimSpace(answer))

	return s, s.AskGateway(p)
}

// AskGateway asks the gateway and DNS servers that go with the address.
func (s *Static) AskGateway(p *ui.Prompter) error {
	if !s.Gateway.IsValid() || !s.Address.Masked().Contains(s.Gateway) {
		s.Gateway = firstHost(s.Address)
	}

	answer, err := p.AskValid("Which gateway?", s.Gateway.String(), func(v string) error { return checkGateway(v, s.Address) })
	if err != nil {
		return err
	}

	s.Gateway = netip.MustParseAddr(strings.TrimSpace(answer))

	if len(s.DNS) == 0 {
		s.DNS = []netip.Addr{s.Gateway}
	}

	dns := make([]string, len(s.DNS))
	for i, a := range s.DNS {
		dns[i] = a.String()
	}

	if answer, err = p.AskValid("Which DNS servers? (Comma-separated)", strings.Join(dns, ", "), CheckAddrList); err != nil {
		return err
	}

	s.DNS = nil
	for _, v := range ui.SplitList(answer) {
		s.DNS = append(s.DNS, netip.MustParseAddr(v))
	}

	return nil
}

// PrefixString is an address with its prefix length as text; empty if there is none.
func PrefixString(p netip.Prefix) string {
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

// CheckAddrList checks a comma-separated list of IP addresses that someone typed.
func CheckAddrList(v string) error {
	list := ui.SplitList(v)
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

// LinkPatch is what a link has on one machine alone. Its kind is that of the document which
// makes the link, or LinkConfig.
type LinkPatch struct {
	APIVersion   string        `yaml:"apiVersion"`
	Kind         string        `yaml:"kind"`
	Name         string        `yaml:"name"`
	HardwareAddr string        `yaml:"hardwareAddr,omitempty"`
	Addresses    []LinkAddress `yaml:"addresses,omitempty"`
	Routes       []linkRoute   `yaml:"routes,omitempty"`
}

// LinkAddress is an address in a document: a link's with its prefix length, or a DNS server's.
type LinkAddress struct {
	Address string `yaml:"address"`
}

type linkRoute struct {
	Gateway string `yaml:"gateway"`
}

// Families reports which kinds of address the link has here.
func (p *LinkPatch) Families() (four, six bool) {
	for _, a := range p.Addresses {
		if x, err := netip.ParsePrefix(a.Address); err == nil {
			four, six = four || x.Addr().Is4(), six || x.Addr().Is6()
		}
	}

	return four, six
}

// Gateways are those that the link's routes go through.
func (p *LinkPatch) Gateways() (out []netip.Addr) {
	for _, r := range p.Routes {
		if a, err := netip.ParseAddr(r.Gateway); err == nil {
			out = append(out, a)
		}
	}

	return out
}

// StaticPatches are the Talos documents for a static address: the link named by its MAC
// (link names differ between kernels and boards; the MAC doesn't), the address and
// default route on it, and the DNS servers. With any LinkConfig, Talos runs DHCP only on
// links with a DHCPv4Config.
func StaticPatches(name string, s Static) ([]yaml.Node, error) {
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
		Nameservers []LinkAddress `yaml:"nameservers"`
	}

	nameservers := make([]LinkAddress, len(s.DNS))
	for i, a := range s.DNS {
		nameservers[i] = LinkAddress{a.String()}
	}

	linkName := s.LinkName()

	var docs []any

	if s.Alias == "" {
		docs = append(docs, alias{"v1alpha1", netconfig.LinkAliasKind, linkName, selector{fmt.Sprintf("mac(link.permanent_addr) == %q", s.MAC)}})
	}

	link := LinkPatch{
		APIVersion: "v1alpha1", Kind: cmp.Or(s.Kind, netconfig.LinkKind), Name: linkName,
		Addresses: []LinkAddress{{s.Address.String()}}, Routes: []linkRoute{{s.Gateway.String()}},
	}
	if s.Kind == netconfig.BridgeKind {
		link.HardwareAddr = s.MAC
	}

	docs = append(docs, link)

	if s.NoDHCP {
		docs = append(docs, dropped{"v1alpha1", netconfig.DHCPv4Kind, linkName, "delete"})
	}

	if len(s.DNS) > 0 {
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

// Doc is what a document says of a link, or of the DNS servers.
type Doc struct {
	LinkPatch `yaml:",inline"`

	Links       []string      `yaml:"links"`  // a bridge's
	Parent      string        `yaml:"parent"` // a VLAN's
	Nameservers []LinkAddress `yaml:"nameservers"`
	Selector    struct {
		Match string `yaml:"match"`
	} `yaml:"selector"`
	Patch string `yaml:"$patch"`
}

// IsLink reports whether the document is one that a link's addresses go into.
func (d *Doc) IsLink() bool {
	return slices.Contains([]string{netconfig.LinkKind, netconfig.BridgeKind, netconfig.VLANKind, netconfig.BondKind}, d.Kind)
}

// ReadDoc reads a document for what it says of the network. Any other document reads as empty.
func ReadDoc(n *yaml.Node) Doc {
	var d Doc
	if err := n.Decode(&d); err != nil {
		return Doc{} // some other document, with other fields under these names
	}

	return d
}

// Replaces says whether a patch makes way for this static address: an earlier address on the
// same link, that link's name by MAC where the address brings its own, and the resolvers. An
// IPv6 address that the machine has as well stays.
func (s *Static) Replaces(n *yaml.Node) bool {
	d := ReadDoc(n)

	switch {
	case d.Kind == netconfig.LinkAliasKind:
		return s.Alias == "" && d.Name == s.LinkName() && strings.HasPrefix(d.Selector.Match, "mac(")
	case d.IsLink():
		four, six := d.Families()

		return d.Name == s.LinkName() && (four || !six && (len(d.Addresses) > 0 || d.HardwareAddr != ""))
	case d.Kind == netconfig.DHCPv4Kind:
		return d.Name == s.LinkName() && d.Patch == "delete"
	}

	return d.Kind == netconfig.ResolverKind
}

// IsPlain reports whether a patch that a static address replaces has no more to say than
// that, such as an MTU.
func IsPlain(n *yaml.Node) bool {
	d := ReadDoc(n)

	for i := 0; i < len(n.Content); i += 2 {
		if !slices.Contains([]string{"apiVersion", "kind", "name", "selector", "hardwareAddr", "addresses", "routes", "nameservers", "$patch"}, n.Content[i].Value) {
			return false
		}
	}

	return len(d.Addresses) <= 1 && len(d.Routes) <= 1
}

// StaticOf is the static address a Machine's patches give it, or nil: the one that Thyra
// reaches it at.
func StaticOf(m *v1alpha1.Machine) *Static {
	if m == nil {
		return nil
	}

	var (
		s   *Static
		dns []netip.Addr
	)

	for i := range m.Spec.Patches {
		d := ReadDoc(&m.Spec.Patches[i])

		for _, a := range d.Addresses {
			if p, err := netip.ParsePrefix(a.Address); err == nil && d.IsLink() && p.Addr().String() == m.Spec.Address {
				s = &Static{AliasName: d.Name, Address: p}
			}
		}

		if s != nil && d.Name == s.AliasName {
			for _, gw := range d.Gateways() {
				if !s.Gateway.IsValid() && gw.Is4() == s.Address.Addr().Is4() {
					s.Gateway = gw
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
		s.DNS = dns
	}

	return s
}

// SetStatic writes a static address into a Machine file: its patches (in place of
// earlier ones for the same link) and spec.address.
func SetStatic(file, name string, s Static) error {
	patches, err := StaticPatches(name, s)
	if err != nil {
		return err
	}

	return clusterdir.EditMachine(file, func(spec, list *yaml.Node) {
		yamldoc.Set(spec, "address", s.Address.Addr().String())

		list.Content = slices.DeleteFunc(list.Content, s.Replaces)
		for i := range patches {
			list.Content = append(list.Content, &patches[i])
		}
	})
}

// PatchNames are what patches are called: the kind and the name of a document, or the first
// key of a patch of v1alpha1.
func PatchNames(patches []yaml.Node) []string {
	names := make([]string, len(patches))

	for i, p := range patches {
		d := ReadDoc(&p)
		if names[i] = strings.TrimSpace(d.Kind + " " + d.Name); names[i] == "" && len(p.Content) > 0 {
			names[i] = p.Content[0].Value
		}
	}

	return names
}
