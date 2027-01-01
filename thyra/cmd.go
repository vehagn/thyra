package main

import (
	"context"
	"errors"
	"fmt"
	"image/color"
	"io"
	"slices"

	"charm.land/fang/v2"
	"charm.land/lipgloss/v2"
	"github.com/spf13/cobra"

	"github.com/vehagn/thyra/thyra/cmd/backup"
	"github.com/vehagn/thyra/thyra/cmd/bootstrap"
	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/cmd/cluster"
	"github.com/vehagn/thyra/thyra/cmd/flash"
	"github.com/vehagn/thyra/thyra/cmd/images"
	"github.com/vehagn/thyra/thyra/cmd/registry"
	"github.com/vehagn/thyra/thyra/cmd/setup"
	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/ui"
)

// newRoot is thyra's command tree.
func newRoot() *cobra.Command {
	cobra.EnableCommandSorting = false

	root := &cobra.Command{
		Use:   "thyra",
		Short: "Talos clusters from a git repository",
		Long: `Thyra sets up a Kubernetes cluster on Talos machines from a git repository on your computer,
and keeps the machines in sync with what you commit there.

Run it in the cluster's repository, which is the folder with .thyra/. The cluster's keys are in
there, and git ignores them, so make sure to back them up with thyra backup.`,
		Example: `# A cluster from scratch, in a new or existing git repository
thyra init my-cluster
thyra bootstrap my-cluster

# Take a look at the cluster
thyra status

# Apply a change after you've edited and committed it
thyra plan
thyra sync

# Add another machine
thyra node add node-4`,
		Args: knownCommand,
		RunE: func(c *cobra.Command, _ []string) error {
			if ui.Stderr.Styled {
				ui.Print(cli.Banner(true))
			}

			return c.Help()
		},
	}

	root.AddGroup(
		&cobra.Group{ID: "start", Title: "Start a cluster"},
		&cobra.Group{ID: "run", Title: "Run it"},
		&cobra.Group{ID: "images", Title: "Images"},
		&cobra.Group{ID: "thyra", Title: "Thyra itself"},
	)

	root.AddCommand(in("start",
		cli.Command("init [folder]", "Set up a repository for a new cluster", setup.InitUsage, setup.CmdInit),
		cli.Command("bootstrap [folder]", "Bring up a cluster from scratch", bootstrap.Usage, bootstrap.Cmd),
		cli.Command("reset", "Move the old files aside and start over in this repository", setup.ResetUsage, setup.CmdReset),
	)...)
	root.AddCommand(in("run",
		cli.Command("status", "Show how the cluster is doing", cluster.StatusUsage, cluster.CmdStatus),
		cli.Command("plan", "Show what a sync would change", cluster.PlanUsage, cluster.CmdPlan),
		aboutMachines(cli.Command("sync [machine...]", "Apply the last commit to the machines", cluster.SyncUsage, cluster.CmdSync)),
		nodeGroup(),
		cli.Command("kubeconfig", "Get access to Kubernetes, for kubectl", "", cluster.CmdKubeConfig),
		cli.Command("talosconfig", "Get access to the machines, for talosctl", "", cluster.CmdTalosConfig),
		cli.Command("backup [file or folder]", "Back up the cluster's keys and etcd to an encrypted file", backup.BackupUsage, backup.CmdBackup),
		cli.Command("restore <file>", "Restore the cluster's keys from a backup", backup.RestoreUsage, backup.CmdRestore),
	)...)
	root.AddCommand(in("images",
		alias("talos", group("os", "The machines' OS images: installers, extensions, and signing keys",
			extensionsGroup(),
			cli.Command("installer", "Build and push your own installers, one for each set of extensions", "", images.CmdInstaller),
			cli.Command("cluster-builds", "Have the cluster build the installers for new versions of the OS, with Flux", setup.ClusterBuildsUsage, setup.CmdClusterBuilds),
			cli.Command("sign", "Sign the installers that are already in the registry", "", images.CmdSign),
			cli.Command("keys", "Create the signing keys for Secure Boot", "", images.CmdTalosKeys),
			cli.Command("schematic", "Show the cluster's Image Factory schematic and its ID, or register it", "", images.CmdSchematic),
			cli.Command("registry-login <host>", "Save a login that the machines can pull images with", "", registry.CmdLogin),
		)),
		group("zot", "A registry cache for the machines",
			cli.Command("up", "Set up zot, and run it here with podman or docker", "", registry.CmdZotUp),
			cli.Command("down", "Stop zot here, and keep its images", "", registry.CmdZotDown),
			cli.Command("status", "Show if zot is running, and which images it has", "", registry.CmdZotStatus),
			cli.Command("config", "Write the settings for zot and the machines without starting it", "", registry.CmdZotConfig),
			cli.Command("bundle <folder>", "Create a folder for running zot on another host, e.g. a NAS", "", registry.CmdZotBundle),
			cli.Command("cluster", "Run zot in the cluster, with Flux or helm", "", setup.CmdZotCluster),
		),
		aboutMachines(cli.Command("render <machine>...", "Render and check machine configs", "", cluster.CmdRender)),
	)...)
	root.AddCommand(in("thyra",
		cli.Command("ca [name or IP...]", "Create a private CA and a certificate for Thyra", "", setup.CmdCA),
		cli.Command("version", "Show the version of Thyra, and the Talos version it's made for", "", cli.CmdVersion),
	)...)

	root.SetHelpCommandGroupID("thyra")
	root.SetCompletionCommandGroupID("thyra")

	root.SilenceErrors, root.SilenceUsage = true, true

	return root
}

func extensionsGroup() *cobra.Command {
	return group("extensions", "System extensions for all the machines, for a class, or for one of them",
		alias("ls", cli.Command("list", "List the extensions and installer of each machine, and what it's running", "", images.CmdExtensionsList)),
		cli.Command("available [word]", "List the official extensions you can add", "", images.CmdExtensionsAvailable),
		cli.Command("add <name>...", "Add extensions to every machine, or only to some with --class or --machine", "", images.CmdExtensionsAdd),
		alias("rm", cli.Command("remove <name>...", "Remove extensions from every machine, or only from some with --class or --machine", "", images.CmdExtensionsRemove)),
	)
}

// nodeGroup is thyra node: the cluster's machines, coming and going, and their boot media.
func nodeGroup() *cobra.Command {
	return group("node", "Add, replace, and remove machines, and create their boot media",
		alias("ls", cli.Command("list", "List the cluster's machines, and how they're doing", cluster.NodeListUsage, cluster.CmdNodeList)),
		cli.Command("add <name>...", "Add machines to a running cluster", bootstrap.NodeAddUsage, bootstrap.CmdNodeAdd),
		aboutMachines(cli.Command("replace <name>", "Install a machine again, or put another one in its place", bootstrap.NodeReplaceUsage, bootstrap.CmdNodeReplace)),
		aboutMachines(alias("rm", cli.Command("remove <name>", "Take a machine out of the cluster for good", bootstrap.NodeRemoveUsage, bootstrap.CmdNodeRemove))),
		aboutMachines(cli.Command("address <name> [address/prefix]", "Give a machine a static address", bootstrap.NodeAddressUsage, bootstrap.CmdNodeAddress)),
		aboutMachines(cli.Command("reset <name>", "Wipe a machine, and nothing else (git still lists it)", bootstrap.NodeResetUsage, bootstrap.CmdNodeReset)),
		cli.Command("iso <name>", "Build a machine's boot ISO", "", images.CmdNodeISO),
		aboutMachines(cli.Command("flash <name or file> [disk]", "Write a boot ISO to a USB stick, SD card, or eMMC, and read it back", flash.Usage, flash.Cmd)),
	)
}

// execute runs thyra the way a person does: help, errors and completions styled by fang.
func execute(ctx context.Context) error {
	root := newRoot()

	var quiet error

	quieten(root, &quiet)

	if err := fang.Execute(ctx, root,
		fang.WithVersion(cli.Version+" (Talos "+distro.DefaultTalosVersion()+")"),
		fang.WithColorSchemeFunc(colourScheme),
		fang.WithErrorHandler(errorHandler),
	); err != nil {
		return err
	}

	return quiet
}

// quieten keeps the errors that print nothing (a Ctrl-C, an exit code) away from fang,
// and returns them through quiet. Before its error handler runs, fang asks the terminal
// for its background colour on standard input; after a Ctrl-C at a question, the read
// still waiting there took the terminal's reply, so thyra sat silent until the ask
// timed out, or for good, rather than end.
func quieten(c *cobra.Command, quiet *error) {
	if run := c.RunE; run != nil {
		c.RunE = func(cmd *cobra.Command, args []string) error {
			err := run(cmd, args)
			if cli.IsInterrupt(err) {
				fmt.Fprintln(cmd.ErrOrStderr(), "interrupted")

				*quiet = err

				return nil
			}

			if _, ok := errors.AsType[cli.ExitCode](err); ok {
				*quiet = err

				return nil
			}

			return err
		}
	}

	for _, sub := range c.Commands() {
		quieten(sub, quiet)
	}
}

// errorHandler is fang's, quiet about a Ctrl-C: the person knows they pressed it.
func errorHandler(w io.Writer, styles fang.Styles, err error) {
	if cli.IsInterrupt(err) {
		fmt.Fprintln(w, "interrupted")

		return
	}

	if _, ok := errors.AsType[cli.ExitCode](err); ok {
		return // the code says it all
	}

	styles.ErrorText = styles.ErrorText.Transform(ui.Capitalise)
	fang.DefaultErrorHandler(w, styles, err)
}

// colourScheme is fang's, with the colours of the rest of thyra's output: the door's
// orange for the program, green commands, yellow flags.
func colourScheme(c lipgloss.LightDarkFunc) fang.ColorScheme {
	cs := fang.AnsiColorScheme(c)
	cs.Program = lipgloss.Color("173")
	cs.Command = lipgloss.Green
	cs.Flag = lipgloss.Yellow
	cs.Title = lipgloss.Cyan
	cs.Argument = color.Color(lipgloss.Yellow)

	return cs
}

// aboutMachines completes the names of the cluster's machines.
func aboutMachines(c *cobra.Command) *cobra.Command {
	c.ValidArgsFunction = func(_ *cobra.Command, have []string, _ string) ([]string, cobra.ShellCompDirective) {
		return slices.DeleteFunc(cli.MachineNames(), func(n string) bool { return slices.Contains(have, n) }), cobra.ShellCompDirectiveNoFileComp
	}

	return c
}

// knownCommand is for commands with subcommands of their own: no argument but one of those.
func knownCommand(c *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}

	c.SuggestionsMinimumDistance = 2

	err := fmt.Errorf("there's no command %s %s", c.CommandPath(), args[0])
	if like := c.SuggestionsFor(args[0]); len(like) > 0 {
		return fmt.Errorf("%w. Did you mean %s %s?", err, c.CommandPath(), like[0])
	}

	return fmt.Errorf("%w. You can list them all with %s --help", err, c.CommandPath())
}

func group(use, short string, subs ...*cobra.Command) *cobra.Command {
	c := &cobra.Command{Use: use, Short: short, Args: knownCommand, RunE: func(c *cobra.Command, _ []string) error { return c.Help() }}
	c.AddCommand(subs...)

	return c
}

func in(id string, cmds ...*cobra.Command) []*cobra.Command {
	for _, c := range cmds {
		c.GroupID = id
	}

	return cmds
}

func alias(name string, c *cobra.Command) *cobra.Command {
	c.Aliases = []string{name}

	return c
}
