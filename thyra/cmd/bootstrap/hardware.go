package bootstrap

import (
	"cmp"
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
	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/cmd/images"
	"github.com/vehagn/thyra/thyra/git"
	"github.com/vehagn/thyra/thyra/hardware"
	"github.com/vehagn/thyra/thyra/internal/clusterdir"
	"github.com/vehagn/thyra/thyra/internal/yamldoc"
	"github.com/vehagn/thyra/thyra/netdocs"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/ui"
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
	lease  netdocs.Lease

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
	// differs says that it doesn't get the others' install disk, partitions and port names. Its
	// own are in own, by the file in common/ that they go before, and once made is set also in
	// the class of that name, for the next machine of this type.
	differs bool
	own     map[string]ownDocs
	made    string
	// static is the address it gets by documents of its own, and address where it is once
	// it is installed, if that isn't where it waits.
	static  *netdocs.Static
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

	ui.Section("Hardware")
	ui.Hint("%s for now. No disk is touched before you say yes",
		ui.Plural(len(machines), "The machine runs from its boot medium", "The machines run from their boot media"))

	if err := b.meet(ctx, machines); err != nil {
		return err
	}

	for i, w := range machines {
		ui.Section("%s's hardware", w.name())
		showHardware(w.hw)

		if err := b.pickSettings(w, machines[:i]); err != nil {
			return err
		}

		if err := b.canEncrypt(w); err != nil {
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

	row("system", strings.TrimSpace(r.System.Manufacturer+" "+r.System.Product+cmp.Or(ui.Prefixed(", BIOS ", r.System.BIOSVersion), "")))

	cpu := r.CPU.Model
	if r.CPU.Cores > 0 {
		cpu += fmt.Sprintf(", %d cores, %d threads", r.CPU.Cores, r.CPU.Threads)
	}

	row("CPU", strings.TrimPrefix(cpu+ui.Prefixed(", ", r.Arch), ", "))

	if r.Memory > 0 {
		row("memory", fmt.Sprintf("%s in %d %s", humanize.IBytes(r.Memory), r.Modules, ui.Plural(r.Modules, "module", "modules")))
	}

	if sb := r.SecureBoot; sb != nil {
		row("Secure Boot", map[bool]string{true: "on", false: "off"}[*sb])
	}

	if tpm := r.TPM; tpm != nil {
		row("TPM", map[bool]string{true: "2.0", false: "none, or it's turned off"}[*tpm])
	}

	for _, n := range r.Notes {
		ui.Hint("Couldn't read %s", n)
	}
}

func showDisks(disks []hardware.Disk) {
	for i, d := range disks {
		row(map[bool]string{true: "disks", false: ""}[i == 0], hardware.DescribeDisk(d))
	}
}

func row(k, v string) {
	if v != "" {
		ui.Say("     %s %s", ui.Style(ui.Dim, fmt.Sprintf("%-11s", k)), v)
	}
}

// confirmInstalls lists the disks that the installs wipe, by the configs as they now stand,
// and asks for a yes. Without one every disk stays as it is.
func (b *bootstrapper) confirmInstalls(machines []*waitingMachine) error {
	for {
		n := len(machines)
		for _, w := range machines {
			n += len(w.hw.wipe)
		}

		ui.Section("%s", ui.Plural(n, "This disk will be wiped before Talos is installed on it", "These disks will be wiped before Talos is installed"))

		for _, w := range machines {
			expr, matched, err := b.installDisks(w)
			if err != nil {
				return err
			}

			if len(matched) != 1 {
				return fmt.Errorf("%w, and on %s, %s matches %d", errInstallDisk, w.name(), expr, len(matched))
			}

			ui.Say("     %s  %s  %s", ui.Style(ui.Bold, w.name()), hardware.DescribeDisk(matched[0]), ui.Style(ui.Dim, cli.RoleWords(w.doc.Spec.Role)))

			for _, x := range w.hw.wipe {
				ui.Say("     %s  %s  %s", ui.Style(ui.Bold, w.name()), hardware.DescribeDisk(x.disk), ui.Style(ui.Dim, "for "+x.volume))
			}
		}

		if b.p.Yes {
			return nil
		}

		if b.allAgreed(machines) {
			ui.OK("You've said yes to that already")

			return nil
		}

		if !b.p.Interactive() {
			return errors.New("we need your OK before we wipe anything. Run it on a terminal, or pass --yes")
		}

		b.p.ForgetTyped()

		switch answer, err := b.p.Letter(ui.Plural(n, "Wipe it? (p: pick another disk)", "Wipe them? (p: pick other disks)"), "y/N/p"); {
		case err != nil:
			return err
		case answer == "y":
			return nil
		case answer == "n":
			return fmt.Errorf("stopped. No disk has been touched, and %s waiting. Run %s again to continue",
				ui.Plural(len(machines), "the machine keeps", "the machines keep"), b.again())
		}

		// None is settled now, so the first pick can go into common/install.yaml again.
		for _, w := range machines {
			w.hw.disk = hardware.Disk{}
		}

		for i, w := range machines {
			ui.Section("%s's disks", w.name())

			if err := b.settleDisks(w, len(b.inv.Machines)+i == 0, true); err != nil {
				return err
			}
		}
	}
}

// writeMachines writes a Machine for each, with all that is settled, sets the endpoint to
// the first control plane node's address if there is none, and commits.
func (b *bootstrapper) writeMachines(machines []*waitingMachine) error {
	ui.Section("Config in %s/", b.w.Path())

	docs, names := make([]*v1alpha1.Machine, len(machines)), make([]string, len(machines))
	kind, does := "chore", "reinstall " // unless one is new

	for i, w := range machines {
		var err error
		if docs[i], err = w.machine(); err != nil {
			return err
		}

		names[i] = w.name()

		if !b.g.Committed(b.machinePath(names[i])) {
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
			if err := clusterdir.SetEndpoint(clusterdir.ClusterFilePath(b.w), endpoint); err != nil {
				return err
			}

			ui.Item(render.ClusterFile, "endpoint "+endpoint+", the first control plane node")
		}
	}

	for i, d := range docs {
		data, err := yamldoc.Marshal(d)
		if err != nil {
			return err
		}

		file := filepath.Join(render.MachinesFolder, names[i]+".yaml")
		if err := os.WriteFile(b.w.ClusterDir(file), data, 0o644); err != nil {
			return err
		}

		ui.Item(file, fmt.Sprintf("%s at %s", cli.RoleWords(d.Spec.Role), d.Spec.Address))
	}

	b.written = true

	if err := b.commitAndPush(git.CommitMessage(b.inv.Cluster.Name, kind, does+ui.List(names, "machines"))); err != nil {
		return err
	}

	// Settled: a later run asks nothing about them.
	for _, n := range names {
		delete(b.back, n)

		if err := os.RemoveAll(b.w.File(workspace.WaitingDir, n, workspace.PreviousFile)); err != nil {
			return err
		}
	}

	return b.reload()
}

// suggestion is a system extension that some of the machines want, by their hardware.
type suggestion struct {
	name, why string
	machines  []string
}

// suggestExtensions offers the extensions the machines' hardware wants and the schematic
// lacks: microcode, GPU drivers, NIC firmware. One that every machine of a new cluster
// wants goes into cluster.yaml, for the ones added later too, unless they share a class. Then it
// goes there, as do those that only the machines of a class want. What's left, e.g. because installed
// machines of the class would have to reinstall for it, goes to the machines alone, each then with an
// installer of its own.
func (b *bootstrapper) suggestExtensions(machines []*waitingMachine) error {
	suggested, err := b.wantedExtensions(machines)
	if err != nil || len(suggested) == 0 {
		return err
	}

	ui.Section("System extensions")
	ui.Say("     Based on the detected hardware, we suggest adding these system extensions:")

	for _, x := range suggested {
		of := ""
		if len(machines) > 1 {
			of = " (" + strings.Join(x.machines, ", ") + ")"
		}

		ui.Say("     · %s  %s", ui.Style(ui.Bold, x.name), ui.Style(ui.Dim, "for "+x.why+of))
	}

	if !b.p.Interactive() {
		ui.Hint("You can add one with %s (and --class <class> or --machine <name> if it's only for some)", ui.Code("thyra os extensions add <name>"))

		return nil
	}

	var (
		every []string
		some  []*suggestion
	)

	for _, x := range suggested {
		if len(b.inv.Machines) == 0 && len(x.machines) == len(machines) && len(b.sharedClasses(machines)) == 0 {
			every = append(every, x.name)
		} else {
			some = append(some, x)
		}
	}

	if len(every) > 0 {
		if err := b.offerEveryMachine(every, len(some) == 0); err != nil {
			return err
		}
	}

	if some, err = b.offerClasses(machines, some); err != nil {
		return err
	}

	for _, w := range machines {
		var own []string

		for _, x := range some {
			if slices.Contains(x.machines, w.name()) {
				own = append(own, x.name)
			}
		}

		if len(own) > 0 {
			if err := b.offerMachine(w, own); err != nil {
				return err
			}
		}
	}

	return nil
}

// newClasses are the classes of a machine that no installed one has, so that nobody has to reinstall when
// they get an extension.
func (b *bootstrapper) newClasses(w *waitingMachine) []string {
	return slices.DeleteFunc(w.classes(), func(c string) bool {
		return slices.ContainsFunc(b.inv.Machines, func(m render.Machine) bool { return slices.Contains(m.Classes, c) })
	})
}

// sharedClasses are the newClasses that all of the machines have.
func (b *bootstrapper) sharedClasses(machines []*waitingMachine) []string {
	return slices.DeleteFunc(b.newClasses(machines[0]), func(c string) bool {
		return slices.ContainsFunc(machines, func(w *waitingMachine) bool { return !slices.Contains(w.classes(), c) })
	})
}

// offerClasses asks about the extensions that all the machines of a class want, and returns the
// suggestions that are left for the machines themselves.
func (b *bootstrapper) offerClasses(machines []*waitingMachine, suggested []*suggestion) ([]*suggestion, error) {
	for _, w := range machines {
		// The extensions that could go in the same classes of this machine, for one question about them.
		type group struct {
			classes []string
			of      []*suggestion
		}

		var groups []*group

		for _, x := range suggested {
			if !slices.Contains(x.machines, w.name()) {
				continue
			}

			classes := slices.DeleteFunc(b.newClasses(w), func(c string) bool {
				return slices.ContainsFunc(machines, func(o *waitingMachine) bool {
					return slices.Contains(o.classes(), c) && !slices.Contains(x.machines, o.name())
				})
			})
			if len(classes) == 0 {
				continue
			}

			i := slices.IndexFunc(groups, func(g *group) bool { return slices.Equal(g.classes, classes) })
			if i < 0 {
				i, groups = len(groups), append(groups, &group{classes: classes})
			}

			groups[i].of = append(groups[i].of, x)
		}

		for _, g := range groups {
			names := make([]string, len(g.of))
			for i, x := range g.of {
				names[i] = x.name
			}

			class, err := b.offerClass(g.classes, names)
			if err != nil {
				return nil, err
			}

			// With a no, the other machines that could have got it from the same classes aren't asked either.
			settled := g.classes
			if class != "" {
				settled = []string{class}
			}

			for _, x := range g.of {
				x.machines = slices.DeleteFunc(x.machines, func(name string) bool {
					return slices.ContainsFunc(machines, func(o *waitingMachine) bool {
						return o.name() == name && slices.ContainsFunc(settled, func(c string) bool { return slices.Contains(o.classes(), c) })
					})
				})
			}
		}
	}

	return suggested, nil
}

// offerClass asks about extensions for one of these classes, and returns the one that got them, if any.
func (b *bootstrapper) offerClass(classes, extensions []string) (string, error) {
	const nobody = "none"

	them, class := strings.Join(extensions, ", "), classes[0]

	if len(classes) == 1 {
		ok, err := b.p.YesNo(fmt.Sprintf("Add %s for every machine of the type %s? (They then get their own installer)", them, class), true)
		if err != nil || !ok {
			return "", err
		}
	} else {
		options := make([]ui.Choice, 0, len(classes)+1)
		for _, c := range classes {
			options = append(options, ui.Choice{Name: c, About: b.aboutClass(c, nil)})
		}

		var err error

		class, err = b.p.Choose(fmt.Sprintf("Which type of machine should get %s?", them),
			append(options, ui.Choice{Name: nobody, About: "don't add " + ui.Plural(len(extensions), "it", "them")}), class)
		if err != nil || class == nobody {
			return "", err
		}
	}

	if err := images.AddClassExtensions(b.w, class, extensions); err != nil {
		return "", err
	}

	ui.Item(b.w.Path(render.ClassesFolder, class, render.ClassFile), "extensions "+them)

	return class, b.reload()
}

// wantedExtensions are the ones that the machines want by their hardware, and don't get yet.
func (b *bootstrapper) wantedExtensions(machines []*waitingMachine) ([]*suggestion, error) {
	var out []*suggestion

	for _, w := range machines {
		doc, err := w.machine()
		if err != nil {
			return nil, err
		}

		has := slices.Concat(b.inv.Spec.OS.Schematic.Extensions(), b.inv.Classes.Extensions(doc.Spec.Classes), doc.Spec.Extensions)

		for _, h := range w.hw.report.Hints() {
			if slices.Contains(has, h.Extension) {
				continue
			}

			i := slices.IndexFunc(out, func(x *suggestion) bool { return x.name == h.Extension })
			if i < 0 {
				i, out = len(out), append(out, &suggestion{name: h.Extension, why: h.Why})
			}

			if !slices.Contains(out[i].machines, w.name()) {
				out[i].machines = append(out[i].machines, w.name())
			}
		}
	}

	return out, nil
}

// offerEveryMachine asks about the extensions that go in cluster.yaml. all says that they're the only ones.
func (b *bootstrapper) offerEveryMachine(extensions []string, all bool) error {
	them := strings.Join(extensions, ", ")
	if all {
		them = ui.Plural(len(extensions), "it", "them")
	}

	ok, err := b.p.YesNo(fmt.Sprintf("Add %s for every machine?", them), true)
	if err != nil || !ok {
		return err
	}

	if err := images.AddClusterExtensions(b.w, extensions); err != nil {
		return err
	}

	ui.Item(clusterdir.ClusterFile(b.w), "extensions "+strings.Join(extensions, ", "))

	return b.reload()
}

// offerMachine asks about the extensions for one machine.
func (b *bootstrapper) offerMachine(w *waitingMachine, extensions []string) error {
	ok, err := b.p.YesNo(fmt.Sprintf("Add %s for %s only? (It then gets its own installer)", strings.Join(extensions, ", "), w.name()), true)
	if err != nil || !ok {
		return err
	}

	w.hw.extensions = extensions

	fresh := b.newClasses(w)
	if i := slices.IndexFunc(w.classes(), func(c string) bool { return !slices.Contains(fresh, c) }); i >= 0 {
		class := w.classes()[i]
		ui.Hint("There are machines of the type %s already, which would have to be reinstalled to get the same. If you", class)
		ui.Hint("want that, use %s later", ui.Code("thyra os extensions add <name> --class "+class))
	}

	return nil
}

// suggestWatchdog offers a new cluster the hardware watchdog, if its machines have one: Talos
// then pings it, and it resets a machine that hangs hard (kernel lockup, no more pings).
func (b *bootstrapper) suggestWatchdog(machines []*waitingMachine) error {
	if workspace.Exists(b.w.ClusterDir(watchdogFile)) || len(b.inv.Machines) > 0 || !b.p.Interactive() {
		return nil
	}

	ui.Section("Hardware watchdog")

	var without []string

	for _, w := range machines {
		if found := w.hw.report.Watchdogs; len(found) > 0 {
			ui.OK("%s has one (%s)", ui.Style(ui.Bold, w.name()), found[0].Identity)
		} else {
			without = append(without, w.name())
		}
	}

	if len(without) > 0 {
		ui.Info("Found none on %s. It may be turned off in the firmware (look for TCO timer on Intel boards)", strings.Join(without, ", "))
	}

	if len(without) == len(machines) {
		return nil
	}

	ok, err := b.p.YesNo("Use the hardware watchdog? (It restarts a machine that hangs for a minute)", true)
	if err != nil || !ok {
		return err
	}

	return clusterdir.WriteDoc(b.w, watchdogFile, []byte(document("watchdog.yaml", nil)), "/dev/watchdog0, 1m")
}
