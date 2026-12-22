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
	"strconv"
	"strings"
	"text/template"

	"go.yaml.in/yaml/v4"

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

// DefaultNTP is the NTP server common/time.yaml names when Values names none.
const DefaultNTP = "time.cloudflare.com"

// DefaultInstallDisk is common/install.yaml's disk selector when Values has none.
const DefaultInstallDisk = `disk.transport == "nvme"`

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
	// BootstrapPath is the folder of manifests thyra bootstrap applies once, when
	// Kubernetes answers: Cilium's and Flux's install. Write fills it in.
	BootstrapPath string
	// Flux, when set, adds the Flux Operator and a FluxInstance.
	Flux *Flux
	// Cilium, when set, makes Cilium the CNI in place of Flannel and kube-proxy, installed
	// by a Job in BootstrapPath.
	Cilium *Cilium
	// NTPServers go in common/time.yaml; none is DefaultNTP.
	NTPServers []string
	// InstallDisk is common/install.yaml's CEL disk selector; empty is DefaultInstallDisk.
	InstallDisk string
	// StaticAddresses writes spec.network.addresses: static, so that enrolment asks each
	// machine's address and writes it into its Machine.
	StaticAddresses bool
	// NoControlPlaneWorkloads leaves out controlplane/scheduling.yaml, so control planes
	// keep the NoSchedule taint.
	NoControlPlaneWorkloads bool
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
	// Instance is the FluxInstance document: Write fills it in.
	Instance string
}

// BootstrapPath is the folder, from the repository's root, of what thyra bootstrap
// applies to a new cluster once Kubernetes answers.
const BootstrapPath = "bootstrap"

// Write writes the scaffold into the checkout root: machineconfig/ under v.TalosPath; with Cilium
// its controlplane/cni.yaml there and its install in bootstrap/; with Flux its install in
// bootstrap/ and flux/clusters/ under v.Flux.Path. With tuppr, its Talos API access, and
// with Flux too, tuppr/clusters/ under v.Flux.Path and tuppr/infrastructure/ under
// v.Tuppr.Path. A file that exists is left as it is. It returns the files it wrote,
// relative to root.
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

	v.BootstrapPath = BootstrapPath

	if len(v.NTPServers) == 0 {
		v.NTPServers = []string{DefaultNTP}
	}

	if v.InstallDisk == "" {
		v.InstallDisk = DefaultInstallDisk
	}

	trees := map[string]string{"files/machineconfig": v.TalosPath}

	if v.Flux != nil {
		if v.Flux.OperatorVersion == "" {
			v.Flux.OperatorVersion = FluxOperatorVersion
		}

		// The Job that starts Flux carries a copy of the FluxInstance Flux then keeps.
		const instance = "files/flux/clusters/flux-system/flux-instance.yaml.tmpl"

		data, err := files.ReadFile(instance)
		if err != nil {
			return nil, err
		}

		if data, err = execute(instance, data, v); err != nil {
			return nil, err
		}

		v.Flux.Instance = string(data)

		trees["files/flux/bootstrap"] = BootstrapPath
		trees["files/flux/clusters"] = v.Flux.Path
		trees["files/bootstrap"] = BootstrapPath
	}

	if v.Cilium != nil {
		if v.Cilium.Version == "" {
			v.Cilium.Version = CiliumVersion
		}

		if v.Cilium.CLIVersion == "" {
			v.Cilium.CLIVersion = CiliumCLIVersion
		}

		trees["files/cilium/machineconfig"] = v.TalosPath
		trees["files/cilium/bootstrap"] = BootstrapPath
		trees["files/bootstrap"] = BootstrapPath
	}

	if v.Tuppr != nil {
		if v.Tuppr.ChartVersion == "" {
			v.Tuppr.ChartVersion = TupprChartVersion
		}

		if v.Tuppr.Path == "" {
			v.Tuppr.Path = TupprPath
		}

		trees["files/tuppr/machineconfig"] = v.TalosPath

		if v.Flux != nil {
			trees["files/tuppr/clusters"] = v.Flux.Path
			trees["files/tuppr/infrastructure"] = v.Tuppr.Path
		}
	}

	var written []string

	for _, src := range []string{"files/machineconfig", "files/cilium/machineconfig", "files/bootstrap", "files/cilium/bootstrap",
		"files/flux/bootstrap", "files/flux/clusters",
		"files/tuppr/machineconfig", "files/tuppr/clusters", "files/tuppr/infrastructure"} {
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

			if v.NoControlPlaneWorkloads && src == "files/machineconfig" && rel == "controlplane/scheduling.yaml" {
				return nil
			}

			data, err := files.ReadFile(p)
			if err != nil {
				return err
			}

			if strings.HasSuffix(p, ".tmpl") {
				if data, err = execute(p, data, v); err != nil {
					return err
				}
			}

			if src == "files/machineconfig" {
				if data, err = machineDefaults(rel, data, v); err != nil {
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

// FluxFiles are the files Write makes for Flux to apply: those in the folder it syncs, and
// tuppr's.
func FluxFiles(syncPath string) []string {
	var out []string

	for _, tree := range [][2]string{
		{"files/flux/clusters", syncPath}, {"files/tuppr/clusters", syncPath}, {"files/tuppr/infrastructure", TupprPath},
	} {
		_ = fs.WalkDir(files, tree[0], func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				out = append(out, path.Join(tree[1], strings.TrimSuffix(strings.TrimPrefix(p, tree[0]), ".tmpl")))
			}

			return err
		})
	}

	return out
}

// The lines of common/ that hold what init asks with --advanced. The files stay plain
// YAML, so that tests and the lab take them as they are; Write swaps these lines.
const (
	ntpLine  = "    - " + DefaultNTP + "\n"
	diskLine = "    match: " + DefaultInstallDisk + "\n"
)

// machineDefaults puts v's NTP servers and install disk into common/.
func machineDefaults(rel string, data []byte, v Values) ([]byte, error) {
	swap := func(line, with string) ([]byte, error) {
		if !bytes.Contains(data, []byte(line)) {
			return nil, fmt.Errorf("scaffold %s: no line %q to put the setting in", rel, strings.TrimSpace(line))
		}

		return bytes.Replace(data, []byte(line), []byte(with), 1), nil
	}

	switch rel {
	case "common/time.yaml":
		var b strings.Builder
		for _, server := range v.NTPServers {
			b.WriteString("    - " + yamlScalar(server) + "\n")
		}

		return swap(ntpLine, b.String())
	case "common/install.yaml":
		return swap(diskLine, "    match: "+yamlScalar(v.InstallDisk)+"\n")
	}

	return data, nil
}

// yamlScalar writes s as a YAML scalar: quoted when it must be.
func yamlScalar(s string) string {
	out, err := yaml.Marshal(s)
	if err != nil {
		return strconv.Quote(s)
	}

	return strings.TrimSuffix(string(out), "\n")
}

func execute(name string, data []byte, v Values) ([]byte, error) {
	t, err := template.New(name).Delims("[[", "]]").Option("missingkey=error").Funcs(template.FuncMap{
		"indent": func(n int, s string) string {
			pad := strings.Repeat(" ", n)

			return pad + strings.ReplaceAll(strings.TrimRight(s, "\n"), "\n", "\n"+pad)
		},
	}).Parse(string(data))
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
