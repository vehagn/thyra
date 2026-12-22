package hardware

import (
	"cmp"
	"fmt"
	"net"
	"reflect"
	"slices"
	"strings"

	blockpb "github.com/siderolabs/talos/pkg/machinery/api/resource/definitions/block"
	"github.com/siderolabs/talos/pkg/machinery/api/resource/definitions/enums"
	networkpb "github.com/siderolabs/talos/pkg/machinery/api/resource/definitions/network"
	"github.com/siderolabs/talos/pkg/machinery/cel"
	"github.com/siderolabs/talos/pkg/machinery/cel/celenv"
	"github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/constants"
	"github.com/siderolabs/talos/pkg/machinery/nethelpers"
)

// Level is how much a finding matters.
type Level int

// Levels, least first.
const (
	OK Level = iota
	Info
	Warn
	Error
)

// Finding is one thing a check found.
type Finding struct {
	Level Level
	Topic string
	Text  string
	// Detail is more lines: the disks or links a selector matched, say.
	Detail []string
}

// Target is what a report is checked against: one machine of one cluster.
type Target struct {
	// Name is the Machine's name in machines/, or empty when there is no Machine yet.
	Name string
	// UUID is the Machine's spec.uuid, if it has one.
	UUID string
	// Config is the machine's rendered Talos config.
	Config []byte

	Arch         string
	Distribution string
	SecureBoot   bool
	// EnrolmentSerial is whether the enrolment URL carries ${serial}.
	EnrolmentSerial bool
	// Extensions are the schematic's official extensions, e.g. siderolabs/intel-ucode.
	Extensions []string
}

// Check compares a report with what the cluster's documents expect of the machine. It
// evaluates the same CEL selectors Talos will, against the disks and links in the
// report, and reports what each matches.
func Check(r *Report, t Target) ([]Finding, error) {
	c := &checker{r: r, t: t}

	cfg, err := configloader.NewFromBytes(t.Config)
	if err != nil {
		return nil, fmt.Errorf("the rendered config: %w", err)
	}

	c.identity()
	c.platform()

	install := c.installDisk(cfg)
	c.volumes(cfg, install)
	c.links(cfg)
	c.watchdog(cfg)
	c.encryption(cfg)
	c.extensions()
	c.health()

	for _, n := range r.Notes {
		c.add(Warn, "report", "%s", n)
	}

	return c.out, nil
}

type checker struct {
	r   *Report
	t   Target
	out []Finding
}

func (c *checker) add(l Level, topic, format string, a ...any) *Finding {
	c.out = append(c.out, Finding{Level: l, Topic: topic, Text: fmt.Sprintf(format, a...)})

	return &c.out[len(c.out)-1]
}

// badUUIDs are UUIDs firmware ships on every board alike.
var badUUIDs = map[string]bool{
	"00000000-0000-0000-0000-000000000000": true,
	"ffffffff-ffff-ffff-ffff-ffffffffffff": true,
	"03000200-0400-0500-0006-000700080009": true, // a common unfilled-in default
}

func (c *checker) identity() {
	u := c.r.System.UUID

	switch {
	case u == "":
		c.add(Error, "identity", "no SMBIOS UUID: Thyra and Talos tell machines apart by it (was the report made as root?)")
	case badUUIDs[u]:
		c.add(Error, "identity", "UUID %s is a firmware placeholder, likely the same on other boards: Thyra can't tell them apart", u)
	case c.t.UUID != "" && !strings.EqualFold(c.t.UUID, u):
		c.add(Error, "identity", "UUID %s, but machines/%s.yaml says %s: another machine, or the wrong report", u, c.t.Name, c.t.UUID)
	case c.t.UUID != "":
		c.add(OK, "identity", "UUID %s is %s's", u, c.t.Name)
	default:
		c.add(OK, "identity", "UUID %s", u)
	}

	if c.t.EnrolmentSerial && placeholder(c.r.System.Serial) == "" {
		c.add(Info, "identity", "the serial number is %q, no use as an id: set the Cluster's enrolment.serial: false", c.r.System.Serial)
	}
}

func (c *checker) platform() {
	arch := cmp.Or(c.t.Arch, "amd64")
	if c.r.System.Arch != arch {
		c.add(Error, "platform", "the machine is %s, the Cluster is %s", c.r.System.Arch, arch)
	} else {
		c.add(OK, "platform", "%s, booted %s", arch, strings.ToUpper(c.r.Firmware.Boot))
	}

	if !c.t.SecureBoot {
		return
	}

	switch {
	case c.r.Firmware.Boot != "uefi":
		c.add(Error, "secure boot", "the Cluster wants Secure Boot, but this Linux booted the legacy way: switch the firmware to UEFI")
	case c.r.Firmware.SetupMode != nil && *c.r.Firmware.SetupMode:
		c.add(OK, "secure boot", "the firmware is in Setup Mode: Talos's boot medium can enrol its keys")
	case c.r.Firmware.SecureBoot != nil && *c.r.Firmware.SecureBoot:
		c.add(Warn, "secure boot", "Secure Boot is on with someone else's keys: clear them (Setup Mode) in the firmware, or enrol yours by hand")
	default:
		c.add(Warn, "secure boot", "Secure Boot is off and the firmware is not in Setup Mode: reset its keys to Setup Mode in the firmware")
	}

	c.tpmFor("Secure Boot")
}

// tpmFor checks the TPM can seal keys as Talos does: TPM 2.0 with a sha256 PCR bank.
func (c *checker) tpmFor(what string) {
	tpm := c.r.TPM

	switch {
	case tpm == nil:
		c.add(Warn, "tpm", "no TPM found: %s's disk encryption needs a TPM 2.0 (it may be off in the firmware)", what)
	case tpm.Version != "2.0":
		c.add(Warn, "tpm", "TPM %s: %s needs a TPM 2.0", tpm.Version, what)
	case len(tpm.PCRBanks) > 0 && !slices.Contains(tpm.PCRBanks, "sha256"):
		c.add(Warn, "tpm", "the TPM has no active sha256 PCR bank (%s): turn it on in the firmware", strings.Join(tpm.PCRBanks, ", "))
	case !slices.Contains(tpm.Algorithms, "rsa2048") && len(tpm.Algorithms) > 0:
		c.add(Warn, "tpm", "the TPM refuses RSA-2048, the Secure Boot PCR key's type")
	default:
		c.add(OK, "tpm", "TPM 2.0%s", tpmDetail(tpm))
	}
}

func tpmDetail(t *TPM) string {
	var parts []string

	if t.Manufacturer != "" {
		parts = append(parts, strings.TrimSpace(t.Manufacturer+" "+t.Vendor))
	}

	if len(t.PCRBanks) > 0 {
		parts = append(parts, "banks "+strings.Join(t.PCRBanks, ", "))
	}

	if len(parts) == 0 {
		return ""
	}

	return " (" + strings.Join(parts, "; ") + ")"
}

// diskProtos are the report's disks as Talos's selectors see them, in the order Talos
// lists them: by kernel name.
func (c *checker) diskProtos() []*blockpb.DiskSpec {
	out := make([]*blockpb.DiskSpec, 0, len(c.r.Disks))

	for _, d := range c.r.Disks {
		s := d.DiskSpec
		out = append(out, &blockpb.DiskSpec{
			Size: s.Size, IoSize: uint64(s.IOSize), SectorSize: uint64(s.SectorSize), Readonly: s.Readonly,
			Model: s.Model, Serial: s.Serial, Modalias: s.Modalias, Wwid: s.WWID, BusPath: s.BusPath,
			SubSystem: s.SubSystem, Transport: s.Transport, Rotational: s.Rotational, Cdrom: s.CDROM,
			DevPath: s.DevPath, PrettySize: s.PrettySize, SecondaryDisks: s.SecondaryDisks, Uuid: s.UUID,
			Symlinks: s.Symlinks, FirmwareVersion: s.FirmwareVersion, DeviceMapperName: s.DeviceMapperName,
			DeviceMapperUuid: s.DeviceMapperUUID, DeviceMapperKind: s.DeviceMapperKind,
		})
	}

	return out
}

// matchDisks are the disks a selector picks, as Talos's MatchDisks does.
func (c *checker) matchDisks(expr cel.Expression, systemDisk string) ([]Disk, error) {
	var out []Disk

	for i, spec := range c.diskProtos() {
		ok, err := expr.EvalBool(celenv.DiskLocator(), map[string]any{
			"disk":        spec,
			"system_disk": systemDisk != "" && c.r.Disks[i].ID == systemDisk,
		})
		if err != nil {
			return nil, err
		}

		if ok {
			out = append(out, c.r.Disks[i])
		}
	}

	return out, nil
}

func describeDisk(d Disk) string {
	s := d.ID + "  " + cmp.Or(d.Model, "(no model)")

	if d.PrettySize != "" {
		s += ", " + d.PrettySize
	}

	if d.Transport != "" {
		s += ", " + d.Transport
	}

	if d.Serial != "" {
		s += ", serial " + d.Serial
	}

	if len(d.Holds) > 0 {
		s += ", holds " + strings.Join(d.Holds, ", ")
	}

	if d.RunningOS {
		s += "  (this Linux runs from it)"
	}

	return s
}

// installDisk is the disk Talos installs on, by the UnattendedInstallConfig's selector,
// else machine.install's.
func (c *checker) installDisk(cfg config.Config) string {
	var (
		expr *cel.Expression
		from string
		wipe bool
	)

	if u := cfg.UnattendedInstallConfig(); u != nil && !isNil(u) {
		e := u.VolumeSelector()
		expr, from, wipe = &e, "UnattendedInstallConfig", u.VolumeWipe()
	} else if m := cfg.Machine(); m != nil && !isNil(m) {
		e, err := m.Install().DiskMatchExpression()
		if err != nil {
			c.add(Error, "install disk", "machine.install.diskSelector: %v", err)

			return ""
		}

		if e != nil {
			expr, from = e, "machine.install.diskSelector"
		} else if path := m.Install().Disk(); path != "" {
			for _, d := range c.r.Disks {
				if d.DevPath == path || slices.Contains(d.Symlinks, path) {
					f := c.add(Warn, "install disk", "machine.install.disk %s is %s here, but a /dev name can change between boots: select by model or bus path", path, d.ID)
					f.Detail = []string{describeDisk(d)}

					return d.ID
				}
			}

			c.add(Error, "install disk", "machine.install.disk %s: no such disk here", path)

			return ""
		}
	}

	if expr == nil || expr.IsZero() {
		c.add(Info, "install disk", "the config names no install disk")

		return ""
	}

	matched, err := c.matchDisks(*expr, "")
	if err != nil {
		c.add(Error, "install disk", "%s %s: %v", from, expr, err)

		return ""
	}

	switch len(matched) {
	case 0:
		f := c.add(Error, "install disk", "%s matches no disk: %s", from, expr)
		for _, d := range c.r.Disks {
			f.Detail = append(f.Detail, "not "+describeDisk(d))
		}

		return ""
	case 1:
		verb := "installs on"
		if wipe {
			verb = "wipes and installs on"
		}

		f := c.add(OK, "install disk", "Talos %s %s: %s", verb, matched[0].ID, expr)
		f.Detail = []string{describeDisk(matched[0])}

		if matched[0].RunningOS {
			c.add(Warn, "install disk", "%s is the medium this Linux booted from: is that meant?", matched[0].ID)
		}
	default:
		f := c.add(Error, "install disk", "%s matches %d disks; Talos takes the first by kernel name, and kernel names can change between boots: %s", from, len(matched), expr)
		for _, d := range matched {
			f.Detail = append(f.Detail, describeDisk(d))
		}
	}

	return matched[0].ID
}

// volumes checks the disk selectors of system and user volumes.
func (c *checker) volumes(cfg config.Config, install string) {
	type sel struct {
		kind, name string
		expr       cel.Expression
	}

	var sels []sel

	if vols := cfg.Volumes(); vols != nil && !isNil(vols) {
		for _, name := range []string{constants.StatePartitionLabel, constants.EphemeralPartitionLabel} {
			if v, ok := vols.ByName(name); ok {
				if e, ok := v.Provisioning().DiskSelector().Get(); ok && !e.IsZero() {
					sels = append(sels, sel{"VolumeConfig", name, e})
				}
			}
		}
	}

	for _, v := range cfg.UserVolumeConfigs() {
		if e, ok := v.Provisioning().DiskSelector().Get(); ok && !e.IsZero() {
			sels = append(sels, sel{"UserVolumeConfig", v.Name(), e})
		}
	}

	for _, v := range cfg.RawVolumeConfigs() {
		if e, ok := v.Provisioning().DiskSelector().Get(); ok && !e.IsZero() {
			sels = append(sels, sel{"RawVolumeConfig", v.Name(), e})
		}
	}

	for _, v := range cfg.SwapVolumeConfigs() {
		if e, ok := v.Provisioning().DiskSelector().Get(); ok && !e.IsZero() {
			sels = append(sels, sel{"SwapVolumeConfig", v.Name(), e})
		}
	}

	for _, s := range sels {
		matched, err := c.matchDisks(s.expr, install)
		if err != nil {
			c.add(Error, "volumes", "%s %s: %v", s.kind, s.name, err)

			continue
		}

		if len(matched) == 0 {
			c.add(Warn, "volumes", "%s %s matches no disk: %s", s.kind, s.name, s.expr)

			continue
		}

		ids := make([]string, len(matched))
		for i, d := range matched {
			ids[i] = d.ID
		}

		f := c.add(OK, "volumes", "%s %s can go on %s", s.kind, s.name, strings.Join(ids, ", "))
		for _, d := range matched {
			f.Detail = append(f.Detail, describeDisk(d))
		}
	}
}

// linkProtos are the report's links as Talos's selectors see them, sorted by MAC as
// Talos sorts them for pattern aliases.
func (c *checker) linkProtos() ([]*networkpb.LinkStatusSpec, []Link) {
	links := slices.Clone(c.r.Links)
	slices.SortStableFunc(links, func(a, b Link) int {
		return strings.Compare(cmp.Or(a.PermanentAddr, a.HardwareAddr), cmp.Or(b.PermanentAddr, b.HardwareAddr))
	})

	out := make([]*networkpb.LinkStatusSpec, 0, len(links))

	for _, l := range links {
		hw, _ := net.ParseMAC(l.HardwareAddr)
		perm, _ := net.ParseMAC(l.PermanentAddr)

		spec := &networkpb.LinkStatusSpec{
			HardwareAddr: hw, PermanentAddr: perm, Mtu: l.MTU, BusPath: l.BusPath, Pciid: l.PCIID,
			Driver: l.Driver, DriverVersion: l.DriverVersion, FirmwareVersion: l.FirmwareVersion,
			ProductId: l.ProductID, VendorId: l.VendorID, Product: l.Product, Vendor: l.Vendor,
			LinkState: l.LinkState, SpeedMegabits: l.SpeedMegabits,
		}

		if t, err := nethelpers.LinkTypeString(l.Type); err == nil {
			spec.Type = enums.NethelpersLinkType(t)
		}

		if s, err := nethelpers.OperationalStateString(l.OperationalState); err == nil {
			spec.OperationalState = enums.NethelpersOperationalState(s)
		}

		if d, err := nethelpers.DuplexString(l.Duplex); err == nil {
			spec.Duplex = enums.NethelpersDuplex(d)
		}

		out = append(out, spec)
	}

	return out, links
}

func describeLink(l Link) string {
	s := l.Name + "  " + cmp.Or(l.PermanentAddr, l.HardwareAddr)

	if l.BusPath != "" {
		s += ", " + l.BusPath
	}

	if l.Driver != "" {
		s += ", " + l.Driver
	}

	if l.LinkState && l.SpeedMegabits > 0 {
		s += fmt.Sprintf(", link up at %d Mb/s", l.SpeedMegabits)
	} else if l.LinkState {
		s += ", link up"
	} else {
		s += ", no link"
	}

	return s
}

// links checks every LinkAliasConfig: Talos gives a fixed alias only to a selector that
// matches exactly one link, and skips it otherwise.
func (c *checker) links(cfg config.Config) {
	aliases := cfg.NetworkLinkAliasConfigs()
	if len(aliases) == 0 {
		return
	}

	slices.SortFunc(aliases, func(a, b config.NetworkLinkAliasConfig) int { return strings.Compare(a.Name(), b.Name()) })

	specs, links := c.linkProtos()
	taken := map[string]string{} // link name → alias

	for _, a := range aliases {
		var matched []Link

		for i, spec := range specs {
			ok, err := a.LinkSelector().EvalBool(celenv.LinkLocator(), map[string]any{"link": spec})
			if err != nil {
				c.add(Error, "links", "alias %s: %v", a.Name(), err)

				break
			}

			if ok {
				matched = append(matched, links[i])
			}
		}

		switch {
		case len(matched) == 0:
			f := c.add(Error, "links", "alias %s matches no link: %s", a.Name(), a.LinkSelector())
			for _, l := range c.r.Links {
				f.Detail = append(f.Detail, "not "+describeLink(l))
			}
		case len(matched) > 1 && !a.IsPatternAlias():
			f := c.add(Error, "links", "alias %s matches %d links, so Talos skips it: %s", a.Name(), len(matched), a.LinkSelector())
			for _, l := range matched {
				f.Detail = append(f.Detail, describeLink(l))
			}
		default:
			names := make([]string, 0, len(matched))

			for _, l := range matched {
				if prev, ok := taken[l.Name]; ok {
					c.add(Warn, "links", "%s already has alias %s, so Talos skips %s for it", l.Name, prev, a.Name())

					continue
				}

				taken[l.Name] = a.Name()
				names = append(names, l.Name)
			}

			if len(names) == 0 {
				continue
			}

			f := c.add(OK, "links", "alias %s is %s: %s", a.Name(), strings.Join(names, ", "), a.LinkSelector())
			for _, l := range matched {
				f.Detail = append(f.Detail, describeLink(l))

				if !l.LinkState {
					c.add(Info, "links", "%s (%s) has no link: is its cable in?", a.Name(), l.Name)
				}
			}
		}
	}
}

func (c *checker) watchdog(cfg config.Config) {
	rt := cfg.Runtime()
	if rt == nil || isNil(rt) {
		return
	}

	wd := rt.WatchdogTimer()
	if wd == nil || isNil(wd) {
		return
	}

	if len(c.r.Watchdogs) == 0 {
		c.add(Warn, "watchdog", "the config uses %s, but this Linux has no watchdog: is it on in the firmware, and its driver loaded?", wd.Device())

		return
	}

	var ids []string
	for _, w := range c.r.Watchdogs {
		ids = append(ids, w.Device+" "+w.Identity)
	}

	f := c.add(OK, "watchdog", "the config uses %s; this Linux has %d (Talos may number them differently, as it loads only some drivers)", wd.Device(), len(ids))
	f.Detail = ids
}

// encryption checks the TPM when a system volume's key is sealed to it.
func (c *checker) encryption(cfg config.Config) {
	vols := cfg.Volumes()
	if vols == nil || isNil(vols) {
		return
	}

	for _, name := range []string{constants.StatePartitionLabel, constants.EphemeralPartitionLabel} {
		v, ok := vols.ByName(name)
		if !ok {
			continue
		}

		enc := v.Encryption()
		if enc == nil || isNil(enc) {
			continue
		}

		for _, k := range enc.Keys() {
			if tpm := k.TPM(); tpm != nil && !isNil(tpm) {
				c.tpmFor(name + " encryption")

				return
			}
		}
	}
}

func (c *checker) extensions() {
	for _, h := range c.r.Hints() {
		if slices.Contains(c.t.Extensions, h.Extension) {
			c.add(OK, "extensions", "%s, for %s", h.Extension, h.Why)
		} else {
			c.add(Warn, "extensions", "%s is not in the schematic: %s", h.Extension, h.Why)
		}
	}
}

// health flags what will hurt later: failing disks, lost memory, hot drives.
func (c *checker) health() {
	for _, d := range c.r.Disks {
		s := d.SMART
		if s == nil {
			continue
		}

		switch {
		case s.Error != "":
			c.add(Info, "health", "%s: SMART unreadable: %s", d.ID, s.Error)
		case !s.Healthy:
			c.add(Error, "health", "%s (%s): SMART says unhealthy (critical warning 0x%x)", d.ID, d.Model, s.CriticalWarning)
		case s.MediaErrors > 0:
			c.add(Warn, "health", "%s (%s): %d media errors", d.ID, d.Model, s.MediaErrors)
		case s.PercentUsed >= 80:
			c.add(Warn, "health", "%s (%s): %d%% of its rated endurance used", d.ID, d.Model, s.PercentUsed)
		case s.WarningTemperature > 0 && s.Temperature >= s.WarningTemperature:
			c.add(Warn, "health", "%s (%s): %d °C, at or over its warning limit of %d °C: cooling?", d.ID, d.Model, s.Temperature, s.WarningTemperature)
		default:
			c.add(OK, "health", "%s (%s): healthy%s", d.ID, d.Model, figures(s))
		}
	}

	for _, e := range c.r.Memory.EDAC {
		switch {
		case e.Uncorrected > 0:
			c.add(Error, "health", "memory %s: %d uncorrected errors", e.Controller, e.Uncorrected)
		case e.Corrected > 0:
			c.add(Warn, "health", "memory %s: %d corrected errors", e.Controller, e.Corrected)
		default:
			c.add(OK, "health", "memory ECC on (%s), no errors", e.Name)
		}
	}
}

// figures are the SMART figures a drive reports; virtual disks report none.
func figures(s *SMART) string {
	var parts []string

	if s.Temperature > 0 {
		parts = append(parts, fmt.Sprintf("%d °C", s.Temperature))
	}

	if s.PowerOnHours > 0 {
		parts = append(parts, fmt.Sprintf("%d h powered on", s.PowerOnHours))
	}

	if s.DataWritten != "" {
		parts = append(parts, s.DataWritten+" written")
	}

	if len(parts) == 0 {
		return ""
	}

	return ", " + strings.Join(parts, ", ")
}

// isNil is whether an interface holds a nil pointer: Talos's config accessors return
// typed nils for documents that aren't there.
func isNil(v any) bool {
	if v == nil {
		return true
	}

	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice, reflect.Func:
		return rv.IsNil()
	}

	return false
}

// InstallDisks are the disks a machine config's install selector picks among disks (as
// Talos lists them), and the selector as written. No selector: "" and none.
func InstallDisks(cfg config.Config, disks []Disk) (string, []Disk, error) {
	var expr cel.Expression

	if u := cfg.UnattendedInstallConfig(); u != nil && !isNil(u) {
		expr = u.VolumeSelector()
	} else if m := cfg.Machine(); m != nil && !isNil(m) {
		e, err := m.Install().DiskMatchExpression()
		if err != nil {
			return "", nil, fmt.Errorf("machine.install.diskSelector: %w", err)
		}

		if e != nil {
			expr = *e
		}
	}

	if expr.IsZero() {
		return "", nil, nil
	}

	c := &checker{r: &Report{Disks: disks}}

	matched, err := c.matchDisks(expr, "")

	return expr.String(), matched, err
}

// DescribeDisk is a disk in one line: name, model, size, transport, serial.
func DescribeDisk(d Disk) string { return describeDisk(d) }
