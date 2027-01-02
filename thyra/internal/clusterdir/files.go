package clusterdir

import (
	"os"

	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/workspace"
)

// VolumesFile has the machines' partitions: how much of its disk Talos uses, and the volumes for
// other data.
const VolumesFile = "common/volumes.yaml"

// EncryptionFile has Talos's own partitions encrypted, with a key in the TPM.
const EncryptionFile = "common/encryption.yaml"

// Files with the machines' networks, in the cluster's folder. What only control plane nodes get of
// them is in the last three.
const (
	NetworksFile = "common/networks.yaml"
	EtcdFile     = "controlplane/etcd.yaml"
	VIPFile      = "controlplane/vip.yaml"
	IssuerFile   = "controlplane/issuer.yaml"
)

// Settled reports whether a file in the cluster's folder is there, with more than a comment. thyra
// init --advanced leaves the networks and the partitions as a comment, for bootstrap to ask about.
func Settled(w *workspace.Workspace, file string) bool {
	data, err := os.ReadFile(w.ClusterDir(file))

	return err == nil && !render.OnlyComments(data)
}
