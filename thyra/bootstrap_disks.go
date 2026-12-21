package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/hardware"
	"github.com/vehagn/thyra/thyra/render"
)

// errInstallDisk stops bootstrap before a machine gets a config whose install selector
// picks no disk, or more than one: Talos would take the first by kernel name and wipe it.
var errInstallDisk = errors.New("the install disk selector must pick exactly one disk")

// Files the hardware step writes into the cluster's folder.
const (
	linksFile    = "common/links.yaml"
	watchdogFile = "common/watchdog.yaml"
	installFile  = "common/install.yaml"
)

// machineHardware is what the hardware step settled for one machine: the names its links
// get (Talos's name → alias), and Talos documents only it gets.
type machineHardware struct {
	report  *hardware.Report
	lease   lease
	aliases map[string]string
	// extensions are the machine's own, on top of the cluster's.
	extensions []string
	patches    []yaml.Node
}

// hardwareStep reads each new machine's hardware from Talos in maintenance mode, before
// it gets any config, and settles what depends on it: the disk Talos installs on, names
// for the links, and the system extensions and watchdog the hardware wants. A machine
// whose hardware can't be read is let through with a warning.
func (b *bootstrapper) hardwareStep(ctx context.Context, names []string, roles map[string]string, found map[string]Machine) (map[string]*machineHardware, error) {
	out := map[string]*machineHardware{}

	for _, name := range names {
		m := found[name]

		hw, err := readMachineHardware(ctx, name, m.RemoteAddr)
		if err != nil {
			warnf("couldn't read %s's hardware from its Talos API (%v): not checking where it installs", name, err)

			continue
		}

		out[name] = hw

		section("%s's hardware", name)
		showHardware(hw)

		if err := b.pickInstallDisk(name, roles[name], m.UUID, hw); err != nil {
			return nil, err
		}

		if err := b.nameLinks(name, hw); err != nil {
			return nil, err
		}
	}

	// A selector picked for one machine must still pick one disk on the others.
	for _, name := range names {
		if hw := out[name]; hw != nil {
			if err := b.checkInstallDisk(name, roles[name], found[name].UUID, hw, false); err != nil {
				return nil, err
			}
		}
	}

	if err := b.suggestExtensions(ctx, out); err != nil {
		return nil, err
	}

	if err := b.suggestWatchdog(out); err != nil {
		return nil, err
	}

	return out, nil
}

// readMachineHardware asks a machine in maintenance mode, which answers without a client
// certificate (and has none of its own to check yet).
func readMachineHardware(ctx context.Context, name, address string) (*machineHardware, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	c, err := talosclient.New(ctx, talosclient.WithEndpoints(address),
		talosclient.WithTLSConfig(&tls.Config{InsecureSkipVerify: true})) //nolint:gosec // maintenance mode has no certificate to check yet
	if err != nil {
		return nil, err
	}
	defer c.Close()

	rep, err := hardware.FromTalos(ctx, c.COSI, name)
	if err != nil {
		return nil, err
	}

	hw := &machineHardware{report: rep, aliases: map[string]string{}}

	if ip, err := netip.ParseAddr(address); err == nil {
		if l, err := readLease(ctx, c.COSI, ip); err == nil {
			hw.lease = l
		}
	}

	return hw, nil
}

func showHardware(hw *machineHardware) {
	r := hw.report

	row := func(k, v string) {
		if v != "" {
			say("     %s %s", ui.style(styleDim, fmt.Sprintf("%-11s", k)), v)
		}
	}

	row("system", strings.TrimSpace(r.System.Manufacturer+" "+r.System.Product+orDefault(prefixed(", BIOS ", r.System.BIOS.Version), "")))

	cpu := r.CPU.Model
	if r.CPU.Cores > 0 {
		cpu += fmt.Sprintf(", %d cores, %d threads", r.CPU.Cores, r.CPU.Threads)
	}

	row("CPU", cpu)

	if r.Memory.Total != "" {
		row("memory", fmt.Sprintf("%s in %d module(s)", r.Memory.Total, len(r.Memory.Modules)))
	}

	if sb := r.Firmware.SecureBoot; sb != nil {
		row("Secure Boot", map[bool]string{true: "on", false: "off"}[*sb])
	}

	for i, d := range r.Disks {
		row(map[bool]string{true: "disks", false: ""}[i == 0], fmt.Sprintf("%d. %s", i+1, hardware.DescribeDisk(d)))
	}

	for i, l := range r.Links {
		row(map[bool]string{true: "links", false: ""}[i == 0], describeLink(l, hw.lease.link == l.Name))
	}

	for _, n := range r.Notes {
		hintf("couldn't read %s", n)
	}
}

func prefixed(p, s string) string {
	if s == "" {
		return ""
	}

	return p + s
}

func describeLink(l hardware.Link, reached bool) string {
	s := l.Name + "  " + l.PermanentAddr

	if l.BusPath != "" {
		s += ", bus " + l.BusPath
	}

	if l.Driver != "" {
		s += ", " + l.Driver
	}

	if sp := l.Speed(); sp != "" {
		s += ", " + sp
	} else {
		s += ", no cable"
	}

	if reached {
		s += ui.style(styleDim, "  (reached Thyra)")
	}

	return s
}

// installDisks renders the machine's config as it stands and evaluates its install
// selector against its disks.
func (b *bootstrapper) installDisks(name, role, uuid string, disks []hardware.Disk) (string, []hardware.Disk, error) {
	vars, err := b.inv.Vars()
	if err != nil {
		return "", nil, err
	}

	r := &render.Renderer{Dir: b.w.ClusterDir(), TalosVersion: b.inv.Spec.Talos.Version, Vars: vars}
	if r.Secrets, err = render.ThrowawaySecrets(r.TalosVersion); err != nil {
		return "", nil, err
	}

	cluster := b.inv.Cluster
	if cluster.Endpoint == "" {
		cluster.Endpoint = "https://192.0.2.10:6443"
	}

	res, err := r.Machine(cluster, render.Machine{Name: name, Role: role, UUID: uuid})
	if err != nil {
		return "", nil, fmt.Errorf("%s: rendering its config: %w", name, err)
	}

	cfg, err := configloader.NewFromBytes(res.Config)
	if err != nil {
		return "", nil, fmt.Errorf("%s: %w", name, err)
	}

	expr, matched, err := hardware.InstallDisks(cfg, disks)
	if err != nil {
		return "", nil, fmt.Errorf("%s: install disk selector: %w", name, err)
	}

	return expr, matched, nil
}

// checkInstallDisk says whether the selector picks exactly one of the machine's disks;
// say: print the one it picks.
func (b *bootstrapper) checkInstallDisk(name, role, uuid string, hw *machineHardware, say bool) error {
	expr, matched, err := b.installDisks(name, role, uuid, hw.report.Disks)

	switch {
	case err != nil:
		return err
	case expr == "":
		return nil
	case len(matched) == 1:
		if say {
			okf("Talos installs on %s, and wipes it", hardware.DescribeDisk(matched[0]))
		}

		return nil
	case len(matched) == 0:
		warnf("%s: %s matches none of its disks", name, expr)
	default:
		warnf("%s: %s matches %d of its disks, and Talos would wipe the first", name, expr, len(matched))
	}

	hintf("narrow it in %s/%s (by model, or bus path), commit it, and run %s again: the machines keep waiting",
		b.w.Path(), installFile, code("thyra bootstrap"))

	return errInstallDisk
}

// pickInstallDisk asks which disk Talos installs on when the selector doesn't pick
// exactly one, and writes a selector for it by model into common/install.yaml: the same
// on every machine with that disk, never by serial.
func (b *bootstrapper) pickInstallDisk(name, role, uuid string, hw *machineHardware) error {
	expr, matched, err := b.installDisks(name, role, uuid, hw.report.Disks)
	if err != nil {
		return err
	}

	if expr == "" || len(matched) == 1 || !b.p.interactive() {
		return b.checkInstallDisk(name, role, uuid, hw, true)
	}

	what := "none"
	if len(matched) > 1 {
		what = fmt.Sprintf("%d", len(matched))
	}

	hintf("%s picks %s of these", expr, what)

	disks := hw.report.Disks
	options := make([]choice, len(disks))

	for i, d := range disks {
		options[i] = choice{d.ID, strings.TrimPrefix(hardware.DescribeDisk(d), d.ID+"  ")}
	}

	var pick string

	for pick == "" {
		if pick, err = b.p.choose("Which disk does Talos install on? It wipes it", options, ""); err != nil {
			return err
		}
	}

	i := slices.IndexFunc(disks, func(d hardware.Disk) bool { return d.ID == pick })

	sel, err := diskSelector(disks[i], disks)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}

	if err := setInstallSelector(filepath.Join(b.w.ClusterDir(), installFile), sel); err != nil {
		return err
	}

	item(filepath.Join(b.w.Path(), installFile), sel)

	if err := b.reload(); err != nil {
		return err
	}

	return b.checkInstallDisk(name, role, uuid, hw, true)
}

// diskSelector is a CEL selector that picks d alone among disks, true on every machine
// built the same: by model, else by where it sits (bus path). Serials differ per machine.
func diskSelector(d hardware.Disk, disks []hardware.Disk) (string, error) {
	count := func(f func(hardware.Disk) bool) int {
		n := 0

		for _, x := range disks {
			if f(x) {
				n++
			}
		}

		return n
	}

	switch {
	case d.Model != "" && count(func(x hardware.Disk) bool { return x.Model == d.Model && x.Transport == d.Transport }) == 1:
		return fmt.Sprintf("disk.transport == %q && disk.model == %q", d.Transport, d.Model), nil
	case d.BusPath != "" && count(func(x hardware.Disk) bool { return x.BusPath == d.BusPath }) == 1:
		return fmt.Sprintf("disk.bus_path == %q", d.BusPath), nil
	}

	return "", fmt.Errorf("%s has the same model as another disk here and no bus path of its own: write a selector for it in its Machine's patches", d.ID)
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
