// Package yamldoc reads, edits, and writes YAML documents. An edit leaves the rest of a file as
// it was, comments and empty lines included.
package yamldoc

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"
)

// Marshal is docs as YAML documents, two-space indented as Kubernetes manifests are.
func Marshal[T any](docs ...T) ([]byte, error) {
	var buf bytes.Buffer

	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)

	for _, d := range docs {
		if err := enc.Encode(d); err != nil {
			return nil, err
		}
	}

	if err := enc.Close(); err != nil {
		return nil, err
	}

	return buf.Bytes(), nil
}

// Nodes are the documents in data.
func Nodes(data []byte) ([]*yaml.Node, error) {
	var docs []*yaml.Node

	for dec := yaml.NewDecoder(bytes.NewReader(data)); ; {
		var n yaml.Node

		err := dec.Decode(&n)
		if errors.Is(err, io.EOF) {
			return docs, nil
		}

		if err != nil {
			return nil, fmt.Errorf("document %d: %w", len(docs)+1, err)
		}

		docs = append(docs, &n)
	}
}

// Again is a document that was read from before, with the empty lines that it had there. The encoder
// drops those.
func Again(before []byte, doc *yaml.Node) ([]byte, error) {
	after, err := Marshal(doc)
	if err != nil {
		return nil, err
	}

	was, is := spacedLines(before), spacedLines(after)

	// How many lines the rest of both have in common, which finds those that are still there.
	common := make([][]int, len(was)+1)
	for i := range common {
		common[i] = make([]int, len(is)+1)
	}

	for i := len(was) - 1; i >= 0; i-- {
		for j := len(is) - 1; j >= 0; j-- {
			if was[i].key() == is[j].key() {
				common[i][j] = common[i+1][j+1] + 1
			} else {
				common[i][j] = max(common[i+1][j], common[i][j+1])
			}
		}
	}

	for i, j := 0, 0; i < len(was) && j < len(is); {
		switch {
		case was[i].key() == is[j].key():
			is[j].empty = max(is[j].empty, was[i].empty)
			i, j = i+1, j+1
		case common[i+1][j] >= common[i][j+1]:
			i++
		default:
			j++
		}
	}

	var out bytes.Buffer

	for _, l := range is {
		out.WriteString(strings.Repeat("\n", l.empty))
		out.WriteString(l.text + "\n")
	}

	return out.Bytes(), nil
}

// spacedLine is a line, and how many empty ones are before it.
type spacedLine struct {
	text  string
	empty int
}

// key is what the line says. The encoder may indent it in another way, and an empty list may have got
// something in it.
func (l spacedLine) key() string {
	key := strings.TrimSpace(l.text)

	return strings.TrimSuffix(strings.TrimSuffix(key, " []"), " {}")
}

func spacedLines(data []byte) []spacedLine {
	var (
		out   []spacedLine
		empty int
	)

	for line := range strings.Lines(string(data)) {
		if strings.TrimSpace(line) == "" {
			empty++

			continue
		}

		out, empty = append(out, spacedLine{strings.TrimRight(line, "\r\n"), empty}), 0
	}

	return out
}

// Edit changes the spec in a file with one document.
func Edit(file string, edit func(spec *yaml.Node)) error {
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}

	docs, err := Nodes(data)
	if err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}

	if len(docs) != 1 {
		return fmt.Errorf("%s has to hold a single document", file)
	}

	spec := Get(docs[0].Content[0], "spec")
	if spec == nil || spec.Kind != yaml.MappingNode {
		return fmt.Errorf("%s has no spec", file)
	}

	edit(spec)

	out, err := Again(data, docs[0])
	if err != nil {
		return err
	}

	return os.WriteFile(file, out, 0o644)
}

// EditList adds and removes scalars in the list at path in the spec of a file, making the path
// when it isn't there, and dropping what ends up empty.
func EditList(file string, path, add, remove []string) error {
	return Edit(file, func(spec *yaml.Node) {
		spec.Style = 0 // it may be {}
		at := []*yaml.Node{spec}

		for i, key := range path {
			kind := yaml.MappingNode
			if i == len(path)-1 {
				kind = yaml.SequenceNode
			}

			at = append(at, Child(at[i], key, kind))
		}

		list := at[len(path)]

		for _, e := range add {
			if !slices.ContainsFunc(list.Content, func(n *yaml.Node) bool { return n.Value == e }) {
				list.Content = append(list.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: e})
			}
		}

		list.Content = slices.DeleteFunc(list.Content, func(n *yaml.Node) bool { return slices.Contains(remove, n.Value) })

		for i := len(path); i > 0 && len(at[i].Content) == 0; i-- {
			Delete(at[i-1], path[i-1])
		}
	})
}

// Get is what m has at key, or nil.
func Get(m *yaml.Node, key string) *yaml.Node {
	if i := index(m, key); i >= 0 {
		return m.Content[i+1]
	}

	return nil
}

// Child is what m has at key, or a new node of that kind if there's nothing. It's in block
// style, since a {} or [] in the file gets more in it.
func Child(m *yaml.Node, key string, kind yaml.Kind) *yaml.Node {
	v := Get(m, key)
	if v == nil {
		v = &yaml.Node{Kind: kind}
		m.Content = append(m.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: key}, v)
	}

	if v.Tag == "!!null" {
		v.Kind, v.Tag, v.Value = kind, "", ""
	}

	v.Style = 0

	return v
}

// Set gives m a string at key.
func Set(m *yaml.Node, key, value string) {
	v := Child(m, key, yaml.ScalarNode)
	v.Kind, v.Tag, v.Value = yaml.ScalarNode, "!!str", value
}

// Delete takes key out of m.
func Delete(m *yaml.Node, key string) {
	if i := index(m, key); i >= 0 {
		m.Content = slices.Delete(m.Content, i, i+2)
	}
}

// index is where key is in m, or -1.
func index(m *yaml.Node, key string) int {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return i
		}
	}

	return -1
}
