// Package clusterdir reads and changes the files in the cluster's folder: cluster.yaml, and a file for each machine.
package clusterdir

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/internal/yamldoc"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

var endpointLine = regexp.MustCompile(`(?m)^(\s*endpoint:)\s*.*$`)

// SetEndpoint sets spec.endpoint in cluster.yaml, keeping the comments.
func SetEndpoint(file, endpoint string) error {
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}

	if !endpointLine.Match(data) {
		return fmt.Errorf("%s has no endpoint line for us to fill in. Set spec.endpoint to %s", file, endpoint)
	}

	data = endpointLine.ReplaceAll(data, []byte("${1} "+endpoint))

	return os.WriteFile(file, data, 0o644)
}

// WriteDoc writes a document in the cluster's folder, and says what is in it.
func WriteDoc(w *workspace.Workspace, name string, data []byte, about string) error {
	if err := os.WriteFile(w.ClusterDir(name), data, 0o644); err != nil {
		return err
	}

	ui.Item(w.Path(name), about)

	return nil
}

// ReadMachine reads a file that holds one Machine.
func ReadMachine(file string) (*v1alpha1.Machine, error) {
	docs, err := v1alpha1.DecodeFile(file, v1alpha1.KindMachine, func() *v1alpha1.Machine { return &v1alpha1.Machine{} })
	if err != nil {
		return nil, err
	}

	if len(docs) != 1 {
		return nil, fmt.Errorf("%s should have one Machine, not %d", file, len(docs))
	}

	return docs[0], nil
}

func MachineFile(dir, name string) string {
	return filepath.Join(dir, render.MachinesFolder, name+".yaml")
}

// EditMachine changes the spec in a Machine file, and the list of patches there.
func EditMachine(file string, edit func(spec, patches *yaml.Node)) error {
	return yamldoc.Edit(file, func(spec *yaml.Node) { edit(spec, yamldoc.Child(spec, "patches", yaml.SequenceNode)) })
}

// ClusterName is the name of the cluster in a workspace's cluster.yaml, else its
// folder's name.
func ClusterName(w *workspace.Workspace) string {
	clusters, err := v1alpha1.DecodeFile(w.ClusterDir("cluster.yaml"), v1alpha1.KindCluster,
		func() *v1alpha1.Cluster { return &v1alpha1.Cluster{} })
	if err == nil && len(clusters) == 1 {
		return clusters[0].Metadata.Name
	}

	return strings.ToLower(filepath.Base(w.Root))
}

// EditList adds and removes scalars in the list at path in the spec of a file, making the path
// when it isn't there, and dropping what ends up empty.
func EditList(file string, path, add, remove []string) error {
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
