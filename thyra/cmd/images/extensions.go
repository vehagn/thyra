package images

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	flag "github.com/spf13/pflag"

	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/internal/host"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// The official extensions of a schematic in cluster.yaml, and in a Machine or a Class.
var (
	schematicExtensionsPath = []string{"os", "schematic", "customization", "systemExtensions", "officialExtensions"}
	extensionsPath          = []string{"extensions"}
)

// CmdExtensionsList shows the extensions the cluster's machines get, the installers that
// carry them, and what each machine runs.
func CmdExtensionsList(fs *flag.FlagSet) cli.RunIn {
	offline := fs.Bool("offline", false, "list them without asking the registry or the machines")

	return func(ctx context.Context, w *workspace.Workspace, _ []string) error {
		inv, err := render.LoadInventory(w.ClusterDir())
		if err != nil {
			return err
		}

		targets, err := InstallerTargets(inv)
		if err != nil {
			return err
		}

		ui.Section("Extensions (siderolabs/extensions %s)", inv.Spec.OS.ExtensionsVersionOrDefault())

		running := map[string][]string{}
		if !*offline {
			running = runningExtensions(ctx, w, inv)
		}

		for _, t := range targets {
			exts := t.schematic.Extensions()
			what := orNone(exts)

			if len(t.extensions) > 0 {
				what = "the cluster's, and " + strings.Join(t.extensions, ", ")
			}

			ui.Item(t.whose(), what)
			ui.Hint("installer %s%s", t.ref, installerState(ctx, w, inv, t, *offline))

			for _, name := range t.machines {
				if r, ok := running[name]; ok {
					ui.Hint("%s is running %s%s", name, orNone(r), missingNote(exts, r))
				}
			}
		}

		return nil
	}
}

// installerState says whether the registry has an installer: " ✓", " (missing: ...)",
// or nothing when it can't tell.
func installerState(ctx context.Context, w *workspace.Workspace, inv *render.Inventory, t InstallerTarget, offline bool) string {
	if offline {
		return ""
	}

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	missing, err := lacking(ctx, w, t.ref, t.arches)

	switch {
	case err != nil:
		return ui.Style(ui.Dim, " (we couldn't check if it exists: "+host.DialError(err)+")")
	case len(missing) == 0:
		return " " + ui.Style(ui.Green, "✓")
	case inv.Spec.OS.Installer == "":
		return " " + ui.Style(ui.Yellow, "(not registered yet, run thyra os schematic --register)")
	case len(missing) < len(t.arches):
		return " " + ui.Style(ui.Yellow, "(not built for "+strings.Join(missing, " or ")+" yet, run thyra os installer --missing)")
	default:
		return " " + ui.Style(ui.Yellow, "(not built yet, run thyra os installer --missing)")
	}
}

func missingNote(want, running []string) string {
	missing := rollout.MissingExtensions(running, want)
	if len(missing) == 0 {
		return ""
	}

	return ui.Style(ui.Yellow, " (without "+strings.Join(missing, ", ")+" until you reinstall it with thyra sync)")
}

func orNone(s []string) string {
	if len(s) == 0 {
		return "none"
	}

	return strings.Join(s, ", ")
}

// runningExtensions asks each installed machine what it runs, with the cluster's own
// certificates; machines that don't answer are left out.
func runningExtensions(ctx context.Context, w *workspace.Workspace, inv *render.Inventory) map[string][]string {
	out := map[string][]string{}

	bundle, err := w.Bundle()
	if err != nil {
		return out
	}

	machines, err := rollout.AdminMachines(bundle)
	if err != nil {
		return out
	}

	machines.Timeout = 5 * time.Second

	for _, m := range inv.Machines {
		if m.Address == "" {
			continue
		}

		func() {
			ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()

			node, _, err := rollout.Reach(ctx, machines, m)
			if err != nil {
				return
			}
			defer node.Close()

			if r, err := node.Extensions(ctx); err == nil {
				slices.Sort(r)
				out[m.Name] = r
			}
		}()
	}

	return out
}

// CmdExtensionsAvailable lists the official extensions of the cluster's extensions
// release, those with the word if one is given.
func CmdExtensionsAvailable(fs *flag.FlagSet) cli.RunIn {
	return func(ctx context.Context, w *workspace.Workspace, pos []string) error {
		inv, err := render.LoadInventory(w.ClusterDir())
		if err != nil {
			return err
		}

		catalogue, err := readCatalogue(ctx, inv)
		if err != nil {
			return err
		}

		inUse := map[string]string{}
		for _, e := range inv.Spec.OS.Schematic.Extensions() {
			inUse[e] = "every machine"
		}

		for _, m := range inv.Machines {
			for _, e := range m.Extensions {
				inUse[e] = strings.TrimPrefix(inUse[e]+", "+m.Name, ", ")
			}
		}

		for _, name := range catalogue {
			if len(pos) > 0 && !strings.Contains(name, strings.ToLower(pos[0])) {
				continue
			}

			if who, ok := inUse[name]; ok {
				fmt.Printf("%s  %s\n", name, ui.Style(ui.Green, "("+who+")"))
			} else {
				fmt.Println(name)
			}
		}

		return nil
	}
}

// extensionCatalogue reads a release's official extensions; tests swap it.
var extensionCatalogue = imager.ExtensionNames

func readCatalogue(ctx context.Context, inv *render.Inventory) ([]string, error) {
	version := inv.Spec.OS.ExtensionsVersionOrDefault()

	s := ui.Begin("Reading the list of extensions (siderolabs/extensions %s)", version)

	names, err := extensionCatalogue(ctx, version)
	if err != nil {
		s.Fail("Couldn't read the list of extensions (siderolabs/extensions %s)", version)

		return nil, err
	}

	s.End()

	return names, nil
}
