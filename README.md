# Thyra

Thyra sets up a Kubernetes cluster on bare-metal [Talos](https://www.talos.dev) machines, and
keeps the machines in line with git. You run it on your own computer. Nothing of Thyra runs in the
cluster, or keeps running between commands.

It only looks after the machines. What runs in Kubernetes is up to [Flux](https://fluxcd.io),
Argo CD, or `kubectl apply`, though `thyra bootstrap` can start the Flux Operator for you. It
doesn't need to know your hardware in advance either, so it should fit any Talos cluster.

The name is the Greek θύρα, "door", and also the name of a tenth-century Danish queen.

## Getting started

You need

- `git`, and [podman](https://podman.io) or Docker, which builds the boot media.
- one or more machines, and a USB stick or an SD card for each of them.
- the `thyra` binary for your computer. Download `thyra-<os>-<arch>` from a
  [release](https://github.com/vehagn/thyra/releases) (Linux or macOS), make it executable, and
  put it on your `PATH`. In a checkout of this repository, `just thyra install` builds it instead.

Then run

```sh
mkdir home-cluster && cd home-cluster
thyra init         # a few questions, then the config and the cluster's keys
thyra bootstrap    # from boot media to a running cluster
```

`thyra init` makes a git repository, or adds Thyra to the one you're in. Take a look at what it
wrote to `machineconfig/` before you go on, since nothing is committed yet.

`thyra bootstrap` then builds a boot ISO for each machine, and waits for you to boot them. It shows
you the hardware of each one, and asks which disk to install on while the disks are still
untouched. Nothing is wiped before you've said yes to a list of the disks. If it's interrupted, you
can run it again to continue. In the end you have a cluster, and access to it:

```sh
export KUBECONFIG=$PWD/.thyra/kubeconfig
kubectl get nodes
```

**Make a backup with `thyra backup`.** The keys to the cluster are in `.thyra/`, which git ignores.
If you lose them you can no longer manage the machines, only wipe them. The [backup](docs/backup.md) is an
encrypted file with both the keys and the state of Kubernetes. A fresh clone of the repository
doesn't have the keys, so there you have to run `thyra restore` first.

[Starting a cluster](docs/bootstrap.md) has every step and flag, and
[docs/init-and-bootstrap.md](docs/init-and-bootstrap.md) has all the questions as decision trees.

## Day two

To change something, edit it in `machineconfig/`, commit it, and run `thyra sync`. We first show
what would change, and ask before we do anything:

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

The machines are changed one at a time, and only while the cluster is healthy. You can read more
about that in [Changing a running cluster](docs/changes.md).

| To | Run |
|---|---|
| see how the cluster is doing | `thyra status` |
| see what a sync would change | `thyra plan` (`--diff` for each line) |
| apply the last commit | `thyra sync`, or `thyra sync node-2` for only that one |
| add a machine, also with [different hardware](docs/machines.md#different-machines) | `thyra node add node-4` |
| install a machine again, or put another one in its place | `thyra node replace node-2` |
| take a machine out for good | `thyra node remove node-3` |
| use `kubectl` or `talosctl` | `thyra kubeconfig` or `thyra talosconfig`, which last for 12 hours |
| back up the keys and the state of Kubernetes | `thyra backup`, and copy the file somewhere else |
| add a system extension | `thyra talos extensions add i915`, commit, and `thyra sync` |
| upgrade Talos or Kubernetes | nothing here: that's [tuppr](docs/changes.md#upgrades)'s job |

`thyra help` lists all the commands, `thyra <command> --help` explains one, and
`thyra completion bash|zsh|fish` completes them, as well as the names of your machines.

## Documentation

| | |
|---|---|
| [Starting a cluster](docs/bootstrap.md) | what bootstrap does, all the flags, what's in the repository, Cilium and Flux, starting over |
| [Changing a running cluster](docs/changes.md) | status, plan, and sync, health gates, upgrades, etcd, rendering |
| [Machines](docs/machines.md) | adding, replacing, removing, and resetting machines, and hardware watchdogs |
| [Backups](docs/backup.md) | backing up the keys and etcd, and restoring a cluster |
| [Networks and disks](docs/networks-and-disks.md) | static addresses, moving the endpoint, VLANs, bridges for VMs, encryption between pods, partitions |
| [Talos images](docs/images.md) | HeimdallOS or Talos Linux, installers, system extensions, a registry cache |
| [Secure Boot](docs/secure-boot.md) | with keys of your own |
| [How a machine gets its config](docs/enrolment.md) | boot media, tokens, running `thyra serve`, and access for `kubectl` and `talosctl` |
| [Security](docs/security.md) | the keys, the certificates, and what Thyra doesn't protect against |
| [Working on Thyra](docs/developing.md) | adding a module, the code, the test lab, and releases |

## How it works

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneX", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart LR
  subgraph ws["Your machine"]
    secrets[".thyra/<br/>Talos secrets bundle, admin token,<br/>node tokens, registry logins"]
    user["~/.config/thyra/<br/>shared logins"]
    cli["thyra CLI"]
  end

  subgraph git["git: your cluster's repository"]
    talos["machineconfig/<br/>Cluster, Machines,<br/>RolloutPolicy,<br/>Talos documents"]
    flux["clusters/(name)/<br/>(everything in Kubernetes)"]
  end

  thyra["thyra serve and thyra sync<br/>(on your machine, while they run)"]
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

*Thyra and Flux split the repository by layer. Each has its own folders, and never writes to the
other's.*

- **Git says what the machines should be.** A machine is in the cluster because it has a `Machine`
  in `machineconfig/machines/`. The rest of `machineconfig/` is plain Talos documents, for every
  machine, for one role, or for a class of machines.
- **Only commits count.** Thyra goes by the last commit in your checkout, and tells you if there
  are changes that you haven't committed. It doesn't have to be pushed. If the commit that was
  synced last is gone, e.g. after an amend or a reset, `thyra sync` shows what that takes back, and
  asks first.
- **The machines say what they are.** `thyra status`, `thyra plan`, and `thyra sync` ask them, so
  they also find a machine that was changed some other way.
- **Nothing runs unattended.** A commit waits until you sync it. The cluster's keys stay in
  `.thyra/` on your computer, and are only used while a command runs.

Thyra's own documents are Kubernetes-style, in the API group `thyroros.dev` (from θυρωρός,
doorkeeper). An unknown field in them is an error. Everything about one machine is in its
`Machine`:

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

## Caveats

- Bootstrap, `thyra node add`, and `thyra sync` have been used on real hardware, though only on a
  few machines so far. `thyra node replace` and `thyra node remove` have only been tried on VMs.
- The VMs in CI don't cover Flux coming up from `bootstrap/`, tuppr, or upgrades with tuppr next to
  Thyra.
- A new version in a `TalosUpgrade` or `KubernetesUpgrade` comes through Flux. It rolls out once
  it's pushed, without a `thyra sync`.
- Flux applies whatever is on the branch, unless its `GitRepository` verifies commit signatures. That
  needs [a patch](docs/bootstrap.md#verifying-commits), so make sure to protect the branch until then.
- Nothing takes etcd snapshots on a schedule, or keeps them anywhere but on your computer.
- Nothing tells you by itself that a commit hasn't been synced. You can run
  `thyra plan --detailed-exitcode` on a schedule for that.

## Licence

Copyright 2026 Vegard Hagen. Licensed under the [Apache License, Version 2.0](LICENSE).
The static pod check in `thyra/rollout/staticpods.go` is adapted from
[topf](https://github.com/postfinance/topf), MIT, Copyright 2025 PostFinance AG. See
[NOTICE](NOTICE).
