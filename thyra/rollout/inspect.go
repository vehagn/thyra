package rollout

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/encoder"

	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/render"
)

// NewConfig is the reason for a config that git has changed.
const NewConfig = "new config"

// UpToTuppr ends the reason for a version that differs from git's: a sync leaves that alone.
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

	// Its Kubernetes version isn't Thyra's to move, so the config is compared for the one it has.
	want := res.Inventory.Cluster.EffectiveKubernetesVersion()
	if kube != want && r.Rerender != nil {
		if config, err = r.Rerender(m.Name, kube); err != nil {
			return err
		}
	}

	running, err := node.Extensions(ctx)
	if err != nil {
		return fmt.Errorf("couldn't read its extensions: %w", err)
	}

	changed, err := node.DryRun(ctx, config)
	if err != nil {
		return fmt.Errorf("it doesn't accept the config from git: %w", err)
	}

	recorded, reasons := m.Action, m.Reasons
	m.Action, m.Reasons, m.Diff = plan.ActionNone, nil, ""

	switch from, missing := installerIn(data), missingExtensions(running, m.Extensions); {
	case from == "" && recorded == plan.ActionUpgrade:
		m.Action, m.Reasons = recorded, reasons[:1]
	case from != "" && render.ImageRepository(from) != render.ImageRepository(m.Installer):
		m.Action = plan.ActionUpgrade
		m.Reasons = append(m.Reasons, orElse(plan.ExtensionChange(m.Known(running), m.Extensions), "the installer has changed to "+shortImage(m.Installer)))
	case len(missing) > 0:
		m.Action = plan.ActionUpgrade
		m.Reasons = append(m.Reasons, "it's running without "+strings.Join(missing, ", "))
	}

	if target := res.Vars["TALOS_VERSION"]; m.Live.Talos != target {
		m.Reasons = append(m.Reasons, fmt.Sprintf("it's running Talos %s instead of %s, "+UpToTuppr, m.Live.Talos, target))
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

func orElse(s, other string) string {
	if s == "" {
		return other
	}

	return s
}

// installerIn is the installer that a live config names: the one the machine was installed or
// last upgraded with, by Thyra or tuppr. It is empty if the config names none.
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

// missingExtensions are those of want that a machine doesn't run.
func missingExtensions(running, want []string) []string {
	return slices.DeleteFunc(slices.Clone(want), func(e string) bool {
		return slices.Contains(running, e[strings.LastIndex(e, "/")+1:])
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
