# Working on Thyra

## This repository

```
thyra/                Thyra (Go)
  api/v1alpha1/       Thyra's own documents: Cluster, Machine, RolloutPolicy, Context
  modules/            what a cluster can have: Cilium, Flux, tuppr, and so on, a package for each
  scaffold/           what thyra init writes into a cluster's repository
  workspace/          the .thyra folder
  keys/               secrets bundle, private CA, Secure Boot keys
  imager/             boot ISOs and installers with the Talos imager; thyra node flash
  zot/                the registry cache: zot's config and the machines' mirrors
  render/             machine configs from machineconfig/
  hardware/           a machine's hardware from its Talos API, and which disks its selectors match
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

## Adding a module

A module is something a cluster can have in addition to Talos and Kubernetes. At the moment there are modules
for Cilium, Flannel, Flux, tuppr, and zot.

Each module is a small Go package with everything we need to know about it, i.e. the question to ask, its flags,
and the files it adds. The modules are compiled into Thyra, so you can't add one from a cluster's repository.

As an example, we can create a module for [Argo CD](https://argo-cd.readthedocs.io). We start with a package in
`thyra/modules/argocd`, and a manifest for the bootstrap to apply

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

`thyra init` should now ask if you want Argo CD, or you can answer in advance with `--argocd`. If you say yes,
`thyra bootstrap` applies the manifest once Kubernetes is up and running.

The top folder in `files/` decides where a file ends up

| Folder | Goes to |
|---|---|
| `machineconfig/` | the cluster's folder, as Talos documents for `common/`, `controlplane/` or `worker/` |
| `bootstrap/` | `bootstrap/`, which `thyra bootstrap` applies once, in alphabetical order |
| `flux/` | the folder that Flux syncs, if the cluster has Flux |
| `infrastructure/` | `infrastructure/<module>/`, for a Kustomization in `flux/` to apply |

Files ending in `.tmpl` are templates, though with `[[ ]]` instead of the usual curly braces. Here you can use
the settings of the cluster, e.g. `[[ .Name ]]`, as well as the module's own `Data`, e.g.
`[[ .Module.Version ]]`.

This is enough for most modules. For those that need more, you can also set the following fields

| Field | Used for |
|---|---|
| `Choice` | picking one of several modules, e.g. a CNI |
| `Ask` | asking in another way than with a yes or no question |
| `Setup` | asking for more if the answer is yes |
| `Flags` | more flags than the one that turns it on. With `ui.More` you only ask about one if `--advanced` is used |
| `Kubernetes` | anything that has to be done once Kubernetes answers, e.g. creating a *Secret* |
| `Ready` | holding back the module's file until it can start |
| `Networks` | what the module needs to support VLANs and bridges |

If a sync has to wait for the module, you can add a health gate for it with `gates.Always`. Take a look at the
tuppr module for an example.

To check your new module you can run the tests. `TestModules` checks that all the modules have what they need,
and `TestModulesRender` checks that Talos accepts the configuration with all of them turned on.

You can also add a distribution to the list in `thyra/distro`.

## Releasing Thyra

We can release a new version by running

```sh
just release 0.2.0
```

on an up-to-date `main` branch. This collects the commits since the last release, and groups them into breaking
changes, features, fixes, and the rest. You can then edit the release notes, before they're saved in a tag
signed with your git key. Lastly, you're asked if you want to push `main` and the tag.

CI then runs the tests, builds the binaries for Linux and macOS (both amd64 and arm64), and creates the release
on GitHub. A version with a suffix, e.g. `0.2.0-rc.1`, becomes a pre-release.

The tag is named `thyra/v0.2.0`, since that's what Go expects when the module is in the folder `thyra/`. The
build gets its version from the tag, so there's no version number to update in the code.

## Test lab

The test lab runs Thyra against real Talos machines, though virtual ones. We can start it, try it out, and
remove it again by running

```sh
just lab up        # a cluster on three virtual machines
just lab status    # the machines, and how the cluster is doing
just lab e2e       # a new setting, another schematic, and a reset
just lab destroy
```

`just lab up` runs `thyra init` and `thyra bootstrap` in `build/lab/cluster`, and starts the virtual machines from
the ISO that bootstrap builds. You then have a cluster to try your changes on.

`just lab e2e` first changes a setting, and checks that it does nothing before it's committed and that every machine
has it after `thyra sync`. Next, it adds a kernel argument, which reinstalls the machines one at a time. Lastly, it
resets the last machine, which leaves the lab with one control plane less.

The idea is borrowed from [Dataverket](https://github.com/dataverket-org)'s test environments, where this is
called a "single-host virtualisation lab" (their ADR 003), and from their workshop akkurat-nok-nett.

### What you need

The machines have the same architecture as your computer, so nothing is emulated

| Computer | Machines | Needs |
|---|---|---|
| Mac with Apple silicon | arm64 | `brew install qemu siderolabs/tap/talosctl just yq go`, and podman or docker |
| Linux on x86_64 | amd64 | `/dev/kvm`, QEMU, talosctl, just, yq, go, podman or docker, and sudo without a password |

Both need `sudo` to create the network. If you have a Mac and would like to test on amd64, you can set
`LAB_HOST` to a Linux machine that you can reach with SSH. The checkout is then copied there, except for
`.thyra/` and `build/`, and the lab runs on that machine instead.

You can change the lab with these environment variables

| Variable | Default | Used for |
|---|---|---|
| `LAB_NODES` | `3` | the number of machines |
| `LAB_MEMORY`, `LAB_CPUS` | `3GiB`, `2` | the size of each |
| `LAB_ARCH` | that of your computer | the architecture |
| `LAB_THYRA_PORT` | `18080` | the port for Thyra |
| `LAB_CIDR`, `LAB_GATEWAY` | `10.5.0.0/24`, `10.5.0.1` | the network |

### The walkthrough

The walkthrough sets up a cluster in the same way as a new user would, i.e. by running `thyra init` and
`thyra bootstrap` and answering the questions. You can run it with

```sh
just lab walkthrough
just lab walkthrough destroy
```

It uses three virtual machines with Secure Boot, a TPM, two network cards, and extra disks. We first set up a
cluster with two of them, before we go through most of what you can do with a running cluster

- adding the third machine with `thyra node add`, and checking that the other two are left alone.
- changing a setting with `thyra sync`, and adding a volume that pods can use.
- making a mistake in the network of a machine, and checking that it goes back by itself.
- adding a VLAN, bridges for virtual machines, and a shared address for the Kubernetes API. A *Pod* takes the
  place of a virtual machine, and joins the networks with Multus.
- reinstalling all the machines with another signed installer, and one of them with a system extension of its
  own.
- reinstalling the third machine with `thyra node replace`, before removing it with `thyra node remove`.
- writing a boot medium in place.
- starting a machine with an old installation on another disk, and checking that Thyra tells us about it.
- wiping everything, and restoring the cluster from a backup in a new clone of the repository.

You need Linux on amd64 with KVM, QEMU with OVMF, `swtpm`, `tcpdump`, `talosctl`, `crane`, `kubectl`, and a container
engine that can run privileged containers.

CI runs it in two versions, so that we test different choices

| | Talos Linux | HeimdallOS |
|---|---|---|
| Control planes | three | one, and two workers |
| CNI | Flannel | Cilium, with encryption between pods |
| Addresses | DHCP | static |
| Partitions and networks | from the start | added to the running cluster |

You can pick the other one with `WALK_DISTRIBUTION=heimdallos`, and leave out Secure Boot with
`WALK_SECUREBOOT=false`. The rest of the settings are explained at the top of `hack/lab/walkthrough.sh`.

The unit tests, the lab, and the walkthrough run on pull requests and pushes to `main` that change the code they
test. The last two also run every night.
