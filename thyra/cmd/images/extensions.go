package images

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	flag "github.com/spf13/pflag"
	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/extensions"
	"github.com/vehagn/thyra/thyra/git"
	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/internal/clusterdir"
	"github.com/vehagn/thyra/thyra/internal/host"
	"github.com/vehagn/thyra/thyra/internal/yamldoc"
	"github.com/vehagn/thyra/thyra/netdocs"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// The official extensions of a schematic in cluster.yaml, and in a Machine or a Class.
var (
	schematicExtensionsPath = []string{"schematic", "customization", "systemExtensions", "officialExtensions"}
	extensionsPath          = []string{"extensions"}
)

// clusterExtensionsPath is where the spec in a cluster.yaml has the extensions.
func clusterExtensionsPath(file string) []string {
	return append([]string{render.OSKey(file)}, schematicExtensionsPath...)
}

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
			exts := t.schematic.Customization.SystemExtensions.OfficialExtensions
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
		for _, e := range inv.Spec.OS.Schematic.Customization.SystemExtensions.OfficialExtensions {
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

// extensionsOptions are add's and remove's flags.
type extensionsOptions struct {
	machine string
	class   string
	noBuild bool
	yes     bool
}

func extensionsFlags(fs *flag.FlagSet) *extensionsOptions {
	o := &extensionsOptions{}
	fs.StringVar(&o.machine, "machine", "", "only for this machine (spec.extensions in its Machine), instead of for every machine (cluster.yaml)")
	fs.StringVar(&o.class, "class", "", "only for the machines of this class, i.e. a folder in classes/. Their boot ISOs get it too (spec.extensions in its class.yaml)")
	fs.BoolVar(&o.noBuild, "no-build", false, "don't build the installer now (you can do that later with thyra os installer --missing)")
	fs.BoolVar(&o.yes, "yes", false, "don't ask")

	return o
}

// CmdExtensionsAdd adds official extensions to every machine (cluster.yaml), to those of a
// class (its Class) or to one (its Machine), writes the documents some need, and builds the installer.
func CmdExtensionsAdd(fs *flag.FlagSet) cli.RunIn {
	o := extensionsFlags(fs)

	return func(ctx context.Context, w *workspace.Workspace, pos []string) error {
		if len(pos) == 0 {
			return cli.Missing("the name of an extension", "thyra os extensions add <name>... [--class <class>] [--machine <name>]")
		}

		return changeExtensions(ctx, w, pos, nil, o)
	}
}

// CmdExtensionsRemove takes official extensions off every machine, off a class, or off one.
func CmdExtensionsRemove(fs *flag.FlagSet) cli.RunIn {
	o := extensionsFlags(fs)

	return func(ctx context.Context, w *workspace.Workspace, pos []string) error {
		if len(pos) == 0 {
			return cli.Missing("the name of an extension", "thyra os extensions remove <name>... [--class <class>] [--machine <name>]")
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

	switch _, ok := before.Machine(o.machine); {
	case o.machine != "" && o.class != "":
		return errors.New("it's either --machine or --class")
	case o.machine != "" && !ok:
		return cli.UnknownMachine(o.machine, "git", cli.MachineNames())
	case o.class != "":
		if err := CheckClass(w, o.class); err != nil {
			return err
		}
	}

	clusterFile := clusterdir.ClusterFilePath(w)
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

		if o.class != "" {
			err = addToClass(w, before, o.class, names)
		} else {
			err = addTo(w, before, o.machine, names)
		}

		if err != nil {
			return err
		}

		message = git.CommitMessage(before.Cluster.Name, "feat", "add "+ui.List(names, "extensions")+ui.Prefixed(" to ", cmp.Or(o.machine, o.class)))

		ui.Section("Config for the extensions")

		for _, n := range names {
			if err := writeExtensionConfig(w, o, n, before.Spec.OS.ExtensionsVersionOrDefault()); err != nil {
				return err
			}
		}
	default:
		names := make([]string, 0, len(remove))

		for _, r := range remove {
			n, err := ownName(before, o, r)
			if err != nil {
				return err
			}

			names = append(names, n)
		}

		file, path := clusterFile, clusterExtensionsPath(clusterFile)

		switch {
		case o.machine != "":
			file, path = clusterdir.MachineFile(dir, o.machine), extensionsPath
		case o.class != "":
			file, path = classFile(w, o.class), extensionsPath
		}

		if err := yamldoc.EditList(file, path, nil, names); err != nil {
			return err
		}

		ui.Item(w.Rel(file), "without "+strings.Join(names, ", "))

		message = git.CommitMessage(before.Cluster.Name, "chore", "remove "+ui.List(names, "extensions")+ui.Prefixed(" from ", cmp.Or(o.machine, o.class)))

		for _, n := range names {
			leftConfig(w, o, n)
		}
	}

	after, err := render.LoadInventory(dir)
	if err != nil {
		return err
	}

	// A class may have a class.yaml only now.
	list, err := WriteMachineList(w)
	if err != nil {
		return err
	}

	builds := ClusterBuilds(w)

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
			if err := EnsureInstallers(ctx, w, after, InstallerOptions{}); err != nil {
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

	changed := w.Path()
	if file := clusterdir.ClusterFile(w); o.machine == "" && o.class == "" && !strings.HasPrefix(file, changed+"/") {
		changed = file + " " + changed
	}

	if list != "" && o.class != "" {
		changed += " " + list
	}

	next := []string{"Take a look at the changes, before you commit and sync them by running",
		"  `git add " + changed + " && git commit -m \"" + message + "\"`"}
	if builds {
		next = append(next, "  `git push`", "  `"+followBuild(w)+"` (wait for the build)")
	}

	ui.Box("Next", append(next, "  `thyra sync`")...)

	return nil
}

// addTo adds names to every machine (cluster.yaml) or to one (its Machine). A name every
// machine has now leaves the Machines that listed it on their own.
func addTo(w *workspace.Workspace, inv *render.Inventory, machine string, names []string) error {
	dir := w.ClusterDir()
	cluster := inv.Spec.OS.Schematic.Customization.SystemExtensions.OfficialExtensions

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

		file := clusterdir.ClusterFilePath(w)
		if err := yamldoc.EditList(file, clusterExtensionsPath(file), fresh, nil); err != nil {
			return err
		}

		ui.Item(w.Rel(file), "every machine gets "+strings.Join(fresh, ", "))

		for _, m := range inv.Machines {
			var own []string

			for _, n := range fresh {
				if slices.Contains(m.OwnExtensions, n) {
					own = append(own, n)
				}
			}

			if len(own) == 0 {
				continue
			}

			mf := clusterdir.MachineFile(dir, m.Name)
			if err := yamldoc.EditList(mf, extensionsPath, nil, own); err != nil {
				return err
			}

			ui.Item(w.Rel(mf), "without "+strings.Join(own, ", ")+", since every machine gets it now")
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

	file := clusterdir.MachineFile(dir, machine)
	if err := yamldoc.EditList(file, extensionsPath, fresh, nil); err != nil {
		return err
	}

	ui.Item(w.Rel(file), "only "+machine+" gets "+strings.Join(fresh, ", "))

	return nil
}

// classFile is where a class has its Class.
func classFile(w *workspace.Workspace, class string) string {
	return w.ClusterDir(render.ClassesFolder, class, render.ClassFile)
}

// CheckClass refuses a class that isn't there.
func CheckClass(w *workspace.Workspace, class string) error {
	have, err := render.Classes(w.ClusterDir())
	folder := w.Path(render.ClassesFolder) + "/"

	switch {
	case err != nil || slices.Contains(have, class):
		return err
	case len(have) == 0:
		return fmt.Errorf("there's no class %s, since %s has none yet. Make the folder %s%s/ for it first", class, folder, folder, class)
	default:
		return fmt.Errorf("there's no class %s in %s, only %s", class, folder, strings.Join(have, ", "))
	}
}

// AddClassExtensions adds extensions to a class, which may not have a Class yet.
func AddClassExtensions(w *workspace.Workspace, class string, names []string) error {
	file := classFile(w, class)
	if workspace.Exists(file) {
		return yamldoc.EditList(file, extensionsPath, names, nil)
	}

	return os.WriteFile(file, []byte("# What machines of the class "+class+" get on top of the Talos documents in this folder. The extensions\n"+
		"# are also on their boot ISOs.\napiVersion: "+v1alpha1.APIVersion+"\nkind: "+v1alpha1.KindClass+"\nmetadata:\n  name: "+class+
		"\n\nspec:\n  extensions:\n    - "+strings.Join(names, "\n    - ")+"\n"), 0o644)
}

// addToClass adds the names that the class and the cluster don't have yet to the class.
func addToClass(w *workspace.Workspace, inv *render.Inventory, class string, names []string) error {
	var fresh []string

	for _, n := range names {
		switch {
		case slices.Contains(inv.Spec.OS.Schematic.Customization.SystemExtensions.OfficialExtensions, n):
			ui.Info("Every machine already has %s (cluster.yaml)", n)
		case slices.Contains(inv.Classes[class].Extensions, n):
			ui.Info("The class %s already has %s", class, n)
		default:
			fresh = append(fresh, n)
		}
	}

	if len(fresh) == 0 {
		return nil
	}

	ui.Item(w.Rel(classFile(w, class)), "the machines of this class get "+strings.Join(fresh, ", "))

	return AddClassExtensions(w, class, fresh)
}

// ownName finds what to remove: a name the cluster (or the class, or the machine) lists, typed in
// full or as its last part.
func ownName(inv *render.Inventory, o *extensionsOptions, typed string) (string, error) {
	cluster := inv.Spec.OS.Schematic.Customization.SystemExtensions.OfficialExtensions

	machine, list, where := o.machine, cluster, "cluster.yaml"

	switch {
	case machine != "":
		m, _ := inv.Machine(machine)
		list, where = m.OwnExtensions, machine
	case o.class != "":
		list, where = inv.Classes[o.class].Extensions, "the class "+o.class
	}

	if n, err := extensions.Resolve(list, []string{typed}); err == nil {
		return n[0], nil
	}

	for _, c := range slices.Sorted(maps.Keys(inv.Classes)) {
		if _, err := extensions.Resolve(inv.Classes[c].Extensions, []string{typed}); err == nil && o.class == "" {
			return "", fmt.Errorf("the class %s has %s. To remove it from there, use --class %s", c, typed, c)
		}
	}

	if machine == "" && o.class == "" {
		for _, m := range inv.Machines {
			if _, err := extensions.Resolve(m.OwnExtensions, []string{typed}); err == nil {
				return "", fmt.Errorf("only %s has %s. To remove it from there, add --machine %s", m.Name, typed, m.Name)
			}
		}
	} else if _, err := extensions.Resolve(cluster, []string{typed}); err == nil {
		return "", fmt.Errorf("every machine has %s (cluster.yaml). To remove it from all of them, leave out --%s", typed, map[bool]string{true: "machine", false: "class"}[machine != ""])
	}

	return "", fmt.Errorf("%s doesn't have %s. It has %s", where, typed, orNone(list))
}

// writeExtensionConfig writes the documents an extension needs to do anything: to
// common/<name>.yaml for every machine, the same in the folder of a class, and into the Machine's
// spec.patches for one. What is there already is kept.
func writeExtensionConfig(w *workspace.Workspace, o *extensionsOptions, name, version string) error {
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

	machine := o.machine
	if machine == "" {
		file := configFile(w, o, base)

		if _, err := os.Stat(file); err == nil {
			ui.Info("There's already a config for %s in %s, so we'll use that", name, w.Rel(file))

			return nil
		}

		if err := os.WriteFile(file, []byte(c.Docs), 0o644); err != nil {
			return err
		}

		ui.Item(w.Rel(file), "the config that "+name+" needs")
	} else {
		file := clusterdir.MachineFile(w.ClusterDir(), machine)

		added, err := addPatches(file, c.Docs)
		if err != nil {
			return err
		}

		if !added {
			ui.Info("There's already a config for %s in spec.patches for %s, so we'll use that", name, machine)

			return nil
		}

		ui.Item(w.Rel(file), "spec.patches, with the config that "+name+" needs")
	}

	if c.Secret {
		ui.Warn("Replace everything that says CHANGE-ME for %s before you commit. Note that it ends up in git", name)
	}

	if readme != "" {
		ui.Hint("Its README is at %s", readme)
	}

	return nil
}

// configFile is where every machine, or those of a class, have the documents of an extension.
func configFile(w *workspace.Workspace, o *extensionsOptions, base string) string {
	if o.class != "" {
		return w.ClusterDir(render.ClassesFolder, o.class, base+".yaml")
	}

	return w.ClusterDir("common", base+".yaml")
}

// leftConfig points at what configures an extension that is gone.
func leftConfig(w *workspace.Workspace, o *extensionsOptions, name string) {
	machine, base := o.machine, path.Base(name)

	if machine == "" {
		file := configFile(w, o, base)
		if _, err := os.Stat(file); err == nil {
			ui.Warn("The config for %[2]s is still in %[1]s, so make sure to remove that file in the same commit", w.Rel(file), name)
		}

		return
	}

	if c, ok := extensions.ConfigFor(name); ok {
		if has, _ := hasPatches(clusterdir.MachineFile(w.ClusterDir(), machine), c.Docs); has {
			ui.Warn("The config for %[2]s is still in spec.patches for %[1]s, so make sure to remove it in the same commit", machine, name)
		}
	}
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

// hasPatches says whether a Machine's spec.patches hold a document of each kind and
// name docs have.
func hasPatches(file, docs string) (bool, error) {
	m, err := clusterdir.ReadMachine(file)
	if err != nil {
		return false, err
	}

	want, err := yamldoc.Nodes([]byte(docs))
	if err != nil {
		return false, err
	}

	have := netdocs.PatchNames(m.Spec.Patches)

	return !slices.ContainsFunc(want, func(d *yaml.Node) bool {
		return !slices.Contains(have, netdocs.PatchNames([]yaml.Node{*d.Content[0]})[0])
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

	return true, clusterdir.EditMachine(file, func(_, patches *yaml.Node) {
		for _, d := range nodes {
			patches.Content = append(patches.Content, d.Content[0])
		}
	})
}

// AddClusterExtensions adds official extensions to cluster.yaml, for every machine.
func AddClusterExtensions(w *workspace.Workspace, names []string) error {
	file := clusterdir.ClusterFilePath(w)

	return yamldoc.EditList(file, clusterExtensionsPath(file), names, nil)
}
