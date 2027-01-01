package flash

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"strings"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"

	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/cmd/images"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// cmdFlashInPlace rewrites the boot medium of a machine that runs in the cluster, from
// this laptop: Talos says which disk it is, a Job with a privileged pod pinned to the node writes
// the ISO streamed to it, and reads it back. The token stays here: the ISO only goes through
// the Kubernetes API's attach stream.
func cmdFlashInPlace(ctx context.Context, name, want, confirm string) error {
	w, err := workspace.Find(".")
	if err != nil {
		return err
	}

	inv, err := render.LoadInventory(w.ClusterDir())
	if err != nil {
		return err
	}

	m, ok := inv.Machine(name)
	if !ok {
		return cli.UnknownMachine(name, w.Path()+"/machines", cli.MachineNames())
	}

	ip, err := netip.ParseAddr(m.Address)
	if err != nil {
		return fmt.Errorf("we need an IP address to reach %s at, and spec.address is %q", name, m.Address)
	}

	if inv.Cluster.Endpoint == "" {
		return errors.New("cluster.yaml has no endpoint, and we need Kubernetes to write to a boot medium in place")
	}

	bundle, err := w.Bundle()
	if err != nil {
		return err
	}

	iso, err := images.NewISO(w, inv, name, m.Arch, m.Classes).Build(ctx, "")
	if err != nil {
		return err
	}

	st, err := os.Stat(iso)
	if err != nil {
		return err
	}

	media, err := machineMedia(ctx, bundle, m, st.Size())
	if err != nil {
		return fmt.Errorf("couldn't read %s's disks over the Talos API: %w", name, err)
	}

	med, err := pickMedium(media, want)
	if err != nil {
		return err
	}

	n, err := flashNodeOf(ctx, bundle, inv.Cluster.Endpoint, name, ip)
	if err != nil {
		return err
	}

	ui.Section("Flash %s's boot medium in place", name)
	ui.Say("     %s %s %s", ui.Style(ui.Dim, "image"), iso, ui.Style(ui.Dim, "("+ui.DiskSize(st.Size())+")"))
	ui.Say("     %s  %s, %s", ui.Style(ui.Dim, "disk"), med.devPath, med.Describe())

	if med.link != "" {
		ui.Say("     %s    %s", ui.Style(ui.Dim, "id"), med.link)
	}

	ui.Say("     %s  %s, through a privileged job in %s", ui.Style(ui.Dim, "node"), n.name, flashNamespace)

	switch {
	case confirm != "" && strings.TrimPrefix(confirm, "/dev/") != med.ID:
		return fmt.Errorf("--confirm says %s, though we'd write to %s. Nothing was written", confirm, med.ID)
	case confirm == "":
		p := ui.NewPrompter(false)
		if !p.Interactive() {
			return fmt.Errorf("we need your OK to erase %s. Run it on a terminal, or pass --confirm %s", med.ID, med.ID)
		}

		answer, err := p.Ask("Write the image to "+med.ID+" on "+name+"? (Disk will be erased. Type its name to confirm)", "")
		if err != nil {
			return err
		}

		if strings.TrimPrefix(strings.TrimSpace(answer), "/dev/") != med.ID {
			ui.Info("Stopped, and nothing was written")

			return nil
		}
	}

	log, err := n.flash(ctx, med, name, iso)
	if err != nil {
		return err
	}

	ui.Hint("You can see its log for a week with %s", ui.Code(log))
	ui.Hint("The machine boots this ISO the next time it can't boot from its system disk, e.g. after thyra node reset")

	return nil
}

// BootMedium is the one disk of a running machine that holds a boot ISO.
func BootMedium(ctx context.Context, bundle *secrets.Bundle, m render.Machine, isoBytes int64) (Medium, error) {
	media, err := machineMedia(ctx, bundle, m, isoBytes)
	if err != nil {
		return Medium{}, fmt.Errorf("couldn't read its disks: %w", err)
	}

	return pickMedium(media, "")
}

// InPlace writes an ISO to the boot medium of a running machine.
func InPlace(ctx context.Context, bundle *secrets.Bundle, endpoint string, m render.Machine, iso string) error {
	st, err := os.Stat(iso)
	if err != nil {
		return err
	}

	med, err := BootMedium(ctx, bundle, m, st.Size())
	if err != nil {
		return err
	}

	ip, err := netip.ParseAddr(m.Address)
	if err != nil {
		return err
	}

	n, err := flashNodeOf(ctx, bundle, endpoint, m.Name, ip)
	if err != nil {
		return err
	}

	_, err = n.flash(ctx, med, m.Name, iso)

	return err
}
