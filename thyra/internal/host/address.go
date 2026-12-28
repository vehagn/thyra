// Package host is the computer that Thyra runs on: its addresses, its free ports, and keeping it awake.
package host

import (
	"net"
	"slices"
	"strings"
)

// Address is this machine's address on the network that leads to the internet: the
// address machines on the same network reach it at, as a guess for Thyra's URL. When
// that way out is a tunnel (a VPN), it is the address on a local network instead, as
// machines being set up are on the LAN, not on the VPN.
func Address() string {
	route := "127.0.0.1"

	if conn, err := net.Dial("udp", "192.0.2.1:9"); err == nil {
		route = conn.LocalAddr().(*net.UDPAddr).IP.String()
		conn.Close()
	}

	addrs := addresses()

	for _, a := range addrs {
		if a.ip == route && !a.tunnel {
			return route
		}
	}

	for _, a := range addrs {
		if !a.tunnel {
			return a.ip
		}
	}

	return route
}

// address is one of this machine's IPv4 addresses, and its interface.
type address struct {
	ip, iface string
	// tunnel: a VPN or other point-to-point link, which machines on the LAN don't reach.
	tunnel bool
}

// tunnelNames are the interface names of VPNs and overlay networks.
var tunnelNames = []string{"utun", "tun", "tap", "wg", "tailscale", "ppp", "ipsec", "zt", "gpd", "nordlynx"}

// virtualNames are the bridges of container and VM engines on this machine.
var virtualNames = []string{"docker", "br-", "veth", "virbr", "vmnet", "podman", "cni", "flannel", "cilium", "bridge", "vboxnet", "lima"}

// addresses are this machine's IPv4 addresses that other machines could reach it at:
// up, not loopback, not a container or VM bridge; tunnels marked.
func addresses() []address {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}

	var out []address

	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 ||
			slices.ContainsFunc(virtualNames, func(p string) bool { return strings.HasPrefix(ifc.Name, p) }) {
			continue
		}

		tunnel := ifc.Flags&net.FlagPointToPoint != 0 ||
			slices.ContainsFunc(tunnelNames, func(p string) bool { return strings.HasPrefix(ifc.Name, p) })

		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok || ipn.IP.To4() == nil || ipn.IP.IsLinkLocalUnicast() {
				continue
			}

			out = append(out, address{ip: ipn.IP.String(), iface: ifc.Name, tunnel: tunnel})
		}
	}

	return out
}

// DescribeAddresses lists this machine's addresses for a person choosing one.
func DescribeAddresses() string {
	var parts []string

	for _, a := range addresses() {
		d := a.ip + " (" + a.iface
		if a.tunnel {
			d += ", which is a tunnel, e.g. a VPN, that machines on your LAN can't reach"
		}

		parts = append(parts, d+")")
	}

	return strings.Join(parts, ", ")
}

// IsLocal reports whether host is one of this machine's addresses.
func IsLocal(host string) bool {
	if host == "localhost" || host == Address() {
		return true
	}

	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}

	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.String() == host {
			return true
		}
	}

	return false
}
