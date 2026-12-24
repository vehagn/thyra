package yamldoc

import (
	"os"
	"path/filepath"
	"testing"

	"go.yaml.in/yaml/v4"
)

// An edit makes what isn't there yet, whichever way the file leaves it out, and keeps the rest.
func TestEdit(t *testing.T) {
	const want = `# the cluster
spec:
  name: home # sweet home
  # nothing yet
  schematic:
    extensions:
      - i915
`

	for name, schematic := range map[string]string{
		"null":  "",
		"empty": " {}",
		"flow":  " {extensions: []}",
	} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "cluster.yaml")
			if err := os.WriteFile(file, []byte("# the cluster\nspec:\n  name: old # sweet home\n  gone: 1\n  # nothing yet\n  schematic:"+schematic+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			if err := Edit(file, func(spec *yaml.Node) {
				Set(spec, "name", "home")
				Delete(spec, "gone")

				list := Child(Child(spec, "schematic", yaml.MappingNode), "extensions", yaml.SequenceNode)
				list.Content = append(list.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "i915"})
			}); err != nil {
				t.Fatal(err)
			}

			if got, _ := os.ReadFile(file); string(got) != want {
				t.Errorf("got:\n%s", got)
			}
		})
	}
}

// Only a file with one document that has a spec is edited.
func TestEditRefuses(t *testing.T) {
	for _, text := range []string{"", "a: 1\n", "spec: {}\n---\nspec: {}\n", "spec: 1\n", "just text\n"} {
		file := filepath.Join(t.TempDir(), "x.yaml")
		if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}

		if err := Edit(file, func(*yaml.Node) {}); err == nil {
			t.Errorf("%q is edited", text)
		}
	}
}
