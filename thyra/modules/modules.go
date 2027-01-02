// Package modules is what a cluster can have besides Talos and Kubernetes, one module for each.
// A module has everything about its part in one place: the question that thyra init asks, its
// flags, its files, and what the bootstrap has to do for it.
//
// To add one, make a package beside the others with a New function, and add that to NewModules in
// cmd/setup (docs/developing.md has an example). Most only need a question, a flag, and files. Their templates are filled in
// with scaffold.Values, and with the module's own Data as .Module.
package modules

import (
	"context"
	"io/fs"
	"net/netip"
	"path"
	"path/filepath"
	"slices"

	flag "github.com/spf13/pflag"
	"k8s.io/client-go/kubernetes"

	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/workspace"
)

// Stage is the part of thyra init that a module's question belongs to.
type Stage int

// The stages, in the order they come.
const (
	Network Stage = iota
	Images
	Addons
)

// Choice is a list that exactly one module is picked from, by default the first. Each module on it points to
// the same Choice.
type Choice struct {
	// Flag picks one of them, and Usage is the start of its help.
	Flag, Usage string
	// Title is what the list is called in the settings.
	Title string
	// Question asks which one.
	Question string
}

// CNI is the network between pods.
var CNI = &Choice{
	Flag: "cni", Usage: "the network between pods",
	Title: "CNI", Question: "Which CNI? (The network between pods)",
}

// Module is one option for a cluster. The zero value of a field leaves that part out.
type Module struct {
	// Name is the module's, in lower case.
	Name string
	// Title is how people write it, with a version if it has one.
	Title string
	// About is a line on it, for whoever picks one from a list.
	About string
	// Stage is where its question comes.
	Stage Stage

	// Choice is the list that it's picked from, if it's one of several. Otherwise, a module is on or off by
	// itself.
	Choice *Choice
	// Flag turns the module on, and Usage is the flag's help.
	Flag, Usage string
	// Flags adds flags of its own. With a Choice, they only work if the module is picked.
	// It runs more than once, so the default has to be the variable's own value.
	Flags func(fs *flag.FlagSet)

	// Question is a yes or no question, with its default.
	Question func(c *Cluster) (question string, def bool)
	// Ask asks in place of Question, and says if the module is on. again is set when you go
	// through the questions once more, with your last answers as the defaults.
	Ask func(ui UI, c *Cluster, again bool) (bool, error)
	// Setup settles the rest once it's on: it asks what only matters then, checks the flags, and
	// fills in Data and what other modules need to know of the Cluster.
	Setup func(ui UI, c *Cluster) error
	// Summary is what it says in the settings. Without it, that's the Title.
	Summary func(c *Cluster) string

	// Files are what it adds to the repository. The folder at the top says where they go:
	//
	//	machineconfig/   Talos documents, in the cluster's folder
	//	bootstrap/       manifests that thyra bootstrap applies once, in alphabetical order
	//	flux/            what Flux applies, in the folder that it syncs
	//	infrastructure/  the same, in infrastructure/<category>/<name>/, e.g. network/cilium. Each flux-ks.yaml
	//	                 in there has the Flux Kustomization for its folder, and needs a kustomization.yaml
	//	                 that leaves it out
	//
	// Those for Flux are only written if the cluster has Flux. A file that isn't in one of these folders is
	// for the templates, which can include it.
	Files fs.FS
	// Data is .Module in the templates.
	Data any
	// Here says if a repository has it, for a module with none of its own files (see File). where is what it
	// says in the settings, or empty for just yes.
	Here func(w *workspace.Workspace) (where string, here bool)
	// Written does what is left after the files are written. It returns the files it wrote itself.
	Written func(c *Cluster) ([]string, error)
	// Generated are the files for Flux among those, by the folder that it syncs. They go when Files do.
	Generated func(fluxPath string) []string

	// Secrets makes the keys that it needs in .thyra/, if they aren't there yet, and lists them with made.
	Secrets func(ui UI, w *workspace.Workspace, made func(file, about string)) error
	// Kubernetes runs in each bootstrap once Kubernetes answers, before bootstrap/ is applied.
	Kubernetes func(ctx context.Context, b Bootstrap) error
	// Ready says if the module's own files in bootstrap/ can be applied now. False leaves them
	// for a later run.
	Ready func(b Bootstrap) (bool, error)
	// Networks is what it needs to know about the machines' networks (thyra bootstrap --advanced).
	Networks func(n Networks) NetworkChange

	// On says that the cluster gets it.
	On bool
}

// Cluster is the new cluster, as far as it's settled.
type Cluster struct {
	scaffold.Values
	// Workspace has the repository's settings. Its folder may not be there before Written.
	Workspace *workspace.Workspace
	// OwnInstaller says that we build the installer, so that it needs a registry.
	OwnInstaller bool
	// ClusterBuilds says that the cluster builds that installer when git has a new version.
	ClusterBuilds bool
}

// UI is how a module talks to whoever runs Thyra. Without a terminal, or with --yes, each question
// is answered with its default.
type UI interface {
	Interactive() bool
	// More says whether to ask about a flag that only --advanced asks for.
	More(flag string) bool
	// Given says if a flag was used, so that there's nothing to ask.
	Given(flag string) bool
	YesNo(question string, def bool) (bool, error)
	// Ask asks until check has nothing against the answer.
	Ask(question, def string, check func(string) error) (string, error)
	// Choose asks for one of the options, by number or name.
	Choose(question string, options []Option, def string) (string, error)
	// Hint explains, before a question. Info says what we do, and Warn what may go wrong.
	Hint(format string, a ...any)
	Info(format string, a ...any)
	Warn(format string, a ...any)
	// Copy shows a line that's meant to be copied, without any breaks.
	Copy(line string)
}

// Option is one answer to Choose.
type Option struct{ Name, About string }

// Bootstrap is a running bootstrap, as a module sees it.
type Bootstrap interface {
	// Workspace has the repository and .thyra/.
	Workspace() *workspace.Workspace
	UI() UI
	Kubernetes() (kubernetes.Interface, error)
	// Pushed says if origin has the commit that's checked out here. If it doesn't, it offers to
	// push it, for who needs it there.
	Pushed(who string) (bool, error)
	// Done lists something that we've made.
	Done(what, about string)
}

// Networks are the networks that the machines are on.
type Networks struct {
	// VMs says that virtual machines can join one of them.
	VMs bool
	// VMsOnMain says that they can join the network the machines reach Kubernetes on.
	VMsOnMain bool
	// Bridges are the bridges that the machines themselves have an address on.
	Bridges []string
	// IPv6 says that the cluster uses it alongside IPv4.
	IPv6 bool
	// Beside is an IPv4 address that isn't a machine's, on the network they reach Kubernetes on. It's
	// only there with IPv6.
	Beside netip.Addr
}

// NetworkChange is what a module needs for the networks.
type NetworkChange struct {
	// Values are Helm values, in YAML. They go in the module's file in bootstrap/, in the ConfigMap with
	// values.yaml, and in its helm-release.yaml for Flux.
	Values string
	// ControlPlane are Talos documents for the control plane nodes, in a file named after the module.
	ControlPlane string
	// Upgrade and Restart are the commands that a running cluster needs after that.
	Upgrade, Restart string
	// Until is what doesn't work before the restart.
	Until string
}

// Part is what the module adds to the repository.
func (m *Module) Part() scaffold.Part {
	return scaffold.Part{Name: m.Name, Files: m.Files, Data: m.Data}
}

// Where says what shows that a repository has the module: its file, after its name if it's one to pick from.
func (m *Module) Where(w *workspace.Workspace) string {
	if m.Here != nil {
		if where, _ := m.Here(w); where != "" {
			return where
		}
	}

	switch file := m.File(w.Root, w.Path()); {
	case file == "":
		return m.Title
	case m.Choice == nil:
		return file
	default:
		return m.Title + " (" + file + ")"
	}
}

// FluxFiles are the module's files that Flux applies, by the folder that it syncs. The lists of them aren't
// among these, since yours may be in there too.
func (m *Module) FluxFiles(talosPath, fluxPath string) []string {
	own := m.Part().Paths(scaffold.Values{TalosPath: talosPath})
	all := m.Part().Paths(scaffold.Values{TalosPath: talosPath, FluxPath: fluxPath})

	if m.Generated != nil {
		all = append(all, m.Generated(fluxPath)...)
	}

	return slices.DeleteFunc(all, func(f string) bool {
		return slices.Contains(own, f) || slices.Contains(scaffold.FluxLists(fluxPath), f)
	})
}

// Folders are the module's in infrastructure/, by the folder that Flux syncs.
func (m *Module) Folders(fluxPath string) []string {
	if m.Files == nil {
		return nil
	}

	folders, _ := fs.Glob(m.Files, "infrastructure/*/*")
	for i, f := range folders {
		folders[i] = path.Join(path.Dir(scaffold.InfrastructurePath(fluxPath)), f)
	}

	return folders
}

// File is the module's file that shows that a repository has it, relative to root. Empty if there's
// none. What Flux applies doesn't count, since that's yours to move.
func (m *Module) File(root, folder string) string {
	for _, file := range m.Part().Paths(scaffold.Values{TalosPath: folder}) {
		if matches, _ := filepath.Glob(filepath.Join(root, file)); len(matches) > 0 {
			return file
		}
	}

	return ""
}

// ValueFiles are its files with the values for its Helm chart: the one in bootstrap/ that installs it, and the
// HelmRelease that Flux takes over with. Either is empty without one.
func (m *Module) ValueFiles(talosPath, fluxPath string) (install, release string) {
	for _, f := range m.FluxFiles(talosPath, fluxPath) {
		if path.Base(f) == "helm-release.yaml" {
			release = f
		}
	}

	return m.BootstrapFile(talosPath), release
}

// BootstrapFile is its file in bootstrap/, if it has one.
func (m *Module) BootstrapFile(talosPath string) string {
	if m.Files == nil {
		return ""
	}

	only, err := fs.Sub(m.Files, "bootstrap")
	if err != nil {
		return ""
	}

	entries, _ := fs.ReadDir(only, ".")
	if len(entries) == 0 {
		return ""
	}

	return scaffold.Part{Files: m.Files}.Paths(scaffold.Values{TalosPath: talosPath})[0]
}

// FlagNames are the names of the module's flags.
func (m *Module) FlagNames() []string {
	var names []string

	if m.Flag != "" {
		names = append(names, m.Flag)
	}

	if m.Flags != nil {
		fs := flag.NewFlagSet(m.Name, flag.ContinueOnError)
		m.Flags(fs)
		fs.VisitAll(func(f *flag.Flag) { names = append(names, f.Name) })
	}

	return names
}
