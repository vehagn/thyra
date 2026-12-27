package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	flag "github.com/spf13/pflag"
	"k8s.io/client-go/kubernetes"

	"github.com/vehagn/thyra/thyra/modules"
	"github.com/vehagn/thyra/thyra/modules/cilium"
	"github.com/vehagn/thyra/thyra/modules/flannel"
	"github.com/vehagn/thyra/thyra/modules/flux"
	"github.com/vehagn/thyra/thyra/modules/tuppr"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// newModules are the modules, in the order that thyra init asks about them. One that needs what
// another one settled comes after it: Flux installs tuppr, which upgrades Talos if the cluster
// builds the installers.
func newModules(o *bootstrapOptions) moduleList {
	return moduleList{cilium.New(), flannel.New(), zotModule(o), flux.New(), installerModule(), tuppr.New(defaultTalosVersion())}
}

// moduleChoices are the lists that exactly one module is picked from, by their flag.
var moduleChoices = map[string]struct{ title, question, usage string }{
	"cni": {"CNI", "Which CNI? (The network between pods)", "the network between pods"},
}

type moduleList []*modules.Module

// choice are the modules that a flag such as cni picks from.
func (l moduleList) choice(name string) moduleList {
	return slices.DeleteFunc(slices.Clone(l), func(m *modules.Module) bool { return m.Choice != name })
}

// on are the modules that the cluster has.
func (l moduleList) on() moduleList {
	return slices.DeleteFunc(slices.Clone(l), func(m *modules.Module) bool { return !m.On })
}

func (l moduleList) parts() []scaffold.Part {
	parts := make([]scaffold.Part, len(l))
	for i, m := range l {
		parts[i] = m.Part()
	}

	return parts
}

// flagNames are the flags of all of them.
func (l moduleList) flagNames() []string {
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
func (l moduleList) addFlags(fs *flag.FlagSet) {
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
type moduleChoice struct{ from moduleList }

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
func (l moduleList) ask(p *ui.Prompter, o *bootstrapOptions, c *modules.Cluster, stage modules.Stage, again bool) error {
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

// installed are the modules in a repository, by the files that they leave there.
func installed(w *workspace.Workspace) moduleList {
	l := newModules(&bootstrapOptions{})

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

// moduleFile is what a module is called, with the file that shows that a repository has it.
func moduleFile(w *workspace.Workspace, m *modules.Module) string {
	if z := w.Context.Spec.Zot; z != nil && m.Name == "zot" {
		return z.Address
	}

	if file := m.File(w.Root, w.Path()); file != "" {
		return m.Title + " (" + file + ")"
	}

	return m.Title
}

// has reports whether one of them has that name.
func (l moduleList) has(name string) bool {
	return slices.ContainsFunc(l, func(m *modules.Module) bool { return m.Name == name })
}

// fluxFiles are the modules' files that Flux applies, where it syncs that folder.
func fluxFiles(folder, synced string) []string {
	var out []string

	for _, m := range newModules(&bootstrapOptions{}) {
		own := m.Part().Paths(scaffold.Values{TalosPath: folder})

		for _, f := range m.Part().Paths(scaffold.Values{TalosPath: folder, FluxPath: synced}) {
			if !slices.Contains(own, f) {
				out = append(out, f)
			}
		}
	}

	return out
}

// moduleUI is the terminal, as a module sees it.
type moduleUI struct {
	p *ui.Prompter
	o *bootstrapOptions
}

func (u moduleUI) Interactive() bool     { return u.p.Interactive() }
func (u moduleUI) More(flag string) bool { return u.o.more(u.p, flag) }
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

// moduleRun is a bootstrap, as a module sees it.
type moduleRun struct {
	b      *bootstrapper
	bundle *secrets.Bundle
}

func (r moduleRun) Workspace() *workspace.Workspace { return r.b.w }

func (r moduleRun) Kubernetes() (kubernetes.Interface, error) { return adminKube(r.bundle, r.b.inv) }

func (r moduleRun) Pushed(who string) (bool, error) { return r.b.canPull(who) }

func (moduleRun) Done(what, about string) { ui.Item(what, about) }

// kubernetes has each module do what it needs once Kubernetes answers.
func (r moduleRun) kubernetes(ctx context.Context) error {
	for _, m := range installed(r.b.w) {
		if m.Kubernetes == nil {
			continue
		}

		if err := m.Kubernetes(ctx, r); err != nil {
			return fmt.Errorf("%s: %w", m.Title, err)
		}
	}

	return nil
}

// ready says if a file in bootstrap/ can be applied now. One that no module has is yours, and can.
func (r moduleRun) ready(name string) (bool, error) {
	for _, m := range installed(r.b.w) {
		if m.Ready != nil && filepath.Base(m.BootstrapFile()) == name {
			return m.Ready(r)
		}
	}

	return true, nil
}
