package main

import (
	"context"
	"errors"
	"flag"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/workspace"
)

const nodeReplaceUsage = `usage: thyra node replace <name> [flags]

Install a machine again, or put another in its place, under the same name. It takes the
machine out as thyra node remove does, and then waits, as thyra node add does, for the one
that boots from the boot medium of that name.

The new machine takes over the role, a static address, and what else the old one's Machine
has: classes, extensions, patches. Only the same machine keeps the patches that go by its
hardware (a MAC address, a serial number); for another one the install disk and the names
of its links are settled anew. The rest of the cluster stays as it is. Run it again to go
on after an interruption.`

func cmdNodeReplace(args []string) error {
	var o bootstrapOptions

	fs := flag.NewFlagSet("node replace", flag.ContinueOnError)
	fs.BoolVar(&o.reboot, "reboot", false, "install the same machine again: once wiped it reboots, for its boot medium to start (asked without it; with --yes the machine switches itself off)")
	enrolFlags(fs, &o)
	fs.BoolVar(&o.yes, "yes", false, "don't ask, and wipe the disk the install selector picks; where only you can decide, stop")

	names, err := parseArgs(fs, args)
	if err != nil {
		return err
	}

	if len(names) != 1 {
		return errors.New(nodeReplaceUsage)
	}

	return onCluster(&o, "thyra node replace", names, func(ctx context.Context, b *bootstrapper) error {
		return b.replace(ctx, names[0])
	})
}

// previousFile is the Machine that a waiting machine takes the place of, beside its own. It is
// there until the new one is settled.
const previousFile = "previous.yaml"

func (b *bootstrapper) replace(ctx context.Context, name string) error {
	if err := b.resume(); err != nil {
		return err
	}

	previous, err := b.previous(name)
	if err != nil {
		return err
	}

	_, there := b.inv.Machine(name)

	// An earlier run got further if the new machine waits already, or the old one is gone.
	if b.waits(name) == nil && (there || previous == nil) {
		if previous, err = b.takeOut(ctx, name, true); err != nil {
			return err
		}
	} else if !there && b.g.committed(b.machinePath(name)) {
		if err := b.forgetMachine(ctx, name); err != nil {
			return err
		}
	}

	if previous != nil && b.waits(name) == nil {
		b.roles = map[string]string{name: previous.Spec.Role}
		b.o.sharedISO = b.o.sharedISO || b.isoOf(previous) == sharedToken
		b.sayInherited(previous)
	}

	return b.join(ctx, []string{name})
}

// whoComes settles whether the machine that leaves takes its own place, and so reboots into
// its boot medium once it is wiped. One that doesn't answer has to be booted by you.
func (b *bootstrapper) whoComes(ctx context.Context, l *leaver) error {
	if !b.o.reboot && l.node != nil && b.p.interactive() {
		pick, err := b.p.choose("Which machine takes its place?", []choice{
			{"itself", "it is installed again: once wiped it reboots, for its boot medium to start"},
			{"another", "this one switches itself off once it is wiped"},
		}, "itself")
		if err != nil {
			return err
		}

		b.o.reboot = pick == "itself"
	}

	b.o.reboot = b.o.reboot && l.node != nil
	if !b.o.reboot {
		return nil
	}

	iso, write := b.isoOf(l.doc), "thyra node flash "+l.m.Name+" --in-place"
	if iso == sharedToken {
		write = "thyra node flash " + iso
	}

	current, err := isoCurrent(ctx, b.w, &b.inv.Spec, b.w.ClusterDir(), iso, isoPath(b.w, iso, b.inv.Spec.Talos.Version))
	if err == nil && !current {
		warnf("the ISO on its boot medium is an old one: the cluster has other settings by now, or another Talos version")
		hintf("%s writes a new one first, while %s still runs", code(write), l.m.Name)
	}

	return err
}

// isoOf is the name of the ISO a machine booted from: its own, or the one that all have.
func (b *bootstrapper) isoOf(m *v1alpha1.Machine) string {
	if t, _ := b.w.ReadSecret(filepath.Join(workspace.NodesDir, sharedToken+".token")); t != "" && workspace.SHA256(t) == m.Spec.TokenSHA256 {
		return sharedToken
	}

	return m.Metadata.Name
}

// keepPrevious keeps a Machine for the one that takes its place.
func (b *bootstrapper) keepPrevious(m *v1alpha1.Machine) error {
	data, err := v1alpha1.Marshal(m)
	if err != nil {
		return err
	}

	return workspace.WritePrivate(b.w.File(workspace.WaitingDir, m.Metadata.Name, previousFile), data)
}

// previous is the Machine that one with this name takes the place of, or its own if it comes
// back, or nil.
func (b *bootstrapper) previous(name string) (*v1alpha1.Machine, error) {
	if m := b.back[name]; m != nil {
		return m, nil
	}

	m, err := readMachine(b.w.File(workspace.WaitingDir, name, previousFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}

	return m, err
}

// inherit gives a machine what the one before it had, but for a static address: it waits
// where DHCP has it, and staticAddresses sees to that. Another machine doesn't get the
// patches that go by the old hardware; it returns those, and what the documents of the
// static address say beside it.
func inherit(m, previous *v1alpha1.Machine) (left []yaml.Node) {
	m.Metadata = previous.Metadata
	m.Spec.Classes, m.Spec.Extensions = previous.Spec.Classes, previous.Spec.Extensions

	same, static := m.Spec.UUID == previous.Spec.UUID, staticOf(previous)

	for _, p := range previous.Spec.Patches {
		address := static != nil && static.replaces(&p)

		switch {
		case address && (same || isPlain(&p)):
		case address || !same && ofHardware(&p, previous):
			left = append(left, p)
		default:
			m.Spec.Patches = append(m.Spec.Patches, p)
		}
	}

	return left
}

// hardwareFields are what a selector (CEL) tells one disk or link from another by, on one
// machine only.
var hardwareFields = []string{"mac(", "hardware_addr", "permanent_addr", ".serial", ".wwid", ".uuid"}

// ofHardware reports whether a patch only fits the machine it was written for: it picks the
// install disk, or names something by its MAC address, its serial number or the like.
func ofHardware(p *yaml.Node, m *v1alpha1.Machine) bool {
	text, err := v1alpha1.Marshal(p)

	return readNetPatch(p).Kind == "UnattendedInstallConfig" || err == nil && slices.ContainsFunc(slices.Concat(hardwareFields, []string{m.Spec.MAC, m.Spec.Serial, m.Spec.UUID}), func(s string) bool {
		return s != "" && strings.Contains(string(text), s)
	})
}

// sayInherited shows what the new machine takes over, and what it doesn't.
func (b *bootstrapper) sayInherited(previous *v1alpha1.Machine) {
	m := v1alpha1.NewMachine(previous.Metadata.Name, v1alpha1.MachineSpec{})
	if b.o.reboot { // the same machine
		m.Spec.UUID = previous.Spec.UUID
	}

	left := inherit(m, previous)

	section("The machine in its place")
	okf("%s stays %s", ui.style(styleBold, m.Metadata.Name), map[bool]string{true: "a control plane", false: "a worker"}[previous.Spec.Role == render.RoleControlPlane])

	for _, kept := range []struct {
		what string
		list []string
	}{{"classes", m.Spec.Classes}, {"extensions", m.Spec.Extensions}} {
		if len(kept.list) > 0 {
			okf("it keeps the %s %s", kept.what, strings.Join(kept.list, ", "))
		}
	}

	if a := staticOf(previous); a != nil {
		okf("it keeps the address %s", a.address)
	}

	if len(m.Spec.Patches) > 0 {
		okf("it keeps the patches %s", strings.Join(patchNames(m.Spec.Patches), ", "))
	}

	if len(left) > 0 {
		warnf("only the same machine keeps these: %s", strings.Join(patchNames(left), ", "))
		hintf("they go by its hardware. For another one, git log -p -- %s has them", b.machinePath(m.Metadata.Name))
	}
}
