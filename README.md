# Thyra

Thyra is a command-line tool for setting up a Kubernetes cluster on bare-metal machines with
[Talos](https://www.talos.dev). It keeps the configuration of the machines in a git repository, and can take you
from a pile of blank machines to a running cluster.

The name is Greek for door (θύρα), and it's also the name of a Danish queen from the tenth century.

## Motivation

Talos is an immutable operating system designed to only run Kubernetes. There's no shell to log in to, so
everything about a machine is described by its configuration.

This is a great fit for git, though something still has to create the boot media, hand each machine the right
configuration, and start etcd exactly once. When you later change the configuration, something also has to apply
it to one machine at a time without taking down the cluster.

This is what Thyra does. It runs on your own computer and only when you ask it to, so there's nothing to install
in the cluster and no server to look after.

What you run *in* the cluster is up to you. Thyra can give you a head start by installing
[Cilium](https://cilium.io) and [Flux](https://fluxcd.io), but plain old `kubectl apply` works just as well.

## Prerequisites

To follow along you need one or more machines that you're willing to wipe, and a USB stick or an SD card to boot
them from.

On your computer you need `git`, as well as [podman](https://podman.io) or [Docker](https://www.docker.com) for
building the boot media. We also recommend [`kubectl`](https://kubernetes.io/docs/tasks/tools/) for talking to
the finished cluster.

Lastly, you need Thyra itself. Download the binary for Linux or macOS from the
[latest release](https://github.com/vehagn/thyra/releases), make it executable, and put it somewhere on your
`PATH`. If you'd rather build it yourself, you can run `just thyra install` in a checkout of this repository.

## Getting started

A cluster lives in its own git repository, so we start by creating a folder for it and running

```sh
mkdir home-cluster && cd home-cluster
thyra init
```

which asks a few questions about the cluster, e.g. what it should be called and if you want Flux. If you're
unsure about a question, the default should be fine.

The answers end up as plain YAML in `cluster.yaml` and `machineconfig/`. Nothing is committed yet, so this is a
good time to take a look at the files. Next to them you'll also find a folder called `.thyra/` with the keys to
the cluster, which is ignored by git.

With the configuration in place, we can bring up the cluster by running

```sh
thyra bootstrap
```

This builds a boot ISO for each machine, and then waits for you to boot them. Once a machine is up, Thyra lists
its hardware and asks which disk to install Talos on. The disks are left alone until you've confirmed which ones
to wipe.

If everything went well, you should now have a running cluster. We can check this by running

```sh
export KUBECONFIG=$PWD/.thyra/kubeconfig
kubectl get nodes
```

which should list all your machines as `Ready`.

Before you start playing around with the cluster, make sure to back up its keys by running

```sh
thyra backup
```

This gives you an encrypted file that you can keep somewhere safe. Without the keys you can't manage the
machines any more, only wipe them and start over.

[Starting a cluster](docs/bootstrap.md) goes through all of this in more detail.

## Making changes

To change something we edit `cluster.yaml` or the files in `machineconfig/`, commit the changes, and run
`thyra sync`. As an example, we can add a kernel setting for all the machines and take a look at what happens

```
$ thyra sync
   … Asking the machines what they're running

== Sync home with e27319a39e92 feat(home): less swapping
     MACHINE  ROLE           SYNC
     node-1   control plane  new config
     node-2   worker         new config
     node-3   worker         new config
Apply these changes? (d: show the diff) [Y/n/d]
```

Here we see that all three machines get a new configuration. If you say yes, Thyra updates them one at a time,
and checks that the cluster is healthy before moving on to the next one.

The other commands work in much the same way

| Command | What it's for |
|---|---|
| `thyra status` | seeing how the cluster is doing |
| `thyra plan` | seeing what `thyra sync` would change |
| `thyra node add node-4` | adding a machine |
| `thyra node replace node-2` | reinstalling a machine, or swapping it for another one |
| `thyra node remove node-3` | removing a machine for good |
| `thyra kubeconfig` | getting new credentials for `kubectl`, since they expire after 12 hours |
| `thyra talosconfig` | the same for `talosctl` |
| `thyra os extensions add i915` | adding a system extension, e.g. a driver |
| `thyra backup` | backing up the keys and etcd |

You can list all of them with `thyra help`, and add `--help` to any command to read more about it.

Upgrading Talos isn't on the list, since it's a change like any other. We
[change the version](docs/changes.md#upgrades) in `cluster.yaml`, commit it, and run `thyra sync`. Upgrading
Kubernetes is a job for [tuppr](docs/changes.md#kubernetes), which Thyra can set up for you. If you'd rather do
all of it from git, the cluster can also [build its own installers](docs/images.md#building-in-the-cluster) and
upgrade Talos by itself.

## How it works

The diagram below shows how the parts are connected

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneX", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart LR
  subgraph ws["Your machine"]
    secrets[".thyra/<br/>Talos secrets bundle,<br/>node tokens, registry logins"]
    user["~/.config/thyra/<br/>shared logins"]
    cli["thyra CLI"]
  end

  subgraph git["git: your cluster's repository"]
    talos["cluster.yaml and machineconfig/<br/>Cluster, Machines,<br/>RolloutPolicy,<br/>Talos documents"]
    flux["clusters/(name)/<br/>(everything in Kubernetes)"]
  end

  thyra["thyra bootstrap, node add, and sync<br/>(on your machine, while they run)"]
  zot["zot: registry cache<br/>(optional: here, or a NAS)"]
  registries["docker.io, ghcr.io,<br/>registry.k8s.io, quay.io,<br/>factory.talos.dev"]
  nodes["Talos nodes"]
  k8s["Kubernetes API"]
  fluxc["Flux"]

  cli -- "the bundle and logins,<br/>in memory while it runs" --> thyra
  talos -- "read the checkout's<br/>head commit" --> thyra
  secrets --- cli
  user --- cli
  nodes -- "pull images<br/>(mirrors, TLS, login)" --> zot
  zot -- "first pull only" --> registries
  nodes -. "when zot is down" .-> registries
  nodes -- "GET /v1/config<br/>at first boot" --> thyra
  thyra -- "Talos API: dry-run, apply,<br/>upgrade, bootstrap" --> nodes
  thyra -- "gates, drain" --> k8s
  flux --> fluxc --> k8s
  linkStyle default stroke:#857d69,stroke-width:2px
```

*Thyra looks after the machines, and Flux looks after what runs in Kubernetes. They share a repository, but
never each other's folders.*

A machine is part of the cluster if it has a file in `machineconfig/machines/`, which looks like this

```yaml
apiVersion: thyroros.dev/v1alpha1
kind: Machine
metadata:
  name: node-1
spec:
  role: controlplane
  uuid: 03000200-0400-0500-0006-000700080009
  address: 192.0.2.11
  tokenSha256: 9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08
  classes: [mini-pc]       # classes/mini-pc/, after controlplane/
  patches:                 # applied after common/, controlplane/ and the classes
    - apiVersion: v1alpha1
      kind: LinkAliasConfig
      name: lan
      selector:
        match: mac(link.permanent_addr) == "02:00:00:00:00:01"
```

The `patches` at the bottom are regular Talos documents for only this machine. Documents for all the machines go
in `common/`, and the ones for a role go in `controlplane/` or `worker/`. A machine can also have `classes`,
which is a way to share documents and system extensions between machines of the same type.

Thyra compares the last commit with what the machines are actually running. This means that it also notices if
someone has changed a machine in another way, e.g. with `talosctl`. Changes that you haven't committed are left
out, though you'll get a reminder about them.

## Documentation

If you're setting up your first cluster, we recommend reading the first two and saving the rest for when you
need them.

| Article | What it's about |
|---|---|
| [Starting a cluster](docs/bootstrap.md) | going from an empty folder to a running cluster |
| [Changing a cluster](docs/changes.md) | syncing changes, health checks, and upgrades |
| [Machines](docs/machines.md) | adding, replacing, removing, and resetting machines |
| [Backups](docs/backup.md) | backing up the cluster, and getting it back |
| [Networks and disks](docs/networks-and-disks.md) | static addresses, VLANs, virtual machines, and partitions |
| [Talos images](docs/images.md) | HeimdallOS, system extensions, and a registry cache |
| [Secure Boot](docs/secure-boot.md) | signing the images with your own keys |
| [Enrolment](docs/enrolment.md) | how a new machine finds Thyra, and boot media in general |
| [Security](docs/security.md) | the keys, and what to look out for |
| [Decision trees](docs/init-and-bootstrap.md) | every question that `thyra init` and `thyra bootstrap` ask |
| [Working on Thyra](docs/developing.md) | finding your way in the code, adding a module, testing, and releasing |

## Caveats

Thyra is still young. Bootstrapping a cluster, adding machines, and syncing changes have been used on real
hardware, though only on a few machines. Replacing, removing, and upgrading machines has only been tested on
virtual machines. This goes for tuppr as well.

Flux applies whatever is on your branch, unless you set it up to
[verify commits](docs/bootstrap.md#verifying-commits). Make sure to protect the branch if others can push to it.

Since Thyra only runs when you ask it to, nobody will remind you about a commit that you forgot to sync, or a
backup you forgot to make. Both `thyra plan --detailed-exitcode` and `thyra backup` work in scripts, so you can
run them on a schedule instead.

## Contributing

Found a bug, or something that's hard to understand? [Create an issue](https://github.com/vehagn/thyra/issues) and
tell us about it. If you'd like to fix it yourself, [Contributing](CONTRIBUTING.md) explains how to get started.

## Licence

Copyright 2026 Vegard Hagen. Licensed under the [Apache License, Version 2.0](LICENSE).

The check of static pods in `thyra/rollout/staticpods.go` is adapted from
[topf](https://github.com/postfinance/topf), MIT, Copyright 2025 PostFinance AG. See [NOTICE](NOTICE).
