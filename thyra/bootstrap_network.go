package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
)

// settleNetwork asks for what a machine's network depends on: a static address, if the cluster
// wants one, the networks of a new cluster with --advanced, and the machine's address on each.
// Then the machine tries it all while its disks are untouched. If Thyra doesn't reach it, it goes
// back to the network it waited on by itself, and is asked about again. settled are the
// machines before it.
func (b *bootstrapper) settleNetwork(ctx context.Context, w *waitingMachine, settled []*waitingMachine) error {
	for again := false; ; again = true {
		answers := b.p.answers

		if err := b.staticAddress(w, settled, again); err != nil {
			return err
		}

		var nets *networks

		if len(b.inv.Machines)+len(settled) == 0 {
			ask, err := b.wantsNetworks()
			if err == nil && ask {
				nets, err = b.askNetworks([]*waitingMachine{w})
			}

			if err != nil {
				return err
			}
		}

		if err := b.ownLinks(w, settled, nets); err != nil {
			return err
		}

		err := b.tryNetworks(ctx, w, nets)
		if err == nil || b.p.answers == answers || ctx.Err() != nil {
			return err
		}

		warnf("%v", err)

		if _, err := b.answers(ctx, w); err != nil {
			return err
		}
	}
}

// tryNetworks has a machine try its network, with the cluster's new ones, if there are any,
// which stay in common/networks.yaml only if that works.
func (b *bootstrapper) tryNetworks(ctx context.Context, w *waitingMachine, nets *networks) error {
	if nets == nil {
		return b.tryNetwork(ctx, w)
	}

	file := filepath.Join(b.w.ClusterDir(), networksFile)
	before, _ := os.ReadFile(file)

	if err := os.WriteFile(file, nets.common(), 0o644); err != nil {
		return err
	}

	err := b.tryNetwork(ctx, w)

	switch {
	case err == nil:
		return nets.keep(b)
	case before != nil:
		return errors.Join(err, os.WriteFile(file, before, 0o644))
	default:
		return errors.Join(err, os.Remove(file))
	}
}

// staticAddress asks a machine's static address, when the cluster wants them. The defaults
// are what DHCP gave it on the link it reached Thyra from. One that takes the place of a
// machine with a static address takes that over, on that link, and is asked only again.
func (b *bootstrapper) staticAddress(w *waitingMachine, settled []*waitingMachine, again bool) error {
	previous, err := b.previous(w.name())
	if err != nil {
		return err
	}

	var prev *staticNet
	for _, o := range settled {
		prev = cmp.Or(o.hw.static, prev)
	}

	l, p, old := w.hw.lease, b.p, staticOf(previous)

	switch {
	case old != nil && previous.Spec.UUID == w.doc.Spec.UUID: // the same machine, on the same link
		w.hw.address, w.hw.before, w.hw.static = previous.Spec.Address, previous.Spec.Patches, nil

		return nil
	case old == nil && !b.inv.Spec.Network.Static():
		return nil
	case l.link == "":
		warnf("Couldn't read %s's network. You can give it a static address later with %s", w.name(), code("thyra node address "+w.name()))

		return nil
	case l.mac == "":
		warnf("%s's network port has no MAC address to go by, so write its address into its file by hand (see machines/README.md)", w.name())

		return nil
	}

	if old != nil {
		l.address, l.gateway, l.dns = old.address, old.gateway, old.dns
	}

	if old != nil && !again {
		p = newPrompter(true)
	} else if prev == nil && !again && p.interactive() {
		hintf("Pick an address that your DHCP server doesn't hand out, or reserve it there")
	}

	// The link's own name (common/links.yaml), else one the patches name by MAC.
	l.alias = cmp.Or(w.hw.aliases[l.link], l.alias)

	s, err := askStatic(p, w.name(), l, prev)
	if err != nil {
		return err
	}

	taken := slices.Collect(maps.Values(w.hw.aliases))

	switch {
	case s.alias != "":
	case old != nil && checkAlias(old.aliasName, taken) == nil: // other patches may use that name
		s.aliasName = old.aliasName
	case slices.Contains(taken, staticLink):
		s.aliasName = "static0"
	}

	if old != nil && !again {
		okf("%s takes over %s on %s", w.name(), s.address, l.link)
	}

	w.hw.static, w.hw.address = &s, s.address.Addr().String()

	return nil
}

// tryNetwork has a machine try the network of its own config, if that says more of it than
// Talos does by itself, which is DHCP on every link. It then waits there.
func (b *bootstrapper) tryNetwork(ctx context.Context, w *waitingMachine) error {
	doc, err := w.machine()
	if err != nil {
		return err
	}

	bare, err := b.waitingConfig(doc, w.keys, false)
	if err != nil {
		return err
	}

	config, err := b.waitingConfig(doc, w.keys, true)
	if err != nil || bytes.Equal(bare, config) {
		return err
	}

	what := w.name() + " answers at " + doc.Spec.Address + " on its own network"
	s := begin("%s %s %s", ui.style(styleDim, "Waiting:"), what, ui.style(styleDim, "(if not, it goes back after a minute)"))

	if err := b.try(ctx, w.keys, w.doc.Spec.Address, render.Machine{Name: w.name(), UUID: doc.Spec.UUID, Address: doc.Spec.Address}, config); err != nil {
		s.end()

		return err
	}

	s.succeed("%s", what)

	w.doc.Spec.Address = doc.Spec.Address
	w.tried, w.hw.links = append([]yaml.Node{}, slices.Concat(w.tried, w.hw.links)...), nil

	return b.saveWaiting(w)
}

// tryConfig has the machine at an address try a config with another network, on which it is
// m, and keep it if it answers there (rollout.ApplyNetwork).
func tryConfig(ctx context.Context, keys *secrets.Bundle, address string, m render.Machine, config []byte) error {
	cfg, err := rollout.AdminTalosConfig(keys, []string{address})
	if err != nil {
		return err
	}

	return tryOn(ctx, &rollout.TalosMachines{Config: cfg}, address, m, config, time.Second)
}

func tryOn(ctx context.Context, machines rollout.Machines, address string, m render.Machine, config []byte, every time.Duration) error {
	node, err := machines.Node(ctx, address)
	if err != nil {
		return err
	}
	defer node.Close()

	next, err := rollout.ApplyNetwork(ctx, machines, m, node, config, every)
	if next != nil {
		next.Close()
	}

	return err
}
