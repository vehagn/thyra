package setup

// VolumesFile has the machines' partitions: how much of its disk Talos uses, and the volumes for
// other data.
const VolumesFile = "common/volumes.yaml"

// Files with the machines' networks, in the cluster's folder. What only control planes get of
// them is in the last three.
const (
	NetworksFile = "common/networks.yaml"
	EtcdFile     = "controlplane/etcd.yaml"
	VIPFile      = "controlplane/vip.yaml"
	IssuerFile   = "controlplane/issuer.yaml"
)
