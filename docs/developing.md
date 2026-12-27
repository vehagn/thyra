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
  *.go                the commands, and the questions they ask
  ui/                 what you see on the screen, and how Thyra asks
  api/v1alpha1/       Thyra's own documents: Cluster, Machine, RolloutPolicy, Context
  modules/            what a cluster can have: Cilium, Flux, tuppr, and so on, a package for each
  scaffold/           what thyra init writes into a cluster's repository
  workspace/          the .thyra folder
  git/                git in the cluster's repository, and that the keys stay out of it
  keys/               secrets bundle, private CA, Secure Boot keys
  bootmedium/         what an installed machine does when it starts from its boot ISO. go generate compiles it
  imager/             boot ISOs and installers with the Talos imager; thyra node flash
  zot/                the registry cache: zot's config and the machines' mirrors
  render/             machine configs from machineconfig/
  hardware/           a machine's hardware from its Talos API, and which disks its selectors match
  enrol/              what new machines talk to while Thyra waits for them
  source/             reading the last commit
  plan/               what a commit would change
  gates/              health gates
  rollout/            sync: dry-run, apply, drain, reinstall, bootstrap
  state/              what Thyra remembers between runs
  internal/yamldoc/   reading, editing, and writing YAML files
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

All the commands are in the `thyra/` folder itself. That's a lot of files, though the first part of the name
tells you what they're about

| Files | What they do |
|---|---|
| `cmd.go` | the list of all the commands, and their help |
| `cmd_*.go` | `plan`, `sync`, `status`, `render`, `kubeconfig`, `talos`, and other small ones |
| `init*.go`, `wizard.go` | `thyra init`, and the checks of what you answer |
| `bootstrap*.go` | `thyra bootstrap`, with a file for each thing it settles, e.g. disks and roles |
| `network*.go` | the questions about addresses, VLANs, and bridges |
| `node_*.go` | `thyra node`, with a file for each of its commands |
| `boot_choice.go` | whether a machine that starts from its boot medium may be wiped |
| `installers.go`, `image_signing.go`, `cluster_builds.go` | building and signing the Talos images |
| `zot*.go`, `registry_auth.go` | the registry cache, and logins for registries |
| `modules.go` | which modules there are, and the questions about them |
| `backup.go`, `reset.go` | `thyra backup`, `thyra restore`, and `thyra reset` |
| `checkout.go`, `cluster_look.go` | the cluster's repository, and what the machines are running |

As an example, we can follow `thyra sync` from start to finish

1. `newRoot` in `cmd.go` has the command, and `leaf` finds the `.thyra/` folder that it should use.
2. `cmdSync` in `cmd_sync.go` reads the last commit, and asks the machines what they're running.
3. The `render` package creates a configuration for each machine, and `plan` compares it with what's there.
4. You get to see the plan, and are asked if you want to apply it.
5. The `rollout` package updates one machine at a time, and uses `gates` to check the cluster in between.

To add a command, write a function similar to `cmdSync` that adds the flags and returns what the command does.
You then add it to `newRoot`, along with a line of help.

## Adding a module

A module is something a cluster can have in addition to Talos and Kubernetes. At the time of writing there are
modules for Cilium, Flannel, Flux, tuppr, and zot.

Each module is a small Go package with a question to ask, a flag to answer it with, and the files it adds to the
repository. The modules are compiled into Thyra, so you can't add one from the outside.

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

Lastly, we add `argocd.New()` to `newModules` in `thyra/modules.go`, and that's it!

`thyra init` should now ask if you want to add Argo CD, or you can answer in advance with `--argocd`. If you say
yes, `thyra bootstrap` applies the manifest once Kubernetes is up and running.

### Files

The first folder in `files/` decides where a file ends up

| Folder | Goes to |
|---|---|
| `machineconfig/` | the cluster's folder, as Talos documents for `common/`, `controlplane/` or `worker/` |
| `bootstrap/` | `bootstrap/` next to the cluster's folder, which `thyra bootstrap` applies once, in alphabetical order |
| `flux/` | the folder that Flux syncs, if the cluster has Flux |
| `infrastructure/` | `infrastructure/<module>/` next to `clusters/`, for a Kustomization in `flux/` to apply |

Files ending in `.tmpl` are [templates](https://pkg.go.dev/text/template), though with `[[ ]]` instead of the
usual curly braces, since Helm and friends already use those. You can use the settings of the cluster, e.g.
`[[ .Name ]]`, as well as what the module has in `Data`, e.g. `[[ .Module.Version ]]`.

### More advanced modules

A question and a few files are enough for most modules. If yours needs more, you can also set these fields

| Field | Used for |
|---|---|
| `Choice` | picking one of several modules, e.g. a CNI |
| `Ask` | asking in another way than with a yes or no question |
| `Setup` | asking for more if the answer is yes |
| `Flags` | more flags than the one that turns it on. With `ui.More` you only ask about one if `--advanced` is used |
| `Kubernetes` | anything that has to be done once Kubernetes answers, e.g. creating a *Secret* |
| `Ready` | holding back the module's file until it can start |
| `Networks` | what the module needs to support VLANs and bridges |

If a sync has to wait for the module, you can add a health check for it with `gates.Always`. The tuppr module is
a good example of this.

### Testing a module

Two of the tests check all the modules, so your new one is included automatically. `TestModules` checks that
nothing is missing, and `TestModulesRender` checks that Talos accepts the configuration when all of them are
turned on.

## Tests

We can run all the tests with

```sh
just thyra test
```

which should take a couple of minutes. While you're working on something, it's quicker to only run the ones you
need, e.g. `go -C thyra test -run TestNodeAdd .`

The tests need `git`, but no machines, no cluster, and no network. A test that needs a cluster can make one with
`newCluster` in `thyra/lab_test.go`. This runs the real `thyra bootstrap` with answers from the test, and with
made-up machines that behave the way Talos does. `TestNodeAdd` in `thyra/node_test.go` is a good example.

Start the test with `t.Parallel()` if you can. One that reads what Thyra prints with `captureUI`, or changes an
environment variable or the working directory, has to run by itself.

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
| Control planes | three | one, and two workers |
| CNI | Flannel | Cilium, with encryption between pods |
| Addresses | DHCP | static |
| Partitions and networks | from the start | added to the running cluster |
| Kubernetes upgrade | `talosctl` | tuppr |

The first one is the default, and you can pick the other one with `WALK_DISTRIBUTION=heimdallos`. The other
settings are explained at the top of `hack/lab/walkthrough.sh`.

There's also a separate test for a cluster that [builds its own installers](images.md#building-in-the-cluster)

```sh
just lab cluster-builds
```

It sets up two machines with Flux and tuppr, and changes nothing but the version of Talos in git. The cluster
should then build the installer and upgrade itself.

If all of this sounds like a lot of work, you can also leave it to CI. It runs the tests, the lab, and all of the
above on changes to `main` and on pull requests, as long as the code they test has changed. They also
run every night.

## Releasing Thyra

With everything tested, we can release a new version by running

```sh
just release 0.2.0
```

on an up-to-date `main` branch.

This collects the commits since the last release, and lets you edit them into something readable. The result is
saved in a tag signed with your git key, and you're asked if you want to push it.

CI then builds Thyra for Linux and macOS, as well as the container image that a cluster builds its installers
with, and creates the release on GitHub. If the version has a suffix, e.g. `0.2.0-rc.1`, it's marked as a
pre-release.

The tag is called `thyra/v0.2.0`, since that's what Go expects when the module is in a folder called `thyra/`.
The version number is taken from the tag, so there's nothing to update in the code.
