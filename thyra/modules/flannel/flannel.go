// Package flannel is the module for Flannel, which Talos installs by itself, with kube-proxy.
package flannel

import (
	"fmt"

	"github.com/vehagn/thyra/thyra/modules"
)

// New is the module.
func New() *modules.Module {
	return &modules.Module{
		Name: "flannel", Title: "Flannel with kube-proxy (the Talos default)", About: "Flannel with kube-proxy, as Talos does by default",
		Stage: modules.Network, Choice: "cni",
		Usage: "with kube-proxy, as Talos does by default",
		Networks: func(n modules.Networks) modules.NetworkChange {
			var c modules.NetworkChange

			if n.IPv6 {
				c.ControlPlane = fmt.Sprintf("# With IPv6, Flannel only starts if both kinds of traffic leave by the same port, and there might\n"+
					"# not be an IPv6 gateway. It now uses the port that leads to this address instead.\n"+
					"apiVersion: v1alpha1\nkind: KubeFlannelCNIConfig\nextraArgs:\n  - --iface-can-reach=%s\n", n.Beside)
			}

			if n.VMsOnMain { // it goes by the port that has the address when it starts
				c.Restart = "kubectl -n kube-system rollout restart daemonset/kube-flannel"
				c.Until = "pods can't reach pods on other machines"
			}

			return c
		},
	}
}
