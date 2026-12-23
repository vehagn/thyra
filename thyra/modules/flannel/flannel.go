// Package flannel is the module for Flannel, which Talos installs by itself, with kube-proxy.
package flannel

import "github.com/vehagn/thyra/thyra/modules"

// New is the module.
func New() *modules.Module {
	return &modules.Module{
		Name: "flannel", Title: "Flannel with kube-proxy (the Talos default)", About: "Flannel with kube-proxy, as Talos does by default",
		Stage: modules.Network, Choice: "cni",
		Usage: "with kube-proxy, as Talos does by default",
		Networks: func(n modules.Networks) modules.NetworkChange {
			if !n.VMsOnMain {
				return modules.NetworkChange{}
			}

			// It goes by the port that has the address when it starts.
			return modules.NetworkChange{
				Restart: "kubectl -n kube-system rollout restart daemonset/kube-flannel",
				Until:   "pods can't reach pods on other machines",
			}
		},
	}
}
