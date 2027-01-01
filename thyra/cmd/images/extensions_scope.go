package images

import (
	"embed"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/extensions"
	"github.com/vehagn/thyra/thyra/internal/clusterdir"
	"github.com/vehagn/thyra/thyra/internal/templates"
	"github.com/vehagn/thyra/thyra/internal/yamldoc"
	"github.com/vehagn/thyra/thyra/netdocs"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

//go:embed files
var files embed.FS

// kind is who can get an extension.
type kind int

const (
	everyone kind = iota
	ofClass
	oneMachine
)

// scope is who gets an extension: every machine, those of a class, or one. Each has a file with a list of
// its own extensions, and a place for the Talos documents that those need.
type scope struct {
	kind kind
	// name is the class's or the machine's, and empty for every machine.
	name string
	// file is the one with the list, which is at path in its spec.
	file string
	path []string
	// own are the extensions in the list now.
	own []string
	// has is how a sentence about what's there already starts, and gets one about what's new.
	has, gets string
	// config is where the documents are that an extension needs.
	config func(extension string) config
}

// newScope is the scope of a command: the machine or the class with that name, or every machine if both
// are empty.
func newScope(w *workspace.Workspace, inv *render.Inventory, machine, class string) (scope, error) {
	switch {
	case machine != "" && class != "":
		return scope{}, errors.New("it's either --machine or --class")
	case machine != "":
		m, ok := inv.Machine(machine)
		if !ok {
			return scope{}, cli.UnknownMachine(machine, "git", cli.MachineNames())
		}

		file := clusterdir.MachineFile(w.ClusterDir(), machine)

		return scope{
			kind: oneMachine, name: machine, file: file, path: []string{"extensions"}, own: m.OwnExtensions,
			has: machine, gets: "only " + machine + " gets",
			config: func(string) config { return inMachine{w, machine, file} },
		}, nil
	case class != "":
		return classScope(w, inv.Classes[class].Extensions, class), CheckClass(w, class)
	}

	return clusterScope(w, inv.Spec.OS.Schematic.Extensions()), nil
}

func clusterScope(w *workspace.Workspace, own []string) scope {
	return scope{
		file: clusterdir.ClusterFilePath(w), path: []string{"os", "schematic", "customization", "systemExtensions", "officialExtensions"}, own: own,
		has: "Every machine", gets: "every machine gets",
		config: func(extension string) config { return inFile{w, w.ClusterDir("common", path.Base(extension)+".yaml")} },
	}
}

func classScope(w *workspace.Workspace, own []string, class string) scope {
	return scope{
		kind: ofClass, name: class, file: w.ClusterDir(render.ClassesFolder, class, render.ClassFile), path: []string{"extensions"}, own: own,
		has: "The class " + class, gets: "the machines of this class get",
		config: func(extension string) config {
			return inFile{w, w.ClusterDir(render.ClassesFolder, class, path.Base(extension)+".yaml")}
		},
	}
}

// String is the scope in a sentence.
func (s scope) String() string {
	switch s.kind {
	case ofClass:
		return "the class " + s.name
	case oneMachine:
		return s.name
	}

	return "cluster.yaml"
}

// edit changes the list. A class may not have a file for it yet.
func (s scope) edit(add, remove []string) error {
	if s.kind != ofClass || workspace.Exists(s.file) {
		return yamldoc.EditList(s.file, s.path, add, remove)
	}

	text, err := templates.Fill(files, "files/class.yaml.tmpl", map[string]any{
		"APIVersion": v1alpha1.APIVersion, "Kind": v1alpha1.KindClass, "Name": s.name, "Extensions": add,
	})
	if err != nil {
		return err
	}

	return os.WriteFile(s.file, text, 0o644)
}

// add adds the extensions that the machines don't have yet.
func (s scope) add(w *workspace.Workspace, inv *render.Inventory, names []string) error {
	var fresh []string

	for _, n := range names {
		switch {
		case slices.Contains(inv.Spec.OS.Schematic.Extensions(), n):
			ui.Info("Every machine already has %s (cluster.yaml)", n)
		case slices.Contains(s.all(inv), n):
			ui.Info("%s already has %s", s.has, n)
		default:
			fresh = append(fresh, n)
		}
	}

	if len(fresh) == 0 {
		return nil
	}

	if err := s.edit(fresh, nil); err != nil {
		return err
	}

	ui.Item(w.Rel(s.file), s.gets+" "+strings.Join(fresh, ", "))

	if s.kind == everyone {
		return dropFromMachines(w, inv, fresh)
	}

	return nil
}

// all are the extensions that the scope's machines have, its own or not.
func (s scope) all(inv *render.Inventory) []string {
	if s.kind == oneMachine {
		m, _ := inv.Machine(s.name)

		return m.Extensions // with those of its classes
	}

	return s.own
}

// dropFromMachines takes the extensions that every machine has now out of the machines' own lists.
func dropFromMachines(w *workspace.Workspace, inv *render.Inventory, names []string) error {
	for _, m := range inv.Machines {
		own := slices.DeleteFunc(slices.Clone(names), func(n string) bool { return !slices.Contains(m.OwnExtensions, n) })
		if len(own) == 0 {
			continue
		}

		file := clusterdir.MachineFile(w.ClusterDir(), m.Name)
		if err := yamldoc.EditList(file, []string{"extensions"}, nil, own); err != nil {
			return err
		}

		ui.Item(w.Rel(file), "without "+strings.Join(own, ", ")+", since every machine gets it now")
	}

	return nil
}

// find is the extension in the list that was meant, typed in full or as its last part. If someone else has it,
// the error says how to remove it there.
func (s scope) find(inv *render.Inventory, typed string) (string, error) {
	if n, err := extensions.Resolve(s.own, []string{typed}); err == nil {
		return n[0], nil
	}

	in := func(list []string) bool {
		_, err := extensions.Resolve(list, []string{typed})

		return err == nil
	}

	if s.kind != ofClass {
		for _, c := range slices.Sorted(maps.Keys(inv.Classes)) {
			if in(inv.Classes[c].Extensions) {
				return "", fmt.Errorf("the class %s has %s. To remove it from there, use --class %s", c, typed, c)
			}
		}
	}

	if s.kind == everyone {
		for _, m := range inv.Machines {
			if in(m.OwnExtensions) {
				return "", fmt.Errorf("only %s has %s. To remove it from there, add --machine %s", m.Name, typed, m.Name)
			}
		}
	} else if in(inv.Spec.OS.Schematic.Extensions()) {
		return "", fmt.Errorf("every machine has %s (cluster.yaml). To remove it from all of them, leave out --%s", typed, map[kind]string{ofClass: "class", oneMachine: "machine"}[s.kind])
	}

	return "", fmt.Errorf("%s doesn't have %s. It has %s", s, typed, orNone(s.own))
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

// AddClusterExtensions adds official extensions to cluster.yaml, for every machine.
func AddClusterExtensions(w *workspace.Workspace, names []string) error {
	return clusterScope(w, nil).edit(names, nil)
}

// AddClassExtensions adds extensions to a class, which may not have a Class yet.
func AddClassExtensions(w *workspace.Workspace, class string, names []string) error {
	return classScope(w, nil, class).edit(names, nil)
}

// config is where the Talos documents are that an extension needs before it does anything.
type config interface {
	// has says if they're there already.
	has(docs string) (bool, error)
	// add puts them there, and says so about the extension.
	add(docs, extension string) error
	// String is the place in a sentence.
	String() string
}

// addConfig adds the documents that an extension needs, unless they're there already, and says where to read
// more.
func addConfig(w *workspace.Workspace, to config, name, version string) error {
	readme := extensions.README(name, version)

	c, ok := extensions.ConfigFor(name)
	if !ok {
		ui.Hint("%s doesn't need any config%s", name, ui.Prefixed(". Its README is at ", readme))

		return nil
	}

	if has, err := to.has(c.Docs); err != nil {
		return err
	} else if has {
		ui.Info("There's already a config for %s in %s, so we'll use that", name, to)

		return nil
	}

	if err := to.add(c.Docs, name); err != nil {
		return err
	}

	if c.Secret {
		ui.Warn("Replace everything that says CHANGE-ME for %s before you commit. Note that it ends up in git", name)
	}

	if readme != "" {
		ui.Hint("Its README is at %s", readme)
	}

	return nil
}

// inFile is a file of its own for an extension, in common/ or the folder of a class.
type inFile struct {
	w    *workspace.Workspace
	file string
}

func (f inFile) String() string           { return f.w.Rel(f.file) }
func (f inFile) has(string) (bool, error) { return workspace.Exists(f.file), nil }

func (f inFile) add(docs, extension string) error {
	if err := os.WriteFile(f.file, []byte(docs), 0o644); err != nil {
		return err
	}

	ui.Item(f.w.Rel(f.file), "the config that "+extension+" needs")

	return nil
}

// inMachine is spec.patches of a machine.
type inMachine struct {
	w             *workspace.Workspace
	machine, file string
}

func (m inMachine) String() string { return "spec.patches for " + m.machine }

// has goes by the kind and name of each document.
func (m inMachine) has(docs string) (bool, error) {
	if docs == "" {
		return false, nil
	}

	machine, err := clusterdir.ReadMachine(m.file)
	if err != nil {
		return false, err
	}

	want, err := yamldoc.Nodes([]byte(docs))
	if err != nil {
		return false, err
	}

	have := netdocs.PatchNames(machine.Spec.Patches)

	return !slices.ContainsFunc(want, func(d *yaml.Node) bool {
		return !slices.Contains(have, netdocs.PatchNames([]yaml.Node{*d.Content[0]})[0])
	}), nil
}

func (m inMachine) add(docs, extension string) error {
	nodes, err := yamldoc.Nodes([]byte(docs))
	if err != nil {
		return err
	}

	if err := clusterdir.EditMachine(m.file, func(_, patches *yaml.Node) {
		for _, d := range nodes {
			patches.Content = append(patches.Content, d.Content[0])
		}
	}); err != nil {
		return err
	}

	ui.Item(m.w.Rel(m.file), "spec.patches, with the config that "+extension+" needs")

	return nil
}
