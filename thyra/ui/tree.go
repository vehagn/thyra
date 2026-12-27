package ui

import (
	"fmt"
	"path"
	"slices"
	"strings"
)

// FileTree prints files, as paths relative to the repository, as a tree.
func FileTree(files []string) {
	if len(files) == 0 {
		return
	}

	files = slices.Clone(files)
	slices.Sort(files)

	noun := "files"
	if len(files) == 1 {
		noun = "file"
	}

	var b strings.Builder

	fmt.Fprintf(&b, "   %s Wrote %d %s\n", Stderr.Style(Green, "✓"), len(files), noun)
	writeTree(&b, buildTree(files), "     ")
	Stderr.Print(b.String())
}

type treeNode struct {
	name     string
	children []*treeNode
}

func buildTree(files []string) *treeNode {
	root := &treeNode{}

	for _, f := range files {
		n := root

		for _, part := range strings.Split(path.Clean(f), "/") {
			i := slices.IndexFunc(n.children, func(c *treeNode) bool { return c.name == part })
			if i < 0 {
				n.children = append(n.children, &treeNode{name: part})
				i = len(n.children) - 1
			}

			n = n.children[i]
		}
	}

	return root
}

func writeTree(b *strings.Builder, n *treeNode, indent string) {
	// One folder at the top (machineconfig/) is shown as the root.
	top := n.children
	if len(top) == 1 && len(top[0].children) > 0 {
		b.WriteString(indent + Stderr.Style(folder, top[0].name+"/") + "\n")
		top = top[0].children
	}

	var walk func(nodes []*treeNode, prefix string)

	walk = func(nodes []*treeNode, prefix string) {
		for i, c := range nodes {
			branch, next := "├── ", "│   "
			if i == len(nodes)-1 {
				branch, next = "└── ", "    "
			}

			name := c.name
			if len(c.children) > 0 {
				name = Stderr.Style(folder, name+"/")
			}

			b.WriteString(indent + Stderr.Style(Dim, prefix+branch) + name + "\n")
			walk(c.children, prefix+next)
		}
	}

	walk(top, "")
}
