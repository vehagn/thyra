package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	netconfig "github.com/siderolabs/talos/pkg/machinery/config/types/network"
	flag "github.com/spf13/pflag"
	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/cmd/images"
	"github.com/vehagn/thyra/thyra/cmd/setup"
	"github.com/vehagn/thyra/thyra/internal/clusterdir"
	"github.com/vehagn/thyra/thyra/internal/yamldoc"
	"github.com/vehagn/thyra/thyra/netdocs"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// NodeReplaceUsage is the help of thyra node replace.
const NodeReplaceUsage = `usage: thyra node replace <name> [flags]

Install a machine again, or put another one in its place under the same name. We first take the
machine out, like thyra node remove does. Next, we wait for the one that boots from the ISO with
that name, like thyra node add does.

It gets a new token, so the old boot ISO no longer works. If you install the same machine again,
we write the new ISO to its boot medium before we wipe it, or ask you to do it if we can't. With
--shared-iso, it boots from the ISO that the machines share, and that keeps its token.

If the machine doesn't answer, start it from the boot medium it has, which then keeps its token.
We ask before we wipe its disk.

The new machine takes over the role, the static address, and the classes, extensions, and
patches from git. Patches that go by the hardware, e.g. a MAC address or a serial number, are
only kept if it's the same machine. For another one, we go through the install disk and the
network ports again. The other machines are left alone. If it's interrupted, you can run it
again to continue.`

// CmdNodeReplace installs a machine again, or puts another one in its place.
func CmdNodeReplace(fs *flag.FlagSet) cli.Run {
	var o setup.Options

	fs.BoolVar(&o.Reboot, "reboot", false, "install the same machine again. It reboots into its boot medium once it's wiped (we ask if you leave this out, and with --yes the machine turns itself off)")
	setup.ArchFlag(fs, &o, "that of the machine it replaces")
	setup.EnrolFlags(fs, &o)
	fs.BoolVar(&o.Yes, "yes", false, "don't ask, wipe the disk the install selector picks, and stop where only you can decide")

	return func(ctx context.Context, names []string) error {
		if len(names) != 1 {
			return cli.WhichMachine(NodeReplaceUsage)
		}

		return onCluster(ctx, &o, "thyra node replace", slices.Concat(names, o.ArchArgs()), func(ctx context.Context, b *bootstrapper) error {
			return b.replace(ctx, names[0])
		})
	}
}

func (b *bootstrapper) replace(ctx context.Context, name string) error {
	if err := b.resume(); err != nil {
		return err
	}

	if err := b.allCommitted([]string{name}); err != nil {
		return err
	}

	if err := b.canInstall(ctx); err != nil {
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
	} else if !there && b.g.Committed(b.machinePath(name)) {
		if err := b.forgetMachine(ctx, name); err != nil {
			return err
		}
	}

	if b.back[name] != nil { // it starts from its boot medium, and keeps its Machine until it's settled
		return b.join(ctx, []string{name})
	}

	if previous != nil && b.waits(name) == nil {
		b.roles = map[string]string{name: previous.Spec.Role}
		b.sayInherited(previous)
	}

	return b.join(ctx, []string{name})
}

// whoComes settles whether the machine that leaves takes its own place, and so reboots into
// its boot medium once it is wiped. One that doesn't answer has to be booted by you, and is wiped from
// there.
func (b *bootstrapper) whoComes(ctx context.Context, l *leaver) error {
	if l.silent != nil && b.p.Interactive() {
		ui.Warn("%s doesn't answer%s: %s", l.m.Name, ui.Prefixed(" at ", l.m.Address), silence(l.silent))
	}

	if !b.o.Reboot && b.p.Interactive() {
		options := []ui.Choice{
			{Name: "itself", About: "we install it again. It reboots into its boot medium once it's wiped"},
			{Name: "another", About: "this one turns itself off once it's wiped"},
		}

		if l.silent != nil {
			options = []ui.Choice{
				{Name: "itself", About: "you start it from its boot medium, and we install it again from there"},
				{Name: "another", About: "this one is broken, or gone"},
			}
		}

		pick, err := b.p.Choose("Which machine takes its place?", options, "itself")
		if err != nil {
			return err
		}

		b.o.Reboot = pick == "itself"
	}

	if !b.o.Reboot || l.silent != nil { // its boot medium is out of our reach, so it keeps its token
		return nil
	}

	if b.o.SharedISO {
		iso := images.ISOName(workspace.SharedToken, l.m.Arch)

		classes, err := images.SharedClasses(b.w, b.inv, l.m.Arch)
		if err != nil {
			return err
		}

		current, err := images.ISOCurrent(ctx, b.w, images.ISOSpec(b.inv, workspace.SharedToken, l.m.Arch, classes), b.w.ClusterDir(), workspace.SharedToken, images.ISOPath(b.w, iso, b.inv.Spec.OS.Version))
		if err == nil && !current {
			ui.Warn("The ISO on its boot medium is probably an old one, since the cluster's settings or Talos version have changed")
			ui.Hint("To write a new one first, while %s still runs, use %s", l.m.Name, ui.Code("thyra node flash "+iso))
		}

		return err
	}

	bundle, err := b.w.Bundle()
	if err != nil {
		return err
	}

	med, err := b.medium(ctx, bundle, l.m, 0)

	switch {
	case err == nil:
		l.medium = &med
	case b.o.Yes:
		return fmt.Errorf("%s gets a new token, so its boot medium needs a new ISO, and we can't write that from here: %w. Run it without --yes, and we wait until you've done it", l.m.Name, err)
	}

	return nil
}

// renew gives a machine that's replaced a new token, and with that a new boot ISO, since the old one
// may be on a medium that somebody else has by now. A machine that comes back itself gets the ISO before it's
// wiped, since it boots from it next.
func (b *bootstrapper) renew(ctx context.Context, l *leaver) error {
	name := l.m.Name

	// An earlier run that got this far has done it, and its ISO may be on the medium already.
	if !b.o.SharedISO && !workspace.Exists(b.w.File(workspace.WaitingDir, name, workspace.PreviousFile)) {
		if err := b.forgetToken(name); err != nil {
			return err
		}
	}

	if err := b.keepPrevious(l.doc); err != nil {
		return err
	}

	if b.o.SharedISO || !b.o.Reboot {
		return nil
	}

	ui.Section("Boot medium")

	iso, err := b.iso(ctx, name, b.archFor(name))
	if err != nil {
		return err
	}

	if l.medium != nil {
		bundle, err := b.w.Bundle()
		if err != nil {
			return err
		}

		if err = b.flash(ctx, bundle, b.inv.Cluster.Endpoint, l.m, iso); err == nil || ctx.Err() != nil {
			return err
		}

		if !b.p.Interactive() {
			return fmt.Errorf("couldn't write the new ISO to %s's boot medium, so it stays in the cluster: %w", name, err)
		}

		ui.Warn("We couldn't write to its boot medium: %v", err)
	}

	ui.Box("Your turn", "In another terminal, write the new ISO to "+name+"'s boot medium by running", "  `thyra node flash "+name+"`",
		"and put it back in the machine. If it can't come out, you can also write to it",
		"from the inside by adding --in-place --disk <disk>.")
	b.p.ForgetTyped()

	ok, err := b.p.YesNo("Does "+name+" have the new ISO in it?", false)
	if err == nil && !ok {
		err = fmt.Errorf("stopped, and %s is still in the cluster. Run %s again once it has the new ISO", name, b.again())
	}

	return err
}

// fromMedium has a machine that doesn't answer come back from its boot medium. It's in the cluster until it's
// there, and you've said that its disk may be wiped (mayWipe), or have wiped it yourself.
func (b *bootstrapper) fromMedium(l *leaver) error {
	if err := b.returns(l.m); err != nil {
		return err
	}

	b.leaving[l.m.Name] = func(ctx context.Context) error {
		bundle, err := b.w.Bundle()
		if err != nil {
			return err
		}

		runner, done, err := b.checkout.Runner(ctx, bundle, l.rest)
		if err != nil {
			return err
		}
		defer done()

		l.runner = runner

		return b.goesFrom(ctx, l)
	}

	return b.reload()
}

// forgetToken throws away a machine's token, and the boot ISOs that have it. The next ISO gets a
// new one.
func (b *bootstrapper) forgetToken(name string) error {
	files, err := filepath.Glob(b.w.File(workspace.ISODir, name+"-v[0-9]*.iso*"))
	if err != nil {
		return err
	}

	for _, f := range append(files, b.w.File(workspace.NodesDir, name+".token")) {
		if err := os.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}

	return nil
}

// hasSharedToken reports whether a machine booted from the ISO that all of them have.
func (b *bootstrapper) hasSharedToken(m *v1alpha1.Machine) bool {
	t, _ := b.w.ReadSecret(filepath.Join(workspace.NodesDir, workspace.SharedToken+".token"))

	return t != "" && workspace.SHA256(t) == m.Spec.TokenSHA256
}

// keepPrevious keeps a Machine for the one that takes its place.
func (b *bootstrapper) keepPrevious(m *v1alpha1.Machine) error {
	data, err := yamldoc.Marshal(m)
	if err != nil {
		return err
	}

	return workspace.WritePrivate(b.w.File(workspace.WaitingDir, m.Metadata.Name, workspace.PreviousFile), data)
}

// previous is the Machine that one with this name takes the place of, or its own if it comes
// back, or nil.
func (b *bootstrapper) previous(name string) (*v1alpha1.Machine, error) {
	if m := b.back[name]; m != nil {
		return m, nil
	}

	m, err := clusterdir.ReadMachine(b.w.File(workspace.WaitingDir, name, workspace.PreviousFile))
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
	m.Spec.WaitForThyra, m.Spec.Arch = previous.Spec.WaitForThyra, previous.Spec.Arch

	same, static := m.Spec.UUID == previous.Spec.UUID, netdocs.StaticOf(previous)

	for _, p := range previous.Spec.Patches {
		address := static != nil && static.Replaces(&p)

		if !same && !address {
			var more bool
			if p, more = withoutMAC(p); !more {
				continue
			}
		}

		switch {
		case address && (same || netdocs.IsPlain(&p)):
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
	if d := netdocs.ReadDoc(&p); d.Kind != netconfig.BridgeKind || d.HardwareAddr == "" {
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
	d := netdocs.ReadDoc(p)
	text, err := yamldoc.Marshal(p)

	// Unless it makes way for a volume of the machine's own.
	without := d.Patch == "delete" && strings.HasSuffix(d.Kind, "VolumeConfig") && !slices.ContainsFunc(m.Spec.Patches, func(p yaml.Node) bool {
		o := netdocs.ReadDoc(&p)

		return o.Patch == "" && o.Kind == d.Kind && o.Name == d.Name
	})

	return d.Kind == "UnattendedInstallConfig" || without || err == nil && slices.ContainsFunc(slices.Concat(hardwareFields, []string{m.Spec.MAC, m.Spec.Serial, m.Spec.UUID}), func(s string) bool {
		return s != "" && strings.Contains(string(text), s)
	})
}

func waitWords(d v1alpha1.Duration) string {
	if d <= 0 {
		return "until we answer"
	}

	return time.Duration(d).String()
}

// sayInherited shows what the new machine takes over, and what it doesn't.
func (b *bootstrapper) sayInherited(previous *v1alpha1.Machine) {
	m := v1alpha1.NewMachine(previous.Metadata.Name, v1alpha1.MachineSpec{})
	if b.o.Reboot { // the same machine
		m.Spec.UUID = previous.Spec.UUID
	}

	left := inherit(m, previous)

	ui.Section("What %s keeps", m.Metadata.Name)
	ui.OK("Role: %s", cli.RoleWords(previous.Spec.Role))

	for _, kept := range []struct {
		what string
		list []string
	}{{"Classes", m.Spec.Classes}, {"Extensions", m.Spec.Extensions}} {
		if len(kept.list) > 0 {
			ui.OK("%s: %s", kept.what, strings.Join(kept.list, ", "))
		}
	}

	if m.Spec.Arch != "" && b.o.Arch == "" {
		ui.OK("Architecture: %s", m.Spec.Arch)
	}

	if a := netdocs.StaticOf(previous); a != nil {
		ui.OK("Address: %s", a.Address)
	}

	if d := m.Spec.WaitForThyra; d != nil {
		ui.OK("Waits for Thyra: %s", waitWords(*d))
	}

	if len(m.Spec.Patches) > 0 {
		ui.OK("Patches: %s", strings.Join(netdocs.PatchNames(m.Spec.Patches), ", "))
	}

	if len(left) > 0 {
		ui.Warn("These go by the old hardware, so only the same machine keeps them: %s", strings.Join(netdocs.PatchNames(left), ", "))
		ui.Hint("If another one needs them, you can find them with %s", ui.Code("git log -p -- "+b.machinePath(m.Metadata.Name)))
	}
}
