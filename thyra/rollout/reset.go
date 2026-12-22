package rollout

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/cosi-project/runtime/pkg/safe"
	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
	runtimeres "github.com/siderolabs/talos/pkg/machinery/resources/runtime"
)

// ResetOptions are a Talos reset's settings, as talosctl reset takes them.
type ResetOptions struct {
	// WipeMode is all, system-disk or user-disks.
	WipeMode string
	// SystemLabels limits the system disk's wipe to the partitions with these labels
	// (STATE, EPHEMERAL); empty wipes them all, Talos itself included.
	SystemLabels []string
	// UserDisks are other disks to wipe, such as /dev/sdb.
	UserDisks []string
	// Graceful cordons and drains the node and leaves etcd first.
	Graceful bool
	// Reboot reboots after the wipe instead of shutting down.
	Reboot bool
}

var wipeModes = map[string]machineapi.ResetRequest_WipeMode{
	"all":         machineapi.ResetRequest_ALL,
	"system-disk": machineapi.ResetRequest_SYSTEM_DISK,
	"user-disks":  machineapi.ResetRequest_USER_DISKS,
}

// WipeModes are the wipe modes a reset takes.
func WipeModes() []string {
	return slices.SortedFunc(maps.Keys(wipeModes), func(a, b string) int { return int(wipeModes[a] - wipeModes[b]) })
}

// Request is the Talos API's reset request for these options.
func (o ResetOptions) Request() (*machineapi.ResetRequest, error) {
	mode, ok := wipeModes[o.WipeMode]

	switch {
	case !ok:
		return nil, fmt.Errorf("there's no wipe mode %q. Pick one of %s", o.WipeMode, strings.Join(WipeModes(), ", "))
	case mode == machineapi.ResetRequest_USER_DISKS && len(o.UserDisks) == 0:
		return nil, errors.New("wipe mode user-disks needs the disks to wipe (--user-disks-to-wipe)")
	case mode == machineapi.ResetRequest_USER_DISKS && len(o.SystemLabels) > 0:
		return nil, errors.New("wipe mode user-disks leaves the system disk alone, so it doesn't take system labels")
	case mode == machineapi.ResetRequest_SYSTEM_DISK && len(o.UserDisks) > 0:
		return nil, errors.New("wipe mode system-disk leaves the other disks alone, so it doesn't take user disks")
	}

	req := &machineapi.ResetRequest{
		Graceful:        o.Graceful,
		Reboot:          o.Reboot,
		Mode:            mode,
		UserDisksToWipe: o.UserDisks,
	}

	for _, label := range o.SystemLabels {
		req.SystemPartitionsToWipe = append(req.SystemPartitionsToWipe, &machineapi.ResetPartitionSpec{Label: label, Wipe: true})
	}

	return req, nil
}

// Resetter is a node that can be reset.
type Resetter interface {
	Reset(ctx context.Context, o ResetOptions) error
}

// Reset wipes the machine as o says. It returns once Talos has taken the request.
func (n *talosNode) Reset(ctx context.Context, o ResetOptions) error {
	req, err := o.Request()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()

	return n.c.ResetGeneric(ctx, req)
}

// WaitForMaintenance waits until the machine at address answers in maintenance mode: on
// the Talos API without a client certificate, which only a machine without a config does.
func WaitForMaintenance(ctx context.Context, log *slog.Logger, address string, timeout, every time.Duration) error {
	start := time.Now()
	deadline := start.Add(timeout)
	said := start

	for {
		why := inMaintenance(ctx, address)
		if why == "" {
			return nil
		}

		if time.Since(said) >= 30*time.Second {
			said = time.Now()
			log.Info("waiting for maintenance mode", "after", time.Since(start).Round(time.Second), "why", why)
		}

		if time.Now().After(deadline) {
			return fmt.Errorf("it isn't in maintenance mode after %s: %s", timeout, why)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(every):
		}
	}
}

// inMaintenance says why the machine at address isn't in maintenance mode, or "" if it is.
func inMaintenance(ctx context.Context, address string) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	c, err := talosclient.New(ctx, talosclient.WithEndpoints(address),
		talosclient.WithTLSConfig(&tls.Config{InsecureSkipVerify: true})) //nolint:gosec // maintenance mode has no certificate to check yet
	if err != nil {
		return err.Error()
	}
	defer c.Close()

	ms, err := safe.StateGetByID[*runtimeres.MachineStatus](ctx, c.State(), runtimeres.MachineStatusID)
	if err == nil {
		if stage := ms.TypedSpec().Stage; stage != runtimeres.MachineStageMaintenance {
			return "stage " + stage.String()
		}

		return ""
	}

	// Without the machine status, an answer without a client certificate is enough: a
	// machine with a config refuses it.
	if _, verr := c.Version(ctx); verr != nil {
		return errors.Join(err, verr).Error()
	}

	return ""
}
