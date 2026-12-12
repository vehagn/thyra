package render

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"

	"go.yaml.in/yaml/v4"
)

// SecretKinds are the Talos documents that may come with the secrets bundle, outside git:
// a registry's login and its client certificate. Every machine gets them.
var SecretKinds = []string{"RegistryAuthConfig", "RegistryTLSConfig"}

// ParseSecretDocuments reads YAML documents of SecretKinds, as in .thyra/registry-auth.yaml.
// An empty input has none.
func ParseSecretDocuments(name string, data []byte) ([]Document, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))

	var docs []Document

	for i := 1; ; i++ {
		var node yaml.Node

		err := dec.Decode(&node)
		if errors.Is(err, io.EOF) {
			return docs, nil
		}

		if err != nil {
			return nil, fmt.Errorf("%s: document %d: %w", name, i, err)
		}

		var head struct {
			APIVersion string `yaml:"apiVersion"`
			Kind       string `yaml:"kind"`
		}

		if err := node.Decode(&head); err != nil {
			return nil, fmt.Errorf("%s: document %d: %w", name, i, err)
		}

		if head.APIVersion != "v1alpha1" || !slices.Contains(SecretKinds, head.Kind) {
			return nil, fmt.Errorf("%s: document %d is %s %s: only %v go with the secrets", name, i, head.APIVersion, head.Kind, SecretKinds)
		}

		out, err := yaml.Marshal(&node)
		if err != nil {
			return nil, err
		}

		docs = append(docs, Document{Name: fmt.Sprintf("%s: %s", name, head.Kind), Data: out})
	}
}

// ReadSecretDocuments reads ParseSecretDocuments from a file; no file (path empty or
// missing) has none.
func ReadSecretDocuments(path string) ([]Document, error) {
	if path == "" {
		return nil, nil
	}

	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	defer clear(data)

	return ParseSecretDocuments(path, data)
}
