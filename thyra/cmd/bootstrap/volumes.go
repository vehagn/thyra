package bootstrap

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	blockconfig "github.com/siderolabs/talos/pkg/machinery/config/types/block"
	"github.com/siderolabs/talos/pkg/machinery/constants"
	"github.com/siderolabs/talos/pkg/machinery/imager/quirks"
	"github.com/siderolabs/talos/pkg/machinery/resources/block"

	"github.com/vehagn/thyra/thyra/hardware"
	"github.com/vehagn/thyra/thyra/internal/clusterdir"
	"github.com/vehagn/thyra/thyra/internal/yamldoc"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// The least that Talos needs of a disk by its documentation, and the least for a volume.
const (
	leastForTalos  = 10 * humanize.GByte
	leastForVolume = humanize.GByte
)

// partitions are what bootstrap --advanced asks about the disks, on the first machine of a
// cluster.
type partitions struct {
	disk hardware.Disk     // the one that Talos is installed on
	left map[string]uint64 // what each disk has left for volumes, by its name

	// encryption is that of Talos's own data, which a volume with a filesystem gets too.
	encryption string
	// What came of the answers: the names of the volumes, who gets what, and the documents.
	names, shares, docs []string
}

// wipedDisk is a disk that is wiped as well, so that a volume has room on it.
type wipedDisk struct {
	disk   hardware.Disk
	volume string
}

// disks are the machine's, as they are once the ones you said yes to are wiped.
func (hw *machineHardware) disks() []hardware.Disk {
	disks := slices.Clone(hw.report.Disks)

	for i, d := range disks {
		if slices.ContainsFunc(hw.wipe, func(x wipedDisk) bool { return x.disk.ID == d.ID }) {
			disks[i].Holds, disks[i].Free = nil, d.Size
		}
	}

	return disks
}

// settleDisks settles the disk that a machine installs on, and what else goes on its disks. With
// --advanced you're asked about the latter on the first machine of a cluster, and it holds for
// every one: each needs the room for it, or goes on without. One that differs from the others is
// asked about both.
func (b *bootstrapper) settleDisks(w *waitingMachine, first, again bool) error {
	made := w.hw.made
	w.hw.made = "" // its class is written again below

	if err := b.pickInstallDisk(w, again || w.hw.differs); err != nil {
		return err
	}

	w.hw.wipe, w.hw.keep, w.hw.without = nil, nil, nil

	ask, err := false, error(nil)

	switch {
	case w.hw.differs:
		ask, err = b.ownVolumes(w)
	case first:
		if ask, err = b.wantsVolumes(w); err == nil && ask {
			b.partitioned = true

			var x *partitions
			if x, err = b.askVolumes(w); err == nil && x != nil {
				err = x.write(b.w, w.hw.report.Disks)
			}
		}
	}

	if err != nil {
		return err
	}

	if err := b.placeVolumes(w, ask); err != nil || made == "" {
		return err
	}

	return b.makeClass(w, made)
}

// wantsVolumes reports whether to ask about the partitions: with --advanced, unless the config has
// some already, or because thyra init --advanced left the file for them. Once this run has asked,
// it does so again when you pick another install disk.
func (b *bootstrapper) wantsVolumes(w *waitingMachine) (bool, error) {
	if b.partitioned || !b.p.Interactive() {
		return b.partitioned, nil
	}

	data, err := os.ReadFile(b.w.ClusterDir(clusterdir.VolumesFile))
	if err == nil || !b.o.Advanced {
		return render.OnlyComments(data), nil
	}

	cfg, err := b.config(w)
	if err != nil {
		return false, err
	}

	talos, _ := cfg.Volumes().ByName(constants.EphemeralPartitionLabel)

	return len(hardware.Volumes(cfg)) == 0 && !blockconfig.ProvisioningRequested(talos.Provisioning()), nil
}

// askVolumes asks how much of its disk Talos may use, and what goes on the rest of it and on the
// other disks. The answers hold for every machine, unless this one differs. It's nil if there's no
// room for anything but Talos.
func (b *bootstrapper) askVolumes(w *waitingMachine) (*partitions, error) {
	x := &partitions{disk: w.hw.disk, left: map[string]uint64{}}
	talos := x.disk.Size - min(x.disk.Size, b.bootSize())
	split := talos >= leastForTalos+leastForVolume // else Talos needs all of it

	for _, d := range w.hw.report.Disks {
		if _, everywhere, err := diskSelector(d, w.hw.report.Disks); err == nil && everywhere && d.ID != x.disk.ID && !removable(d) && d.Size >= leastForVolume {
			x.left[d.ID] = d.Size
		}
	}

	if !split && len(x.left) == 0 {
		return nil, nil
	}

	var err error
	if x.encryption, err = b.encryption(w); err != nil {
		return nil, err
	}

	ui.Section("Partitions")

	if split {
		ui.Hint("Talos keeps container images, logs, and etcd's data on %s. How much it gets is settled at the", x.disk.ID)
		ui.Hint("install, so to change it later you have to reinstall the machine")
	}

	if !w.hw.differs {
		ui.Hint("Every machine gets the same partitions")
	}

	x.shares = []string{"all of " + x.disk.ID + " for Talos"}

	if split {
		if err := x.askTalos(b.p, talos); err != nil {
			return nil, err
		}
	}

	for more := true; more; {
		options := x.options(w.hw.report.Disks)
		if len(options) == 0 {
			break
		}

		if more, err = x.askVolume(b, w, options); err != nil {
			return nil, err
		}
	}

	return x, nil
}

// canEncrypt stops before the disks are wiped if the config has them encrypted with the TPM, and the
// machine can't do that: Talos would only find out half way through the installation.
func (b *bootstrapper) canEncrypt(w *waitingMachine) error {
	cfg, err := b.config(w)
	if err != nil {
		return err
	}

	tpm, secureBoot := false, false

	for _, name := range []string{constants.StatePartitionLabel, constants.EphemeralPartitionLabel} {
		v, _ := cfg.Volumes().ByName(name)
		if v.Encryption() == nil {
			continue
		}

		for _, k := range v.Encryption().Keys() {
			if t := k.TPM(); t != nil {
				tpm, secureBoot = true, secureBoot || t.CheckSecurebootOnEnroll()
			}
		}
	}

	has := func(b *bool) bool { return b == nil || *b } // Talos has the last word if it doesn't say

	var missing string

	switch r := w.hw.report; {
	case tpm && !has(r.TPM):
		missing = "it has no TPM 2.0. You may have to turn it on in the firmware, where it's often called Intel PTT or AMD fTPM"
	case secureBoot && !has(r.SecureBoot):
		missing = "Secure Boot is off. Put its firmware in setup mode, and start it from its boot medium again"
	default:
		return nil
	}

	return fmt.Errorf("stopped. The disks should be encrypted (%s), but %s can't do that, since %s. No disk has been touched. Run %s again to continue",
		b.w.Path(clusterdir.EncryptionFile), w.name(), missing, b.again())
}

// encryption is how a machine's config encrypts Talos's own data, as a part of a document.
func (b *bootstrapper) encryption(w *waitingMachine) (string, error) {
	cfg, err := b.config(w)
	if err != nil {
		return "", err
	}

	for _, d := range cfg.Documents() {
		if v, ok := d.(*blockconfig.VolumeConfigV1Alpha1); ok && v.MetaName == constants.EphemeralPartitionLabel && !v.EncryptionSpec.IsZero() {
			// A volume may outlive the installation, if it's on another disk, so its key can't depend on that.
			spec := v.EncryptionSpec
			spec.EncryptionKeys = slices.Clone(spec.EncryptionKeys)

			for i := range spec.EncryptionKeys {
				spec.EncryptionKeys[i].KeyLockToSTATE = nil
			}

			data, err := yamldoc.Marshal(map[string]any{"encryption": spec})

			return string(data), err
		}
	}

	return "", nil
}

// askTalos asks how much of its disk Talos gets, of at most this.
func (x *partitions) askTalos(p *ui.Prompter, most uint64) error {
	size, n, err := askSize(p, "How much of "+x.disk.ID+" should Talos use? (e.g. 100GB)", "Enter: all of it", leastForTalos, most, x.disk.ID)
	if err != nil || size == "" {
		return err
	}

	x.left[x.disk.ID] = most - n
	x.shares[0] = humanize.Bytes(n) + " for Talos"
	x.docs = append(x.docs, "# Talos's own partition: container images, logs, and etcd's data.\n"+
		"apiVersion: v1alpha1\nkind: VolumeConfig\nname: "+constants.EphemeralPartitionLabel+"\nprovisioning:\n  maxSize: "+size+"\n")

	return nil
}

// options are the disks with room for a volume, first the one that Talos is on.
func (x *partitions) options(disks []hardware.Disk) []ui.Choice {
	var options []ui.Choice

	for _, d := range disks {
		left := x.left[d.ID]
		with := "with " + humanize.Bytes(left) + " left"

		switch {
		case left < leastForVolume:
		case d.ID == x.disk.ID:
			options = slices.Insert(options, 0, ui.Choice{Name: d.ID, About: "the disk Talos is on, " + with})
		case left < d.Size:
			options = append(options, ui.Choice{Name: d.ID, About: strings.TrimSpace(d.Model + " " + with)})
		default:
			options = append(options, ui.Choice{Name: d.ID, About: strings.TrimPrefix(hardware.DescribeDisk(d), d.ID+"  ")})
		}
	}

	return options
}

// askVolume asks for one more volume, on one of these disks. It reports whether to ask for
// another.
func (x *partitions) askVolume(b *bootstrapper, w *waitingMachine, options []ui.Choice) (bool, error) {
	const none, filesystem, raw = "Enter: no more", "filesystem", "raw"

	name, err := b.p.AskValid("Add a volume? (Type a name for it, e.g. data)", none, func(v string) error {
		if v == none {
			return nil
		}

		return x.checkName(v)
	})
	if err != nil || name == none {
		return false, err
	}

	id := options[0].Name
	if len(options) == 1 {
		ui.Hint("It goes on %s, %s", id, options[0].About)
	} else if id, err = b.p.Choose("Which disk should "+name+" be on?", options, id); err != nil {
		return false, err
	}

	disks, wipe := w.hw.report.Disks, false
	d := disks[slices.IndexFunc(disks, func(d hardware.Disk) bool { return d.ID == id })]

	// A volume that is there from before stays (placeVolumes).
	if id != x.disk.ID && x.left[id] == d.Size && len(d.Holds) > 0 &&
		!slices.Contains(d.Holds, constants.UserVolumePrefix+name) && !slices.Contains(d.Holds, constants.RawVolumePrefix+name) {
		if wipe, err = b.askWipe(w, d, name); err != nil {
			return false, err
		}

		if !wipe && d.Free < leastForVolume {
			return true, nil
		}

		if !wipe {
			x.left[id] = d.Free
		}
	}

	size, n, err := askSize(b.p, "How big should "+name+" be? (e.g. 50GB)", "Enter: all that's left", leastForVolume, x.left[id], id)
	if err != nil {
		return false, err
	}

	what, err := b.p.Choose("What should "+name+" be?", []ui.Choice{
		{Name: filesystem, About: "pods find it in " + filepath.Join(constants.UserVolumeMountPoint, name)},
		{Name: raw, About: "a partition without a filesystem, e.g. for Ceph"},
	}, filesystem)
	if err != nil {
		return false, err
	}

	if what == raw && forCeph(name) != nil {
		ui.Warn("%s", forCeph(name))

		if name, err = b.p.AskValid("What should it be called instead?", "osd", func(v string) error {
			return cmp.Or(x.checkName(v), forCeph(v))
		}); err != nil {
			return false, err
		}
	}

	match := "system_disk"
	if id != x.disk.ID {
		match, _, _ = diskSelector(d, disks)
	}

	if wipe {
		w.hw.wipe = append(w.hw.wipe, wipedDisk{d, name})
	}

	x.add(d, match, name, size, n, what == raw)

	return true, nil
}

// add takes room for a volume on a disk, and writes its document: with a size, or for all that's
// left there.
func (x *partitions) add(d hardware.Disk, match, name, size string, n uint64, raw bool) {
	kind, about, encryption := "UserVolumeConfig", "Pods find it in "+filepath.Join(constants.UserVolumeMountPoint, name)+".", x.encryption
	if raw {
		kind, about, encryption = "RawVolumeConfig", "A partition without a filesystem, at /dev/disk/by-partlabel/"+constants.RawVolumePrefix+name+".", ""
	}

	share, sizes := humanize.Bytes(n), "minSize: "+size+"\n  maxSize: "+size

	switch {
	case size == "":
		share, sizes = "the rest", "minSize: 1GB"
		about += " Without a maxSize it gets all that's left."

		if n == d.Size {
			share = "all"
		}

		if d.ID != x.disk.ID {
			share += " of " + d.ID
		}
	case d.ID != x.disk.ID:
		share += " on " + d.ID
	}

	x.left[d.ID] -= n
	x.names, x.shares = append(x.names, name), append(x.shares, share+" for "+name)
	x.docs = append(x.docs, fmt.Sprintf("# %s\napiVersion: v1alpha1\nkind: %s\nname: %s\nprovisioning:\n  diskSelector:\n    match: %s\n  %s\n%s",
		about, kind, name, match, sizes, encryption))
}

// forCeph refuses a name that Ceph wouldn't take a raw volume by.
func forCeph(name string) error {
	if strings.Contains(name, "ceph") {
		return errors.New("Ceph skips a partition with ceph in its name")
	}

	return nil
}

var volumeName = regexp.MustCompile(`^[a-zA-Z0-9-]{1,34}$`)

// checkName accepts a name that Talos takes for a volume, if no other has it.
func (x *partitions) checkName(v string) error {
	switch {
	case !volumeName.MatchString(v):
		return errors.New("Use up to 34 letters, digits, and hyphens")
	case slices.Contains(x.names, v):
		return fmt.Errorf("%s is already there", v)
	}

	return nil
}

// askSize asks for a size, of what a disk has left. Enter is all of that, and then size is empty.
func askSize(p *ui.Prompter, question, enter string, least, left uint64, disk string) (size string, n uint64, err error) {
	size, err = p.AskValid(question, enter, func(v string) error {
		if v == enter {
			return nil
		}

		n, err = checkSize(v, least, left, disk)

		return err
	})
	if size == enter {
		return "", left, nil
	}

	return size, n, err
}

// checkSize reads a size as Talos does, from least to what a disk has left.
func checkSize(v string, least, left uint64, disk string) (uint64, error) {
	n, err := humanize.ParseBytes(v)

	switch {
	case err != nil || n < humanize.KByte || strings.Contains(v, ","): // no unit, or 1,5 for 1.5
		return 0, errors.New("Type a size with its unit, e.g. 50GB or 1.5TB")
	case n < least:
		return 0, fmt.Errorf("It has to be at least %s", humanize.Bytes(least))
	case n > left:
		return 0, fmt.Errorf("There's only %s left on %s", humanize.Bytes(left), disk)
	}

	return n, nil
}

const volumesHead = `# The machines' partitions, as you answered in thyra bootstrap --advanced. These are plain Talos
# documents. To add a volume, add it here, commit it, and run thyra sync. Talos then makes it where
# there's free space. Note that it takes a disk with an old MBR partition table for an empty one. How
# much Talos gets itself is settled when a machine is installed.
`

// who says who gets what.
func (x *partitions) who() string {
	shares := slices.Clone(x.shares)
	if last := len(shares) - 1; last > 0 {
		shares[last] = "and " + shares[last]
	}

	return strings.Join(shares, ", ")
}

// write writes the documents, if there are any, and says who gets what.
func (x *partitions) write(w *workspace.Workspace, disks []hardware.Disk) error {
	what := x.who()

	if len(x.docs) == 0 {
		ui.OK("%s", ui.Capitalise(what))

		if err := os.Remove(w.ClusterDir(clusterdir.VolumesFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	} else if err := clusterdir.WriteDoc(w, clusterdir.VolumesFile, []byte(volumesHead+"---\n"+strings.Join(x.docs, "---\n")), what); err != nil {
		return err
	}

	x.sayLeft(disks)

	return nil
}

// sayLeft names the disks that nothing goes on.
func (x *partitions) sayLeft(disks []hardware.Disk) {
	for _, d := range disks {
		if d.ID != x.disk.ID && x.left[d.ID] == d.Size {
			ui.Hint("%s is left as it is", d.ID)
		}
	}
}

// bootSize is what Talos takes of its disk beside its data: what it boots, and its own config.
func (b *bootstrapper) bootSize() uint64 {
	sizes := quirks.New(b.inv.Spec.Talos.Version).PartitionSizes()

	return sizes.UKIEFISize() + sizes.METASize() + sizes.StateSize()
}

// askWipe asks whether to wipe a disk that holds something, so that a volume can go on it.
func (b *bootstrapper) askWipe(w *waitingMachine, d hardware.Disk, volume string) (bool, error) {
	b.p.ForgetTyped()

	ok, err := b.p.YesNo(fmt.Sprintf("%s holds %s. Wipe it as well, to make room for %s?", d.ID, strings.Join(d.Holds, ", "), volume), false)
	if !ok {
		w.hw.keep = append(w.hw.keep, d.ID)
	}

	return ok, err
}

// placeVolumes checks that a machine's disks have the room for each volume of its config, and
// says so unless you were just asked about them.
func (b *bootstrapper) placeVolumes(w *waitingMachine, asked bool) error {
	for {
		cfg, err := b.config(w)
		if err != nil {
			return err
		}

		volumes, err := hardware.PlaceVolumes(cfg, w.hw.disks(), w.hw.disk.ID, b.bootSize())
		if err != nil {
			return fmt.Errorf("%s: %w", w.name(), err)
		}

		if changed, err := b.makeRoom(w, volumes); err != nil {
			return err
		} else if changed {
			continue
		}

		for _, v := range volumes {
			if v.There {
				ui.OK("%s is already on %s, and keeps what's on it", v.Name, v.Disk.ID)
			} else if !asked {
				ui.OK("There's room for %s on %s", v.Name, v.Disk.ID)
			}
		}

		return nil
	}
}

// makeRoom asks about the first of a machine's volumes that needs it, and reports whether there
// was one. A disk that holds something else is only wiped if you say so. Without the room, the
// machine goes on without the volume if you like.
func (b *bootstrapper) makeRoom(w *waitingMachine, volumes []hardware.Volume) (bool, error) {
	// free: it's the install disk, or you said no, or there's nothing on it but these volumes.
	free := func(d hardware.Disk) bool {
		return d.ID == w.hw.disk.ID || slices.Contains(w.hw.keep, d.ID) || !slices.ContainsFunc(d.Holds, func(h string) bool {
			return !slices.ContainsFunc(volumes, func(v hardware.Volume) bool { return v.Label == h })
		})
	}

	for _, v := range volumes {
		if v.There {
			continue
		}

		on := v.Taken
		if v.Disk != nil {
			on = []hardware.Disk{*v.Disk}
		}

		if i := slices.IndexFunc(on, func(d hardware.Disk) bool { return !free(d) }); i >= 0 {
			ok, err := b.askWipe(w, on[i], v.Name)
			if ok {
				w.hw.wipe = append(w.hw.wipe, wipedDisk{on[i], v.Name})
			}

			return true, err
		}

		if v.Disk == nil {
			return true, b.goWithout(w, v)
		}
	}

	return false, nil
}

// goWithout asks whether a machine goes on without a volume that it has no room for. Its own
// file then leaves the volume out.
func (b *bootstrapper) goWithout(w *waitingMachine, v hardware.Volume) error {
	where := "a disk that matches " + v.Selector
	if v.Selector == "system_disk" {
		where = w.hw.disk.ID
	}

	ui.Warn("%s needs at least %s on %s, and %s doesn't have that", v.Name, humanize.Bytes(v.Min), where, w.name())

	ok, err := b.p.YesNo(fmt.Sprintf("Continue without %s on %s?", v.Name, w.name()), true)
	if err != nil {
		return err
	}

	if !ok {
		return fmt.Errorf("stopped. No disk has been touched. Change the volume in %s/, and run %s again to continue", b.w.Path(), b.again())
	}

	patch, err := decodeDocs(dropDoc(v.Kind, v.Name))
	if err != nil {
		return err
	}

	w.hw.without = append(w.hw.without, patch...)
	ui.Item(filepath.Join(render.MachinesFolder, w.name()+".yaml"), "without "+v.Name)

	return nil
}

// wipeDisks wipes the disks that volumes need, while the machines still wait: Talos only makes a
// volume where it sees free space.
func (b *bootstrapper) wipeDisks(ctx context.Context, machines []*waitingMachine) error {
	for _, w := range machines {
		if len(w.hw.wipe) == 0 {
			continue
		}

		now, err := b.answers(ctx, w)
		if err != nil {
			return err
		}

		for _, x := range w.hw.wipe {
			// A machine that was turned off and on may have other names for its disks.
			if !slices.ContainsFunc(now.report.Disks, func(d hardware.Disk) bool { return hardware.DescribeDisk(d) == hardware.DescribeDisk(x.disk) }) {
				return fmt.Errorf("stopped. %s on %s isn't the disk it was when you said yes, so it's left as it is. Run %s again to continue", x.disk.ID, w.name(), b.again())
			}

			if err := b.wipeDisk(ctx, w.keys, w.doc.Spec.Address, x.disk.ID); err != nil {
				return fmt.Errorf("couldn't wipe %s on %s: %w. Run %s again to continue", x.disk.ID, w.name(), err, b.again())
			}

			ui.OK("%s on %s is wiped, and has room for %s", x.disk.ID, w.name(), x.volume)
		}
	}

	return nil
}

// checkVolumes waits until a machine that was just installed has its volumes. It runs without
// them too, so if one doesn't come that's only a warning.
func (b *bootstrapper) checkVolumes(ctx context.Context, bundle *secrets.Bundle, m render.Machine, config []byte) error {
	cfg, err := configloader.NewFromBytes(config)
	if err != nil {
		return err
	}

	volumes := hardware.Volumes(cfg)
	if len(volumes) == 0 {
		return nil
	}

	names, why := make([]string, len(volumes)), ""
	for i, v := range volumes {
		names[i] = v.Name
	}

	what := fmt.Sprintf("%s's %s ready (%s)", m.Name, ui.Plural(len(names), "volume is", "volumes are"), strings.Join(names, ", "))

	err = ui.Poll(ctx, what, min(b.o.Timeout, 2*time.Minute), 5*time.Second, func(ctx context.Context) (bool, error) {
		made, err := b.volumes(ctx, bundle, m.Address)
		if err != nil {
			return false, err
		}

		for _, v := range volumes {
			if s := made[v.Label]; s.Phase != block.VolumePhaseReady {
				is := s.Phase.String() + ui.Prefixed(": ", s.ErrorMessage)
				why = fmt.Sprintf("The volume %s isn't ready on %s (%s)", v.Name, m.Name, is)

				return false, fmt.Errorf("%s: %s", v.Name, is)
			}
		}

		return true, nil
	})
	if err == nil || ctx.Err() != nil {
		return ctx.Err()
	}

	ui.Warn("%s", cmp.Or(why, ui.Capitalise(err.Error())))
	ui.Hint("The machine runs without it for now. You can take a look with %s", ui.Code("talosctl -n "+m.Address+" get volumestatus"))

	return nil
}
