package main

import (
	"cmp"
	"errors"
	"fmt"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	flag "github.com/spf13/pflag"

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
	modules      moduleList
	addresses    string
	talosVersion string
	extensions   string
	arch         string
	thyraURL     string
	secureBoot   bool
	installer    string
	kubeVersion  string
	zot          string // here, or an address
	zotHere      string // the address of the one here, once it was needed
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
	// installerLogin says that the machines need a login for the installer's registry.
	installerLogin bool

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
	// classes are the ones that the machines of node add get, instead of a question.
	classes []string
	// reboot has the machine that node replace takes out reboot into its boot medium.
	reboot bool
}

func bootstrapFlags(fs *flag.FlagSet, o *bootstrapOptions, full bool) {
	fs.StringVar(&o.clone, "clone", "", "clone this repository into the folder first (it may be empty)")
	fs.StringVar(&o.branch, "branch", "", "the branch Thyra uses (default: the checked-out one, or main)")
	fs.BoolVar(&o.newBranch, "new-branch", false, "create --branch from what's checked out")
	fs.StringVar(&o.path, "path", workspace.DefaultPath, "the folder in the repository for cluster.yaml and the Talos documents. bootstrap/ goes next to it")
	fs.StringVar(&o.repoURL, "repo-url", "", "where Flux pulls the repository from (default: origin)")
	fs.StringVar(&o.name, "name", "", "the cluster's name (default: the folder's)")
	fs.StringVar(&o.distribution, "distribution", distro.HeimdallOS, "which Talos the machines run, either heimdallos (HeimdallOS, a community fork of Talos Linux. It has no Image Factory, so we build the installer, and keep it in --installer, or else in zot on this machine) or talos (Talos Linux from Sidero Labs)")

	o.modules = newModules(o)
	o.modules.addFlags(fs)
	fs.StringVar(&o.addresses, "addresses", v1alpha1.AddressesDHCP, "how the machines get their addresses, either dhcp (reserve one for each machine in your DHCP server) or static (we ask for each machine's address before it installs)")
	fs.StringVar(&o.talosVersion, "talos-version", "", "the Talos version (default: "+distro.DefaultHeimdallOSVersion+" for HeimdallOS, "+defaultTalosVersion()+" for Talos Linux)")
	fs.StringVar(&o.extensions, "extensions-version", "", "the siderolabs/extensions release that the system extensions come from (default: "+distro.DefaultHeimdallOSExtensions+" for HeimdallOS, the Talos version for Talos Linux)")
	fs.StringVar(&o.arch, "arch", "amd64", "the machines' architecture, amd64 or arm64")
	fs.StringVar(&o.thyraURL, "thyra-url", "", "where the machines can reach Thyra (default: https://<this machine's address>:8443)")
	fs.BoolVar(&o.secureBoot, "secure-boot", false, "use Secure Boot with your own keys. We make the keys, and sign the boot ISOs and the installer with them (the installer goes to --installer, or else to zot on this machine)")
	fs.StringVar(&o.installer, "installer", "", "the repository for your own installer, which is the image that machines install and upgrade Talos from, e.g. ghcr.io/you/talos-installer (leave out the tag, since the Talos version becomes the tag). HeimdallOS and --secure-boot need one, and use zot if you leave this out. Talos Linux otherwise uses the Image Factory's")

	fs.StringVar(&o.kubeVersion, "kubernetes-version", render.DefaultKubernetesVersion(), "the Kubernetes version that new machines get")

	fs.StringVar(&o.keyType, "key-type", "", "the key type for a new private CA, which signs Thyra's and zot's certificates, either ecdsa-p384 (default, as Talos uses) or ecdsa-p256")
	fs.BoolVar(&o.pqc, "pqc", false, "use post-quantum certificates (ML-DSA-65) for the Talos API, though etcd and Kubernetes stay on ECDSA. It's the default from Talos 1.15, and --pqc=false gives you ECDSA P-384 instead")
	fs.BoolVar(&o.yes, "yes", false, "don't ask, and use the defaults for everything, which also confirms every step")
	fs.BoolVar(&o.advanced, "advanced", false, "also ask for what we otherwise fill in with defaults: the versions, architecture, NTP servers, encryption between pods (with Cilium), install disk, workloads on control planes, and key type. Once the first machine has booted, we also ask about partitions for your own data, VLANs, bridges for VMs, a storage network, a shared address for the Kubernetes API, and the pod and service subnets")
	fs.StringVar(&o.ntp, "ntp", scaffold.DefaultNTP, "the NTP servers for every machine, comma-separated (common/time.yaml)")
	fs.StringVar(&o.installDisk, "install-disk", scaffold.DefaultInstallDisk, "the disk to wipe and install on, as a Talos disk selector (common/install.yaml). If it doesn't match exactly one disk on a machine, we ask you to pick one, or stop with --yes")
	fs.BoolVar(&o.cpWorkloads, "control-plane-workloads", true, "let control planes run ordinary pods too (controlplane/scheduling.yaml drops their NoSchedule taint). Use =false if you'll have dedicated workers")

	if full {
		fs.StringVar(&o.nodes, "nodes", "", "the names of the machines, comma-separated, or how many there are (node-1, node-2, and so on). Those already in machines/ are left as they are (we ask if you leave this out, and with --yes it's 1 for a new cluster, or else none)")
		fs.StringVar(&o.restoreEtcd, "restore-etcd", "", "restore etcd from this snapshot, when the machines in the cluster are gone or have been wiped. You need the cluster's keys as well, which you can get back with thyra restore")
		controlPlanesFlag(fs, o)
		enrolFlags(fs, o)
	}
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

// settle checks the flags once they are parsed, and fills in the defaults that depend on others.
func (o *bootstrapOptions) settle(fs *flag.FlagSet, args []string) error {
	switch len(args) {
	case 0:
		o.folder = "."
	case 1:
		o.folder = args[0]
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

	if o.addresses != v1alpha1.AddressesDHCP && o.addresses != v1alpha1.AddressesStatic {
		return fmt.Errorf("--addresses is %q, and has to be %s or %s", o.addresses, v1alpha1.AddressesDHCP, v1alpha1.AddressesStatic)
	}

	if !slices.Contains([]string{"amd64", "arm64"}, o.arch) {
		return fmt.Errorf("--arch is %q, and has to be amd64 or arm64", o.arch)
	}

	if err := checkPath(o.path); err != nil {
		return fmt.Errorf("--path: %w", err)
	}

	if o.thyraURL != "" {
		if err := checkThyraURL(o.thyraURL); err != nil {
			return fmt.Errorf("--thyra-url: %w", err)
		}
	}

	for _, v := range []struct {
		flag    string
		version *string
		check   func(string) error
	}{
		{"talos-version", &o.talosVersion, checkTalosVersion}, {"extensions-version", &o.extensions, checkVersion}, {"kubernetes-version", &o.kubeVersion, checkVersion},
	} {
		if !o.set[v.flag] {
			continue
		}

		if err := v.check(*v.version); err != nil {
			return fmt.Errorf("--%s: %w", v.flag, err)
		}

		*v.version = withV(*v.version)
	}

	o.versionDefaults()

	return nil
}

// versionDefaults fills in the versions no flag gave, for the distribution. HeimdallOS's
// are its own: the Talos library's is no HeimdallOS release, and its extensions come from
// the siderolabs/extensions release built for its kernel.
func (o *bootstrapOptions) versionDefaults() {
	d := distro.MustGet(o.distribution)

	if !o.set["talos-version"] {
		o.talosVersion = cmp.Or(d.Version, defaultTalosVersion())
	}

	if !o.set["extensions-version"] {
		o.extensions = d.Extensions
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

	return "v1.15.0"
}
