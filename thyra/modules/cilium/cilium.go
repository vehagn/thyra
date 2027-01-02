// Package cilium is the module for Cilium, which takes the place of Flannel and kube-proxy.
package cilium

import (
	"embed"
	"io/fs"
	"strings"

	flag "github.com/spf13/pflag"

	"github.com/vehagn/thyra/thyra/internal/templates"
	"github.com/vehagn/thyra/thyra/modules"
)

//go:embed files
var files embed.FS

//go:embed networks.yaml.tmpl
var networkValues embed.FS

// Version is what the install Job installs, and what Flux takes over with.
// renovate: datasource=github-releases depName=cilium/cilium
const Version = "v1.20.6"

// CLIVersion is what it installs that with.
// renovate: datasource=github-releases depName=cilium/cilium-cli
const CLIVersion = "v0.20.3"

type data struct {
	Version, CLIVersion string
	// ChartVersion is the same version, as the chart has it.
	ChartVersion  string
	PodEncryption bool
}

// New is the module.
func New() *modules.Module {
	content, _ := fs.Sub(files, "files")
	d := &data{Version: Version, CLIVersion: CLIVersion, ChartVersion: strings.TrimPrefix(Version, "v")}

	return &modules.Module{
		Name: "cilium", Title: "Cilium", About: "Cilium " + Version + ", which also replaces kube-proxy",
		Stage: modules.Network, Choice: modules.CNI,
		Usage: "which bootstrap/10-cilium.yaml installs once, and also replaces kube-proxy",
		Flags: func(fs *flag.FlagSet) {
			fs.BoolVar(&d.PodEncryption, encryptionFlag, d.PodEncryption, "have Cilium encrypt the traffic between pods on different machines, with WireGuard. This costs some CPU and speed, and doesn't include pods on the machines' own network (only with --cni cilium)")
		},
		Setup: func(ui modules.UI, _ *modules.Cluster) (err error) {
			if !ui.More(encryptionFlag) {
				return nil
			}

			ui.Hint("Kubernetes, etcd, and the Talos API always use encryption, though traffic between pods on different")
			ui.Hint("machines doesn't, unless the apps do it themselves. Cilium can encrypt it with WireGuard. This costs some")
			ui.Hint("CPU and speed, which you might notice on a fast network, e.g. 10 Gb/s. Note that it doesn't include pods")
			ui.Hint("on the machines' own network, e.g. Ceph if you run it that way")

			d.PodEncryption, err = ui.YesNo("Encrypt the traffic between pods on different machines?", d.PodEncryption)

			return err
		},
		Summary: func(*modules.Cluster) string {
			if d.PodEncryption {
				return "Cilium, which encrypts the traffic between pods (WireGuard)"
			}

			return "Cilium"
		},
		Files: content, Data: d,
		Networks: networks,
	}
}

const encryptionFlag = "pod-encryption"

// networks are the Helm values for the machines' networks, if they need any.
func networks(n modules.Networks) modules.NetworkChange {
	values := templates.Must(templates.Fill(networkValues, "networks.yaml.tmpl", n))
	if values == "" {
		return modules.NetworkChange{}
	}

	return modules.NetworkChange{
		Values:  values,
		Upgrade: "cilium upgrade --version <the one it runs> --values <file>",
		Restart: "kubectl -n kube-system rollout restart daemonset/cilium",
	}
}
