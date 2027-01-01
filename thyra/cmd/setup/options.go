package setup

import (
	"cmp"
	"errors"
	"fmt"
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

// Options are the flags of thyra init and thyra bootstrap.
type Options struct {
	// Folder is the repository, and Path the cluster's folder in it.
	Folder       string
	clone        string
	branch       string
	newBranch    bool
	Path         string
	repoURL      string
	name         string
	distribution string
	modules      Modules
	addresses    string
	talosVersion string
	extensions   string
	arch         string
	thyraURL     string
	secureBoot   bool
	encryptDisks bool
	installer    string
	kubeVersion  string
	zot          string // here, or an address
	zotHere      string // the address of the one here, once it was needed
	// Yes answers every question with its default.
	Yes      bool
	set      map[string]bool // the flags given, or set by ~/.config/thyra
	explicit map[string]bool // the flags given on the command line

	// Advanced asks, too, what init otherwise writes with defaults.
	Advanced    bool
	ntp         string
	installDisk string
	cpWorkloads bool
	keyType     string
	pqc         bool
	// installerLogin says that the machines need a login for the installer's registry.
	installerLogin bool

	// What follows is for bootstrap and the node commands. Nodes are the machines to bring up: their
	// names, or how many there are. ControlPlanes is how many control planes the cluster should have in all.
	Nodes         string
	ControlPlanes int
	// SharedISO builds one ISO, with one token, for every machine.
	SharedISO bool
	// NoPush commits, and leaves the push to you.
	NoPush bool
	// UnreachableInstaller goes on when this machine can't reach the installer's registry.
	UnreachableInstaller bool
	// Timeout is how long each wait for machines or the cluster may take.
	Timeout time.Duration
	// RestoreEtcd is a snapshot that etcd starts with, instead of from nothing.
	RestoreEtcd string
	// Classes are the ones that the new machines get, instead of a question.
	Classes []string
	// Arch is the architecture of the machines that node add and node replace bring. Empty is that of the
	// one it replaces, or else the cluster's.
	Arch string
	// Reboot has the machine that node replace takes out reboot into its boot medium.
	Reboot bool
}

// Flags adds the flags of thyra init to fs, and with full those of thyra bootstrap as well.
func Flags(fs *flag.FlagSet, o *Options, full bool) {
	fs.StringVar(&o.clone, "clone", "", "clone this repository into the folder first (it may be empty)")
	fs.StringVar(&o.branch, "branch", "", "the branch Thyra uses (default: the checked-out one, or main)")
	fs.BoolVar(&o.newBranch, "new-branch", false, "create --branch from what's checked out")
	fs.StringVar(&o.Path, "path", workspace.DefaultPath, "the folder in the repository for the Talos documents. cluster.yaml and bootstrap/ go next to it")
	fs.StringVar(&o.repoURL, "repo-url", "", "where Flux pulls the repository from (default: origin)")
	fs.StringVar(&o.name, "name", "", "the cluster's name (default: the folder's)")
	fs.StringVar(&o.distribution, "distribution", distro.HeimdallOS, "which OS the machines run, either heimdallos (HeimdallOS, a community fork of Talos Linux. It has no Image Factory, so we build the installer, and keep it in --installer, or else in zot on this machine) or talos (Talos Linux from Sidero Labs)")

	o.modules = NewModules(o)
	o.modules.addFlags(fs)
	fs.StringVar(&o.addresses, "addresses", v1alpha1.AddressesDHCP, "how the machines get their addresses, either dhcp (reserve one for each machine in your DHCP server) or static (we ask for each machine's address before it installs)")
	fs.SetNormalizeFunc(func(_ *flag.FlagSet, name string) flag.NormalizedName {
		if name == "talos-version" {
			name = "os-version" // as it was called until Thyra 0.4
		}

		return flag.NormalizedName(name)
	})
	fs.StringVar(&o.talosVersion, "os-version", "", "the version of the OS (default: "+distro.DefaultHeimdallOSVersion+" for HeimdallOS, "+distro.DefaultTalosVersion()+" for Talos Linux)")
	fs.StringVar(&o.extensions, "extensions-version", "", "the siderolabs/extensions release that the system extensions come from (default: "+distro.DefaultHeimdallOSExtensions+" for HeimdallOS, the same version as the OS for Talos Linux)")
	fs.StringVar(&o.arch, "arch", "amd64", "the machines' architecture, "+strings.Join(distro.Architectures(), " or ")+". You can add machines of another one later, with thyra node add --arch")
	fs.StringVar(&o.thyraURL, "thyra-url", "", "where the machines can reach Thyra (default: https://<this machine's address>:8443)")
	fs.BoolVar(&o.secureBoot, "secure-boot", false, "use Secure Boot with your own keys. We make the keys, and sign the boot ISOs and the installer with them (the installer goes to --installer, or else to zot on this machine)")
	fs.BoolVar(&o.encryptDisks, "encrypt-disks", false, "encrypt Talos's own data on the disks, and your volumes with a filesystem, with a key in each machine's TPM. It's the default with --secure-boot, which it needs, and --encrypt-disks=false leaves the disks unencrypted")
	fs.StringVar(&o.installer, "installer", "", "the repository for your own installer, which is the image that machines install and upgrade from, e.g. ghcr.io/you/talos-installer (leave out the tag, since the version of the OS becomes the tag). HeimdallOS and --secure-boot need one, and use zot if you leave this out. Talos Linux otherwise uses the Image Factory's")

	fs.StringVar(&o.kubeVersion, "kubernetes-version", render.DefaultKubernetesVersion(), "the Kubernetes version that new machines get")

	fs.StringVar(&o.keyType, "key-type", "", "the key type for a new private CA, which signs Thyra's and zot's certificates, either ecdsa-p384 (default, as Talos uses) or ecdsa-p256")
	fs.BoolVar(&o.pqc, "pqc", false, "use post-quantum certificates (ML-DSA-65) for the Talos API, though etcd and Kubernetes stay on ECDSA. It's the default from Talos 1.15, and --pqc=false gives you ECDSA P-384 instead")
	fs.BoolVar(&o.Yes, "yes", false, "don't ask, and use the defaults for everything, which also confirms every step")
	fs.BoolVar(&o.Advanced, "advanced", false, "go through the advanced settings too, which we otherwise ask about first in a new cluster: the versions, architecture, NTP servers, encryption between pods (with Cilium), install disk, workloads on control planes, and key type. Once the first machine has booted, we also ask about partitions for your own data, VLANs, bridges for VMs, a storage network, a shared address for the Kubernetes API, and the pod and service subnets")
	fs.StringVar(&o.ntp, "ntp", scaffold.DefaultNTP, "the NTP servers for every machine, comma-separated (common/time.yaml)")
	fs.StringVar(&o.installDisk, "install-disk", scaffold.DefaultInstallDisk, "the disk to wipe and install on, as a Talos disk selector (common/install.yaml). Without it we ask you to pick one. If it doesn't match exactly one disk on a machine we ask as well, or stop with --yes")
	fs.BoolVar(&o.cpWorkloads, "control-plane-workloads", true, "let control planes run ordinary pods too (controlplane/scheduling.yaml drops their NoSchedule taint). Use =false if you'll have dedicated workers")

	if full {
		fs.StringVar(&o.Nodes, "nodes", "", "the names of the machines, comma-separated, or how many there are (node-1, node-2, and so on). Those already in machines/ are left as they are (we ask if you leave this out, and with --yes it's 1 for a new cluster, or else none)")
		fs.StringVar(&o.RestoreEtcd, "restore-etcd", "", "restore etcd from this snapshot, when the machines in the cluster are gone or have been wiped. You need the cluster's keys as well, which you can get back with thyra restore")
		ControlPlanesFlag(fs, o)
		ClassFlag(fs, o)
		EnrolFlags(fs, o)
	}
}

// ClassFlag adds --class, for the commands that bring new machines.
func ClassFlag(fs *flag.FlagSet, o *Options) {
	fs.StringSliceVar(&o.Classes, "class", nil, "the type of the new machines, i.e. a folder in classes/ with the settings and extensions they get on top of the others' (several with commas). We ask if you leave this out and there are any, and with --yes they get the same settings as the others")
}

// ClassArgs is --class as it was given, to run the same command again.
func (o *Options) ClassArgs() []string {
	if len(o.Classes) == 0 {
		return nil
	}

	return []string{"--class", strings.Join(o.Classes, ",")}
}

// EnrolFlags are the flags of every command that brings machines: thyra bootstrap, node add
// and node replace.
func EnrolFlags(fs *flag.FlagSet, o *Options) {
	fs.BoolVar(&o.SharedISO, "shared-iso", false, "use one ISO, with one token, for every machine. They're named in the order of their addresses")
	fs.BoolVar(&o.NoPush, "no-push", false, "commit, but don't push")
	fs.BoolVar(&o.UnreachableInstaller, "allow-unreachable-installer", false, "continue even if this machine can't reach the installer's registry, as long as the machines can (the installer has to be there already)")
	fs.DurationVar(&o.Timeout, "timeout", time.Hour, "how long each wait for machines or the cluster may take")
}

// ArchArgs are the arguments that --arch came from, to run a command again.
func (o *Options) ArchArgs() []string {
	if o.Arch == "" {
		return nil
	}

	return []string{"--arch", o.Arch}
}

// ArchFlag adds --arch, for the commands that bring machines to a cluster that's there.
func ArchFlag(fs *flag.FlagSet, o *Options, def string) {
	fs.StringVar(&o.Arch, "arch", "", "the architecture of the new machines, "+strings.Join(distro.Architectures(), " or ")+" (default: "+def+")")
}

// ControlPlanesFlag adds --controlplanes, for the commands that settle roles.
func ControlPlanesFlag(fs *flag.FlagSet, o *Options) {
	fs.IntVar(&o.ControlPlanes, "controlplanes", 0, "how many control planes the cluster should have in total, counting the machines you'll add later. The rest become workers (we ask if you leave this out, and with --yes it's 3 once there are three machines, or else 1)")
}

// Settle checks the flags once they are parsed, and fills in the defaults that depend on others.
func (o *Options) Settle(fs *flag.FlagSet, args []string) error {
	switch len(args) {
	case 0:
		o.Folder = "."
	case 1:
		o.Folder = args[0]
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

	if err := distro.CheckArch(o.arch); err != nil {
		return fmt.Errorf("--arch: %w", err)
	}

	if err := checkPath(o.Path); err != nil {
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
		{"os-version", &o.talosVersion, checkTalosVersion}, {"extensions-version", &o.extensions, checkVersion}, {"kubernetes-version", &o.kubeVersion, checkVersion},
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
func (o *Options) versionDefaults() {
	d := distro.MustGet(o.distribution)

	if !o.set["os-version"] {
		o.talosVersion = cmp.Or(d.Version, distro.DefaultTalosVersion())
	}

	if !o.set["extensions-version"] {
		o.extensions = d.Extensions
	}
}

// ownInstaller reports whether the cluster needs an installer of its own: for Secure
// Boot, or for a distribution without an Image Factory.
func (o *Options) ownInstaller() bool {
	return o.secureBoot || !distro.MustGet(o.distribution).HasFactory()
}
