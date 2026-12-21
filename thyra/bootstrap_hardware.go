package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/hardware"
	"github.com/vehagn/thyra/thyra/render"
)

var aliasPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,14}$`)

// checkAlias accepts a link name: empty (keep Talos's), or a short lower-case name that
// can't be taken for a kernel's own (eth0, enp1s0) or another's (lo, br0).
func checkAlias(v string, taken []string) error {
	switch {
	case v == "":
		return nil
	case !aliasPattern.MatchString(v):
		return errors.New("lower case letters, digits, - and _, up to 15, starting with a letter")
	case slices.Contains(taken, v):
		return fmt.Errorf("%s is taken", v)
	}

	for _, p := range []string{"eth", "en", "wl", "ww", "lo", "bond", "br", "veth", "cilium", "lxc", "vxlan", "flannel", "kube", "dummy", "tun", "tap"} {
		if strings.HasPrefix(v, p) {
			return fmt.Errorf("%s… is how the kernel or a CNI names links: pick another", p)
		}
	}

	return nil
}

// nameLinks gives the machine's links names of your own (lan, ceph), the same on every
// machine built the same: LinkAliasConfig documents by bus path in common/links.yaml,
// asked on the first machine. A link without a bus path is named by its MAC, for this
// machine alone.
func (b *bootstrapper) nameLinks(name string, hw *machineHardware) error {
	file := filepath.Join(b.w.ClusterDir(), linksFile)

	known, err := readLinkAliases(file)
	if err != nil {
		return err
	}

	links := hw.report.Links

	if len(known) > 0 {
		for alias, bus := range known {
			i := slices.IndexFunc(links, func(l hardware.Link) bool { return l.BusPath == bus })
			if i < 0 {
				warnf("%s has no link at bus %s, which %s names %s", name, bus, linksFile, alias)

				continue
			}

			hw.aliases[links[i].Name] = alias
		}

		for kernel, alias := range hw.aliases {
			okf("%s is %s", kernel, alias)
		}

		return nil
	}

	if len(links) == 0 || !b.p.interactive() {
		return nil
	}

	hintf("name the links, as every machine like this one will have them (lan, ceph); empty keeps Talos's name")

	var (
		taken  []string
		common []hardware.Link
	)

	for _, l := range links {
		def := ""
		if l.Name == hw.lease.link && !slices.Contains(taken, "lan") {
			def = "lan"
		}

		answer, err := b.p.askValid("Name for "+describeLink(l, l.Name == hw.lease.link), def, func(v string) error {
			return checkAlias(strings.TrimSpace(v), taken)
		})
		if err != nil {
			return err
		}

		alias := strings.TrimSpace(answer)
		if alias == "" {
			continue
		}

		taken = append(taken, alias)
		hw.aliases[l.Name] = alias

		if l.BusPath != "" {
			common = append(common, l)

			continue
		}

		node, err := aliasDoc(alias, fmt.Sprintf("mac(link.permanent_addr) == %q", l.PermanentAddr))
		if err != nil {
			return err
		}

		hw.patches = append(hw.patches, node)
		warnf("%s has no bus path: %s is named by its MAC, in %s's Machine alone", l.Name, alias, name)
	}

	if len(common) == 0 {
		return nil
	}

	var buf strings.Builder

	buf.WriteString("# Names of your own for the machines' links, by where the NIC sits (its PCI bus\n")
	buf.WriteString("# path), so every machine built the same gets the same ones: use them in place of\n")
	buf.WriteString("# Talos's names (enp1s0) in LinkConfig, VIPs and the like. Written by thyra bootstrap\n")
	buf.WriteString("# from " + name + "'s hardware; a machine without a link here just doesn't get it.\n")

	for i, l := range common {
		if i > 0 {
			buf.WriteString("---\n")
		}

		fmt.Fprintf(&buf, "apiVersion: v1alpha1\nkind: LinkAliasConfig\nname: %s\nselector:\n  match: link.bus_path == %q\n", hw.aliases[l.Name], l.BusPath)
	}

	if err := os.WriteFile(file, []byte(buf.String()), 0o644); err != nil {
		return err
	}

	item(filepath.Join(b.w.Path(), linksFile), fmt.Sprintf("%d link name(s), by bus path", len(common)))

	return b.reload()
}

var aliasBusPath = regexp.MustCompile(`(?s)name:\s*(\S+)\s*\nselector:\s*\n\s+match:\s*link\.bus_path == "([^"]+)"`)

// readLinkAliases reads the names common/links.yaml gives, by bus path.
func readLinkAliases(file string) (map[string]string, error) {
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	out := map[string]string{}
	for _, m := range aliasBusPath.FindAllStringSubmatch(string(data), -1) {
		out[m[1]] = m[2]
	}

	return out, nil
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

// suggestExtensions offers the system extensions the machines' hardware wants and the
// schematic lacks: microcode, GPU drivers, NIC firmware. Taken, they go into cluster.yaml
// and the installer is built again before any machine installs from it.

// suggestExtensions offers the extensions the machines' hardware wants and the schematic
// lacks: one that every machine of a new cluster wants goes to cluster.yaml, one that only
// some (or a machine joining a running cluster) want goes to those machines alone, each
// then with an installer of its own.
func (b *bootstrapper) suggestExtensions(ctx context.Context, hw map[string]*machineHardware) error {
	have := b.inv.Spec.Talos.Schematic.Customization.SystemExtensions.OfficialExtensions

	who := map[string][]string{} // extension → the machines that want it
	why := map[string]string{}

	var order []string

	for _, name := range sortedKeys(hw) {
		for _, h := range hw[name].report.Hints() {
			if slices.Contains(have, h.Extension) || slices.Contains(who[h.Extension], name) {
				continue
			}

			if _, seen := who[h.Extension]; !seen {
				order = append(order, h.Extension)
				why[h.Extension] = h.Why
			}

			who[h.Extension] = append(who[h.Extension], name)
		}
	}

	if len(order) == 0 {
		return nil
	}

	// Every machine: only for a new cluster, where nothing installed has to reinstall.
	var every []string

	own := map[string][]string{}

	for _, e := range order {
		if len(b.inv.Machines) == 0 && len(who[e]) == len(hw) {
			every = append(every, e)

			continue
		}

		for _, n := range who[e] {
			own[n] = append(own[n], e)
		}
	}

	section("System extensions")
	hintf("the hardware wants these, which the schematic in cluster.yaml lacks:")

	for _, e := range order {
		say("     %s  %s", e, ui.style(styleDim, "("+strings.Join(who[e], ", ")+": "+why[e]+")"))
	}

	if !b.p.interactive() {
		hintf("thyra talos extensions add <name> adds one for every machine, with --machine <name> for one")

		return nil
	}

	changed := false

	if len(every) > 0 {
		ok, err := b.p.yesNo(fmt.Sprintf("Add %s for every machine (cluster.yaml)?", strings.Join(every, ", ")), true)
		if err != nil {
			return err
		}

		if ok {
			file := filepath.Join(b.w.ClusterDir(), render.ClusterFile)
			if err := addExtensions(file, every); err != nil {
				return err
			}

			item(filepath.Join(b.w.Path(), render.ClusterFile), "extensions "+strings.Join(every, ", "))

			changed = true
		}
	}

	for _, n := range sortedKeys(own) {
		ok, err := b.p.yesNo(fmt.Sprintf("Add %s for %s alone? It gets an installer of its own", strings.Join(own[n], ", "), n), true)
		if err != nil {
			return err
		}

		if ok {
			hw[n].extensions = own[n]
		}
	}

	if !changed {
		return nil
	}

	if err := b.reload(); err != nil {
		return err
	}

	// A new schematic is a new installer: built and pushed (or registered) now.
	return b.installer(ctx)
}

// addExtensions adds official extensions to the schematic in cluster.yaml, keeping the
// rest of the file and its comments.
func addExtensions(file string, exts []string) error {
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}

	if len(doc.Content) != 1 {
		return fmt.Errorf("%s: want one Cluster", file)
	}

	node := doc.Content[0]
	for _, key := range []string{"spec", "talos", "schematic", "customization", "systemExtensions"} {
		next := mapValue(node, key)
		if next == nil {
			next = &yaml.Node{Kind: yaml.MappingNode}
			node.Content = append(node.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: key}, next)
		}

		next.Style = 0
		node = next
	}

	list := mapValue(node, "officialExtensions")
	if list == nil {
		list = &yaml.Node{Kind: yaml.SequenceNode}
		node.Content = append(node.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "officialExtensions"}, list)
	}

	list.Style = 0

	for _, e := range exts {
		if !slices.ContainsFunc(list.Content, func(n *yaml.Node) bool { return n.Value == e }) {
			list.Content = append(list.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: e})
		}
	}

	var out strings.Builder

	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)

	if err := enc.Encode(&doc); err != nil {
		return err
	}

	if err := enc.Close(); err != nil {
		return err
	}

	return os.WriteFile(file, []byte(out.String()), 0o644)
}

// suggestWatchdog offers the hardware watchdog: Talos then pings it, and the firmware
// resets a machine that hangs hard (kernel lockup, no more pings).
func (b *bootstrapper) suggestWatchdog(hw map[string]*machineHardware) error {
	file := filepath.Join(b.w.ClusterDir(), watchdogFile)
	if _, err := os.Stat(file); err == nil || len(hw) == 0 || !b.p.interactive() {
		return nil
	}

	x86 := false
	for _, h := range hw {
		x86 = x86 || h.report.CPU.Vendor != ""
	}

	if !x86 {
		return nil
	}

	section("Watchdog")
	hintf("a hardware watchdog resets a machine that hangs; most x86 boards have one (ACPI WDAT,")
	hintf("or Intel's TCO timer: turn it on in the firmware if it has the setting)")

	ok, err := b.p.yesNo("Use it? Talos pings /dev/watchdog0 and the board resets after a minute without", true)
	if err != nil || !ok {
		return err
	}

	const doc = `# The hardware watchdog: Talos pings it, and the board resets a machine that stops
# (a kernel lockup) after the timeout. wdat_wdt drives an ACPI WDAT watchdog, iTCO_wdt
# Intel's TCO timer; whichever the board has becomes /dev/watchdog0 (with both, the
# kernel takes WDAT). A board with neither: delete this file.
apiVersion: v1alpha1
kind: KernelModuleConfig
name: wdat_wdt
---
apiVersion: v1alpha1
kind: KernelModuleConfig
name: iTCO_wdt
---
apiVersion: v1alpha1
kind: WatchdogTimerConfig
device: /dev/watchdog0
timeout: 1m
`

	if err := os.WriteFile(file, []byte(doc), 0o644); err != nil {
		return err
	}

	item(filepath.Join(b.w.Path(), watchdogFile), "wdat_wdt, iTCO_wdt, /dev/watchdog0, 1m")

	return b.reload()
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}

	slices.Sort(keys)

	return keys
}
