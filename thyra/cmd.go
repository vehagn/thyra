package main

import (
	"context"
	"errors"
	"flag"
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
	"github.com/spf13/pflag"
)

// The commands are written against the standard library's flag package: each makes its
// flag set and parses it with parseArgs. Cobra shows, checks and completes those flags:
// newRoot runs each command once in describe mode, where parseArgs hands the flag set
// over instead of parsing, and adds its flags to the cobra command. When the command
// runs, cobra has parsed them; the command gets them back as --name=value and parses
// them again, as it always has.
var (
	describeMode bool
	described    *flag.FlagSet
	errDescribed = errors.New("described")
)

// leaf is a cobra command that runs a flag-package command.
func leaf(use, short string, run func(args []string) error) *cobra.Command {
	describeMode, described = true, nil
	_ = run(nil)
	fs := described
	describeMode, described = false, nil

	c := &cobra.Command{
		Use:   use,
		Short: short,
		RunE: func(c *cobra.Command, pos []string) error {
			var args []string

			c.Flags().Visit(func(f *pflag.Flag) {
				if f.Name != "help" {
					args = append(args, "--"+f.Name+"="+f.Value.String())
				}
			})

			return run(append(args, pos...))
		},
	}

	if fs != nil {
		c.Flags().AddGoFlagSet(fs)

		if use != "serve" && !strings.HasPrefix(use, "init") && !strings.HasPrefix(use, "bootstrap [") {
			for _, name := range elsewhere {
				if c.Flags().Lookup(name) != nil {
					_ = c.Flags().MarkHidden(name)
				}
			}
		}
	}

	return c
}

// long gives c the text of its usage, without the line that cobra writes itself.
func long(c *cobra.Command, usage string) *cobra.Command {
	c.Long = strings.TrimSpace(usage[strings.Index(usage, "\n\n"):])

	return c
}

// aboutMachines completes the names of the cluster's machines.
func aboutMachines(c *cobra.Command) *cobra.Command {
	c.ValidArgsFunction = func(_ *cobra.Command, have []string, _ string) ([]string, cobra.ShellCompDirective) {
		_ = applyWorkspace()

		return slices.DeleteFunc(machineNames(), func(n string) bool { return slices.Contains(have, n) }), cobra.ShellCompDirectiveNoFileComp
	}

	return c
}

// byHand leaves commands out of the help: other commands do what they do, and they are for scripts
// and for when something is wrong.
func byHand(cmds ...*cobra.Command) []*cobra.Command {
	for _, c := range cmds {
		c.Hidden = true
	}

	return cmds
}

// elsewhere are the flags for a cluster repository that isn't the current folder. They would take
// up half of every command's help.
var elsewhere = []string{"repo", "branch", "path", "dir", "state-dir", "secrets", "talosconfig", "kubeconfig", "registry-auth", "url", "token", "ca-cert"}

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

	return fmt.Errorf("%w. %s --help shows them all", err, c.CommandPath())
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

// noWorkspace are the commands that don't take their settings from a workspace: init and
// bootstrap find their own, and the rest need none.
var noWorkspace = map[string]bool{
	"thyra": true, "help": true, "version": true, "completion": true, "man": true,
	"__complete": true, "__completeNoDesc": true, "init": true, "bootstrap": true,
}

// newRoot is thyra's command tree. Before a command runs, the workspace's settings
// (.thyra, or the current cluster's) go into the environment, so its flags default to them.
func newRoot() *cobra.Command {
	cobra.EnableCommandSorting = false

	root := &cobra.Command{
		Use:   "thyra",
		Short: "Talos clusters from a git repository",
		Long: `Thyra sets up a Kubernetes cluster on Talos machines from a git repository on your computer,
and keeps the machines in line with what you commit there.

Run it in your cluster repository, which is the folder with .thyra/. That has the cluster's keys,
and git ignores it, so make sure to keep a backup.`,
		Example: `# A cluster from scratch, in a new or existing git repository
thyra init my-cluster
thyra bootstrap my-cluster

# How is it doing?
thyra status

# Change something: edit it, commit it, and bring the machines in line
thyra plan
thyra sync

# Another machine
thyra node add node-4`,
		Args: knownCommand,
		RunE: func(c *cobra.Command, _ []string) error {
			if ui.styled {
				ui.print(banner(true))
			}

			return c.Help()
		},
		PersistentPreRunE: func(c *cobra.Command, _ []string) error {
			if noWorkspace[c.Name()] {
				return nil
			}

			return applyWorkspace()
		},
	}

	root.AddGroup(
		&cobra.Group{ID: "start", Title: "Start a cluster"},
		&cobra.Group{ID: "run", Title: "Run it"},
		&cobra.Group{ID: "talos", Title: "Images and hardware"},
		&cobra.Group{ID: "thyra", Title: "Thyra itself"},
	)

	initCmd := leaf("init [folder]", "Start a cluster repository, or add Thyra to one", cmdInit)
	initCmd.Long = strings.TrimSpace(initUsage[strings.Index(initUsage, "\n"):])

	bootstrap := leaf("bootstrap [folder]", "Bring up a cluster from scratch", cmdBootstrap)
	bootstrap.Long = strings.TrimSpace(bootstrapUsage[strings.Index(bootstrapUsage, "\n"):])

	machines := leaf("machines", "List the machines the server has seen", cmdMachines)
	machines.Aliases = []string{"ls"}

	reset := leaf("reset", "Start over in this repository, with the old files moved aside", cmdReset)
	reset.Long = strings.TrimSpace(resetUsage[strings.Index(resetUsage, "\n"):])

	root.AddCommand(in("start", initCmd, bootstrap, reset)...)
	root.AddCommand(in("run",
		long(leaf("status", "Show how the cluster is doing", cmdStatus), statusUsage),
		long(leaf("plan", "Show what a sync would change", cmdPlan), planUsage),
		aboutMachines(long(leaf("sync [machine...]", "Bring the machines in line with the last commit", cmdSync), syncUsage)),
		nodeGroup(),
		leaf("kubeconfig", "Get access to Kubernetes, for kubectl", cmdKubeConfig),
		leaf("talosconfig", "Get access to the machines, for talosctl", cmdTalosConfig),
		group("etcd", "Save a snapshot of etcd, which has all that Kubernetes knows",
			leaf("snapshot", "Save an etcd snapshot", cmdEtcdSnapshot),
			byHand(leaf("bootstrap", "By hand: start etcd on the first control plane, once", cmdEtcdBootstrap))[0],
		),
	)...)
	root.AddCommand(in("talos",
		group("talos", "The machines' Talos images: installers, extensions, and signing keys",
			extensionsGroup(),
			leaf("installer", "Build and push our own installers, one per set of extensions", cmdInstaller),
			leaf("sign", "Sign the installers that the registry has already", cmdSign),
			leaf("keys", "Make the Secure Boot signing keys, once", cmdTalosKeys),
			leaf("schematic", "Show the cluster's Image Factory schematic and its ID, or register it", cmdSchematic),
			leaf("registry-login <host>", "Keep a login that the machines pull images with", cmdRegistryLogin),
		),
		group("zot", "A registry cache for the machines",
			leaf("up", "Set zot up, and run it here with podman or docker", cmdZotUp),
			leaf("down", "Stop it here. Its images are kept", cmdZotDown),
			leaf("status", "Show if it runs, and what it has", cmdZotStatus),
			leaf("config", "Write its settings and the machines' mirrors, without running it", cmdZotConfig),
			leaf("bundle <folder>", "Make a folder that runs it on another host, e.g. a NAS", cmdZotBundle),
			leaf("cluster", "Run it in the cluster, with Flux or helm", cmdZotCluster),
		),
		hardwareGroup(),
		aboutMachines(leaf("render <machine>...", "Render and check machine configs", cmdRender)),
	)...)
	root.AddCommand(in("thyra",
		leaf("ca [name or IP...]", "Make a private CA, once, and Thyra's certificate", cmdCA),
		leaf("serve", "Run Thyra here until you stop it, for machines that install unattended", serve),
		leaf("version", "Show Thyra's version, and the Talos version it knows", cmdVersion),
	)...)
	root.AddCommand(byHand(
		machines,
		leaf("approve <uuid>", "By hand: hand out one config", cmdApprove),
		leaf("revoke <uuid>", "By hand: drop a config handed out", func(args []string) error {
			return cmdUUID("revoke", "DELETE", "/config", args)
		}),
		leaf("forget <uuid>", "By hand: forget a machine", func(args []string) error {
			return cmdUUID("forget", "DELETE", "", args)
		}),
		group("cluster", "The cluster, for scripts",
			leaf("env", "The cluster's variables, as shell assignments", cmdClusterEnv),
		),
	)...)

	root.SetHelpCommandGroupID("thyra")
	root.SetCompletionCommandGroupID("thyra")

	root.SilenceErrors, root.SilenceUsage = true, true

	return root
}

// hardwareGroup is thyra hardware: what a machine is, read from any Linux it boots, and
// whether the cluster's config fits it.
func hardwareGroup() *cobra.Command {
	report := leaf("report", "On the machine, from any live Linux: its hardware, for its Talos config", cmdHardwareReport)
	report.Long = strings.TrimSpace(hardwareReportUsage[strings.Index(hardwareReportUsage, "\n"):])

	check := leaf("check <report>...", "Run the cluster's selectors (install disk, links, volumes) against reports", cmdHardwareCheck)
	check.Long = strings.TrimSpace(hardwareCheckUsage[strings.Index(hardwareCheckUsage, "\n"):])

	g := group("hardware", "A machine's hardware: read it from a live Linux, check the config fits", report, check)
	g.Aliases = []string{"hw"}

	return g
}

func extensionsGroup() *cobra.Command {
	list := leaf("list", "What every machine and each one alone gets, their installers, and what each runs", cmdExtensionsList)
	list.Aliases = []string{"ls"}

	remove := leaf("remove <name>...", "Take extensions off every machine, or one (--machine)", cmdExtensionsRemove)
	remove.Aliases = []string{"rm"}

	return group("extensions", "System extensions: every machine's (cluster.yaml) and a machine's own",
		list,
		leaf("available [word]", "The official extensions of the cluster's extensions release", cmdExtensionsAvailable),
		leaf("add <name>...", "Add extensions to every machine, or one (--machine); writes what they need, builds the installer", cmdExtensionsAdd),
		remove,
	)
}

// nodeGroup is thyra node: the cluster's machines, coming and going, and their boot media.
func nodeGroup() *cobra.Command {
	list := leaf("list", "List the cluster's machines, and how they're doing", cmdNodeList)
	list.Aliases = []string{"ls"}

	add := leaf("add <name>...", "Add machines to a running cluster", cmdNodeAdd)
	replace := leaf("replace <name>", "Install a machine again, or put another one in its place", cmdNodeReplace)

	remove := leaf("remove <name>", "Take a machine out of the cluster for good", cmdNodeRemove)
	remove.Aliases = []string{"rm"}

	reset := leaf("reset <name>", "Wipe a machine, and nothing else (git still lists it)", cmdNodeReset)

	flash := leaf("flash <name or file> [disk]", "Write a boot ISO to a USB stick, SD card, or eMMC, and read it back", cmdFlash)
	address := leaf("address <name> [address/prefix]", "Give a machine a static address", cmdNodeAddress)

	for c, usage := range map[*cobra.Command]string{
		list: nodeListUsage, add: nodeAddUsage, replace: nodeReplaceUsage, remove: nodeRemoveUsage, reset: nodeResetUsage,
		flash: flashUsage, address: nodeAddressUsage,
	} {
		c.Long = strings.TrimSpace(usage[strings.Index(usage, "\n\n"):])
	}

	for _, c := range []*cobra.Command{replace, remove, reset, address, flash} {
		aboutMachines(c)
	}

	return group("node", "Add, replace, and remove machines, and make their boot media",
		list, add, replace, remove, address, reset,
		leaf("iso <name>", "Build a machine's boot ISO", cmdNodeISO),
		flash,
		byHand(leaf("token <name>", "By hand: print the sha256 of a machine's enrolment token", cmdNodeToken))[0],
	)
}

// dispatch runs a command line, as tests do: plain, the error returned.
func dispatch(args []string) error {
	root := newRoot()
	root.SetArgs(args)

	return root.Execute()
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
