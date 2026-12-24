// Package tuppr is the module for tuppr (github.com/home-operations/tuppr), which upgrades Kubernetes
// from inside the cluster. It can upgrade Talos too, but thyra sync does that.
package tuppr

import (
	"embed"
	"io/fs"

	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/modules"
)

//go:embed files
var files embed.FS

// ChartVersion is the Helm chart that Flux installs.
// renovate: datasource=docker depName=ghcr.io/home-operations/charts/tuppr
const ChartVersion = "0.5.16"

// data is what the templates get.
type data struct {
	ChartVersion string
	// Talosctl is the version of talosctl that tuppr runs, if that can't be the one of the machines.
	Talosctl string
}

// New is the module. talosctl is a version that fits a distribution without a talosctl image.
func New(talosctl string) *modules.Module {
	content, _ := fs.Sub(files, "files")
	d := &data{ChartVersion: ChartVersion}

	return &modules.Module{
		Name: "tuppr", Title: "tuppr", Stage: modules.Addons,
		Flag:  "tuppr",
		Usage: "let tuppr (github.com/home-operations/tuppr) upgrade Kubernetes. It gets access to the Talos API, and Flux installs it if you use --flux-operator",
		// Without Flux, nothing installs it, and it would have that access for nothing.
		Question: func(c *modules.Cluster) (string, bool) {
			if c.FluxPath == "" {
				return "Let tuppr upgrade Kubernetes? (It gets full access to the Talos API. Without Flux, you need to install it yourself)", false
			}

			return "Let tuppr upgrade Kubernetes? (It gets full access to the Talos API. Flux installs it)", true
		},
		Setup: func(ui modules.UI, c *modules.Cluster) error {
			if c.FluxPath == "" {
				ui.Info("Without Flux, you need to install tuppr yourself (see tuppr.home-operations.com/quickstart)")
			}

			if d.Talosctl = ""; distro.MustGet(c.Distribution).Name != distro.Talos {
				d.Talosctl = talosctl
			}

			return nil
		},
		Summary: func(*modules.Cluster) string { return "upgrades Kubernetes" },
		Files:   content, Data: d,
	}
}
