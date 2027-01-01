package rollout

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"sync"

	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	"github.com/siderolabs/talos/pkg/machinery/compatibility"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/encoder"
	"github.com/siderolabs/talos/pkg/machinery/constants"

	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/render"
)

// NewConfig is the reason for a config that git has changed.
const NewConfig = "new config"

// UpToTuppr ends the reason for a Kubernetes that differs from git's: a sync leaves that alone.
const UpToTuppr = "which tuppr takes care of"

// Inspect asks every machine in a plan for what it runs, all at once, and corrects the plan by
// it. The state folder only knows what the last sync did: not that a machine was installed again
// since, changed with talosctl, or never got there. A machine that doesn't answer keeps what the
// record says, and Live says why.
//
// configs are from Render. Inspect changes nothing on the machines.
func (r *Runner) Inspect(ctx context.Context, res *plan.Result, configs map[string][]byte) {
	var wg sync.WaitGroup

	for i := range res.Plan.Machines {
		m := &res.Plan.Machines[i]
		if m.Action == plan.ActionRemove || m.Address == "" {
			continue
		}

		wg.Go(func() { r.inspect(ctx, res, m, configs[m.Name]) })
	}

	wg.Wait()
	res.SetPhase()
}

func (r *Runner) inspect(ctx context.Context, res *plan.Result, m *plan.Machine, config []byte) {
	m.Live = &plan.Live{}
	listed, _ := res.Inventory.Machine(m.Name)

	node, version, err := Reach(ctx, r.Machines, listed)
	if err != nil {
		m.Live.Silent = strings.TrimPrefix(err.Error(), ErrNotReachable.Error()+": ")
		m.Live.Other = errors.Is(err, ErrOtherMachine)

		return
	}
	defer node.Close()

	m.Live.Talos = version

	if err := r.compare(ctx, res, m, node, config); err != nil {
		m.Live.Problem = err.Error()
	}
}

// compare works out what a machine that answers needs, by what it runs.
func (r *Runner) compare(ctx context.Context, res *plan.Result, m *plan.Machine, node Node, config []byte) error {
	data, err := node.Config(ctx)
	if err != nil {
		return err
	}

	kube, err := node.KubernetesVersion(ctx)
	if err != nil {
		return err
	}

	m.Live.Kubernetes = kube

	target := res.Vars[render.VarVersion]
	upgrade := m.Live.Talos != target

	if upgrade {
		m.Action = plan.ActionUpgrade // even if it can't be: it isn't in sync

		if err := checkUpgrade(m.Live.Talos, target, kube); err != nil {
			m.Reasons = nil

			return err
		}
	}

	// Its Kubernetes version isn't Thyra's to move, so the config is compared for the one it has.
	want := res.Inventory.Cluster.EffectiveKubernetesVersion()
	if kube != want && r.Rerender != nil {
		if config, err = r.Rerender(m.Name, kube); err != nil {
			return err
		}
	}

	if change, err := render.Compare(data, config); err != nil {
		return err
	} else if err := checkEncryption(m.Name, change); err != nil {
		return err
	}

	running, err := node.Extensions(ctx)
	if err != nil {
		return fmt.Errorf("couldn't read its extensions: %w", err)
	}

	changed, err := node.DryRun(ctx, config)

	switch {
	case err != nil && newMinor(m.Live.Talos, target):
		changed = true // It's for the Talos that it gets, which may have settings that this one doesn't.
	case err != nil:
		return fmt.Errorf("it doesn't accept the config from git: %w", err)
	}

	recorded, reasons := m.Action, m.Reasons
	m.Action, m.Reasons, m.Diff = plan.ActionNone, nil, ""

	if upgrade {
		m.Action, m.Reasons = plan.ActionUpgrade, []string{plan.NewTalos(m.Live.Talos, target)}
	}

	switch from, missing := installerIn(data), MissingExtensions(running, m.Extensions); {
	case from == "" && recorded == plan.ActionReinstall:
		m.Reinstall(reasons[0])
	case from != "" && render.ImageRepository(from) != render.ImageRepository(m.Installer):
		m.Reinstall(orElse(plan.ExtensionChange(m.Known(running), m.Extensions), "the installer has changed to "+shortImage(m.Installer)))
	case len(missing) > 0:
		m.Reinstall("it's running without " + strings.Join(missing, ", "))
	}

	if kube != want {
		m.Reasons = append(m.Reasons, fmt.Sprintf("it's running Kubernetes %s instead of %s, "+UpToTuppr, kube, want))
	}

	if !changed {
		return nil
	}

	why := NewConfig
	if m.Action == plan.ActionNone {
		if m.Action = plan.ActionApply; recorded == plan.ActionNone {
			// Git has nothing new since the last sync, so the machine has moved.
			why = "it was changed outside git, and goes back to the config in git"
		}
	}

	m.Reasons = append(m.Reasons, why)
	m.Diff = configDiff(m.Name, data, config)

	return nil
}

// checkEncryption refuses a config that Talos would take, and that leaves the machine unable to read its
// own disk once it restarts.
func checkEncryption(name string, change render.Change) error {
	if len(change.Encryption) == 0 {
		return nil
	}

	again := "To install it again with this setting, run thyra node replace " + name

	for _, v := range change.Encryption {
		if v != constants.StatePartitionLabel && v != constants.EphemeralPartitionLabel {
			again += ". If " + v + " isn't on the same disk as Talos, you have to wipe its disk as well"
		}
	}

	return fmt.Errorf("git changes the encryption of %s, which Talos only does when it makes the partitions. The machine couldn't read them after the next restart. %s",
		strings.Join(change.Encryption, " and "), again)
}

// checkUpgrade says why a machine can't go from one version of Talos to another. Besides not going
// back, that's by Talos's own rules, which its installer only checks once the machine is drained.
func checkUpgrade(from, to, kube string) error {
	if distro.Older(to, from) {
		return fmt.Errorf("it's running Talos %s, which is newer than %s in cluster.yaml, and we don't downgrade. Change the version in cluster.yaml, or go back by hand with talosctl rollback", from, to)
	}

	runs, err := compatibility.ParseTalosVersion(&machineapi.VersionInfo{Tag: from})
	if err != nil {
		return fmt.Errorf("Talos %s: %w", from, err)
	}

	next, err := compatibility.ParseTalosVersion(&machineapi.VersionInfo{Tag: to})
	if err != nil {
		return fmt.Errorf("Talos %s: %w", to, err)
	}

	if err := next.UpgradeableFrom(runs); err != nil {
		return fmt.Errorf("we can't upgrade it from Talos %s to %s (%w). You might need to upgrade to a version in between first, or a newer version of Thyra", from, to, err)
	}

	k, err := compatibility.ParseKubernetesVersion(kube)
	if err == nil {
		err = k.SupportedWith(next)
	}

	if err != nil {
		return fmt.Errorf("it's running Kubernetes %s, which doesn't work with Talos %s (%w). Change the version of Kubernetes first", kube, to, err)
	}

	return nil
}

// newMinor reports whether the versions differ by more than the patch.
func newMinor(a, b string) bool {
	before, errA := render.ParseContract(a)
	after, errB := render.ParseContract(b)

	return errA == nil && errB == nil && *before != *after
}

func orElse(s, other string) string {
	if s == "" {
		return other
	}

	return s
}

// installerIn is the installer that a live config names: the one the machine was installed or
// last upgraded with. It is empty if the config names none.
func installerIn(config []byte) string {
	cfg, err := configloader.NewFromBytes(config)
	if err != nil {
		return ""
	}

	if u := cfg.UnattendedInstallConfig(); u != nil {
		return u.InstallerImage()
	}

	return ""
}

// MissingExtensions are those of want that a machine doesn't run.
func MissingExtensions(running, want []string) []string {
	return slices.DeleteFunc(slices.Clone(want), func(e string) bool {
		return slices.Contains(running, path.Base(e))
	})
}

// shortImage is an image whose schematic is cut to where people still tell it from another.
func shortImage(ref string) string {
	repo, tag := render.ImageRepository(ref), render.ImageTag(ref)

	if i := strings.LastIndex(repo, "/"); len(repo)-i > 13 {
		repo = repo[:i+13] + "…"
	}

	return repo + ":" + tag
}

// configDiff is what changes in a machine's config, without the secrets in it.
func configDiff(name string, live, next []byte) string {
	was, err := redacted(live)
	if err != nil {
		return ""
	}

	will, err := redacted(next)
	if err != nil {
		return ""
	}

	if was == will {
		return name + ": only the secrets have changed, which we don't show\n"
	}

	return plan.Diff(name+" (runs)", name+" (git)", was, will)
}

func redacted(config []byte) (string, error) {
	cfg, err := configloader.NewFromBytes(config)
	if err != nil {
		return "", err
	}

	return cfg.RedactSecrets("(secret)").EncodeString(encoder.WithComments(encoder.CommentsDisabled))
}
