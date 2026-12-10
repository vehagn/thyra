package render

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"

	"gopkg.in/yaml.v3"
)

// Roles a machine in machines.yaml can have.
const (
	RoleControlPlane = "controlplane"
	RoleWorker       = "worker"
)

// Coordinator is the target name of the coordinator. It is not in machines.yaml: it runs
// Talos without Kubernetes and has its own folder, talos/coordinator/.
const Coordinator = "coordinator"

var (
	namePattern     = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	hostnamePattern = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)*[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

// Cluster is talos/cluster.yaml: what every cluster node shares.
type Cluster struct {
	Name              string `yaml:"name"`
	Endpoint          string `yaml:"endpoint"`
	KubernetesVersion string `yaml:"kubernetesVersion,omitempty"`
}

// Machine is one entry in talos/machines.yaml. Nothing here is secret.
type Machine struct {
	Name        string `yaml:"name"`
	Role        string `yaml:"role"`
	UUID        string `yaml:"uuid"`
	Serial      string `yaml:"serial,omitempty"`
	MAC         string `yaml:"mac,omitempty"`
	TokenSHA256 string `yaml:"tokenSha256,omitempty"`
	// Address is where Thyra reaches the machine's Talos API once it is installed: an
	// IP or a DNS name. Gates and syncs need it; enrolment does not.
	Address string `yaml:"address,omitempty"`
}

// Inventory is the cluster and its machines, as committed in git.
type Inventory struct {
	Cluster  Cluster
	Machines []Machine
}

// LoadInventory reads cluster.yaml and machines.yaml from the talos/ folder.
func LoadInventory(talosDir string) (*Inventory, error) {
	inv := &Inventory{}

	if err := readYAML(filepath.Join(talosDir, "cluster.yaml"), &inv.Cluster); err != nil {
		return nil, err
	}

	var list struct {
		Machines []Machine `yaml:"machines"`
	}

	if err := readYAML(filepath.Join(talosDir, "machines.yaml"), &list); err != nil {
		return nil, err
	}

	inv.Machines = list.Machines

	return inv, inv.validate()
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

func (inv *Inventory) validate() error {
	if inv.Cluster.Name == "" || inv.Cluster.Endpoint == "" {
		return errors.New("cluster.yaml needs name and endpoint")
	}

	names, uuids := map[string]bool{}, map[string]bool{}

	for _, m := range inv.Machines {
		switch {
		case !namePattern.MatchString(m.Name) || m.Name == Coordinator:
			return fmt.Errorf("machines.yaml: %q is not a valid machine name", m.Name)
		case names[m.Name]:
			return fmt.Errorf("machines.yaml: %s is listed twice", m.Name)
		case m.Role != RoleControlPlane && m.Role != RoleWorker:
			return fmt.Errorf("machines.yaml: %s has role %q, want %s or %s", m.Name, m.Role, RoleControlPlane, RoleWorker)
		case m.UUID == "":
			return fmt.Errorf("machines.yaml: %s has no uuid", m.Name)
		case uuids[m.UUID]:
			return fmt.Errorf("machines.yaml: %s has the uuid of another machine", m.Name)
		case m.Address != "" && net.ParseIP(m.Address) == nil && !hostnamePattern.MatchString(m.Address):
			return fmt.Errorf("machines.yaml: %s has address %q, want an IP or a DNS name", m.Name, m.Address)
		}

		names[m.Name], uuids[m.UUID] = true, true
	}

	return nil
}

func readYAML(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}

	if err := yaml.Unmarshal(data, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}

	return nil
}
