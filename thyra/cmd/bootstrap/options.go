package bootstrap

import (
	"fmt"
	"strings"
	"time"

	flag "github.com/spf13/pflag"

	"github.com/vehagn/thyra/thyra/cmd/setup"
	"github.com/vehagn/thyra/thyra/distro"
)

// options are the flags of thyra bootstrap, which has those of thyra init too, and of the node commands.
type options struct {
	setup.Options

	// Nodes are the machines to bring up: their names, or how many there are.
	Nodes string
	// ControlPlaneNodes is how many control plane nodes the cluster should have in all.
	ControlPlaneNodes int
	// Classes are the ones that the new machines get, instead of a question.
	Classes []string
	// Arch is the architecture of the machines that node add and node replace bring. Empty is that of the
	// one it replaces, or else the cluster's.
	Arch string
	// SharedISO builds one ISO, with one token, for every machine.
	SharedISO bool
	// Reboot has the machine that node replace takes out reboot into its boot medium.
	Reboot bool
	// RestoreEtcd is a snapshot that etcd starts with, instead of from nothing.
	RestoreEtcd string
	// NoPush commits, and leaves the push to you.
	NoPush bool
	// UnreachableInstaller goes on when this machine can't reach the installer's registry.
	UnreachableInstaller bool
	// Timeout is how long each wait for machines or the cluster may take.
	Timeout time.Duration
}

// enrolFlags are the flags of every command that brings machines: thyra bootstrap, node add
// and node replace.
func (o *options) enrolFlags(fs *flag.FlagSet) {
	fs.BoolVar(&o.SharedISO, "shared-iso", false, "use one ISO, with one token, for every machine. They're named in the order of their addresses")
	fs.BoolVar(&o.UnreachableInstaller, "allow-unreachable-installer", false, "continue even if this machine can't reach the installer's registry, as long as the machines can (the installer has to be there already)")
	fs.DurationVar(&o.Timeout, "timeout", time.Hour, "how long each wait for machines or the cluster may take")
	o.noPushFlag(fs)
}

// noPushFlag adds --no-push, for the commands that commit.
func (o *options) noPushFlag(fs *flag.FlagSet) {
	fs.BoolVar(&o.NoPush, "no-push", false, "commit, but don't push")
}

// controlPlaneNodesFlag adds --controlplane-nodes, for the commands that settle roles.
func (o *options) controlPlaneNodesFlag(fs *flag.FlagSet) {
	fs.IntVar(&o.ControlPlaneNodes, "controlplane-nodes", 0, "how many control plane nodes the cluster should have in total, counting the machines you'll add later. The rest become workers (we ask if you leave this out, and with --yes it's 3 once there are three machines, or else 1)")
}

// classFlag adds --class, for the commands that bring new machines.
func (o *options) classFlag(fs *flag.FlagSet) {
	fs.StringSliceVar(&o.Classes, "class", nil, "the type of the new machines, i.e. a folder in classes/ with the settings and extensions they get on top of the others' (several with commas). We ask if you leave this out and there are any, and with --yes they get the same settings as the others")
}

// archFlag adds --arch, for the commands that bring machines to a cluster that's there.
func (o *options) archFlag(fs *flag.FlagSet, def string) {
	fs.StringVar(&o.Arch, "arch", "", "the architecture of the new machines, "+strings.Join(distro.Architectures(), " or ")+" (default: "+def+")")
}

// checkArch checks --arch.
func (o *options) checkArch() error {
	if o.Arch == "" {
		return nil
	}

	if err := distro.CheckArch(o.Arch); err != nil {
		return fmt.Errorf("--arch: %w", err)
	}

	return nil
}

// again are the arguments that the machines depend on, to run the same command once more.
func (o *options) again() []string {
	var args []string

	if len(o.Classes) > 0 {
		args = append(args, "--class", strings.Join(o.Classes, ","))
	}

	if o.Arch != "" {
		args = append(args, "--arch", o.Arch)
	}

	return args
}
