package setup

import (
	"cmp"
	"fmt"
	"strings"

	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/internal/clusterdir"
	"github.com/vehagn/thyra/thyra/modules"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// showSettings shows what thyra goes by where .thyra/context.yaml and cluster.yaml are there
// already.
func showSettings(w *workspace.Workspace, inv *render.Inventory) {
	spec, t := inv.Spec, inv.Spec.OS

	runs := t.Version
	if d, err := distro.Get(t.Distribution); err == nil {
		runs = d.Title + " " + t.Version
	}

	if t.ExtensionsVersion != "" {
		runs += ", extensions " + t.ExtensionsVersion
	}

	installer := t.Installer
	if installer == "" {
		installer = "the Image Factory"
	}

	addresses := "DHCP (reserve one for each machine)"
	if spec.Network.Static() {
		addresses = "static (we ask for each machine)"
	}

	machines := "none yet"
	if n := len(inv.Machines); n > 0 {
		names := make([]string, n)
		for i, m := range inv.Machines {
			names[i] = m.Name
		}

		machines = strings.Join(names, ", ")
	}

	files := clusterdir.ClusterFile(w)
	if w.Has(workspace.ContextFile) { // a clone has none yet
		files += " and .thyra/" + workspace.ContextFile
	}

	ui.Section("Settings")
	ui.Hint("Detected existing %s with config:", files)

	rows := [][2]string{
		{"cluster", inv.Cluster.Name},
		{"endpoint", cmp.Or(spec.Endpoint, "the first control plane, once it has booted")},
		{"OS", runs},
		{"installer", installer},
		{"Secure Boot", secureBootWords(t.SecureBoot, clusterdir.Settled(w, clusterdir.EncryptionFile))},
		{"addresses", addresses},
		{"machines", machines},
		{"Thyra", cmp.Or(spec.Enrolment.URL, cmp.Or(w.Context.Spec.Thyra.URL, "not set"))},
		{"git", "branch " + w.Branch() + ", folder " + w.Path() + "/"},
	}

	l := NewModules(&Options{})
	for _, m := range l {
		m.On = Installed(w).has(m.Name)
	}

	showRows(append(rows, l.rows(func(m *modules.Module) string { return moduleFile(w, m) })...))
}

// secureBootWords says whether the cluster has Secure Boot, and encrypted disks, which take it.
func secureBootWords(on, encrypted bool) string {
	switch {
	case on && encrypted:
		return "yes, with encrypted disks"
	case on:
		return "yes, without encrypted disks"
	}

	return "no"
}

// rows say for each module, or list of them to pick from, what the cluster has.
func (l Modules) rows(about func(*modules.Module) string) [][2]string {
	var rows [][2]string

	for _, m := range l {
		short, _, _ := strings.Cut(m.Title, " (")

		switch {
		case m.On && m.Choice != "":
			rows = append(rows, [2]string{moduleChoices[m.Choice].title, about(m)})
		case m.On:
			what := about(m)
			if what == m.Title { // it's in the first column already
				what = "yes"
			}

			rows = append(rows, [2]string{short, what})
		case m.Choice == "":
			rows = append(rows, [2]string{short, "no"})
		}
	}

	return rows
}

func showRows(rows [][2]string) {
	width := 12
	for _, row := range rows {
		width = max(width, len(row[0]))
	}

	for _, row := range rows {
		ui.Say("     %s %s", ui.Style(ui.Dim, fmt.Sprintf("%-*s", width, row[0])), row[1])
	}
}
