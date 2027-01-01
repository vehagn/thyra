// Package flannel is the module for Flannel, which Talos installs by itself, with kube-proxy.
package flannel

import (
	"embed"

	"github.com/vehagn/thyra/thyra/internal/templates"
	"github.com/vehagn/thyra/thyra/modules"
)

//go:embed ipv6.yaml.tmpl
var files embed.FS

// New is the module.
func New() *modules.Module {
	return &modules.Module{
		Name: "flannel", Title: "Flannel with kube-proxy (the Talos default)", About: "Flannel with kube-proxy, as Talos does by default",
		Stage: modules.Network, Choice: modules.CNI,
		Usage: "with kube-proxy, as Talos does by default",
		Networks: func(n modules.Networks) modules.NetworkChange {
			var c modules.NetworkChange

			if n.IPv6 {
				c.ControlPlane = templates.Must(templates.Fill(files, "ipv6.yaml.tmpl", n))
			}

			if n.VMsOnMain { // it goes by the port that has the address when it starts
				c.Restart = "kubectl -n kube-system rollout restart daemonset/kube-flannel"
				c.Until = "pods can't reach pods on other machines"
			}

			return c
		},
	}
}
