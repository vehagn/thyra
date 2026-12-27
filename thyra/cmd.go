package main

import (
	"context"
	"errors"
	"fmt"
	"image/color"
	"io"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"charm.land/fang/v2"
	"charm.land/lipgloss/v2"
	"github.com/spf13/cobra"
	flag "github.com/spf13/pflag"

	"github.com/vehagn/thyra/thyra/workspace"
)

// run is what a command does with its arguments, once its flags are parsed. ctx ends on Ctrl-C.
type run func(ctx context.Context, args []string) error

// runIn is a run in a cluster's repository.
type runIn func(ctx context.Context, w *workspace.Workspace, args []string) error

// leaf is a command. setup adds its flags, and returns what it does. usage is its help: a line
// on how to write it, and after an empty line the rest.
func leaf[R run | runIn](use, short, usage string, setup func(*flag.FlagSet) R) *cobra.Command {
	c := &cobra.Command{Use: use, Short: short}

	if _, about, ok := strings.Cut(usage, "\n\n"); ok {
		c.Long = strings.TrimSpace(about)
	}

	switch r := any(setup(c.Flags())).(type) {
	case run:
		c.RunE = func(c *cobra.Command, args []string) error { return r(c.Context(), args) }
	case runIn:
		c.RunE = func(c *cobra.Command, args []string) error {
			w, err := workspace.Find(".")
			if err != nil {
				return err
			}

			return r(c.Context(), w, args)
		}
	}

	return c
}

// aboutMachines completes the names of the cluster's machines.
func aboutMachines(c *cobra.Command) *cobra.Command {
	c.ValidArgsFunction = func(_ *cobra.Command, have []string, _ string) ([]string, cobra.ShellCompDirective) {
		return slices.DeleteFunc(machineNames(), func(n string) bool { return slices.Contains(have, n) }), cobra.ShellCompDirectiveNoFileComp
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
			if ui.styled {
				ui.print(banner(true))
			}

			return c.Help()
		},
	}

	root.AddGroup(
		&cobra.Group{ID: "start", Title: "Start a cluster"},
		&cobra.Group{ID: "run", Title: "Run it"},
		&cobra.Group{ID: "talos", Title: "Images"},
		&cobra.Group{ID: "thyra", Title: "Thyra itself"},
	)

	root.AddCommand(in("start",
		leaf("init [folder]", "Set up a repository for a new cluster", initUsage, cmdInit),
		leaf("bootstrap [folder]", "Bring up a cluster from scratch", bootstrapUsage, cmdBootstrap),
		leaf("reset", "Move the old files aside and start over in this repository", resetUsage, cmdReset),
	)...)
	root.AddCommand(in("run",
		leaf("status", "Show how the cluster is doing", statusUsage, cmdStatus),
		leaf("plan", "Show what a sync would change", planUsage, cmdPlan),
		aboutMachines(leaf("sync [machine...]", "Apply the last commit to the machines", syncUsage, cmdSync)),
		nodeGroup(),
		leaf("kubeconfig", "Get access to Kubernetes, for kubectl", "", cmdKubeConfig),
		leaf("talosconfig", "Get access to the machines, for talosctl", "", cmdTalosConfig),
		leaf("backup [file or folder]", "Back up the cluster's keys and etcd to an encrypted file", backupUsage, cmdBackup),
		leaf("restore <file>", "Restore the cluster's keys from a backup", restoreUsage, cmdRestore),
	)...)
	root.AddCommand(in("talos",
		group("talos", "The machines' Talos images: installers, extensions, and signing keys",
			extensionsGroup(),
			leaf("installer", "Build and push your own installers, one for each set of extensions", "", cmdInstaller),
			leaf("cluster-builds", "Have the cluster build the installers for new versions of Talos, with Flux", clusterBuildsUsage, cmdClusterBuilds),
			leaf("sign", "Sign the installers that are already in the registry", "", cmdSign),
			leaf("keys", "Create the signing keys for Secure Boot", "", cmdTalosKeys),
			leaf("schematic", "Show the cluster's Image Factory schematic and its ID, or register it", "", cmdSchematic),
			leaf("registry-login <host>", "Save a login that the machines can pull images with", "", cmdRegistryLogin),
		),
		group("zot", "A registry cache for the machines",
			leaf("up", "Set up zot, and run it here with podman or docker", "", cmdZotUp),
			leaf("down", "Stop zot here, and keep its images", "", cmdZotDown),
			leaf("status", "Show if zot is running, and which images it has", "", cmdZotStatus),
			leaf("config", "Write the settings for zot and the machines without starting it", "", cmdZotConfig),
			leaf("bundle <folder>", "Create a folder for running zot on another host, e.g. a NAS", "", cmdZotBundle),
			leaf("cluster", "Run zot in the cluster, with Flux or helm", "", cmdZotCluster),
		),
		aboutMachines(leaf("render <machine>...", "Render and check machine configs", "", cmdRender)),
	)...)
	root.AddCommand(in("thyra",
		leaf("ca [name or IP...]", "Create a private CA and a certificate for Thyra", "", cmdCA),
		leaf("version", "Show the version of Thyra, and the Talos version it's made for", "", cmdVersion),
	)...)

	root.SetHelpCommandGroupID("thyra")
	root.SetCompletionCommandGroupID("thyra")

	root.SilenceErrors, root.SilenceUsage = true, true

	return root
}

func extensionsGroup() *cobra.Command {
	return group("extensions", "System extensions for all the machines, or for one of them",
		alias("ls", leaf("list", "List the extensions and installer of each machine, and what it's running", "", cmdExtensionsList)),
		leaf("available [word]", "List the official extensions you can add", "", cmdExtensionsAvailable),
		leaf("add <name>...", "Add extensions to every machine, or to one with --machine", "", cmdExtensionsAdd),
		alias("rm", leaf("remove <name>...", "Remove extensions from every machine, or from one with --machine", "", cmdExtensionsRemove)),
	)
}

// nodeGroup is thyra node: the cluster's machines, coming and going, and their boot media.
func nodeGroup() *cobra.Command {
	return group("node", "Add, replace, and remove machines, and create their boot media",
		alias("ls", leaf("list", "List the cluster's machines, and how they're doing", nodeListUsage, cmdNodeList)),
		leaf("add <name>...", "Add machines to a running cluster", nodeAddUsage, cmdNodeAdd),
		aboutMachines(leaf("replace <name>", "Install a machine again, or put another one in its place", nodeReplaceUsage, cmdNodeReplace)),
		aboutMachines(alias("rm", leaf("remove <name>", "Take a machine out of the cluster for good", nodeRemoveUsage, cmdNodeRemove))),
		aboutMachines(leaf("address <name> [address/prefix]", "Give a machine a static address", nodeAddressUsage, cmdNodeAddress)),
		aboutMachines(leaf("reset <name>", "Wipe a machine, and nothing else (git still lists it)", nodeResetUsage, cmdNodeReset)),
		leaf("iso <name>", "Build a machine's boot ISO", "", cmdNodeISO),
		aboutMachines(leaf("flash <name or file> [disk]", "Write a boot ISO to a USB stick, SD card, or eMMC, and read it back", flashUsage, cmdFlash)),
	)
}

func alias(name string, c *cobra.Command) *cobra.Command {
	c.Aliases = []string{name}

	return c
}

// execute runs thyra the way a person does: help, errors and completions styled by fang.
func execute(ctx context.Context) error {
	root := newRoot()

	var quiet error

	quieten(root, &quiet)

	if err := fang.Execute(ctx, root,
		fang.WithVersion(version+" (Talos "+defaultTalosVersion()+")"),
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
			if isInterrupt(err) {
				fmt.Fprintln(cmd.ErrOrStderr(), "interrupted")

				*quiet = err

				return nil
			}

			if _, ok := errors.AsType[exitCode](err); ok {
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

// isInterrupt is a run ended by Ctrl-C, at a question or while it worked.
func isInterrupt(err error) bool {
	return errors.Is(err, errInterrupted) || errors.Is(err, context.Canceled)
}

// errorHandler is fang's, quiet about a Ctrl-C: the person knows they pressed it.
func errorHandler(w io.Writer, styles fang.Styles, err error) {
	if isInterrupt(err) {
		fmt.Fprintln(w, "interrupted")

		return
	}

	if _, ok := errors.AsType[exitCode](err); ok {
		return // the code says it all
	}

	styles.ErrorText = styles.ErrorText.Transform(capitalise)
	fang.DefaultErrorHandler(w, styles, err)
}

// capitalise starts a message with a capital letter when its first word is a plain
// lower-case word. fang title-cases the whole first word, which mangles a path
// (/Home/Runner/...) or a name such as RSA (Rsa). It also drops the full stop fang
// adds after a message that already ends in one, or in a question mark.
func capitalise(s string) string {
	for _, end := range []string{"?.", "!.", ".."} {
		if strings.HasSuffix(s, end) {
			s = s[:len(s)-1]

			break
		}
	}

	trimmed := strings.TrimLeftFunc(s, unicode.IsSpace)
	lead := s[:len(s)-len(trimmed)]
	end := strings.IndexFunc(trimmed, unicode.IsSpace)
	if end < 0 {
		end = len(trimmed)
	}
	word := trimmed[:end]
	if word == "" {
		return s
	}
	for _, r := range strings.TrimSuffix(word, ".") {
		if !unicode.IsLower(r) && !strings.ContainsRune("-:,'", r) {
			return s
		}
	}
	r, size := utf8.DecodeRuneInString(word)

	return lead + string(unicode.ToUpper(r)) + trimmed[size:]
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
