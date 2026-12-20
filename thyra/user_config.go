package main

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/workspace"
)

// userConfigDir is thyra's folder for a person's own settings: $XDG_CONFIG_HOME/thyra,
// else ~/.config/thyra, on macOS too. It holds allowed_signers, allowed_pgp_keys.asc and
// registry-auth.yaml (logins shared by every cluster).
func userConfigDir() string {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}

		dir = filepath.Join(home, ".config")
	}

	return filepath.Join(dir, "thyra")
}

// userRegistryAuth is the registry logins every cluster's machines get, beside their own.
func userRegistryAuth() string { return filepath.Join(userConfigDir(), workspace.RegistryAuth) }

// workspaceClusterName is the name of the cluster in a workspace's cluster.yaml, else its
// folder's name.
func workspaceClusterName(w *workspace.Workspace) string {
	clusters, err := v1alpha1.DecodeFile(filepath.Join(w.ClusterDir(), "cluster.yaml"), v1alpha1.KindCluster,
		func() *v1alpha1.Cluster { return &v1alpha1.Cluster{} })
	if err == nil && len(clusters) == 1 {
		return clusters[0].Metadata.Name
	}

	return strings.ToLower(filepath.Base(w.Root))
}
