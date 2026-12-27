// Package tuppr is the module for tuppr (github.com/home-operations/tuppr), which upgrades Kubernetes
// from inside the cluster. If the cluster also builds its own installers, tuppr upgrades Talos too.
// Otherwise thyra sync does that.
package tuppr

import (
	"embed"
	"io/fs"
	"strings"

	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/modules"
	"github.com/vehagn/thyra/thyra/scaffold"
)

//go:embed files
var files embed.FS

// ChartVersion is the Helm chart that Flux installs.
// renovate: datasource=docker depName=ghcr.io/home-operations/charts/tuppr
const ChartVersion = "0.5.16"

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
	// Talos says that it upgrades Talos too.
	Talos bool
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
			if upgradesTalos(c) {
				what = "Kubernetes and Talos"
			}

			return "Let tuppr upgrade " + what + "? (It gets full access to the Talos API. Flux installs it)", true
		},
		Setup: func(ui modules.UI, c *modules.Cluster) error {
			if c.FluxPath == "" {
				ui.Info("Without Flux, you need to install tuppr yourself (see tuppr.home-operations.com/quickstart)")
			}

			if d.Talosctl = ""; distro.MustGet(c.Distribution).Name != distro.Talos {
				d.Talosctl = talosctl
			}

			if d.Talos = upgradesTalos(c); c.ClusterBuilds && !d.Talos {
				ui.Warn("tuppr %s can't upgrade Talos from a registry with a port in its address (%s), so you still do that with thyra sync", ChartVersion, c.Installer)
			}

			return nil
		},
		Summary: func(c *modules.Cluster) string {
			if upgradesTalos(c) {
				return "upgrades Kubernetes and Talos"
			}

			return "upgrades Kubernetes"
		},
		Files: content, Data: d,
	}
}

// TalosFile is the TalosUpgrade, if tuppr upgrades Talos, by the folder that Flux syncs.
func TalosFile(fluxPath string) string {
	return scaffold.InfrastructurePath(fluxPath, "tuppr") + "/talos/talos-upgrade.yaml"
}

// upgradesTalos says if tuppr can upgrade Talos by itself: the cluster has to build the installer.
// tuppr 0.5.16 also takes a port in the registry's address for the start of the tag. It waits for an
// image that doesn't exist then, so leave it to thyra sync.
func upgradesTalos(c *modules.Cluster) bool {
	host, _, _ := strings.Cut(c.Installer, "/")

	return c.ClusterBuilds && !strings.Contains(host, ":")
}
