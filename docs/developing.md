# Working on Thyra

Thyra is written in Go, and is a single program without any services to run. In this article we take a look at
how to change it. We start with where to find things and what happens when you run a command, before we add a new
module as an example. Next, we'll go through how to test the changes, also on virtual machines, and lastly how to
release a new version.

If you'd like to contribute, take a look at [how to do that](../CONTRIBUTING.md) first.

## The repository

You'll find most of the code in the `thyra/` folder

```
thyra/                Thyra (Go)
  main.go, cmd.go     the list of all the commands, and their help
  cmd/                the commands and the questions they ask, a package for each group of them
  ui/                 what you see on the screen, and how Thyra asks
  api/v1alpha1/       Thyra's own documents: Cluster, Machine, RolloutPolicy, Context
  modules/            what a cluster can have: Cilium, Flux, tuppr, and so on, a package for each
  scaffold/           what thyra init writes into a cluster's repository
  workspace/          the .thyra folder
  git/                git in the cluster's repository, and that the keys stay out of it
  keys/               secrets bundle, private CA, Secure Boot keys
  distro/             which Talos the machines run: Talos Linux or HeimdallOS
  extensions/         the names of the Talos system extensions, and the documents some of them need
  bootmedium/         what an installed machine does when it starts from its boot ISO. go generate compiles it
  imager/             boot ISOs and installers with the Talos imager, and the script behind thyra node flash
  zot/                the registry cache: zot's config and the machines' mirrors
  render/             machine configs from cluster.yaml and machineconfig/
  netdocs/            the network in a machine's documents: its links, and its address on them
  hardware/           a machine's hardware from its Talos API, and which disks its selectors match
  enrol/              what new machines talk to while Thyra waits for them
  manifests/          applying the files in bootstrap/ to a new cluster
  source/             reading the last commit
  plan/               what a commit would change
  gates/              health gates
  rollout/            sync: dry-run, apply, drain, reinstall, bootstrap
  state/              what Thyra remembers between runs
  internal/           small helpers, e.g. for YAML files and templates, and what the tests share
hack/lab/             the test lab: Talos VMs that boot like bare-metal nodes
docs/                 what the README points to
.devcontainer/        development container with every tool the recipes need
justfile              working on Thyra: `just thyra install|test|check`, `just lab ...`, `just release`
```

The common tasks have a recipe for [just](https://just.systems). To install your own version of Thyra, and to
run the tests, we can use

```sh
just thyra install
just thyra test
```

If you don't want to install all the tools yourself, there's also a
[development container](https://containers.dev) with everything you need. Your editor may offer to open it for
you, and in a terminal you can put `just in` in front of a recipe, e.g. `just in thyra test`.

### The commands

`cmd.go` lists all the commands with a line of help for each, which makes it a good place to start when you're
looking for one. The commands themselves are in `thyra/cmd/`, with a package for each group of them

| Package | What's in it |
|---|---|
| `cmd/setup` | `thyra init` and `thyra reset`, the questions about modules, and the checks of what you answer |
| `cmd/bootstrap` | `thyra bootstrap` and most of `thyra node`, with a file for each thing it settles, e.g. disks, roles, and networks |
| `cmd/cluster` | `plan`, `sync`, `status`, `render`, `kubeconfig`, `talosconfig`, and `node list` |
| `cmd/images` | building and signing the Talos images, their system extensions, and `thyra node iso` |
| `cmd/registry` | the registry cache, and logins for registries |
| `cmd/flash` | `thyra node flash` |
| `cmd/backup` | `thyra backup` and `thyra restore` |
| `cmd/cli` | what all the commands share, e.g. finding the `.thyra/` folder |

The packages in `cmd/` can use each other, as well as everything next to `cmd/`. It doesn't work the other way
around, i.e. nothing outside of `cmd/` knows about the commands. This means that you can read, test, and change
e.g. `render` without having any of the commands in mind. `TestNothingBelowKnowsTheCommands` in
`thyra/layers_test.go` fails if a package breaks this rule.

As an example, we can follow `thyra sync` from start to finish

1. `newRoot` in `cmd.go` has the command, and `cli.Command` finds the `.thyra/` folder that it should use.
2. `CmdSync` in `cmd/cluster/sync.go` reads the last commit, and asks the machines what they're running.
3. The `render` package creates a configuration for each machine, and `plan` compares it with what's there.
4. You get to see the plan, and are asked if you want to apply it.
5. The `rollout` package updates one machine at a time, and uses `gates` to check the cluster in between.

To add a command, write a function similar to `CmdSync` that adds the flags and returns what the command does.
You then add it to `newRoot`, along with a line of help.

## Adding a module

A module is something a cluster can have in addition to Talos and Kubernetes. At the time of writing there are
modules for Cilium, Flannel, Flux, tuppr, and zot.

Each module is a small Go package with a question to ask, a flag to answer it with, and the files it adds to the
repository. A list names all of the modules, and that's the only thing you have to change outside of the package.
The modules are compiled into Thyra though, so you can't add one without building Thyra yourself.

As an example, we'll create a module for [Argo CD](https://argo-cd.readthedocs.io). We start with a package in
`thyra/modules/argocd`, and a manifest for Argo CD itself

```
modules/argocd/
  argocd.go
  files/bootstrap/30-argocd.yaml.tmpl
```

Next, we describe the module in `argocd.go`

```go
// Package argocd is the module for Argo CD.
package argocd

import (
	"embed"
	"io/fs"

	"github.com/vehagn/thyra/thyra/modules"
)

//go:embed files
var files embed.FS

// renovate: datasource=github-releases depName=argoproj/argo-cd
const Version = "v3.2.0"

// New is the module.
func New() *modules.Module {
	content, _ := fs.Sub(files, "files")

	return &modules.Module{
		Name: "argocd", Title: "Argo CD", Stage: modules.Addons,
		Flag: "argocd", Usage: "install Argo CD",
		Question: func(*modules.Cluster) (string, bool) { return "Add Argo CD?", false },
		Files:    content,
		Data:     struct{ Version string }{Version},
	}
}
```

Lastly, we add `argocd.New()` to `NewModules` in `thyra/cmd/setup/modules.go`, and that's it!

`thyra init` should now ask if you want to add Argo CD, or you can answer in advance with `--argocd`. If you say
yes, `thyra bootstrap` applies the manifest once Kubernetes is up and running.

### Files

The first folder in `files/` decides where a file ends up

| Folder | Goes to |
|---|---|
| `machineconfig/` | the folder of that name, as Talos documents for `common/`, `controlplane/` or `worker/` |
| `bootstrap/` | `bootstrap/` next to the cluster's folder, which `thyra bootstrap` applies once, in alphabetical order |
| `flux/` | the folder that Flux syncs, if the cluster has Flux |
| `infrastructure/` | `infrastructure/<category>/<name>/` next to `clusters/`, e.g. `network/cilium/`. Each `flux-ks.yaml` in there is added to the list of what Flux applies |

If two of your files have something in common, you can put it in a file outside of these folders and `include` it
in both. Cilium does this with its settings, which are the same in `bootstrap/` and `infrastructure/`.

Files ending in `.tmpl` are [templates](#templates). You can use the settings of the cluster, e.g. `[[ .Name ]]`,
as well as what the module has in `Data`, e.g. `[[ .Module.Version ]]`.

### More advanced modules

A question and a few files are enough for most modules. If yours needs more, you can also set these fields

| Field | Used for |
|---|---|
| `Choice` | picking one of several modules. All the modules you can pick from point to the same `modules.Choice`, e.g. `modules.CNI` |
| `Ask` | asking in another way than with a yes or no question |
| `Setup` | asking for more if the answer is yes |
| `Flags` | more flags than the one that turns it on. With `ui.More` you only ask about one if the advanced settings are wanted |
| `Kubernetes` | anything that has to be done once Kubernetes answers, e.g. creating a *Secret* |
| `Ready` | holding back the module's file until it can start |
| `Networks` | what the module needs to support VLANs and bridges |
| `Secrets` | making keys for the module in `.thyra/` |
| `Written` | changing files that aren't its own, after the ones in `files/` are written |

Each field has a comment in `thyra/modules/modules.go` which explains when Thyra uses it.

If a sync has to wait for the module, you can add a health check for it with `gates.Add` and `Always: true`. The
tuppr module is a good example of this.

### Testing a module

Two of the tests check all the modules, so your new one is included automatically. `TestModules` checks that
nothing is missing, and `TestModulesRender` checks that Talos accepts the configuration when all of them are
turned on.

## Templates

Most of what Thyra writes starts out as a file which looks like the result, e.g. a Talos document, a manifest for
Flux, or the settings of zot. You'll find these files next to the code that uses them, usually in a folder called
`files/`. If you want to change what Thyra writes, this is the place to start.

Files ending in `.tmpl` are [Go templates](https://pkg.go.dev/text/template), though with `[[ ]]` instead of the
usual curly braces, since Helm and friends already use those. The rest are used as they are. In a template you can
also use these functions

| Function | Result |
|---|---|
| `yaml` | a value with quotes if YAML needs them |
| `json` | a value as JSON |
| `list` | a list on one line, e.g. `[amd64, arm64]` |
| `join` | a list as text, with something in between |
| `indent` | a text moved to the right |
| `include` | another template in the same folder |
| `rel` | the path from one folder in the repository to another |

A typo in the name of a field is an error, and not just an empty space in the result.

## System extensions

Some [system extensions](https://github.com/siderolabs/extensions) don't do anything until they're configured. When you
add one of those, `thyra os extensions add` can show you the Talos document it needs.

To add a document for an extension, put it in `thyra/extensions/files/` with the same name as the extension, e.g.
`siderolabs/zfs.yaml`. If it needs something secret, write `CHANGE-ME` there, and Thyra says so. There's nothing
else to change.

## Another distribution

The distributions are listed in `thyra/distro/distro.go`, and each of them says where to find its images, and what
it doesn't have. HeimdallOS has no Image Factory, for instance, so Thyra builds the installer itself.

To add a distribution, put it in the list and fill in the fields. It should then show up in `thyra init`, and as a
choice for `--distribution`.

## Another architecture

The architectures that Thyra knows are listed for each distribution in `thyra/distro/distro.go`. To add one

- put it in `Architectures` for the distributions which have images for it. Until then, Thyra refuses it.
- add a `go:generate` line for it in `thyra/bootmedium/bootmedium.go`, which builds the part of Thyra that goes on
  the boot medium.
- add the name of its boot loader in `thyra/bootmedium/chooser/efi.go`.

When HeimdallOS has images for arm64, the first step is all that's left.

## Tests

We can run all the tests with

```sh
just thyra test
```

which should take a couple of minutes. While you're working on something, it's quicker to only run the ones you
need, e.g. `go -C thyra test -run TestNodeAdd ./cmd/bootstrap`

The tests need `git`, but no machines, no cluster, and no network. A test that needs a cluster can make one with
`newCluster` in `thyra/cmd/bootstrap/lab_test.go`. This runs the real `thyra bootstrap` with answers from the
test, and with made-up machines that behave the way Talos does. `TestNodeAdd` in
`thyra/cmd/bootstrap/node_test.go` is a good example.

Start the test with `t.Parallel()` if you can. One that reads what Thyra prints with `testkit.CaptureUI`, gives
it standard input with `testkit.GiveStdin`, or changes an environment variable or the working directory, has to
run by itself. A test that does both stops with Go's `can not use t.Parallel`.

Lastly, there's a linter, and a check that the files from `thyra init` are valid. CI runs these as well

```sh
just thyra lint
just thyra check
```

## Test lab

The tests only get you so far, and at some point you want to see if Thyra can install an actual machine. The
test lab uses virtual machines for this, so you don't have to run back and forth with a USB stick.

We can create a cluster on three virtual machines by running

```sh
just lab up
```

which runs `thyra init` and `thyra bootstrap` in `build/lab/cluster` for you. Once it's done, take a look at how
the cluster is doing with

```sh
just lab status
```

You now have a cluster to play around with. If you'd rather have it tested for you, run

```sh
just lab e2e
```

which first changes a setting, and checks that it ends up on every machine. It then reinstalls the machines with
another kernel argument, before it resets the last one.

When you're done, get rid of it all by running

```sh
just lab destroy
```

The idea is borrowed from the test environments of [Dataverket](https://github.com/dataverket-org), who call it
a "single-host virtualisation lab".

### Prerequisites

The virtual machines have the same architecture as your computer, since emulating another one is painfully slow

| Computer | Machines | Needs |
|---|---|---|
| Mac with Apple silicon | arm64 | `brew install qemu siderolabs/tap/talosctl just yq go`, and podman or docker |
| Linux on x86_64 | amd64 | `/dev/kvm`, QEMU, talosctl, just, yq, go, podman or docker, and sudo without a password |

Both also need `sudo` to create the network.

The exception is `just lab mixed`, which adds an emulated arm64 machine to a cluster on amd64, and then upgrades both
of them to an installer for the two architectures. It only runs on Linux on amd64, and you can find what it needs at
the top of `hack/lab/mixed.sh`.

If you have a Mac, but would like to test on amd64, you can set `LAB_HOST` to a Linux machine that you can reach
with SSH. The lab then copies the checkout there, except for the `.thyra/` folder, and runs on that machine
instead.

### Settings

You can change the lab by setting these environment variables

| Variable | Default | Used for |
|---|---|---|
| `LAB_NODES` | `3` | the number of machines |
| `LAB_MEMORY`, `LAB_CPUS` | `3GiB`, `2` | the size of each |
| `LAB_ARCH` | that of your computer | the architecture |
| `LAB_THYRA_PORT` | `18080` | the port for Thyra |
| `LAB_CIDR`, `LAB_GATEWAY` | `10.5.0.0/24`, `10.5.0.1` | the network |

## The walkthrough

The walkthrough does what a new user would do. It runs `thyra init` and `thyra bootstrap`, answers the
questions, and then tries most of what's described in this documentation. You can start it by running

```sh
just lab walkthrough
```

Expect it to take the better part of an hour. It uses three virtual machines with Secure Boot, a TPM, two
network cards, and a few extra disks.

We start with two of the machines, and then go through

- adding the third machine, and checking that the others are left alone.
- changing a setting, and adding a volume.
- looking for secrets on the encrypted disks, and checking that they can't be read.
- making a mistake in the network, and checking that the machine recovers.
- adding a VLAN, bridges for virtual machines, and a shared address for the Kubernetes API.
- upgrading Talos with a new signed installer, and then Kubernetes.
- reinstalling a machine with its own system extension.
- replacing a machine, and then removing it.
- writing a boot medium from inside the cluster.
- starting a machine that already has Talos on another disk.
- wiping everything, and restoring the cluster from a backup.

This only works on Linux on amd64 with KVM. You also need QEMU with OVMF, `swtpm`, `tcpdump`, `talosctl`,
`crane`, `kubectl`, `helm`, and a container engine that can run privileged containers.

There are two versions of the walkthrough, so that we get to test different choices

| | Talos Linux | HeimdallOS |
|---|---|---|
| Control plane nodes | three | one, and two workers |
| CNI | Flannel | Cilium, with encryption between pods |
| Addresses | DHCP | static |
| Partitions and networks | from the start, with IPv6 | added to the running cluster, except in the part `ipv6` |
| Kubernetes upgrade | `talosctl` | tuppr |

The first one is the default, and you can pick the other one with `WALK_DISTRIBUTION=heimdallos`. The other
settings are explained at the top of `hack/lab/walkthrough.sh`.

If you've only changed something that a part of the walkthrough gets to, you can go straight there by setting
`WALK_PART`. Each part still has to set up a cluster of three machines first, so expect it to take about half an
hour, or a quarter of an hour for `short`

| `WALK_PART` | Tests |
|---|---|
| `short` | only the start that the others share: setting up a cluster, adding a machine, and changing a setting |
| `networks` | networks, removing a machine, and restoring the cluster from a backup |
| `ipv6` | IPv6 alongside IPv4 from the start, with a router that announces it. This needs `radvd` |
| `upgrades` | upgrading Talos and Kubernetes, and a system extension for one machine |
| `machines` | replacing a machine, and starting from a boot medium |
| `disks` | secrets on the disks, removing a machine, writing a boot medium, and an old install on another disk |

There's also a separate test for a cluster that [builds its own installers](images.md#building-in-the-cluster)

```sh
just lab cluster-builds
```

It sets up two machines with Flux and tuppr, whose extensions come from a class, and changes nothing but the
version of Talos in git. The cluster
should then build the installer and upgrade itself.

If all of this sounds like a lot of work, you can also leave it to CI. There's one workflow for Talos Linux and
one for HeimdallOS, and each of them runs the parts of the walkthrough side by side. This takes about half an hour.

A pull request or a push to `main` should be quicker than that, so they only run the tests and the `short` part of
the walkthrough. This means that e.g. a broken upgrade can go unnoticed for a while. Everything runs before a
release, and every Monday.

To run everything on a branch, or on `main` before Monday, start the workflows by hand

```sh
gh workflow run talos.yaml --ref my-branch
gh workflow run heimdallos.yaml --ref my-branch
```

If everything passes, neither `main` nor a release tests the same commit on virtual machines again. To only run a
part of it, add e.g. `-f run=networks`.

## Releasing Thyra

With everything tested, we can release a new version by running

```sh
just release 0.2.0
```

on an up-to-date `main` branch.

This collects the commits since the last release, and lets you edit them into something readable. The result is
saved in a tag signed with your git key, and you're asked if you want to push it.

CI then runs everything on virtual machines, unless it already has for the same commit. If something fails that has
nothing to do with Thyra, e.g. a virtual machine that doesn't start, you can re-run the failed jobs from the run's
page on GitHub.

When everything has passed, CI builds Thyra for Linux and macOS, as well as the container image that a cluster builds its installers
with, and creates the release on GitHub. If the version has a suffix, e.g. `0.2.0-rc.1`, it's marked as a
pre-release.

The tag is called `thyra/v0.2.0`, since that's what Go expects when the module is in a folder called `thyra/`.
The version number is taken from the tag, so there's nothing to update in the code.
