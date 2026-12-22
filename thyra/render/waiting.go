package render

import (
	"errors"
	"fmt"
	"reflect"
	"slices"

	"github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/container"
	"github.com/siderolabs/talos/pkg/machinery/config/encoder"
	"github.com/siderolabs/talos/pkg/machinery/config/machine"
	"github.com/siderolabs/talos/pkg/machinery/config/types/network"
	"github.com/siderolabs/talos/pkg/machinery/config/types/v1alpha1"
)

// noDisk is an install, from an installer image, whose selector matches no disk. Talos then
// wipes nothing and waits, until it is given a config with another selector.
const noDisk = `apiVersion: v1alpha1
kind: UnattendedInstallConfig
installer:
  image: %q
provisioning:
  diskSelector:
    match: "false"
`

// ErrNoUnattendedInstall means a machine's config says where to install in the old way, or
// not at all: Talos can't be made to wait then.
var ErrNoUnattendedInstall = errors.New("its config has no UnattendedInstallConfig (common/install.yaml)")

// Waiting renders the config a new machine runs with, from its boot medium, until the disk
// it installs on is settled. It has its name, DNS and time servers, and nothing else of the
// cluster: r.Secrets is a throwaway bundle, made for this machine, that opens its Talos API
// to whoever holds it. It is a control plane's config, whatever the machine becomes, since a
// worker's Talos API stays closed until a control plane has signed its certificate. And
// nothing in it touches a disk: the documents for volumes, RAID and the like are left out,
// some of which Talos acts on before it installs.
//
// Without network the machine runs DHCP on every link, as it did when it asked for a config.
// With network it has all of its own config's network part. That may cut it off, so it is
// tried before the machine installs with it.
func (r *Renderer) Waiting(cluster Cluster, m Machine, network bool) (*Result, error) {
	contract, err := ParseContract(r.TalosVersion)
	if err != nil {
		return nil, err
	}

	res, err := r.Machine(cluster, m)
	if err != nil {
		return nil, err
	}

	own, err := configloader.NewFromBytes(res.Config)
	if err != nil {
		return nil, err
	}

	install := own.UnattendedInstallConfig()
	if install == nil {
		return nil, ErrNoUnattendedInstall
	}

	bare, err := r.render(cluster.Name, cluster.Endpoint, cluster.KubernetesVersion, machine.TypeControlPlane, contract,
		[]Document{{Name: "waiting", Data: fmt.Appendf(nil, noDisk, install.InstallerImage())}})
	if err != nil {
		return nil, err
	}

	base, err := configloader.NewFromBytes(bare.Config)
	if err != nil {
		return nil, err
	}

	docs := []config.Document{withNetwork(base.RawV1Alpha1(), own.RawV1Alpha1(), network)}

	for _, d := range base.Documents() {
		if _, ok := d.(*v1alpha1.Config); !ok && !inNetwork(d) {
			docs = append(docs, d)
		}
	}

	for _, d := range own.Documents() {
		if inNetwork(d) && !ofCluster(d) && (network || !cutsOff(d)) {
			docs = append(docs, d)
		}
	}

	c, err := container.New(docs...)
	if err != nil {
		return nil, fmt.Errorf("the config %s waits with: %w", m.Name, err)
	}

	data, err := c.EncodeBytes(encoder.WithComments(encoder.CommentsDisabled))
	if err != nil {
		return nil, err
	}

	if err := Validate(data); err != nil {
		return nil, fmt.Errorf("the config %s waits with: %w", m.Name, err)
	}

	return &Result{Config: data, TalosConfig: bare.TalosConfig}, nil
}

// NetworkChanges reports whether next gives a machine that runs with the config live another
// network: its links, addresses, DNS and the like.
func NetworkChanges(live, next []byte) (bool, error) {
	was, err := networkPart(live)
	if err != nil {
		return false, err
	}

	will, err := networkPart(next)

	return !slices.Equal(was, will), err
}

func networkPart(data []byte) ([]string, error) {
	cfg, err := configloader.NewFromBytes(data)
	if err != nil {
		return nil, err
	}

	docs := []config.Document{withNetwork(&v1alpha1.Config{MachineConfig: &v1alpha1.MachineConfig{}}, cfg.RawV1Alpha1(), true)}

	for _, d := range cfg.Documents() {
		if inNetwork(d) {
			docs = append(docs, d)
		}
	}

	parts := make([]string, len(docs))

	for i, d := range docs {
		text, err := encoder.NewEncoder(d, encoder.WithComments(encoder.CommentsDisabled)).Encode()
		if err != nil {
			return nil, err
		}

		parts[i] = string(text)
	}

	slices.Sort(parts)

	return parts, nil
}

// withNetwork is base with the time settings of own's v1alpha1 document, and with network
// those too, for those who write them there, the old way.
func withNetwork(base, own *v1alpha1.Config, network bool) *v1alpha1.Config {
	base = base.DeepCopy()

	if own == nil || own.MachineConfig == nil {
		return base
	}

	own = own.DeepCopy()
	base.MachineConfig.MachineTime = own.MachineConfig.MachineTime //nolint:staticcheck // still valid

	if !network {
		return base
	}

	base.MachineConfig.MachineNetwork = own.MachineConfig.MachineNetwork //nolint:staticcheck // still valid

	if n := base.MachineConfig.MachineNetwork; n != nil { //nolint:staticcheck // still valid
		n.NetworkKubeSpan = nil

		for _, d := range n.NetworkInterfaces {
			d.DeviceVIPConfig = nil

			for _, v := range d.DeviceVlans {
				v.VlanVIP = nil
			}
		}
	}

	return base
}

// inNetwork reports whether a document is one of Talos's network ones (links, addresses,
// VLANs, DNS, the hostname, time servers), by the package that defines them: a kind Talos
// adds later is on the right side by itself.
func inNetwork(d config.Document) bool {
	t := reflect.TypeOf(d)

	return t.Kind() == reflect.Pointer && t.Elem().PkgPath() == reflect.TypeFor[network.LinkConfigV1Alpha1]().PkgPath()
}

// cutsOff reports whether a network document has a say in how a machine is reached, as those
// for links, addresses, DHCP and the firewall do.
func cutsOff(d config.Document) bool {
	switch d.(type) {
	case *network.HostnameConfigV1Alpha1, *network.StaticHostConfigV1Alpha1, *network.ResolverConfigV1Alpha1,
		*network.TimeSyncConfigV1Alpha1, *network.LinkAliasConfigV1Alpha1:
		return false
	}

	return true
}

// ofCluster reports whether a network document only means something in the cluster: its
// mesh, which goes by the cluster's identity, and its virtual IPs, which etcd hands out.
func ofCluster(d config.Document) bool {
	switch d.(type) {
	case *network.KubeSpanConfigV1Alpha1, *network.KubespanEndpointsConfigV1Alpha1,
		*network.Layer2VIPConfigV1Alpha1, *network.HCloudVIPConfigV1Alpha1:
		return true
	}

	return false
}
