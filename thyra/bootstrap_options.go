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
	// reboot has the machine that node replace takes out reboot into its boot medium.
	reboot bool
}

func bootstrapFlags(name, usage string, o *bootstrapOptions, full bool) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)

	fs.StringVar(&o.clone, "clone", "", "clone this repository into the folder first (it may be empty)")
	fs.StringVar(&o.branch, "branch", "", "the branch Thyra follows (default: the checked-out one, or main)")
	fs.BoolVar(&o.newBranch, "new-branch", false, "create --branch from what is checked out")
	fs.StringVar(&o.path, "path", workspace.DefaultPath, "folder in the repository for cluster.yaml and the Talos documents")
	fs.StringVar(&o.repoURL, "repo-url", "", "URL Flux fetches the repository from (default: origin's)")
	fs.StringVar(&o.name, "name", "", "the cluster's name (default: the folder's)")
	fs.StringVar(&o.distribution, "distribution", distro.HeimdallOS, "which Talos: heimdallos (HeimdallOS, a community fork of Talos Linux with the same API; it has no Image Factory, so thyra builds its installer and keeps it in --installer, else in zot here) or talos (Talos Linux, from Sidero Labs)")
	fs.StringVar(&o.cni, "cni", "cilium", "the cluster's CNI: cilium (bootstrap/10-cilium.yaml installs it once, and it replaces kube-proxy) or flannel (Talos's own, with kube-proxy)")
	fs.StringVar(&o.addresses, "addresses", v1alpha1.AddressesDHCP, "how machines get their addresses: dhcp (reserve one per machine in your DHCP server) or static (bootstrap asks each machine's address before it installs, and writes it into its Machine)")
	fs.StringVar(&o.talosVersion, "talos-version", "", "Talos version (default: "+distro.DefaultHeimdallOSVersion+" for HeimdallOS, "+defaultTalosVersion()+" for Talos Linux)")
	fs.StringVar(&o.extensions, "extensions-version", "", "the siderolabs/extensions release the schematic's official extensions come from (default: the Talos version; with --distribution heimdallos: "+distro.DefaultHeimdallOSExtensions+")")
	fs.StringVar(&o.arch, "arch", "amd64", "amd64 or arm64")
	fs.StringVar(&o.thyraURL, "thyra-url", "", "where machines reach Thyra (default https://<this machine's address>:8443)")
	fs.BoolVar(&o.secureBoot, "secure-boot", false, "Secure Boot with signing keys of your own: thyra makes the keys and signs the boot ISOs and the installer with them (the installer goes to --installer, else to zot here)")
	fs.StringVar(&o.installer, "installer", "", "registry repository for your own Talos installer, the image machines install and upgrade Talos from, in any OCI registry, e.g. ghcr.io/you/talos-installer (no tag: the Talos version is the tag). With --secure-boot the installer is signed with your keys and needs a repository: with --zot it defaults to <zot>/talos/installer. Without it, machines use the Image Factory's")
	fs.BoolVar(&o.flux, "flux-operator", false, "add the Flux Operator and a FluxInstance that syncs --flux-path")
	fs.StringVar(&o.fluxPath, "flux-path", "", "folder Flux syncs (default clusters/<name>)")
	fs.BoolVar(&o.tuppr, "tuppr", false, "let tuppr (github.com/home-operations/tuppr) upgrade Talos and Kubernetes: grant it the Talos API, and with --flux-operator install it with a TalosUpgrade and a KubernetesUpgrade")
	fs.StringVar(&o.kubeVersion, "kubernetes-version", render.DefaultKubernetesVersion(), "Kubernetes version new machines get, written into cluster.yaml")
	fs.StringVar(&o.zot, "zot", "", "a registry cache (zot) the machines pull every image through: here (this machine; thyra bootstrap runs it), or host[:port] of the host that will run it (thyra zot bundle). Without it, the machines pull straight from the registries")
	fs.StringVar(&o.keyType, "key-type", "", "key of a new private CA and of the certificates it signs (Thyra's, zot's): ecdsa-p384 (default, as Talos makes its own CAs) or ecdsa-p256")
	fs.BoolVar(&o.pqc, "pqc", false, "post-quantum Talos API: its CA, and every certificate it signs, ML-DSA-65 (Talos 1.15 and later; etcd and Kubernetes stay ECDSA). The default from Talos 1.15 on; --pqc=false for the classic P-384 CA")
	fs.BoolVar(&o.yes, "yes", false, "ask nothing: take every default and confirm every step")
	fs.BoolVar(&o.advanced, "advanced", false, "ask, too, what is otherwise written with defaults: Talos, extensions and Kubernetes versions, architecture, NTP servers, install disk, workloads on control planes, key type")
	fs.StringVar(&o.ntp, "ntp", scaffold.DefaultNTP, "NTP servers for every machine, comma-separated (common/time.yaml)")
	fs.StringVar(&o.installDisk, "install-disk", scaffold.DefaultInstallDisk, "the disk machines install onto and wipe, a Talos CEL disk selector (common/install.yaml). On a machine where it doesn't pick exactly one, bootstrap asks which disk; with --yes it stops")
	fs.BoolVar(&o.cpWorkloads, "control-plane-workloads", true, "control planes run ordinary pods too (controlplane/scheduling.yaml drops their NoSchedule taint); =false keeps them for dedicated workers")

	if full {
		fs.StringVar(&o.nodes, "nodes", "", "machine names, comma-separated, or how many (node-1, node-2, ...); the ones in machines/ already are left as they are (default: asked; with --yes 1 for a new cluster, else none)")
		controlPlanesFlag(fs, o)
		enrolFlags(fs, o)
	}

	return fs
}

// enrolFlags are the flags of every command that brings machines: thyra bootstrap, node add
// and node replace.
func enrolFlags(fs *flag.FlagSet, o *bootstrapOptions) {
	fs.BoolVar(&o.sharedISO, "shared-iso", false, "one ISO, with one token, for every machine; they are named in the order of their addresses")
	fs.BoolVar(&o.noPush, "no-push", false, "commit, but don't push")
	fs.BoolVar(&o.unreachableInstaller, "allow-unreachable-installer", false, "go on when this machine can't reach the installer's registry but the machines can (the installer must be there already)")
	fs.DurationVar(&o.timeout, "timeout", time.Hour, "how long each wait for machines or the cluster may take")
}

func controlPlanesFlag(fs *flag.FlagSet, o *bootstrapOptions) {
	fs.IntVar(&o.controlPlanes, "controlplanes", 0, "how many control planes the cluster should have in all, counting machines you add later (default: asked; with --yes 3 once there are three machines, else 1, never 2); the rest are workers")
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
		return errors.New("name one folder")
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
		return fmt.Errorf("--cni %q: want %s or %s", o.cni, cniCilium, cniFlannel)
	}

	if o.addresses != v1alpha1.AddressesDHCP && o.addresses != v1alpha1.AddressesStatic {
		return fmt.Errorf("--addresses %q: want %s or %s", o.addresses, v1alpha1.AddressesDHCP, v1alpha1.AddressesStatic)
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
