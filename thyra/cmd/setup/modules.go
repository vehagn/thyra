package setup

import (
	"github.com/vehagn/thyra/thyra/modules"
	"github.com/vehagn/thyra/thyra/modules/cilium"
	"github.com/vehagn/thyra/thyra/modules/flannel"
	"github.com/vehagn/thyra/thyra/modules/flux"
	"github.com/vehagn/thyra/thyra/modules/tuppr"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// NewModules are all the modules, in the order that thyra init asks about them. One that needs what
// another one settled comes after it: Flux installs tuppr, which upgrades Talos if the cluster
// builds the installers.
func NewModules(o *Options) modules.List {
	return modules.List{
		cilium.New(),
		flannel.New(),
		zotModule(o),
		flux.New(),
		installerModule(),
		tuppr.New(),
	}
}

// Installed are the modules in a repository.
func Installed(w *workspace.Workspace) modules.List {
	return NewModules(&Options{}).In(w).On()
}

// ModuleUI is the terminal, as a module sees it.
func ModuleUI(p *ui.Prompter, o *Options) modules.UI { return moduleUI{p, o} }

type moduleUI struct {
	p *ui.Prompter
	o *Options
}

func (u moduleUI) Interactive() bool      { return u.p.Interactive() }
func (u moduleUI) More(flag string) bool  { return u.o.more(u.p, flag) }
func (u moduleUI) Given(flag string) bool { return u.o.given[flag] }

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
