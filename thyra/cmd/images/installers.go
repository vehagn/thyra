// Package images makes the Talos images of a cluster: its installers and boot ISOs, the system extensions in
// them, and the keys that sign them.
//
// Its commands are thyra os extensions, installer, sign, keys and schematic, and thyra node iso.
package images

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/cmd/registry"
	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/internal/host"
	"github.com/vehagn/thyra/thyra/internal/schematic"
	"github.com/vehagn/thyra/thyra/modules/flux"
	"github.com/vehagn/thyra/thyra/modules/installer"
	"github.com/vehagn/thyra/thyra/modules/tuppr"
	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/state"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// InstallerTarget is one installer the machines install from: the Cluster's schematic,
// or the Cluster's with a machine's own extensions. Own installers live one repository per
// schematic, <installer>/<schematic id>, as the Image Factory lays them out.
type InstallerTarget struct {
	id        string
	schematic schematic.Schematic
	// extensions are the machines' own, on top of the Cluster's.
	extensions []string
	machines   []string
	// ref is the image the machines pull: repository and Talos version.
	ref string
}

// whose names the target for people: the cluster's, or the machines' that have it.
func (t InstallerTarget) whose() string {
	if len(t.extensions) == 0 {
		return "the cluster's"
	}

	return strings.Join(t.machines, ", ") + "'s"
}

// InstallerTargets are the installers the Cluster's machines install from, the Cluster's
// first.
func InstallerTargets(inv *render.Inventory) ([]InstallerTarget, error) {
	schematics, err := inv.Schematics()
	if err != nil {
		return nil, err
	}

	out := make([]InstallerTarget, 0, len(schematics))

	for _, s := range schematics {
		vars := map[string]string{
			render.VarInstaller: inv.Spec.OS.Installer, render.VarSchematicID: s.ID, render.VarVersion: inv.Spec.OS.Version,
		}
		out = append(out, InstallerTarget{
			id: s.ID, schematic: inv.Spec.OS.SchematicWith(s.Extensions), extensions: s.Extensions,
			machines: s.Machines, ref: render.InstallerImage(vars),
		})
	}

	return out, nil
}

// InstallerOptions say which installers EnsureInstallers makes, and how.
type InstallerOptions struct {
	// pushTo is the repository to push to when you reach it at another name than the
	// machines do; the schematic's ID is added to it.
	pushTo string
	// rebuild builds even those the registry has.
	rebuild bool
	// only names a machine: only its installer.
	only string
	// imager is one to run as it is, instead of in a container of its own.
	imager string
	// Unreachable goes on, with a warning, when the registry doesn't answer.
	Unreachable bool
}

// EnsureInstallers makes sure every installer the machines install from is there: for
// an installer of your own, built and pushed when the registry doesn't have it (or
// always, with rebuild); for the Image Factory's, its schematic registered.
func EnsureInstallers(ctx context.Context, w *workspace.Workspace, inv *render.Inventory, o InstallerOptions) error {
	targets, err := InstallerTargets(inv)
	if err != nil {
		return err
	}

	if o.only != "" {
		targets = slices.DeleteFunc(targets, func(t InstallerTarget) bool { return !slices.Contains(t.machines, o.only) })
		if len(targets) == 0 {
			return cli.UnknownMachine(o.only, "git", cli.MachineNames())
		}
	}

	spec := &inv.Spec

	if spec.OS.Installer == "" && o.pushTo == "" {
		if d := distro.MustGet(spec.OS.Distribution); !d.HasFactory() {
			return errors.New("we need a repository to push the installer to. Set spec.os.installer in cluster.yaml, or use --push-to")
		}

		for _, t := range targets {
			if err := t.Register(ctx, FactoryURL()); err != nil {
				return err
			}
		}

		return nil
	}

	for _, t := range targets {
		if err := ensureInstaller(ctx, w, spec, t, o); err != nil {
			return err
		}
	}

	return nil
}

// ensureInstaller builds and pushes one installer of your own, unless the registry has it
// and rebuild is off.
func ensureInstaller(ctx context.Context, w *workspace.Workspace, spec *v1alpha1.ClusterSpec, t InstallerTarget, o InstallerOptions) error {
	if len(t.extensions) == 0 {
		ui.Section("Installer")
	} else {
		ui.Section("Installer for %s, with %s", strings.Join(t.machines, ", "), strings.Join(t.extensions, ", "))
	}

	if !o.rebuild {
		askCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()

		ok, err := imager.Exists(askCtx, t.ref, registry.Options(w, spec.OS.Installer)...)

		switch {
		case err != nil && o.Unreachable:
			ui.Warn("We can't reach %s from here (%v). Make sure that %s exists, and that the machines can reach it", registry.Host(spec.OS.Installer), err, t.ref)

			return nil
		case err != nil:
			return noRegistry(w, spec, err)
		case ok:
			ui.OK("%s is already in the registry", ui.Style(ui.Bold, t.ref))

			// Only one thyra built is signed without asking: this one may be anyone's.
			if signed, err := signedHere(askCtx, w, t.ref, registry.Options(w, spec.OS.Installer)...); err == nil && !signed {
				ui.Hint("It isn't signed with your key, though you can do that with %s", ui.Code("thyra os sign"))
			}

			return nil
		}
	}

	return buildInstaller(ctx, w, spec, &t.schematic, o)
}

// buildInstaller builds the installer for s and pushes it to <pushTo, default
// spec.os.installer>/<schematic id>, tagged with the Talos version, and signs it.
func buildInstaller(ctx context.Context, w *workspace.Workspace, spec *v1alpha1.ClusterSpec, s *schematic.Schematic, o InstallerOptions) error {
	base := o.pushTo
	if base == "" {
		base = spec.OS.Installer
	}

	if base == "" {
		return errors.New("we need a repository to push the installer to. Set spec.os.installer in cluster.yaml, or use --push-to")
	}

	id, err := s.ID()
	if err != nil {
		return err
	}

	args, err := imager.SchematicArgs(ctx, spec.OS.ExtensionsVersionOrDefault(), s)
	if err != nil {
		return err
	}

	d := distro.MustGet(spec.OS.Distribution)
	b := &imager.Build{
		Distribution: d.Name, TalosVersion: spec.OS.Version, Arch: spec.OS.ArchOrDefault(), Kind: imager.Installer,
		Out: w.File(workspace.BuildDir, "installer"), SecureBootDir: w.File(workspace.SecureBootDir),
		Binary: o.imager,
		Args:   append([]string{"--base-installer-image", d.InstallerBase(spec.OS.Version)}, args...),
	}

	// In a pod, .thyra/ is a Secret, which is read-only.
	if o.imager != "" {
		b.Out = filepath.Join(os.TempDir(), "thyra-installer")
	}

	what := "installer"
	if spec.OS.SecureBoot {
		b.Kind, what = imager.SecureBootInstaller, "Secure Boot installer"
	}

	file, err := runImager(ctx, b, fmt.Sprintf("the %s for %s %s", what, d.Title, spec.OS.Version))
	if err != nil {
		return err
	}

	ref := render.InstallerRepository(base, id) + ":" + spec.OS.Version

	sp := ui.Begin("Pushing %s", ref)

	digest, err := imager.Push(ctx, file, ref, registry.Options(w, base)...)
	if err != nil {
		sp.Fail("Couldn't push %s", ref)

		return fmt.Errorf("couldn't push %s: %w", ref, err)
	}

	os.RemoveAll(b.Out)
	sp.Succeed("Pushed %s", ui.Style(ui.Bold, ref))

	// By its digest: that image, even if someone moved the tag meanwhile. The machines can
	// install from it unsigned too, so this doesn't stop a bootstrap.
	if signed, err := signImage(ctx, w, render.InstallerRepository(base, id)+"@"+digest); err != nil {
		ui.Warn("Couldn't sign it (%v). Try again with %s", err, ui.Code("thyra os sign"))
	} else {
		ui.OK("Signed it with the key in %s", workspace.DirName+"/"+workspace.ImageSigningDir)
		ui.Hint("%s", signed)
	}

	if spec.OS.Installer != base {
		ui.Warn("The machines pull from %s (spec.os.installer). Make sure that it's the same repository, only with an address that the machines can reach", spec.OS.Installer)
	}

	return nil
}

// CheckRegistry makes sure that the registry with your own installers answers, before a machine is
// wiped to install from it.
func CheckRegistry(ctx context.Context, w *workspace.Workspace, inv *render.Inventory) error {
	if inv.Spec.OS.Installer == "" {
		return nil
	}

	targets, err := InstallerTargets(inv)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	for _, t := range targets {
		if _, err := imager.Exists(ctx, t.ref, registry.Options(w, inv.Spec.OS.Installer)...); err != nil {
			return noRegistry(w, &inv.Spec, err)
		}
	}

	return nil
}

// noRegistry is the error for a registry that doesn't have an answer. The machines install from it:
// without it, every install would fail later, at the machines, where it is harder to see why.
func noRegistry(w *workspace.Workspace, spec *v1alpha1.ClusterSpec, err error) error {
	hint := "Check the address and your login"
	if registry.InZot(w, spec.OS.Installer) {
		hint = registry.ZotFix(w)
	}

	why := err.Error()
	if host.NoAnswer(err) {
		why = host.DialError(err)
	}

	return fmt.Errorf("can't reach %s, which the machines install from (%s). %s, and try again. "+
		"If the machines can reach it, and the installer is already there, use --allow-unreachable-installer",
		registry.Host(spec.OS.Installer), why, hint)
}

// InstallerCheck is whether the registry has an installer a plan needs.
type InstallerCheck struct {
	// Ref is the installer, and Machines the ones that install from it.
	Ref      string
	Machines []string
	// Reinstall: a machine reinstalls from it in this rollout.
	Reinstall bool
	// OK: the registry has it. Err is why we couldn't ask.
	OK  bool
	Err error
}

// CheckPlanInstallers asks the registry for each installer the plan's machines install and
// upgrade from: the ones a sync needs now, and the ones new machines will.
// With reinstalls, only those a sync needs.
func CheckPlanInstallers(ctx context.Context, w *workspace.Workspace, p *plan.Plan, reinstalls bool) []InstallerCheck {
	var out []InstallerCheck

	for _, m := range p.Machines {
		if m.Installer == "" || m.Action == plan.ActionRemove || (reinstalls && !m.Installs()) {
			continue
		}

		i := slices.IndexFunc(out, func(c InstallerCheck) bool { return c.Ref == m.Installer })
		if i < 0 {
			out = append(out, InstallerCheck{Ref: m.Installer})
			i = len(out) - 1
		}

		out[i].Machines = append(out[i].Machines, m.Name)
		out[i].Reinstall = out[i].Reinstall || m.Installs()
	}

	silent := map[string]error{} // the registries that don't answer, which we ask only once

	for i := range out {
		if err := silent[registry.Host(out[i].Ref)]; err != nil {
			out[i].Err = err

			continue
		}

		askCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		out[i].OK, out[i].Err = imager.Exists(askCtx, out[i].Ref, registry.Options(w, out[i].Ref)...)

		if host.NoAnswer(out[i].Err) {
			silent[registry.Host(out[i].Ref)] = out[i].Err
		}

		cancel()
	}

	return out
}

// SayUnchecked says which installers we couldn't ask the registry for. A registry that doesn't answer
// only matters to machines that are about to install, so otherwise it's no warning.
func SayUnchecked(w *workspace.Workspace, checks []InstallerCheck) {
	var said []string // the registries that don't answer

	for _, c := range checks {
		h := registry.Host(c.Ref)

		switch {
		case c.Err == nil || slices.Contains(said, h):
			continue
		case !host.NoAnswer(c.Err):
			ui.Warn("We couldn't check if the installer %s exists: %v", c.Ref, c.Err)

			continue
		}

		said = append(said, h)

		var waiting []string

		for _, o := range checks {
			if o.Reinstall && registry.Host(o.Ref) == h {
				waiting = append(waiting, o.Machines...)
			}
		}

		if len(waiting) > 0 {
			ui.Warn("We can't reach %s (%s), which %s would install from. Make sure that the machines can reach it",
				h, host.DialError(c.Err), strings.Join(waiting, ", "))
		} else {
			ui.Info("We can't reach %s (%s), where the installer is. The machines only need it to install or upgrade the OS", h, host.DialError(c.Err))
		}

		if registry.InZot(w, c.Ref) {
			ui.Hint("%s", registry.ZotFix(w))
		}
	}
}

// InstallerFix says how to make a missing installer.
func InstallerFix(w *workspace.Workspace, ref string) string {
	if ClusterBuilds(w) {
		if classes := unlisted(w); len(classes) > 0 {
			return fmt.Sprintf("The cluster can't build it, since its list of machines doesn't have the %s %s. Run thyra os cluster-builds to add %s, and push the commit",
				ui.Plural(len(classes), "class", "classes"), strings.Join(classes, ", "), ui.Plural(len(classes), "it", "them"))
		}

		return "The cluster builds it once you've pushed the commit, which you can follow with " + followBuild(w) +
			". If it doesn't, build it here with thyra os installer --missing"
	}

	if strings.HasPrefix(ref, "factory.talos.dev/") {
		return "Register its schematic with thyra os schematic --register"
	}

	return "Build and push it with thyra os installer --missing"
}

// CheckSyncInstallers stops a sync before it reinstalls a machine from an installer the
// registry doesn't have: Talos would refuse the upgrade only after the drain.
func CheckSyncInstallers(ctx context.Context, w *workspace.Workspace, p *plan.Plan) error {
	if p.Phase != state.PhaseWaitingForSync {
		return nil
	}

	checks := CheckPlanInstallers(ctx, w, p, true)
	SayUnchecked(w, checks)

	for _, c := range checks {
		if c.Err == nil && !c.OK {
			return fmt.Errorf("%s would install from %s, which doesn't exist. %s, and try again",
				strings.Join(c.Machines, ", "), c.Ref, InstallerFix(w, c.Ref))
		}
	}

	return nil
}

// followBuild is the command that shows how the build in the cluster goes.
func followBuild(w *workspace.Workspace) string {
	name := installer.NameIn(w.Root, flux.SyncPath(w))

	return "kubectl -n " + name + " logs -f job/" + name
}

// ClusterBuilds reports whether the cluster builds its installers.
func ClusterBuilds(w *workspace.Workspace) bool {
	return workspace.Exists(filepath.Join(w.Root, installer.Job(w.Root, flux.SyncPath(w))))
}

// TupprUpgradesTalos reports whether tuppr upgrades Talos to the version in git, once the cluster has
// built its installers.
func TupprUpgradesTalos(w *workspace.Workspace) bool {
	file, err := tuppr.TalosFile(w.Root, flux.SyncPath(w))

	// A file that we can't read isn't a reason to have thyra sync upgrade as well.
	return ClusterBuilds(w) && (file != "" || err != nil)
}
