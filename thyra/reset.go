package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/gates"
	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/workspace"
)

const resetUsage = `usage: thyra reset [--scaffold] [--keep-keys=false] [--yes]

Start this repository over, so that thyra init and thyra bootstrap begin from nothing
again. What they left here moves to .thyra.reset-<time>/, which git ignores. Nothing is
deleted: do that yourself once you are sure. Machines are not touched.

  · the keys in .thyra/ stay, with the boot media and images made with them, unless you
    say no when it asks, or give --keep-keys=false. It says first what new keys mean for
    machines that know the old ones
  · zot stops, when thyra runs it here
  · with --scaffold, the Talos documents (machineconfig/), bootstrap/ and what init wrote
    for Flux go too. thyra init and thyra bootstrap offer the same where they find those`

func cmdReset(args []string) error {
	fs := flag.NewFlagSet("reset", flag.ContinueOnError)
	documents := fs.Bool("scaffold", false, "the Talos documents (machineconfig/), bootstrap/ and what init wrote for Flux go too")
	keepKeys := fs.Bool("keep-keys", true, "keep the keys in .thyra/ (default: asked; with --yes they stay)")
	yes := fs.Bool("yes", false, "don't ask")

	if _, err := parseArgs(fs, args); err != nil {
		return err
	}

	w, err := needWorkspace()
	if err != nil {
		return err
	}

	p := newPrompter(*yes)
	if !p.yes && !p.interactive() {
		return errors.New("reset: run it on a terminal, or pass --yes")
	}

	r := restart{documents: *documents, ask: true}

	fs.Visit(func(f *flag.Flag) {
		if f.Name == "keep-keys" {
			r.keepKeys = keepKeys
		}
	})

	section("Reset %s", w.Root)

	if err := r.run(p, w); err != nil {
		return err
	}

	box("Next", "Run `thyra init` or `thyra bootstrap` to start again")

	return nil
}

// keepOrRestart shows the settings of a cluster that is set up here already, and asks
// whether to go on with them or to start over. With --yes, or not on a terminal, they stay.
// Settings it can't read are an error, unless you start over.
func keepOrRestart(p *prompter, g gitRepo, o *bootstrapOptions) error {
	w, err := workspace.Open(g.dir)
	if errors.Is(err, os.ErrNotExist) { // a clone, say
		w, err = &workspace.Workspace{Root: g.dir, Context: v1alpha1.NewContext("local", v1alpha1.ContextSpec{
			Repository: v1alpha1.RepositorySpec{Branch: g.branch(), Path: o.path},
		})}, nil
	}

	if err != nil || !fileExists(filepath.Join(w.ClusterDir(), render.ClusterFile)) {
		return err
	}

	question, keep := "Keep these settings, or start over", choice{"keep", "go on with them (to change one, stop with Ctrl-C and edit its file)"}

	inv, broken := render.LoadInventory(w.ClusterDir())

	switch {
	case broken == nil:
		showSettings(w, inv)
	case !p.interactive():
		return broken
	default:
		warnf("%v", broken)
		question, keep = "Stop here, or start over", choice{"stop", "to mend that first"}
	}

	pick, err := p.choose(question, []choice{
		keep, {"restart", "answer every question again; what is here moves aside, and you are asked whether the keys stay"},
	}, keep.name)
	if err != nil {
		return err
	}

	if pick == keep.name {
		return broken
	}

	if !o.set["path"] {
		o.path = w.Path()
	}

	return restart{documents: true}.run(p, w)
}

// restart moves what init and bootstrap left in a repository aside, so that they begin from
// nothing again: what .thyra/ knows of the cluster, but for the keys.
type restart struct {
	// documents says that what init wrote outside .thyra/ goes too.
	documents bool
	// keepKeys says whether the keys stay; nil asks.
	keepKeys *bool
	// ask asks before anything moves. Where machines may run the cluster, it always does.
	ask bool
}

// notKeys is what .thyra/ knows of a cluster. The rest is keys, and what is made with them:
// boot media, zot's images.
var notKeys = []string{
	workspace.ContextFile, workspace.StateDir, workspace.WaitingDir, workspace.RenderDir, workspace.TalosConfig, workspace.KubeConfig,
}

func (r restart) run(p *prompter, w *workspace.Workspace) error {
	keep, err := r.keys(p, w)
	if err != nil {
		return err
	}

	what, goes := workspace.DirName+"/ with the keys", []string{workspace.DirName}

	if keep {
		what, goes = workspace.DirName+"/ without the keys", nil

		for _, f := range notKeys {
			goes = append(goes, path.Join(workspace.DirName, f))
		}
	}

	if r.documents {
		own, flux := initDocuments(w)
		goes = slices.Concat(goes, own, flux)

		if len(flux) > 0 {
			what = fmt.Sprintf("%d files init wrote for Flux, %s", len(flux), what)
		}

		what = strings.Join(append(own, what), ", ")
	}

	aside := workspace.DirName + ".reset-" + time.Now().Format("20060102-150405")
	infof("these move to %s/, which git ignores: %s", aside, what)

	machines := enrolledMachines(w)
	forgets := len(machines) > 0 && (r.documents || !keep)

	if forgets {
		warnf("%s may still run this cluster. Starting over leaves a machine as it is, and forgets it", strings.Join(machines, ", "))

		if w.Has(workspace.SecretsBundle) {
			name := "<name>"
			if len(machines) == 1 {
				name = machines[0]
			}

			hintf("to use one again, wipe it first, while thyra still knows it: %s", code("thyra node reset "+name+" --graceful=false --reboot"))
		}
	}

	if (r.ask || forgets) && !p.yes {
		ok, err := p.yesNo("Start over?", false)
		if err != nil {
			return err
		}

		if !ok {
			return errors.New("not started over: everything is as it was")
		}
	}

	stopZot(w)

	// Before anything is in it: the keys may be.
	if err := ignoreResets(w.Root); err != nil {
		return err
	}

	if err := moveAside(w.Root, aside, goes); err != nil {
		return err
	}

	okf("%s/ has what was here; delete it once you are sure", aside)

	// They run from their boot media with keys that nothing here has any more.
	if waiting, _ := os.ReadDir(filepath.Join(w.Root, aside, workspace.DirName, workspace.WaitingDir)); len(waiting) > 0 {
		names := make([]string, len(waiting))
		for i, d := range waiting {
			names[i] = d.Name()
		}

		hintf("%s waited for an install disk: switched off and on, a machine asks for a config again", strings.Join(names, ", "))
	}

	return nil
}

// keys settles whether the keys stay, and says what new ones mean if they may not.
func (r restart) keys(p *prompter, w *workspace.Workspace) (bool, error) {
	if r.keepKeys != nil && *r.keepKeys {
		return true, nil
	}

	var lost []string

	for _, k := range [][2]string{
		{workspace.SecretsBundle, "Talos secrets: a cluster that runs with the old ones is out of reach, for thyra, talosctl and kubectl. Its machines can only be wiped from their boot media, and installed again"},
		{workspace.SecureBootDir, "Secure Boot keys: a machine whose firmware has the old ones enrolled boots nothing signed with new ones, until you enrol those there"},
		{workspace.NodesDir, "private CA and tokens: boot media written so far stop working. They are built again, and you flash them again"},
	} {
		if w.Has(k[0]) {
			lost = append(lost, k[1])
		}
	}

	if len(lost) == 0 {
		return true, nil
	}

	warnf("what new keys mean:")

	for _, l := range lost {
		say("     · %s", l)
	}

	if r.keepKeys != nil {
		return false, nil
	}

	return p.yesNo("Keep the keys in .thyra/?", true)
}

// initDocuments are the paths of what init wrote outside .thyra/: the cluster's folder and
// bootstrap/, and the files Flux applies. What is yours beside those isn't among them.
func initDocuments(w *workspace.Workspace) (own, flux []string) {
	own = []string{w.Path()}

	// The repository itself is the cluster's folder: only what Thyra reads of it.
	if path.Clean(w.Path()) == "." {
		own = []string{render.ClusterFile, gates.File, "common", "controlplane", "worker", render.ClassesFolder, render.MachinesFolder}
	}

	synced := "clusters/" + workspaceClusterName(w)

	if data, err := os.ReadFile(filepath.Join(w.Root, scaffold.BootstrapPath, "20-flux.yaml")); err == nil {
		if m := syncPath.FindSubmatch(data); m != nil {
			synced = string(m[1])
		}
	}

	gone := func(p string) bool { return !fileExists(filepath.Join(w.Root, p)) }

	return slices.DeleteFunc(append(own, scaffold.BootstrapPath), gone), slices.DeleteFunc(scaffold.FluxFiles(synced), gone)
}

// syncPath finds the folder Flux syncs in the FluxInstance that bootstrap/ starts it with.
var syncPath = regexp.MustCompile(`(?m)^\s+path: (\S+)$`)

// moveAside moves those of paths that are there from root to the same places in its folder
// aside. A folder that leaves empty goes: git doesn't keep one either.
func moveAside(root, aside string, paths []string) error {
	for _, p := range paths {
		from, to := filepath.Join(root, p), filepath.Join(root, aside, p)
		if !fileExists(from) {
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
	files, _ := filepath.Glob(filepath.Join(w.ClusterDir(), "machines", "*.yaml"))

	var names []string
	for _, f := range files {
		names = append(names, strings.TrimSuffix(filepath.Base(f), ".yaml"))
	}

	return names
}

// stopZot removes zot's container when thyra runs it here; without podman or docker, or
// without the container, there is nothing to stop.
func stopZot(w *workspace.Workspace) {
	if w.Context.Spec.Zot == nil {
		return
	}

	engine, err := imager.Engine()
	if err != nil {
		return
	}

	name := zotContainer(w)
	if exec.Command(engine, "inspect", name).Run() != nil {
		return
	}

	if out, err := exec.Command(engine, "rm", "-f", name).CombinedOutput(); err != nil {
		warnf("zot (container %s) still runs: %v %s", name, err, strings.TrimSpace(string(out)))

		return
	}

	okf("stopped zot (container %s)", name)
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
