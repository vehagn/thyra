package setup

import (
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	flag "github.com/spf13/pflag"

	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/modules"
	"github.com/vehagn/thyra/thyra/modules/cilium"
	"github.com/vehagn/thyra/thyra/modules/flannel"
	"github.com/vehagn/thyra/thyra/modules/flux"
	"github.com/vehagn/thyra/thyra/modules/installer"
	"github.com/vehagn/thyra/thyra/modules/tuppr"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// NewModules are the modules, in the order that thyra init asks about them. One that needs what
// another one settled comes after it: Flux installs tuppr, which upgrades Talos if the cluster
// builds the installers.
func NewModules(o *Options) Modules {
	return Modules{cilium.New(), flannel.New(), zotModule(o), flux.New(), installerModule(), tuppr.New(distro.DefaultTalosVersion())}
}

// moduleChoices are the lists that exactly one module is picked from, by their flag.
var moduleChoices = map[string]struct{ title, question, usage string }{
	"cni": {"CNI", "Which CNI? (The network between pods)", "the network between pods"},
}

// Modules are what a cluster can have: all the modules there are, or the ones in a repository.
type Modules []*modules.Module

// choice are the modules that a flag such as cni picks from.
func (l Modules) choice(name string) Modules {
	return slices.DeleteFunc(slices.Clone(l), func(m *modules.Module) bool { return m.Choice != name })
}

// on are the modules that the cluster has.
func (l Modules) on() Modules {
	return slices.DeleteFunc(slices.Clone(l), func(m *modules.Module) bool { return !m.On })
}

func (l Modules) parts() []scaffold.Part {
	parts := make([]scaffold.Part, len(l))
	for i, m := range l {
		parts[i] = m.Part()
	}

	return parts
}

// flagNames are the flags of all of them.
func (l Modules) flagNames() []string {
	var names []string

	for _, m := range l {
		if m.Choice != "" && !slices.Contains(names, m.Choice) {
			names = append(names, m.Choice)
		}

		names = append(names, m.FlagNames()...)
	}

	return names
}

// addFlags adds the modules' flags.
func (l Modules) addFlags(fs *flag.FlagSet) {
	for _, m := range l {
		if m.Choice != "" && fs.Lookup(m.Choice) == nil {
			from := l.choice(m.Choice)
			from[0].On = true

			about := make([]string, len(from))
			for i, x := range from {
				about[i] = x.Name + " (" + x.Usage + ")"
			}

			fs.Var(moduleChoice{from}, m.Choice, moduleChoices[m.Choice].usage+", either "+strings.Join(about, " or "))
		}

		if m.Flag != "" {
			fs.BoolVar(&m.On, m.Flag, false, m.Usage)
		}

		if m.Flags != nil {
			m.Flags(fs)
		}
	}
}

// moduleChoice is a flag that picks one of its modules.
type moduleChoice struct{ from Modules }

func (c moduleChoice) String() string {
	for _, m := range c.from {
		if m.On {
			return m.Name
		}
	}

	return ""
}

func (c moduleChoice) Type() string { return "string" }

func (c moduleChoice) Set(name string) error {
	i := slices.IndexFunc(c.from, func(m *modules.Module) bool { return m.Name == name })
	if i < 0 {
		names := make([]string, len(c.from))
		for i, m := range c.from {
			names[i] = m.Name
		}

		return errors.New("it has to be " + strings.Join(names, " or "))
	}

	for j, m := range c.from {
		m.On = i == j
	}

	return nil
}

// ask asks about the modules of a stage, and sets those up that the cluster gets.
func (l Modules) ask(p *ui.Prompter, o *Options, c *modules.Cluster, stage modules.Stage, again bool) error {
	asker, picked := moduleUI{p, o}, map[string]bool{}

	for _, m := range l {
		if m.Stage != stage {
			continue
		}

		switch given := slices.ContainsFunc(m.FlagNames(), func(f string) bool { return o.set[f] }); {
		case m.Choice != "":
			if picked[m.Choice] || o.set[m.Choice] {
				break
			}

			picked[m.Choice] = true
			from := moduleChoice{l.choice(m.Choice)}

			options := make([]ui.Choice, len(from.from))
			for i, x := range from.from {
				options[i] = ui.Choice{Name: x.Name, About: x.About}
			}

			name, err := p.Choose(moduleChoices[m.Choice].question, options, from.String())
			if err != nil {
				return err
			}

			if err := from.Set(name); err != nil {
				return err
			}
		case m.Flag == "" && given:
			m.On = true
		case m.Flag != "" && o.set[m.Flag]:
		default:
			var err error
			if m.On, err = askModule(asker, m, c, again); err != nil {
				return err
			}
		}

		if m.Choice != "" && !m.On {
			for _, f := range m.FlagNames() {
				if o.set[f] {
					return fmt.Errorf("--%s only works with --%s %s", f, m.Choice, m.Name)
				}
			}
		}

		if m.On && m.Setup != nil {
			if err := m.Setup(asker, c); err != nil {
				return err
			}
		}
	}

	return nil
}

func askModule(asker moduleUI, m *modules.Module, c *modules.Cluster, again bool) (bool, error) {
	if m.Ask != nil {
		return m.Ask(asker, c, again)
	}

	question, def := m.Question(c)
	if again {
		def = m.On
	}

	return asker.YesNo(question, def)
}

// Installed are the modules in a repository, by the files that they leave there.
func Installed(w *workspace.Workspace) Modules {
	l := NewModules(&Options{})

	for _, m := range l {
		m.On = m.File(w.Root, w.Path()) != "" || m.Here != nil && m.Here(w)
	}

	// One without files is what Talos does by itself.
	for name := range moduleChoices {
		if from := l.choice(name); len(from.on()) == 0 {
			for _, m := range from {
				m.On = m.Files == nil
			}
		}
	}

	return l.on()
}

// moduleFile is the file that shows that a repository has a module, after the module's name if it's one to
// pick from.
func moduleFile(w *workspace.Workspace, m *modules.Module) string {
	if z := w.Context.Spec.Zot; z != nil && m.Name == "zot" {
		return z.Address
	}

	switch file := m.File(w.Root, w.Path()); {
	case file != "" && m.Choice == "":
		return file
	case file != "":
		return m.Title + " (" + file + ")"
	}

	return m.Title
}

// has reports whether one of them has that name.
func (l Modules) has(name string) bool {
	return slices.ContainsFunc(l, func(m *modules.Module) bool { return m.Name == name })
}

// oldFluxFiles are those that earlier versions of thyra init wrote in the folder that Flux syncs, before
// each folder in infrastructure/ had a flux-ks.yaml. oldInfrastructure are those in there, from before
// tuppr/config/ and installer-builder/.
var (
	oldFluxFiles      = []string{"talos-installer.yaml", "tuppr.yaml", "tuppr-talos.yaml"}
	oldInfrastructure = []string{
		"talos-installer/job.yaml", "talos-installer/namespace.yaml", "talos-installer/kustomization.yaml",
		"talos-installer/flux-ks.yaml", "talos-installer/machines/kustomization.yaml",
		"tuppr/upgrades/kubernetes-upgrade.yaml", "tuppr/upgrades/kustomization.yaml", "tuppr/upgrades/flux-ks.yaml",
		"tuppr/talos/talos-upgrade.yaml", "tuppr/talos/kustomization.yaml", "tuppr/talos/flux-ks.yaml",
	}
)

// fluxFiles are the modules' files that Flux applies, where it syncs that folder. The lists of them
// aren't among these, since yours may be in there too.
func fluxFiles(folder, synced string) []string {
	var out []string

	for _, m := range NewModules(&Options{}) {
		own := m.Part().Paths(scaffold.Values{TalosPath: folder})

		for _, f := range m.Part().Paths(scaffold.Values{TalosPath: folder, FluxPath: synced}) {
			if !slices.Contains(own, f) && !slices.Contains(scaffold.FluxLists(synced), f) {
				out = append(out, f)
			}
		}
	}

	for _, f := range oldFluxFiles {
		out = append(out, path.Join(synced, f))
	}

	for _, f := range append([]string{installer.Name + "/machines/kustomization.yaml"}, oldInfrastructure...) {
		out = append(out, scaffold.InfrastructurePath(synced, f))
	}

	return out
}

// ModuleUI is the terminal, as a module sees it.
func ModuleUI(p *ui.Prompter, o *Options) modules.UI { return moduleUI{p, o} }

// moduleUI is the terminal, as a module sees it.
type moduleUI struct {
	p *ui.Prompter
	o *Options
}

func (u moduleUI) Interactive() bool     { return u.p.Interactive() }
func (u moduleUI) More(flag string) bool { return u.o.more(u.p, flag) }
func (u moduleUI) Given(flag string) bool {
	return u.o.set[flag]
}

func (u moduleUI) YesNo(question string, def bool) (bool, error) {
	return u.p.YesNo(question, def)
}

func (u moduleUI) Ask(question, def string, check func(string) error) (string, error) {
	return u.p.AskValid(question, def, check)
}

func (u moduleUI) Choose(question string, options []modules.Option, def string) (string, error) {
	list := make([]ui.Choice, len(options))
	for i, x := range options {
		list[i] = ui.Choice{Name: x.Name, About: x.About}
	}

	return u.p.Choose(question, list, def)
}

func (moduleUI) Hint(format string, a ...any) { ui.Hint(format, a...) }
func (moduleUI) Info(format string, a ...any) { ui.Info(format, a...) }
func (moduleUI) Warn(format string, a ...any) { ui.Warn(format, a...) }
func (moduleUI) Copy(line string)             { ui.Copy(line) }
