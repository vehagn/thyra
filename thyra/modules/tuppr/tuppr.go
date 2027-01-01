// Package tuppr is the module for tuppr (github.com/home-operations/tuppr), which upgrades Kubernetes
// from inside the cluster. If the cluster also builds its own installers, tuppr upgrades Talos too.
// Otherwise thyra sync does that.
package tuppr

import (
	"embed"
	"io/fs"
	"path"

	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/modules"
	"github.com/vehagn/thyra/thyra/modules/installer"
	"github.com/vehagn/thyra/thyra/scaffold"
)

//go:embed files
var files embed.FS

// ChartVersion is the Helm chart that Flux installs.
// renovate: datasource=docker depName=ghcr.io/home-operations/charts/tuppr
const ChartVersion = "0.5.18"

// Namespace is tuppr's, and RegistrySecret what it looks for the installers with.
const (
	Namespace      = "system-upgrade"
	RegistrySecret = "installer-registry"
)

// data is what the templates get.
type data struct {
	ChartVersion string
	// Talosctl is the version of talosctl that tuppr runs, if that can't be the one of the machines.
	Talosctl string
	// Distribution is its name, which the file with the version of Talos is called after.
	Distribution string
	// Builds says that the cluster builds its installers, so that tuppr upgrades Talos too.
	Builds bool
	// Installer is the Flux Kustomization of those builds.
	Installer string
	// Talos and Kubernetes say if config/ has that upgrade. It doesn't if another folder has it.
	Talos, Kubernetes bool
}

// New is the module. talosctl is a version that fits a distribution without a talosctl image.
func New(talosctl string) *modules.Module {
	content, _ := fs.Sub(files, "files")
	d := &data{ChartVersion: ChartVersion}

	return &modules.Module{
		Name: "tuppr", Title: "tuppr", Stage: modules.Addons,
		Flag:  "tuppr",
		Usage: "let tuppr (github.com/home-operations/tuppr) upgrade Kubernetes, and Talos as well with --build-in-cluster. It gets access to the Talos API, and Flux installs it if you use --flux-operator",
		// Without Flux, nothing installs it, and it would have that access for nothing.
		Question: func(c *modules.Cluster) (string, bool) {
			if c.FluxPath == "" {
				return "Let tuppr upgrade Kubernetes? (It gets full access to the Talos API. Without Flux, you need to install it yourself)", false
			}

			what := "Kubernetes"
			if c.ClusterBuilds {
				what = "Kubernetes and Talos"
			}

			return "Let tuppr upgrade " + what + "? (It gets full access to the Talos API. Flux installs it)", true
		},
		Setup: func(ui modules.UI, c *modules.Cluster) error {
			if c.FluxPath == "" {
				ui.Info("Without Flux, you need to install tuppr yourself (see tuppr.home-operations.com/quickstart)")
			}

			d.Distribution = distro.MustGet(c.Distribution).Name

			if d.Talosctl = ""; d.Distribution != distro.Talos {
				d.Talosctl = talosctl
			}

			d.Builds, d.Installer = c.ClusterBuilds, installer.Name
			if c.Workspace != nil {
				d.Installer = installer.NameIn(c.Workspace.Root, c.FluxPath)
			}

			talos, err := elsewhere(c, "TalosUpgrade")
			if err != nil {
				return err
			}

			kubernetes, err := elsewhere(c, "KubernetesUpgrade")
			if err != nil {
				return err
			}

			d.Talos, d.Kubernetes = c.ClusterBuilds && !talos, !kubernetes

			return nil
		},
		Summary: func(c *modules.Cluster) string {
			if c.ClusterBuilds {
				return "upgrades Kubernetes and Talos"
			}

			return "upgrades Kubernetes"
		},
		Files: content, Data: d,
	}
}

// elsewhere says if a repository has an upgrade that isn't in config/. Each has a folder of its own in
// older repositories, and you may have moved it too. tuppr can't have two of them.
func elsewhere(c *modules.Cluster, kind string) (bool, error) {
	if c.Workspace == nil {
		return false, nil
	}

	file, err := scaffold.FluxFile(c.Workspace.Root, c.FluxPath, kind)

	return file != "" && path.Dir(file) != ConfigFolder(c.FluxPath), err
}

// ConfigFolder has what tuppr upgrades to, by the folder that Flux syncs.
func ConfigFolder(fluxPath string) string {
	return scaffold.InfrastructurePath(fluxPath, "tuppr") + "/config"
}

// TalosFile is the TalosUpgrade, if tuppr upgrades Talos, wherever it is in what Flux applies.
func TalosFile(root, fluxPath string) (string, error) {
	return scaffold.FluxFile(root, fluxPath, "TalosUpgrade")
}

// ChartFile has the version of tuppr that Flux installs, and its settings.
func ChartFile(fluxPath string) string {
	return scaffold.InfrastructurePath(fluxPath, "tuppr") + "/controller/tuppr.yaml"
}
