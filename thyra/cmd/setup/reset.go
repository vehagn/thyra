package setup

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	flag "github.com/spf13/pflag"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/cmd/registry"
	"github.com/vehagn/thyra/thyra/gates"
	"github.com/vehagn/thyra/thyra/git"
	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/internal/clusterdir"
	"github.com/vehagn/thyra/thyra/modules/flux"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// ResetUsage is the help of thyra reset.
const ResetUsage = `usage: thyra reset [--scaffold] [--keep-keys all|secure-boot|none] [--yes]

Start over in this repository, so that thyra init and thyra bootstrap begin from scratch. What
they left here is moved to .thyra.reset-<time>/, which git ignores. Nothing is deleted, so you can
do that yourself once you don't need it any more. The machines aren't touched.

  · The keys in .thyra/ are kept, as well as the boot media and images made with them, unless you
    pick something else when we ask, or with --keep-keys. We first tell you what new keys mean
    for machines that have the old ones
  · With --keep-keys secure-boot, only the Secure Boot keys are kept. You then don't have to enrol
    new ones on your machines, though you need new boot media
  · zot is stopped if it runs on this machine. If it was started from another folder, we ask first
  · With --scaffold, the Talos documents (machineconfig/), bootstrap/, and what init wrote for
    Flux are moved as well. thyra init and thyra bootstrap offer the same if they find those`

// CmdReset moves the old files aside, so that thyra init starts from nothing.
func CmdReset(fs *flag.FlagSet) cli.RunIn {
	documents := fs.Bool("scaffold", false, "also move the Talos documents (machineconfig/), bootstrap/, and what init wrote for Flux")
	keepKeys := fs.String("keep-keys", keepAll, "which keys in .thyra/ to keep, either all, secure-boot (only the Secure Boot keys), or none (we ask if you leave this out, and with --yes they're all kept)")
	yes := fs.Bool("yes", false, "don't ask")

	return func(_ context.Context, w *workspace.Workspace, _ []string) error {
		p := ui.NewPrompter(*yes)
		if !p.Yes && !p.Interactive() {
			return errors.New("we need your OK to start over. Run it on a terminal, or pass --yes")
		}

		r := restart{documents: *documents, ask: true}

		if fs.Changed("keep-keys") {
			var err error
			if r.keepKeys, err = parseKeepKeys(*keepKeys); err != nil {
				return err
			}
		}

		ui.Section("Reset %s", w.Root)

		if err := r.run(p, w); err != nil {
			return err
		}

		ui.Box("Next", "Run `thyra init` or `thyra bootstrap` to start again")

		return nil
	}
}

// keepOrRestart shows the settings of a cluster that is set up here already, and asks
// whether to go on with them or to start over. With --yes, or not on a terminal, they stay.
// Settings it can't read are an error, unless you start over.
func keepOrRestart(p *ui.Prompter, g git.Repo, o *Options) error {
	w, err := workspace.Open(g.Dir)
	if errors.Is(err, os.ErrNotExist) { // a clone, say
		w, err = &workspace.Workspace{Root: g.Dir, Context: v1alpha1.NewContext("local", v1alpha1.ContextSpec{
			Repository: v1alpha1.RepositorySpec{Branch: g.Branch(), Path: o.Path},
		})}, nil
	}

	if err != nil || !workspace.Exists(clusterdir.ClusterFilePath(w)) {
		return err
	}

	question, keep := "Keep these settings, or start over?", ui.Choice{Name: "keep", About: "continue with these settings (to change one, press Ctrl-C and edit its file)"}

	inv, broken := render.LoadInventory(w.ClusterDir())

	switch {
	case broken == nil:
		showSettings(w, inv)
	case !p.Interactive():
		return broken
	default:
		ui.Warn("%s", ui.Capitalise(broken.Error()))
		question, keep = "Stop here, or start over?", ui.Choice{Name: "stop", About: "so that you can fix that first"}
	}

	if o.KeepSettings {
		return broken
	}

	pick, err := p.Choose(question, []ui.Choice{
		keep, {Name: "restart", About: "answer all the questions again. The old files are moved aside, and you can keep the keys"},
	}, keep.Name)
	if err != nil {
		return err
	}

	if pick == keep.Name {
		return broken
	}

	if !o.given["path"] {
		o.Path = w.Path()
	}

	return restart{documents: true}.run(p, w)
}

// Which keys stay when you start over.
const (
	keepAll        = "all"
	keepSecureBoot = "secure-boot"
	keepNone       = "none"
)

// parseKeepKeys reads --keep-keys, which was true or false before it had names.
func parseKeepKeys(s string) (string, error) {
	switch s {
	case keepAll, keepSecureBoot, keepNone:
		return s, nil
	case "true":
		return keepAll, nil
	case "false":
		return keepNone, nil
	}

	return "", fmt.Errorf("--keep-keys has to be %s, %s, or %s, not %q", keepAll, keepSecureBoot, keepNone, s)
}

// restart moves what init and bootstrap left in a repository aside, so that they begin from
// nothing again: what .thyra/ knows of the cluster, but for the keys.
type restart struct {
	// documents says that what init wrote outside .thyra/ goes too.
	documents bool
	// keepKeys says which keys stay, keepAll say; empty asks.
	keepKeys string
	// ask asks before anything moves. Where machines may run the cluster, it always does.
	ask bool
}

// notKeys is what .thyra/ knows of a cluster. The rest is keys, and what is made with them:
// boot media, zot's images.
var notKeys = []string{
	workspace.ContextFile, workspace.StateDir, workspace.WaitingDir, workspace.RenderDir, workspace.TalosConfig, workspace.KubeConfig,
}

func (r restart) run(p *ui.Prompter, w *workspace.Workspace) error {
	keep, err := r.keys(p, w)
	if err != nil {
		return err
	}

	goes, what, err := r.goes(w, keep)
	if err != nil {
		return err
	}

	aside := workspace.DirName + ".reset-" + time.Now().Format("20060102-150405")
	ui.Info("These files will be moved to %s/, which git ignores: %s", aside, what)

	forgets := (r.documents || keep != keepAll) && sayForgets(w)

	if (r.ask || forgets) && !p.Yes {
		ok, err := p.YesNo("Start over?", false)
		if err != nil {
			return err
		}

		if !ok {
			return errors.New("stopped, and nothing has changed")
		}
	}

	if err := stopZot(p, w); err != nil {
		return err
	}

	// Before anything is in it: the keys may be.
	if err := ignoreResets(w.Root); err != nil {
		return err
	}

	if r.documents {
		_, synced := syncedFiles(w)

		for _, list := range yourLists(w) {
			if err := scaffold.DropResources(w.Root, list, synced); err != nil {
				return err
			}
		}
	}

	if err := moveAside(w.Root, aside, goes); err != nil {
		return err
	}

	ui.OK("The old files are in %s/. Delete it once you don't need them any more", aside)
	sayWaiting(filepath.Join(w.Root, aside, workspace.DirName, workspace.WaitingDir))

	return nil
}

// goes are the files that move aside, from the repository's root, and what they are.
func (r restart) goes(w *workspace.Workspace, keep string) (files []string, what string, err error) {
	in := func(f string) string { return path.Join(workspace.DirName, f) }

	switch keep {
	case keepAll:
		what = workspace.DirName + "/ without the keys"

		for _, f := range notKeys {
			files = append(files, in(f))
		}
	case keepSecureBoot:
		what = workspace.DirName + "/ without the Secure Boot keys"

		entries, err := os.ReadDir(w.Dir())
		if err != nil {
			return nil, "", err
		}

		for _, f := range entries {
			if f.Name() != workspace.SecureBootDir {
				files = append(files, in(f.Name()))
			}
		}
	default:
		what, files = workspace.DirName+"/ with the keys", []string{workspace.DirName}
	}

	if !r.documents {
		return files, what, nil
	}

	own, flux := initDocuments(w)
	if len(flux) > 0 {
		what = fmt.Sprintf("%d files init wrote for Flux, %s", len(flux), what)
	}

	return slices.Concat(files, own, flux), strings.Join(append(own, what), ", "), nil
}

// sayForgets warns about the machines that may still run the cluster, and reports whether there are any.
func sayForgets(w *workspace.Workspace) bool {
	machines := enrolledMachines(w)
	if len(machines) == 0 {
		return false
	}

	ui.Warn("%s may still run this cluster. If you start over, Thyra forgets the machines and leaves them running", strings.Join(machines, ", "))

	if w.Has(workspace.SecretsBundle) {
		name := "<name>"
		if len(machines) == 1 {
			name = machines[0]
		}

		ui.Hint("To use a machine again, first wipe it while Thyra still knows it, with %s", ui.Code("thyra node reset "+name+" --graceful=false --reboot"))
	}

	return true
}

// sayWaiting says how the machines go on that have booted, but aren't installed yet. They run from their
// boot media with keys that nothing here has any more.
func sayWaiting(dir string) {
	waiting, _ := os.ReadDir(dir)
	if len(waiting) == 0 {
		return
	}

	names := make([]string, len(waiting))
	for i, d := range waiting {
		names[i] = d.Name()
	}

	ui.Hint("%s %s booted, but not installed yet. Turn %s off and on, and Thyra finds %[3]s again", strings.Join(names, ", "), ui.Plural(len(names), "is", "are"), ui.Plural(len(names), "it", "them"))
}

// keys settles which keys stay, and says what new ones mean for those that may not.
func (r restart) keys(p *ui.Prompter, w *workspace.Workspace) (string, error) {
	secureBoot := w.Has(workspace.SecureBootDir)

	switch {
	case r.keepKeys == keepAll:
		return keepAll, nil
	case r.keepKeys == keepSecureBoot && !secureBoot:
		return "", fmt.Errorf("there are no Secure Boot keys to keep in %s/%s, so nothing has changed", workspace.DirName, workspace.SecureBootDir)
	}

	var lost []string

	for _, k := range [][2]string{
		{workspace.SecretsBundle, "The cluster's keys: you can't reach a cluster that has the old ones any more, only wipe it from the boot media"},
		{workspace.SecureBootDir, "The Secure Boot keys: a machine with the old ones doesn't boot anything new until you enrol the new ones there, and can't read what it has encrypted"},
		{workspace.NodesDir, "The private CA and the tokens: your boot media stop working, so we build new ISOs for you to write"},
		{workspace.FluxSSHDir, "The SSH key for Flux: you have to add the new one to the repository"},
	} {
		if w.Has(k[0]) && (k[0] != workspace.SecureBootDir || r.keepKeys != keepSecureBoot) {
			lost = append(lost, k[1])
		}
	}

	if len(lost) > 0 {
		ui.Warn("If you replace the keys:")

		for _, l := range lost {
			ui.Say("     · %s", l)
		}
	}

	switch {
	case r.keepKeys == keepSecureBoot:
		return keepSecureBoot, nil
	case len(lost) == 0:
		return keepAll, nil
	case r.keepKeys != "":
		return r.keepKeys, nil
	case secureBoot && len(lost) > 1:
		return p.Choose("Which keys do you want to keep?", []ui.Choice{
			{Name: keepAll, About: "use all of them again, as well as the boot media you have"},
			{Name: keepSecureBoot, About: "only the Secure Boot keys, so that you don't have to enrol new ones. We replace the others"},
			{Name: keepNone, About: "replace all of them"},
		}, keepAll)
	}

	yes, err := p.YesNo("Keep the keys in .thyra/?", true)
	if err != nil || yes {
		return keepAll, err
	}

	return keepNone, nil
}

// initDocuments are the paths of what init wrote outside .thyra/: the cluster's folder and
// bootstrap/, and the files Flux applies. What is yours beside those isn't among them.
func initDocuments(w *workspace.Workspace) (own, applied []string) {
	own = []string{w.Path(), clusterdir.ClusterFile(w)}

	// The repository itself is the cluster's folder: only what Thyra reads of it.
	if path.Clean(w.Path()) == "." {
		own = []string{render.ClusterFile, gates.File, "common", "controlplane", "worker", render.ClassesFolder, render.MachinesFolder}
	}

	synced, applied := syncedFiles(w)
	yours := yourLists(w)

	for _, list := range scaffold.FluxLists(synced) {
		if !slices.Contains(yours, list) {
			applied = append(applied, list)
		}
	}

	gone := func(p string) bool { return !workspace.Exists(filepath.Join(w.Root, p)) }

	return slices.DeleteFunc(append(own, scaffold.BootstrapPath(w.Path())), gone), slices.DeleteFunc(applied, gone)
}

// syncedFiles is the folder that Flux syncs, and the files that init may have written for it.
func syncedFiles(w *workspace.Workspace) (folder string, files []string) {
	folder = cmp.Or(flux.SyncPath(w), "clusters/"+clusterdir.ClusterName(w))

	for _, m := range NewModules(&Options{}) {
		files = append(files, m.FluxFiles(w.Path(), folder)...)
	}

	return folder, files
}

// yourLists are the lists of what Flux applies that have something of yours in them. They stay, without
// init's files.
func yourLists(w *workspace.Workspace) []string {
	synced, files := syncedFiles(w)

	return slices.DeleteFunc(scaffold.FluxLists(synced), func(list string) bool {
		return !workspace.Exists(filepath.Join(w.Root, list)) || scaffold.ListsOnly(w.Root, list, files)
	})
}

// moveAside moves those of paths that are there from root to the same places in its folder
// aside. A folder that leaves empty goes: git doesn't keep one either.
func moveAside(root, aside string, paths []string) error {
	for _, p := range paths {
		from, to := filepath.Join(root, p), filepath.Join(root, aside, p)
		if !workspace.Exists(from) {
			continue
		}

		if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
			return err
		}

		if err := os.Rename(from, to); err != nil {
			return err
		}

		for dir := path.Dir(p); dir != "." && os.Remove(filepath.Join(root, dir)) == nil; {
			dir = path.Dir(dir)
		}
	}

	return nil
}

// enrolledMachines are the machines the Cluster names in machines/.
func enrolledMachines(w *workspace.Workspace) []string {
	files, _ := filepath.Glob(w.ClusterDir("machines", "*.yaml"))

	var names []string
	for _, f := range files {
		names = append(names, strings.TrimSuffix(filepath.Base(f), ".yaml"))
	}

	return names
}

// stopZot removes zot's container when Thyra runs it here. One that another checkout started on the
// same port may be in use, so we ask first. Without podman or docker, there's nothing to stop.
func stopZot(p *ui.Prompter, w *workspace.Workspace) error {
	if w.Context.Spec.Zot == nil {
		return nil
	}

	engine, err := imager.Engine()
	if err != nil {
		return nil //nolint:nilerr // then we haven't started it either
	}

	zots, err := registry.Zots(engine)
	if err != nil {
		ui.Warn("Couldn't check if zot is running (%v)", err)

		return nil
	}

	for _, z := range zots {
		if !z.Of(w) {
			if !z.InTheWay(w) {
				continue
			}

			ui.Warn("zot is also running here for another folder, %s (container %s, port %s)", z.Dir, z.Name, z.Port)
			ui.Hint("If a cluster still uses it, its machines have to pull straight from the registries once it's stopped")

			ok, err := p.YesNo("Stop that one too?", z.Dir != "" && !workspace.Exists(z.Dir))
			if err != nil {
				return err
			}

			if !ok {
				ui.Hint("You can stop it later with %s", ui.Code(engine+" rm -f "+z.Name))

				continue
			}
		}

		if out, err := exec.Command(engine, "rm", "-f", z.Name).CombinedOutput(); err != nil {
			ui.Warn("Couldn't stop zot (container %s): %v %s", z.Name, err, strings.TrimSpace(string(out)))

			continue
		}

		ui.OK("Stopped zot (container %s)", z.Name)
	}

	return nil
}

// ignoreResets keeps the folders reset moves .thyra/ to out of git.
func ignoreResets(root string) error {
	path := filepath.Join(root, ".gitignore")

	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	const line = "/" + workspace.DirName + ".reset-*/"

	if strings.Contains(string(data), line) {
		return nil
	}

	if len(data) > 0 && !strings.HasSuffix(string(data), "\n") {
		data = append(data, '\n')
	}

	data = append(data, "# .thyra/ as thyra reset left it: secrets, never in git.\n"+line+"\n"...)

	return os.WriteFile(path, data, 0o644)
}
