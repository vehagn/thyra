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

// AddResources adds files to the kustomization.yaml in the folder that Flux syncs, since Flux only
// applies what that lists. It returns the file if it changed it. Without one, Flux applies every
// manifest in the folder, and there's nothing to do. Both folder and files are relative to root.
func AddResources(root, folder string, files ...string) (string, error) {
	if folder == "" || len(files) == 0 {
		return "", nil
	}

	// The names that kustomize takes.
	for _, name := range []string{"kustomization.yaml", "kustomization.yml", "Kustomization"} {
		list := path.Join(folder, name)
		file := filepath.Join(root, filepath.FromSlash(list))

		data, err := os.ReadFile(file)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return "", err
		}

		var add []string

		for _, f := range files {
			if rel, ok := strings.CutPrefix(f, path.Clean(folder)+"/"); ok && slices.Contains([]string{".yaml", ".yml"}, path.Ext(f)) && f != list {
				add = append(add, rel)
			}
		}

		out, err := withResources(data, add)
		if err != nil {
			return "", fmt.Errorf("%s: %w", list, err)
		}

		if bytes.Equal(out, data) {
			return "", nil
		}

		return list, os.WriteFile(file, out, 0o644)
	}

	return "", nil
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

	return yamldoc.Marshal(docs[0])
}
