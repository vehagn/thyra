package bootstrap

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/git"
	"github.com/vehagn/thyra/thyra/internal/clusterdir"
	"github.com/vehagn/thyra/thyra/netdocs"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/ui"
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
		ui.Info("We can set up the networks once every machine is installed. Run %s again then", ui.Code(b.cmd+" --advanced"))

		return false, nil
	}

	if !workspace.Exists(b.w.ClusterDir(clusterdir.NetworksFile)) { // else thyra init has asked
		if want, err = b.p.YesNo("Set up VLANs, bridges for VMs, or a storage network?", true); err != nil || !want {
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
		if err := b.ownLinks(w, machines[:i], nets); err != nil {
			return false, err
		}
	}

	ui.Section("Config")

	if err := os.WriteFile(b.w.ClusterDir(clusterdir.NetworksFile), nets.common(), 0o644); err != nil {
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

	err = b.commitAndPush(git.CommitMessage(b.inv.Cluster.Name, "feat", "add networks"))

	nets.next(b)

	return true, err
}

// running are the machines of a cluster that runs, control plane nodes first, with the network
// ports they have, by their names, and their addresses.
func (b *bootstrapper) running(ctx context.Context) ([]*waitingMachine, error) {
	keys, err := b.w.Bundle()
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
		case w.hw.lease.Link == "":
			err = errors.New("it doesn't say which one has its address")
		case w.hw.lease.Kind != "":
			return nil, fmt.Errorf("%s has its address on %s, from a %s of its own. Set up the networks by hand (see https://github.com/vehagn/thyra/blob/main/docs/networks-and-disks.md#networks)", m.Name, w.hw.lease.Link, w.hw.lease.Kind)
		}

		if err != nil {
			return nil, fmt.Errorf("couldn't read %s's network ports: %w. We need every machine to answer, since the networks depend on their ports", m.Name, err)
		}

		machines = append(machines, w)
	}

	first := machines[0]

	for _, w := range machines {
		if workspace.Exists(b.w.ClusterDir(linksFile)) { // else it asks, under a title of its own
			ui.Section("%s's network ports", w.name())
		}

		if err := b.nameLinks(ctx, w); err != nil {
			return nil, err
		}

		link := w.hw.lease.Link
		w.hw.aliases[link] = cmp.Or(w.hw.aliases[link], w.hw.lease.Alias) // which its own Machine gives it

		if on, was := w.hw.aliases[link], first.hw.aliases[first.hw.lease.Link]; on != was || w.hw.lease.Address.Masked() != first.hw.lease.Address.Masked() {
			return nil, fmt.Errorf("%s has %s on %s, whereas %s has %s on %s. We can only set up networks for machines that are on the same network, through the same port",
				first.name(), first.hw.lease.Address, cmp.Or(was, first.hw.lease.Link), w.name(), w.hw.lease.Address, cmp.Or(on, link))
		}
	}

	return machines, nil
}

// writePatches writes a running machine's patches into its file, if the networks change them.
func (b *bootstrapper) writePatches(w *waitingMachine) error {
	doc, err := w.machine()
	if err != nil {
		return err
	}

	added := doc.Spec.Patches[len(w.patches()):]
	if len(added) == 0 {
		return nil
	}

	ui.Item(b.machinePath(w.name()), strings.Join(netdocs.PatchNames(added), ", "))

	return clusterdir.EditMachine(clusterdir.MachineFile(b.w.ClusterDir(), w.name()), func(_, list *yaml.Node) {
		list.Content = nil
		for i := range doc.Spec.Patches {
			list.Content = append(list.Content, &doc.Spec.Patches[i])
		}
	})
}

// next says what is left to do for the networks of a cluster that runs already.
func (n *networks) next(b *bootstrapper) {
	ui.Section("Next")

	steps := 0
	step := func(format string, a ...any) {
		steps++
		ui.Say("     %d. %s", steps, fmt.Sprintf(format, a...))
	}

	changes := n.changes(b.w)

	if len(n.released) > 0 {
		step("Push the commit, so that Flux gives the new values to %s", strings.Join(n.released, " and "))
	}

	for _, x := range changes {
		if x.Values != "" && !slices.Contains(n.released, x.of.Title) {
			step("Give %s these values, either in its HelmRelease or with\n          %s", x.of.Title, ui.Code(x.Upgrade))
			ui.Say("\n%s\n", indent(indent(x.Values)))
			ui.Say("        Then restart it with %s", ui.Code(x.Restart))
		}
	}

	step("Run %s. The machines don't reboot. Each one tries its new networks first,\n        and goes back if Thyra can't reach it there", ui.Code("thyra sync"))

	for _, x := range changes {
		if x.Values == "" {
			step("Restart %s with %s.\n        Until then, %s", ui.Capitalise(x.of.Name), ui.Code(x.Restart), x.Until)
		}
	}

	if n.vip.IsValid() {
		step("Set %s in %s, commit it, and run %s again.\n        By then, one of the control plane nodes has the address",
			ui.Code("endpoint: "+n.endpoint()), clusterdir.ClusterFile(b.w), ui.Code("thyra sync"))
	}
}
