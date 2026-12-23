package main

import (
	"errors"
	"flag"
	"fmt"
	"runtime/debug"
	"strings"
	"time"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/workspace"
)

// bootstrapOptions are the flags of thyra init and thyra bootstrap.
type bootstrapOptions struct {
	folder       string
	clone        string
	branch       string
	newBranch    bool
	path         string
	repoURL      string
	name         string
	distribution string
	cni          string
	addresses    string
	talosVersion string
	extensions   string
	arch         string
	thyraURL     string
	secureBoot   bool
	installer    string
	flux         bool
	fluxPath     string
	tuppr        bool
	kubeVersion  string
	zot          string
	yes          bool
	set          map[string]bool // the flags given, or set by ~/.config/thyra
	explicit     map[string]bool // the flags given on the command line

	// advanced asks, too, what init otherwise writes with defaults.
	advanced    bool
	ntp         string
	installDisk string
	cpWorkloads bool
	keyType     string
	pqc         bool

	// bootstrap, and the node commands
	nodes         string
	controlPlanes int
	sharedISO     bool
	noPush        bool
	// unreachableInstaller goes on when this machine can't reach the installer's registry.
	unreachableInstaller bool
	timeout              time.Duration
	// restoreEtcd is a snapshot that etcd starts with, instead of from nothing.
	restoreEtcd string
	// reboot has the machine that node replace takes out reboot into its boot medium.
	reboot bool
}

func bootstrapFlags(name, usage string, o *bootstrapOptions, full bool) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)

	fs.StringVar(&o.clone, "clone", "", "clone this repository into the folder first (it may be empty)")
	fs.StringVar(&o.branch, "branch", "", "the branch Thyra uses (default: the checked-out one, or main)")
	fs.BoolVar(&o.newBranch, "new-branch", false, "create --branch from what's checked out")
	fs.StringVar(&o.path, "path", workspace.DefaultPath, "the folder in the repository for cluster.yaml and the Talos documents")
	fs.StringVar(&o.repoURL, "repo-url", "", "where Flux pulls the repository from (default: origin)")
	fs.StringVar(&o.name, "name", "", "the cluster's name (default: the folder's)")
	fs.StringVar(&o.distribution, "distribution", distro.HeimdallOS, "which Talos the machines run, either heimdallos (HeimdallOS, a community fork of Talos Linux. It has no Image Factory, so we build the installer, and keep it in --installer, or else in zot on this machine) or talos (Talos Linux from Sidero Labs)")
	fs.StringVar(&o.cni, "cni", "cilium", "the network between pods, either cilium (which bootstrap/10-cilium.yaml installs once, and also replaces kube-proxy) or flannel (with kube-proxy, as Talos does by default)")
	fs.StringVar(&o.addresses, "addresses", v1alpha1.AddressesDHCP, "how the machines get their addresses, either dhcp (reserve one for each machine in your DHCP server) or static (we ask for each machine's address before it installs)")
	fs.StringVar(&o.talosVersion, "talos-version", "", "the Talos version (default: "+distro.DefaultHeimdallOSVersion+" for HeimdallOS, "+defaultTalosVersion()+" for Talos Linux)")
	fs.StringVar(&o.extensions, "extensions-version", "", "the siderolabs/extensions release that the system extensions come from (default: "+distro.DefaultHeimdallOSExtensions+" for HeimdallOS, the Talos version for Talos Linux)")
	fs.StringVar(&o.arch, "arch", "amd64", "the machines' architecture, amd64 or arm64")
	fs.StringVar(&o.thyraURL, "thyra-url", "", "where the machines can reach Thyra (default: https://<this machine's address>:8443)")
	fs.BoolVar(&o.secureBoot, "secure-boot", false, "use Secure Boot with your own keys. We make the keys, and sign the boot ISOs and the installer with them (the installer goes to --installer, or else to zot on this machine)")
	fs.StringVar(&o.installer, "installer", "", "the repository for your own installer, which is the image that machines install and upgrade Talos from, e.g. ghcr.io/you/talos-installer (leave out the tag, since the Talos version becomes the tag). HeimdallOS and --secure-boot need one, and use zot if you leave this out. Talos Linux otherwise uses the Image Factory's")
	fs.BoolVar(&o.flux, "flux-operator", false, "add the Flux Operator and a FluxInstance that syncs --flux-path")
	fs.StringVar(&o.fluxPath, "flux-path", "", "the folder Flux syncs (default: clusters/<name>)")
	fs.BoolVar(&o.tuppr, "tuppr", false, "let tuppr (github.com/home-operations/tuppr) upgrade Talos and Kubernetes. It gets access to the Talos API, and Flux installs it if you use --flux-operator")
	fs.StringVar(&o.kubeVersion, "kubernetes-version", render.DefaultKubernetesVersion(), "the Kubernetes version that new machines get")
	fs.StringVar(&o.zot, "zot", "", "a registry cache (zot) that the machines pull every image through, either here (thyra bootstrap runs it on this machine) or the host[:port] that will run it (see thyra zot bundle). Without it, the machines pull straight from the registries")
	fs.StringVar(&o.keyType, "key-type", "", "the key type for a new private CA, which signs Thyra's and zot's certificates, either ecdsa-p384 (default, as Talos uses) or ecdsa-p256")
	fs.BoolVar(&o.pqc, "pqc", false, "use post-quantum certificates (ML-DSA-65) for the Talos API, though etcd and Kubernetes stay on ECDSA. It's the default from Talos 1.15, and --pqc=false gives you ECDSA P-384 instead")
	fs.BoolVar(&o.yes, "yes", false, "don't ask, take every default, and confirm every step")
	fs.BoolVar(&o.advanced, "advanced", false, "also ask for what we otherwise fill in with defaults: the versions, architecture, NTP servers, install disk, workloads on control planes, and key type. Once the first machine has booted, we also ask about partitions for your own data, VLANs, bridges for VMs, a storage network, a shared address for the Kubernetes API, and the pod and service subnets")
	fs.StringVar(&o.ntp, "ntp", scaffold.DefaultNTP, "the NTP servers for every machine, comma-separated (common/time.yaml)")
	fs.StringVar(&o.installDisk, "install-disk", scaffold.DefaultInstallDisk, "the disk to wipe and install on, as a Talos disk selector (common/install.yaml). If it doesn't match exactly one disk on a machine, we ask you to pick one, or stop with --yes")
	fs.BoolVar(&o.cpWorkloads, "control-plane-workloads", true, "let control planes run ordinary pods too (controlplane/scheduling.yaml drops their NoSchedule taint). Use =false if you'll have dedicated workers")

	if full {
		fs.StringVar(&o.nodes, "nodes", "", "the names of the machines, comma-separated, or how many there are (node-1, node-2, and so on). Those already in machines/ are left as they are (we ask if you leave this out, and with --yes it's 1 for a new cluster, or else none)")
		fs.StringVar(&o.restoreEtcd, "restore-etcd", "", "start etcd with this snapshot, from thyra backup or thyra etcd snapshot, when the machines of a cluster are gone or wiped. It needs the cluster's keys (thyra restore)")
		controlPlanesFlag(fs, o)
		enrolFlags(fs, o)
	}

	return fs
}

// enrolFlags are the flags of every command that brings machines: thyra bootstrap, node add
// and node replace.
func enrolFlags(fs *flag.FlagSet, o *bootstrapOptions) {
	fs.BoolVar(&o.sharedISO, "shared-iso", false, "use one ISO, with one token, for every machine. They're named in the order of their addresses")
	fs.BoolVar(&o.noPush, "no-push", false, "commit, but don't push")
	fs.BoolVar(&o.unreachableInstaller, "allow-unreachable-installer", false, "continue even if this machine can't reach the installer's registry, as long as the machines can (the installer has to be there already)")
	fs.DurationVar(&o.timeout, "timeout", time.Hour, "how long each wait for machines or the cluster may take")
}

func controlPlanesFlag(fs *flag.FlagSet, o *bootstrapOptions) {
	fs.IntVar(&o.controlPlanes, "controlplanes", 0, "how many control planes the cluster should have in total, counting the machines you'll add later. The rest become workers (we ask if you leave this out, and with --yes it's 3 once there are three machines, or else 1)")
}

func parseBootstrap(fs *flag.FlagSet, o *bootstrapOptions, args []string) error {
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}

	switch len(pos) {
	case 0:
		o.folder = "."
	case 1:
		o.folder = pos[0]
	default:
		return errors.New("there can only be one folder")
	}

	o.set, o.explicit = map[string]bool{}, map[string]bool{}
	fs.Visit(func(f *flag.Flag) { o.set[f.Name], o.explicit[f.Name] = true, true })

	if o.newBranch && o.branch == "" {
		return errors.New("--new-branch needs --branch")
	}

	if o.keyType != "" {
		if _, err := keys.ParseKeyType(o.keyType); err != nil {
			return fmt.Errorf("--key-type: %w", err)
		}
	}

	if _, err := distro.Get(o.distribution); err != nil {
		return fmt.Errorf("--%w", err)
	}

	if err := checkNTP(o.ntp); err != nil {
		return fmt.Errorf("--ntp: %w", err)
	}

	if err := checkDiskSelector(o.installDisk); err != nil {
		return fmt.Errorf("--install-disk: %w", err)
	}

	if o.cni != cniCilium && o.cni != cniFlannel {
		return fmt.Errorf("--cni is %q, and has to be %s or %s", o.cni, cniCilium, cniFlannel)
	}

	if o.addresses != v1alpha1.AddressesDHCP && o.addresses != v1alpha1.AddressesStatic {
		return fmt.Errorf("--addresses is %q, and has to be %s or %s", o.addresses, v1alpha1.AddressesDHCP, v1alpha1.AddressesStatic)
	}

	o.versionDefaults()

	return nil
}

// The CNIs thyra init offers.
const (
	cniCilium  = "cilium"
	cniFlannel = "flannel"
)

// versionDefaults fills in the versions no flag gave, for the distribution. HeimdallOS's
// are its own: the Talos library's is no HeimdallOS release, and its extensions come from
// the siderolabs/extensions release built for its kernel.
func (o *bootstrapOptions) versionDefaults() {
	heimdall := o.distribution == distro.HeimdallOS

	if !o.set["talos-version"] {
		o.talosVersion = defaultTalosVersion()
		if heimdall {
			o.talosVersion = distro.DefaultHeimdallOSVersion
		}
	}

	if !o.set["extensions-version"] {
		o.extensions = ""
		if heimdall {
			o.extensions = distro.DefaultHeimdallOSExtensions
		}
	}
}

// ownInstaller reports whether the cluster needs an installer of its own: for Secure
// Boot, or for a distribution without an Image Factory.
func (o *bootstrapOptions) ownInstaller() bool {
	return o.secureBoot || !distro.MustGet(o.distribution).HasFactory()
}

// defaultTalosVersion is the Talos version Thyra was built against.
func defaultTalosVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, d := range info.Deps {
			if d.Path == "github.com/siderolabs/talos/pkg/machinery" && strings.HasPrefix(d.Version, "v") {
				return d.Version
			}
		}
	}

	return "v1.15.0-rc.0"
}
