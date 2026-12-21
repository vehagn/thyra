package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/resources/block"

	"github.com/vehagn/thyra/thyra/hardware"
	"github.com/vehagn/thyra/thyra/render"
)

// errInstallDisk stops bootstrap before a machine gets a config whose install selector
// picks no disk, or more than one: Talos would take the first by kernel name and wipe it.
var errInstallDisk = errors.New("the install disk selector must pick exactly one disk")

// checkInstallDisks asks each machine waiting in maintenance mode for its disks, and
// checks that the config it is about to get installs on exactly one of them. A machine
// whose disks can't be read is let through with a warning.
func (b *bootstrapper) checkInstallDisks(ctx context.Context, roles map[string]string, found map[string]Machine) error {
	vars, err := b.inv.Vars()
	if err != nil {
		return err
	}

	r := &render.Renderer{Dir: b.w.ClusterDir(), TalosVersion: b.inv.Spec.Talos.Version, Vars: vars}
	if r.Secrets, err = render.ThrowawaySecrets(r.TalosVersion); err != nil {
		return err
	}

	cluster := b.inv.Cluster
	if cluster.Endpoint == "" {
		cluster.Endpoint = "https://192.0.2.10:6443"
	}

	failed := false

	names := slices.Sorted(maps.Keys(roles))

	for _, name := range names {
		role, m := roles[name], found[name]

		disks, err := maintenanceDisks(ctx, m.RemoteAddr)
		if err != nil {
			warnf("couldn't read %s's disks from its Talos API (%v): not checking where it installs", name, err)

			continue
		}

		res, err := r.Machine(cluster, render.Machine{Name: name, Role: role, UUID: m.UUID})
		if err != nil {
			return fmt.Errorf("%s: rendering its config: %w", name, err)
		}

		cfg, err := configloader.NewFromBytes(res.Config)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}

		expr, matched, err := hardware.InstallDisks(cfg, disks)
		if err != nil {
			return fmt.Errorf("%s: install disk selector: %w", name, err)
		}

		switch {
		case expr == "":
			continue
		case len(matched) == 1:
			okf("%s installs on %s", name, hardware.DescribeDisk(matched[0]))

			continue
		case len(matched) == 0:
			warnf("%s: %s matches none of its disks:", name, expr)
		default:
			warnf("%s: %s matches %d of its disks, and Talos would wipe the first:", name, expr, len(matched))
		}

		for _, d := range disks {
			mark := "  "
			for _, x := range matched {
				if x.ID == d.ID {
					mark = "→ "
				}
			}

			hintf("%s%s", mark, hardware.DescribeDisk(d))
		}

		failed = true
	}

	if failed {
		hintf("narrow it by model or serial in %s/common/install.yaml (or the machine's patches), commit it, and run %s again: the machines keep waiting",
			b.w.Path(), code("thyra bootstrap"))

		return errInstallDisk
	}

	return nil
}

// maintenanceDisks are the disks of a machine in maintenance mode, as Talos sees them.
func maintenanceDisks(ctx context.Context, address string) ([]hardware.Disk, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	c, err := talosclient.New(ctx, talosclient.WithEndpoints(address),
		talosclient.WithTLSConfig(&tls.Config{InsecureSkipVerify: true})) //nolint:gosec // maintenance mode has no certificate to check yet
	if err != nil {
		return nil, err
	}
	defer c.Close()

	return readDisks(ctx, c.COSI)
}

// readDisks lists the disks Talos sees, leaving out read-only ones and CD drives, as its
// install does.
func readDisks(ctx context.Context, st state.State) ([]hardware.Disk, error) {
	list, err := safe.StateListAll[*block.Disk](ctx, st)
	if err != nil {
		return nil, err
	}

	var out []hardware.Disk

	for d := range list.All() {
		spec := d.TypedSpec()
		if spec.Readonly || spec.CDROM || strings.HasPrefix(d.Metadata().ID(), "loop") {
			continue
		}

		out = append(out, hardware.Disk{ID: d.Metadata().ID(), DiskSpec: *spec})
	}

	return out, nil
}
