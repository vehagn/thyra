package render

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/distro"
)

// Roles a machine can have.
const (
	RoleControlPlane = v1alpha1.RoleControlPlane
	RoleWorker       = v1alpha1.RoleWorker
)

// The files and folders of Thyra's own documents, in the folder Thyra follows. The Talos
// documents are in common/, controlplane/ and worker/, classes/<class>/ for the machines
// that list that class, and a machine's own in its Machine's spec.patches. A class's folder may
// have a Class among them.
const (
	ClusterFile    = "cluster.yaml"
	MachinesFolder = "machines"
	ClassesFolder  = "classes"
	ClassFile      = "class.yaml"
)

var (
	namePattern     = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	hostnamePattern = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)*[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	versionPattern  = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$`)
)

// Cluster is what the renderer needs of the Cluster: its name and Kubernetes settings.
type Cluster struct {
	Name              string
	Endpoint          string
	KubernetesVersion string
}

// Machine is one Machine, flattened. Nothing here is secret.
type Machine struct {
	Name        string
	Role        string
	UUID        string
	Serial      string
	MAC         string
	TokenSHA256 string
	// Classes are the folders under classes/ this machine also gets, in this order.
	Classes []string
	// Patches are the Talos documents only this machine gets, from spec.patches.
	Patches []Document
	// Address is where Thyra reaches the machine's Talos API once it is installed: an
	// IP or a DNS name. Gates and syncs need it; enrolment does not.
	Address string
	// Extensions are the official extensions it runs on top of the Cluster's: those of its classes,
	// in their order, and then its own, sorted.
	Extensions []string
	// OwnExtensions are the ones in its Machine.
	OwnExtensions []string
	// WaitForThyra is how long its boot medium waits for Thyra, if not as long as the Cluster says.
	WaitForThyra *v1alpha1.Duration
	// Arch is its architecture: its own, or else the Cluster's.
	Arch string
	// SchematicID is the ID of its schematic: the Cluster's with its Extensions.
	SchematicID string
}

// Inventory is the cluster and its machines, as committed in git.
type Inventory struct {
	Cluster  Cluster
	Machines []Machine
	// Spec is the Cluster's whole spec: Talos version, schematic, installer, enrolment.
	Spec v1alpha1.ClusterSpec
	// Classes are the Classes that there are, by name. Not every folder under classes/ has one.
	Classes ClassSpecs
}

// ClassSpecs are what the machines of each class share besides Talos documents, by the class's name.
type ClassSpecs map[string]v1alpha1.ClassSpec

// Extensions are those of the given classes, each once.
func (c ClassSpecs) Extensions(classes []string) []string {
	var out []string

	for _, name := range classes {
		for _, e := range c[name].Extensions {
			if !slices.Contains(out, e) {
				out = append(out, e)
			}
		}
	}

	return out
}

// LoadInventory is LoadMachines, and checks that the folders of the machines' classes are there.
func LoadInventory(dir string) (*Inventory, error) {
	inv, err := LoadMachines(dir)
	if err != nil {
		return nil, err
	}

	return inv, inv.checkClasses(dir)
}

// ClusterPath is where a repository has its cluster.yaml, relative to root: beside the cluster's folder,
// or in the folder in an older repository. Without one, it's where a new one goes.
func ClusterPath(root, folder string) string {
	folder = path.Clean(filepath.ToSlash(folder))
	in, beside := path.Join(folder, ClusterFile), path.Join(path.Dir(folder), ClusterFile)

	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(in))); err == nil {
		return in
	}

	// Others have a cluster.yaml too, e.g. the Cluster API.
	if notOurs(filepath.Join(root, filepath.FromSlash(beside))) {
		return in
	}

	return beside
}

// OSKey is what a cluster.yaml calls the part of its spec with what the machines run: os, or talos if an older
// Thyra wrote it.
func OSKey(file string) string {
	var c struct {
		Spec map[string]yaml.Node `yaml:"spec"`
	}

	if data, err := os.ReadFile(file); err == nil && yaml.Unmarshal(data, &c) == nil {
		if _, old := c.Spec["talos"]; old {
			return "talos"
		}
	}

	return "os"
}

var apiVersion = regexp.MustCompile(`(?m)^apiVersion:.*`)

// notOurs says if a file is another kind of manifest. One of ours that isn't valid is still ours.
func notOurs(file string) bool {
	data, _ := os.ReadFile(file)
	line := apiVersion.Find(data)

	return line != nil && !bytes.Contains(line, []byte(v1alpha1.Group))
}

// clusterFile is the cluster.yaml for the folder dir.
func clusterFile(dir string) (string, error) {
	root, folder := filepath.Dir(dir), filepath.Base(dir)

	// The folder may be the repository itself, and what's above that isn't ours.
	for _, name := range []string{".git", ".thyra"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			root, folder = dir, "."
		}
	}

	file := filepath.Join(root, filepath.FromSlash(ClusterPath(root, folder)))

	beside := filepath.Join(root, ClusterFile)
	if _, err := os.Stat(beside); err == nil && file != beside && !notOurs(beside) {
		return "", fmt.Errorf("there's a %s both in %s/ and next to it, and we can't tell which one you use. Remove one of them", ClusterFile, folder)
	}

	return file, nil
}

// LoadMachines reads the Cluster in cluster.yaml, and every Machine in machines/*.yaml in the folder
// Thyra follows, with the Classes that they may have.
func LoadMachines(dir string) (*Inventory, error) {
	file, err := clusterFile(dir)
	if err != nil {
		return nil, err
	}

	clusters, err := v1alpha1.DecodeFile(file, v1alpha1.KindCluster, func() *v1alpha1.Cluster { return &v1alpha1.Cluster{} })
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%s: no %s next to this folder, or in it: is this the one with your cluster's documents?", dir, ClusterFile)
	}

	if err != nil {
		return nil, err
	}

	if len(clusters) != 1 {
		return nil, fmt.Errorf("%s: want one Cluster, not %d", ClusterFile, len(clusters))
	}

	c := clusters[0]
	inv := &Inventory{
		Cluster: Cluster{Name: c.Metadata.Name, Endpoint: c.Spec.Endpoint, KubernetesVersion: c.Spec.KubernetesVersion},
		Spec:    c.Spec,
	}

	if inv.Classes, err = loadClasses(dir); err != nil {
		return nil, err
	}

	files, err := filepath.Glob(filepath.Join(dir, MachinesFolder, "*.yaml"))
	if err != nil {
		return nil, err
	}

	for _, f := range files {
		if isBuildClass(f) {
			continue
		}

		machines, err := v1alpha1.DecodeFile(f, v1alpha1.KindMachine, func() *v1alpha1.Machine { return &v1alpha1.Machine{} })
		if err != nil {
			return nil, err
		}

		for _, m := range machines {
			flat, err := inv.Flatten(m, filepath.Join(MachinesFolder, filepath.Base(f)))
			if err != nil {
				return nil, err
			}

			inv.Machines = append(inv.Machines, flat)
		}
	}

	if err := inv.validate(); err != nil {
		return nil, err
	}

	return inv, nil
}

// BuildClass is what the build in the cluster calls the Class of a class. It gets those in the same
// folder as the machines, since a ConfigMap has no folders. No machine has a dot in its name.
func BuildClass(class string) string { return "class." + class + ".yaml" }

func isBuildClass(file string) bool {
	ok, _ := path.Match(BuildClass("*"), filepath.Base(file))

	return ok
}

// loadClasses reads the Classes in the folders under classes/, or the ones beside the machines.
func loadClasses(dir string) (ClassSpecs, error) {
	folders, err := filepath.Glob(filepath.Join(dir, ClassesFolder, "*", ClassFile))
	if err != nil {
		return nil, err
	}

	beside, err := filepath.Glob(filepath.Join(dir, MachinesFolder, BuildClass("*")))
	if err != nil {
		return nil, err
	}

	out := ClassSpecs{}

	for _, f := range slices.Concat(folders, beside) {
		data, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}

		// Talos documents can be in a file with that name too.
		if _, err := v1alpha1.Peek(data); errors.Is(err, v1alpha1.ErrNotThyra) {
			continue
		}

		name, _ := filepath.Rel(dir, f)

		classes, err := v1alpha1.Decode(name, data, v1alpha1.KindClass, func() *v1alpha1.Class { return &v1alpha1.Class{} })
		if err != nil {
			return nil, err
		}

		if len(classes) != 1 {
			return nil, fmt.Errorf("%s: want one Class, not %d", name, len(classes))
		}

		c := classes[0]

		want := filepath.Base(filepath.Dir(f))
		if isBuildClass(f) {
			want = strings.TrimSuffix(strings.TrimPrefix(filepath.Base(f), "class."), ".yaml")
		}

		if c.Metadata.Name != want {
			return nil, fmt.Errorf("%s: metadata.name is %s, and has to be %s, like the folder", name, c.Metadata.Name, want)
		}

		if err := checkExtensions(c.Spec.Extensions); err != nil {
			return nil, fmt.Errorf("%s %w", name, err)
		}

		out[want] = c.Spec
	}

	return out, nil
}

// checkExtensions refuses a list of extensions with one that can't be there, or that's there twice.
func checkExtensions(list []string) error {
	for i, e := range list {
		switch {
		case !ExtensionPattern.MatchString(e):
			return fmt.Errorf("has extension %q, want an official one's name, e.g. siderolabs/i915", e)
		case slices.Contains(list[:i], e):
			return fmt.Errorf("lists extension %s twice", e)
		}
	}

	return nil
}

// Flatten is a Machine of the cluster as the renderer takes it; file is where it is, for
// messages.
func (inv *Inventory) Flatten(m *v1alpha1.Machine, file string) (Machine, error) {
	patches, err := m.Spec.PatchDocuments()
	if err != nil {
		return Machine{}, fmt.Errorf("%s: %s: %w", file, m.Metadata.Name, err)
	}

	docs := make([]Document, len(patches))
	for i, p := range patches {
		docs[i] = Document{Name: fmt.Sprintf("%s: %s spec.patches[%d]", file, m.Metadata.Name, i), Data: p}
	}

	every := inv.Spec.OS.Schematic.Customization.SystemExtensions.OfficialExtensions

	// What several of them have only counts once, in the first place that has it.
	var extensions []string

	for _, e := range slices.Concat(inv.Classes.Extensions(m.Spec.Classes), slices.Sorted(slices.Values(m.Spec.Extensions))) {
		if !slices.Contains(every, e) && !slices.Contains(extensions, e) {
			extensions = append(extensions, e)
		}
	}

	schematic := inv.Spec.OS.SchematicWith(extensions)

	id, err := schematic.ID()
	if err != nil {
		return Machine{}, fmt.Errorf("%s: %s: schematic: %w", file, m.Metadata.Name, err)
	}

	return Machine{
		Name: m.Metadata.Name, Role: m.Spec.Role, UUID: m.Spec.UUID, Serial: m.Spec.Serial,
		MAC: m.Spec.MAC, TokenSHA256: m.Spec.TokenSHA256, Address: m.Spec.Address, Classes: m.Spec.Classes, Patches: docs,
		Extensions: extensions, OwnExtensions: m.Spec.Extensions, WaitForThyra: m.Spec.WaitForThyra, SchematicID: id,
		Arch: cmp.Or(m.Spec.Arch, inv.Spec.OS.ArchOrDefault()),
	}, nil
}

// checkClasses refuses a class with no folder under classes/: a typo would otherwise
// leave a machine without its documents, silently.
func (inv *Inventory) checkClasses(dir string) error {
	for _, m := range inv.Machines {
		for _, c := range m.Classes {
			fi, err := os.Stat(filepath.Join(dir, ClassesFolder, c))
			if err == nil && fi.IsDir() {
				continue
			}

			return fmt.Errorf("machines: %s has class %q, and there is no folder %s/%s/", m.Name, c, ClassesFolder, c)
		}
	}

	return nil
}

// CheckClass refuses a name that a class can't have.
func CheckClass(name string) error {
	if !namePattern.MatchString(name) {
		return errors.New("Use lower-case letters, digits, and dashes, e.g. gpu or odroid-h5")
	}

	return nil
}

// Classes are the folders under classes/ in dir, sorted.
func Classes(dir string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(dir, ClassesFolder))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	var out []string

	for _, e := range entries {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}

	return out, nil
}

// ControlPlaneAddresses are the addresses of the control-plane machines that have one.
func (inv *Inventory) ControlPlaneAddresses() []string {
	var out []string

	for _, m := range inv.Machines {
		if m.Role == RoleControlPlane && m.Address != "" {
			out = append(out, m.Address)
		}
	}

	return out
}

// Machine returns the machine with this name.
func (inv *Inventory) Machine(name string) (Machine, bool) {
	for _, m := range inv.Machines {
		if m.Name == name {
			return m, true
		}
	}

	return Machine{}, false
}

// ExtensionPattern is an official extension's name, as the schematic takes it:
// siderolabs/i915.
var ExtensionPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*/[a-z0-9][a-z0-9._-]*$`)

// MachineVars are vars for one machine: its architecture, and when it has extensions of its own,
// its schematic ID and the installer image that goes with it.
func MachineVars(vars map[string]string, m Machine) map[string]string {
	out := maps.Clone(vars)
	if m.Arch != "" {
		out[VarArch] = m.Arch
	}

	if len(m.Extensions) == 0 || m.SchematicID == "" || m.SchematicID == vars[VarSchematicID] {
		return out
	}

	out[VarSchematicID] = m.SchematicID
	out[VarInstallerImage] = InstallerImage(out)

	return out
}

// Schematic is one schematic the cluster's machines install: the Cluster's, or the
// Cluster's with the extensions of a machine and its classes.
type Schematic struct {
	ID string
	// Extensions are the machines' Extensions, on top of the Cluster's (none for the
	// Cluster's own).
	Extensions []string
	// Machines are the machines that install it, by name.
	Machines []string
	// Arches are the architectures that it's installed on, sorted: the machines', and for the
	// Cluster's schematic also the one of new machines.
	Arches []string
}

// Schematics are the schematics the machines install: the Cluster's first, then each other
// one by ID. The Cluster's is left out if every machine has more extensions than it, since nobody
// would install it.
func (inv *Inventory) Schematics() ([]Schematic, error) {
	id, err := inv.Spec.OS.SchematicID()
	if err != nil {
		return nil, err
	}

	out := []Schematic{{ID: id, Arches: []string{inv.Spec.OS.ArchOrDefault()}}}

	for _, m := range inv.Machines {
		i := slices.IndexFunc(out, func(s Schematic) bool { return s.ID == m.SchematicID })
		if i < 0 {
			out = append(out, Schematic{ID: m.SchematicID, Extensions: m.Extensions})
			i = len(out) - 1
		}

		out[i].Machines = append(out[i].Machines, m.Name)

		if !slices.Contains(out[i].Arches, m.Arch) {
			out[i].Arches = append(out[i].Arches, m.Arch)
			slices.Sort(out[i].Arches)
		}
	}

	slices.SortStableFunc(out[1:], func(a, b Schematic) int { return strings.Compare(a.ID, b.ID) })

	if len(out) > 1 && len(out[0].Machines) == 0 {
		out = out[1:]
	}

	return out, nil
}

// Built-in variables for ${NAME} in Talos documents.
const (
	VarVersion        = "OS_VERSION"
	VarSchematicID    = "SCHEMATIC_ID"
	VarInstaller      = "OS_INSTALLER"
	VarInstallerImage = "OS_INSTALLER_IMAGE"
	VarClusterName    = "CLUSTER_NAME"
	VarArch           = "OS_ARCH"
	VarSecureBoot     = "SECUREBOOT"
)

// oldVars are what the built-in ones were called until Thyra 0.4, which documents can still use.
var oldVars = map[string]string{
	"TALOS_VERSION":         VarVersion,
	"TALOS_INSTALLER":       VarInstaller,
	"TALOS_INSTALLER_IMAGE": VarInstallerImage,
	"TALOS_ARCH":            VarArch,
}

var varNamePattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)

// Vars are the values for ${NAME} in the Talos documents: the built-in ones from the
// Cluster, then its own variables.
func (inv *Inventory) Vars() (map[string]string, error) {
	id, err := inv.Spec.OS.SchematicID()
	if err != nil {
		return nil, fmt.Errorf("%s: schematic: %w", ClusterFile, err)
	}

	vars := map[string]string{
		VarVersion:     inv.Spec.OS.Version,
		VarSchematicID: id,
		VarInstaller:   inv.Spec.OS.Installer,
		VarClusterName: inv.Cluster.Name,
		VarArch:        inv.Spec.OS.ArchOrDefault(),
		VarSecureBoot:  strconv.FormatBool(inv.Spec.OS.SecureBoot),
	}
	vars[VarInstallerImage] = InstallerImage(vars)

	for _, k := range slices.Sorted(maps.Keys(inv.Spec.Variables)) {
		_, builtin := vars[k]
		if _, old := oldVars[k]; builtin || old {
			return nil, fmt.Errorf("%s: variable %s is built in", ClusterFile, k)
		}

		if !varNamePattern.MatchString(k) {
			return nil, fmt.Errorf("%s: variable %q: want upper case, digits and underscores", ClusterFile, k)
		}
	}

	maps.Copy(vars, inv.Spec.Variables)

	return vars, nil
}

func (inv *Inventory) validate() error {
	switch {
	case inv.Cluster.Name == "":
		return fmt.Errorf("%s needs metadata.name", ClusterFile)
	// Empty until the first machine enrols: thyra bootstrap fills in its address.
	case inv.Cluster.Endpoint == "" && len(inv.Machines) > 0:
		return fmt.Errorf("%s needs spec.endpoint: the Kubernetes API, e.g. https://<first control plane>:6443", ClusterFile)
	case !namePattern.MatchString(inv.Cluster.Name):
		return fmt.Errorf("%s: %q is not a valid cluster name", ClusterFile, inv.Cluster.Name)
	case !versionPattern.MatchString(inv.Spec.OS.Version):
		return fmt.Errorf("%s: spec.os.version %q: want e.g. v1.15.0", ClusterFile, inv.Spec.OS.Version)
	}

	if err := distro.CheckArch(inv.Spec.OS.ArchOrDefault()); err != nil {
		return fmt.Errorf("%s: spec.os.arch: %w", ClusterFile, err)
	}

	if d := inv.Spec.Enrolment.RestartAfterOrDefault(); d < 0 || d > 5*time.Minute {
		return fmt.Errorf("%s: spec.enrolment.restartAfter %s: want between 0s and 5m", ClusterFile, d)
	}

	switch inv.Spec.Network.Addresses {
	case "", v1alpha1.AddressesDHCP, v1alpha1.AddressesStatic:
	default:
		return fmt.Errorf("%s: spec.network.addresses %q: want dhcp or static", ClusterFile, inv.Spec.Network.Addresses)
	}

	extensions := slices.Concat(inv.Spec.OS.Schematic.Customization.SystemExtensions.OfficialExtensions,
		inv.Classes.Extensions(slices.Collect(maps.Keys(inv.Classes))))

	if err := validateDistribution(&inv.Spec.OS, len(extensions) > 0); err != nil {
		return fmt.Errorf("%s: %w", ClusterFile, err)
	}

	names, uuids := map[string]bool{}, map[string]bool{}

	for _, m := range inv.Machines {
		switch {
		case !namePattern.MatchString(m.Name):
			return fmt.Errorf("machines: %q is not a valid machine name", m.Name)
		case names[m.Name]:
			return fmt.Errorf("machines: %s is listed twice", m.Name)
		case m.Role != RoleControlPlane && m.Role != RoleWorker:
			return fmt.Errorf("machines: %s has role %q, want %s or %s", m.Name, m.Role, RoleControlPlane, RoleWorker)
		case m.UUID == "":
			return fmt.Errorf("machines: %s has no uuid", m.Name)
		case uuids[m.UUID]:
			return fmt.Errorf("machines: %s has the uuid of another machine", m.Name)
		case m.Address != "" && net.ParseIP(m.Address) == nil && !hostnamePattern.MatchString(m.Address):
			return fmt.Errorf("machines: %s has address %q, want an IP or a DNS name", m.Name, m.Address)
		}

		if err := checkExtensions(m.OwnExtensions); err != nil {
			return fmt.Errorf("machines: %s %w", m.Name, err)
		}

		if err := distro.CheckArch(m.Arch); err != nil {
			return fmt.Errorf("machines: %s: arch: %w", m.Name, err)
		}

		for _, e := range m.OwnExtensions {
			if slices.Contains(inv.Spec.OS.Schematic.Customization.SystemExtensions.OfficialExtensions, e) {
				return fmt.Errorf("machines: %s lists extension %s, which every machine has already (%s)", m.Name, e, ClusterFile)
			}
		}

		seen := map[string]bool{}

		for _, c := range m.Classes {
			switch {
			case !namePattern.MatchString(c):
				return fmt.Errorf("machines: %s has class %q, want a name like gpu or odroid-h5 (lower case, digits and dashes)", m.Name, c)
			case seen[c]:
				return fmt.Errorf("machines: %s lists class %s twice", m.Name, c)
			}

			seen[c] = true
		}

		names[m.Name], uuids[m.UUID] = true, true
	}

	return nil
}

// validateDistribution checks what the Cluster's distribution needs: an installer of its
// own without an Image Factory, and an extensions release when HeimdallOS takes official
// extensions (its own versions are no siderolabs/extensions tags).
func validateDistribution(t *v1alpha1.OSSpec, extensions bool) error {
	d, err := distro.Get(t.Distribution)
	if err != nil {
		return fmt.Errorf("spec.os.%w", err)
	}

	if t.ExtensionsVersion != "" && !versionPattern.MatchString(t.ExtensionsVersion) {
		return fmt.Errorf("spec.os.extensionsVersion %q: want e.g. v1.15.0", t.ExtensionsVersion)
	}

	if !d.HasFactory() && (t.Installer == "" || strings.HasPrefix(t.Installer, "factory.talos.dev/")) {
		return fmt.Errorf("spec.os.installer: %s has no Image Factory, so machines install from an installer of "+
			"your own: name its repository, e.g. <zot>/%s/installer, and thyra os installer builds and pushes it", d.Title, d.Name)
	}

	if d.Name != distro.Talos && t.ExtensionsVersion == "" && extensions {
		return fmt.Errorf("spec.os.extensionsVersion: %s builds no extensions, so name the siderolabs/extensions "+
			"release built for the kernel %s %s carries (%s for %s)",
			d.Title, d.Title, t.Version, distro.DefaultHeimdallOSExtensions, distro.DefaultHeimdallOSVersion)
	}

	return nil
}
