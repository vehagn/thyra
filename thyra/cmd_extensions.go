package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/extensions"
	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/workspace"
)

// The official extensions of a schematic, in cluster.yaml and in a Machine.
var (
	clusterExtensionsPath = []string{"spec", "talos", "schematic", "customization", "systemExtensions", "officialExtensions"}
	machineExtensionsPath = []string{"spec", "extensions"}
)

// cmdExtensionsList shows the extensions the cluster's machines get, the installers that
// carry them, and what each machine runs.
func cmdExtensionsList(args []string) error {
	fs := flag.NewFlagSet("talos extensions list", flag.ContinueOnError)
	offline := fs.Bool("offline", false, "list them without asking the registry or the machines")

	if _, err := parseArgs(fs, args); err != nil {
		return err
	}

	w, err := needWorkspace()
	if err != nil {
		return err
	}

	inv, err := render.LoadInventory(w.ClusterDir())
	if err != nil {
		return err
	}

	ctx, stop := signalContext()
	defer stop()

	targets, err := installerTargets(inv)
	if err != nil {
		return err
	}

	section("Extensions (siderolabs/extensions %s)", inv.Spec.Talos.ExtensionsVersionOrDefault())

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

		item(t.whose(), what)
		hintf("installer %s%s", t.ref, installerState(ctx, w, inv, t.ref, *offline))

		for _, name := range t.machines {
			if r, ok := running[name]; ok {
				hintf("%s is running %s%s", name, orNone(r), missingNote(exts, r))
			}
		}
	}

	return nil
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
		return ui.style(styleDim, " (we couldn't check if it exists: "+dialError(err)+")")
	case ok:
		return " " + ui.style(styleOK, "✓")
	case inv.Spec.Talos.Installer == "":
		return " " + ui.style(styleWarn, "(not registered yet, run thyra talos schematic --register)")
	default:
		return " " + ui.style(styleWarn, "(not built yet, run thyra talos installer --missing)")
	}
}

func missingNote(want, running []string) string {
	var missing []string

	for _, e := range want {
		if !slices.Contains(running, e[strings.LastIndex(e, "/")+1:]) {
			missing = append(missing, e)
		}
	}

	if len(missing) == 0 {
		return ""
	}

	return ui.style(styleWarn, " (without "+strings.Join(missing, ", ")+" until you reinstall it with thyra sync)")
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

	bundle, err := secrets.LoadBundle(w.File(workspace.SecretsBundle))
	if err != nil {
		return out
	}

	var addrs []string

	for _, m := range inv.Machines {
		if m.Address != "" {
			addrs = append(addrs, m.Address)
		}
	}

	if len(addrs) == 0 {
		return out
	}

	cfg, err := rollout.AdminTalosConfig(bundle, addrs)
	if err != nil {
		return out
	}

	machines := &rollout.TalosMachines{Config: cfg, Timeout: 5 * time.Second}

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
func cmdExtensionsAvailable(args []string) error {
	fs := flag.NewFlagSet("talos extensions available", flag.ContinueOnError)

	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}

	w, err := needWorkspace()
	if err != nil {
		return err
	}

	inv, err := render.LoadInventory(w.ClusterDir())
	if err != nil {
		return err
	}

	ctx, stop := signalContext()
	defer stop()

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
			fmt.Printf("%s  %s\n", name, ui.style(styleOK, "("+who+")"))
		} else {
			fmt.Println(name)
		}
	}

	return nil
}

// extensionCatalogue reads a release's official extensions; tests swap it.
var extensionCatalogue = imager.ExtensionNames

func readCatalogue(ctx context.Context, inv *render.Inventory) ([]string, error) {
	version := inv.Spec.Talos.ExtensionsVersionOrDefault()

	s := begin("Reading the list of extensions (siderolabs/extensions %s)", version)

	names, err := extensionCatalogue(ctx, version)
	if err != nil {
		s.fail("Couldn't read the list of extensions (siderolabs/extensions %s)", version)

		return nil, err
	}

	s.end()

	return names, nil
}

// extensionsOptions are add's and remove's flags.
type extensionsOptions struct {
	machine string
	noBuild bool
	yes     bool
}

func extensionsFlags(name string) (*flag.FlagSet, *extensionsOptions) {
	fs := flag.NewFlagSet("talos extensions "+name, flag.ContinueOnError)
	o := &extensionsOptions{}
	fs.StringVar(&o.machine, "machine", "", "only for this machine (spec.extensions in its Machine), instead of for every machine (cluster.yaml)")
	fs.BoolVar(&o.noBuild, "no-build", false, "don't build the installer now (you can do that later with thyra talos installer --missing)")
	fs.BoolVar(&o.yes, "yes", false, "don't ask")

	return fs, o
}

// cmdExtensionsAdd adds official extensions to every machine (cluster.yaml) or to one
// (its Machine), writes the documents some need, and builds the installer.
func cmdExtensionsAdd(args []string) error {
	fs, o := extensionsFlags("add")

	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}

	if len(pos) == 0 {
		return missing("the name of an extension", "thyra talos extensions add <name>... [--machine <name>]")
	}

	w, err := needWorkspace()
	if err != nil {
		return err
	}

	ctx, stop := signalContext()
	defer stop()

	return changeExtensions(ctx, w, pos, nil, o)
}

// cmdExtensionsRemove takes official extensions off every machine or off one.
func cmdExtensionsRemove(args []string) error {
	fs, o := extensionsFlags("remove")

	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}

	if len(pos) == 0 {
		return missing("the name of an extension", "thyra talos extensions remove <name>... [--machine <name>]")
	}

	w, err := needWorkspace()
	if err != nil {
		return err
	}

	ctx, stop := signalContext()
	defer stop()

	return changeExtensions(ctx, w, nil, pos, o)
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

		message = commitMessage(before, "feat", "add "+listed(names, "extensions")+prefixed(" to ", o.machine))

		section("Config for the extensions")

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

		item(relPath(w, file), "without "+strings.Join(names, ", "))

		message = commitMessage(before, "chore", "remove "+listed(names, "extensions")+prefixed(" from ", o.machine))

		for _, n := range names {
			leftConfig(w, o.machine, n)
		}
	}

	after, err := render.LoadInventory(dir)
	if err != nil {
		return err
	}

	if !o.noBuild {
		ok := o.yes
		if !ok {
			ok, err = newPrompter(false).yesNo("Build the installer now? (The machines install from it)", true)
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

	section("Next sync")

	if len(reinstalls) == 0 {
		hintf("None of the machines have to be reinstalled")
	} else {
		hintf("To apply this, thyra sync has to drain, reinstall, and restart %s%s. The Talos version",
			listed(reinstalls, "machines"), plural(len(reinstalls), "", ", one at a time"))
		hintf("stays the same. If a machine comes back without its extensions, we stop there")
	}

	box("Next",
		"Take a look at the changes, before you commit and sync them by running",
		"  `git add "+w.Path()+" && git commit -m \""+message+"\"`",
		"  `thyra sync`")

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
				infof("Every machine already has %s", n)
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

		item(relPath(w, file), "every machine gets "+strings.Join(fresh, ", "))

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

			item(relPath(w, mf), "without "+strings.Join(own, ", ")+", since every machine gets it now")
		}

		return nil
	}

	m, _ := inv.Machine(machine)

	var fresh []string

	for _, n := range names {
		switch {
		case slices.Contains(cluster, n):
			infof("Every machine already has %s (cluster.yaml)", n)
		case slices.Contains(m.Extensions, n):
			infof("%s already has %s", machine, n)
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

	item(relPath(w, file), "only "+machine+" gets "+strings.Join(fresh, ", "))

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
			hintf("%s doesn't need any config. Its README is at %s", name, readme)
		} else {
			hintf("%s doesn't need any config", name)
		}

		return nil
	}

	base := name[strings.LastIndex(name, "/")+1:]

	if machine == "" {
		file := filepath.Join(w.ClusterDir(), "common", base+".yaml")

		if _, err := os.Stat(file); err == nil {
			infof("There's already a config for %s in %s, so we'll use that", name, relPath(w, file))

			return nil
		}

		if err := os.WriteFile(file, []byte(c.Docs), 0o644); err != nil {
			return err
		}

		item(relPath(w, file), "the config that "+name+" needs")
	} else {
		file := machineFile(w.ClusterDir(), machine)

		added, err := addPatches(file, c.Docs)
		if err != nil {
			return err
		}

		if !added {
			infof("There's already a config for %s in spec.patches for %s, so we'll use that", name, machine)

			return nil
		}

		item(relPath(w, file), "spec.patches, with the config that "+name+" needs")
	}

	if c.Secret {
		warnf("Replace everything that says CHANGE-ME for %s before you commit. Note that it ends up in git", name)
	}

	if readme != "" {
		hintf("Its README is at %s", readme)
	}

	return nil
}

// leftConfig points at what configures an extension that is gone.
func leftConfig(w *workspace.Workspace, machine, name string) {
	base := name[strings.LastIndex(name, "/")+1:]

	if machine == "" {
		file := filepath.Join(w.ClusterDir(), "common", base+".yaml")
		if _, err := os.Stat(file); err == nil {
			warnf("The config for %[2]s is still in %[1]s, so make sure to remove that file in the same commit", relPath(w, file), name)
		}

		return
	}

	if c, ok := extensions.ConfigFor(name); ok {
		if has, _ := hasPatches(machineFile(w.ClusterDir(), machine), c.Docs); has {
			warnf("The config for %[2]s is still in spec.patches for %[1]s, so make sure to remove it in the same commit", machine, name)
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

// editList adds and removes scalars in the list at path in a file with one YAML
// document, making the path when it isn't there and dropping the list when it ends up
// empty. The rest of the file, comments and all, stays.
func editList(file string, path, add, remove []string) error {
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}

	if len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return fmt.Errorf("%s has to hold a single document", file)
	}

	parents := []*yaml.Node{doc.Content[0]}
	node := doc.Content[0]

	for i, key := range path {
		next := mapValue(node, key)
		if next == nil {
			if len(add) == 0 {
				return nil // nothing to take away
			}

			kind := yaml.MappingNode
			if i == len(path)-1 {
				kind = yaml.SequenceNode
			}

			next = &yaml.Node{Kind: kind}
			node.Content = append(node.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: key}, next)
		}

		next.Style = 0
		node = next
		parents = append(parents, node)
	}

	for _, e := range add {
		if !slices.ContainsFunc(node.Content, func(n *yaml.Node) bool { return n.Value == e }) {
			node.Content = append(node.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: e})
		}
	}

	node.Content = slices.DeleteFunc(node.Content, func(n *yaml.Node) bool { return slices.Contains(remove, n.Value) })

	// An emptied list goes, and so does each mapping it leaves empty, up to spec.
	for i := len(path) - 1; i >= 1 && len(parents[i+1].Content) == 0; i-- {
		deleteKey(parents[i], path[i])
	}

	return writeYAML(file, &doc)
}

func deleteKey(m *yaml.Node, key string) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content = slices.Delete(m.Content, i, i+2)

			return
		}
	}
}

func writeYAML(file string, doc *yaml.Node) error {
	var out bytes.Buffer

	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)

	if err := enc.Encode(doc); err != nil {
		return err
	}

	if err := enc.Close(); err != nil {
		return err
	}

	return os.WriteFile(file, out.Bytes(), 0o644)
}

// docKey is a Talos document's kind and name, which say what it configures.
type docKey struct{ kind, name string }

func docKeys(docs string) ([]docKey, []*yaml.Node, error) {
	var keys []docKey

	var nodes []*yaml.Node

	dec := yaml.NewDecoder(strings.NewReader(docs))

	for {
		var n yaml.Node
		if err := dec.Decode(&n); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}

			return nil, nil, err
		}

		m := n.Content[0]
		keys = append(keys, docKey{kind: scalarAt(m, "kind"), name: scalarAt(m, "name")})
		nodes = append(nodes, m)
	}

	return keys, nodes, nil
}

func scalarAt(m *yaml.Node, key string) string {
	if v := mapValue(m, key); v != nil {
		return v.Value
	}

	return ""
}

// hasPatches says whether a Machine's spec.patches hold a document of each kind and
// name docs have.
func hasPatches(file, docs string) (bool, error) {
	keys, _, err := docKeys(docs)
	if err != nil {
		return false, err
	}

	data, err := os.ReadFile(file)
	if err != nil {
		return false, err
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return false, err
	}

	patches := mapValue(mapValue(doc.Content[0], "spec"), "patches")
	if patches == nil {
		return false, nil
	}

	for _, k := range keys {
		if !slices.ContainsFunc(patches.Content, func(p *yaml.Node) bool {
			return scalarAt(p, "kind") == k.kind && scalarAt(p, "name") == k.name
		}) {
			return false, nil
		}
	}

	return true, nil
}

// addPatches appends docs to a Machine's spec.patches, unless it has them (by kind and
// name) already.
func addPatches(file, docs string) (bool, error) {
	if has, err := hasPatches(file, docs); err != nil || has {
		return false, err
	}

	_, nodes, err := docKeys(docs)
	if err != nil {
		return false, err
	}

	data, err := os.ReadFile(file)
	if err != nil {
		return false, err
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return false, err
	}

	spec := mapValue(doc.Content[0], "spec")
	if spec == nil {
		return false, fmt.Errorf("%s has no spec", file)
	}

	patches := mapValue(spec, "patches")
	if patches == nil {
		patches = &yaml.Node{Kind: yaml.SequenceNode}
		spec.Content = append(spec.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "patches"}, patches)
	}

	patches.Style = 0
	patches.Content = append(patches.Content, nodes...)

	return true, writeYAML(file, &doc)
}
