package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/hardware"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/workspace"
)

// Files the hardware step writes into the cluster's folder, beside common/install.yaml.
const (
	linksFile    = "common/links.yaml"
	watchdogFile = "common/watchdog.yaml"
)

// machineHardware is what bootstrap reads from a machine that waits, and what is settled
// on it.
type machineHardware struct {
	report *hardware.Report
	lease  lease

	// disk is the one it installs on, and install the document that picks it, if
	// common/install.yaml doesn't.
	disk    hardware.Disk
	install *yaml.Node
	// aliases are the names its links get, by Talos's name for them.
	aliases map[string]string
	// extensions are its own, on top of the cluster's.
	extensions []string
	// patches are more Talos documents that only it gets.
	patches []yaml.Node
	// before are all the patches it had when the same machine is installed again: with those
	// for its static address, and in the order they had.
	before []yaml.Node
	// static is the address it gets by documents of its own, and address where it is once
	// it is installed, if that isn't where it waits.
	static  *staticNet
	address string
}

// settle reads the hardware of the machines that wait, while their disks are untouched, and
// asks what depends on it: the disk each installs on, names for the links, the extensions
// and the watchdog the hardware wants, static addresses. Only with a yes to wiping those
// disks does it write their Machines and commit. So a machine in machines/ has nothing left
// to ask, and one of an interrupted bootstrap is asked about again.
func (b *bootstrapper) settle(ctx context.Context) error {
	machines := b.unsettled()
	if len(machines) == 0 {
		return nil
	}

	section("Hardware")
	hintf("the machines run from their boot media, and wait with their disks untouched until you say where they install")

	if err := b.meet(ctx, machines); err != nil {
		return err
	}

	for _, w := range machines {
		section("%s's hardware", w.name())
		showHardware(w.hw)

		if err := b.pickInstallDisk(w, false); err != nil {
			return err
		}

		if err := b.nameLinks(w.name(), w.hw); err != nil {
			return err
		}
	}

	for _, step := range []func([]*waitingMachine) error{
		b.suggestExtensions, b.suggestWatchdog, b.staticAddresses, b.confirmInstalls, b.writeMachines,
	} {
		if err := step(machines); err != nil {
			return err
		}
	}

	return nil
}

func showHardware(hw *machineHardware) {
	r := hw.report

	row := func(k, v string) {
		if v != "" {
			say("     %s %s", ui.style(styleDim, fmt.Sprintf("%-11s", k)), v)
		}
	}

	row("system", strings.TrimSpace(r.System.Manufacturer+" "+r.System.Product+orDefault(prefixed(", BIOS ", r.System.BIOS.Version), "")))

	cpu := r.CPU.Model
	if r.CPU.Cores > 0 {
		cpu += fmt.Sprintf(", %d cores, %d threads", r.CPU.Cores, r.CPU.Threads)
	}

	row("CPU", cpu)

	if r.Memory.Total != "" {
		row("memory", fmt.Sprintf("%s in %d module(s)", r.Memory.Total, len(r.Memory.Modules)))
	}

	if sb := r.Firmware.SecureBoot; sb != nil {
		row("Secure Boot", map[bool]string{true: "on", false: "off"}[*sb])
	}

	for i, d := range r.Disks {
		row(map[bool]string{true: "disks", false: ""}[i == 0], fmt.Sprintf("%d. %s", i+1, hardware.DescribeDisk(d)))
	}

	for i, l := range r.Links {
		row(map[bool]string{true: "links", false: ""}[i == 0], describeLink(l, hw.lease.link == l.Name))
	}

	for _, n := range r.Notes {
		hintf("couldn't read %s", n)
	}
}

func prefixed(p, s string) string {
	if s == "" {
		return ""
	}

	return p + s
}

func describeLink(l hardware.Link, reached bool) string {
	s := l.Name + "  " + l.PermanentAddr

	if l.BusPath != "" {
		s += ", bus " + l.BusPath
	}

	if l.Driver != "" {
		s += ", " + l.Driver
	}

	if sp := l.Speed(); sp != "" {
		s += ", " + sp
	} else {
		s += ", no cable"
	}

	if reached {
		s += ui.style(styleDim, "  (reached Thyra)")
	}

	return s
}

// confirmInstalls lists the disks that the installs wipe, by the configs as they now stand,
// and asks for a yes. Without one every disk stays as it is.
func (b *bootstrapper) confirmInstalls(machines []*waitingMachine) error {
	for {
		section("Talos wipes these disks and installs on them")

		for _, w := range machines {
			expr, matched, err := b.installDisks(w)
			if err != nil {
				return err
			}

			if len(matched) != 1 {
				return fmt.Errorf("%w: on %s, %s picks %d", errInstallDisk, w.name(), expr, len(matched))
			}

			say("     %s  %s  %s", ui.style(styleBold, w.name()), hardware.DescribeDisk(matched[0]), ui.style(styleDim, w.doc.Spec.Role))
		}

		if b.p.yes {
			return nil
		}

		if !b.p.interactive() {
			return errors.New("nothing is wiped without a yes: run it on a terminal, or pass --yes")
		}

		switch answer, err := b.p.letter("Wipe them? (p: pick the disks again)", "y/N/p"); {
		case err != nil:
			return err
		case answer == "y":
			return nil
		case answer == "n":
			return errors.New("stopped, with every disk as it was. The machines go on waiting: " + b.again() + " again goes on with them")
		}

		// None is settled now, so the first pick can go into common/install.yaml again.
		for _, w := range machines {
			w.hw.disk = hardware.Disk{}
		}

		for _, w := range machines {
			section("%s's disks", w.name())

			if err := b.pickInstallDisk(w, true); err != nil {
				return err
			}
		}
	}
}

// writeMachines writes a Machine for each, with all that is settled, sets the endpoint to
// the first control plane's address if there is none, and commits.
func (b *bootstrapper) writeMachines(machines []*waitingMachine) error {
	section("Machines in %s/machines", b.w.Path())

	docs, names := make([]*v1alpha1.Machine, len(machines)), make([]string, len(machines))

	for i, w := range machines {
		var err error
		if docs[i], err = w.machine(); err != nil {
			return err
		}

		names[i] = w.name()
	}

	// The endpoint first: with machines and without one, cluster.yaml isn't valid.
	if i := slices.IndexFunc(docs, func(d *v1alpha1.Machine) bool { return d.Spec.Role == v1alpha1.RoleControlPlane }); i >= 0 {
		api := func(d *v1alpha1.Machine) string { return "https://" + net.JoinHostPort(d.Spec.Address, "6443") }
		endpoint, is := api(docs[i]), b.inv.Cluster.Endpoint

		// The only machine may have come back at another address than it had as the endpoint.
		was := b.back[names[i]]
		moved := was != nil && len(b.inv.Machines) == 0 && is == api(was) && is != endpoint

		if is == "" || moved {
			if err := setEndpoint(filepath.Join(b.w.ClusterDir(), render.ClusterFile), endpoint); err != nil {
				return err
			}

			item(render.ClusterFile, "endpoint "+endpoint+" (the first control plane; put a VIP here later)")
		}
	}

	for i, d := range docs {
		data, err := v1alpha1.Marshal(d)
		if err != nil {
			return err
		}

		file := filepath.Join(render.MachinesFolder, names[i]+".yaml")
		if err := os.WriteFile(filepath.Join(b.w.ClusterDir(), file), data, 0o644); err != nil {
			return err
		}

		item(file, fmt.Sprintf("%s at %s", d.Spec.Role, d.Spec.Address))
	}

	if err := b.commitAndPush("enrol " + strings.Join(names, ", ")); err != nil {
		return err
	}

	// Settled: a later run asks nothing about them.
	for _, n := range names {
		delete(b.back, n)

		if err := os.RemoveAll(b.w.File(workspace.WaitingDir, n, previousFile)); err != nil {
			return err
		}
	}

	return b.reload()
}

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
	buf.WriteString("# Talos's names (enp1s0) in LinkConfig, VIPs and the like. Written by Thyra from\n")
	buf.WriteString("# " + name + "'s hardware; a machine without a link here just doesn't get it.\n")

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

	return nil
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

// suggestExtensions offers the extensions the machines' hardware wants and the schematic
// lacks: microcode, GPU drivers, NIC firmware. One that every machine of a new cluster
// wants goes into cluster.yaml, for the ones added later too. One that only some want, or
// one joining installed machines, which would have to reinstall for it, goes to those
// machines alone, each then with an installer of its own.
func (b *bootstrapper) suggestExtensions(machines []*waitingMachine) error {
	have := b.inv.Spec.Talos.Schematic.Customization.SystemExtensions.OfficialExtensions

	who := map[string][]string{} // extension → the machines that want it
	why := map[string]string{}

	var order []string

	for _, w := range machines {
		for _, h := range w.hw.report.Hints() {
			if slices.Contains(have, h.Extension) || slices.Contains(w.doc.Spec.Extensions, h.Extension) || slices.Contains(who[h.Extension], w.name()) {
				continue
			}

			if _, seen := who[h.Extension]; !seen {
				order = append(order, h.Extension)
				why[h.Extension] = h.Why
			}

			who[h.Extension] = append(who[h.Extension], w.name())
		}
	}

	if len(order) == 0 {
		return nil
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

	var every []string

	for _, e := range order {
		if len(b.inv.Machines) == 0 && len(who[e]) == len(machines) {
			every = append(every, e)
		}
	}

	if len(every) > 0 {
		ok, err := b.p.yesNo(fmt.Sprintf("Add %s for every machine (cluster.yaml)?", strings.Join(every, ", ")), true)
		if err != nil {
			return err
		}

		if ok {
			file := filepath.Join(b.w.ClusterDir(), render.ClusterFile)
			if err := editList(file, clusterExtensionsPath, every, nil); err != nil {
				return err
			}

			item(filepath.Join(b.w.Path(), render.ClusterFile), "extensions "+strings.Join(every, ", "))

			if err := b.reload(); err != nil {
				return err
			}
		}
	}

	for _, w := range machines {
		var own []string

		for _, e := range order {
			if !slices.Contains(every, e) && slices.Contains(who[e], w.name()) {
				own = append(own, e)
			}
		}

		if len(own) == 0 {
			continue
		}

		ok, err := b.p.yesNo(fmt.Sprintf("Add %s for %s alone? It gets an installer of its own", strings.Join(own, ", "), w.name()), true)
		if err != nil {
			return err
		}

		if ok {
			w.hw.extensions = own
		}
	}

	return nil
}

// suggestWatchdog offers a new cluster the hardware watchdog: Talos then pings it, and the
// firmware resets a machine that hangs hard (kernel lockup, no more pings).
func (b *bootstrapper) suggestWatchdog(machines []*waitingMachine) error {
	file := filepath.Join(b.w.ClusterDir(), watchdogFile)
	x86 := func(w *waitingMachine) bool { return w.hw.report.CPU.Vendor != "" }

	if fileExists(file) || len(b.inv.Machines) > 0 || !b.p.interactive() || !slices.ContainsFunc(machines, x86) {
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

	return nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}

	slices.Sort(keys)

	return keys
}
