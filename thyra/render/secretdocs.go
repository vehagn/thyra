package render

import (
	"fmt"
	"slices"

	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/internal/yamldoc"
)

// SecretKinds are the Talos documents that may come with the secrets bundle, outside git:
// a registry's login and its client certificate. Every machine gets them.
var SecretKinds = []string{"RegistryAuthConfig", "RegistryTLSConfig"}

// ParseSecretDocuments reads YAML documents of SecretKinds, as in .thyra/registry-auth.yaml.
// An empty input has none.
func ParseSecretDocuments(name string, data []byte) ([]Document, error) {
	nodes, err := yamldoc.Nodes(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}

	docs := make([]Document, len(nodes))

	for i, node := range nodes {
		var head struct {
			APIVersion string `yaml:"apiVersion"`
			Kind       string `yaml:"kind"`
		}

		if err := node.Decode(&head); err != nil {
			return nil, fmt.Errorf("%s: document %d: %w", name, i+1, err)
		}

		if head.APIVersion != "v1alpha1" || !slices.Contains(SecretKinds, head.Kind) {
			return nil, fmt.Errorf("%s: document %d is %s %s: only %v go with the secrets", name, i+1, head.APIVersion, head.Kind, SecretKinds)
		}

		out, err := yaml.Marshal(node)
		if err != nil {
			return nil, err
		}

		docs[i] = Document{Name: fmt.Sprintf("%s: %s", name, head.Kind), Data: out}
	}

	return docs, nil
}
