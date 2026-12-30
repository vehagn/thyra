package bootstrap

import (
	"crypto/rand"
	"errors"
	"fmt"
	"net/netip"

	"github.com/vehagn/thyra/thyra/ui"
)

// ipv6 is what a cluster has of IPv6 next to its IPv4 (dual-stack). IPv4 comes first everywhere, so
// that Thyra, etcd, and the Kubernetes API stay there.
type ipv6 struct {
	machines, pods, services netip.Prefix
	gateway                  netip.Addr // the machines', if they have one
}

// machineBits is the prefix length of the machines' IPv6 subnet, and what each machine gets of the
// pods' one.
const machineBits = 64

// hostBits is the prefix length of the part of that subnet which the machines' own addresses are in. One
// that a machine makes up itself, when a router announces the subnet (SLAAC), is never there. That's how
// Kubernetes tells which of them to use.
const hostBits = 96

// private are the addresses that anyone can use on their own network (unique local addresses).
var private = netip.MustParsePrefix("fc00::/7")

// askIPv6 asks if a new cluster should have IPv6 as well, and its subnets for that.
func (n *networks) askIPv6(p *ui.Prompter) error {
	ui.Hint("The cluster can use IPv6 alongside IPv4, which is called dual-stack. Each machine and pod then gets an")
	ui.Hint("address of each kind, as well as the services that ask for it. It's a lot more work to add this later")

	if want, err := p.YesNo("Use IPv6 as well?", false); err != nil || !want {
		return err
	}

	own := randomSite()

	ui.Hint("You don't need IPv6 from your internet provider for this. We suggest private addresses, which start with")
	ui.Hint("%s. This is picked at random, so that they're different from those on other networks", own)

	var err error

	n.v6 = &ipv6{}
	if n.v6.machines, err = n.askIPv6Subnet(p, "Which IPv6 subnet should the machines have on "+n.kube.name+"?", within(own, 0x1, machineBits), machineBits, machineBits); err != nil {
		return err
	}

	if private.Contains(n.v6.machines.Addr()) {
		own = netip.PrefixFrom(n.v6.machines.Addr(), own.Bits()).Masked()
	}

	none := "Enter: none"

	ui.Hint("The machines only need a gateway to reach other networks over IPv6. Leave it out if you don't have one")

	gateway, err := p.AskValid("Which IPv6 gateway?", none, func(v string) error {
		if v == none {
			return nil
		}

		return checkHost(v, n.v6.machines, nil)
	})
	if err != nil {
		return err
	}

	if gateway != none {
		n.v6.gateway = netip.MustParseAddr(gateway)
	}

	if n.v6.pods, err = n.askIPv6Subnet(p, "Which IPv6 subnet should the pods use?", within(own, 0xf000, 56), 48, 62); err != nil {
		return err
	}

	n.v6.services, err = n.askIPv6Subnet(p, "Which IPv6 subnet should the services use?", within(own, 0xff00, 112), 108, 120)

	return err
}

// beside is an address in the machines' subnet that no machine has: their gateway, or else the last one.
func beside(w *waitingMachine, subnet netip.Prefix) netip.Addr {
	gateway := w.hw.lease.Gateway
	if s := w.static(); s != nil {
		gateway = s.Gateway
	}

	if gateway.IsValid() && subnet.Contains(gateway) {
		return gateway
	}

	return hostIn(subnet, netip.AddrFrom4([4]byte{255, 255, 255, 254}))
}

// randomSite is a private /48 that hardly anyone else has (RFC 4193).
func randomSite() netip.Prefix {
	a := [16]byte{0xfd}
	rand.Read(a[1:6]) //nolint:errcheck // never fails

	return netip.PrefixFrom(netip.AddrFrom16(a), 48)
}

// within is the subnet of a /48 with that number.
func within(site netip.Prefix, number uint16, bits int) netip.Prefix {
	a := site.Addr().As16()
	a[6], a[7] = byte(number>>8), byte(number)

	return netip.PrefixFrom(netip.AddrFrom16(a), bits)
}

// askIPv6Subnet asks for a subnet with def as the default, if it's free.
func (n *networks) askIPv6Subnet(p *ui.Prompter, question string, def netip.Prefix, shortest, longest int) (netip.Prefix, error) {
	check := func(v string) error { return n.checkIPv6Subnet(v, shortest, longest) }

	suggestion := def.String()
	if check(suggestion) != nil {
		suggestion = ""
	}

	answer, err := p.AskValid(question, suggestion, check)
	if err != nil {
		return netip.Prefix{}, err
	}

	return netip.MustParsePrefix(answer).Masked(), nil
}

// checkIPv6Subnet accepts an IPv6 subnet with a prefix length from shortest to longest, if it overlaps
// none of the others.
func (n *networks) checkIPv6Subnet(v string, shortest, longest int) error {
	s, err := netip.ParsePrefix(v)

	switch {
	case err != nil || !s.Addr().Is6() || s.Addr().Is4In6():
		return fmt.Errorf("Type an IPv6 subnet, e.g. fd12:3456:789a:1::/%d", longest)
	case !s.Addr().IsGlobalUnicast():
		return fmt.Errorf("%s isn't for addresses like these. Private ones start with fd", s)
	case shortest == longest && s.Bits() != longest:
		return fmt.Errorf("The prefix length has to be /%d", longest)
	case s.Bits() < shortest || s.Bits() > longest:
		return fmt.Errorf("The prefix length has to be from /%d to /%d", shortest, longest)
	}

	for _, x := range []struct {
		whose  string
		subnet netip.Prefix
	}{{"machines'", n.v6.machines}, {"pods'", n.v6.pods}, {"services'", n.v6.services}} {
		if x.subnet.IsValid() && x.subnet.Overlaps(s) {
			return fmt.Errorf("%s overlaps with the %s subnet, %s", s, x.whose, x.subnet)
		}
	}

	return nil
}

// hosts is the part of an IPv6 subnet that the machines' own addresses are in.
func hosts(subnet netip.Prefix) netip.Prefix {
	return netip.PrefixFrom(subnet.Addr(), max(subnet.Bits(), hostBits)).Masked()
}

// hostIn6 is the address in an IPv6 subnet that reads like the end of a: fd00::11 for 192.0.2.11.
func hostIn6(subnet netip.Prefix, a netip.Prefix) (netip.Addr, error) {
	b := a.Addr().As4()

	end := fmt.Sprintf("::%d", b[3])
	if a.Bits() < 24 { // others may have the same last number
		end = fmt.Sprintf("::%d:%d", b[2], b[3])
	}

	host, net := netip.MustParseAddr(end).As16(), subnet.Masked().Addr().As16()
	for i := range net {
		net[i] |= host[i]
	}

	out := netip.AddrFrom16(net)
	if !subnet.Contains(out) {
		return out, errors.New("no room")
	}

	return out, nil
}
