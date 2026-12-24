package main

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"

	netconfig "github.com/siderolabs/talos/pkg/machinery/config/types/network"
	flag "github.com/spf13/pflag"
	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/internal/yamldoc"
	"github.com/vehagn/thyra/thyra/workspace"
)

const nodeReplaceUsage = `usage: thyra node replace <name> [flags]

Install a machine again, or put another one in its place under the same name. We first take the
machine out, like thyra node remove does. Next, we wait for the one that boots from the ISO with
that name, like thyra node add does.

The new machine takes over the role, the static address, and the classes, extensions, and
patches from git. Patches that go by the hardware, e.g. a MAC address or a serial number, are
only kept if it's the same machine. For another one, we go through the install disk and the
network ports again. The other machines are left alone. If it's interrupted, you can run it
again to continue.`

func cmdNodeReplace(fs *flag.FlagSet) run {
	var o bootstrapOptions

	fs.BoolVar(&o.reboot, "reboot", false, "install the same machine again. It reboots into its boot medium once it's wiped (we ask if you leave this out, and with --yes the machine turns itself off)")
	enrolFlags(fs, &o)
	fs.BoolVar(&o.yes, "yes", false, "don't ask, wipe the disk the install selector picks, and stop where only you can decide")

	return func(ctx context.Context, names []string) error {
		if len(names) != 1 {
			return whichMachine(nodeReplaceUsage)
		}

		return onCluster(ctx, &o, "thyra node replace", names, func(ctx context.Context, b *bootstrapper) error {
			return b.replace(ctx, names[0])
		})
	}
}

// previousFile is the Machine that a waiting machine takes the place of, beside its own. It is
// there until the new one is settled.
const previousFile = "previous.yaml"

func (b *bootstrapper) replace(ctx context.Context, name string) error {
	if err := b.resume(); err != nil {
		return err
	}

	if err := b.allCommitted([]string{name}); err != nil {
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
			{"itself", "we install it again. It reboots into its boot medium once it's wiped"},
			{"another", "this one turns itself off once it's wiped"},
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
		warnf("The ISO on its boot medium is probably an old one, since the cluster's settings or Talos version have changed")
		hintf("To write a new one first, while %s still runs, use %s", l.m.Name, code(write))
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
	data, err := yamldoc.Marshal(m)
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
// where DHCP has it, and staticAddress sees to that. Another machine doesn't get the
// patches that go by the old hardware; it returns those, and what the documents of the
// static address say beside it.
func inherit(m, previous *v1alpha1.Machine) (left []yaml.Node) {
	m.Metadata = previous.Metadata
	m.Spec.Classes, m.Spec.Extensions = previous.Spec.Classes, previous.Spec.Extensions

	same, static := m.Spec.UUID == previous.Spec.UUID, staticOf(previous)

	for _, p := range previous.Spec.Patches {
		address := static != nil && static.replaces(&p)

		if !same && !address {
			var more bool
			if p, more = withoutMAC(p); !more {
				continue
			}
		}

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

// withoutMAC is a patch without the MAC that a bridge takes from the machine's card, since
// another machine's is asked for anew (ownLinks). It reports whether the patch says any more.
func withoutMAC(p yaml.Node) (yaml.Node, bool) {
	if d := readNetPatch(&p); d.Kind != netconfig.BridgeKind || d.HardwareAddr == "" {
		return p, true
	}

	i := slices.IndexFunc(p.Content, func(n *yaml.Node) bool { return n.Value == "hardwareAddr" })
	p.Content = slices.Concat(p.Content[:i], p.Content[i+2:])

	return p, len(p.Content) > 6 // apiVersion, kind and name
}

// hardwareFields are what a selector (CEL) tells one disk or link from another by, on one
// machine only.
var hardwareFields = []string{"mac(", "hardware_addr", "permanent_addr", ".serial", ".wwid", ".uuid"}

// ofHardware reports whether a patch only fits the machine it was written for: it picks the
// install disk, leaves out a volume that its disks had no room for, or names something by its MAC
// address, its serial number or the like.
func ofHardware(p *yaml.Node, m *v1alpha1.Machine) bool {
	d := readNetPatch(p)
	text, err := yamldoc.Marshal(p)

	// Unless it makes way for a volume of the machine's own.
	without := d.Patch == "delete" && strings.HasSuffix(d.Kind, "VolumeConfig") && !slices.ContainsFunc(m.Spec.Patches, func(p yaml.Node) bool {
		o := readNetPatch(&p)

		return o.Patch == "" && o.Kind == d.Kind && o.Name == d.Name
	})

	return d.Kind == "UnattendedInstallConfig" || without || err == nil && slices.ContainsFunc(slices.Concat(hardwareFields, []string{m.Spec.MAC, m.Spec.Serial, m.Spec.UUID}), func(s string) bool {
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

	section("What %s keeps", m.Metadata.Name)
	okf("Role: %s", roleWords(previous.Spec.Role))

	for _, kept := range []struct {
		what string
		list []string
	}{{"Classes", m.Spec.Classes}, {"Extensions", m.Spec.Extensions}} {
		if len(kept.list) > 0 {
			okf("%s: %s", kept.what, strings.Join(kept.list, ", "))
		}
	}

	if a := staticOf(previous); a != nil {
		okf("Address: %s", a.address)
	}

	if len(m.Spec.Patches) > 0 {
		okf("Patches: %s", strings.Join(patchNames(m.Spec.Patches), ", "))
	}

	if len(left) > 0 {
		warnf("These go by the old hardware, so only the same machine keeps them: %s", strings.Join(patchNames(left), ", "))
		hintf("If another one needs them, you can find them with %s", code("git log -p -- "+b.machinePath(m.Metadata.Name)))
	}
}
