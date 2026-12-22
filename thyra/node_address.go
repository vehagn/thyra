package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/netip"
	"path/filepath"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"

	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/workspace"
)

const nodeAddressUsage = `usage: thyra node address <name> [<address>/<prefix length>] [--gateway <ip>] [--dns <ip,...>]

Give a machine in the cluster a static address. We suggest what it has from DHCP, and write what
you choose into its file. Next, commit that and run thyra sync, which changes the network
without a reboot.`

// cmdNodeAddress gives a machine already in the cluster a static address: it reads what
// DHCP gave it over the Talos API, asks, and writes the Talos documents into its Machine,
// for a commit and thyra sync to apply (no reboot).
func cmdNodeAddress(args []string) error {
	fs := flag.NewFlagSet("node address", flag.ContinueOnError)
	gateway := fs.String("gateway", "", "its gateway (default: the one DHCP gave it)")
	dns := fs.String("dns", "", "its DNS servers, comma-separated (default: the ones DHCP gave it)")
	yes := fs.Bool("yes", false, "don't ask, and take the arguments, or else what DHCP gave it")

	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}

	if len(pos) < 1 || len(pos) > 2 {
		return errors.New(nodeAddressUsage)
	}

	name := pos[0]

	w, err := needWorkspace()
	if err != nil {
		return err
	}

	inv, err := render.LoadInventory(w.ClusterDir())
	if err != nil {
		return err
	}

	m, ok := inv.Machine(name)
	if !ok {
		return fmt.Errorf("there's no machine %s in %s/machines", name, w.Path())
	}

	ip, err := netip.ParseAddr(m.Address)
	if err != nil {
		return fmt.Errorf("we need an IP address to reach %s at, and spec.address is %q", name, m.Address)
	}

	ctx, stop := signalContext()
	defer stop()

	l, err := installedLease(ctx, w, m, ip)
	if err != nil {
		return fmt.Errorf("couldn't read %s's network over the Talos API: %w", name, err)
	}

	if len(pos) == 2 {
		if err := checkHostPrefix(pos[1]); err != nil {
			return err
		}

		l.address = netip.MustParsePrefix(pos[1])
	}

	if *gateway != "" {
		if l.gateway, err = netip.ParseAddr(*gateway); err != nil {
			return fmt.Errorf("--gateway: %w", err)
		}
	}

	if *dns != "" {
		if err := checkAddrList(*dns); err != nil {
			return fmt.Errorf("--dns: %w", err)
		}

		l.dns = nil
		for _, v := range splitList(*dns) {
			l.dns = append(l.dns, netip.MustParseAddr(v))
		}
	}

	section("Static address for %s", name)
	hintf("It has %s on %s (%s) now, with gateway %s", prefixString(l.address), l.link, l.mac, l.gateway)

	s, err := askStatic(newPrompter(*yes), name, l, nil)
	if err != nil {
		return err
	}

	file := filepath.Join(w.ClusterDir(), render.MachinesFolder, name+".yaml")
	if err := setMachineStatic(file, name, s); err != nil {
		return err
	}

	item(filepath.Join(w.Path(), render.MachinesFolder, name+".yaml"), fmt.Sprintf("%s on the link with MAC %s, gateway %s", s.address, s.mac, s.gateway))

	if s.address.Addr() != ip && inv.Cluster.Endpoint != "" {
		warnf("%s moves away from %s. If the endpoint in cluster.yaml (%s) uses that address, change it in the same commit", name, ip, inv.Cluster.Endpoint)
	}

	box("Next",
		"Take a look at it, then commit and apply it with",
		"  `git commit -am \""+commitMessage(inv, "chore", "give "+name+" a static address")+"\"`",
		"  `thyra sync`",
		"The machine changes its network without a reboot.")

	return nil
}

// installedLease reads the lease of an installed machine, with the cluster's own
// certificates.
func installedLease(ctx context.Context, w *workspace.Workspace, m render.Machine, ip netip.Addr) (lease, error) {
	bundle, err := secrets.LoadBundle(w.File(workspace.SecretsBundle))
	if err != nil {
		return lease{}, err
	}

	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	c, ctx, err := talosOf(ctx, bundle, m)
	if err != nil {
		return lease{}, err
	}
	defer c.Close()

	return readLease(ctx, c.COSI, ip)
}
