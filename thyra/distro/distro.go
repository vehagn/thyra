// Package distro is which Talos the machines run: Sidero Labs' Talos Linux, or
// HeimdallOS, a community fork that keeps Talos's API and machine configuration. The
// two differ in where their images come from, not in how Thyra talks to the machines.
package distro

import (
	"cmp"
	"fmt"
	"runtime/debug"
	"slices"
	"strings"

	"github.com/blang/semver/v4"
)

// Names of the distributions, as spec.os.distribution takes them.
const (
	Talos      = "talos"
	HeimdallOS = "heimdallos"
)

// Defaults for a new HeimdallOS cluster. HeimdallOS builds no system extensions yet: its
// images run Sidero's kernel, so the official extensions of the siderolabs/extensions
// release built against that kernel load on it.
const (
	// renovate: datasource=github-releases depName=HeimdallOS/heimdall
	DefaultHeimdallOSVersion = "v1.15.0-heimdall.4"
	// DefaultHeimdallOSExtensions is the siderolabs/extensions release built against the
	// pkgs (and so the kernel) DefaultHeimdallOSVersion carries: v1.15.0-11-g5d965ca, as
	// PKGS says in the Makefiles of both. Move the two together, by hand.
	DefaultHeimdallOSExtensions = "v1.15.0"
)

// Distribution is where a Talos distribution's images come from.
type Distribution struct {
	// Name, as spec.os.distribution takes it.
	Name string
	// Title, as people write it.
	Title string
	// Registry holds its imager and installer-base, e.g. ghcr.io/siderolabs.
	Registry string
	// Factory is its Image Factory, without a scheme; empty when it has none.
	Factory string
	// Releases is its GitHub repository, owner/name, for Renovate.
	Releases string
	// Talosctl says that it has an image with talosctl for each version. Without one, we use Talos's.
	Talosctl bool
	// About is a line on it, for whoever picks one.
	About string
	// Version is the one a new cluster gets. Empty is that of the Talos library.
	Version string
	// Extensions is the siderolabs/extensions release that fits Version, for one that builds no extensions of
	// its own. Empty is Version's own.
	Extensions string
	// Architectures are those it has images for. For another one we ask its registry, so this can lag
	// behind (see "Another architecture" in docs/developing.md).
	Architectures []string
}

var all = []Distribution{
	{
		Name: HeimdallOS, Title: "HeimdallOS", Registry: "ghcr.io/heimdallos", Releases: "HeimdallOS/heimdall",
		About:   "HeimdallOS, a community fork of Talos Linux. It has no Image Factory, so we build the installer here",
		Version: DefaultHeimdallOSVersion, Extensions: DefaultHeimdallOSExtensions, Architectures: []string{"amd64"},
	},
	{
		Name: Talos, Title: "Talos Linux", Registry: "ghcr.io/siderolabs", Factory: "factory.talos.dev", Releases: "siderolabs/talos", Talosctl: true,
		About:         "Talos Linux from Sidero Labs, with its Image Factory",
		Architectures: []string{"amd64", "arm64"},
	},
}

// All are the distributions, with the one that thyra init suggests first.
func All() []Distribution { return slices.Clone(all) }

// Architectures are those that Thyra knows, which is every one that a distribution has images for.
func Architectures() []string {
	var out []string

	for _, d := range all {
		for _, a := range d.Architectures {
			if !slices.Contains(out, a) {
				out = append(out, a)
			}
		}
	}

	return out
}

// CheckArch refuses an architecture that Thyra doesn't know.
func CheckArch(arch string) error {
	if known := Architectures(); !slices.Contains(known, arch) {
		return fmt.Errorf("%q has to be either %s", arch, strings.Join(known, " or "))
	}

	return nil
}

// Names lists the distributions, the one that thyra init suggests first.
func Names() []string {
	names := make([]string, 0, len(all))
	for _, d := range all {
		names = append(names, d.Name)
	}

	return names
}

// Get is the named distribution; empty is Talos.
func Get(name string) (Distribution, error) {
	if name == "" {
		name = Talos
	}

	i := slices.IndexFunc(all, func(d Distribution) bool { return d.Name == name })
	if i < 0 {
		return Distribution{}, fmt.Errorf("there's no distribution %q. Pick either %s", name, strings.Join(Names(), " or "))
	}

	return all[i], nil
}

// MustGet is Get for a name already checked, such as a validated Cluster's.
func MustGet(name string) Distribution {
	d, err := Get(name)
	if err != nil {
		panic(err)
	}

	return d
}

// Imager is the imager of a version, which builds boot media and installers.
func (d Distribution) Imager(version string) string { return d.ImagerRepository() + ":" + version }

// ImagerRepository is where the imagers of all its versions are.
func (d Distribution) ImagerRepository() string { return d.Registry + "/imager" }

// InstallerBase is the installer an installer of our own is built from.
func (d Distribution) InstallerBase(version string) string {
	return d.Registry + "/installer-base:" + version
}

// Older reports whether version is an older release than the other. A distribution counts its own
// releases, so v1.15.0-heimdall.3 is neither older nor newer than v1.15.0-rc.0.
func Older(version, other string) bool {
	a, errA := semver.ParseTolerant(version)
	b, errB := semver.ParseTolerant(other)

	if errA != nil || errB != nil {
		return false
	}

	if series(a) != series(b) {
		a.Pre, b.Pre = nil, nil
	}

	return a.LT(b)
}

// series is what a version is counted in, e.g. heimdall. Talos's own is empty.
func series(v semver.Version) string {
	if len(v.Pre) == 0 || slices.Contains([]string{"alpha", "beta", "rc"}, v.Pre[0].VersionStr) {
		return ""
	}

	return v.Pre[0].VersionStr
}

// DefaultVersion is the version a new cluster gets.
func (d Distribution) DefaultVersion() string { return cmp.Or(d.Version, DefaultTalosVersion()) }

// InstallerPath is where the installers that we build go in a registry of our own.
func (d Distribution) InstallerPath() string { return "/" + d.Name + "/installer" }

// HasFactory reports whether the distribution has an Image Factory to install from.
func (d Distribution) HasFactory() bool { return d.Factory != "" }

// DefaultTalosVersion is the Talos version Thyra was built against.
func DefaultTalosVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, d := range info.Deps {
			if d.Path == "github.com/siderolabs/talos/pkg/machinery" && strings.HasPrefix(d.Version, "v") {
				return d.Version
			}
		}
	}

	return "v1.15.0"
}
