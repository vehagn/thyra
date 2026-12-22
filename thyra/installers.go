package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/crane"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/internal/schematic"
	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/state"
	"github.com/vehagn/thyra/thyra/workspace"
)

// installerTarget is one installer the machines install from: the Cluster's schematic,
// or the Cluster's with a machine's own extensions. Own installers live one repository per
// schematic, <installer>/<schematic id>, as the Image Factory lays them out.
type installerTarget struct {
	id        string
	schematic schematic.Schematic
	// extensions are the machines' own, on top of the Cluster's.
	extensions []string
	machines   []string
	// ref is the image the machines pull: repository and Talos version.
	ref string
}

// label names the target for people: the cluster's, or the machines that have it.
func (t installerTarget) label() string {
	if len(t.extensions) == 0 {
		return "the cluster's"
	}

	return strings.Join(t.machines, ", ") + "'s (+" + strings.Join(t.extensions, ", +") + ")"
}

// installerTargets are the installers the Cluster's machines install from, the Cluster's
// first.
func installerTargets(inv *render.Inventory) ([]installerTarget, error) {
	schematics, err := inv.Schematics()
	if err != nil {
		return nil, err
	}

	out := make([]installerTarget, 0, len(schematics))

	for _, s := range schematics {
		vars := map[string]string{
			render.VarInstaller: inv.Spec.Talos.Installer, render.VarSchematicID: s.ID, render.VarTalosVersion: inv.Spec.Talos.Version,
		}
		out = append(out, installerTarget{
			id: s.ID, schematic: inv.Spec.Talos.SchematicWith(s.Extensions), extensions: s.Extensions,
			machines: s.Machines, ref: render.InstallerImage(vars),
		})
	}

	return out, nil
}

// installerOptions say which installers ensureInstallers makes, and how.
type installerOptions struct {
	// pushTo is the repository to push to when you reach it at another name than the
	// machines do; the schematic's ID is added to it.
	pushTo string
	// rebuild builds even those the registry has.
	rebuild bool
	// only names a machine: only its installer.
	only string
	// unreachable goes on, with a warning, when the registry doesn't answer.
	unreachable bool
}

// ensureInstallers makes sure every installer the machines install from is there: for
// an installer of your own, built and pushed when the registry doesn't have it (or
// always, with rebuild); for the Image Factory's, its schematic registered.
func ensureInstallers(ctx context.Context, w *workspace.Workspace, inv *render.Inventory, o installerOptions) error {
	targets, err := installerTargets(inv)
	if err != nil {
		return err
	}

	if o.only != "" {
		targets = slices.DeleteFunc(targets, func(t installerTarget) bool { return !slices.Contains(t.machines, o.only) })
		if len(targets) == 0 {
			return fmt.Errorf("no machine %s among the machines", o.only)
		}
	}

	spec := &inv.Spec

	if spec.Talos.Installer == "" && o.pushTo == "" {
		if d := distro.MustGet(spec.Talos.Distribution); !d.HasFactory() {
			return errors.New("set spec.talos.installer in cluster.yaml (or --push-to): the repository to push the installer to")
		}

		for _, t := range targets {
			if err := registerTarget(ctx, env("TALOS_FACTORY_URL", defaultFactory), inv, t); err != nil {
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
func ensureInstaller(ctx context.Context, w *workspace.Workspace, spec *v1alpha1.ClusterSpec, t installerTarget, o installerOptions) error {
	if len(t.extensions) == 0 {
		section("Installer")
	} else {
		section("Installer: %s", t.label())
	}

	if !o.rebuild {
		askCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()

		ok, err := imager.Exists(askCtx, t.ref, registryOptions(w, spec.Talos.Installer)...)

		switch {
		case err != nil && o.unreachable:
			warnf("Can't reach %s from here (%v). The machines must find %s there", registryHost(spec.Talos.Installer), err, t.ref)

			return nil
		case err != nil:
			// The machines install from it: without it, every install would fail later, at
			// the machines, where it is harder to see why.
			hint := "Check the address and your login"
			if inZot(w, spec.Talos.Installer) {
				hint = "Start zot there first (thyra zot bundle <folder> writes what runs it)"
			}

			return fmt.Errorf("can't reach %s, and the machines install from it (%w). %s, then try again. "+
				"If only the machines can reach it, and the installer is there already: --allow-unreachable-installer",
				registryHost(spec.Talos.Installer), err, hint)
		case ok:
			okf("The registry has %s", ui.style(styleBold, t.ref))

			// Only one thyra built is signed without asking: this one may be anyone's.
			if signed, err := signedHere(askCtx, w, t.ref, registryOptions(w, spec.Talos.Installer)...); err == nil && !signed {
				hintf("it isn't signed with your key; %s signs it", code("thyra talos sign"))
			}

			return nil
		}
	}

	_, err := buildInstaller(ctx, w, spec, &t.schematic, o.pushTo)

	return err
}

// registerTarget registers one schematic with the Image Factory, which then serves its
// installer. A vanilla schematic needs no registering.
func registerTarget(ctx context.Context, factory string, inv *render.Inventory, t installerTarget) error {
	c := t.schematic.Customization
	if len(c.SystemExtensions.OfficialExtensions) == 0 && len(c.ExtraKernelArgs) == 0 {
		return nil
	}

	got, err := registerSchematic(ctx, factory, &t.schematic)
	if err != nil {
		return fmt.Errorf("Thyra couldn't register %s schematic with the Image Factory: %w", t.label(), err)
	}

	if got != t.id {
		return fmt.Errorf("the Image Factory says %s schematic is %s, Thyra worked out %s", t.label(), got, t.id)
	}

	okf("The Image Factory builds %s installer: %s", t.label(), ui.style(styleBold, t.ref))

	return nil
}

// buildInstaller builds the installer for s and pushes it to <pushTo, default
// spec.talos.installer>/<schematic id>, tagged with the Talos version, and signs it. It
// returns the reference pushed, with its digest.
func buildInstaller(ctx context.Context, w *workspace.Workspace, spec *v1alpha1.ClusterSpec, s *schematic.Schematic, pushTo string) (string, error) {
	base := pushTo
	if base == "" {
		base = spec.Talos.Installer
	}

	if base == "" {
		return "", errors.New("set spec.talos.installer in cluster.yaml (or --push-to): the repository to push the installer to")
	}

	id, err := s.ID()
	if err != nil {
		return "", err
	}

	args, err := imager.SchematicArgs(ctx, spec.Talos.ExtensionsVersionOrDefault(), s)
	if err != nil {
		return "", err
	}

	d := distro.MustGet(spec.Talos.Distribution)
	b := &imager.Build{
		Distribution: d.Name, TalosVersion: spec.Talos.Version, Arch: spec.Talos.ArchOrDefault(), Kind: imager.Installer,
		Out: w.File(workspace.BuildDir, "installer"), SecureBootDir: w.File(workspace.SecureBootDir),
		Args: append([]string{"--base-installer-image", d.InstallerBase(spec.Talos.Version)}, args...),
	}

	if spec.Talos.SecureBoot {
		b.Kind = imager.SecureBootInstaller
	}

	file, err := runImager(ctx, b, fmt.Sprintf("Building the %s for %s %s", b.Kind, d.Title, spec.Talos.Version))
	if err != nil {
		return "", err
	}

	ref := render.InstallerRepository(base, id) + ":" + spec.Talos.Version

	sp := begin("Pushing %s", ref)

	digest, err := imager.Push(ctx, file, ref, registryOptions(w, base)...)
	if err != nil {
		sp.fail("Pushing %s", ref)

		return "", fmt.Errorf("push %s: %w", ref, err)
	}

	os.RemoveAll(b.Out)
	sp.succeed("Pushed %s", ui.style(styleBold, ref+"@"+digest))

	// By its digest: that image, even if someone moved the tag meanwhile. The machines can
	// install from it unsigned too, so this doesn't stop a bootstrap.
	if err := signImage(ctx, w, render.InstallerRepository(base, id)+"@"+digest); err != nil {
		warnf("the installer is there, but not signed (%v): %s tries again", err, code("thyra talos sign"))
	} else {
		okf("signed it with the key in %s", workspace.DirName+"/"+workspace.ImageSigningDir)
	}

	if spec.Talos.Installer != base {
		warnf("The machines pull from %s (spec.talos.installer), which must be this same repository, at the address they reach it", spec.Talos.Installer)
	}

	return ref + "@" + digest, nil
}

// installerCheck is whether the registry has an installer a plan needs.
type installerCheck struct {
	ref      string
	machines []string
	// reinstall: a machine reinstalls from it in this rollout.
	reinstall bool
	ok        bool
	err       error
}

// checkPlanInstallers asks the registry for each installer the plan's machines install
// and upgrade from: the ones a reinstall needs now, and the ones new machines (and a
// tuppr TalosUpgrade to cluster.yaml's version) will.
// With reinstalls, only those a reinstall needs.
func checkPlanInstallers(ctx context.Context, p *plan.Plan, reinstalls bool) []installerCheck {
	w, _ := findWorkspace()

	var out []installerCheck

	for _, m := range p.Machines {
		if m.Installer == "" || m.Action == plan.ActionRemove || (reinstalls && m.Action != plan.ActionUpgrade) {
			continue
		}

		i := slices.IndexFunc(out, func(c installerCheck) bool { return c.ref == m.Installer })
		if i < 0 {
			out = append(out, installerCheck{ref: m.Installer})
			i = len(out) - 1
		}

		out[i].machines = append(out[i].machines, m.Name)
		out[i].reinstall = out[i].reinstall || m.Action == plan.ActionUpgrade
	}

	for i := range out {
		var opts []crane.Option
		if w != nil {
			opts = registryOptions(w, out[i].ref)
		}

		askCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		out[i].ok, out[i].err = imager.Exists(askCtx, out[i].ref, opts...)

		cancel()
	}

	return out
}

// installerFix says how to make a missing installer.
func installerFix(ref string) string {
	if strings.HasPrefix(ref, "factory.talos.dev/") {
		return "thyra talos schematic --register registers its schematic"
	}

	return "thyra talos installer --missing builds and pushes it"
}

// checkSyncInstallers stops a sync before it reinstalls a machine from an installer the
// registry doesn't have: Talos would refuse the upgrade only after the drain.
func checkSyncInstallers(ctx context.Context, p *plan.Plan) error {
	if p.Phase != state.PhaseWaitingForSync {
		return nil
	}

	for _, c := range checkPlanInstallers(ctx, p, true) {
		switch {
		case c.err != nil:
			warnf("can't ask whether %s is there (%v): the machines must find it", c.ref, c.err)
		case !c.ok:
			return fmt.Errorf("%s reinstall from %s, which isn't there: %s, then sync again",
				strings.Join(c.machines, ", "), c.ref, installerFix(c.ref))
		}
	}

	return nil
}
