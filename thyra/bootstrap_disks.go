package main

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/cosi-project/runtime/pkg/safe"
	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/resources/block"
	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/gates"
	"github.com/vehagn/thyra/thyra/hardware"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/state"
	"github.com/vehagn/thyra/thyra/workspace"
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
	// installedOn is the disk Talos installed on (its kernel name), once installed.
	installedOn string
}

// afterInstall reads the hardware and network of each machine this run enrolled, once it
// is installed and answers on the cluster's own certificates (Talos opens no API while it
// waits for its config), and settles what depends on them: the install disk selector, names
// for the links, the extensions and watchdog the hardware wants, and static addresses. It
// commits what it wrote; Thyra here rolls that out (waitSynced): link names, the watchdog
// and addresses without a reboot, extensions as a reinstall. A machine whose hardware
// can't be read is let through with a warning.
func (b *bootstrapper) afterInstall(ctx context.Context) error {
	if len(b.enrolled) == 0 {
		return nil
	}

	bundle, err := secrets.LoadBundle(b.w.File(workspace.SecretsBundle))
	if err != nil {
		return err
	}

	out := map[string]*machineHardware{}

	for _, name := range b.enrolled {
		m, ok := b.inv.Machine(name)
		if !ok {
			continue
		}

		// Talos answers on its certificates before the reboot into what it installed
		// too: wait until it runs from its disk.
		var hw *machineHardware

		err := poll(ctx, name+" runs from its install disk", 15*time.Minute, 10*time.Second, func(ctx context.Context) (bool, error) {
			h, err := readInstalledHardware(ctx, bundle, name, m.Address)
			if err != nil {
				return false, err
			}

			if h.installedOn == "" {
				return false, errors.New("no system disk yet")
			}

			hw = h

			return true, nil
		})
		if err != nil {
			warnf("couldn't read %s's hardware from its Talos API (%v): left as it is", name, err)

			continue
		}

		out[name] = hw

		section("%s's hardware", name)
		showHardware(hw)

		if err := b.pickInstallDisk(name, m.Role, m.UUID, hw); err != nil {
			return err
		}

		if err := b.nameLinks(name, hw); err != nil {
			return err
		}
	}

	if len(out) == 0 {
		return nil
	}

	before := b.inv.Spec.Talos.Schematic.Customization.SystemExtensions.OfficialExtensions

	if err := b.suggestExtensions(ctx, out); err != nil {
		return err
	}

	if err := b.suggestWatchdog(out); err != nil {
		return err
	}

	ownExtensions := false

	for _, name := range sortedKeys(out) {
		hw := out[name]
		file := machineFile(b.w.ClusterDir(), name)

		if len(hw.extensions) > 0 {
			if err := editList(file, machineExtensionsPath, hw.extensions, nil); err != nil {
				return err
			}

			item(relPath(b.w, file), "its own "+strings.Join(hw.extensions, ", "))

			ownExtensions = true
		}

		if len(hw.patches) > 0 {
			if err := appendPatches(file, hw.patches); err != nil {
				return err
			}
		}
	}

	if err := b.staticAddresses(out); err != nil {
		return err
	}

	if err := b.reload(); err != nil {
		return err
	}

	// New extensions are a new installer: there before Thyra reinstalls from it.
	if ownExtensions || len(b.inv.Spec.Talos.Schematic.Customization.SystemExtensions.OfficialExtensions) != len(before) {
		if err := b.installer(ctx); err != nil {
			return err
		}
	}

	head, _ := b.g.run("rev-parse", "HEAD")

	if err := b.commitAndPush("thyra bootstrap: hardware of " + strings.Join(sortedKeys(out), ", ")); err != nil {
		return err
	}

	if now, _ := b.g.run("rev-parse", "HEAD"); now != head {
		b.synced = now
		hintf("Thyra here rolls this out once Kubernetes runs; thyra bootstrap waits for it")
	}

	return nil
}

// readInstalledHardware asks an installed machine over the cluster's own certificates.
func readInstalledHardware(ctx context.Context, bundle *secrets.Bundle, name, address string) (*machineHardware, error) {
	cfg, err := rollout.AdminTalosConfig(bundle, []string{address})
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	c, err := talosclient.New(ctx, talosclient.WithConfig(cfg), talosclient.WithEndpoints(address))
	if err != nil {
		return nil, err
	}
	defer c.Close()

	ctx = talosclient.WithNode(ctx, address)

	rep, err := hardware.FromTalos(ctx, c.COSI, name)
	if err != nil {
		return nil, err
	}

	hw := &machineHardware{report: rep, aliases: map[string]string{}}

	if sd, err := safe.StateGetByID[*block.SystemDisk](ctx, c.COSI, block.SystemDiskID); err == nil {
		hw.installedOn = sd.TypedSpec().DiskID
	}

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

// checkInstallDisk says what the selector picks among the machine's disks, and whether
// that is the disk Talos installed on.
func (b *bootstrapper) checkInstallDisk(name, role, uuid string, hw *machineHardware) error {
	expr, matched, err := b.installDisks(name, role, uuid, hw.report.Disks)

	switch {
	case err != nil:
		return err
	case expr == "":
		return nil
	case len(matched) == 1 && (hw.installedOn == "" || matched[0].ID == hw.installedOn):
		okf("Talos installed on %s", hardware.DescribeDisk(matched[0]))

		return nil
	case len(matched) == 1:
		warnf("%s: %s picks %s, but Talos runs from %s", name, expr, matched[0].ID, hw.installedOn)
	case len(matched) == 0:
		warnf("%s: %s matches none of its disks", name, expr)
	default:
		warnf("%s: %s matches %d of its disks: Talos took the first by kernel name", name, expr, len(matched))
	}

	return errInstallDisk
}

// pickInstallDisk checks the install selector against the disks of a machine that has
// installed: when it doesn't pick exactly the disk Talos took, you pick the disk (the one
// it took, by default; with --yes, that one), and a selector for it by model goes into
// common/install.yaml, the same on every machine with that disk, never by serial. Picking
// another disk than the one it took says how to move it there.
func (b *bootstrapper) pickInstallDisk(name, role, uuid string, hw *machineHardware) error {
	if err := b.checkInstallDisk(name, role, uuid, hw); !errors.Is(err, errInstallDisk) {
		return err
	}

	disks := hw.report.Disks
	pick := hw.installedOn

	if b.p.interactive() {
		options := make([]choice, len(disks))

		for i, d := range disks {
			options[i] = choice{d.ID, strings.TrimPrefix(hardware.DescribeDisk(d), d.ID+"  ")}
		}

		var err error

		for pick = ""; pick == ""; {
			if pick, err = b.p.choose("Which disk should Talos install on? It wipes it", options, hw.installedOn); err != nil {
				return err
			}
		}
	}

	i := slices.IndexFunc(disks, func(d hardware.Disk) bool { return d.ID == pick })
	if i < 0 {
		warnf("%s: narrow the selector in %s/%s by hand (by model, or bus path), before more machines install",
			name, b.w.Path(), installFile)

		return nil
	}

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

	if hw.installedOn != "" && pick != hw.installedOn {
		warnf("%s runs from %s: to move it to %s, %s, remove its Machine (%s), commit, and run %s again",
			name, hw.installedOn, pick, code("thyra node reset "+name+" --graceful=false"),
			code("git rm "+filepath.Join(b.w.Path(), render.MachinesFolder, name+".yaml")), code("thyra bootstrap"))
	}

	return nil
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

// appendPatches appends Talos documents to a Machine's spec.patches.
func appendPatches(file string, nodes []yaml.Node) error {
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return err
	}

	spec := mapValue(doc.Content[0], "spec")
	if spec == nil {
		return fmt.Errorf("%s: no spec", file)
	}

	patches := mapValue(spec, "patches")
	if patches == nil {
		patches = &yaml.Node{Kind: yaml.SequenceNode}
		spec.Content = append(spec.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "patches"}, patches)
	}

	patches.Style = 0

	for i := range nodes {
		patches.Content = append(patches.Content, &nodes[i])
	}

	return writeYAML(file, &doc)
}

// waitSynced waits until Thyra here has rolled out the commit afterInstall made: what the
// hardware step wrote reaches the machines before the bootstrap ends.
func (b *bootstrapper) waitSynced(ctx context.Context) error {
	if b.synced == "" {
		return nil
	}

	section("Rolling out the hardware step")

	dir := state.Dir(b.w.File(workspace.StateDir))
	last := ""

	return poll(ctx, "Thyra rolls out "+b.synced[:min(12, len(b.synced))], b.o.timeout, 10*time.Second, func(context.Context) (bool, error) {
		st, err := dir.Load()
		if err != nil {
			return false, err
		}

		if st.Applied != nil && st.Applied.Commit == b.synced {
			return true, nil
		}

		if r := st.Rollout; r != nil && r.Commit == b.synced {
			if now := strings.TrimSpace(r.Phase + " " + r.Node + " " + r.Step); now != last {
				last = now

				if why := gates.Failing(r.Gates); r.Phase == state.PhaseBlocked && why != "" {
					now += ui.style(styleDim, " (it waits for "+why+")")
				}

				hintf("%s", now)
			}

			if r.Phase == state.PhaseFailed {
				return false, fmt.Errorf("the rollout failed: %s (thyra status says more)", r.Error)
			}
		}

		return false, nil
	})
}
