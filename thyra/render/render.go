// Package render turns the folder Thyra follows into one machine config per machine.
//
// Thyra's server, the `thyra render` CLI on a workstation and the CI check all use this
// package, so they always agree on what a machine's config is.
//
// A machine's config is the v1alpha1 document generated from the cluster's secrets bundle,
// with the documents of its folders merged on top in order: common/, a HostnameConfig
// with its name, <role>/, classes/<class>/ for each class the Machine lists (in its
// order), then the Machine's own spec.patches.
//
// Every file there is a plain Talos document; one of Thyra's own (thyroros.dev) is an
// error. ${UPPER_CASE} names in them are filled in from Vars (Inventory.Vars), and a name
// that isn't there is an error; Talos's own ${uuid}-style placeholders are lower case and
// left alone.
package render

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	clientconfig "github.com/siderolabs/talos/pkg/machinery/client/config"
	"github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/bundle"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/configpatcher"
	"github.com/siderolabs/talos/pkg/machinery/config/encoder"
	"github.com/siderolabs/talos/pkg/machinery/config/generate"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/config/machine"
	"github.com/siderolabs/talos/pkg/machinery/config/validation"
	"github.com/siderolabs/talos/pkg/machinery/constants"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
)

var varPattern = regexp.MustCompile(`\$\{([A-Z][A-Z0-9_]*)\}`)

// Renderer renders configs from one folder with one secrets bundle.
type Renderer struct {
	Dir          string
	TalosVersion string // e.g. v1.15.0; sets the config version contract
	Secrets      *secrets.Bundle
	Vars         map[string]string
	// SecretDocs come with the secrets, from outside git (ParseSecretDocuments): every
	// machine gets them, last.
	SecretDocs []Document
}

// Document is one more config document, from a file or generated.
type Document struct {
	Name string // for error messages
	Data []byte
}

// Result is a rendered, validated machine config.
type Result struct {
	Config      []byte
	TalosConfig *clientconfig.Config
}

// Machine renders a cluster node's config, with its own schematic's vars if it has
// extensions of its own.
func (r *Renderer) Machine(cluster Cluster, m Machine) (*Result, error) {
	if r.Vars != nil {
		if vars := MachineVars(r.Vars, m); !maps.Equal(vars, r.Vars) {
			own := *r
			own.Vars = vars
			r = &own
		}
	}

	contract, err := ParseContract(r.TalosVersion)
	if err != nil {
		return nil, err
	}

	common, err := r.folderDocs("common")
	if err != nil {
		return nil, err
	}

	role, err := r.folderDocs(m.Role)
	if err != nil {
		return nil, err
	}

	var classes []Document

	for _, c := range m.Classes {
		docs, err := r.folderDocs(filepath.Join(ClassesFolder, c))
		if err != nil {
			return nil, err
		}

		classes = append(classes, docs...)
	}

	own, err := checkPatches(m.Patches)
	if err != nil {
		return nil, err
	}

	// The hostname is the Machine's name, so a node folder doesn't have to repeat it.
	hostname := Document{Name: "hostname", Data: []byte("apiVersion: v1alpha1\nkind: HostnameConfig\nhostname: " + m.Name + "\n")}
	docs := slices.Concat(common, []Document{hostname}, role, classes, own, r.SecretDocs)

	machineType := machine.TypeWorker
	if m.Role == RoleControlPlane {
		machineType = machine.TypeControlPlane
	}

	return r.render(cluster.Name, cluster.Endpoint, cluster.KubernetesVersion, machineType, contract, docs)
}

// ParseContract is the config version contract for a Talos version such as v1.15.0.
func ParseContract(talosVersion string) (*config.VersionContract, error) {
	contract, err := config.ParseContractFromVersion(talosVersion)
	if err != nil {
		return nil, fmt.Errorf("talos version %q: %w", talosVersion, err)
	}

	return contract, nil
}

// ThrowawaySecrets is a fresh secrets bundle, for checks, and for a machine to wait with
// (Waiting); never for a cluster. The key for service accounts isn't RSA as in a real one, since
// that takes a second to make, and nobody gets to use it.
func ThrowawaySecrets(talosVersion string) (*secrets.Bundle, error) {
	contract, err := ParseContract(talosVersion)
	if err != nil {
		return nil, err
	}

	return secrets.NewBundle(secrets.NewClock(), contract, secrets.WithECDSAServiceAccountKey())
}

// ReadDocuments reads each file as one Document named after its path. One that says nothing but
// comments counts as not there.
func ReadDocuments(paths ...string) ([]Document, error) {
	docs := make([]Document, 0, len(paths))

	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}

		if tm, err := v1alpha1.Peek(data); err == nil {
			where := ClusterFile + " or " + MachinesFolder + "/"

			if tm.Kind == v1alpha1.KindClass {
				if where = ClassesFolder + "/<class>/" + ClassFile; filepath.Base(p) == ClassFile && filepath.Base(filepath.Dir(filepath.Dir(p))) == ClassesFolder {
					continue // part of the inventory
				}
			}

			return nil, fmt.Errorf("%s: %s %s belongs in %s, not with the Talos documents", p, tm.APIVersion, tm.Kind, where)
		}

		if !OnlyComments(data) {
			docs = append(docs, Document{Name: p, Data: data})
		}
	}

	return docs, nil
}

var notComment = regexp.MustCompile(`(?m)^\s*[^#\s].*$`)

// OnlyComments reports whether a file says nothing but comments, as one that is still to be
// filled in does. An empty file doesn't: that is a mistake.
func OnlyComments(data []byte) bool {
	return len(bytes.TrimSpace(data)) > 0 && !notComment.Match(data)
}

// checkPatches refuses one of Thyra's own documents among a Machine's patches.
func checkPatches(docs []Document) ([]Document, error) {
	for _, d := range docs {
		if tm, err := v1alpha1.Peek(d.Data); err == nil {
			return nil, fmt.Errorf("%s: %s %s is not a Talos document", d.Name, tm.APIVersion, tm.Kind)
		}
	}

	return docs, nil
}

// folderDocs reads every *.yaml in the given folders, in order, files sorted by name.
// A missing folder is empty.
func (r *Renderer) folderDocs(folders ...string) ([]Document, error) {
	var paths []string

	for _, folder := range folders {
		// Glob returns names in lexical order.
		matches, err := filepath.Glob(filepath.Join(r.Dir, folder, "*.yaml"))
		if err != nil {
			return nil, err
		}

		paths = append(paths, matches...)
	}

	return ReadDocuments(paths...)
}

// Reads reports whether we look at a file in the cluster's folder: right in one of our folders, and
// with a name that ends in .yaml.
func Reads(file string) bool {
	return slices.ContainsFunc([]string{
		"*.yaml", "common/*.yaml", RoleControlPlane + "/*.yaml", RoleWorker + "/*.yaml", ClassesFolder + "/*/*.yaml", MachinesFolder + "/*.yaml",
	}, func(pattern string) bool {
		ok, _ := path.Match(pattern, file)

		return ok
	})
}

// Unread are the files in our folders that look like documents, but that no machine gets.
func Unread(dir string) ([]string, error) {
	var out []string

	for _, folder := range []string{"common", RoleControlPlane, RoleWorker, ClassesFolder, MachinesFolder} {
		err := fs.WalkDir(os.DirFS(dir), folder, func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && slices.Contains([]string{".yaml", ".yml", ".json"}, path.Ext(p)) && !Reads(p) {
				out = append(out, p)
			}

			return err
		})
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}

	return out, nil
}

func (r *Renderer) render(clusterName, endpoint, kubeVersion string, machineType machine.Type,
	contract *config.VersionContract, docs []Document,
) (*Result, error) {
	patches := make([]configpatcher.Patch, 0, len(docs))

	for _, d := range docs {
		data, err := r.substitute(d)
		if err != nil {
			return nil, err
		}

		p, err := configpatcher.LoadPatch(data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", d.Name, err)
		}

		patches = append(patches, p)
	}

	if kubeVersion == "" {
		kubeVersion = constants.DefaultKubernetesVersion
	}

	b, err := bundle.NewBundle(
		bundle.WithInputOptions(&bundle.InputOptions{
			ClusterName: clusterName,
			Endpoint:    endpoint,
			KubeVersion: strings.TrimPrefix(kubeVersion, "v"),
			GenOptions: []generate.Option{
				generate.WithSecretsBundle(r.Secrets),
				generate.WithVersionContract(contract),
				generate.WithInstallDisk(""),
				generate.WithClusterDiscovery(false),
			},
		}),
		bundle.WithPatch(patches),
		bundle.WithVerbose(false),
	)
	if err != nil {
		return nil, err
	}

	data, err := b.Serialize(encoder.CommentsDisabled, machineType)
	if err != nil {
		return nil, err
	}

	if err := Validate(data); err != nil {
		return nil, err
	}

	return &Result{Config: data, TalosConfig: b.TalosConfig()}, nil
}

// InstallerImage is the installer machines install and upgrade from, tagged with the
// Talos version: the Image Factory's metal installer for the schematic, or one of your
// own (spec.os.installer, a repository) as the Image Factory lays them out, one
// repository per schematic: <installer>/<schematic id>. A new set of extensions is a
// new image, never a tag pushed over, and an upgrade swaps only the tag. With
// Secure Boot it must be an installer signed with the same keys as the boot media.
func InstallerImage(vars map[string]string) string {
	return InstallerRepository(vars[VarInstaller], vars[VarSchematicID]) + ":" + vars[VarVersion]
}

// InstallerRepository is the repository of the installer for a schematic: under
// installer, or else the Image Factory's.
func InstallerRepository(installer, schematicID string) string {
	if installer == "" {
		return "factory.talos.dev/metal-installer/" + schematicID
	}

	return strings.TrimRight(installer, "/") + "/" + schematicID
}

// substitute fills in ${UPPER_CASE} names from Vars. A document that ends up empty is an
// error: Talos would read an empty patch as a no-op JSON patch and hide the mistake.
func (r *Renderer) substitute(d Document) ([]byte, error) {
	var missing []string

	out := varPattern.ReplaceAllFunc(d.Data, func(m []byte) []byte {
		name := string(varPattern.FindSubmatch(m)[1])

		builtin := cmp.Or(oldVars[name], name)

		v, ok := r.Vars[builtin]
		if builtin == VarInstallerImage && v == "" && r.Vars[VarVersion] != "" {
			v, ok = InstallerImage(r.Vars), true
		}

		if !ok || v == "" {
			missing = append(missing, name)

			return m
		}

		return []byte(v)
	})

	if len(missing) > 0 {
		return nil, fmt.Errorf("%s: no value for %s", d.Name, strings.Join(missing, ", "))
	}

	if len(bytes.TrimSpace(out)) == 0 {
		return nil, fmt.Errorf("%s: empty document", d.Name)
	}

	return out, nil
}

// Validate checks a rendered config the way `talosctl validate --mode metal --strict` does.
func Validate(data []byte) error {
	cfg, err := configloader.NewFromBytes(data)
	if err != nil {
		return err
	}

	if _, err := cfg.ValidateAsClient(metal{}, validation.WithStrict()); err != nil {
		return err
	}

	if !cfg.CompleteForBoot() {
		return errors.New("config is not complete enough to boot")
	}

	return nil
}

// metal is the validation mode for bare-metal installs.
type metal struct{}

func (metal) String() string        { return "metal" }
func (metal) RequiresInstall() bool { return true }
func (metal) InContainer() bool     { return false }
