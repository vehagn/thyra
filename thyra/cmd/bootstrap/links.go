package bootstrap

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/hardware"
	"github.com/vehagn/thyra/thyra/internal/clusterdir"
	"github.com/vehagn/thyra/thyra/ui"
)

// ports are the machine's network ports, first the one that it reached Thyra by.
func (hw *machineHardware) ports() []hardware.Link {
	ports := slices.Clone(hw.report.Links)
	if i := slices.IndexFunc(ports, hw.reached); i > 0 {
		ports = slices.Insert(slices.Delete(ports, i, i+1), 0, hw.report.Links[i])
	}

	return ports
}

// reached reports whether the machine reached Thyra by this port, maybe through a bridge, which
// has the port's MAC.
func (hw *machineHardware) reached(l hardware.Link) bool {
	return l.Name == hw.lease.Link || l.PermanentAddr != "" && l.PermanentAddr == hw.lease.MAC
}

func showPorts(hw *machineHardware) {
	for i, l := range hw.ports() {
		row(map[bool]string{true: "network", false: ""}[i == 0], describeLink(l, hw.reached(l)))
	}
}

// describeLink says what tells a network port from the others: what is plugged in first.
func describeLink(l hardware.Link, reached bool) string {
	facts := []string{l.Speed()}
	if !l.LinkState {
		facts[0] = "no cable"
	}

	facts = append(facts, l.Addresses...)
	facts = append(facts, ui.Prefixed("MAC ", l.PermanentAddr), ui.Prefixed("bus ", l.BusPath), ui.Prefixed("driver ", l.Driver),
		ui.Prefixed("at ", strings.Join(l.Neighbours, " and ")))

	s := l.Name + "  " + strings.Join(slices.DeleteFunc(facts, func(f string) bool { return f == "" }), ", ")
	if reached {
		s += ui.Style(ui.Dim, "  (reached Thyra)")
	}

	return s
}

// The kernel takes 15 characters: with these, bridgePrefix fits in front.
var aliasPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,11}$`)

// checkAlias accepts a short lower-case name for a link that can't be taken for a kernel's own
// (eth0, enp1s0) or another's (lo, br0).
func checkAlias(v string, taken []string) error {
	switch {
	case !aliasPattern.MatchString(v):
		return errors.New("Use up to 12 lower-case letters, digits, -, and _, starting with a letter")
	case slices.Contains(taken, v):
		return fmt.Errorf("%s is already taken", v)
	}

	for _, p := range []string{"eth", "en", "wl", "ww", "lo", "bond", "br", "veth", "cilium", "lxc", "vxlan", "flannel", "kube", "dummy", "tun", "tap"} {
		if strings.HasPrefix(v, p) {
			return fmt.Errorf("Pick a name that doesn't start with %s. The kernel or the CNI uses those", p)
		}
	}

	return nil
}

// nameLinks gives the machine's links names of your own (lan, ceph), the same on every
// machine built the same: LinkAliasConfig documents by bus path in common/links.yaml,
// asked on the first machine. One that differs from the others is asked about its own. A link
// without a bus path is named by its MAC, for this machine alone.
func (b *bootstrapper) nameLinks(ctx context.Context, w *waitingMachine) error {
	name, hw := w.name(), w.hw

	known, err := b.linkNames(w)
	if err != nil {
		return err
	}

	ask := (len(known) == 0 || hw.differs) && len(hw.report.Links) > 0 && b.p.Interactive()
	if !ask { // else it lists them there
		showPorts(hw)
	}

	if !ask {
		for _, alias := range slices.Sorted(maps.Keys(known)) {
			bus := known[alias]

			i := slices.IndexFunc(hw.report.Links, func(l hardware.Link) bool { return l.BusPath == bus })
			if i < 0 {
				ui.Warn("%s has no network port at bus %s, so nothing is called %s there", name, bus, alias)

				continue
			}

			hw.aliases[hw.report.Links[i].Name] = alias
		}

		for _, l := range hw.ports() {
			if alias := hw.aliases[l.Name]; alias != "" {
				ui.OK("%s is called %s", l.Name, alias)
			}
		}

		return nil
	}

	if err := b.askLinkNames(ctx, w, known); err != nil {
		return err
	}

	var common []hardware.Link

	for _, l := range hw.ports() {
		alias := hw.aliases[l.Name]
		if alias == "" {
			continue
		}

		if l.BusPath != "" {
			common = append(common, l)

			continue
		}

		node, err := aliasDoc(alias, fmt.Sprintf("mac(link.permanent_addr) == %q", l.PermanentAddr))
		if err != nil {
			return err
		}

		hw.patches = append(hw.patches, node)
		ui.Warn("%s has no bus path, so %s goes by its MAC address, on %s only", l.Name, alias, name)
	}

	if hw.differs {
		return b.ownLinkNames(w, known, common)
	}

	if len(common) == 0 {
		return nil
	}

	var buf strings.Builder

	buf.WriteString("# Your names for the machines' network ports, by where each one sits (its PCI bus path), so\n")
	buf.WriteString("# machines with the same hardware get the same names. Use them instead of Talos's own names\n")
	buf.WriteString("# (e.g. enp1s0) in LinkConfig, VIPs, and the like. Thyra wrote this from " + name + "'s hardware.\n")
	buf.WriteString("# A machine without one of these ports just doesn't get the name.\n")

	for i, l := range common {
		if i > 0 {
			buf.WriteString("---\n")
		}

		buf.WriteString(busAliasDoc(hw.aliases[l.Name], l.BusPath))
	}

	return clusterdir.WriteDoc(b.w, linksFile, []byte(buf.String()), fmt.Sprintf("%d %s", len(common), ui.Plural(len(common), "port name", "port names")))
}

// askLinkNames asks what to call each link. The ports on a machine don't say which link they
// are, so as long as more than one is left, you can pull a cable out or plug one in, and are
// asked about that link next. known are the names that the config has already, by bus path.
func (b *bootstrapper) askLinkNames(ctx context.Context, w *waitingMachine, known map[string]string) error {
	hw, asked := w.hw, map[string]bool{}

	ask := func(l hardware.Link) error {
		asked[l.Name] = true

		if l.Name == hw.lease.Link && hw.lease.Alias != "" && known[hw.lease.Alias] == "" { // its own Machine names it
			hw.aliases[l.Name] = hw.lease.Alias
			ui.OK("%s is called %s", l.Name, hw.lease.Alias)

			return nil
		}

		taken, def := slices.Collect(maps.Values(hw.aliases)), l.Name
		if l.Name == hw.lease.Link && !slices.Contains(taken, "lan") {
			def = "lan"
		}

		for alias, bus := range known {
			if bus == l.BusPath && !slices.Contains(taken, alias) {
				def = alias
			}
		}

		name, err := b.p.AskValid("What should "+l.Name+" be called? (e.g. lan or ceph)", def, func(v string) error {
			if v == l.Name {
				return nil
			}

			return checkAlias(v, taken)
		})
		if err == nil && name != l.Name {
			hw.aliases[l.Name] = name
		}

		return err
	}

	ui.Section("%s's network ports", w.name())

	// As they are by now: a link takes a few seconds to come up.
	if now, err := b.lookAgain(ctx, w); err == nil {
		hw.report.Links = now.report.Links
	}

	for _, l := range hw.ports() {
		ui.Say("     %s", describeLink(l, hw.reached(l)))
	}

	ui.Hint("Give each port a name, so that your configs can say lan instead of %s. Machines with the", cmp.Or(hw.lease.Link, "enp1s0"))
	ui.Hint("same hardware get the same names. Press Enter to use the name in brackets")

	if len(known) > 0 {
		ui.Hint("The other machines have %s", strings.Join(slices.Sorted(maps.Keys(known)), ", "))
	}

	if len(hw.report.Links) > 1 {
		ui.Hint("To find out which port is which, pull a cable out or plug one in, and wait a few seconds. Leave the one that reached Thyra alone")
	}

	for len(hw.report.Links)-len(asked) > 1 {
		l, err := b.nextCable(ctx, w, asked)
		if err != nil {
			return err
		}

		if l == nil {
			break
		}

		if err := ask(*l); err != nil {
			return err
		}
	}

	for _, l := range hw.ports() {
		if asked[l.Name] {
			continue
		}

		if err := ask(l); err != nil {
			return err
		}
	}

	return nil
}

// nextCable waits until a cable is pulled out of a link that wasn't asked about yet, or
// plugged in there, and returns that link. It looks all the time, and Enter shows what it sees.
// It is nil once you'd rather go through the list.
func (b *bootstrapper) nextCable(ctx context.Context, w *waitingMachine, asked map[string]bool) (*hardware.Link, error) {
	question := ui.Question("Pull a cable out, or plug one in (n: name them from the list)", "Enter: scan again")
	links, silent, scan := w.hw.report.Links, 0, false // scan: you pressed Enter

	// interrupt ends the question's line, unless your Enter did.
	interrupt := func() {
		if !scan {
			fmt.Fprintln(b.p.Out)
		}

		scan = false
	}

	fmt.Fprint(b.p.Out, question)

	for {
		now, err := b.lookAgain(ctx, w)

		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case err != nil:
			silent++

			if silent == 2 || scan && silent > 2 { // a single look may fail for another reason
				interrupt()
				ui.Warn("%s doesn't answer. If you pulled out the cable it reaches Thyra through, plug it back in", w.name())
				fmt.Fprint(b.p.Out, question)
			}

			if silent > 1 { // it asks for a config again if it was switched off
				_ = b.answer()
			}
		case silent > 1:
			silent = 0

			interrupt()

			if i := slices.IndexFunc(links, func(l hardware.Link) bool { return l.Name == w.hw.lease.Link }); i >= 0 && !asked[links[i].Name] {
				ui.OK("%s answers again. It reaches Thyra through %s", w.name(), links[i].Name)

				return &links[i], nil
			}

			ui.OK("%s answers again", w.name())
			fmt.Fprint(b.p.Out, question)
		default:
			silent = 0

			for i := range links {
				l := &links[i]

				j := slices.IndexFunc(now.report.Links, func(x hardware.Link) bool { return x.Name == l.Name })
				if j < 0 {
					continue
				}

				had := l.LinkState
				*l = now.report.Links[j]

				if l.LinkState == had || asked[l.Name] {
					continue
				}

				interrupt()
				ui.OK(map[bool]string{true: "%s has a cable now", false: "%s has lost its cable. You can plug it back in"}[l.LinkState], l.Name)

				return l, nil
			}

			if scan {
				interrupt()
				ui.Hint("The ports as they are now")

				for _, l := range w.hw.ports() {
					ui.Say("     %s", describeLink(l, w.hw.reached(l)))
				}

				fmt.Fprint(b.p.Out, question)
			}
		}

		line, answered, err := b.p.LineWithin(time.After(500 * time.Millisecond))

		switch {
		case errors.Is(err, io.EOF):
			return nil, nil
		case err != nil:
			return nil, err
		case !answered:
			continue
		}

		switch strings.ToLower(strings.TrimSpace(line)) {
		case "":
			scan = true
		case "n", "name":
			return nil, nil
		default:
			ui.Warn("Press Enter to scan again, or type n to name them from the list")
			fmt.Fprint(b.p.Out, question)
		}
	}
}

// lookAgain reads a machine's hardware once more. One that answers does so at once.
func (b *bootstrapper) lookAgain(ctx context.Context, w *waitingMachine) (*machineHardware, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	return b.look(ctx, w.keys, w.name(), w.doc.Spec.Address)
}

var aliasBusPath = regexp.MustCompile(`^link\.bus_path == "([^"]+)"$`)

// linkNames are the names that a machine's config gives its links by their bus paths.
func (b *bootstrapper) linkNames(w *waitingMachine) (map[string]string, error) {
	cfg, err := b.config(w)
	if err != nil {
		return nil, err
	}

	out := map[string]string{}

	for _, a := range cfg.NetworkLinkAliasConfigs() {
		if m := aliasBusPath.FindStringSubmatch(a.LinkSelector().String()); m != nil {
			out[a.Name()] = m[1]
		}
	}

	return out, nil
}

// busAliasDoc is the document that gives the link at a bus path a name.
func busAliasDoc(name, bus string) string {
	return fmt.Sprintf("apiVersion: v1alpha1\nkind: LinkAliasConfig\nname: %s\nselector:\n  match: link.bus_path == %q\n", name, bus)
}

func aliasDoc(name, match string) (yaml.Node, error) {
	type selector struct {
		Match string `yaml:"match"`
	}

	var n yaml.Node

	err := n.Encode(struct {
		APIVersion string   `yaml:"apiVersion"`
		Kind       string   `yaml:"kind"`
		Name       string   `yaml:"name"`
		Selector   selector `yaml:"selector"`
	}{"v1alpha1", "LinkAliasConfig", name, selector{match}})

	return n, err
}
