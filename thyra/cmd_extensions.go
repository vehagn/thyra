package main

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	flag "github.com/spf13/pflag"
	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/extensions"
	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/internal/yamldoc"
	"github.com/vehagn/thyra/thyra/modules/installer"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// The official extensions of a schematic, in cluster.yaml and in a Machine.
var (
	clusterExtensionsPath = []string{"talos", "schematic", "customization", "systemExtensions", "officialExtensions"}
	machineExtensionsPath = []string{"extensions"}
)

// cmdExtensionsList shows the extensions the cluster's machines get, the installers that
// carry them, and what each machine runs.
func cmdExtensionsList(fs *flag.FlagSet) runIn {
	offline := fs.Bool("offline", false, "list them without asking the registry or the machines")

	return func(ctx context.Context, w *workspace.Workspace, _ []string) error {
		inv, err := render.LoadInventory(w.ClusterDir())
		if err != nil {
			return err
		}

		targets, err := installerTargets(inv)
		if err != nil {
			return err
		}

		ui.Section("Extensions (siderolabs/extensions %s)", inv.Spec.Talos.ExtensionsVersionOrDefault())

		running := map[string][]string{}
		if !*offline {
			running = runningExtensions(ctx, w, inv)
		}

		for _, t := range targets {
			exts := t.schematic.Customization.SystemExtensions.OfficialExtensions
			what := orNone(exts)

			if len(t.extensions) > 0 {
				what = "the cluster's, and " + strings.Join(t.extensions, ", ")
			}

			ui.Item(t.whose(), what)
			ui.Hint("installer %s%s", t.ref, installerState(ctx, w, inv, t.ref, *offline))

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
func installerState(ctx context.Context, w *workspace.Workspace, inv *render.Inventory, ref string, offline bool) string {
	if offline {
		return ""
	}

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	ok, err := imager.Exists(ctx, ref, registryOptions(w, inv.Spec.Talos.Installer)...)

	switch {
	case err != nil:
		return ui.Style(ui.Dim, " (we couldn't check if it exists: "+dialError(err)+")")
	case ok:
		return " " + ui.Style(ui.Green, "✓")
	case inv.Spec.Talos.Installer == "":
		return " " + ui.Style(ui.Yellow, "(not registered yet, run thyra talos schematic --register)")
	default:
		return " " + ui.Style(ui.Yellow, "(not built yet, run thyra talos installer --missing)")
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

// cmdExtensionsAvailable lists the official extensions of the cluster's extensions
// release, those with the word if one is given.
func cmdExtensionsAvailable(fs *flag.FlagSet) runIn {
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
		for _, e := range inv.Spec.Talos.Schematic.Customization.SystemExtensions.OfficialExtensions {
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
	version := inv.Spec.Talos.ExtensionsVersionOrDefault()

	s := ui.Begin("Reading the list of extensions (siderolabs/extensions %s)", version)

	names, err := extensionCatalogue(ctx, version)
	if err != nil {
		s.Fail("Couldn't read the list of extensions (siderolabs/extensions %s)", version)

		return nil, err
	}

	s.End()

	return names, nil
}

// extensionsOptions are add's and remove's flags.
type extensionsOptions struct {
	machine string
	noBuild bool
	yes     bool
}

func extensionsFlags(fs *flag.FlagSet) *extensionsOptions {
	o := &extensionsOptions{}
	fs.StringVar(&o.machine, "machine", "", "only for this machine (spec.extensions in its Machine), instead of for every machine (cluster.yaml)")
	fs.BoolVar(&o.noBuild, "no-build", false, "don't build the installer now (you can do that later with thyra talos installer --missing)")
	fs.BoolVar(&o.yes, "yes", false, "don't ask")

	return o
}

// cmdExtensionsAdd adds official extensions to every machine (cluster.yaml) or to one
// (its Machine), writes the documents some need, and builds the installer.
func cmdExtensionsAdd(fs *flag.FlagSet) runIn {
	o := extensionsFlags(fs)

	return func(ctx context.Context, w *workspace.Workspace, pos []string) error {
		if len(pos) == 0 {
			return missing("the name of an extension", "thyra talos extensions add <name>... [--machine <name>]")
		}

		return changeExtensions(ctx, w, pos, nil, o)
	}
}

// cmdExtensionsRemove takes official extensions off every machine or off one.
func cmdExtensionsRemove(fs *flag.FlagSet) runIn {
	o := extensionsFlags(fs)

	return func(ctx context.Context, w *workspace.Workspace, pos []string) error {
		if len(pos) == 0 {
			return missing("the name of an extension", "thyra talos extensions remove <name>... [--machine <name>]")
		}

		return changeExtensions(ctx, w, nil, pos, o)
	}
}

// changeExtensions adds or removes extensions, then shows what that reinstalls.
func changeExtensions(ctx context.Context, w *workspace.Workspace, add, remove []string, o *extensionsOptions) error {
	dir := w.ClusterDir()

	before, err := render.LoadInventory(dir)
	if err != nil {
		return err
	}

	if o.machine != "" {
		if _, ok := before.Machine(o.machine); !ok {
			return unknownMachine(o.machine, "git", machineNames())
		}
	}

	clusterFile := filepath.Join(dir, render.ClusterFile)
	message := ""

	switch {
	case len(add) > 0:
		catalogue, err := readCatalogue(ctx, before)
		if err != nil {
			return err
		}

		names, err := extensions.Resolve(catalogue, add)
		if err != nil {
			return err
		}

		if err := addTo(w, before, o.machine, names); err != nil {
			return err
		}

		message = commitMessage(before, "feat", "add "+ui.List(names, "extensions")+prefixed(" to ", o.machine))

		ui.Section("Config for the extensions")

		for _, n := range names {
			if err := writeExtensionConfig(w, o.machine, n, before.Spec.Talos.ExtensionsVersionOrDefault()); err != nil {
				return err
			}
		}
	default:
		names := make([]string, 0, len(remove))

		for _, r := range remove {
			n, err := ownName(before, o.machine, r)
			if err != nil {
				return err
			}

			names = append(names, n)
		}

		file, path := clusterFile, clusterExtensionsPath
		if o.machine != "" {
			file, path = machineFile(dir, o.machine), machineExtensionsPath
		}

		if err := editList(file, path, nil, names); err != nil {
			return err
		}

		ui.Item(relPath(w, file), "without "+strings.Join(names, ", "))

		message = commitMessage(before, "chore", "remove "+ui.List(names, "extensions")+prefixed(" from ", o.machine))

		for _, n := range names {
			leftConfig(w, o.machine, n)
		}
	}

	after, err := render.LoadInventory(dir)
	if err != nil {
		return err
	}

	builds := clusterBuilds(w)

	if builds {
		ui.Info("The cluster builds the installer once you've pushed the commit")
	} else if !o.noBuild {
		ok := o.yes
		if !ok {
			ok, err = ui.NewPrompter(false).YesNo("Build the installer now? (The machines install from it)", true)
			if err != nil {
				return err
			}
		}

		if ok {
			if err := ensureInstallers(ctx, w, after, installerOptions{}); err != nil {
				return err
			}
		}
	}

	reinstalls := reinstalled(before, after)

	ui.Section("Next sync")

	if len(reinstalls) == 0 {
		ui.Hint("None of the machines have to be reinstalled")
	} else {
		ui.Hint("To apply this, thyra sync has to drain, reinstall, and restart %s%s. The Talos version",
			ui.List(reinstalls, "machines"), ui.Plural(len(reinstalls), "", ", one at a time"))
		ui.Hint("stays the same. If a machine comes back without its extensions, we stop there")
	}

	next := []string{"Take a look at the changes, before you commit and sync them by running",
		"  `git add " + w.Path() + " && git commit -m \"" + message + "\"`"}
	if builds {
		next = append(next, "  `git push`", "  `kubectl -n "+installer.Namespace+" logs -f job/"+installer.Name+"` (wait for the build)")
	}

	ui.Box("Next", append(next, "  `thyra sync`")...)

	return nil
}

// addTo adds names to every machine (cluster.yaml) or to one (its Machine). A name every
// machine has now leaves the Machines that listed it on their own.
func addTo(w *workspace.Workspace, inv *render.Inventory, machine string, names []string) error {
	dir := w.ClusterDir()
	cluster := inv.Spec.Talos.Schematic.Customization.SystemExtensions.OfficialExtensions

	if machine == "" {
		var fresh []string

		for _, n := range names {
			if slices.Contains(cluster, n) {
				ui.Info("Every machine already has %s", n)
			} else {
				fresh = append(fresh, n)
			}
		}

		if len(fresh) == 0 {
			return nil
		}

		file := filepath.Join(dir, render.ClusterFile)
		if err := editList(file, clusterExtensionsPath, fresh, nil); err != nil {
			return err
		}

		ui.Item(relPath(w, file), "every machine gets "+strings.Join(fresh, ", "))

		for _, m := range inv.Machines {
			var own []string

			for _, n := range fresh {
				if slices.Contains(m.Extensions, n) {
					own = append(own, n)
				}
			}

			if len(own) == 0 {
				continue
			}

			mf := machineFile(dir, m.Name)
			if err := editList(mf, machineExtensionsPath, nil, own); err != nil {
				return err
			}

			ui.Item(relPath(w, mf), "without "+strings.Join(own, ", ")+", since every machine gets it now")
		}

		return nil
	}

	m, _ := inv.Machine(machine)

	var fresh []string

	for _, n := range names {
		switch {
		case slices.Contains(cluster, n):
			ui.Info("Every machine already has %s (cluster.yaml)", n)
		case slices.Contains(m.Extensions, n):
			ui.Info("%s already has %s", machine, n)
		default:
			fresh = append(fresh, n)
		}
	}

	if len(fresh) == 0 {
		return nil
	}

	file := machineFile(dir, machine)
	if err := editList(file, machineExtensionsPath, fresh, nil); err != nil {
		return err
	}

	ui.Item(relPath(w, file), "only "+machine+" gets "+strings.Join(fresh, ", "))

	return nil
}

// ownName finds what to remove: a name the cluster (or the machine) lists, typed in
// full or as its last part.
func ownName(inv *render.Inventory, machine, typed string) (string, error) {
	cluster := inv.Spec.Talos.Schematic.Customization.SystemExtensions.OfficialExtensions

	list, where := cluster, "cluster.yaml"

	if machine != "" {
		m, _ := inv.Machine(machine)
		list, where = m.Extensions, machine
	}

	if n, err := extensions.Resolve(list, []string{typed}); err == nil {
		return n[0], nil
	}

	if machine == "" {
		for _, m := range inv.Machines {
			if _, err := extensions.Resolve(m.Extensions, []string{typed}); err == nil {
				return "", fmt.Errorf("only %s has %s. To remove it from there, add --machine %s", m.Name, typed, m.Name)
			}
		}
	} else if _, err := extensions.Resolve(cluster, []string{typed}); err == nil {
		return "", fmt.Errorf("every machine has %s (cluster.yaml). To remove it from all of them, leave out --machine", typed)
	}

	return "", fmt.Errorf("%s doesn't have %s. It has %s", where, typed, orNone(list))
}

// writeExtensionConfig writes the documents an extension needs to do anything: to
// common/<name>.yaml for every machine, into the Machine's spec.patches for one. What is
// there already is kept.
func writeExtensionConfig(w *workspace.Workspace, machine, name, version string) error {
	readme := extensions.README(name, version)

	c, ok := extensions.ConfigFor(name)
	if !ok {
		if readme != "" {
			ui.Hint("%s doesn't need any config. Its README is at %s", name, readme)
		} else {
			ui.Hint("%s doesn't need any config", name)
		}

		return nil
	}

	base := path.Base(name)

	if machine == "" {
		file := w.ClusterDir("common", base+".yaml")

		if _, err := os.Stat(file); err == nil {
			ui.Info("There's already a config for %s in %s, so we'll use that", name, relPath(w, file))

			return nil
		}

		if err := os.WriteFile(file, []byte(c.Docs), 0o644); err != nil {
			return err
		}

		ui.Item(relPath(w, file), "the config that "+name+" needs")
	} else {
		file := machineFile(w.ClusterDir(), machine)

		added, err := addPatches(file, c.Docs)
		if err != nil {
			return err
		}

		if !added {
			ui.Info("There's already a config for %s in spec.patches for %s, so we'll use that", name, machine)

			return nil
		}

		ui.Item(relPath(w, file), "spec.patches, with the config that "+name+" needs")
	}

	if c.Secret {
		ui.Warn("Replace everything that says CHANGE-ME for %s before you commit. Note that it ends up in git", name)
	}

	if readme != "" {
		ui.Hint("Its README is at %s", readme)
	}

	return nil
}

// leftConfig points at what configures an extension that is gone.
func leftConfig(w *workspace.Workspace, machine, name string) {
	base := path.Base(name)

	if machine == "" {
		file := w.ClusterDir("common", base+".yaml")
		if _, err := os.Stat(file); err == nil {
			ui.Warn("The config for %[2]s is still in %[1]s, so make sure to remove that file in the same commit", relPath(w, file), name)
		}

		return
	}

	if c, ok := extensions.ConfigFor(name); ok {
		if has, _ := hasPatches(machineFile(w.ClusterDir(), machine), c.Docs); has {
			ui.Warn("The config for %[2]s is still in spec.patches for %[1]s, so make sure to remove it in the same commit", machine, name)
		}
	}
}

func machineFile(dir, name string) string {
	return filepath.Join(dir, render.MachinesFolder, name+".yaml")
}

func relPath(w *workspace.Workspace, file string) string {
	if rel, err := filepath.Rel(w.Root, file); err == nil {
		return rel
	}

	return file
}

// reinstalled are the enrolled machines whose schematic the change moves.
func reinstalled(before, after *render.Inventory) []string {
	var out []string

	for _, m := range after.Machines {
		if old, ok := before.Machine(m.Name); ok && old.SchematicID != m.SchematicID {
			out = append(out, m.Name)
		}
	}

	return out
}

// editList adds and removes scalars in the list at path in the spec of a file, making the path
// when it isn't there, and dropping what ends up empty.
func editList(file string, path, add, remove []string) error {
	return yamldoc.Edit(file, func(spec *yaml.Node) {
		at := []*yaml.Node{spec}

		for i, key := range path {
			kind := yaml.MappingNode
			if i == len(path)-1 {
				kind = yaml.SequenceNode
			}

			at = append(at, yamldoc.Child(at[i], key, kind))
		}

		list := at[len(path)]

		for _, e := range add {
			if !slices.ContainsFunc(list.Content, func(n *yaml.Node) bool { return n.Value == e }) {
				list.Content = append(list.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: e})
			}
		}

		list.Content = slices.DeleteFunc(list.Content, func(n *yaml.Node) bool { return slices.Contains(remove, n.Value) })

		for i := len(path); i > 0 && len(at[i].Content) == 0; i-- {
			yamldoc.Delete(at[i-1], path[i-1])
		}
	})
}

// hasPatches says whether a Machine's spec.patches hold a document of each kind and
// name docs have.
func hasPatches(file, docs string) (bool, error) {
	m, err := readMachine(file)
	if err != nil {
		return false, err
	}

	want, err := yamldoc.Nodes([]byte(docs))
	if err != nil {
		return false, err
	}

	have := patchNames(m.Spec.Patches)

	return !slices.ContainsFunc(want, func(d *yaml.Node) bool {
		return !slices.Contains(have, patchNames([]yaml.Node{*d.Content[0]})[0])
	}), nil
}

// addPatches appends docs to a Machine's spec.patches, unless it has them (by kind and
// name) already.
func addPatches(file, docs string) (bool, error) {
	if has, err := hasPatches(file, docs); err != nil || has {
		return false, err
	}

	nodes, err := yamldoc.Nodes([]byte(docs))
	if err != nil {
		return false, err
	}

	return true, editMachine(file, func(_, patches *yaml.Node) {
		for _, d := range nodes {
			patches.Content = append(patches.Content, d.Content[0])
		}
	})
}
