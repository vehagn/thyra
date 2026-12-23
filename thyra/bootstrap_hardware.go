package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/dustin/go-humanize"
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
	// before are all the patches it had when the same machine is installed again, in the order
	// they had: with those for its static address, unless that moves (moveLan).
	before []yaml.Node
	// classes are the ones it gets beside those of its Machine.
	classes []string
	// differs says that it doesn't get the others' install disk, partitions and port names. Its
	// own are in own, by the file in common/ that they go before, and once made is set also in
	// the class of that name, for the next machine of this type.
	differs bool
	own     map[string]ownDocs
	made    string
	// static is the address it gets by documents of its own, and address where it is once
	// it is installed, if that isn't where it waits.
	static  *staticNet
	address string
	// links are what it alone has on the links that every machine gets from common/.
	links []yaml.Node
	// wipe are the disks to wipe beside the one it installs on, and keep those that you said no
	// to. without leaves out the volumes that it has no room for.
	wipe    []wipedDisk
	keep    []string
	without []yaml.Node
}

// settle reads the hardware of the machines that wait, while their disks are untouched, and
// asks what depends on it: the disk each installs on, names for the links, static addresses,
// the extensions and the watchdog the hardware wants. Only with a yes to wiping those
// disks does it write their Machines and commit. So a machine in machines/ has nothing left
// to ask, and one of an interrupted bootstrap is asked about again.
func (b *bootstrapper) settle(ctx context.Context) error {
	machines := b.unsettled()
	if len(machines) == 0 {
		return nil
	}

	section("Hardware")
	hintf("%s for now. No disk is touched before you say yes",
		plural(len(machines), "The machine runs from its boot medium", "The machines run from their boot media"))

	if err := b.meet(ctx, machines); err != nil {
		return err
	}

	for i, w := range machines {
		section("%s's hardware", w.name())
		showHardware(w.hw)

		if err := b.pickSettings(w, machines[:i]); err != nil {
			return err
		}

		if err := b.settleDisks(w, len(b.inv.Machines)+i == 0, false); err != nil {
			return err
		}

		if err := b.nameLinks(ctx, w); err != nil {
			return err
		}

		if err := b.nameClass(w); err != nil {
			return err
		}

		if err := b.settleNetwork(ctx, w, machines[:i]); err != nil {
			return err
		}
	}

	for _, step := range []func([]*waitingMachine) error{
		b.suggestExtensions, b.suggestWatchdog, b.confirmInstalls,
		func(machines []*waitingMachine) error { return b.wipeDisks(ctx, machines) }, b.writeMachines,
	} {
		if err := step(machines); err != nil {
			return err
		}
	}

	return nil
}

// showHardware shows a machine's hardware but for its disks, which pickInstallDisk lists.
func showHardware(hw *machineHardware) {
	r := hw.report

	row("system", strings.TrimSpace(r.System.Manufacturer+" "+r.System.Product+orDefault(prefixed(", BIOS ", r.System.BIOSVersion), "")))

	cpu := r.CPU.Model
	if r.CPU.Cores > 0 {
		cpu += fmt.Sprintf(", %d cores, %d threads", r.CPU.Cores, r.CPU.Threads)
	}

	row("CPU", cpu)

	if r.Memory > 0 {
		row("memory", fmt.Sprintf("%s in %d %s", humanize.IBytes(r.Memory), r.Modules, plural(r.Modules, "module", "modules")))
	}

	if sb := r.SecureBoot; sb != nil {
		row("Secure Boot", map[bool]string{true: "on", false: "off"}[*sb])
	}

	for _, n := range r.Notes {
		hintf("Couldn't read %s", n)
	}
}

func showDisks(disks []hardware.Disk) {
	for i, d := range disks {
		row(map[bool]string{true: "disks", false: ""}[i == 0], hardware.DescribeDisk(d))
	}
}

func row(k, v string) {
	if v != "" {
		say("     %s %s", ui.style(styleDim, fmt.Sprintf("%-11s", k)), v)
	}
}

func prefixed(p, s string) string {
	if s == "" {
		return ""
	}

	return p + s
}

// confirmInstalls lists the disks that the installs wipe, by the configs as they now stand,
// and asks for a yes. Without one every disk stays as it is.
func (b *bootstrapper) confirmInstalls(machines []*waitingMachine) error {
	for {
		n := len(machines)
		for _, w := range machines {
			n += len(w.hw.wipe)
		}

		section("%s", plural(n, "This disk will be wiped before Talos is installed on it", "These disks will be wiped before Talos is installed"))

		for _, w := range machines {
			expr, matched, err := b.installDisks(w)
			if err != nil {
				return err
			}

			if len(matched) != 1 {
				return fmt.Errorf("%w, and on %s, %s matches %d", errInstallDisk, w.name(), expr, len(matched))
			}

			say("     %s  %s  %s", ui.style(styleBold, w.name()), hardware.DescribeDisk(matched[0]), ui.style(styleDim, roleWords(w.doc.Spec.Role)))

			for _, x := range w.hw.wipe {
				say("     %s  %s  %s", ui.style(styleBold, w.name()), hardware.DescribeDisk(x.disk), ui.style(styleDim, "for "+x.volume))
			}
		}

		if b.p.yes {
			return nil
		}

		if !b.p.interactive() {
			return errors.New("we need your OK before we wipe anything. Run it on a terminal, or pass --yes")
		}

		b.p.forgetTyped()

		switch answer, err := b.p.letter(plural(n, "Wipe it? (p: pick another disk)", "Wipe them? (p: pick other disks)"), "y/N/p"); {
		case err != nil:
			return err
		case answer == "y":
			return nil
		case answer == "n":
			return fmt.Errorf("stopped. No disk has been touched, and %s waiting. Run %s again to continue",
				plural(len(machines), "the machine keeps", "the machines keep"), b.again())
		}

		// None is settled now, so the first pick can go into common/install.yaml again.
		for _, w := range machines {
			w.hw.disk = hardware.Disk{}
		}

		for i, w := range machines {
			section("%s's disks", w.name())

			if err := b.settleDisks(w, len(b.inv.Machines)+i == 0, true); err != nil {
				return err
			}
		}
	}
}

// writeMachines writes a Machine for each, with all that is settled, sets the endpoint to
// the first control plane's address if there is none, and commits.
func (b *bootstrapper) writeMachines(machines []*waitingMachine) error {
	section("Config in %s/", b.w.Path())

	docs, names := make([]*v1alpha1.Machine, len(machines)), make([]string, len(machines))
	kind, does := "chore", "reinstall " // unless one is new

	for i, w := range machines {
		var err error
		if docs[i], err = w.machine(); err != nil {
			return err
		}

		names[i] = w.name()

		if !b.g.committed(b.machinePath(names[i])) {
			kind, does = "feat", "add "
		}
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

			item(render.ClusterFile, "endpoint "+endpoint+", the first control plane")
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

		item(file, fmt.Sprintf("%s at %s", roleWords(d.Spec.Role), d.Spec.Address))
	}

	b.written = true

	if err := b.commitAndPush(commitMessage(b.inv, kind, does+listed(names, "machines"))); err != nil {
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
	say("     Based on the detected hardware, we suggest adding these system extensions:")

	for _, e := range order {
		of := ""
		if len(machines) > 1 {
			of = " (" + strings.Join(who[e], ", ") + ")"
		}

		say("     · %s  %s", ui.style(styleBold, e), ui.style(styleDim, "for "+why[e]+of))
	}

	if !b.p.interactive() {
		hintf("You can add one with %s (and --machine <name> for one machine only)", code("thyra talos extensions add <name>"))

		return nil
	}

	var every []string

	for _, e := range order {
		if len(b.inv.Machines) == 0 && len(who[e]) == len(machines) {
			every = append(every, e)
		}
	}

	if len(every) > 0 {
		them := strings.Join(every, ", ")
		if len(every) == len(order) {
			them = plural(len(every), "it", "them")
		}

		ok, err := b.p.yesNo(fmt.Sprintf("Add %s for every machine?", them), true)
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

		ok, err := b.p.yesNo(fmt.Sprintf("Add %s for %s only? (It then gets its own installer)", strings.Join(own, ", "), w.name()), true)
		if err != nil {
			return err
		}

		if ok {
			w.hw.extensions = own
		}
	}

	return nil
}

// suggestWatchdog offers a new cluster the hardware watchdog, if its machines have one: Talos
// then pings it, and it resets a machine that hangs hard (kernel lockup, no more pings).
func (b *bootstrapper) suggestWatchdog(machines []*waitingMachine) error {
	file := filepath.Join(b.w.ClusterDir(), watchdogFile)
	if fileExists(file) || len(b.inv.Machines) > 0 || !b.p.interactive() {
		return nil
	}

	section("Hardware watchdog")

	var without []string

	for _, w := range machines {
		if found := w.hw.report.Watchdogs; len(found) > 0 {
			okf("%s has one (%s)", ui.style(styleBold, w.name()), found[0].Identity)
		} else {
			without = append(without, w.name())
		}
	}

	if len(without) > 0 {
		infof("Found none on %s. It may be turned off in the firmware (look for TCO timer on Intel boards)", strings.Join(without, ", "))
	}

	if len(without) == len(machines) {
		return nil
	}

	ok, err := b.p.yesNo("Use the hardware watchdog? (It restarts a machine that hangs for a minute)", true)
	if err != nil || !ok {
		return err
	}

	const doc = `# The hardware watchdog restarts a machine that hangs, e.g. because of a kernel lockup. Talos
# pings it, and it restarts the machine once the pings have been gone for the timeout below.
# Talos loads the driver by itself. A machine without a watchdog runs just as well, though
# with an error about it in its log.
apiVersion: v1alpha1
kind: WatchdogTimerConfig
device: /dev/watchdog0
timeout: 1m
`

	if err := os.WriteFile(file, []byte(doc), 0o644); err != nil {
		return err
	}

	item(filepath.Join(b.w.Path(), watchdogFile), "/dev/watchdog0, 1m")

	return nil
}

func roleWords(role string) string {
	if role == v1alpha1.RoleControlPlane {
		return "control plane"
	}

	return role
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}

	slices.Sort(keys)

	return keys
}
