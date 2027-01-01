package bootstrap

import (
	"net/netip"
	"slices"
)

// linkDoc is a document for a link that every machine has. What's empty is left out of it.
type linkDoc struct {
	About, Kind, Name string
	// VLAN is a VLAN's ID, and Parent the link that carries it. Ports are those of a bridge.
	VLAN   int
	Parent string
	Ports  []string
	// Up turns on a link that nothing else does.
	Up bool
	// DefaultRoute is the link that keeps the default route, whatever DHCP says on this one.
	DefaultRoute string
	// Gateway is the one for IPv6.
	Gateway string
}

// common are the documents that every machine gets.
func (n *networks) common() []byte {
	if n == nil {
		return nil
	}

	data := struct {
		Links []linkDoc
		// Nodes are the subnets that Kubernetes picks a machine's addresses from, on the network Kube.
		Kube  string
		Nodes []string
		IPv6  bool
		// Pods and Services are only for a new cluster.
		Pods, Services []string
	}{Kube: n.kube.name, IPv6: n.v6 != nil}

	for i := range n.list {
		data.Links = append(data.Links, n.linkDocs(i)...)
	}

	both := func(four, six netip.Prefix) []string {
		if n.v6 == nil {
			return []string{four.String()}
		}

		return []string{four.String(), six.String()}
	}

	six := n.v6
	if six == nil {
		six = &ipv6{}
	}

	if n.several() || n.v6 != nil {
		data.Nodes = both(n.kube.subnet, hosts(six.machines))
	}

	if !n.running {
		data.Pods, data.Services = both(n.pods, six.pods), both(n.services, six.services)
	}

	return []byte(document("networks.yaml.tmpl", data))
}

// linkDocs are the documents for one of the networks. The first one says what it's for.
func (n *networks) linkDocs(i int) []linkDoc {
	x := n.list[i]
	first, about, gateway := i == 0, x.about(), ""

	if x == n.kube && n.v6 != nil {
		about += " and " + n.v6.machines.String()

		if n.v6.gateway.IsValid() {
			gateway = n.v6.gateway.String()
		}
	}

	var docs []linkDoc

	if x.vlan > 0 {
		docs = append(docs, linkDoc{Kind: "VLANConfig", Name: x.name, VLAN: x.vlan, Parent: x.parent})
	}

	carries := slices.ContainsFunc(n.list, func(other *clusterNetwork) bool { return other.parent == x.name })

	switch {
	case x.vms:
		docs = append(docs, linkDoc{Kind: "BridgeConfig", Name: x.link(), Ports: []string{x.name}})
	case x.vlan == 0 && !first && (x.machines() || carries):
		docs = append(docs, linkDoc{Kind: "LinkConfig", Name: x.name, Up: true})
	case first && gateway != "":
		docs = append(docs, linkDoc{Kind: "LinkConfig", Name: x.name})
	}

	// It's for the link that has the addresses, which is the last one so far.
	if gateway != "" {
		docs[len(docs)-1].Gateway = gateway
	}

	if x.dhcp {
		doc := linkDoc{Kind: "DHCPv4Config", Name: x.link()}
		if !first {
			doc.DefaultRoute = n.list[0].name
		}

		docs = append(docs, doc)
	}

	if len(docs) > 0 {
		docs[0].About = about
	}

	return docs
}
