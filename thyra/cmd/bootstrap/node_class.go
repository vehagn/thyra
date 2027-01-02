package bootstrap

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/siderolabs/talos/pkg/machinery/constants"
	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/cmd/images"
	"github.com/vehagn/thyra/thyra/hardware"
	"github.com/vehagn/thyra/thyra/internal/clusterdir"
	"github.com/vehagn/thyra/thyra/netdocs"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/ui"
)

// What a new machine can get instead of the settings of a class, or on top of them.
const (
	sameSettings = "same"
	ownSettings  = "different"
)

// settings are what a new machine gets on top of what every machine does: those of its classes, in
// that order, and then maybe its own.
type settings struct {
	classes []string
	differs bool
}

// newSettings are the ones that were picked by name.
func newSettings(picks []string) settings {
	return settings{
		classes: slices.DeleteFunc(slices.Clone(picks), func(p string) bool { return p == sameSettings || p == ownSettings }),
		differs: slices.Contains(picks, ownSettings),
	}
}

// names is what you'd pick to get these.
func (s settings) names() []string {
	names := slices.Clone(s.classes)
	if s.differs {
		names = append(names, ownSettings)
	}

	if len(names) == 0 {
		return []string{sameSettings}
	}

	return names
}

// ownFiles are the files in common/ that a machine that differs has documents instead of.
var ownFiles = []string{installFile, linksFile, clusterdir.VolumesFile}

// ownDocs are what a machine has instead of one of those files, and what they say in a few words.
type ownDocs struct {
	docs  []string
	about string
}

// ownPatches are the documents of a machine that differs, as patches of its Machine.
func (hw *machineHardware) ownPatches() ([]yaml.Node, error) {
	var docs []string
	for _, f := range ownFiles {
		docs = append(docs, hw.own[f].docs...)
	}

	return decodeDocs(docs...)
}

func decodeDocs(docs ...string) ([]yaml.Node, error) {
	out := make([]yaml.Node, len(docs))

	for i, d := range docs {
		if err := yaml.Unmarshal([]byte(d), &out[i]); err != nil {
			return nil, err
		}

		doc := out[i]
		out[i] = *doc.Content[0]
		out[i].HeadComment = strings.TrimSpace(doc.HeadComment + "\n" + out[i].HeadComment)
	}

	return out, nil
}

// isNew reports whether nothing in git says yet what a machine gets: it neither comes back nor
// takes the place of another.
func (b *bootstrapper) isNew(name string) (bool, error) {
	previous, err := b.previous(name)

	return previous == nil && err == nil, err
}

// checkClasses refuses a class of --class that isn't there.
func (b *bootstrapper) checkClasses() error {
	for i, c := range b.o.Classes {
		if slices.Contains(b.o.Classes[:i], c) {
			return fmt.Errorf("--class names %s twice", c)
		}

		if err := images.CheckClass(b.w, c); err != nil {
			return err
		}
	}

	return nil
}

// addClasses gives a new machine those of --class, or the ones you've picked for it.
func (b *bootstrapper) addClasses(m *v1alpha1.Machine) error {
	isNew, err := b.isNew(m.Metadata.Name)
	if !isNew || err != nil {
		return err
	}

	if m.Spec.Classes = slices.Clone(b.o.Classes); len(m.Spec.Classes) == 0 {
		m.Spec.Classes = slices.Clone(b.picked[m.Metadata.Name].classes)
	}

	return nil
}

// pickClasses asks what each new machine gets before it has a boot ISO, since the extensions of its
// classes have to be on that. names are all the machines that this run is about.
func (b *bootstrapper) pickClasses(names []string) error {
	classes, err := render.Classes(b.w.ClusterDir())
	if err != nil || len(classes) == 0 || len(b.o.Classes) > 0 || !b.p.Interactive() {
		return err
	}

	asked, def := false, settings{}

	// The first machines of a cluster with one class are most likely of that class, and may not reach us
	// without its extensions.
	if len(b.inv.Machines) == 0 && len(classes) == 1 && len(b.inv.Classes[classes[0]].Extensions) > 0 {
		def.classes = classes
	}

	for _, n := range b.missing(names) {
		isNew, err := b.isNew(n)
		if err != nil {
			return err
		}

		if !isNew {
			continue
		}

		if !asked {
			asked = true

			if !b.adding { // it has listed the settings
				ui.Section("Settings")
			}

			ui.Hint("The boot medium gets the extensions that go with the settings you pick")
		}

		pick, err := b.askSettings(n, classes, def, nil)
		if err != nil {
			return err
		}

		b.picked[n], def = pick, pick
	}

	return nil
}

// pickSettings is what a machine that joins a cluster gets: the same as every other one, that
// and some classes, or also a disk, partitions and port names of its own. It asks unless you've
// said so in this run. settled are the machines before it.
func (b *bootstrapper) pickSettings(w *waitingMachine, settled []*waitingMachine) error {
	isNew, err := b.isNew(w.name())
	if !isNew || err != nil {
		return err
	}

	if len(b.o.Classes) > 0 { // maybe other ones than in the last run
		w.doc.Spec.Classes = slices.Clone(b.o.Classes)

		return nil
	}

	if !b.adding || !b.p.Interactive() {
		return nil
	}

	pick, ok := b.picked[w.name()]
	if !ok {
		classes, err := render.Classes(b.w.ClusterDir())
		if err != nil {
			return err
		}

		// It may have some from a run that was interrupted.
		if pick, err = b.askSettings(w.name(), classes, settings{classes: w.doc.Spec.Classes}, settled); err != nil {
			return err
		}
	}

	w.doc.Spec.Classes = slices.Clone(pick.classes)

	if pick.differs {
		w.hw.differs, w.hw.own = true, map[string]ownDocs{}
	}

	return nil
}

// askSettings asks which settings a machine gets. Only one that joins a cluster can have its own,
// since a bootstrap takes the first machine's for every one.
func (b *bootstrapper) askSettings(name string, classes []string, def settings, settled []*waitingMachine) (settings, error) {
	options := []ui.Choice{{Name: sameSettings, About: "what every machine gets", Alone: true}}
	if b.adding {
		options[0].About += ", as listed under Settings"
	}

	for _, c := range classes {
		options = append(options, ui.Choice{Name: c, About: b.aboutClass(c, settled)})
	}

	if b.adding {
		options = append(options, ui.Choice{Name: ownSettings, About: "we ask about its disk, partitions, and port names"})
	}

	picks, err := b.p.ChooseSeveral("Which settings should "+name+" get?", options, def.names())

	return newSettings(picks), err
}

// aboutClass says where a class is, which extensions it has, and which machines have it.
func (b *bootstrapper) aboutClass(class string, settled []*waitingMachine) string {
	about := b.w.Path(render.ClassesFolder, class) + "/"

	var extensions []string
	for _, e := range b.inv.Classes[class].Extensions {
		extensions = append(extensions, path.Base(e))
	}

	about += ui.Prefixed(", with ", strings.Join(extensions, ", "))

	var like []string

	for _, m := range b.inv.Machines {
		if slices.Contains(m.Classes, class) {
			like = append(like, m.Name)
		}
	}

	for _, w := range settled {
		if slices.Contains(w.classes(), class) {
			like = append(like, w.name())
		}
	}

	if len(like) > 0 {
		about += ", like " + strings.Join(like, ", ")
	}

	return about
}

// ownVolumes settles the partitions of a machine that differs: those that every machine gets,
// or its own instead. It reports whether it asked about them one by one.
func (b *bootstrapper) ownVolumes(w *waitingMachine) (asked bool, err error) {
	delete(w.hw.own, clusterdir.VolumesFile)

	cfg, err := b.config(w)
	if err != nil {
		return false, err
	}

	shared, names := hardware.Volumes(cfg), []string{}
	for _, v := range shared {
		names = append(names, v.Name)
	}

	talos, _ := cfg.Volumes().ByName(constants.EphemeralPartitionLabel)
	limited := talos.Provisioning().MaxSize().IsPresent() || talos.Provisioning().RelativeMaxSize().IsPresent()

	if limited {
		names = append(names, "a limit for Talos")
	}

	if len(names) > 0 {
		if same, err := b.p.YesNo(fmt.Sprintf("Should %s get the same partitions as the others? (%s)", w.name(), strings.Join(names, ", ")), true); err != nil || same {
			return false, err
		}
	}

	x, err := b.askVolumes(w)
	if err != nil {
		return false, err
	}

	about := "all of " + w.hw.disk.ID + " for Talos"

	var docs []string

	if x != nil {
		docs, about = x.docs, x.who()
	}

	ui.OK("%s", ui.Capitalise(about))

	if x != nil {
		x.sayLeft(w.hw.report.Disks)
	}

	var drop []string
	for _, v := range shared {
		drop = append(drop, dropDoc(v.Kind, v.Name))
	}

	if limited && !slices.ContainsFunc(docs, func(d string) bool { return strings.Contains(d, "\nkind: VolumeConfig\n") }) {
		drop = append(drop, talosVolumeDoc("Talos gets all of the disk.", "100%"))
	}

	if docs = slices.Concat(drop, docs); len(docs) > 0 {
		w.hw.own[clusterdir.VolumesFile] = ownDocs{docs, about}
	}

	return true, nil
}

// ownLinkNames keeps the names of a machine that differs from the others, whose names are known,
// by bus path. links are its own with a name and a bus path.
func (b *bootstrapper) ownLinkNames(w *waitingMachine, known map[string]string, links []hardware.Link) error {
	// It waits with the name that the others have for this port.
	if known[w.hw.lease.Alias] != "" {
		w.hw.lease.Alias = w.hw.aliases[w.hw.lease.Link]
	}

	var docs []string

	names, free := 0, map[string]string{}
	for alias, bus := range known {
		free[alias] = bus
	}

	for _, l := range links {
		alias := w.hw.aliases[l.Name]
		delete(free, alias)

		if known[alias] != l.BusPath {
			docs = append(docs, busAliasDoc(alias, l.BusPath))
			names++
		}
	}

	common, err := netdocs.ReadLinks(b.w.ClusterDir(), nil)
	if err != nil {
		return err
	}

	for _, alias := range slices.Sorted(maps.Keys(free)) {
		if w.hw.linkCalled(alias) != nil { // by its MAC
			continue
		}

		// Talos gives a port one name, the first by the alphabet.
		if slices.ContainsFunc(w.hw.report.Links, func(l hardware.Link) bool { return l.BusPath == free[alias] }) {
			docs = append(docs, dropDoc("LinkAliasConfig", alias))
		}

		if slices.ContainsFunc(common, func(d netdocs.Doc) bool {
			return d.Name == alias || d.Parent == alias || slices.Contains(d.Links, alias)
		}) {
			ui.Warn("The other machines have a network on %s, but %s doesn't have a port with that name, so it can't join it", alias, w.name())
		}
	}

	if len(docs) > 0 {
		w.hw.own[linksFile] = ownDocs{docs, fmt.Sprintf("%d %s", names, ui.Plural(names, "port name", "port names"))}
	}

	return nil
}

// nameClass asks what to call the type of a machine that differs. Its settings then go into a class
// of that name, for the next one like it, and otherwise into its own Machine.
func (b *bootstrapper) nameClass(w *waitingMachine) error {
	if len(w.hw.own) == 0 {
		return nil
	}

	classes, err := render.Classes(b.w.ClusterDir())
	if err != nil {
		return err
	}

	ui.Section("%s's settings", w.name())
	ui.Hint("If you have more machines like this one, you can give the type a name, and pick these settings")
	ui.Hint("by that name the next time")

	none := "Enter: only for " + w.name()

	name, err := b.p.AskValid("What should this type of machine be called? (e.g. gpu)", none, func(v string) error {
		switch {
		case v == none:
			return nil
		case slices.Contains(classes, v):
			return fmt.Errorf("%s already exists", v)
		case v == sameSettings || v == ownSettings: // of pickSettings
			return fmt.Errorf("Pick another name than %s", v)
		case v == "y" || v == "n" || v == "yes" || v == "no":
			return errors.New("Type a name, or press Enter")
		}

		return render.CheckClass(v)
	})
	if err != nil {
		return err
	}

	if name != none {
		return b.makeClass(w, name)
	}

	for _, f := range ownFiles {
		if d, ok := w.hw.own[f]; ok {
			ui.Item(b.machinePath(w.name()), d.about)
		}
	}

	return nil
}

// makeClass writes the settings of a machine that differs into a class, and gives it that.
func (b *bootstrapper) makeClass(w *waitingMachine, class string) error {
	dir := filepath.Join(render.ClassesFolder, class)
	if err := os.MkdirAll(b.w.ClusterDir(dir), 0o755); err != nil {
		return err
	}

	for _, f := range ownFiles {
		name := filepath.Join(dir, filepath.Base(f))
		file := b.w.ClusterDir(name)

		d, ok := w.hw.own[f]
		text := fmt.Sprintf("# What machines of the class %s get on top of %s. Thyra wrote this from %s's\n# hardware.\n", class, f, w.name())

		switch {
		case ok:
			text += "---\n" + strings.Join(d.docs, "---\n")
			ui.Item(b.w.Path(name), d.about)
		case f == installFile && len(w.hw.own) == 0: // git doesn't keep an empty folder
		default:
			if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}

			continue
		}

		if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
			return err
		}
	}

	w.hw.made = class

	return nil
}
