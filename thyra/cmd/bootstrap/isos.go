package bootstrap

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/vehagn/thyra/thyra/cmd/images"
	"github.com/vehagn/thyra/thyra/enrol"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// isos builds the boot ISOs that are not there yet, by their names: one per machine that is not in
// machines/ yet, or one that those of the same architecture share. An ISO that exists is used as it is: delete it to have it
// built again (after a change to the schematic, say).
func (b *bootstrapper) isos(ctx context.Context, names []string) (map[string]string, error) {
	missing := b.missing(names)

	isos := map[string]string{}
	if len(missing) == 0 {
		return isos, nil
	}

	ui.Section("Boot media")

	for _, n := range missing {
		arch := b.archFor(n)
		if b.o.SharedISO {
			n = workspace.SharedToken
		}

		iso := images.ISOName(n, arch)
		if isos[iso] != "" {
			continue
		}

		path, err := b.iso(ctx, n, arch)
		if err != nil {
			return nil, err
		}

		isos[iso] = path
	}

	return isos, nil
}

// iso is the boot ISO of a machine with an architecture, which is built unless it's there already. It has
// the extensions of the machine's classes too.
func (b *bootstrapper) iso(ctx context.Context, name, arch string) (string, error) {
	classes, err := b.isoClasses(name, arch)
	if err != nil {
		return "", err
	}

	iso := images.NewISO(b.w, b.inv, name, arch, classes)
	path := iso.Path()

	current, err := iso.Current(ctx)
	if err != nil {
		return "", err
	}

	if current {
		ui.OK("Using the existing %s %s", path, ui.Style(ui.Dim, "(delete it to build it again)"))

		return path, nil
	}

	if workspace.Exists(path) {
		ui.Info("%s was built with other settings, so we build it again. Make sure to write the new one to the boot medium", filepath.Base(path))
	}

	return b.buildISO(ctx, iso)
}

// isoClasses are the classes of the machines that an ISO is for: all of them if they share it, also those
// that started from it before, so that the next machine doesn't need another one.
func (b *bootstrapper) isoClasses(name, arch string) ([]string, error) {
	names := []string{name}

	var out []string

	if name == workspace.SharedToken {
		shared, err := images.SharedClasses(b.w, b.inv, arch)
		if err != nil {
			return nil, err
		}

		names, out = slices.Sorted(maps.Keys(b.roles)), shared
	}

	for _, n := range names {
		doc, err := b.newMachine(n, b.roles[n], enrol.Machine{})
		if err == nil {
			err = b.addClasses(doc)
		}

		if err != nil {
			return nil, err
		}

		out = append(out, doc.Spec.Classes...)
	}

	return out, nil
}

// sayBoot says how the machines get to start from their boot media.
func (b *bootstrapper) sayBoot(names []string, isos map[string]string) {
	flash := make([]string, 0, len(isos))
	for _, iso := range slices.Sorted(maps.Keys(isos)) {
		flash = append(flash, "thyra node flash "+iso)
	}

	if b.o.Reboot && len(b.leaving) > 0 { // it's still installed
		ui.Info("Restart %s, and start it from its boot medium. We ask before we wipe anything", strings.Join(names, ", "))
		ui.Hint("If its screen says \"already installed to disk\" and nothing happens here, its ISO is an older one. Restart it,")
		ui.Hint("and pick Reset system disk in the boot menu (it waits 10 seconds), which wipes its disk right away")

		return
	}

	// The machine that node replace has just wiped, or those that come back.
	if b.o.Reboot || !slices.ContainsFunc(names, func(n string) bool { return b.back[n] == nil }) {
		ui.Info("Boot %s from the same boot medium as before. No disk is touched before you say yes", strings.Join(names, ", "))
		ui.Hint("If %s doesn't start from it, the firmware may still be trying the wiped disk. Pick the medium", ui.Plural(len(names), "the machine", "a machine"))
		ui.Hint("in its boot menu instead. To write a new one, use %s", ui.Code(strings.Join(flash, ", ")))

		return
	}

	steps := []string{
		"In another terminal, write " + ui.Plural(len(flash), "the ISO to a", "each ISO to its") + " boot medium (e.g. a USB stick,",
		"an SD card, or an eMMC in an adapter) by running",
	}

	for _, f := range flash {
		steps = append(steps, "  `"+f+"`")
	}

	steps = append(steps, "Next, boot "+ui.Plural(len(names), "the", "each")+" machine from it. Put the disk you want to install on first",
		"in the firmware's boot order. As long as that disk is empty, the machine",
		"starts from the boot medium. No disk is touched before you say yes.")
	ui.Box("Your turn", steps...)
}
