// Package testdocs writes Thyra's documents (thyroros.dev/v1alpha1) for tests.
package testdocs

import (
	"bytes"
	"fmt"
	"io/fs"
	"strings"
	"testing"

	"github.com/vehagn/thyra/thyra/internal/templates"
	"github.com/vehagn/thyra/thyra/scaffold/files"
)

// Paths of the documents in a test repository whose folder is machineconfig/.
const (
	ClusterPath  = "cluster.yaml"
	MachinesPath = "machineconfig/machines/machines.yaml"
	RolloutPath  = "machineconfig/rollout.yaml"
)

// Cluster is a cluster.yaml for the cluster "test" at endpoint, running Talos version.
// talos is more YAML for spec.os, e.g. "installer: registry.example.com/installer".
func Cluster(endpoint, version string, talos ...string) string {
	var b strings.Builder

	fmt.Fprintf(&b, "apiVersion: thyroros.dev/v1alpha1\nkind: Cluster\nmetadata:\n  name: test\nspec:\n  endpoint: %s\n  os:\n    version: %s\n", endpoint, version)

	for _, t := range talos {
		for line := range strings.Lines(strings.TrimRight(t, "\n") + "\n") {
			b.WriteString("    " + line)
		}
	}

	return b.String()
}

// M is one machine.
type M struct {
	Name, Role, UUID, Address, Arch, TokenSHA256 string
	// Classes are its spec.classes.
	Classes []string
	// Extensions are its spec.extensions.
	Extensions []string
	// Patches is YAML for spec.patches: a list of Talos documents.
	Patches string
}

// Machines is a file of Machine documents.
func Machines(ms ...M) string {
	docs := make([]string, 0, len(ms))

	for _, m := range ms {
		doc := fmt.Sprintf("apiVersion: thyroros.dev/v1alpha1\nkind: Machine\nmetadata:\n  name: %s\nspec:\n  role: %s\n  uuid: %s\n", m.Name, m.Role, m.UUID)
		if m.Address != "" {
			doc += "  address: " + m.Address + "\n"
		}

		if m.Arch != "" {
			doc += "  arch: " + m.Arch + "\n"
		}

		if m.TokenSHA256 != "" {
			doc += "  tokenSha256: " + m.TokenSHA256 + "\n"
		}

		if len(m.Classes) > 0 {
			doc += "  classes: [" + strings.Join(m.Classes, ", ") + "]\n"
		}

		if len(m.Extensions) > 0 {
			doc += "  extensions: [" + strings.Join(m.Extensions, ", ") + "]\n"
		}

		if m.Patches != "" {
			doc += "  patches:\n"
			for line := range strings.Lines(strings.TrimRight(m.Patches, "\n") + "\n") {
				doc += "    " + line
			}
		}

		docs = append(docs, doc)
	}

	if len(docs) == 0 {
		return ""
	}

	return strings.Join(docs, "---\n")
}

// Rollout is a rollout.yaml whose spec is the given YAML.
func Rollout(spec string) string {
	var b strings.Builder

	b.WriteString("apiVersion: thyroros.dev/v1alpha1\nkind: RolloutPolicy\nmetadata:\n  name: rollout\nspec:\n")

	for line := range strings.Lines(strings.TrimRight(spec, "\n") + "\n") {
		b.WriteString("  " + line)
	}

	return b.String()
}

// Two machines most tests use.
var (
	Node1 = M{Name: "node-1", Role: "controlplane", UUID: "03000200-0400-0500-0006-000700080001", Address: "192.0.2.11"}
	Node2 = M{Name: "node-2", Role: "worker", UUID: "03000200-0400-0500-0006-000700080002", Address: "192.0.2.12"}
)

// Common are the documents that a new cluster has in common/, by their paths in the repository.
func Common(t *testing.T) map[string]string {
	t.Helper()

	documents, err := fs.Glob(files.FS, "machineconfig/common/*.yaml*")
	if err != nil || len(documents) == 0 {
		t.Fatalf("no documents in common/: %v", err)
	}

	out := map[string]string{}

	for _, file := range documents {
		text, err := templates.Fill(files.FS, file, map[string]any{
			"NTPServers": []string{"time.cloudflare.com"}, "InstallDisk": `disk.transport == "nvme"`, "EncryptDisks": false,
		})
		if err != nil {
			t.Fatal(err)
		}

		if len(bytes.TrimSpace(text)) > 0 {
			out[strings.TrimSuffix(file, templates.Suffix)] = string(text)
		}
	}

	return out
}
