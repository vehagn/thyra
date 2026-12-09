// Package render turns the documents under talos/ into one machine config per machine.
//
// Thyra's server, the `thyra render` CLI on a workstation and the CI check all use this
// package, so they always agree on what a machine's config is.
//
// A machine's config is the slim v1alpha1 document generated from the cluster's secrets
// bundle, with the documents of its folders merged on top in order:
//
//	cluster node:  common/, then <role>/, then nodes/<name>/
//	coordinator:   common/, then coordinator/  (Talos without Kubernetes or etcd)
//
// Every file is a plain Talos document. ${UPPER_CASE} names in them are filled in from
// Vars, and a name that isn't there is an error; Talos's own ${uuid}-style placeholders
// are lower case and left alone.
package render

import (
	"bytes"
	"errors"
	"fmt"
	"os"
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
)

// coordinatorEndpoint is never contacted: the coordinator runs no Kubernetes, but the
// generator still wants a cluster endpoint.
const coordinatorEndpoint = "https://coordinator.invalid:6443"

var varPattern = regexp.MustCompile(`\$\{([A-Z][A-Z0-9_]*)\}`)

// Renderer renders configs from one talos/ folder with one secrets bundle.
type Renderer struct {
	TalosDir     string
	TalosVersion string // e.g. v1.14.7; sets the config version contract
	Secrets      *secrets.Bundle
	Vars         map[string]string
	// Extra documents for the coordinator, after its own folder: optional files and
	// generated ones such as EtcFile (below).
	CoordinatorExtras []Document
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

// Coordinator renders the coordinator's config.
func (r *Renderer) Coordinator() (*Result, error) {
	contract, err := ParseContract(r.TalosVersion)
	if err != nil {
		return nil, err
	}

	docs, err := r.folderDocs("common", Coordinator)
	if err != nil {
		return nil, err
	}

	return r.render(Coordinator, coordinatorEndpoint, "", machine.TypeControlPlane,
		contract.DisableEtcd().DisableKubernetes(), append(docs, r.CoordinatorExtras...))
}

// Machine renders a cluster node's config.
func (r *Renderer) Machine(cluster Cluster, m Machine) (*Result, error) {
	contract, err := ParseContract(r.TalosVersion)
	if err != nil {
		return nil, err
	}

	common, err := r.folderDocs("common")
	if err != nil {
		return nil, err
	}

	own, err := r.folderDocs(m.Role, filepath.Join("nodes", m.Name))
	if err != nil {
		return nil, err
	}

	// The hostname comes from machines.yaml, so a node folder doesn't have to repeat it.
	hostname := Document{Name: "hostname", Data: []byte("apiVersion: v1alpha1\nkind: HostnameConfig\nhostname: " + m.Name + "\n")}
	docs := slices.Concat(common, []Document{hostname}, own)

	machineType := machine.TypeWorker
	if m.Role == RoleControlPlane {
		machineType = machine.TypeControlPlane
	}

	return r.render(cluster.Name, cluster.Endpoint, cluster.KubernetesVersion, machineType, contract, docs)
}

// EtcFile is a generated EtcFileConfig document holding a local file, for secrets that
// must not be committed (e.g. the Image Factory signing key).
func EtcFile(name string, contents []byte, mode os.FileMode) Document {
	var b strings.Builder

	fmt.Fprintf(&b, "apiVersion: v1alpha1\nkind: EtcFileConfig\nname: %s\nmode: 0o%o\ncontents: |\n", name, mode)

	for _, line := range strings.Split(strings.TrimRight(string(contents), "\n"), "\n") {
		b.WriteString("    " + line + "\n")
	}

	return Document{Name: "etc file " + name, Data: []byte(b.String())}
}

// ParseContract is the config version contract for a Talos version such as v1.14.7.
func ParseContract(talosVersion string) (*config.VersionContract, error) {
	contract, err := config.ParseContractFromVersion(talosVersion)
	if err != nil {
		return nil, fmt.Errorf("talos version %q: %w", talosVersion, err)
	}

	return contract, nil
}

// ThrowawaySecrets is a fresh secrets bundle, for checks; never for real machines.
func ThrowawaySecrets(talosVersion string) (*secrets.Bundle, error) {
	contract, err := ParseContract(talosVersion)
	if err != nil {
		return nil, err
	}

	return secrets.NewBundle(secrets.NewClock(), contract)
}

// ReadDocuments reads each file as one Document named after its path.
func ReadDocuments(paths ...string) ([]Document, error) {
	docs := make([]Document, 0, len(paths))

	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}

		docs = append(docs, Document{Name: p, Data: data})
	}

	return docs, nil
}

// folderDocs reads every *.yaml in the given folders, in order, files sorted by name.
// A missing folder is empty.
func (r *Renderer) folderDocs(folders ...string) ([]Document, error) {
	var paths []string

	for _, folder := range folders {
		// Glob returns names in lexical order.
		matches, err := filepath.Glob(filepath.Join(r.TalosDir, folder, "*.yaml"))
		if err != nil {
			return nil, err
		}

		paths = append(paths, matches...)
	}

	return ReadDocuments(paths...)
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

// substitute fills in ${UPPER_CASE} names from Vars. A document that ends up empty is an
// error: Talos would read an empty patch as a no-op JSON patch and hide the mistake.
func (r *Renderer) substitute(d Document) ([]byte, error) {
	var missing []string

	out := varPattern.ReplaceAllFunc(d.Data, func(m []byte) []byte {
		name := string(varPattern.FindSubmatch(m)[1])

		v, ok := r.Vars[name]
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
