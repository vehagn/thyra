package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/workspace"
)

const resetUsage = `usage: thyra reset [--scaffold] [--force] [--yes]

Start this repository over: what thyra init and thyra bootstrap left here goes, so they
begin from nothing again. Machines are not touched.

  · .thyra/ moves aside to .thyra.reset-<time>/ (git ignores it), secrets and all: delete
    it yourself once you are sure. Machines that installed with them trust only them.
  · zot stops, when thyra runs it here
  · with --scaffold, the Talos documents (machineconfig/) and bootstrap/ go too; git has
    what was committed

It refuses while machineconfig/machines/ names machines, since they run with the secrets in
.thyra/; --force resets anyway.`

func cmdReset(args []string) error {
	fs := flag.NewFlagSet("reset", flag.ContinueOnError)
	withScaffold := fs.Bool("scaffold", false, "remove the Talos documents (machineconfig/) and bootstrap/ too")
	force := fs.Bool("force", false, "reset although machines are enrolled")
	yes := fs.Bool("yes", false, "don't ask")

	if _, err := parseArgs(fs, args); err != nil {
		return err
	}

	w, err := needWorkspace()
	if err != nil {
		return err
	}

	machines := enrolledMachines(w)
	if len(machines) > 0 && !*force {
		return fmt.Errorf("%d machine(s) are enrolled (%s): they run with the secrets in .thyra/; "+
			"reset only to start a new cluster (--force)", len(machines), strings.Join(machines, ", "))
	}

	aside := w.Dir() + ".reset-" + time.Now().Format("20060102-150405")

	section("Reset %s", w.Root)
	infof(".thyra/ moves to %s/, secrets and all", filepath.Base(aside))
	infof("this machine forgets the cluster (~/.config/thyra)")

	if w.Context.Spec.Zot != nil {
		infof("zot stops, if it runs here")
	}

	if *withScaffold {
		infof("%s/ and %s/ are removed", w.Path(), scaffold.BootstrapPath)
	}

	if len(machines) > 0 {
		warnf("%s keep running, and only the secrets moved aside reach them", strings.Join(machines, ", "))
	}

	p := newPrompter(*yes)
	ok := *yes

	if !ok {
		if !p.interactive() {
			return errors.New("reset: run it on a terminal, or pass --yes")
		}

		if ok, err = p.yesNo("Reset?", false); err != nil {
			return err
		}
	}

	if !ok {
		hintf("nothing changed")

		return nil
	}

	stopZot(w)

	if err := os.Rename(w.Dir(), aside); err != nil {
		return err
	}

	if err := ignoreResets(w.Root); err != nil {
		return err
	}

	okf(".thyra/ is %s/ now; delete it once you are sure", filepath.Base(aside))

	if *withScaffold {
		if err := os.RemoveAll(w.ClusterDir()); err != nil {
			return err
		}

		if err := os.RemoveAll(filepath.Join(w.Root, scaffold.BootstrapPath)); err != nil {
			return err
		}

		okf("removed %s/ and %s/", w.Path(), scaffold.BootstrapPath)
	}

	box("Next", "Run `thyra init` or `thyra bootstrap` to start again")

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
