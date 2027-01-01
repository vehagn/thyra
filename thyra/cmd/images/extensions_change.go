package images

import (
	"context"
	"fmt"
	"strings"

	flag "github.com/spf13/pflag"

	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/extensions"
	"github.com/vehagn/thyra/thyra/git"
	"github.com/vehagn/thyra/thyra/internal/clusterdir"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// CmdExtensionsAdd adds official extensions to every machine (cluster.yaml), to those of a
// class (its Class) or to one (its Machine), writes the documents some need, and builds the installer.
func CmdExtensionsAdd(fs *flag.FlagSet) cli.RunIn {
	return changeExtensions(fs, "add", (*extensionsChange).add)
}

// CmdExtensionsRemove takes official extensions off every machine, off a class, or off one.
func CmdExtensionsRemove(fs *flag.FlagSet) cli.RunIn {
	return changeExtensions(fs, "remove", (*extensionsChange).remove)
}

// extensionsChange is one thyra os extensions add or remove.
type extensionsChange struct {
	w *workspace.Workspace
	// before is the cluster as it was.
	before *render.Inventory
	// of is who gets the extensions, or who loses them.
	of scope
	// noBuild and yes are flags.
	noBuild, yes bool
}

// changeExtensions is the command that changes the extensions by these names. change returns the message
// for the commit.
func changeExtensions(fs *flag.FlagSet, verb string, change func(*extensionsChange, context.Context, []string) (string, error)) cli.RunIn {
	machine := fs.String("machine", "", "only for this machine (spec.extensions in its Machine), instead of for every machine (cluster.yaml)")
	class := fs.String("class", "", "only for the machines of this class, i.e. a folder in classes/. Their boot ISOs get it too (spec.extensions in its class.yaml)")
	noBuild := fs.Bool("no-build", false, "don't build the installer now (you can do that later with thyra os installer --missing)")
	yes := fs.Bool("yes", false, "don't ask")

	return func(ctx context.Context, w *workspace.Workspace, names []string) error {
		if len(names) == 0 {
			return cli.Missing("the name of an extension", "thyra os extensions "+verb+" <name>... [--class <class>] [--machine <name>]")
		}

		before, err := render.LoadInventory(w.ClusterDir())
		if err != nil {
			return err
		}

		of, err := newScope(w, before, *machine, *class)
		if err != nil {
			return err
		}

		c := &extensionsChange{w: w, before: before, of: of, noBuild: *noBuild, yes: *yes}

		message, err := change(c, ctx, names)
		if err != nil {
			return err
		}

		return c.finish(ctx, message)
	}
}

// add adds the extensions with these names, or parts of names.
func (c *extensionsChange) add(ctx context.Context, typed []string) (string, error) {
	catalogue, err := readCatalogue(ctx, c.before)
	if err != nil {
		return "", err
	}

	names, err := extensions.Resolve(catalogue, typed)
	if err != nil {
		return "", err
	}

	if err := c.of.add(c.w, c.before, names); err != nil {
		return "", err
	}

	ui.Section("Config for the extensions")

	for _, n := range names {
		if err := addConfig(c.w, c.of.config(n), n, c.before.Spec.OS.ExtensionsVersionOrDefault()); err != nil {
			return "", err
		}
	}

	return git.CommitMessage(c.before.Cluster.Name, "feat", "add "+ui.List(names, "extensions")+ui.Prefixed(" to ", c.of.name)), nil
}

// remove removes the extensions with these names, or parts of names.
func (c *extensionsChange) remove(_ context.Context, typed []string) (string, error) {
	names := make([]string, len(typed))

	for i, t := range typed {
		var err error
		if names[i], err = c.of.find(c.before, t); err != nil {
			return "", err
		}
	}

	if err := c.of.edit(nil, names); err != nil {
		return "", err
	}

	ui.Item(c.w.Rel(c.of.file), "without "+strings.Join(names, ", "))

	for _, n := range names {
		config := c.of.config(n)

		docs, _ := extensions.ConfigFor(n)
		if has, _ := config.has(docs.Docs); has {
			ui.Warn("The config for %s is still in %s, so make sure to remove it in the same commit", n, config)
		}
	}

	return git.CommitMessage(c.before.Cluster.Name, "chore", "remove "+ui.List(names, "extensions")+ui.Prefixed(" from ", c.of.name)), nil
}

// finish builds the installers that the machines need now, and says what's next.
func (c *extensionsChange) finish(ctx context.Context, message string) error {
	after, err := render.LoadInventory(c.w.ClusterDir())
	if err != nil {
		return err
	}

	// A class may have a class.yaml only now.
	list, err := WriteMachineList(c.w)
	if err != nil {
		return err
	}

	if err := c.build(ctx, after); err != nil {
		return err
	}

	ui.Section("Next sync")

	if reinstalls := reinstalled(c.before, after); len(reinstalls) == 0 {
		ui.Hint("None of the machines have to be reinstalled")
	} else {
		ui.Hint("To apply this, thyra sync has to drain, reinstall, and restart %s%s. The Talos version",
			ui.List(reinstalls, "machines"), ui.Plural(len(reinstalls), "", ", one at a time"))
		ui.Hint("stays the same. If a machine comes back without its extensions, we stop there")
	}

	changed := c.w.Path()

	switch {
	case c.of.kind == everyone:
		changed = clusterdir.ClusterFile(c.w) + " " + changed
	case c.of.kind == ofClass && list != "":
		changed += " " + list
	}

	next := []string{"Take a look at the changes, before you commit and sync them by running",
		fmt.Sprintf("  `git add %s && git commit -m %q`", changed, message)}
	if ClusterBuilds(c.w) {
		next = append(next, "  `git push`", "  `"+followBuild(c.w)+"` (wait for the build)")
	}

	ui.Box("Next", append(next, "  `thyra sync`")...)

	return nil
}

// build builds the installers, unless the cluster does that or you don't want to.
func (c *extensionsChange) build(ctx context.Context, after *render.Inventory) error {
	if ClusterBuilds(c.w) {
		ui.Info("The cluster builds the installer once you've pushed the commit")

		return nil
	}

	if c.noBuild {
		return nil
	}

	if !c.yes {
		if ok, err := ui.NewPrompter(false).YesNo("Build the installer now? (The machines install from it)", true); !ok || err != nil {
			return err
		}
	}

	return EnsureInstallers(ctx, c.w, after, InstallerOptions{})
}

// reinstalled are the enrolled machines whose schematic the change moves.
func reinstalled(before, after *render.Inventory) []string {
	var out []string

	for _, m := range after.Machines {
		if old, ok := before.Machine(m.Name); ok && old.SchematicID != m.SchematicID {
			out = append(out, m.Name)
		}
	}

	return out
}
