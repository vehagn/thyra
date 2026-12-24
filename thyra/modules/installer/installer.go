// Package installer is the module that builds the installers in the cluster. Flux starts a Job
// for it when the version of Talos or the extensions change in git.
package installer

import (
	"embed"
	"errors"
	"io/fs"

	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/modules"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/workspace"
)

//go:embed files
var files embed.FS

// Name is the module's, and Flag turns it on.
const (
	Name = "talos-installer"
	Flag = "build-in-cluster"
)

// Namespace is where the build runs, and SecretName what it has of .thyra/.
const (
	Namespace  = "talos-installer"
	SecretName = "thyra"
)

// Job and Machines are the files that Flux applies: the build, and the list of machines, which
// Thyra keeps up to date.
var (
	Job      = scaffold.InfrastructurePath(Name) + "/job.yaml"
	Machines = scaffold.InfrastructurePath(Name) + "/machines/kustomization.yaml"
)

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

	return &modules.Module{
		Name: Name, Title: "Installer builds", Stage: modules.Addons,
		Flag:  Flag,
		Usage: "build the installers for new versions of Talos in the cluster, with Flux. The keys they're signed with are copied to a Secret there (needs --flux-operator)",
		Ask: func(ui modules.UI, c *modules.Cluster, again bool) (bool, error) {
			if c.FluxPath == "" || !c.OwnInstaller {
				return false, nil
			}

			ui.Hint("The machines upgrade Talos from an installer that we build for each version. The cluster can do that")
			ui.Hint("by itself when you change the version in git. It then needs a copy of the keys in .thyra/ that sign the")
			ui.Hint("installer, and a registry that's always running")

			return ui.YesNo("Build new installers in the cluster?", again && c.ClusterBuilds)
		},
		Setup: func(_ modules.UI, c *modules.Cluster) error {
			if c.FluxPath == "" {
				return errors.New("--" + Flag + " needs Flux, which starts the builds. Add it with --flux-operator")
			}

			if !c.OwnInstaller {
				return errors.New("--" + Flag + " is for an installer of your own (--secure-boot, --installer, or HeimdallOS), and the Image Factory builds yours")
			}

			c.ClusterBuilds = true

			dist := distro.MustGet(c.Distribution)
			d.Imager, d.NodeArch = dist.ImagerRepository(), ""

			if len(dist.Architectures) == 1 {
				d.NodeArch = dist.Architectures[0]
			}

			return nil
		},
		Summary: func(*modules.Cluster) string { return "in the cluster, for new versions and extensions" },
		Files:   content, Data: d,
	}
}
