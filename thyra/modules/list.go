package modules

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	flag "github.com/spf13/pflag"

	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/workspace"
)

// List is modules in the order that thyra init asks about them: every one there is, or those of a cluster.
type List []*Module

// Of are the modules that a choice is between.
func (l List) Of(choice *Choice) List {
	return slices.DeleteFunc(slices.Clone(l), func(m *Module) bool { return m.Choice != choice })
}

// On are the modules that the cluster has.
func (l List) On() List {
	return slices.DeleteFunc(slices.Clone(l), func(m *Module) bool { return !m.On })
}

// Has reports whether one of them has that name.
func (l List) Has(name string) bool {
	return slices.ContainsFunc(l, func(m *Module) bool { return m.Name == name })
}

// Names are the names of the modules.
func (l List) Names() []string {
	names := make([]string, len(l))
	for i, m := range l {
		names[i] = m.Name
	}

	return names
}

// Parts are what the modules add to the repository.
func (l List) Parts() []scaffold.Part {
	parts := make([]scaffold.Part, len(l))
	for i, m := range l {
		parts[i] = m.Part()
	}

	return parts
}

// In turns on the modules that a repository has, by the files that they leave there.
func (l List) In(w *workspace.Workspace) List {
	for _, m := range l {
		m.On = m.File(w.Root, w.Path()) != ""

		if m.Here != nil && !m.On {
			_, m.On = m.Here(w)
		}
	}

	// One to pick from that has no files is what Talos does by itself.
	for _, m := range l {
		if m.Choice != nil && m.Files == nil {
			m.On = len(l.Of(m.Choice).On()) == 0
		}
	}

	return l
}

// Flags adds the flags of all the modules.
func (l List) Flags(fs *flag.FlagSet) {
	for _, m := range l {
		if m.Choice != nil && fs.Lookup(m.Choice.Flag) == nil {
			from := l.Of(m.Choice)
			from[0].On = true

			about := make([]string, len(from))
			for i, x := range from {
				about[i] = x.Name + " (" + x.Usage + ")"
			}

			fs.Var(pick{from}, m.Choice.Flag, m.Choice.Usage+", either "+strings.Join(about, " or "))
		}

		if m.Flag != "" {
			fs.BoolVar(&m.On, m.Flag, false, m.Usage)
		}

		if m.Flags != nil {
			m.Flags(fs)
		}
	}
}

// pick is a flag that turns on one of its modules, and turns off the others.
type pick struct{ from List }

func (p pick) Type() string { return "string" }

func (p pick) String() string {
	if on := p.from.On(); len(on) > 0 {
		return on[0].Name
	}

	return ""
}

func (p pick) Set(name string) error {
	if !p.from.Has(name) {
		return errors.New("it has to be " + strings.Join(p.from.Names(), " or "))
	}

	for _, m := range p.from {
		m.On = m.Name == name
	}

	return nil
}

// Ask asks about the modules of a stage, and sets those up that the cluster gets.
func (l List) Ask(ui UI, c *Cluster, stage Stage, again bool) error {
	asked := map[*Choice]bool{}

	for _, m := range l {
		if m.Stage != stage {
			continue
		}

		if m.Choice == nil {
			if err := m.ask(ui, c, again); err != nil {
				return err
			}
		} else if !asked[m.Choice] {
			asked[m.Choice] = true

			if err := l.choose(ui, m.Choice); err != nil {
				return err
			}
		}

		if !m.On {
			continue
		}

		if m.Setup != nil {
			if err := m.Setup(ui, c); err != nil {
				return err
			}
		}
	}

	return nil
}

// choose asks for one of the modules that a choice is between, unless its flag did.
func (l List) choose(ui UI, c *Choice) error {
	from := l.Of(c)

	if !ui.Given(c.Flag) {
		options := make([]Option, len(from))
		for i, m := range from {
			options[i] = Option{Name: m.Name, About: m.About}
		}

		name, err := ui.Choose(c.Question, options, pick{from}.String())
		if err != nil {
			return err
		}

		if err := (pick{from}).Set(name); err != nil {
			return err
		}
	}

	for _, m := range from {
		if f := m.given(ui); f != "" && !m.On {
			return fmt.Errorf("--%s only works with --%s %s", f, c.Flag, m.Name)
		}
	}

	return nil
}

// ask asks whether the cluster gets a module, unless a flag says so.
func (m *Module) ask(ui UI, c *Cluster, again bool) (err error) {
	switch {
	case m.Flag != "" && ui.Given(m.Flag):
		return nil
	case m.Flag == "" && m.given(ui) != "":
		m.On = true

		return nil
	case m.Ask != nil:
		m.On, err = m.Ask(ui, c, again)

		return err
	}

	question, def := m.Question(c)
	if again {
		def = m.On
	}

	m.On, err = ui.YesNo(question, def)

	return err
}

// given is the first of the module's flags that was used, or empty.
func (m *Module) given(ui UI) string {
	for _, f := range m.FlagNames() {
		if ui.Given(f) {
			return f
		}
	}

	return ""
}
