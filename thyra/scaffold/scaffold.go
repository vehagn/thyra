// Package scaffold is the starting point of a cluster repository that thyra bootstrap
// (or thyra init) writes: the folder with cluster.yaml and the Talos documents, and,
// with Flux, the Flux Operator's documents and the folder Flux syncs.
//
// Files ending in .tmpl are text/template with [[ ]] delimiters, so that Thyra's own
// ${VARIABLES} and Go templates in the documents pass through.
package scaffold

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"text/template"

	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/render"
)

//go:embed files
var files embed.FS

// TupprChartVersion is the tuppr Helm chart the Flux documents install.
// renovate: datasource=docker depName=ghcr.io/home-operations/charts/tuppr
const TupprChartVersion = "0.5.16"

// TupprPath is the folder Flux applies tuppr from, by default.
const TupprPath = "infrastructure/tuppr"

// FluxOperatorVersion is the Flux Operator release the Talos documents install.
// renovate: datasource=github-releases depName=controlplaneio-fluxcd/flux-operator
const FluxOperatorVersion = "v0.65.0"

// CiliumVersion and CiliumCLIVersion are what the Cilium install Job installs, and with.
// renovate: datasource=github-releases depName=cilium/cilium
const CiliumVersion = "v1.20.6"

// renovate: datasource=github-releases depName=cilium/cilium-cli
const CiliumCLIVersion = "v0.20.3"

// Values fill in the templates.
type Values struct {
	// Name is the cluster's name.
	Name string
	// Endpoint is the Kubernetes API; empty until the first machine enrols.
	Endpoint     string
	TalosVersion string
	// KubernetesVersion, with a v: written into cluster.yaml, so that it doesn't move with
	// Thyra's releases. Default: the one Thyra's Talos library ships.
	KubernetesVersion string
	Arch              string
	// EnrolmentURL is where machines reach Thyra from their boot media.
	EnrolmentURL string
	Installer    string
	SecureBoot   bool
	// Distribution is spec.talos.distribution; empty or talos writes none.
	Distribution string
	// DistributionTitle, Releases (owner/name on GitHub, for Renovate) and HasFactory
	// describe it: Write fills them in.
	DistributionTitle string
	Releases          string
	HasFactory        bool
	// ExtensionsVersion is spec.talos.extensionsVersion; empty writes none.
	ExtensionsVersion string
	// TalosPath is the folder in the repository with cluster.yaml.
	TalosPath string
	// Flux, when set, adds the Flux Operator and a FluxInstance.
	Flux *Flux
	// Cilium, when set, makes Cilium the CNI in place of Flannel and kube-proxy, installed
	// by a Job Talos applies when the cluster starts.
	Cilium *Cilium
	// Tuppr, when set, grants tuppr the Talos API, and with Flux installs it with a
	// TalosUpgrade and a KubernetesUpgrade.
	Tuppr *Tuppr
}

// Cilium is the Cilium install Job's versions.
type Cilium struct {
	Version, CLIVersion string
}

// Tuppr is tuppr's install (github.com/home-operations/tuppr), which upgrades Talos and
// Kubernetes.
type Tuppr struct {
	ChartVersion string
	// Path is the folder Flux applies tuppr from: controller/ and upgrades/.
	Path string
}

// Flux is the FluxInstance's sync.
type Flux struct {
	OperatorVersion string
	// URL Flux fetches the repository from.
	URL    string
	Branch string
	// Path Flux syncs, e.g. clusters/<name>.
	Path string
	// PullSecret names the Secret in flux-system with read access to a private repository.
	PullSecret string
}

// Write writes the scaffold into the checkout root: talos/ under v.TalosPath and, with
// Flux, flux/clusters/ under v.Flux.Path. With tuppr, its Talos API access, and with
// Flux too, tuppr/clusters/ under v.Flux.Path and tuppr/infrastructure/ under v.Tuppr.Path. A file that exists is left as it is. It
// returns the files it wrote, relative to root.
func Write(root string, v Values) ([]string, error) {
	if v.TalosPath == "" {
		return nil, errors.New("scaffold: no TalosPath")
	}

	if v.KubernetesVersion == "" {
		v.KubernetesVersion = render.DefaultKubernetesVersion()
	}

	d, err := distro.Get(v.Distribution)
	if err != nil {
		return nil, fmt.Errorf("scaffold: %w", err)
	}

	if v.Distribution == distro.Talos {
		v.Distribution = "" // the default: cluster.yaml doesn't say it
	}

	v.DistributionTitle, v.Releases, v.HasFactory = d.Title, d.Releases, d.HasFactory()

	trees := map[string]string{"files/talos": v.TalosPath}

	if v.Flux != nil {
		if v.Flux.OperatorVersion == "" {
			v.Flux.OperatorVersion = FluxOperatorVersion
		}

		trees["files/flux/talos"] = v.TalosPath
		trees["files/flux/clusters"] = v.Flux.Path
	}

	if v.Cilium != nil {
		if v.Cilium.Version == "" {
			v.Cilium.Version = CiliumVersion
		}

		if v.Cilium.CLIVersion == "" {
			v.Cilium.CLIVersion = CiliumCLIVersion
		}

		trees["files/cilium/talos"] = v.TalosPath
	}

	if v.Tuppr != nil {
		if v.Tuppr.ChartVersion == "" {
			v.Tuppr.ChartVersion = TupprChartVersion
		}

		if v.Tuppr.Path == "" {
			v.Tuppr.Path = TupprPath
		}

		trees["files/tuppr/talos"] = v.TalosPath

		if v.Flux != nil {
			trees["files/tuppr/clusters"] = v.Flux.Path
			trees["files/tuppr/infrastructure"] = v.Tuppr.Path
		}
	}

	var written []string

	for _, src := range []string{"files/talos", "files/cilium/talos", "files/flux/talos", "files/flux/clusters",
		"files/tuppr/talos", "files/tuppr/clusters", "files/tuppr/infrastructure"} {
		dest, ok := trees[src]
		if !ok {
			continue
		}

		err := fs.WalkDir(files, src, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}

			rel := strings.TrimPrefix(p, src+"/")
			out := path.Join(dest, strings.TrimSuffix(rel, ".tmpl"))

			data, err := files.ReadFile(p)
			if err != nil {
				return err
			}

			if strings.HasSuffix(p, ".tmpl") {
				if data, err = execute(p, data, v); err != nil {
					return err
				}
			}

			ok, err := writeNew(filepath.Join(root, filepath.FromSlash(out)), data)
			if ok {
				written = append(written, out)
			}

			return err
		})
		if err != nil {
			return written, err
		}
	}

	return written, nil
}

func execute(name string, data []byte, v Values) ([]byte, error) {
	t, err := template.New(name).Delims("[[", "]]").Option("missingkey=error").Parse(string(data))
	if err != nil {
		return nil, err
	}

	var b bytes.Buffer
	if err := t.Execute(&b, v); err != nil {
		return nil, fmt.Errorf("scaffold %s: %w", name, err)
	}

	return b.Bytes(), nil
}

// writeNew writes a file unless it exists, and reports whether it wrote it.
func writeNew(file string, data []byte) (bool, error) {
	if _, err := os.Lstat(file); err == nil {
		return false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}

	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return false, err
	}

	return true, os.WriteFile(file, data, 0o644)
}
