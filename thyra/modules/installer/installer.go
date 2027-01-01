// Package installer is the module that builds the installers in the cluster. Flux starts a Job
// for it when the version of Talos or the extensions change in git.
package installer

import (
	"embed"
	"errors"
	"io/fs"
	"path/filepath"

	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/modules"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/workspace"
)

//go:embed files
var files embed.FS

// Name is the module's, and Flag turns it on. SecretName is what the build has of .thyra/.
const (
	Name       = "installer-builder"
	Flag       = "build-in-cluster"
	SecretName = "thyra"
)

// OldName is what Thyra called it until 0.3.0.
const OldName = "talos-installer"

// NameIn is what a repository calls the build: its folder in infrastructure/, and the namespace, the Job,
// and the Flux Kustomization. One with the old name keeps it, since the cluster has all of it already.
// fluxPath is the folder that Flux syncs.
func NameIn(root, fluxPath string) string {
	if workspace.Exists(filepath.Join(root, scaffold.InfrastructurePath(fluxPath, OldName), "job.yaml")) {
		return OldName
	}

	return Name
}

// Job is the build that Flux applies.
func Job(root, fluxPath string) string {
	return scaffold.InfrastructurePath(fluxPath, NameIn(root, fluxPath)) + "/job.yaml"
}

// Machines is the list of machines for the build, which Thyra keeps up to date.
func Machines(root, fluxPath string) string {
	return scaffold.InfrastructurePath(fluxPath, NameIn(root, fluxPath)) + "/machines/kustomization.yaml"
}

// Image is Thyra's own container image.
const Image = "ghcr.io/vehagn/thyra/thyra"

// Key is an entry in the Secret, and the file that it is in the pod.
type Key struct{ Key, Path string }

// The Secret's entries. A Secret's keys can't have a slash. All of them are always there, empty if
// the cluster doesn't need them, so that the Job stays the same.
const DockerConfig = "docker-config.json"

// Keys are those in .thyra/, and SecureBoot those that the imager reads.
var (
	Keys = append([]Key{
		{"context.yaml", workspace.ContextFile},
		{"image-signing-key.pem", workspace.ImageSigningDir + "/" + keys.ImageSigningKey},
		{keys.ImageSigningPub, workspace.ImageSigningDir + "/" + keys.ImageSigningPub},
		{"zot-admin-password", workspace.ZotDir + "/admin-password"},
		{"ca.crt", workspace.CADir + "/" + keys.CACert},
	}, in(workspace.SecureBootDir+"/")...)
	SecureBoot = in("")
)

func in(folder string) []Key {
	out := make([]Key, 0, len(imager.SecureBootFiles))
	for _, f := range imager.SecureBootFiles {
		out = append(out, Key{f, folder + f})
	}

	return out
}

type data struct {
	Image, Version string
	// Imager is the imager's repository, and NodeArch the architecture that it needs if it only has one.
	Imager, NodeArch string
	Keys, SecureBoot []Key
	DockerConfig     string
}

// New is the module. version is the tag of Thyra's image.
func New(version string) *modules.Module {
	content, _ := fs.Sub(files, "files")
	d := &data{Image: Image, Version: version, Keys: Keys, SecureBoot: SecureBoot, DockerConfig: DockerConfig}

	asked := false
	m := &modules.Module{
		Name: Name, Title: "Installer builds", Stage: modules.Addons,
		Flag: Flag,
		Usage: "build the installers for new versions of Talos in the cluster, with Flux. This copies the keys they're signed with to the cluster, " +
			"where others may get hold of them (needs --flux-operator)",
		Files: content, Data: d,
		Summary: func(*modules.Cluster) string { return "in the cluster, which gets a copy of the signing keys" },
	}

	m.Ask = func(ui modules.UI, c *modules.Cluster, again bool) (bool, error) {
		if c.FluxPath == "" || !c.OwnInstaller || !ui.Interactive() {
			return false, nil
		}

		asked = true

		ui.Hint("The machines upgrade Talos from an installer that we build and sign for each version. The cluster can")
		ui.Hint("do that by itself when you change the version in git. It then needs a registry that's always running,")
		ui.Hint("and a copy of the keys in .thyra/ that sign the installer")
		Warn(ui, c.SecureBoot)

		return ui.YesNo("Build new installers in the cluster? (This copies the keys to it)", again && m.On)
	}

	m.Setup = func(ui modules.UI, c *modules.Cluster) error {
		if c.FluxPath == "" {
			return errors.New("--" + Flag + " needs Flux, which starts the builds. Add it with --flux-operator")
		}

		if !c.OwnInstaller {
			return errors.New("--" + Flag + " is for an installer of your own (--secure-boot, --installer, or HeimdallOS), and the Image Factory builds yours")
		}

		// The flag answers the question, though it doesn't say what comes with it.
		if !asked && !c.ClusterBuilds {
			Warn(ui, c.SecureBoot)
		}

		c.ClusterBuilds = true

		// With the old name, all of it is there.
		if m.Files = content; c.Workspace != nil && NameIn(c.Workspace.Root, c.FluxPath) == OldName {
			m.Files = nil
		}

		dist := distro.MustGet(c.Distribution)
		d.Imager, d.NodeArch = dist.ImagerRepository(), ""

		if len(dist.Architectures) == 1 {
			d.NodeArch = dist.Architectures[0]
		}

		return nil
	}

	return m
}

// Warn says what it means that the keys are in the cluster. docs/security.md has the details.
func Warn(ui modules.UI, secureBoot bool) {
	ui.Warn("Everyone who can push to the repository, or who takes over the cluster, can then get hold of the keys")

	if secureBoot {
		ui.Warn("With the keys, they can sign another operating system that your machines start as if it was yours")
		ui.Warn("If they also get hold of a machine, they can read its disks, even if they're encrypted with the TPM")
		ui.Warn("Throwing them out isn't enough. The keys work until you've replaced them in the firmware of every machine")
	} else {
		ui.Warn("With the keys, they can sign and push another installer as if it was yours")
	}

	ui.Warn("If tuppr upgrades Talos, a new version that's pushed is installed without asking you first")
	ui.Hint("Read more in https://github.com/vehagn/thyra/blob/main/docs/security.md#keys-in-the-cluster")
}
