// Package scaffold is the starting point of a cluster repository that thyra bootstrap
// (or thyra init) writes: the folder with cluster.yaml and the Talos documents, and what the
// modules add to it (package modules).
//
// The files are templates (package internal/templates). One that comes out empty isn't written.
package scaffold

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/internal/templates"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/scaffold/files"
)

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
	// BootstrapPath is the folder of manifests thyra bootstrap applies once, when
	// Kubernetes answers: Cilium's and Flux's install. Write fills it in.
	BootstrapPath string
	// InfrastructurePath is the folder of what Flux installs, with one for each category and a module in
	// there, e.g. network/cilium. Write fills it in.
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
	// NoControlPlaneWorkloads leaves out controlplane/scheduling.yaml, so control plane nodes
	// keep the NoSchedule taint.
	NoControlPlaneWorkloads bool
}

// Part is what one module adds to the repository.
type Part struct {
	// Name is the module's.
	Name string
	// Files are its files. The folder at the top says where each goes: machineconfig/, bootstrap/, flux/ or
	// infrastructure/. A file that isn't in one of those is only there for the others to include.
	Files fs.FS
	// Data is what its templates have as .Module, next to the Values.
	Data any
}

// places says where the files of a Part go, by the folder they are in. Those for Flux are only
// written if Flux syncs a folder.
func (p Part) places(v Values) map[string]string {
	to := map[string]string{"machineconfig": v.TalosPath, "bootstrap": BootstrapPath(v.TalosPath)}

	if v.FluxPath != "" {
		to["flux"], to["infrastructure"] = v.FluxPath, InfrastructurePath(v.FluxPath)
	}

	return to
}

// InfrastructurePath is the folder of what Flux installs: infrastructure/ beside clusters/, if the
// folder that Flux syncs is in one, and otherwise at the repository's root.
func InfrastructurePath(fluxPath string) string {
	root := "."
	if clusters := path.Dir(path.Clean(fluxPath)); path.Base(clusters) == "clusters" {
		root = path.Dir(clusters)
	}

	return path.Join(root, "infrastructure")
}

// BootstrapPath is the folder, from the repository's root, of what thyra bootstrap applies to a new
// cluster once Kubernetes answers. It's beside that one, as cluster.yaml is.
func BootstrapPath(talosPath string) string {
	return path.Join(path.Dir(path.Clean(filepath.ToSlash(talosPath))), "bootstrap")
}

// withDefaults fills in what's left out, and what follows from the distribution.
func (v Values) withDefaults() (Values, error) {
	d, err := distro.Get(v.Distribution)
	if err != nil {
		return v, err
	}

	v.DistributionTitle, v.Releases, v.HasFactory = d.Title, d.Releases, d.HasFactory()

	if d.Name == distro.Talos {
		v.Distribution = "" // the default: cluster.yaml doesn't say it
	}

	v.KubernetesVersion = cmp.Or(v.KubernetesVersion, render.DefaultKubernetesVersion())
	v.InstallDisk = cmp.Or(v.InstallDisk, DefaultInstallDisk)

	if len(v.NTPServers) == 0 {
		v.NTPServers = []string{DefaultNTP}
	}

	return v, nil
}

// withPaths fills in the folders that follow from the others.
func (v Values) withPaths() Values {
	v.ClusterFile = render.ClusterPath(v.TalosPath)
	v.BootstrapPath, v.InfrastructurePath = BootstrapPath(v.TalosPath), InfrastructurePath(v.FluxPath)

	return v
}

// Write writes the scaffold into the checkout root: machineconfig/ under v.TalosPath, and what
// the parts have. A file that exists is left as it is. It returns the files it wrote, relative
// to root.
func Write(root string, v Values, parts ...Part) ([]string, error) {
	if v.TalosPath == "" {
		return nil, errors.New("scaffold: no TalosPath")
	}

	v, err := v.withDefaults()
	if err != nil {
		return nil, fmt.Errorf("scaffold: %w", err)
	}

	r := repository{root: root, values: v.withPaths()}

	if err := r.writeCluster(); err != nil {
		return r.written, err
	}

	return r.written, r.writeParts(parts)
}

// WriteParts writes only what the parts have, for a cluster that's there already. It returns the
// files it wrote, relative to root.
func WriteParts(root string, v Values, parts ...Part) ([]string, error) {
	r := repository{root: root, values: v.withPaths()}
	err := r.writeParts(parts)

	return r.written, err
}

// repository is where the files go.
type repository struct {
	root   string
	values Values
	// written are the files that weren't there before, relative to root.
	written []string
}

// writeCluster writes cluster.yaml and machineconfig/.
func (r *repository) writeCluster() error {
	return r.fill(files.FS, "machineconfig", nil, func(rel string) string {
		if rel == render.ClusterFile {
			return r.values.ClusterFile
		}

		return path.Join(r.values.TalosPath, rel)
	})
}

// writeParts writes what the parts have, and adds it to the list of what Flux applies.
func (r *repository) writeParts(parts []Part) error {
	// Flux goes by a list if there is one, so a list that leaves out your own manifests stops those.
	noList := false

	if r.values.FluxPath != "" {
		var err error
		if noList, err = onlyManifests(r.root, r.values.FluxPath); err != nil {
			return err
		}
	}

	var synced []string

	for _, p := range parts {
		found, err := r.writePart(p, noList)
		if err != nil {
			return fmt.Errorf("%s: %w", p.Name, err)
		}

		synced = append(synced, found...)
	}

	list, err := AddResources(r.root, r.values.FluxPath, synced...)
	if list != "" && !slices.Contains(r.written, list) {
		r.written = append(r.written, list)
	}

	return err
}

// writePart writes a part's files, without its list of what Flux applies if noList. It returns those
// that the list has to name, in the order they're needed.
func (r *repository) writePart(p Part, noList bool) (synced []string, err error) {
	to := p.places(r.values)

	for _, folder := range sortedFolders(p.Files) {
		dest, ok := to[folder]
		if !ok {
			continue
		}

		if folder == "bootstrap" { // with a README that says what the folder is
			if err := r.fill(files.FS, folder, nil, func(rel string) string { return path.Join(dest, rel) }); err != nil {
				return nil, err
			}
		}

		before := len(r.written)

		if err := r.fill(p.Files, folder, p.Data, func(rel string) string {
			if folder == "flux" && rel == listName && noList {
				return ""
			}

			return path.Join(dest, rel)
		}); err != nil {
			return nil, err
		}

		for _, f := range r.written[before:] {
			if folder == "flux" || folder == "infrastructure" && path.Base(f) == FluxKustomization {
				synced = append(synced, f)
			}
		}
	}

	// What's in config/ needs what's in controller/, so that's first in the list too.
	slices.SortStableFunc(synced, func(a, b string) int { return cmp.Compare(inController(a), inController(b)) })

	return synced, nil
}

// fill writes the files in a folder with their templates filled in, unless they're there already.
// to says where each goes, by its path in the folder, or is empty for one to leave out.
func (r *repository) fill(from fs.FS, folder string, module any, to func(rel string) string) error {
	return walk(from, folder, r.values, module, func(rel string, data []byte) error {
		dest := to(rel)
		if dest == "" {
			return nil
		}

		ok, err := writeNew(filepath.Join(r.root, filepath.FromSlash(dest)), data)
		if ok {
			r.written = append(r.written, dest)
		}

		return err
	})
}

// walk hands each file in a folder to do, by its path in there, with its template filled in.
func walk(from fs.FS, folder string, v Values, module any, do func(rel string, data []byte) error) error {
	return fs.WalkDir(from, folder, func(file string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}

		content, err := templates.Fill(from, file, struct {
			Values

			Module any
		}{v, module})
		if err != nil {
			return err
		}

		if strings.HasSuffix(file, templates.Suffix) && len(bytes.TrimSpace(content)) == 0 {
			return nil
		}

		return do(strings.TrimSuffix(strings.TrimPrefix(file, folder+"/"), templates.Suffix), content)
	})
}

// inController is 0 for a file in a folder called controller, and 1 for others.
func inController(file string) int {
	if path.Base(path.Dir(file)) == "controller" {
		return 0
	}

	return 1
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
				out = append(out, path.Join(dest, strings.TrimSuffix(strings.TrimPrefix(file, folder), templates.Suffix)))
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
