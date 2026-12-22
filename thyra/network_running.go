package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	netconfig "github.com/siderolabs/talos/pkg/machinery/config/types/network"
	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/workspace"
)

// addNetworks asks about the networks of a cluster that runs already, with --advanced, and
// commits what comes of the answers. The machines get it from thyra sync, which has each try
// its networks first. It reports whether it did.
func (b *bootstrapper) addNetworks(ctx context.Context) (bool, error) {
	want, err := b.wantsNetworks()
	if err != nil || !want || len(b.inv.Machines) == 0 {
		return false, err
	}

	if len(b.waiting)+len(b.back) > 0 {
		infof("We can set up the networks once every machine is installed. Run %s again then", code(b.cmd+" --advanced"))

		return false, nil
	}

	if !fileExists(filepath.Join(b.w.ClusterDir(), networksFile)) { // else thyra init has asked
		if want, err = b.p.yesNo("Set up VLANs, bridges for VMs, or a storage network?", true); err != nil || !want {
			return false, err
		}
	}

	machines, err := b.running(ctx)
	if err != nil {
		return false, err
	}

	nets, err := b.askNetworks(machines)
	if err != nil || nets == nil {
		return false, err
	}

	for i, w := range machines {
		if err := w.moveLan(nets.list[0]); err != nil {
			return false, err
		}

		if err := b.ownLinks(w, machines[:i], nets); err != nil {
			return false, err
		}
	}

	section("Config")

	if err := os.WriteFile(filepath.Join(b.w.ClusterDir(), networksFile), nets.common(), 0o644); err != nil {
		return false, err
	}

	if err := nets.keep(b); err != nil {
		return false, err
	}

	for _, w := range machines {
		if err := b.writePatches(w); err != nil {
			return false, err
		}
	}

	if err := b.reload(); err != nil {
		return false, err
	}

	err = b.commitAndPush(commitMessage(b.inv, "feat", "add networks"))

	nets.next(b)

	return true, err
}

// running are the machines of a cluster that runs, control planes first, with the network
// ports they have, by their names, and their addresses.
func (b *bootstrapper) running(ctx context.Context) ([]*waitingMachine, error) {
	keys, err := secrets.LoadBundle(b.w.File(workspace.SecretsBundle))
	if err != nil {
		return nil, err
	}

	var machines []*waitingMachine

	for _, m := range slices.Concat(b.withRole(render.RoleControlPlane), b.withRole(render.RoleWorker)) {
		w := &waitingMachine{keys: keys}

		if w.doc, err = b.ownFile(m.Name); err != nil {
			return nil, err
		}

		lookCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		w.hw, err = b.look(lookCtx, keys, m.Name, m.Address)
		cancel()

		switch {
		case err != nil:
		case w.hw.report.System.UUID != "" && !strings.EqualFold(w.hw.report.System.UUID, m.UUID):
			err = rollout.ErrOtherMachine
		case w.hw.lease.link == "":
			err = errors.New("it doesn't say which one has its address")
		case w.hw.lease.kind != "":
			return nil, fmt.Errorf("%s has its address on %s, from a %s of its own. Set up the networks by hand (see Networks in the README)", m.Name, w.hw.lease.link, w.hw.lease.kind)
		}

		if err != nil {
			return nil, fmt.Errorf("couldn't read %s's network ports: %w. We need every machine to answer, since the networks depend on their ports", m.Name, err)
		}

		machines = append(machines, w)
	}

	first := machines[0]

	for _, w := range machines {
		if fileExists(filepath.Join(b.w.ClusterDir(), linksFile)) { // else it asks, under a title of its own
			section("%s's network ports", w.name())
		}

		if err := b.nameLinks(ctx, w); err != nil {
			return nil, err
		}

		link := w.hw.lease.link
		w.hw.aliases[link] = cmp.Or(w.hw.aliases[link], w.hw.lease.alias) // which its own Machine gives it

		if on, was := w.hw.aliases[link], first.hw.aliases[first.hw.lease.link]; on != was || w.hw.lease.address.Masked() != first.hw.lease.address.Masked() {
			return nil, fmt.Errorf("%s has %s on %s, whereas %s has %s on %s. We can only set up networks for machines that are on the same network, through the same port",
				first.name(), first.hw.lease.address, orDefault(was, first.hw.lease.link), w.name(), w.hw.lease.address, orDefault(on, link))
		}
	}

	return machines, nil
}

// moveLan has what a machine's own documents say of the network it is on written anew where the
// networks need that. A static address goes to the bridge, or without the DHCP that other
// machines use there. DHCP goes to the bridge with the document that every machine gets.
func (w *waitingMachine) moveLan(lan *clusterNetwork) error {
	s := staticOf(w.doc)
	if !lan.vms && (s == nil || !lan.dhcp) {
		return nil
	}

	if s != nil {
		s.alias, s.mac, s.dns = lan.name, w.hw.lease.mac, nil // its DNS servers stay as they are
	}

	rest := []yaml.Node{}

	for _, p := range w.doc.Spec.Patches {
		d := readNetPatch(&p)
		moves := d.Kind == netconfig.DHCPv4Kind && d.Name == lan.name || s != nil && s.replaces(&p) && d.Kind != netconfig.ResolverKind

		switch {
		case !moves:
			rest = append(rest, p)
		case !isPlain(&p) || len(d.Addresses) > 0 && d.Addresses[0].Address != s.address.String():
			return fmt.Errorf("%s has a %s for %s with more in it than we know how to move. Set up the networks by hand (see Networks in the README)", w.name(), d.Kind, d.Name)
		}
	}

	w.hw.static, w.hw.before = s, rest

	return nil
}

// writePatches writes a running machine's patches into its file, if the networks change them.
func (b *bootstrapper) writePatches(w *waitingMachine) error {
	doc, err := w.machine()
	if err != nil {
		return err
	}

	kept := w.doc.Spec.Patches
	if w.hw.before != nil {
		kept = w.hw.before
	}

	added := doc.Spec.Patches[len(kept):]
	if len(added) == 0 {
		return nil
	}

	item(b.machinePath(w.name()), strings.Join(patchNames(added), ", "))

	return editMachine(machineFile(b.w.ClusterDir(), w.name()), func(_, list *yaml.Node) {
		list.Content = nil
		for i := range doc.Spec.Patches {
			list.Content = append(list.Content, &doc.Spec.Patches[i])
		}
	})
}

// next says what is left to do for the networks of a cluster that runs already.
func (n *networks) next(b *bootstrapper) {
	section("Next")

	steps := 0
	step := func(format string, a ...any) {
		steps++
		say("     %d. %s", steps, fmt.Sprintf(format, a...))
	}

	if values := n.cilium(b.w); values != "" {
		step("Give Cilium these values, either in its HelmRelease or with\n          %s", code("cilium upgrade --version <the one it runs> --values <file>"))
		say("\n%s\n", indent(indent(values)))
		say("        Then restart it with %s", code("kubectl -n kube-system rollout restart daemonset/cilium"))
	}

	step("Run %s. The machines don't reboot. Each one tries its new networks first,\n        and goes back if Thyra can't reach it there", code("thyra sync"))

	if n.list[0].vms && strings.HasPrefix(cniSummary(b.w), "Flannel") { // it goes by the port that has the address when it starts
		step("Restart Flannel with %s.\n        Until then, pods can't reach pods on other machines", code("kubectl -n kube-system rollout restart daemonset/kube-flannel"))
	}

	if n.vip.IsValid() {
		step("Set %s in %s/%s, commit it, and run %s again.\n        By then, one of the control planes has the address",
			code("endpoint: "+n.endpoint()), b.w.Path(), render.ClusterFile, code("thyra sync"))
	}
}
