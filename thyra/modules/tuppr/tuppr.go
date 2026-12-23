// Package tuppr is the module for tuppr (github.com/home-operations/tuppr), which upgrades Talos
// and Kubernetes from inside the cluster.
package tuppr

import (
	"embed"
	"io/fs"

	"github.com/vehagn/thyra/thyra/modules"
)

//go:embed files
var files embed.FS

// ChartVersion is the Helm chart that Flux installs.
// renovate: datasource=docker depName=ghcr.io/home-operations/charts/tuppr
const ChartVersion = "0.5.16"

// New is the module.
func New() *modules.Module {
	content, _ := fs.Sub(files, "files")

	return &modules.Module{
		Name: "tuppr", Title: "tuppr", Stage: modules.Addons,
		Flag:  "tuppr",
		Usage: "let tuppr (github.com/home-operations/tuppr) upgrade Talos and Kubernetes. It gets access to the Talos API, and Flux installs it if you use --flux-operator",
		// Without Flux, nothing installs it, and it would have that access for nothing.
		Question: func(c *modules.Cluster) (string, bool) {
			if c.FluxPath == "" {
				return "Let tuppr upgrade Talos and Kubernetes? (It gets full access to the Talos API. Without Flux, you need to install it yourself)", false
			}

			return "Let tuppr upgrade Talos and Kubernetes? (It gets full access to the Talos API. Flux installs it)", true
		},
		Setup: func(ui modules.UI, c *modules.Cluster) error {
			if c.FluxPath == "" {
				ui.Info("Without Flux, you need to install tuppr yourself (see tuppr.home-operations.com/quickstart)")
			}

			return nil
		},
		Files: content, Data: struct{ ChartVersion string }{ChartVersion},
	}
}
