package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"strings"
	"time"

	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/siderolabs/talos/pkg/machinery/api/storage"
	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/resources/block"
	runtimeres "github.com/siderolabs/talos/pkg/machinery/resources/runtime"

	"github.com/vehagn/thyra/thyra/hardware"
	"github.com/vehagn/thyra/thyra/netdocs"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
)

// What the bootstrapper asks of a machine goes through its Talos API, with keys that open it. These
// are its own ways to ask, and tests put theirs in their place.

// readHardware asks a machine for its hardware, and for what DHCP gave it.
func readHardware(ctx context.Context, keys *secrets.Bundle, name, address string) (*machineHardware, error) {
	c, ctx, err := rollout.AdminTalosAt(ctx, keys, address)
	if err != nil {
		return nil, err
	}
	defer c.Close()

	// Its disks turn up one by one, and Talos says when it has them all: one that came later
	// could match the selector too.
	st, err := safe.StateGetByID[*block.DiscoveredVolumesStatus](ctx, c.State(), block.DiscoveredVolumesStatusID)
	if err != nil && !state.IsNotFoundError(err) {
		return nil, err
	}

	if err != nil || !st.TypedSpec().Ready {
		return nil, errors.New("it's still looking for its disks")
	}

	rep, err := hardware.FromTalos(ctx, c.State())
	if err != nil {
		return nil, err
	}

	if len(rep.Disks) == 0 {
		return nil, errors.New("it doesn't show any disks")
	}

	rep.Watchdogs, rep.TPM, rep.Arch = readWatchdogs(ctx, c), readTPM(ctx, c), readArch(ctx, c)

	hw := &machineHardware{report: rep, aliases: map[string]string{}}

	if ip, err := netip.ParseAddr(address); err == nil {
		if l, err := netdocs.ReadLease(ctx, c.State(), ip); err == nil {
			hw.lease = l
		}
	}

	return hw, nil
}

// readArch asks a machine for its architecture. Empty is that it doesn't say.
func readArch(ctx context.Context, c *talosclient.Client) string {
	resp, err := c.Version(ctx)
	if err != nil || len(resp.GetMessages()) == 0 {
		return ""
	}

	return resp.GetMessages()[0].GetVersion().GetArch()
}

// readTPM asks a machine whether it has a TPM 2.0, which is the only kind that Talos uses. Nil is that
// it doesn't say.
func readTPM(ctx context.Context, c *talosclient.Client) *bool {
	r, err := c.Read(ctx, "/sys/class/tpm/tpm0/tpm_version_major")
	if err != nil {
		return nil
	}
	defer r.Close()

	version, err := io.ReadAll(r)

	switch {
	case err == nil:
		return new(strings.TrimSpace(string(version)) == "2")
	case strings.Contains(err.Error(), "no such file"):
		return new(false)
	}

	return nil
}

// readWatchdogs asks a machine for its hardware watchdogs. Talos has loaded their drivers by
// itself, the same ones while the machine waits as when it is installed.
func readWatchdogs(ctx context.Context, c *talosclient.Client) (found []hardware.Watchdog) {
	for i := 0; ; i++ {
		r, err := c.Read(ctx, fmt.Sprintf("/sys/class/watchdog/watchdog%d/identity", i))
		if err != nil {
			return found
		}

		identity, err := io.ReadAll(r)
		r.Close()

		if err != nil { // there is no such file
			return found
		}

		found = append(found, hardware.Watchdog{Device: fmt.Sprintf("/dev/watchdog%d", i), Identity: strings.TrimSpace(string(identity))})
	}
}

// applyConfig gives a machine a config, which it takes on without a reboot.
func applyConfig(ctx context.Context, keys *secrets.Bundle, address string, config []byte) error {
	machines, err := rollout.AdminMachines(keys)
	if err != nil {
		return err
	}

	node, err := machines.Node(ctx, address)
	if err != nil {
		return err
	}
	defer node.Close()

	return node.Apply(ctx, config)
}

// tryConfig has the machine at an address try a config with another network, on which it is
// m, and keep it if it answers there (rollout.ApplyNetwork).
func tryConfig(ctx context.Context, keys *secrets.Bundle, address string, m render.Machine, config []byte) error {
	machines, err := rollout.AdminMachines(keys)
	if err != nil {
		return err
	}

	return tryOn(ctx, machines, address, m, config, time.Second)
}

func tryOn(ctx context.Context, machines rollout.Machines, address string, m render.Machine, config []byte, every time.Duration) error {
	node, err := machines.Node(ctx, address)
	if err != nil {
		return err
	}
	defer node.Close()

	next, err := rollout.ApplyNetwork(ctx, machines, m, node, config, every)
	if next != nil {
		next.Close()
	}

	return err
}

// installStatus asks a machine how far its install is. It answers to the keys of its config
// before that is over: while it installs, and until it reboots into the disk.
func installStatus(ctx context.Context, keys *secrets.Bundle, address string) (*runtimeres.UnattendedInstallStatusSpec, error) {
	c, ctx, err := rollout.AdminTalosAt(ctx, keys, address)
	if err != nil {
		return nil, err
	}
	defer c.Close()

	st, err := safe.StateGetByID[*runtimeres.UnattendedInstallStatus](ctx, c.State(), runtimeres.UnattendedInstallStatusID)
	if err == nil {
		return st.TypedSpec(), nil
	}

	if !state.IsNotFoundError(err) {
		return nil, err
	}

	// An install the old way (machine.install) has no status: go by the disk it runs from.
	spec := &runtimeres.UnattendedInstallStatusSpec{Phase: runtimeres.UnattendedInstallPhaseInstalled}

	_, err = safe.StateGetByID[*block.SystemDisk](ctx, c.State(), block.SystemDiskID)
	if state.IsNotFoundError(err) {
		spec.Phase, err = runtimeres.UnattendedInstallPhaseInstalling, nil
	}

	return spec, err
}

// wipeDisk has the machine at an address wipe a disk that it doesn't use.
func wipeDisk(ctx context.Context, keys *secrets.Bundle, address, disk string) error {
	c, ctx, err := rollout.AdminTalosAt(ctx, keys, address)
	if err != nil {
		return err
	}
	defer c.Close()

	return c.BlockDeviceWipe(ctx, &storage.BlockDeviceWipeRequest{
		Devices: []*storage.BlockDeviceWipeDescriptor{{Device: disk, Method: storage.BlockDeviceWipeDescriptor_FAST}},
	})
}

// readVolumes asks a machine what has become of its volumes, by their labels.
func readVolumes(ctx context.Context, keys *secrets.Bundle, address string) (map[string]block.VolumeStatusSpec, error) {
	c, ctx, err := rollout.AdminTalosAt(ctx, keys, address)
	if err != nil {
		return nil, err
	}
	defer c.Close()

	list, err := safe.StateListAll[*block.VolumeStatus](ctx, c.State())
	if err != nil {
		return nil, err
	}

	out := map[string]block.VolumeStatusSpec{}
	for v := range list.All() {
		out[v.Metadata().ID()] = *v.TypedSpec()
	}

	return out, nil
}
