package main

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"

	netconfig "github.com/siderolabs/talos/pkg/machinery/config/types/network"
	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/hardware"
)

// linkDocs are the documents for links that every machine gets, from common/: bridges, VLANs,
// and where DHCP runs.
type linkDocs []netPatch

// readLinkDocs reads them, and those in more, which isn't a file there yet.
func readLinkDocs(dir string, more []byte) (linkDocs, error) {
	files, err := filepath.Glob(filepath.Join(dir, "common", "*.yaml"))
	if err != nil {
		return nil, err
	}

	docs, err := decodeLinkDocs(more)

	for _, f := range files {
		data, readErr := os.ReadFile(f)
		if readErr != nil {
			return nil, readErr
		}

		in, decodeErr := decodeLinkDocs(data)
		if decodeErr != nil {
			return nil, fmt.Errorf("%s: %w", f, decodeErr)
		}

		docs = append(docs, in...)
	}

	return docs, err
}

func decodeLinkDocs(data []byte) (docs linkDocs, err error) {
	for dec := yaml.NewDecoder(bytes.NewReader(data)); ; {
		var n yaml.Node
		if err := dec.Decode(&n); err != nil {
			if errors.Is(err, io.EOF) {
				err = nil
			}

			return docs, err
		}

		if d := readNetPatch(&n); d.Patch == "" && (d.isLink() || d.Kind == netconfig.DHCPv4Kind) {
			docs = append(docs, d)
		}
	}
}

// find is the document that a link's addresses go into, or nil.
func (docs linkDocs) find(link string) *netPatch {
	for i := range docs {
		if docs[i].Name == link && docs[i].isLink() {
			return &docs[i]
		}
	}

	return nil
}

// kind is the kind of that document.
func (docs linkDocs) kind(link string) string {
	if d := docs.find(link); d != nil {
		return d.Kind
	}

	return netconfig.LinkKind
}

// dhcp reports whether Talos runs DHCP on a link.
func (docs linkDocs) dhcp(link string) bool {
	return slices.ContainsFunc(docs, func(d netPatch) bool { return d.Name == link && d.Kind == netconfig.DHCPv4Kind })
}

// over is the bridge or bond that a link is part of, which then has its addresses, or else the
// link itself.
func (docs linkDocs) over(link string) string {
	for _, d := range docs {
		if slices.Contains(d.Links, link) {
			return d.Name
		}
	}

	return link
}

// under is the link of the machine's own beneath a bridge, a VLAN or both.
func (docs linkDocs) under(link string) string {
	for range 3 {
		switch d := docs.find(link); {
		case d == nil:
		case len(d.Links) > 0:
			link = d.Links[0]
		case d.Parent != "":
			link = d.Parent
		}
	}

	return link
}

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
// machines/, and the ones settled in this run.
func (b *bootstrapper) subnets(settled []*waitingMachine) (map[string]*others, error) {
	out := map[string]*others{}

	note := func(name, address string, p *yaml.Node) {
		d := readNetPatch(p)

		for _, a := range d.Addresses {
			x, err := netip.ParsePrefix(a.Address)
			if err != nil || !d.isLink() || !x.Addr().Is4() || x.Addr().String() == address {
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
				return nil, fmt.Errorf("%s: %w", p.Name, err)
			}

			note(m.Name, m.Address, &n)
		}
	}

	for _, o := range settled {
		m, err := o.machine()
		if err != nil {
			return nil, err
		}

		for i := range m.Spec.Patches {
			note(o.name(), m.Spec.Address, &m.Spec.Patches[i])
		}
	}

	return out, nil
}

// ownLinks settles what a machine has to itself on the links that common/ sets up: an address
// on each where the other machines have one, or nets gives them one, and on a bridge that
// has an address the MAC of its card. Without that, the bridge would take the one of a VM that
// joins it, and lose its lease.
func (b *bootstrapper) ownLinks(w *waitingMachine, settled []*waitingMachine, nets *networks) error {
	docs, err := readLinkDocs(b.w.ClusterDir(), nets.common())
	if err != nil || w.hw.lease.link == "" {
		return err
	}

	subnets, err := b.subnets(settled)
	if err != nil {
		return err
	}

	main := docs.over(cmp.Or(w.hw.aliases[w.hw.lease.link], w.hw.lease.link))
	mac := func(link string) string {
		if l := w.hw.linkCalled(docs.under(link)); l != nil {
			return l.PermanentAddr
		}

		return ""
	}

	w.hw.links = nil
	if nets != nil { // which may not be the ones of the last run
		w.tried = nil
	}

	if w.hw.static == nil {
		if err := w.moveLan(docs, main); err != nil {
			return err
		}
	}

	if s := w.hw.static; s != nil {
		if kind := docs.kind(main); kind != netconfig.LinkKind {
			s.alias, s.kind, s.mac = main, kind, cmp.Or(mac(main), s.mac)
		}

		s.noDHCP = docs.dhcp(main)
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
		if err := b.askLostSubnets(docs, main, subnets); err != nil {
			return err
		}
	}

	links := []string{main}
	for _, d := range docs {
		links = append(links, d.Name)
	}

	links = append(links, slices.Sorted(maps.Keys(subnets))...)

	for i, link := range links {
		subnet := subnets[link]
		if slices.Index(links, link) < i || subnet == nil && link != main && !docs.dhcp(link) {
			continue // it had its turn, or has no address
		}

		own := linkPatch{APIVersion: "v1alpha1", Kind: docs.kind(link), Name: link}
		has := linkPatch{}

		for i := range m.Spec.Patches {
			if d := readNetPatch(&m.Spec.Patches[i]); d.isLink() && d.Name == link {
				has.HardwareAddr = cmp.Or(has.HardwareAddr, d.HardwareAddr)
				has.Addresses = append(has.Addresses, d.Addresses...)
			}
		}

		if own.Kind == netconfig.BridgeKind && has.HardwareAddr == "" {
			own.HardwareAddr = mac(link)
		}

		if subnet != nil && len(has.Addresses) == 0 {
			if mac(link) == "" {
				warnf("%s doesn't have a network port %s, so it doesn't get an address in %s", w.name(), docs.under(link), subnet.subnet)

				continue
			}

			a, err := b.askOwnAddress(w, link, subnet)
			if err != nil {
				return err
			}

			own.Addresses = []linkAddress{{netip.PrefixFrom(a, subnet.subnet.Bits()).String()}}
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

// moveLan has what a machine's own documents say of its main address written anew, where
// common/ makes something else of the network by now. A static address goes to the bridge over
// its port, or without the DHCP that other machines use there. DHCP goes to the bridge with the
// document that every machine gets.
func (w *waitingMachine) moveLan(docs linkDocs, main string) error {
	var ports []string // of the bridge
	if d := docs.find(main); d != nil {
		ports = d.Links
	}

	s := w.static()
	if s != nil {
		moved := len(ports) == 0 || s.aliasName == main
		noDHCP := slices.ContainsFunc(w.patches(), func(p yaml.Node) bool {
			d := readNetPatch(&p)

			return d.Kind == netconfig.DHCPv4Kind && d.Name == main && d.Patch == "delete"
		})

		if moved && (noDHCP || !docs.dhcp(main)) {
			return nil
		}

		s.alias, s.mac, s.dns = s.aliasName, w.hw.lease.mac, nil // its DNS servers stay as they are
	}

	rest := []yaml.Node{}

	for _, p := range w.patches() {
		d := readNetPatch(&p)
		moves := d.Kind == netconfig.DHCPv4Kind && slices.Contains(ports, d.Name) || s != nil && s.replaces(&p) && d.Kind != netconfig.ResolverKind

		switch {
		case !moves:
			rest = append(rest, p)
		case !isPlain(&p) || len(d.Addresses) > 0 && d.Addresses[0].Address != s.address.String():
			return fmt.Errorf("%s has a %s for %s with more in it than we know how to move. Set up the networks by hand (see https://github.com/vehagn/thyra/blob/main/docs/networks-and-disks.md#networks-vlans-bridges-for-vms-and-subnets)", w.name(), d.Kind, d.Name)
		}
	}

	if s != nil {
		s.alias = main
	}

	w.hw.static, w.hw.before = s, rest

	return nil
}

// askOwnAddress asks a machine's address on a link, with the host part of its main one as the
// default.
func (b *bootstrapper) askOwnAddress(w *waitingMachine, link string, o *others) (netip.Addr, error) {
	check := func(v string) error { return checkHost(v, o.subnet, o.names) }

	def := hostIn(o.subnet, w.main().Addr()).String()
	if check(def) != nil {
		def = ""
	}

	v, err := b.p.askValid(fmt.Sprintf("Which address should %s have on %s?", w.name(), strings.TrimPrefix(link, bridgePrefix)), def, check)
	if err != nil {
		return netip.Addr{}, err
	}

	return netip.ParseAddr(v)
}

// checkHost accepts an address of a host in subnet that none of taken has.
func checkHost(v string, subnet netip.Prefix, taken map[netip.Addr]string) error {
	a, err := netip.ParseAddr(v)

	switch {
	case err != nil || !a.Is4():
		return fmt.Errorf("Type an address in %s, e.g. %s", subnet, hostIn(subnet, netip.MustParseAddr("0.0.0.11")))
	case !subnet.Contains(a):
		return fmt.Errorf("%s is outside %s", a, subnet)
	case a == hostIn(subnet, netip.IPv4Unspecified()) || a == hostIn(subnet, netip.AddrFrom4([4]byte{255, 255, 255, 255})):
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
func (b *bootstrapper) askLostSubnets(docs linkDocs, main string, subnets map[string]*others) error {
	const none = "Enter: none"

	for _, d := range docs {
		if !d.isLink() || d.Name == main || len(d.Addresses) > 0 || docs.dhcp(d.Name) || docs.over(d.Name) != d.Name {
			continue
		}

		v, err := b.p.askValid("Which subnet do the machines use on "+d.Name+"? (If they have addresses there)", none, func(v string) error {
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
