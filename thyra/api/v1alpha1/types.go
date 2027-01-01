// Package v1alpha1 is Thyra's configuration: Kubernetes-style documents in the group
// thyroros.dev (θυρωρός, doorkeeper).
//
// Three kinds live in the cluster's git repository, in the folder Thyra follows:
//
//   - Cluster (cluster.yaml): what every machine shares: the Kubernetes endpoint, the
//     Talos distribution and version, the Image Factory schematic, the installer, Secure
//     Boot, and where machines enrol.
//   - Machine (machines/<name>.yaml): one machine: its role, identity, address, and the
//     Talos documents only it gets (spec.patches).
//   - RolloutPolicy (rollout.yaml, optional): how changes roll out: gates and drains.
//
// One kind is local to a workstation and never committed:
//
//   - Context (.thyra/context.yaml): where the repository and Thyra are, and where the
//     secrets are kept.
//
// Nothing secret goes in any of them. The Talos documents themselves (common/,
// controlplane/, worker/, and a Machine's spec.patches) stay plain Talos documents.
package v1alpha1

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/internal/schematic"
	"github.com/vehagn/thyra/thyra/internal/yamldoc"
)

// Group, Version and APIVersion of every kind here.
const (
	Group      = "thyroros.dev"
	Version    = "v1alpha1"
	APIVersion = Group + "/" + Version
)

// The kinds.
const (
	KindCluster       = "Cluster"
	KindMachine       = "Machine"
	KindClass         = "Class"
	KindRolloutPolicy = "RolloutPolicy"
	KindContext       = "Context"
)

// Roles a Machine can have.
const (
	RoleControlPlane = "controlplane"
	RoleWorker       = "worker"
)

// TypeMeta is apiVersion and kind, as in Kubernetes.
type TypeMeta struct {
	APIVersion string `yaml:"apiVersion" json:"apiVersion"`
	Kind       string `yaml:"kind" json:"kind"`
}

// ObjectMeta is the part of Kubernetes' metadata that makes sense in git.
type ObjectMeta struct {
	Name        string            `yaml:"name" json:"name"`
	Labels      map[string]string `yaml:"labels,omitempty" json:"labels,omitempty"`
	Annotations map[string]string `yaml:"annotations,omitempty" json:"annotations,omitempty"`
}

// Cluster is what every machine of one cluster shares.
type Cluster struct {
	TypeMeta `yaml:",inline" json:",inline"`
	Metadata ObjectMeta  `yaml:"metadata" json:"metadata"`
	Spec     ClusterSpec `yaml:"spec" json:"spec"`
}

// ClusterSpec is a Cluster's settings.
type ClusterSpec struct {
	// Endpoint is the Kubernetes API: a VIP or load balancer in front of the control
	// planes, or until there is one, the first control plane's own address. Thyra's gates
	// and drains reach Kubernetes here, so it must answer.
	Endpoint string `yaml:"endpoint" json:"endpoint"`
	// KubernetesVersion, e.g. v1.35.0. Empty: the one Talos ships with.
	KubernetesVersion string `yaml:"kubernetesVersion,omitempty" json:"kubernetesVersion,omitempty"`
	// OS is what the machines run and where it comes from.
	OS OSSpec `yaml:"os" json:"os"`
	// OldOS is what OS was called until Thyra 0.4. Decode moves it there.
	OldOS *OSSpec `yaml:"talos,omitempty" json:"-"`
	// Enrolment is how machines reach Thyra from their boot media.
	Enrolment EnrolmentSpec `yaml:"enrolment,omitempty" json:"enrolment,omitzero"`
	// Network is how machines get their addresses.
	Network NetworkSpec `yaml:"network,omitempty" json:"network,omitzero"`
	// Variables fill ${NAME} in the Talos documents, besides the built-in ones
	// (OS_VERSION, SCHEMATIC_ID, OS_INSTALLER_IMAGE, CLUSTER_NAME). Names are
	// upper case, digits and underscores, and can't replace a built-in.
	Variables map[string]string `yaml:"variables,omitempty" json:"variables,omitempty"`
}

// OSSpec is the operating system that every machine runs: a distribution of Talos.
type OSSpec struct {
	// Distribution is which Talos: talos (Sidero Labs' Talos Linux, the default) or
	// heimdallos (HeimdallOS, a community fork with the same API and machine
	// configuration). It picks where the imager and installer-base come from. HeimdallOS
	// has no Image Factory, so it needs an installer of your own (spec.os.installer).
	Distribution string `yaml:"distribution,omitempty" json:"distribution,omitempty"`
	// Version is the one every machine runs, e.g. v1.15.0 or v1.15.0-heimdall.3. A new one
	// upgrades them, one at a time.
	Version string `yaml:"version" json:"version"`
	// ExtensionsVersion is the siderolabs/extensions release the official extensions are
	// taken from. Empty: Version, which is right for Talos. HeimdallOS builds no
	// extensions: name the release built against the kernel its images carry, e.g.
	// v1.15.0-rc.0 for v1.15.0-heimdall.3.
	ExtensionsVersion string `yaml:"extensionsVersion,omitempty" json:"extensionsVersion,omitempty"`
	// Arch is the architecture of every machine that doesn't say another one (spec.arch in its
	// Machine): amd64 (the default) or arm64.
	Arch string `yaml:"arch,omitempty" json:"arch,omitempty"`
	// Schematic is an Image Factory schematic, as the Factory takes it: the system
	// extensions and extra kernel arguments. Thyra works out its ID; changing it upgrades
	// the machines. Empty is vanilla Talos.
	Schematic schematic.Schematic `yaml:"schematic,omitempty" json:"schematic,omitzero"`
	// Installer is the repository (without a tag) machines install and upgrade from.
	// Empty: the Image Factory's metal installer for the schematic. Secure Boot, and a
	// distribution without an Image Factory (HeimdallOS), need an installer of your own
	// (thyra os installer builds and pushes it).
	Installer string `yaml:"installer,omitempty" json:"installer,omitempty"`
	// SecureBoot builds signed boot media with your own keys.
	SecureBoot bool `yaml:"secureBoot,omitempty" json:"secureBoot,omitempty"`
}

// EnrolmentSpec is how a machine finds Thyra when it boots its boot medium.
type EnrolmentSpec struct {
	// URL of Thyra as machines reach it, e.g. https://thyra.example.com:8443. Boot media
	// carry it, so settle it before making them.
	URL string `yaml:"url,omitempty" json:"url,omitempty"`
	// Serial puts ${serial} in the enrolment URL (the default). Set false for machines
	// without a serial number, such as most VMs: Talos waits 90 seconds for one first.
	Serial *bool `yaml:"serial,omitempty" json:"serial,omitempty"`
	// CAFile is a private CA's certificate that boot media trust, relative to this
	// folder. Empty: Thyra has a public certificate.
	CAFile string `yaml:"caFile,omitempty" json:"caFile,omitempty"`
	// RestartAfter is how long an installed machine that starts from its boot medium leaves
	// what it's about to do on the screen, before it restarts (default 10s, at most 5m). Boot
	// media carry it too.
	RestartAfter *Duration `yaml:"restartAfter,omitempty" json:"restartAfter,omitempty"`
	// WaitForThyra is how long an installed machine that starts from its boot medium waits for
	// Thyra to answer, once it has a network, before it starts its disk. 0 or less waits
	// until Thyra answers, however long that takes. Without it, the machine gives Thyra 15
	// seconds, and less if nothing listens there. A Machine can have its own. Boot media carry it.
	WaitForThyra *Duration `yaml:"waitForThyra,omitempty" json:"waitForThyra,omitempty"`
}

// NetworkSpec is how machines get their addresses.
type NetworkSpec struct {
	// Addresses is dhcp (the default: reserve one per machine in your DHCP server) or
	// static: thyra bootstrap asks each new machine's address before it installs, and
	// writes it, its gateway and DNS servers into the Machine's spec.patches.
	Addresses string `yaml:"addresses,omitempty" json:"addresses,omitempty"`
}

// How machines get their addresses.
const (
	AddressesDHCP   = "dhcp"
	AddressesStatic = "static"
)

// Static says whether machines get addresses written into their config.
func (n NetworkSpec) Static() bool { return n.Addresses == AddressesStatic }

// Machine is one machine of the cluster. Its name is its hostname.
type Machine struct {
	TypeMeta `yaml:",inline" json:",inline"`
	Metadata ObjectMeta  `yaml:"metadata" json:"metadata"`
	Spec     MachineSpec `yaml:"spec" json:"spec"`
}

// MachineSpec is a machine's role and identity. Nothing here is secret.
type MachineSpec struct {
	// Role is controlplane or worker.
	Role string `yaml:"role" json:"role"`
	// UUID is the machine's SMBIOS UUID, as it reported when it enrolled.
	UUID string `yaml:"uuid" json:"uuid"`
	// Serial and MAC are shown for a human to compare; Thyra doesn't match on them.
	Serial string `yaml:"serial,omitempty" json:"serial,omitempty"`
	MAC    string `yaml:"mac,omitempty" json:"mac,omitempty"`
	// TokenSHA256 is the sha256 of the enrolment token on its boot medium.
	TokenSHA256 string `yaml:"tokenSha256,omitempty" json:"tokenSha256,omitempty"`
	// Address is where Thyra reaches the installed machine's Talos API: an IP or a DNS
	// name. Gates and syncs need it; enrolment does not.
	Address string `yaml:"address,omitempty" json:"address,omitempty"`
	// Arch is the machine's architecture, if it isn't the Cluster's (spec.os.arch). Thyra fills it in
	// when the machine boots.
	Arch string `yaml:"arch,omitempty" json:"arch,omitempty"`
	// Classes name folders under classes/ whose documents this machine also gets, after
	// its role's folder and in the order listed: what a group of machines shares beyond
	// their role, such as their hardware (classes/odroid-h5/) or a GPU. Their Classes may
	// have system extensions as well.
	Classes []string `yaml:"classes,omitempty" json:"classes,omitempty"`
	// Extensions are official system extensions (siderolabs/nvidia-..., say) this machine
	// runs on top of the Cluster's schematic: its hardware's, which the others don't
	// need. A machine with its own has its own schematic, and so its own installer
	// (<installer>/<schematic id>:<version>); changing them reinstalls it alone.
	Extensions []string `yaml:"extensions,omitempty" json:"extensions,omitempty"`
	// WaitForThyra is the Cluster's spec.enrolment.waitForThyra for this machine alone.
	WaitForThyra *Duration `yaml:"waitForThyra,omitempty" json:"waitForThyra,omitempty"`
	// Patches are Talos documents only this machine gets, such as its static addresses
	// or a disk of its own, applied after common/, its role's folder and its classes. Each is a plain
	// Talos document (apiVersion v1alpha1 and a kind, or a v1alpha1 patch), written as
	// Talos documents them. They are kept as written: order, comments and all.
	Patches []yaml.Node `yaml:"patches,omitempty" json:"-"`
}

// Class is what machines of a class share besides the Talos documents in its folder. It's in
// classes/<class>/class.yaml, which a class can also do without.
type Class struct {
	TypeMeta `yaml:",inline" json:",inline"`
	Metadata ObjectMeta `yaml:"metadata" json:"metadata"`
	Spec     ClassSpec  `yaml:"spec" json:"spec"`
}

// ClassSpec is what the machines of a class share.
type ClassSpec struct {
	// Extensions are official system extensions that the machines run on top of the Cluster's
	// schematic, in this order. Their boot media have them too, unlike the ones in a Machine:
	// some hardware can't reach Thyra without, e.g. a network card that needs its firmware.
	Extensions []string `yaml:"extensions,omitempty" json:"extensions,omitempty"`
}

// PatchDocuments are the Machine's patches, each as a YAML document.
func (s *MachineSpec) PatchDocuments() ([][]byte, error) {
	out := make([][]byte, 0, len(s.Patches))

	for i := range s.Patches {
		if s.Patches[i].Kind != yaml.MappingNode {
			return nil, fmt.Errorf("spec.patches[%d]: want a Talos document (a mapping), not %s", i, s.Patches[i].ShortTag())
		}

		data, err := yamldoc.Marshal(&s.Patches[i])
		if err != nil {
			return nil, fmt.Errorf("spec.patches[%d]: %w", i, err)
		}

		out = append(out, data)
	}

	return out, nil
}

// RolloutPolicy is how changes roll out: one machine at a time, behind gates.
type RolloutPolicy struct {
	TypeMeta `yaml:",inline" json:",inline"`
	Metadata ObjectMeta        `yaml:"metadata" json:"metadata"`
	Spec     RolloutPolicySpec `yaml:"spec" json:"spec"`
}

// RolloutPolicySpec is a RolloutPolicy's settings. Package gates fills in the defaults.
type RolloutPolicySpec struct {
	// Paused stops applies and upgrades; plans and gate reports keep running.
	Paused bool `yaml:"paused,omitempty" json:"paused,omitempty"`
	// Drain cordons and evicts a node before a reboot. Default true.
	Drain *bool `yaml:"drain,omitempty" json:"drain,omitempty"`
	// DrainTimeout stops the rollout if a drain takes longer. Default 15m.
	DrainTimeout Duration `yaml:"drainTimeout,omitempty" json:"drainTimeout,omitempty"`
	// GateTimeout is how long a rollout waits for the gates before it stops. Default 30m.
	GateTimeout Duration `yaml:"gateTimeout,omitempty" json:"gateTimeout,omitempty"`
	// ReadyFor is how long a machine must stay ready after Thyra changed it before the
	// rollout moves on: Talos's own machine status (its services, static pods and
	// Kubernetes node), and every static pod running its new manifest. Default 30s; 0s
	// doesn't wait. A machine that wasn't ready before the change isn't waited for.
	ReadyFor *Duration `yaml:"readyFor,omitempty" json:"readyFor,omitempty"`
	// RebootMode is how a reinstall reboots: default (Talos's own choice, a kexec where
	// it can) or powercycle, a full reboot through the firmware, for hardware that
	// misbehaves after a kexec.
	RebootMode string `yaml:"rebootMode,omitempty" json:"rebootMode,omitempty"`
	// Gates are checked before and after each machine. Default: etcd and nodes.
	Gates []Gate `yaml:"gates,omitempty" json:"gates,omitempty"`
}

// Gate is one health check. A gate is a typed check compiled into Thyra, never a script
// from the repository, so a commit can't make Thyra run code.
type Gate struct {
	// Name defaults to the type.
	Name string `yaml:"name,omitempty" json:"name,omitempty"`
	// Type is etcd, nodes, condition or http, or a module's own, e.g. tuppr. Those are always checked,
	// listed or not.
	Type string `yaml:"type" json:"type"`

	// condition: a field of any Kubernetes object, picked by JSONPath, equals a value.
	APIVersion string `yaml:"apiVersion,omitempty" json:"apiVersion,omitempty"`
	Resource   string `yaml:"resource,omitempty" json:"resource,omitempty"`
	Namespace  string `yaml:"namespace,omitempty" json:"namespace,omitempty"`
	Object     string `yaml:"object,omitempty" json:"object,omitempty"`
	JSONPath   string `yaml:"jsonPath,omitempty" json:"jsonPath,omitempty"`
	Equals     string `yaml:"equals,omitempty" json:"equals,omitempty"`

	// http: a URL answers with the expected status (200 by default).
	URL          string `yaml:"url,omitempty" json:"url,omitempty"`
	ExpectStatus int    `yaml:"expectStatus,omitempty" json:"expectStatus,omitempty"`
}

// Duration is a time.Duration written as "15m".
type Duration time.Duration

// UnmarshalYAML reads "15m"-style durations.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	v, err := time.ParseDuration(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}

	*d = Duration(v)

	return nil
}

// MarshalYAML writes "15m"-style durations.
func (d Duration) MarshalYAML() (any, error) {
	return time.Duration(d).String(), nil
}

// Object is any document here: what Decode needs to check it.
type Object interface {
	typeMeta() *TypeMeta
	name() string
}

func (c *Cluster) typeMeta() *TypeMeta       { return &c.TypeMeta }
func (c *Cluster) name() string              { return c.Metadata.Name }
func (m *Machine) typeMeta() *TypeMeta       { return &m.TypeMeta }
func (m *Machine) name() string              { return m.Metadata.Name }
func (c *Class) typeMeta() *TypeMeta         { return &c.TypeMeta }
func (c *Class) name() string                { return c.Metadata.Name }
func (r *RolloutPolicy) typeMeta() *TypeMeta { return &r.TypeMeta }
func (r *RolloutPolicy) name() string        { return r.Metadata.Name }
func (c *Context) typeMeta() *TypeMeta       { return &c.TypeMeta }
func (c *Context) name() string              { return c.Metadata.Name }

// SchematicID is the Image Factory ID of the cluster's schematic.
func (s *OSSpec) SchematicID() (string, error) {
	return s.Schematic.ID()
}

// SchematicWith is the cluster's schematic with extra official extensions after its
// own, those not in it already, in their order: the schematic of a machine with more than the
// cluster's. With none it is the cluster's.
func (s *OSSpec) SchematicWith(extra []string) schematic.Schematic {
	out := s.Schematic
	own := s.Schematic.Customization.SystemExtensions.OfficialExtensions

	var add []string

	for _, e := range extra {
		if !slices.Contains(own, e) && !slices.Contains(add, e) {
			add = append(add, e)
		}
	}

	if len(add) == 0 {
		return out
	}

	out.Customization.SystemExtensions.OfficialExtensions = slices.Concat(own, add)

	return out
}

// WithExtensions is the Cluster with extra extensions in its schematic.
func (s *ClusterSpec) WithExtensions(extra []string) *ClusterSpec {
	out := *s
	out.OS.Schematic = s.OS.SchematicWith(extra)

	return &out
}

// DistributionOrDefault is Distribution, talos when empty.
func (s *OSSpec) DistributionOrDefault() string {
	if s.Distribution == "" {
		return "talos"
	}

	return s.Distribution
}

// ExtensionsVersionOrDefault is the extensions release: ExtensionsVersion, else Version.
func (s *OSSpec) ExtensionsVersionOrDefault() string {
	if s.ExtensionsVersion == "" {
		return s.Version
	}

	return s.ExtensionsVersion
}

// ArchOrDefault is Arch, amd64 when empty.
func (s *OSSpec) ArchOrDefault() string {
	if s.Arch == "" {
		return "amd64"
	}

	return s.Arch
}

// WithArch is the spec as a machine of another architecture has it. Empty is the Cluster's own.
func (s ClusterSpec) WithArch(arch string) *ClusterSpec {
	s.OS.Arch = cmp.Or(arch, s.OS.Arch)

	return &s
}

// SerialOrDefault is whether the enrolment URL asks for the serial number.
func (e *EnrolmentSpec) SerialOrDefault() bool {
	return e.Serial == nil || *e.Serial
}

// RestartAfterOrDefault is RestartAfter, ten seconds when it isn't set.
func (e *EnrolmentSpec) RestartAfterOrDefault() time.Duration {
	if e.RestartAfter == nil {
		return 10 * time.Second
	}

	return time.Duration(*e.RestartAfter)
}

// ErrNotThyra is returned by Peek for a document of another apiVersion.
var ErrNotThyra = errors.New("not a " + Group + " document")

// Peek reads the apiVersion and kind of the first document in data.
func Peek(data []byte) (TypeMeta, error) {
	var tm TypeMeta

	if err := yaml.Unmarshal(data, &tm); err != nil {
		return tm, err
	}

	if !strings.HasPrefix(tm.APIVersion, Group+"/") {
		return tm, ErrNotThyra
	}

	return tm, nil
}

// Decode reads every document in data as kind, strictly: unknown fields are errors, so a
// typo never silently does nothing. newObj makes one empty object per document.
func Decode[T Object](name string, data []byte, kind string, newObj func() T) ([]T, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)

	var out []T

	for i := 1; ; i++ {
		obj := newObj()

		err := dec.Decode(obj)
		if errors.Is(err, io.EOF) {
			return out, nil
		}

		if err != nil {
			return nil, fmt.Errorf("%s: document %d: %w", name, i, err)
		}

		tm := obj.typeMeta()
		if tm.APIVersion != APIVersion || tm.Kind != kind {
			return nil, fmt.Errorf("%s: document %d is %s %s, want %s %s", name, i, tm.APIVersion, tm.Kind, APIVersion, kind)
		}

		if obj.name() == "" {
			return nil, fmt.Errorf("%s: document %d has no metadata.name", name, i)
		}

		if c, ok := any(obj).(*Cluster); ok {
			if err := c.Spec.moveOS(); err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
		}

		out = append(out, obj)
	}
}

// moveOS takes the OS from where it was until Thyra 0.4.
func (s *ClusterSpec) moveOS() error {
	if s.OldOS == nil {
		return nil
	}

	if !reflect.ValueOf(s.OS).IsZero() {
		return errors.New("it has both spec.os and spec.talos, which is the old name for the same. Keep spec.os")
	}

	s.OS, s.OldOS = *s.OldOS, nil

	return nil
}

// DecodeFile reads one file with Decode.
func DecodeFile[T Object](path, kind string, newObj func() T) ([]T, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	return Decode(path, data, kind, newObj)
}

// NewMachine is a Machine with its type filled in.
func NewMachine(name string, spec MachineSpec) *Machine {
	return &Machine{TypeMeta: TypeMeta{APIVersion: APIVersion, Kind: KindMachine},
		Metadata: ObjectMeta{Name: name}, Spec: spec}
}

// Context is a workstation's view of one cluster: where its repository and Thyra are.
// It lives in .thyra/context.yaml beside the secrets, never in git.
type Context struct {
	TypeMeta `yaml:",inline" json:",inline"`
	Metadata ObjectMeta  `yaml:"metadata" json:"metadata"`
	Spec     ContextSpec `yaml:"spec" json:"spec"`
}

// ContextSpec is a Context's settings. Paths are relative to the .thyra folder.
type ContextSpec struct {
	// Repository is what Thyra follows.
	Repository RepositorySpec `yaml:"repository" json:"repository"`
	// Thyra is the running Thyra the CLI talks to.
	Thyra ThyraSpec `yaml:"thyra,omitempty" json:"thyra,omitzero"`
	// Zot is the registry cache thyra runs for the machines (thyra zot), if any.
	Zot *ZotSpec `yaml:"zot,omitempty" json:"zot,omitempty"`
}

// ZotSpec is the registry cache: zot, run by thyra here or from a bundle on another host.
type ZotSpec struct {
	// Address the machines reach zot at, host or host:port (port 5443 by default).
	Address string `yaml:"address" json:"address"`
	// Upstreams it caches besides docker.io, ghcr.io, registry.k8s.io, quay.io and
	// factory.talos.dev: a registry, or http://host:port for one without TLS.
	Upstreams []string `yaml:"upstreams,omitempty" json:"upstreams,omitempty"`
}

// RepositorySpec is a git repository, a branch and the folder in it.
type RepositorySpec struct {
	// URL Thyra fetches from: https, ssh, git or a local path.
	URL string `yaml:"url" json:"url"`
	// Branch, default main.
	Branch string `yaml:"branch,omitempty" json:"branch,omitempty"`
	// Path of the folder with cluster.yaml, default machineconfig.
	Path string `yaml:"path,omitempty" json:"path,omitempty"`
}

// ThyraSpec is how this workstation runs Thyra and reaches it.
type ThyraSpec struct {
	// URL the machines reach Thyra at. Empty: the Cluster's spec.enrolment.url.
	URL string `yaml:"url,omitempty" json:"url,omitempty"`
	// TLS isn't used anymore, and only here for the files that have it.
	TLS string `yaml:"tls,omitempty" json:"tls,omitempty"`
	// Listen is the address Thyra listens on here. Default :8443.
	Listen string `yaml:"listen,omitempty" json:"listen,omitempty"`
}

// NewContext is a Context with its type filled in.
func NewContext(name string, spec ContextSpec) *Context {
	return &Context{TypeMeta: TypeMeta{APIVersion: APIVersion, Kind: KindContext},
		Metadata: ObjectMeta{Name: name}, Spec: spec}
}
