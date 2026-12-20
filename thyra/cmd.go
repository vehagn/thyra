package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"image/color"
	"io"
	"os"
	"strings"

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
	}

	return c
}

func group(use, short string, subs ...*cobra.Command) *cobra.Command {
	c := &cobra.Command{Use: use, Short: short, Args: cobra.NoArgs, RunE: func(c *cobra.Command, _ []string) error { return c.Help() }}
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
	"thyra": true, "help": true, "version": true, "hash-password": true, "completion": true, "man": true,
	"__complete": true, "__completeNoDesc": true, "init": true, "bootstrap": true,
	"list": true, "use": true, "add": true, "remove": true, "current": true, "context": true,
}

// newRoot is thyra's command tree. Before a command runs, the workspace's settings
// (.thyra, or the current cluster's) go into the environment, so its flags default to them.
func newRoot() *cobra.Command {
	cobra.EnableCommandSorting = false

	root := &cobra.Command{
		Use:   "thyra",
		Short: "Talos machine configs from signed git commits",
		Long: `Thyra hands Talos machine configs from a git repository to the machines that boot and
ask for them, and applies later signed commits one machine at a time.

In a cluster repository (a folder with .thyra/) the commands need no flags: the
repository, folder, secrets and Thyra's URL come from .thyra/context.yaml. Outside one,
the flags and THYRA_* variables say where they are.`,
		Example: `# A cluster from nothing, in a new or existing git repository
thyra init my-cluster
thyra bootstrap my-cluster

# Later changes: commit signed, push, then
thyra plan
thyra sync`,
		Args: cobra.NoArgs,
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
		&cobra.Group{ID: "talos", Title: "Talos and boot media"},
		&cobra.Group{ID: "thyra", Title: "Thyra itself"},
		&cobra.Group{ID: "git", Title: "Following the repository (signed commits only)"},
	)

	initCmd := leaf("init [folder]", "Start a cluster repository, or add Thyra to one", cmdInit)
	initCmd.Long = strings.TrimSpace(initUsage[strings.Index(initUsage, "\n"):])

	bootstrap := leaf("bootstrap [folder]", "Bring up a cluster from nothing: commit, boot media, enrol, install, etcd", cmdBootstrap)
	bootstrap.Long = strings.TrimSpace(bootstrapUsage[strings.Index(bootstrapUsage, "\n"):])

	node := func(sub string) func([]string) error {
		return func(args []string) error { return cmdNode(append([]string{sub}, args...)) }
	}

	cluster := func(sub string) func([]string) error {
		return func(args []string) error { return cmdCluster(append([]string{sub}, args...)) }
	}

	machines := leaf("machines", "List the machines the server has seen", cmdMachines)
	machines.Aliases = []string{"ls"}

	hash := &cobra.Command{
		Use: "hash-password", Short: "Read a password on standard input, print its bcrypt hash",
		Hidden: true, Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error { return hashPassword(os.Stdin, os.Stdout) },
	}

	reset := leaf("reset", "Start this repository over: .thyra/ aside, the cluster forgotten", cmdReset)
	reset.Long = strings.TrimSpace(resetUsage[strings.Index(resetUsage, "\n"):])

	root.AddCommand(in("start", initCmd, bootstrap, reset)...)
	root.AddCommand(in("talos",
		group("talos", "The Cluster's Talos images",
			leaf("schematic", "The Cluster's Image Factory schematic, its ID, or register it", cmdSchematic),
			leaf("keys", "Make the Secure Boot signing keys (once)", cmdTalosKeys),
			leaf("installer", "Build our own installer (signed with Secure Boot) and push it", cmdInstaller),
			leaf("registry-login <host>", "Keep a login the machines pull images with (a private installer, a mirror)", cmdRegistryLogin),
		),
		nodeGroup(node),
		group("zot", "A registry cache for the machines: zot, run by thyra",
			leaf("up", "Set zot up and run it here (podman or docker)", cmdZotUp),
			leaf("down", "Stop it here; its images stay", cmdZotDown),
			leaf("status", "Whether it runs and answers, and what it holds", cmdZotStatus),
			leaf("config", "Write its settings and the machines' mirrors, without running it", cmdZotConfig),
			leaf("bundle <folder>", "A folder that runs it on another host (a NAS) with compose", cmdZotBundle),
			leaf("cluster", "Move it into the cluster: its chart for Flux or helm, its Secret, the mirrors", cmdZotCluster),
		),
		leaf("render <machine>...", "Render and validate machine configs", cmdRender),
		group("cluster", "The Cluster, for scripts",
			leaf("env", "The Cluster's variables, as shell assignments", cluster("env")),
			leaf("schematic", "The schematic as the Image Factory takes it", cluster("schematic")),
		),
	)...)
	root.AddCommand(in("thyra",
		leaf("serve", "Run the server", serve),
		leaf("ca [name or IP...]", "A private CA (once) and Thyra's certificate", cmdCA),
		leaf("password", "Set the web login's password (user admin)", cmdPassword),
		machines,
		leaf("unlock", "Lend the secrets bundle to a running Thyra: it syncs and enrols by itself", cmdUnlock),
		leaf("lock", "Take the bundle back before the ttl", cmdLock),
		leaf("handover", "Move this state folder to another Thyra (the one in the cluster)", cmdHandover),
		leaf("approve <uuid>", "By hand: hand out one config", cmdApprove),
		leaf("revoke <uuid>", "By hand: drop a config handed out", func(args []string) error {
			return cmdUUID("revoke", "DELETE", "/config", args)
		}),
		leaf("forget <uuid>", "By hand: forget a machine", func(args []string) error {
			return cmdUUID("forget", "DELETE", "", args)
		}),
	)...)
	root.AddCommand(in("git",
		leaf("plan", "What the signed head of the branch would change", cmdPlan),
		leaf("status", "The rollout: phase, node, step and gates", cmdStatus),
		leaf("sync", "Apply the signed head, one machine at a time", cmdSync),
		group("etcd", "Start etcd, and save snapshots",
			leaf("bootstrap", "Start etcd on the first control plane, once", cmdEtcdBootstrap),
			leaf("snapshot", "Save an etcd snapshot", cmdEtcdSnapshot),
		),
		leaf("talosconfig", "Your own access to the machines, for talosctl", cmdTalosConfig),
		leaf("kubeconfig", "Your own access to Kubernetes, for kubectl", cmdKubeConfig),
	)...)
	contextCmd := group("context", "The clusters thyra knows, and which one it acts on outside their repositories",
		leaf("list", "List them; * marks the current one", cmdContextList),
		leaf("use <name>", "Act on this one outside every cluster repository", cmdContextUse),
		leaf("add [folder]", "Add a cluster repository's checkout", cmdContextAdd),
		leaf("remove <name>", "Forget one (its folder stays)", cmdContextRemove),
		leaf("current", "The cluster thyra acts on here", cmdContextCurrent),
	)
	contextCmd.RunE = func(c *cobra.Command, _ []string) error { return cmdContextList(nil) }
	contextCmd.Aliases = []string{"contexts"}

	root.AddCommand(in("start", contextCmd)...)
	root.AddCommand(leaf("version", "Thyra's version, and the Talos version it knows", cmdVersion), hash)

	root.SilenceErrors, root.SilenceUsage = true, true

	return root
}

// nodeGroup is thyra node: a machine's boot media, and its reset.
func nodeGroup(node func(string) func([]string) error) *cobra.Command {
	reset := leaf("reset <name>", "Wipe a machine (talosctl reset): to reinstall it, or before it goes", cmdNodeReset)
	reset.Long = strings.TrimSpace(nodeResetUsage[strings.Index(nodeResetUsage, "\n\n"):])

	return group("node", "A machine's boot media, and its reset",
		leaf("token <name>", "A machine's enrolment token: prints its sha256", node("token")),
		leaf("iso <name>", "A machine's boot ISO, with its token", node("iso")),
		leaf("flash <name or file> <disk>", "Write it to a boot medium (USB stick, SD card, eMMC) and read it back", cmdFlash),
		reset,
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
	return fang.Execute(ctx, newRoot(),
		fang.WithVersion(version+" (Talos "+defaultTalosVersion()+")"),
		fang.WithColorSchemeFunc(colourScheme),
		fang.WithErrorHandler(errorHandler),
	)
}

// errorHandler is fang's, quiet about a Ctrl-C: the person knows they pressed it.
func errorHandler(w io.Writer, styles fang.Styles, err error) {
	if errors.Is(err, errInterrupted) || errors.Is(err, context.Canceled) {
		fmt.Fprintln(w, "interrupted")

		return
	}

	if _, ok := errors.AsType[exitCode](err); ok {
		return // the code says it all
	}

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
