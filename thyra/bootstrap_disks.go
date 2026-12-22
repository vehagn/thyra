package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/hardware"
	"github.com/vehagn/thyra/thyra/render"
)

// errInstallDisk stops bootstrap before a machine gets a config whose install selector
// picks no disk, or more than one: Talos would take the first by kernel name and wipe it.
var errInstallDisk = errors.New("the install disk selector must pick exactly one disk")

const installFile = "common/install.yaml"

// installDisks evaluates a machine's install selector, in its config as it stands, against
// its disks. It returns the selector and the disks it picks.
func (b *bootstrapper) installDisks(w *waitingMachine) (string, []hardware.Disk, error) {
	r, cluster, err := b.renderer(w.keys)
	if err != nil {
		return "", nil, err
	}

	doc, err := w.machine()
	if err != nil {
		return "", nil, err
	}

	patches, err := doc.Spec.PatchDocuments()
	if err != nil {
		return "", nil, fmt.Errorf("%s: %w", w.name(), err)
	}

	m := render.Machine{Name: w.name(), Role: doc.Spec.Role, UUID: doc.Spec.UUID}
	for i, p := range patches {
		m.Patches = append(m.Patches, render.Document{Name: fmt.Sprintf("%s spec.patches[%d]", w.name(), i), Data: p})
	}

	res, err := r.Machine(cluster, m)
	if err != nil {
		return "", nil, fmt.Errorf("%s: rendering its config: %w", w.name(), err)
	}

	cfg, err := configloader.NewFromBytes(res.Config)
	if err != nil {
		return "", nil, fmt.Errorf("%s: %w", w.name(), err)
	}

	expr, matched, err := hardware.InstallDisks(cfg, w.hw.report.Disks)
	if err != nil {
		return "", nil, fmt.Errorf("%s: install disk selector: %w", w.name(), err)
	}

	return expr, matched, nil
}

// pickInstallDisk settles the disk a machine installs on, before Talos touches any. If its
// selector picks exactly one there is nothing to ask, unless again: then, and when it picks
// none or several, you pick the disk, and a selector for it is written (selectDisk). With
// --yes nothing is guessed: it is an error.
func (b *bootstrapper) pickInstallDisk(w *waitingMachine, again bool) error {
	expr, matched, err := b.installDisks(w)
	if err != nil {
		return err
	}

	if len(matched) == 1 && !again {
		w.hw.disk = matched[0]
		okf("it installs on %s, which %s picks", ui.style(styleBold, matched[0].ID), expr)

		return nil
	}

	disks := w.hw.report.Disks

	picks := "none of its disks"
	if len(matched) > 1 {
		picks = fmt.Sprintf("%d of its disks", len(matched))
	}

	if !b.p.interactive() {
		return fmt.Errorf("%w: on %s, %s picks %s. Nothing is wiped: make it pick one in %s/%s, or run thyra bootstrap without --yes and pick the disk",
			errInstallDisk, w.name(), expr, picks, b.w.Path(), installFile)
	}

	if len(matched) != 1 {
		warnf("%s picks %s", expr, picks)
	}

	options := make([]choice, len(disks))
	for i, d := range disks {
		options[i] = choice{d.ID, strings.TrimPrefix(hardware.DescribeDisk(d), d.ID+"  ")}
	}

	pick, err := b.p.choose("Which disk should Talos install on? It wipes it", options, likelyDisk(matched, disks))
	if err != nil {
		return err
	}

	d := disks[slices.IndexFunc(disks, func(d hardware.Disk) bool { return d.ID == pick })]

	if len(matched) == 1 && matched[0].ID == d.ID {
		w.hw.disk = d

		return nil
	}

	return b.selectDisk(w, d)
}

// likelyDisk is the disk to offer: the one the selector picks, else the only one that is
// neither a USB disk nor an SD card or eMMC. Where there is a choice it is none.
func likelyDisk(matched, disks []hardware.Disk) string {
	if len(matched) != 1 {
		matched = slices.DeleteFunc(slices.Clone(disks), func(d hardware.Disk) bool {
			return d.Transport == "usb" || d.Transport == "mmc"
		})
	}

	if len(matched) != 1 {
		return ""
	}

	return matched[0].ID
}

// selectDisk makes a machine's config pick disk d. The selector goes into
// common/install.yaml, for every machine built the same, if each machine settled so far
// still gets its own disk by it. Else, and when machines are installed by the one there
// already, it goes into this machine's own Machine.
func (b *bootstrapper) selectDisk(w *waitingMachine, d hardware.Disk) error {
	sel, everywhere, err := diskSelector(d, w.hw.report.Disks)
	if err != nil {
		return fmt.Errorf("%s: %w", w.name(), err)
	}

	w.hw.disk, w.hw.install = d, nil

	file := filepath.Join(b.w.ClusterDir(), installFile)

	if before, err := os.ReadFile(file); err == nil && everywhere && len(b.inv.Machines) == 0 {
		if setInstallSelector(file, sel) == nil && b.disksStand() {
			item(filepath.Join(b.w.Path(), installFile), sel)

			return nil
		}

		if err := os.WriteFile(file, before, 0o644); err != nil {
			return err
		}
	}

	w.hw.install = &yaml.Node{}

	if err := w.hw.install.Encode(installPatch{"v1alpha1", "UnattendedInstallConfig", provisioning{celMatch{sel}}}); err != nil {
		return err
	}

	item(filepath.Join(render.MachinesFolder, w.name()+".yaml"), sel)

	return nil
}

// installPatch is the part of Talos's UnattendedInstallConfig that says which disk, for a
// machine whose disk differs from the others'.
type installPatch struct {
	APIVersion   string       `yaml:"apiVersion"`
	Kind         string       `yaml:"kind"`
	Provisioning provisioning `yaml:"provisioning"`
}

type provisioning struct {
	DiskSelector celMatch `yaml:"diskSelector"`
}

type celMatch struct {
	Match string `yaml:"match"`
}

// disksStand reports whether each machine settled so far installs on the disk settled for
// it, by its config as it stands.
func (b *bootstrapper) disksStand() bool {
	for _, w := range b.unsettled() {
		if w.hw == nil || w.hw.disk.ID == "" {
			continue
		}

		if _, matched, err := b.installDisks(w); err != nil || len(matched) != 1 || matched[0].ID != w.hw.disk.ID {
			return false
		}
	}

	return true
}

// diskSelector is a CEL selector that picks d alone among disks. everywhere says that it
// does on each machine built the same: by model, else by where the disk sits (its bus
// path). Two of a model on one bus are told apart by serial number, on this machine alone.
func diskSelector(d hardware.Disk, disks []hardware.Disk) (sel string, everywhere bool, err error) {
	alone := func(same func(hardware.Disk) bool) bool {
		return !slices.ContainsFunc(disks, func(x hardware.Disk) bool { return x.ID != d.ID && same(x) })
	}

	switch {
	case d.Model != "" && alone(func(x hardware.Disk) bool { return x.Model == d.Model && x.Transport == d.Transport }):
		return fmt.Sprintf("disk.transport == %q && disk.model == %q", d.Transport, d.Model), true, nil
	case d.BusPath != "" && alone(func(x hardware.Disk) bool { return x.BusPath == d.BusPath }):
		return fmt.Sprintf("disk.bus_path == %q", d.BusPath), true, nil
	case d.Serial != "" && alone(func(x hardware.Disk) bool { return x.Serial == d.Serial }):
		return fmt.Sprintf("disk.serial == %q", d.Serial), false, nil
	}

	return "", false, fmt.Errorf("nothing tells %s from another disk here: not its model, bus path or serial number", d.ID)
}

var matchLine = regexp.MustCompile(`(?m)^(\s*match:\s*).*$`)

// setInstallSelector replaces the install disk selector in common/install.yaml, keeping
// the rest of the file.
func setInstallSelector(file, sel string) error {
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}

	if n := len(matchLine.FindAllIndex(data, -1)); n != 1 {
		return fmt.Errorf("%s: want one match: line to replace, found %d: set it to %s", file, n, sel)
	}

	loc := matchLine.FindSubmatchIndex(data)
	out := append(append(append([]byte{}, data[:loc[3]]...), sel...), data[loc[1]:]...)

	return os.WriteFile(file, out, 0o644)
}
