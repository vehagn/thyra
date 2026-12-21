package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/netip"
	"path/filepath"
	"time"

	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"

	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/workspace"
)

const nodeAddressUsage = "usage: thyra node address <name> [<address>/<prefix length>] [--gateway <ip>] [--dns <ip,...>]"

// cmdNodeAddress gives a machine already in the cluster a static address: it reads what
// DHCP gave it over the Talos API, asks, and writes the Talos documents into its Machine,
// for a signed commit and thyra sync to apply (no reboot).
func cmdNodeAddress(args []string) error {
	fs := flag.NewFlagSet("node address", flag.ContinueOnError)
	gateway := fs.String("gateway", "", "its gateway (default: the one DHCP gave it)")
	dns := fs.String("dns", "", "its DNS servers, comma-separated (default: the ones DHCP gave it)")
	yes := fs.Bool("yes", false, "don't ask: take the arguments, else what DHCP gave it")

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
		return fmt.Errorf("no machine %s in %s/machines", name, w.Path())
	}

	ip, err := netip.ParseAddr(m.Address)
	if err != nil {
		return fmt.Errorf("%s has no address Thyra can reach it at (spec.address %q)", name, m.Address)
	}

	ctx, stop := signalContext()
	defer stop()

	l, err := installedLease(ctx, w, ip)
	if err != nil {
		return fmt.Errorf("reading %s's network over the Talos API: %w", name, err)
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
	hintf("now %s on %s (%s), gateway %s", prefixString(l.address), l.link, l.mac, l.gateway)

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
		warnf("%s moves from %s: if cluster.yaml's endpoint (%s) names the old address, change it in the same commit", name, ip, inv.Cluster.Endpoint)
	}

	box("Next",
		"Look it over, then commit it signed and apply it:",
		"  `git commit -S -am \"machines: "+name+" static\"`",
		"  `thyra sync`",
		"Talos applies a network change without a reboot.")

	return nil
}

// installedLease reads the lease of an installed machine, with the cluster's own
// certificates.
func installedLease(ctx context.Context, w *workspace.Workspace, ip netip.Addr) (lease, error) {
	bundle, err := secrets.LoadBundle(w.File(workspace.SecretsBundle))
	if err != nil {
		return lease{}, err
	}

	cfg, err := rollout.AdminTalosConfig(bundle, []string{ip.String()})
	if err != nil {
		return lease{}, err
	}

	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	c, err := talosclient.New(ctx, talosclient.WithConfig(cfg), talosclient.WithEndpoints(ip.String()))
	if err != nil {
		return lease{}, err
	}
	defer c.Close()

	return readLease(talosclient.WithNode(ctx, ip.String()), c.COSI, ip)
}
