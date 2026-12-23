// Package cilium is the module for Cilium, which takes the place of Flannel and kube-proxy.
package cilium

import (
	"embed"
	"io/fs"
	"strings"

	"github.com/vehagn/thyra/thyra/modules"
)

//go:embed files
var files embed.FS

// Version is what the install Job installs.
// renovate: datasource=github-releases depName=cilium/cilium
const Version = "v1.20.6"

// CLIVersion is what it installs that with.
// renovate: datasource=github-releases depName=cilium/cilium-cli
const CLIVersion = "v0.20.3"

// New is the module.
func New() *modules.Module {
	content, _ := fs.Sub(files, "files")

	return &modules.Module{
		Name: "cilium", Title: "Cilium", About: "Cilium " + Version + ", which also replaces kube-proxy",
		Stage: modules.Network, Choice: "cni",
		Usage: "which bootstrap/10-cilium.yaml installs once, and also replaces kube-proxy",
		Files: content, Data: struct{ Version, CLIVersion string }{Version, CLIVersion},
		Networks: networks,
	}
}

func networks(n modules.Networks) modules.NetworkChange {
	var s string

	if n.VMs {
		s = `bpf:
  vlanBypass: [0] # lets the VMs' VLANs through
cni:
  exclusive: false # leaves Multus's configuration alone
socketLB:
  hostNamespaceOnly: true # lets KubeVirt's VMs reach Services
`
	}

	if len(n.Bridges) > 0 {
		s += "devices: " + strings.Join(n.Bridges, ",") + " # Cilium skips bridges otherwise\nforceDeviceDetection: true # still finds the other ports\n"
	}

	if s == "" {
		return modules.NetworkChange{}
	}

	return modules.NetworkChange{
		Values:  s,
		Upgrade: "cilium upgrade --version <the one it runs> --values <file>",
		Restart: "kubectl -n kube-system rollout restart daemonset/cilium",
	}
}
