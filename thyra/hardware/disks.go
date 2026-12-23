package hardware

import (
	"cmp"
	"fmt"
	"reflect"
	"strings"

	blockpb "github.com/siderolabs/talos/pkg/machinery/api/resource/definitions/block"
	"github.com/siderolabs/talos/pkg/machinery/cel"
	"github.com/siderolabs/talos/pkg/machinery/cel/celenv"
	"github.com/siderolabs/talos/pkg/machinery/config/config"
)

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

	matched, err := matchDisks(disks, expr, "")

	return expr.String(), matched, err
}

// matchDisks are the disks a selector picks, as Talos's MatchDisks does. install is the ID of
// the disk that Talos is installed on, if any.
func matchDisks(disks []Disk, expr cel.Expression, install string) ([]Disk, error) {
	var out []Disk

	for _, d := range disks {
		ok, err := expr.EvalBool(celenv.DiskLocator(), map[string]any{
			"disk":        diskProto(d),
			"system_disk": install != "" && d.ID == install,
		})
		if err != nil {
			return nil, err
		}

		if ok {
			out = append(out, d)
		}
	}

	return out, nil
}

// diskProto is a disk as Talos's selectors see it.
func diskProto(d Disk) *blockpb.DiskSpec {
	s := d.DiskSpec

	return &blockpb.DiskSpec{
		Size: s.Size, IoSize: uint64(s.IOSize), SectorSize: uint64(s.SectorSize), Readonly: s.Readonly,
		Model: s.Model, Serial: s.Serial, Modalias: s.Modalias, Wwid: s.WWID, BusPath: s.BusPath,
		SubSystem: s.SubSystem, Transport: s.Transport, Rotational: s.Rotational, Cdrom: s.CDROM,
		DevPath: s.DevPath, PrettySize: s.PrettySize, SecondaryDisks: s.SecondaryDisks, Uuid: s.UUID,
		Symlinks: s.Symlinks, FirmwareVersion: s.FirmwareVersion, DeviceMapperName: s.DeviceMapperName,
		DeviceMapperUuid: s.DeviceMapperUUID, DeviceMapperKind: s.DeviceMapperKind,
	}
}

// DescribeDisk is a disk in one line: name, model, size, transport, serial, and what it holds.
func DescribeDisk(d Disk) string {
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

	return s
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
