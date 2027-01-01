package scaffold

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/internal/yamldoc"
)

// FluxKustomization is the file in a folder of infrastructure/ that tells Flux to apply the rest of it.
const FluxKustomization = "flux-ks.yaml"

// listName is the list of what Flux applies, in the folder that it syncs. ListFolder has one in a
// folder without that, for what's outside of it.
const (
	listName   = "kustomization.yaml"
	ListFolder = "thyra"
)

// AddResources adds files to the kustomization.yaml in the folder that Flux syncs, since Flux only
// applies what that lists. It returns the file if it changed it. Without one, Flux applies every
// manifest in the folder, and only those that are elsewhere need a list, in a folder of its own. Both
// folder and files are relative to root.
func AddResources(root, folder string, files ...string) (string, error) {
	files = slices.DeleteFunc(slices.Clone(files), func(f string) bool {
		return !isManifest(f) || isList(path.Base(f))
	})

	if folder == "" || len(files) == 0 {
		return "", nil
	}

	folder = path.Clean(folder)

	list, err := listIn(root, folder)
	if err != nil {
		return "", err
	}

	var data []byte

	if list == "" {
		files = slices.DeleteFunc(files, func(f string) bool { return strings.HasPrefix(f, folder+"/") })
		if len(files) == 0 {
			return "", nil
		}

		if list, err = listIn(root, path.Join(folder, ListFolder)); err != nil {
			return "", err
		}

		if list == "" {
			list = path.Join(folder, ListFolder, listName)
			data = []byte("# What Flux applies from the folders in infrastructure/\napiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n\nresources: []\n")
		}
	}

	file := filepath.Join(root, filepath.FromSlash(list))

	if data == nil {
		if data, err = os.ReadFile(file); err != nil {
			return "", err
		}
	}

	add := make([]string, len(files))
	for i, f := range files {
		rel, err := filepath.Rel(filepath.FromSlash(path.Dir(list)), filepath.FromSlash(f))
		if err != nil {
			return "", err
		}

		add[i] = filepath.ToSlash(rel)
	}

	out, err := withResources(data, add)
	if err != nil {
		return "", fmt.Errorf("%s: %w", list, err)
	}

	if bytes.Equal(out, data) {
		return "", nil
	}

	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return "", err
	}

	return list, os.WriteFile(file, out, 0o644)
}

// FluxLists are the lists that Write makes of what Flux applies, by the folder that it syncs.
func FluxLists(folder string) []string {
	return []string{path.Join(folder, listName), path.Join(folder, ListFolder, listName)}
}

// ListsOnly says if a list has nothing but these files, and nothing else in it that's yours.
func ListsOnly(root, list string, files []string) bool {
	_, left, _ := withoutResources(root, list, files)

	return !left
}

// DropResources takes files off a list.
func DropResources(root, list string, files []string) error {
	out, _, err := withoutResources(root, list, files)
	if err != nil || out == nil {
		return err
	}

	return os.WriteFile(filepath.Join(root, filepath.FromSlash(list)), out, 0o644)
}

// withoutResources is a list without files, or nil if it has none of them, and says if there's anything
// left in it. Files are relative to root.
func withoutResources(root, list string, files []string) (out []byte, left bool, err error) {
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(list)))
	if err != nil {
		return nil, true, err
	}

	docs, err := yamldoc.Nodes(data)
	if err != nil {
		return nil, true, fmt.Errorf("%s: %w", list, err)
	}

	if len(docs) != 1 || docs[0].Content[0].Kind != yaml.MappingNode {
		return nil, true, nil
	}

	top := docs[0].Content[0]
	resources := yamldoc.Child(top, "resources", yaml.SequenceNode)
	before := len(resources.Content)

	resources.Content = slices.DeleteFunc(resources.Content, func(n *yaml.Node) bool {
		return slices.Contains(files, path.Join(path.Dir(list), n.Value))
	})

	left = len(resources.Content) > 0

	for i := 0; i < len(top.Content); i += 2 {
		left = left || !slices.Contains([]string{"apiVersion", "kind", "resources"}, top.Content[i].Value)
	}

	if len(resources.Content) == before {
		return nil, left, nil
	}

	out, err = yamldoc.Again(data, docs[0])

	return out, left, err
}

func isManifest(file string) bool { return slices.Contains([]string{".yaml", ".yml"}, path.Ext(file)) }

// isList says if kustomize reads a file with that name as its list.
func isList(name string) bool {
	return slices.Contains([]string{listName, "kustomization.yml", "Kustomization"}, name)
}

// listIn is the kustomization.yaml in a folder, if it has one.
func listIn(root, folder string) (string, error) {
	entries, err := os.ReadDir(filepath.Join(root, filepath.FromSlash(folder)))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}

	for _, e := range entries {
		if isList(e.Name()) {
			return path.Join(folder, e.Name()), nil
		}
	}

	return "", nil
}

// manifests hands each YAML file in a folder to do, by its path from root.
func manifests(root, folder string, do func(file string) error) error {
	err := filepath.WalkDir(filepath.Join(root, filepath.FromSlash(folder)), func(file string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !isManifest(file) {
			return err
		}

		rel, err := filepath.Rel(root, file)
		if err != nil {
			return err
		}

		return do(filepath.ToSlash(rel))
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	return err
}

// onlyManifests says if a folder has manifests, and no list of them.
func onlyManifests(root, folder string) (bool, error) {
	if list, err := listIn(root, folder); list != "" || err != nil {
		return false, err
	}

	some := false
	err := manifests(root, folder, func(string) error {
		some = true

		return fs.SkipAll
	})

	return some, err
}

// FluxFile is the file with a kind of manifest among those that Flux applies, relative to root. It's
// empty if there's none.
func FluxFile(root, folder, kind string) (string, error) {
	found := ""
	if folder == "" {
		return found, nil
	}

	for _, in := range []string{folder, InfrastructurePath(folder, "")} {
		if err := manifests(root, in, func(file string) error {
			data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(file)))
			if err != nil || !bytes.Contains(data, []byte(kind)) {
				return err
			}

			// One that isn't YAML has none.
			docs, _ := yamldoc.Nodes(data)

			for _, doc := range docs {
				var m struct{ Kind string }
				if doc.Decode(&m) == nil && m.Kind == kind {
					found = file

					return fs.SkipAll
				}
			}

			return nil
		}); err != nil || found != "" {
			return found, err
		}
	}

	return found, nil
}

// RemoveUnchanged removes files of a part's folder in infrastructure/ that are still as the part writes
// them, so that they can be written in another way.
func RemoveUnchanged(root string, v Values, p Part, files ...string) error {
	v = v.withPaths(root)
	dest := InfrastructurePath(v.FluxPath, p.Name)

	return walk(p.Files, "infrastructure", v, p.Data, func(rel string, data []byte) error {
		if !slices.Contains(files, path.Join(dest, rel)) {
			return nil
		}

		file := filepath.Join(root, filepath.FromSlash(path.Join(dest, rel)))

		have, err := os.ReadFile(file)
		if errors.Is(err, fs.ErrNotExist) || err == nil && !bytes.Equal(have, data) {
			return nil
		}

		if err != nil {
			return err
		}

		return os.Remove(file)
	})
}

// fluxApplies has the file of each Flux Kustomization, by its name.
type fluxApplies map[string]string

// fluxKustomizations finds those that a repository has already, wherever they are. Flux can't have two
// with the same name.
func fluxKustomizations(root string, v Values) (fluxApplies, error) {
	found := fluxApplies{}
	if v.FluxPath == "" {
		return found, nil
	}

	for _, folder := range []string{v.FluxPath, InfrastructurePath(v.FluxPath, "")} {
		if err := manifests(root, folder, func(file string) error {
			data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(file)))
			if err != nil {
				return err
			}

			for _, name := range kustomizationNames(data) {
				found[name] = file
			}

			return nil
		}); err != nil {
			return nil, err
		}
	}

	return found, nil
}

// kustomizationNames are the names of the Flux Kustomizations in a file. One that isn't YAML has none.
func kustomizationNames(data []byte) []string {
	if !bytes.Contains(data, []byte("kustomize.toolkit.fluxcd.io/")) {
		return nil
	}

	docs, err := yamldoc.Nodes(data)
	if err != nil {
		return nil
	}

	var names []string

	for _, doc := range docs {
		var k struct {
			APIVersion string `yaml:"apiVersion"`
			Kind       string
			Metadata   struct{ Name string }
		}

		if doc.Decode(&k) == nil && k.Kind == "Kustomization" && strings.HasPrefix(k.APIVersion, "kustomize.toolkit.fluxcd.io/") {
			names = append(names, k.Metadata.Name)
		}
	}

	return names
}

// skip adds what not to write of a part's folder in infrastructure/, if another file tells Flux to apply
// it. That's how it was before there was a flux-ks.yaml in each. A new list would also leave out what
// you've added to the folder since.
func (a fluxApplies) skip(root, dest string, p Part, v Values, skip map[string]bool) error {
	return walk(p.Files, "infrastructure", v, p.Data, func(rel string, data []byte) error {
		file := path.Join(dest, rel)
		if path.Base(file) != FluxKustomization {
			return nil
		}

		for _, name := range kustomizationNames(data) {
			if at, ok := a[name]; !ok || at == file {
				continue
			}

			skip[file] = true

			some, err := onlyManifests(root, path.Dir(file))
			if err != nil {
				return err
			}

			if some {
				skip[path.Join(path.Dir(file), listName)] = true
			}
		}

		return nil
	})
}

// withResources is a kustomization.yaml that lists add too. What's listed already, also by a folder
// that it's in, isn't added again.
func withResources(data []byte, add []string) ([]byte, error) {
	docs, err := yamldoc.Nodes(data)
	if err != nil {
		return nil, err
	}

	if len(docs) != 1 || docs[0].Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("this isn't a Kustomization")
	}

	list, changed := yamldoc.Child(docs[0].Content[0], "resources", yaml.SequenceNode), false

	for _, f := range add {
		if slices.ContainsFunc(list.Content, func(n *yaml.Node) bool {
			have := path.Clean(n.Value)

			return have == f || strings.HasPrefix(f, have+"/")
		}) {
			continue
		}

		list.Content, changed = append(list.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: f}), true
	}

	if !changed {
		return data, nil
	}

	out, err := yamldoc.Again(data, docs[0])

	return spaceGroups(out, add), err
}

// spaceGroups puts an empty line before each of added in a list that isn't for the same module as the
// one before it.
func spaceGroups(list []byte, added []string) []byte {
	var out strings.Builder

	before := ""

	for line := range strings.Lines(string(list)) {
		item, isItem := strings.CutPrefix(strings.TrimSpace(line), "- ")
		if isItem && before != "" && path.Base(item) == FluxKustomization && slices.Contains(added, item) && moduleOf(item) != moduleOf(before) {
			out.WriteString("\n")
		}

		before = ""
		if isItem {
			before = item
		}

		out.WriteString(line)
	}

	return []byte(out.String())
}

// moduleOf is the folder in infrastructure/ that a file is in, or the file itself elsewhere.
func moduleOf(file string) string {
	if _, rest, ok := strings.Cut(file, "infrastructure/"); ok {
		module, _, _ := strings.Cut(rest, "/")

		return module
	}

	return file
}
