package setup

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	flag "github.com/spf13/pflag"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/modules"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// Options are the flags of thyra init.
type Options struct {
	// Folder is the repository, and Path the cluster's folder in it.
	Folder    string
	clone     string
	branch    string
	newBranch bool
	Path      string
	repoURL   string

	name         string
	distribution string
	talosVersion string
	extensions   string
	kubeVersion  string
	arch         string
	modules      modules.List
	zot          string // here, or an address
	zotHere      string // the address of the one here, once it was needed

	addresses string
	thyraURL  string
	ntp       string

	secureBoot   bool
	encryptDisks bool
	pqc          bool
	keyType      string

	installer string
	// installerLogin says that the machines need a login for the installer's registry.
	installerLogin bool

	installDisk string
	cpWorkloads bool

	// Yes answers every question with its default.
	Yes bool
	// Advanced asks, too, what init otherwise writes with defaults.
	Advanced bool
	// KeepSettings leaves the settings that are there as they are, without asking if you want to start over.
	KeepSettings bool

	given map[string]bool // the flags that you used
}

// Flags adds the flags of thyra init to fs.
func Flags(fs *flag.FlagSet, o *Options) {
	o.repositoryFlags(fs)
	o.contextFlags(fs)
	o.clusterFlags(fs)

	fs.StringVar(&o.keyType, "key-type", "", "the key type for a new private CA, which signs Thyra's and zot's certificates, either ecdsa-p384 (default, as Talos uses) or ecdsa-p256")
	fs.BoolVar(&o.pqc, "pqc", false, "use post-quantum certificates (ML-DSA-65) for the Talos API, though etcd and Kubernetes stay on ECDSA. It's the default from Talos 1.15, and --pqc=false gives you ECDSA P-384 instead")

	fs.BoolVar(&o.Yes, "yes", false, "don't ask, and use the defaults for everything, which also confirms every step")
	fs.BoolVar(&o.Advanced, "advanced", false, "go through the advanced settings too, which we otherwise ask about first in a new cluster: the versions, architecture, NTP servers, encryption between pods (with Cilium), install disk, workloads on control plane nodes, and key type. Once the first machine has booted, we also ask about partitions for your own data, VLANs, bridges for VMs, a storage network, a shared address for the Kubernetes API, and the pod and service subnets")
}

// repositoryFlags are for the checkout, and the cluster's folder in it.
func (o *Options) repositoryFlags(fs *flag.FlagSet) {
	fs.StringVar(&o.clone, "clone", "", "clone this repository into the folder first (it may be empty)")
	fs.StringVar(&o.branch, "branch", "", "the branch Thyra uses (default: the checked-out one, or main)")
	fs.BoolVar(&o.newBranch, "new-branch", false, "create --branch from what's checked out")
	fs.StringVar(&o.Path, "path", workspace.DefaultPath, "the folder in the repository for the Talos documents. cluster.yaml and bootstrap/ go next to it")
}

// contextFlags are the ones that end up in .thyra/context.yaml.
func (o *Options) contextFlags(fs *flag.FlagSet) {
	fs.StringVar(&o.repoURL, "repo-url", "", "where Flux pulls the repository from (default: origin)")
	fs.StringVar(&o.thyraURL, "thyra-url", "", "where the machines can reach Thyra (default: https://<this machine's address>:8443)")
}

// clusterFlags are the ones that end up in cluster.yaml, the documents beside it, and the modules' files.
func (o *Options) clusterFlags(fs *flag.FlagSet) {
	fs.StringVar(&o.name, "name", "", "the cluster's name (default: the folder's)")
	fs.StringVar(&o.distribution, "distribution", distro.HeimdallOS, "which OS the machines run, either "+
		perDistribution(" or ", func(d distro.Distribution) string { return d.Name + " (" + d.About + ")" }))
	fs.StringVar(&o.addresses, "addresses", v1alpha1.AddressesDHCP, "how the machines get their addresses, either dhcp (reserve one for each machine in your DHCP server) or static (we ask for each machine's address before it installs)")
	fs.StringVar(&o.talosVersion, "os-version", "", "the version of the OS (default: "+
		perDistribution(", ", func(d distro.Distribution) string { return d.DefaultVersion() + " for " + d.Title })+")")
	fs.StringVar(&o.extensions, "extensions-version", "", "the siderolabs/extensions release that the system extensions come from (default: "+
		perDistribution(", ", func(d distro.Distribution) string {
			return cmp.Or(d.Extensions, "the same version as the OS") + " for " + d.Title
		})+")")
	fs.StringVar(&o.kubeVersion, "kubernetes-version", render.DefaultKubernetesVersion(), "the Kubernetes version that new machines get")
	fs.StringVar(&o.arch, "arch", "amd64", "the machines' architecture, "+strings.Join(distro.Architectures(), " or ")+". You can add machines of another one later, with thyra node add --arch")
	fs.BoolVar(&o.secureBoot, "secure-boot", false, "use Secure Boot with your own keys. We make the keys, and sign the boot ISOs and the installer with them (the installer goes to --installer, or else to zot on this machine)")
	fs.BoolVar(&o.encryptDisks, "encrypt-disks", false, "encrypt Talos's own data on the disks, and your volumes with a filesystem, with a key in each machine's TPM. It's the default with --secure-boot, which it needs, and --encrypt-disks=false leaves the disks unencrypted")
	fs.StringVar(&o.installer, "installer", "", "the repository for your own installer, which is the image that machines install and upgrade from, e.g. ghcr.io/you/talos-installer (leave out the tag, since the version of the OS becomes the tag). HeimdallOS and --secure-boot need one, and use zot if you leave this out. Talos Linux otherwise uses the Image Factory's")
	fs.StringVar(&o.ntp, "ntp", scaffold.DefaultNTP, "the NTP servers for every machine, comma-separated (common/time.yaml)")
	fs.StringVar(&o.installDisk, "install-disk", scaffold.DefaultInstallDisk, "the disk to wipe and install on, as a Talos disk selector (common/install.yaml). Without it we ask you to pick one. If it doesn't match exactly one disk on a machine we ask as well, or stop with --yes")
	fs.BoolVar(&o.cpWorkloads, "control-plane-workloads", true, "let control plane nodes run ordinary pods too (controlplane/scheduling.yaml drops their NoSchedule taint). Use =false if you'll have dedicated workers")

	o.modules = NewModules(o)
	o.modules.Flags(fs)
}

// perDistribution says something of each distribution.
func perDistribution(sep string, say func(distro.Distribution) string) string {
	var out []string
	for _, d := range distro.All() {
		out = append(out, say(d))
	}

	return strings.Join(out, sep)
}

// ignored warns about the flags that you used for what exists already, which change nothing. group are
// those that are for it, and how says what to do instead.
func (o *Options) ignored(how string, group func(*Options, *flag.FlagSet), but ...string) {
	var given []string

	fs := flag.NewFlagSet("ignored", flag.ContinueOnError)
	fs.SortFlags = false
	group(&Options{}, fs)
	fs.VisitAll(func(f *flag.Flag) {
		if o.given[f.Name] && !slices.Contains(but, f.Name) {
			given = append(given, "--"+f.Name)
		}
	})

	if len(given) > 0 {
		ui.Warn("Ignored %s, since %s", strings.Join(given, ", "), how)
	}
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

	o.given = map[string]bool{}
	fs.Visit(func(f *flag.Flag) { o.given[f.Name] = true })

	if o.newBranch && o.branch == "" {
		return errors.New("--new-branch needs --branch")
	}

	for _, x := range []struct {
		flag  string
		value *string
		check func(string) error
	}{
		{"path", &o.Path, checkPath},
		{"thyra-url", &o.thyraURL, checkThyraURL},
		{"distribution", &o.distribution, checkDistribution},
		{"os-version", &o.talosVersion, checkTalosVersion},
		{"extensions-version", &o.extensions, checkVersion},
		{"kubernetes-version", &o.kubeVersion, checkVersion},
		{"arch", &o.arch, distro.CheckArch},
		{"addresses", &o.addresses, checkAddresses},
		{"ntp", &o.ntp, checkNTP},
		{"install-disk", &o.installDisk, checkDiskSelector},
		{"key-type", &o.keyType, checkKeyType},
	} {
		if !o.given[x.flag] {
			continue
		}

		if err := x.check(*x.value); err != nil {
			return fmt.Errorf("--%s: %w", x.flag, err)
		}
	}

	o.versionDefaults()

	return nil
}

// versionDefaults fills in the versions no flag gave, for the distribution. HeimdallOS's
// are its own: the Talos library's is no HeimdallOS release, and its extensions come from
// the siderolabs/extensions release built for its kernel.
func (o *Options) versionDefaults() {
	d := distro.MustGet(o.distribution)

	if !o.given["os-version"] {
		o.talosVersion = d.DefaultVersion()
	}

	if !o.given["extensions-version"] {
		o.extensions = d.Extensions
	}

	o.talosVersion, o.kubeVersion = withV(o.talosVersion), withV(o.kubeVersion)

	if o.extensions != "" {
		o.extensions = withV(o.extensions)
	}
}

// ownInstaller reports whether the cluster needs an installer of its own: for Secure
// Boot, or for a distribution without an Image Factory.
func (o *Options) ownInstaller() bool {
	return o.secureBoot || !distro.MustGet(o.distribution).HasFactory()
}
