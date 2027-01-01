// Package scaffold is the starting point of a cluster repository that thyra bootstrap
// (or thyra init) writes: the folder with cluster.yaml and the Talos documents, and what the
// modules add to it (package modules).
//
// Files ending in .tmpl are text/template with [[ ]] delimiters, so that Thyra's own
// ${VARIABLES} and Go templates in the documents pass through. One that comes out empty isn't
// written.
package scaffold

import (
	"bytes"
	"cmp"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/template"

	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/render"
)

//go:embed files
var files embed.FS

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
	// Arch is the machines' architecture. cluster.yaml only says so if it isn't amd64.
	Arch string
	// EnrolmentURL is where machines reach Thyra from their boot media.
	EnrolmentURL string
	Installer    string
	SecureBoot   bool
	// EncryptDisks writes common/encryption.yaml.
	EncryptDisks bool
	// Distribution is spec.os.distribution; empty or talos writes none.
	Distribution string
	// DistributionTitle, Releases (owner/name on GitHub, for Renovate) and HasFactory
	// describe it: Write fills them in.
	DistributionTitle string
	Releases          string
	HasFactory        bool
	// ExtensionsVersion is spec.os.extensionsVersion; empty writes none.
	ExtensionsVersion string
	// TalosPath is the folder in the repository with the Talos documents.
	TalosPath string
	// ClusterFile is cluster.yaml, by its path in the repository. Write fills it in.
	ClusterFile string
	// OSField is where cluster.yaml says what the machines run: spec.os, or spec.talos in an older one.
	// Write fills it in.
	OSField string
	// BootstrapPath is the folder of manifests thyra bootstrap applies once, when
	// Kubernetes answers: Cilium's and Flux's install. Write fills it in.
	BootstrapPath string
	// InfrastructurePath is the folder that has one for each module that Flux applies from there.
	// Write fills it in.
	InfrastructurePath string
	// FluxPath is the folder that Flux syncs, e.g. clusters/<name>. Empty without Flux.
	FluxPath string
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
}

// Part is what one module adds to the repository.
type Part struct {
	// Name is the module's, and of its folder in infrastructure/.
	Name string
	// Files are its files. The folder at the top says where each goes: machineconfig/, bootstrap/, flux/ or
	// infrastructure/.
	Files fs.FS
	// Data is what its templates have as .Module, next to the Values.
	Data any
}

// places says where the files of a Part go, by the folder they are in. Those for Flux are only
// written if Flux syncs a folder.
func (p Part) places(v Values) map[string]string {
	to := map[string]string{"machineconfig": v.TalosPath, "bootstrap": BootstrapPath(v.TalosPath)}

	if v.FluxPath != "" {
		to["flux"], to["infrastructure"] = v.FluxPath, InfrastructurePath(v.FluxPath, p.Name)
	}

	return to
}

// InfrastructurePath is the folder that Flux applies a module from: infrastructure/ beside
// clusters/, if the folder that Flux syncs is in one, and otherwise at the repository's root.
func InfrastructurePath(fluxPath, module string) string {
	root := "."
	if clusters := path.Dir(path.Clean(fluxPath)); path.Base(clusters) == "clusters" {
		root = path.Dir(clusters)
	}

	return path.Join(root, "infrastructure", module)
}

// BootstrapPath is the folder, from the repository's root, of what thyra bootstrap applies to a new
// cluster once Kubernetes answers. It's beside that one, as cluster.yaml is.
func BootstrapPath(talosPath string) string {
	return path.Join(path.Dir(path.Clean(filepath.ToSlash(talosPath))), "bootstrap")
}

// withPaths fills in the folders that follow from the others.
func (v Values) withPaths(root string) Values {
	v.ClusterFile = render.ClusterPath(root, v.TalosPath)
	v.OSField = "spec." + render.OSKey(filepath.Join(root, filepath.FromSlash(v.ClusterFile)))
	v.BootstrapPath, v.InfrastructurePath = BootstrapPath(v.TalosPath), InfrastructurePath(v.FluxPath, "")

	return v
}

// Write writes the scaffold into the checkout root: machineconfig/ under v.TalosPath, and what
// the parts have. A file that exists is left as it is. It returns the files it wrote, relative
// to root.
func Write(root string, v Values, parts ...Part) ([]string, error) {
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

	v = v.withPaths(root)

	if len(v.NTPServers) == 0 {
		v.NTPServers = []string{DefaultNTP}
	}

	if v.InstallDisk == "" {
		v.InstallDisk = DefaultInstallDisk
	}

	var written []string

	write := writer(root, &written)

	core, err := fs.Sub(files, "files")
	if err != nil {
		return nil, err
	}

	err = walk(core, "machineconfig", v, nil, func(rel string, data []byte) error {
		if v.NoControlPlaneWorkloads && rel == "controlplane/scheduling.yaml" {
			return nil
		}

		if data, err = machineDefaults(rel, data, v); err != nil {
			return err
		}

		if rel == render.ClusterFile {
			return write(v.ClusterFile, data)
		}

		return write(path.Join(v.TalosPath, rel), data)
	})
	if err != nil {
		return written, err
	}

	more, err := writeParts(root, v, parts, core)

	return append(written, more...), err
}

// WriteParts writes only what the parts have, for a cluster that's there already. It returns the
// files it wrote, relative to root.
func WriteParts(root string, v Values, parts ...Part) ([]string, error) {
	core, err := fs.Sub(files, "files")
	if err != nil {
		return nil, err
	}

	return writeParts(root, v.withPaths(root), parts, core)
}

func writeParts(root string, v Values, parts []Part, core fs.FS) ([]string, error) {
	var written []string

	write := writer(root, &written)

	explained := false

	applied, err := fluxKustomizations(root, v)
	if err != nil {
		return nil, err
	}

	// Flux goes by a list if there is one, so a list that leaves out your own manifests stops those.
	noList := false
	if v.FluxPath != "" {
		if noList, err = onlyManifests(root, v.FluxPath); err != nil {
			return nil, err
		}
	}

	var synced []string

	for _, p := range parts {
		to := p.places(v)

		for _, folder := range sortedFolders(p.Files) {
			dest, ok := to[folder]
			if !ok {
				continue
			}

			if folder == "bootstrap" && !explained {
				explained = true

				if err := walk(core, folder, v, nil, func(rel string, data []byte) error {
					return write(path.Join(dest, rel), data)
				}); err != nil {
					return written, err
				}
			}

			before := len(written)

			skip := map[string]bool{path.Join(v.FluxPath, listName): folder == "flux" && noList}

			if folder == "infrastructure" {
				if err := applied.skip(root, dest, p, v, skip); err != nil {
					return written, fmt.Errorf("%s: %w", p.Name, err)
				}
			}

			if err := walk(p.Files, folder, v, p.Data, func(rel string, data []byte) error {
				if skip[path.Join(dest, rel)] {
					return nil
				}

				return write(path.Join(dest, rel), data)
			}); err != nil {
				return written, fmt.Errorf("%s: %w", p.Name, err)
			}

			listed := len(synced)

			for _, f := range written[before:] {
				if folder == "flux" || folder == "infrastructure" && path.Base(f) == FluxKustomization {
					synced = append(synced, f)
				}
			}

			// What's in config/ needs what's in controller/, so that's first in the list too.
			slices.SortStableFunc(synced[listed:], func(a, b string) int {
				return cmp.Compare(inController(a), inController(b))
			})
		}
	}

	list, err := AddResources(root, v.FluxPath, synced...)
	if list != "" && !slices.Contains(written, list) {
		written = append(written, list)
	}

	return written, err
}

// inController is 0 for a file in a folder called controller, and 1 for others.
func inController(file string) int {
	if path.Base(path.Dir(file)) == "controller" {
		return 0
	}

	return 1
}

// writer writes files that aren't there yet, and lists them in written.
func writer(root string, written *[]string) func(file string, data []byte) error {
	return func(file string, data []byte) error {
		ok, err := writeNew(filepath.Join(root, filepath.FromSlash(file)), data)
		if ok {
			*written = append(*written, file)
		}

		return err
	}
}

// Paths are the files that Write makes for a part, relative to the checkout root.
func (p Part) Paths(v Values) []string {
	var out []string

	to := p.places(v)

	for _, folder := range sortedFolders(p.Files) {
		dest, ok := to[folder]
		if !ok {
			continue
		}

		_ = fs.WalkDir(p.Files, folder, func(file string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				out = append(out, path.Join(dest, strings.TrimSuffix(strings.TrimPrefix(file, folder), ".tmpl")))
			}

			return err
		})
	}

	return out
}

// sortedFolders are the folders at the top of a part's files.
func sortedFolders(files fs.FS) []string {
	if files == nil {
		return nil
	}

	entries, _ := fs.ReadDir(files, ".")

	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}

	return out
}

// walk hands each file in a folder to do, by its path in there, with its template filled in.
func walk(files fs.FS, folder string, v Values, data any, do func(rel string, data []byte) error) error {
	return fs.WalkDir(files, folder, func(file string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}

		content, err := fill(files, file, v, data)
		if err != nil {
			return err
		}

		if strings.HasSuffix(file, ".tmpl") && len(bytes.TrimSpace(content)) == 0 {
			return nil
		}

		return do(strings.TrimSuffix(strings.TrimPrefix(file, folder+"/"), ".tmpl"), content)
	})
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

// fill is a file with its template filled in.
func fill(files fs.FS, file string, v Values, module any) ([]byte, error) {
	data, err := fs.ReadFile(files, file)
	if err != nil || !strings.HasSuffix(file, ".tmpl") {
		return data, err
	}

	t, err := template.New(file).Delims("[[", "]]").Option("missingkey=error").Funcs(template.FuncMap{
		"indent": func(n int, s string) string {
			pad := strings.Repeat(" ", n)

			return pad + strings.ReplaceAll(strings.TrimRight(s, "\n"), "\n", "\n"+pad)
		},
		// rel is the way to a folder in the repository from another one.
		"rel": func(from, to string) (string, error) {
			out, err := filepath.Rel(filepath.FromSlash(from), filepath.FromSlash(to))

			return filepath.ToSlash(out), err
		},
		// include is another of the module's files, filled in the same way.
		"include": func(other string) (string, error) {
			data, err := fill(files, other, v, module)

			return string(data), err
		},
	}).Parse(string(data))
	if err != nil {
		return nil, err
	}

	var b bytes.Buffer
	if err := t.Execute(&b, struct {
		Values
		Module any
	}{v, module}); err != nil {
		return nil, fmt.Errorf("scaffold %s: %w", file, err)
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
