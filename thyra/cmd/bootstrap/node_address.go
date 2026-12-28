package bootstrap

import (
	"context"
	"fmt"
	"net/netip"
	"time"

	flag "github.com/spf13/pflag"

	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/git"
	"github.com/vehagn/thyra/thyra/netdocs"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// NodeAddressUsage is the help of thyra node address.
const NodeAddressUsage = `usage: thyra node address <name> [--gateway <ip>] [--dns <ip,...>]

Make the address that a machine in the cluster has a static one. We write it into the machine's
file, together with its gateway and DNS servers. Next, commit that and run thyra sync, which
changes the network without a reboot.

The machine keeps its address, since etcd and Cilium find it there. To give it another one, take
it out with thyra node remove, and add it again with thyra node add.`

// CmdNodeAddress makes the address of a machine already in the cluster a static one: it reads
// what DHCP gave it over the Talos API, asks, and writes the Talos documents into its
// Machine, for a commit and thyra sync to apply (no reboot).
func CmdNodeAddress(fs *flag.FlagSet) cli.RunIn {
	gateway := fs.String("gateway", "", "its gateway (default: the one DHCP gave it)")
	dns := fs.String("dns", "", "its DNS servers, comma-separated (default: the ones DHCP gave it)")
	yes := fs.Bool("yes", false, "don't ask, and use the flags, or else what DHCP gave it")

	return func(ctx context.Context, w *workspace.Workspace, pos []string) error {
		if len(pos) != 1 {
			return cli.WhichMachine(NodeAddressUsage)
		}

		name := pos[0]

		inv, err := render.LoadInventory(w.ClusterDir())
		if err != nil {
			return err
		}

		m, ok := inv.Machine(name)
		if !ok {
			return cli.UnknownMachine(name, w.Path()+"/machines", cli.MachineNames())
		}

		ip, err := netip.ParseAddr(m.Address)
		if err != nil {
			return fmt.Errorf("we need an IP address to reach %s at, and spec.address is %q", name, m.Address)
		}

		l, err := installedLease(ctx, w, m, ip)
		if err != nil {
			return fmt.Errorf("couldn't read %s's network over the Talos API: %w", name, err)
		}

		if *gateway != "" {
			if l.Gateway, err = netip.ParseAddr(*gateway); err != nil {
				return fmt.Errorf("--gateway: %w", err)
			}
		}

		if *dns != "" {
			if err := netdocs.CheckAddrList(*dns); err != nil {
				return fmt.Errorf("--dns: %w", err)
			}

			l.DNS = nil
			for _, v := range ui.SplitList(*dns) {
				l.DNS = append(l.DNS, netip.MustParseAddr(v))
			}
		}

		ui.Section("Static address for %s", name)
		ui.Hint("It has %s on %s (%s) now, with gateway %s", netdocs.PrefixString(l.Address), l.Link, l.MAC, l.Gateway)

		docs, err := netdocs.ReadLinks(w.ClusterDir(), nil)
		if err != nil {
			return err
		}

		s := netdocs.Static{Alias: l.Alias, Kind: l.Kind, MAC: l.MAC, Address: l.Address, Gateway: l.Gateway, DNS: l.DNS, NoDHCP: docs.DHCP(l.Alias)}
		if err := s.AskGateway(ui.NewPrompter(*yes)); err != nil {
			return err
		}

		file := w.ClusterDir(render.MachinesFolder, name+".yaml")
		if err := netdocs.SetStatic(file, name, s); err != nil {
			return err
		}

		ui.Item(w.Path(render.MachinesFolder, name+".yaml"), fmt.Sprintf("%s on the link with MAC %s, gateway %s", s.Address, s.MAC, s.Gateway))

		ui.Box("Next",
			"Take a look at it, then commit and apply it with",
			"  `git commit -am \""+git.CommitMessage(inv.Cluster.Name, "chore", "give "+name+" a static address")+"\"`",
			"  `thyra sync`",
			"The machine doesn't reboot. It tries the new network first, and goes back to",
			"the old one if Thyra can't reach it there.")

		return nil
	}
}

// installedLease reads the lease of an installed machine, with the cluster's own
// certificates.
func installedLease(ctx context.Context, w *workspace.Workspace, m render.Machine, ip netip.Addr) (netdocs.Lease, error) {
	bundle, err := w.Bundle()
	if err != nil {
		return netdocs.Lease{}, err
	}

	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	c, ctx, err := rollout.AdminTalos(ctx, bundle, m)
	if err != nil {
		return netdocs.Lease{}, err
	}
	defer c.Close()

	return netdocs.ReadLease(ctx, c.State(), ip)
}
