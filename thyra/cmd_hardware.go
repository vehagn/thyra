package main

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/siderolabs/talos/pkg/machinery/resources/block"

	"github.com/vehagn/thyra/thyra/hardware"
	"github.com/vehagn/thyra/thyra/render"
)

const hardwareReportUsage = `thyra hardware report [flags]: what this machine is, for its Talos config

Write down what a machine is made of, before Talos runs on it. Run this on the machine itself, as
root, from any Linux that it boots, e.g. a Debian or Ubuntu live image. Get the linux-amd64 or
linux-arm64 binary there with a USB stick or curl.

We read its UUID, firmware, Secure Boot, CPU, memory, TPM, disks and their health, network ports,
PCI devices, and watchdogs, and write them to one file. Nothing is changed on the machine.

Disks and ports have the names that Talos's selectors use (disk.model, link.bus_path, ...), so you
can write selectors from the report. Copy the file to your computer, and check if the cluster's
config fits it with thyra hardware check.
`

const hardwareCheckUsage = `thyra hardware check <report>... [flags]: will the cluster's config fit this machine?

Check if the cluster's config fits a machine, going by its report from thyra hardware report. We
make its config as thyra sync would, and try it on the hardware in the report as Talos would:

  · the install disk has to be exactly one, and not the stick that the live Linux ran from
  · every volume needs a disk, and every named port has to be exactly one
  · the UUID, the architecture, Secure Boot, and the TPM have to be right
  · the hardware may want system extensions that the cluster doesn't have
  · disks and memory should be healthy

A machine that isn't in machines/ yet is checked as --role, in --class. If something would fail, the
exit code is 1.
`

// cmdHardwareReport collects this machine's hardware report.
func cmdHardwareReport(args []string) error {
	fs := flag.NewFlagSet("hardware report", flag.ContinueOnError)
	name := fs.String("name", "", "the machine's name in the report (default: this Linux's hostname)")
	out := fs.String("o", "", "where to write the report, or - for standard output (default <name>-hardware.yaml)")
	noSMART := fs.Bool("no-smart", false, "don't read the disks' health (SMART)")

	if _, err := parseArgs(fs, args); err != nil {
		return err
	}

	if !hardware.Supported {
		_, err := hardware.Collect(context.Background(), hardware.Options{})

		return err
	}

	if *name == "" {
		h, _ := os.Hostname()
		*name = strings.ToLower(cmp.Or(h, "machine"))
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	reading := begin("Reading this machine's hardware")

	r, err := hardware.Collect(ctx, hardware.Options{Name: *name, Thyra: version, SMART: !*noSMART})
	if err != nil {
		reading.fail("Couldn't read the hardware (%v)", err)

		return err
	}

	reading.succeed("read %s", *name)

	data, err := r.Marshal()
	if err != nil {
		return err
	}

	path := cmp.Or(*out, *name+"-hardware.yaml")

	if path == "-" {
		if _, err := os.Stdout.Write(data); err != nil {
			return err
		}
	} else if err := os.WriteFile(path, data, 0o644); err != nil { //nolint:gosec // nothing secret
		return err
	}

	summarise(r)

	if path != "-" {
		box("Next",
			"Copy "+path+" to your computer, and check it in the cluster's repository:",
			"  `thyra hardware check "+filepath.Base(path)+"`")
	}

	return nil
}

// summarise prints a report for a person.
func summarise(r *hardware.Report) {
	s := r.System

	section("System")
	infof("%s", cmp.Or(strings.TrimSpace(s.Manufacturer+" "+s.Product), s.Model, "unknown machine (no SMBIOS)"))
	infof("uuid %s%s", ui.style(styleBold, cmp.Or(s.UUID, "unknown")), dimIf(s.Serial != "", ", serial "+s.Serial))
	infof("%s, %s boot%s", s.Arch, strings.ToUpper(r.Firmware.Boot), secureBootText(r.Firmware))

	if s.BIOS.Version != "" {
		infof("firmware %s %s %s", s.BIOS.Vendor, s.BIOS.Version, s.BIOS.ReleaseDate)
	}

	infof("%s, %d threads%s%s", cmp.Or(r.CPU.Model, "CPU"), r.CPU.Threads, dimIf(r.CPU.Level != "", ", "+r.CPU.Level), dimIf(r.CPU.Virtualisation != "", ", "+r.CPU.Virtualisation))

	mem := r.Memory.Total + " memory"
	if r.Memory.ECC != "" {
		mem += ", ECC " + r.Memory.ECC
	}

	for _, e := range r.Memory.EDAC {
		mem += fmt.Sprintf(", %s %s (%d corrected, %d uncorrected)", e.Controller, e.Name, e.Corrected, e.Uncorrected)
	}

	infof("%s", mem)

	if t := r.TPM; t != nil {
		tpm := "TPM " + t.Version
		if t.Manufacturer != "" {
			tpm += " " + strings.TrimSpace(t.Manufacturer+" "+t.Vendor) + " " + t.FirmwareVersion
		}

		if len(t.PCRBanks) > 0 {
			tpm += ", banks " + strings.Join(t.PCRBanks, " ")
		}

		if len(t.Algorithms) > 0 {
			tpm += ", takes " + strings.Join(t.Algorithms, " ")
		}

		if len(t.Refuses) > 0 {
			tpm += ", refuses " + strings.Join(t.Refuses, " ")
		}

		infof("%s", tpm)
	} else {
		infof("no TPM")
	}

	for _, w := range r.Watchdogs {
		infof("watchdog %s %s, max %d s", w.Device, w.Identity, w.MaxTimeout)
	}

	section("Disks %s", ui.style(styleDim, "(select them by model, wwid, or bus_path, since their names can change)"))

	for _, d := range r.Disks {
		line := fmt.Sprintf("%s  %s  %s", ui.style(styleBold, d.ID), cmp.Or(d.Model, "(no model)"), d.PrettySize)
		if d.Transport != "" {
			line += ", " + d.Transport
		}

		if d.Serial != "" {
			line += ", serial " + d.Serial
		}

		if d.RunningOS {
			line += ui.style(styleDim, "  this Linux runs from it")
		}

		infof("%s", line)

		if sm := d.SMART; sm != nil && sm.Error == "" && sm.Message == "" {
			health := "healthy"
			if !sm.Healthy {
				health = ui.style(styleErr, "UNHEALTHY")
			}

			hintf("SMART %s%s", health, smartFigures(&sm.SMARTStatusSpec, sm.DataWritten))
		}
	}

	section("Links %s", ui.style(styleDim, "(select them by bus_path or permanent_addr)"))

	for _, l := range r.Links {
		state := "no link"
		if l.LinkState {
			state = "link up"
			if l.SpeedMegabits > 0 {
				state = fmt.Sprintf("%d Mb/s", l.SpeedMegabits)
			}
		}

		infof("%s  %s  %s, %s, %s", ui.style(styleBold, l.Name), cmp.Or(l.PermanentAddr, l.HardwareAddr), cmp.Or(l.BusPath, "no bus path"), cmp.Or(l.Driver, "no driver"), state)

		if l.Product != "" {
			hintf("%s %s", l.Vendor, l.Product)
		}
	}

	if hints := r.Hints(); len(hints) > 0 {
		section("System extensions we suggest")

		for _, h := range hints {
			infof("%s  %s", ui.style(styleBold, h.Extension), ui.style(styleDim, h.Why))
		}
	}

	if len(r.Notes) > 0 {
		section("What we couldn't read")

		for _, n := range r.Notes {
			warnf("%s", n)
		}
	}
}

// smartFigures are the SMART figures a drive reports; virtual disks report none.
func smartFigures(s *block.SMARTStatusSpec, written string) string {
	var parts []string

	if s.Temperature > 0 {
		parts = append(parts, fmt.Sprintf("%d °C", s.Temperature))
	}

	if s.PowerOnHours > 0 {
		parts = append(parts, fmt.Sprintf("%d h on", s.PowerOnHours))
	}

	if s.DevType == "nvme" {
		parts = append(parts, fmt.Sprintf("%d%% used", s.PercentUsed))
	}

	if written != "" {
		parts = append(parts, written+" written")
	}

	if len(parts) == 0 {
		return ""
	}

	return ", " + strings.Join(parts, ", ")
}

func secureBootText(f hardware.Firmware) string {
	if f.Boot != "uefi" {
		return ""
	}

	switch {
	case f.SetupMode != nil && *f.SetupMode:
		return ", Secure Boot in setup mode (no keys yet)"
	case f.SecureBoot != nil && *f.SecureBoot:
		return ", Secure Boot on"
	case f.SecureBoot != nil:
		return ", Secure Boot off"
	}

	return ""
}

func dimIf(cond bool, s string) string {
	if !cond {
		return ""
	}

	return s
}

// cmdHardwareCheck checks reports against the cluster's documents.
func cmdHardwareCheck(args []string) error {
	fs := flag.NewFlagSet("hardware check", flag.ContinueOnError)
	dir := fs.String("dir", clusterDir(), "the folder with cluster.yaml (THYRA_DIR, else THYRA_PATH; in a workspace, its own)")
	role := fs.String("role", render.RoleControlPlane, "the role of a machine not in machines/ yet: controlplane or worker")
	var classes stringList
	fs.Var(&classes, "class", "a class (folder under classes/) of a machine not in machines/ yet; repeat for more")

	paths, err := parseArgs(fs, args)
	if err != nil {
		return err
	}

	if len(paths) == 0 {
		return missing("a report, which thyra hardware report makes on each machine", "thyra hardware check <report>...")
	}

	if *role != render.RoleControlPlane && *role != render.RoleWorker {
		return fmt.Errorf("--role has to be controlplane or worker, not %q", *role)
	}

	inv, err := render.LoadInventory(*dir)
	if err != nil {
		return err
	}

	vars, err := inv.Vars()
	if err != nil {
		return err
	}

	r := &render.Renderer{Dir: *dir, TalosVersion: inv.Spec.Talos.Version, Vars: vars}
	if r.Secrets, err = render.ThrowawaySecrets(r.TalosVersion); err != nil {
		return err
	}

	if inv.Cluster.Endpoint == "" {
		inv.Cluster.Endpoint = "https://192.0.2.10:6443"
	}

	extensions := inv.Spec.Talos.Schematic.Customization.SystemExtensions.OfficialExtensions

	failed := false
	seen := map[string]string{} // uuid → report

	for _, path := range paths {
		rep, err := hardware.Load(path)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}

		m, known := machineFor(inv, rep)
		if !known {
			m = render.Machine{Name: rep.Metadata.Name, Role: *role, UUID: rep.System.UUID, Classes: classes}
		}

		section("%s %s", m.Name, ui.style(styleDim, "("+path+", read "+rep.Collected.At.Format("2006-01-02")+")"))

		if !known {
			infof("It isn't in machines/ yet, so we check it as a %s%s", m.Role, dimIf(len(classes) > 0, " in "+strings.Join(classes, ", ")))
		}

		if other, ok := seen[rep.System.UUID]; ok && rep.System.UUID != "" {
			warnf("%s has the same UUID as %s. It's either the same machine twice, or its firmware gives every board the same one", path, other)

			failed = true
		}

		seen[rep.System.UUID] = path

		res, err := r.Machine(inv.Cluster, m)
		if err != nil {
			return fmt.Errorf("%s: rendering its config: %w", m.Name, err)
		}

		uuid := ""
		if known {
			uuid = m.UUID
		}

		findings, err := hardware.Check(rep, hardware.Target{
			Name: m.Name, UUID: uuid, Config: res.Config,
			Arch: inv.Spec.Talos.Arch, Distribution: inv.Spec.Talos.Distribution, SecureBoot: inv.Spec.Talos.SecureBoot,
			EnrolmentSerial: inv.Spec.Enrolment.Serial == nil || *inv.Spec.Enrolment.Serial,
			Extensions:      extensions,
		})
		if err != nil {
			return fmt.Errorf("%s: %w", m.Name, err)
		}

		if printFindings(findings) {
			failed = true
		}

		if !known && rep.System.UUID != "" {
			hintf("For its Machine: role %s, uuid %s%s", m.Role, rep.System.UUID, dimIf(primaryMAC(rep) != "", ", mac "+primaryMAC(rep)))
		}
	}

	if failed {
		return exitCode(1)
	}

	return nil
}

// machineFor is the Machine a report is of: by UUID, else by name.
func machineFor(inv *render.Inventory, r *hardware.Report) (render.Machine, bool) {
	if r.System.UUID != "" {
		if i := slices.IndexFunc(inv.Machines, func(m render.Machine) bool { return strings.EqualFold(m.UUID, r.System.UUID) }); i >= 0 {
			return inv.Machines[i], true
		}
	}

	return inv.Machine(r.Metadata.Name)
}

// primaryMAC is the MAC of the first link with a cable in, else of the first link.
func primaryMAC(r *hardware.Report) string {
	for _, l := range r.Links {
		if l.LinkState {
			return cmp.Or(l.PermanentAddr, l.HardwareAddr)
		}
	}

	if len(r.Links) > 0 {
		return cmp.Or(r.Links[0].PermanentAddr, r.Links[0].HardwareAddr)
	}

	return ""
}

// printFindings prints a check's findings, and says whether any is an error.
func printFindings(findings []hardware.Finding) bool {
	failed := false

	for _, f := range findings {
		text := ui.style(styleDim, fmt.Sprintf("%-13s", f.Topic)) + f.Text

		switch f.Level {
		case hardware.OK:
			okf("%s", text)
		case hardware.Info:
			infof("%s", text)
		case hardware.Warn:
			ui.line("   " + ui.style(styleWarn, "!") + " " + text)
		case hardware.Error:
			failed = true
			ui.line("   " + ui.style(styleErr, "✗") + " " + text)
		}

		for _, d := range f.Detail {
			hintf("  %s", d)
		}
	}

	return failed
}

// stringList is a repeatable flag.
type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }

func (s *stringList) Set(v string) error {
	*s = append(*s, v)

	return nil
}
