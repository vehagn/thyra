# Thyra

Thyra keeps a bare-metal [Talos](https://www.talos.dev) cluster in line with git, from
your own machine. It hands new machines their config when they first boot, and from then
on `thyra sync` applies the head of your cluster's `machineconfig/` folder through the
Talos API, one machine at a time and behind health checks you choose. Nothing of Thyra
runs in the cluster or keeps running between commands. Thyra looks after Talos and nothing else:
what runs inside Kubernetes is for [Flux](https://fluxcd.io), Argo CD or `kubectl apply`,
and `thyra bootstrap` can start the Flux Operator for you.

Thyra is a CLI you install. `thyra bootstrap` takes an empty
folder, a new repository or an existing one (on a new branch if you like) all the way to
a running cluster. Thyra knows nothing about your hardware, and its health checks are
pluggable, so it should fit any Talos cluster.

The name is the Greek θύρα, "door", and also the name of a tenth-century Danish queen.
Its own documents are in the API group `thyroros.dev`, from θυρωρός, doorkeeper.

If you're not one for details, [Getting started](#getting-started) is all you need to
run, and the [Overview](#overview) has the whole picture in one diagram.

## Getting started

Install the CLI: download `thyra-<os>-<arch>` from a
[`thyra/v*` release](https://github.com/vehagn/thyra/releases) (Linux and macOS, amd64
and arm64; `SHA256SUMS` beside it), make it executable and put it on your `PATH`. From a
checkout of this repository, `just thyra install` builds and installs it instead, and
builds `build/thyra-linux-amd64` for [`thyra hardware report`](#hardware) on a live Linux
(`just thyra linux arm64` for arm64).
`thyra bootstrap` also needs `git`, and podman or Docker for the Talos imager, which builds
the boot media on your machine.

```
mkdir home-cluster && cd home-cluster
thyra init                       # .thyra/, machineconfig/, and the secrets
thyra bootstrap --nodes 3        # boot media, hardware and disks, install, etcd, Kubernetes
```

You don't need to know the hardware beforehand: bootstrap shows it to you, and asks which
disk to install on, while each machine still runs from its boot medium with its disks
untouched. To write the documents for it first, boot a machine into any live Linux and run
`thyra hardware report` there, then `thyra hardware check` here ([Hardware](#hardware)).

Without flags, `thyra init` asks: the cluster's name, Secure Boot, a registry cache, the
installer (in the cache, by default) and Flux. An answer it can't use is asked again.
If there's already a cluster here (`machineconfig/cluster.yaml` exists), both commands show its
settings instead (endpoint, Talos and version, installer, Secure Boot, machines, enrolment,
branch, zot), and ask if you want to keep them, which is the default, or
[start over](#starting-over). To change one, edit its file.
[docs/init-and-bootstrap.md](docs/init-and-bootstrap.md) has both as decision trees.

`thyra init` starts the repository, or adds Thyra to the one you are in (`--clone <url>`
clones one first, `--branch <name> --new-branch` starts a branch for it). It writes
`machineconfig/cluster.yaml` and a set of plain Talos documents to start from, and keeps every
secret in `.thyra/`, which git ignores. Nothing is committed yet: that is the moment to
look through the documents.

`thyra bootstrap` then goes the rest of the way, saying what it does as it goes:

1. It shows what it is about to commit (each file, new or changed; `d` shows the whole
   diff) and asks for the commit message. Enter takes the one in brackets, in
   [conventional commits](https://www.conventionalcommits.org) style
   (`feat(home): add the cluster's config`), and `n` stops. It commits with your git
   (signed, if you have `commit.gpgsign` on). Then it asks whether to push it now (`--yes`
   does, `--no-push` doesn't): Thyra here reads this checkout, so the machines need no push;
   Flux pulls from origin, so before it starts Flux, bootstrap pushes, or asks to, if the
   commit isn't there yet. Thyra follows the branch as it is, so a branch of its own needs
   no pull request.
2. It builds a boot ISO per machine into `.thyra/iso/`, each with a token only that
   machine knows. `thyra node flash <name>` writes one to a USB stick, an SD card or
   an eMMC in an adapter (it lists the external disks to pick from), and reads it back.
   With a registry cache (`--zot here`), it starts zot here too: [A registry cache](#a-registry-cache-thyra-zot).
3. It runs Thyra on your machine, holding the secrets, and waits for the machines you
   boot from them. Each one asks Thyra for its config, presenting its token, and gets one
   to wait with ([Before a machine installs](#before-a-machine-installs)): it keeps
   running from its boot medium, with its disks as they were, and answers on its Talos API.
   One with an old Talos on a disk stops before it asks. Bootstrap says so, with its address.
   Restart it and choose *Reset system disk* in the ISO's boot menu (*Reset Talos
   installation* on a machine without UEFI), which wipes the disk with the old install. With
   an ISO from an older Thyra only the machine's own screen says it: bootstrap explains that
   after two minutes without a machine.
4. It shows each machine's hardware: system, CPU, memory, Secure Boot, the disks with what
   is on them, and the network ports. Then it asks what depends on that:
   - the disk to install on, by number, when the selector in `common/install.yaml` picks
     none of its disks, or several. A selector for the one you pick goes into that file, by
     model, so it holds for every machine built the same. When it doesn't hold for all of
     them, it goes into the `Machine` of the one that differs.
   - with `--advanced`, and only for the first machine, how much of that disk Talos should
     use, as well as partitions for your own data, see [Partitions](#partitions).
   - on the first machine, what to call each network port (`lan`, `ceph`). Your configs then
     say `lan` where Talos says `enp2s0`, on every machine built the same: the names are
     `LinkAliasConfig`s by PCI bus path, in `common/links.yaml`. It lists all the ports
     first, starting with the one the machine reached Thyra through, each with its speed and
     address, and the switch and port it is plugged into, if the switch announces itself
     (LLDP, with Talos 1.15 and later). If there are several, you can pull a cable out or plug
     one in to find out which port is which, and bootstrap asks for its name. Leave the one
     that reached Thyra alone. If you do pull that one, the machine stops answering until you
     plug it back in. Press Enter to go through the list instead.
   - with `--addresses static`, each machine's address, gateway, and DNS servers, see
     [Addresses](#addresses-dhcp-or-static).
   - with `--advanced`, and only for the first machine, VLANs, bridges for VMs, a storage
     network, and more, see [Networks](#networks-vlans-bridges-for-vms-and-subnets).
   - whether to add the system extensions the hardware wants and the schematic lacks (CPU
     microcode, `i915` for an Intel GPU, NIC firmware). One that every machine of a new
     cluster wants goes to `cluster.yaml`, one that only some want to their `Machine`'s
     `spec.extensions`.
   - whether to use the hardware watchdog, where a machine has one:
     [A hardware watchdog](#a-hardware-watchdog).

   If a machine has a network of its own, e.g. a static address or a bond in `common/`, it
   tries that right away. If Thyra can't reach it there within a minute, the machine goes back
   to DHCP by itself, and bootstrap asks again.

   Last it lists the disks that Talos is about to wipe, and waits for your yes. With `--yes`
   it asks none of this, and stops when a selector doesn't pick exactly one disk, or when a
   machine doesn't answer on its network.
5. It adds a `Machine` for each to `machineconfig/machines/`, sets the cluster's endpoint to
   the first control plane, and commits (asking for the message, and pushing, as in 1).
   With an installer of your own, it builds and pushes the ones its registry lacks, now that
   the extensions are known.
6. It hands each machine its real config, through the API it waits on. Each installs, once,
   and reboots into its disk.
7. It starts etcd when the control planes are back, and then waits for the workers, whose
   certificates a control plane signs. As soon as Kubernetes answers, it applies
   `bootstrap/` once: Cilium, then Flux ([What starts first](#what-starts-first-bootstrap)).
   Then it waits until every node is Ready and etcd runs on every control plane, and writes
   `.thyra/talosconfig` and `.thyra/kubeconfig` for `talosctl` and `kubectl` (12 hours).

If it's interrupted, you can run it again to continue. Steps that are already done are skipped,
and it first asks if you want to continue with the machines that still wait. With `--yes`,
nothing is asked (for scripts). When it's done, Thyra stops and drops the secrets.
`thyra node add` brings more machines
([Adding, replacing, and removing machines](#adding-replacing-and-removing-machines)), and
later changes are a commit, `thyra plan` and `thyra sync`.

| Flag (init and bootstrap) | |
|---|---|
| `--clone <url>`, `--branch <name>`, `--new-branch` | which repository and branch; by default the checkout you are in and its branch |
| `--path machineconfig` | the folder for `cluster.yaml` and the machine config documents, e.g. `clusters/home/machineconfig` for one per cluster |
| `--name`, `--talos-version`, `--arch` | the Cluster's name (default the folder's), Talos version (default the one Thyra knows, `thyra version`) and `amd64` or `arm64` |
| `--distribution heimdallos` (default) or `talos`, `--extensions-version` | which Talos: [HeimdallOS](#talos-linux-or-heimdallos), whose installer thyra builds (to `--installer`, else `<zot>/heimdallos/installer`), or Talos Linux; `--extensions-version` is the siderolabs/extensions release its extensions come from |
| `--addresses dhcp` (default) or `static` | how machines get their addresses: [Addresses](#addresses-dhcp-or-static) |
| `--cni cilium` (default) or `flannel` | the CNI: Cilium in place of Flannel and kube-proxy (`controlplane/cni.yaml` turns those off; `bootstrap/10-cilium.yaml` installs it), or Talos's own Flannel and kube-proxy |
| `--thyra-url https://<address>:8443` | where machines reach Thyra: this machine's address on their network (the default guesses it) |
| `--key-type ecdsa-p384` or `ecdsa-p256` | the key of a new private CA and of the certificates it signs (Thyra's, zot's); P-384 by default, as Talos 1.15 makes its own CAs |
| `--pqc` (default on Talos 1.15+; `--pqc=false` opts out) | a post-quantum Talos API: its CA, and every certificate it signs (apid's, talosctl's, Thyra's), ML-DSA-65, as `talosctl gen secrets --with-pqc` makes it. Talos 1.15 and later; etcd and Kubernetes stay ECDSA, since not all their components take ML-DSA yet. Key exchange is hybrid post-quantum (X25519MLKEM768) either way |
| `--secure-boot`, `--installer <repository>` | Secure Boot with keys of your own ([docs/secure-boot.md](docs/secure-boot.md)); its signed installer goes to `--installer`, any OCI registry, or by default to `<zot>/talos/installer` (zot here, when `--zot` names none) |
| `--flux-operator`, `--flux-path`, `--repo-url` | start Flux: [Flux](#flux) |
| `--tuppr` | let [tuppr](https://github.com/home-operations/tuppr) upgrade Talos and Kubernetes: [Upgrades](#upgrades) |
| `--kubernetes-version` | the Kubernetes new machines get, written into `cluster.yaml` (default the one Thyra's Talos library ships) |
| `--advanced` | ask, too, what is otherwise written with defaults: the Talos, extensions and Kubernetes versions, the architecture, NTP servers, the install disk (picked from each machine's own disks during the bootstrap, or by a selector you write), whether control planes run workloads, the CA's key type, [the partitions](#partitions), and [the networks](#networks-vlans-bridges-for-vms-and-subnets) |
| `--ntp <servers>` | NTP servers for every machine, comma-separated, in `common/time.yaml` (default `time.cloudflare.com`) |
| `--install-disk <selector>` | the disk machines install onto and wipe, a Talos CEL disk selector in `common/install.yaml` (default `disk.transport == "nvme"`). On a machine where it doesn't pick exactly one, bootstrap asks which disk; with `--yes` it stops |
| `--control-plane-workloads=false` | keep ordinary pods off control planes: `controlplane/scheduling.yaml`, which drops their NoSchedule taint, is left out |
| `--zot here` or `--zot <host[:port]>` | a registry cache the machines pull through: [A registry cache](#a-registry-cache-thyra-zot) |
| `--nodes 3` or `--nodes a,b,c` | the machines to wait for; the ones in `machines/` already are left as they are. Without it, bootstrap asks how many, or in a cluster that has machines how many more |
| `--controlplanes 3` | how many control planes the cluster should have in all, counting machines you add later; the rest are workers, and a machine keeps its role until it is reinstalled. Without it, bootstrap asks where there is a choice, before it builds anything. The default is three once there are three machines, else one, and never two: etcd with two members stops when either does |
| `--shared-iso` | one ISO for every machine (one token); they are named in the order of their addresses |
| `--yes`, `--no-push`, `--timeout 1h` | ask nothing (and push); commit but don't push, and leave Flux for a run after you have pushed; how long each wait for machines may take |
| `--allow-unreachable-installer` | continue even if this machine can't reach the installer's registry, as long as the machines can (the installer has to be there already) |

### Your cluster's repository

```
.thyra/                  git-ignored, only you can read it
  context.yaml           this workstation's Context: the repository, branch and folder, Thyra's URL
  cluster-secrets.yaml   the Talos secrets bundle: back it up
  admin-token            for Thyra's admin API
  ca/                    the private CA and Thyra's certificate
  secureboot/            Secure Boot signing keys: back them up
  image-signing/         the key that signs the installers thyra builds, and cosign.pub that checks them
  registry-auth.yaml     logins the machines pull images with (thyra talos registry-login)
  zot/                   the registry cache: config, logins, certificate, data (thyra zot)
  nodes/<name>.token     enrolment tokens; iso/ the boot media that carry them
  waiting/<name>/        a machine that waits to install: what it said, and the keys to it
  talosconfig, kubeconfig  your own access, minted for 12 hours
  state/                 Thyra's state and log when it runs here (no secrets)
  render/, snapshots/    configs from thyra render, etcd snapshots: secrets and all
machineconfig/
  cluster.yaml           Cluster: endpoint, Talos version, schematic, installer, Secure Boot,
                         enrolment URL (versions: what new machines install; a new
                         schematic or installer reinstalls)
  machines/<name>.yaml   Machine: role, uuid, address, enrolment token hash (no secrets),
                         and spec.patches: the Talos documents only this machine gets
  rollout.yaml           optional RolloutPolicy: health gates, drain and pause
  common/                Talos documents every machine gets
  controlplane/          Talos documents for control-plane nodes
  worker/                Talos documents for worker nodes
bootstrap/               what bootstrap applies once when Kubernetes answers: Cilium, Flux
clusters/<name>/         with --flux-operator: what Flux syncs, Flux's own FluxInstance too
infrastructure/tuppr/    with --tuppr and --flux-operator: tuppr and its upgrades
```

In that repository every command finds its settings in `.thyra/`, the way `git` finds
`.git`: `thyra plan`, `thyra sync` and the rest need no flags. A flag or a `THYRA_*`
variable still wins over it. The Context is Kubernetes-style, like every document of
Thyra's own:

```yaml
apiVersion: thyroros.dev/v1alpha1
kind: Context
metadata:
  name: local
spec:
  repository:
    url: https://github.com/example/home-cluster.git   # what Flux fetches
    branch: main
    path: machineconfig
  thyra:
    url: https://192.0.2.5:8443      # where machines and the CLI reach Thyra
    tls: private-ca
```

Thyra follows the checkout itself, so it needs no access to the remote: a change
counts once it is committed, pushed or not (`thyra bootstrap --no-push` works). Push
what you apply, so Flux and the next checkout see the same.

#### Your own settings, for every cluster

`~/.config/thyra/` (or `$XDG_CONFIG_HOME/thyra`, on macOS too) holds what is yours rather
than one cluster's:

```
~/.config/thyra/
  registry-auth.yaml   registry logins every cluster's machines get (registry-login --user)
```

A setting comes from the first of: a flag, a `THYRA_*` variable, the repository's `.thyra/`,
the built-in default. Per-cluster secrets never go in `~/.config/thyra`: they stay in the
repository's `.thyra/`. Registry logins may be in both; the repository's wins for the
same registry.

### What starts first: bootstrap/

The machine config holds only what a machine needs to boot and join. What the cluster
needs before anything else runs on it is plain Kubernetes manifests in `bootstrap/`, and
`thyra bootstrap` applies each file once, in name order, as soon as Kubernetes answers,
waiting for each file's Jobs to finish:

- `10-cilium.yaml` (`--cni cilium`, the default): a Job that runs `cilium install` from a
  control plane's host network, with the values Talos needs (no cgroup automount, Talos's
  capabilities, the API through KubePrism). It goes first: without a CNI the nodes stay
  NotReady and nothing else is scheduled. `machineconfig/controlplane/cni.yaml` keeps
  Talos's own Flannel and kube-proxy out.
- `20-flux.yaml` (`--flux-operator`): a Job that runs `flux-operator install` with the
  FluxInstance in `clusters/<name>/flux-system/flux-instance.yaml`.

The cluster notes each applied file in the ConfigMap `kube-system/thyra-bootstrap`, so a
later `thyra bootstrap` applies only new files, and a changed file is
reported, not applied again. By hand it is `kubectl apply -f bootstrap/<file>`. From then
on what they installed is Flux's, or yours: a HelmRelease named `cilium` in `kube-system`
with the same values takes Cilium over.

### Flux

`--flux-operator` (with `thyra init`, or the first `thyra bootstrap`) writes
`bootstrap/20-flux.yaml` and `clusters/<name>/flux-system/flux-instance.yaml`, a
`FluxInstance` that syncs `clusters/<name>/` from the repository (`--flux-path`,
`--repo-url`), itself included. The [Flux Operator](https://fluxcd.control-plane.io/operator/)
keeps itself up to date from its signed distribution artifact; Flux is upgraded by a
commit to the FluxInstance. Nothing of Flux is in the machine config. Flux fetches over
https: an SSH remote such as `git@github.com:owner/repo.git` is written as
`https://github.com/owner/repo.git` (Flux refuses git's `host:path` form, and over SSH
it would need a deploy key). For a private
repository, set `THYRA_REPO_TOKEN` (a read-only token) when you run `thyra init`: it is
kept in `.thyra/repo-token`, the FluxInstance names a pull secret, and bootstrap creates
that Secret before it starts Flux.

Thyra does not need Flux. Without the flag nothing of Flux is written: put Argo CD's
install in `bootstrap/` instead, or apply manifests with `kubectl` and the kubeconfig
bootstrap writes. Flux and Thyra each keep to their own folders.

## Overview

Thyra is one Go binary, a CLI you run on your own machine. `thyra serve` (which
`thyra bootstrap` runs for you) is a small server for enrolment: the endpoint machines
fetch their config from, and an admin API for the CLI. It runs only while you need it.

```mermaid
flowchart LR
  subgraph git["git: your cluster's repository"]
    talos["machineconfig/<br/>Cluster, Machines,<br/>RolloutPolicy,<br/>Talos documents"]
    flux["clusters/(name)/<br/>(everything in Kubernetes)"]
  end

  subgraph ws["Your machine"]
    secrets[".thyra/<br/>Talos secrets bundle, admin token,<br/>node tokens, registry logins"]
    user["~/.config/thyra/<br/>shared logins"]
    cli["thyra CLI"]
  end

  thyra["thyra serve and thyra sync<br/>(on your machine, while they run)"]
  zot["zot: registry cache<br/>(optional: here, or a NAS)"]
  registries["docker.io, ghcr.io,<br/>registry.k8s.io, quay.io,<br/>factory.talos.dev"]
  nodes["Talos nodes"]
  k8s["Kubernetes API"]
  fluxc["Flux"]

  talos -- "read the checkout's<br/>head commit" --> thyra
  cli -- "the bundle and logins,<br/>in memory while it runs" --> thyra
  secrets --- cli
  user --- cli
  nodes -- "pull images<br/>(mirrors, TLS, login)" --> zot
  zot -- "first pull only" --> registries
  nodes -. "when zot is down" .-> registries
  nodes -- "GET /v1/config<br/>at first boot" --> thyra
  thyra -- "Talos API: dry-run, apply,<br/>upgrade, bootstrap" --> nodes
  thyra -- "gates, drain" --> k8s
  flux --> fluxc --> k8s
```

*Thyra and Flux split the repository by layer. Each has its own folders and never writes
to the other's.*

Three ideas shape the rest of this document.

- **Git is the record.** A machine joins the cluster by having a `Machine` in
  `machineconfig/machines/`. A setting changes by being committed. There is no Approve button.
- **Only commits count.** Thyra reads the head commit, never a file you haven't committed,
  and refuses a branch that no longer holds the commit applied last (a reset or a
  force-push). It doesn't check who signed a commit: `thyra plan` shows what one changes.
- **Nothing runs unattended.** Rendering a config and applying it both need the
  cluster's secrets bundle, which stays in `.thyra/` on your machine. Thyra holds it only
  while a command you started runs: `thyra sync`, `thyra serve` or `thyra bootstrap`.
  `thyra plan` needs no secrets, and a change waits until you sync.

Thyra's own documents are Kubernetes-style, in the group `thyroros.dev`, and are read
strictly: an unknown field is an error, not ignored. Every file in `common/`,
`controlplane/` and `worker/` is a plain Talos 1.15 document, one concern per file, with
no templating beyond a few variables. Everything about one machine is in one place, its
Machine: the Talos documents only it gets, such as static addresses or a disk of its own,
are in `spec.patches`, written as Talos documents them. What a group of machines shares
beyond their role, such as their hardware or a GPU, goes in a folder under `classes/`,
and each Machine lists its classes in `spec.classes`.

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

### This repository

```
thyra/                Thyra (Go): the CLI and the server
  api/v1alpha1/       Thyra's own documents: Cluster, Machine, RolloutPolicy, Context
  scaffold/           what thyra init writes into a cluster's repository
  workspace/          the .thyra folder
  keys/               secrets bundle, private CA, Secure Boot keys
  imager/             boot ISOs and installers with the Talos imager; thyra node flash
  zot/                the registry cache: zot's config and the machines' mirrors
  render/             machine configs from machineconfig/
  hardware/           thyra hardware: a machine's hardware from a live Linux, checked against the selectors
  source/             fetching git
  plan/               what a commit would change, without secrets
  gates/              health gates
  rollout/            sync: dry-run, apply, drain, reinstall, bootstrap
  state/              what Thyra remembers between runs
  e2e/                end-to-end scenarios against the test lab (build tag e2e)
hack/lab/             the test lab: Talos VMs that boot like bare-metal nodes
docs/                 Secure Boot; init and bootstrap as decision trees
.devcontainer/        development container with every tool the recipes need
justfile              working on Thyra: `just thyra install|test|check`, `just lab ...`, `just release`
```

### Releasing Thyra

`just release 0.2.0` tags main's head `thyra/v0.2.0`, signed with your git signing key
(GnuPG or SSH), with the release notes in the tag's message: the commits since the last
release, grouped into breaking changes, features, fixes and the rest by their
conventional-commit type, opened in your editor to tidy. It asks before it pushes main
and the tag. CI then runs the tests, builds `thyra-<os>-<arch>` for Linux and macOS
(amd64 and arm64), checks that each says it is that release, and makes the GitHub
release from the tag's notes with the binaries and `SHA256SUMS` attached. A version with
a suffix, `0.2.0-rc.1`, is a pre-release. The tag is `thyra/v…` because the Go module is
in `thyra/`. Nothing in the repository holds the version, so there is nothing to bump:
the build takes it from the tag, and `thyra version` also names the commit it was built
from.

## Lifecycle

A cluster goes through two stages, both driven from your machine.

```mermaid
flowchart TB
  subgraph s1["1. Bootstrap"]
    direction LR
    a1["thyra init"] --> a0["zot here<br/>(optional)"] --> a2["thyra bootstrap:<br/>machines boot and enrol"] --> a3["install"] --> a4["etcd"] --> a5["Flux comes up"]
  end
  subgraph s2["2. Day two"]
    direction LR
    c1["commit"] --> c2["thyra plan"] --> c3["thyra sync"] --> c4["rollout, one<br/>node at a time"]
    c5["machines come and go:<br/>thyra node add, replace, remove"]
    c6["zot in the cluster:<br/>thyra zot cluster"]
  end
  s1 --> s2
```

*Everything is a command you run. Between commands nothing of Thyra runs, and the
secrets stay in `.thyra/`. Talos and Kubernetes versions move with tuppr, which Flux runs
in the cluster: [Upgrades](#upgrades).*

## Adding, replacing, and removing machines

```
thyra node list             # every machine, as git, Talos, and Kubernetes see it
thyra node add node-4       # another machine, or several by name
thyra node replace node-2   # install a machine again, or put another one in its place
thyra node remove node-3    # take one out for good
```

The other machines are left alone. If git has changes for them as well, those wait for
`thyra sync`. To change just one machine, edit its `Machine`, commit it, and run
`thyra sync node-2`. If one of these commands is interrupted, you can run it again to continue.
They ask for the message of each commit, with a suggestion in brackets
(`chore(home): remove node-3`). With `--yes` nothing is asked, and they stop where only you can
decide.

**`thyra node add`** does for new machines what [bootstrap](#getting-started) did for the
first ones. They get the same settings as the others, e.g. for the install disk, port names,
networks, and partitions, so we list those and don't ask about them again. We then check that
there's a cluster to join, i.e. that Kubernetes answers, and that etcd is healthy if one of them
will be a control plane. Next, we build the boot ISOs, show the hardware of each machine you boot,
and ask for the rest while the disks are still untouched. Lastly, we commit their Machines, and
each of them installs once. It's done when the new machines are Ready, and any new control planes
are in etcd. `--controlplanes 3` says how many control planes the cluster should have in total. If
you leave it out, we ask when there's a choice.

**`thyra node remove`** first checks that the cluster can do without the machine, and asks you to
confirm. The only control plane has to stay, and so does the one whose own address is the
cluster's endpoint, until you [move that](#moving-the-endpoint). The machine is then drained,
leaves etcd, wipes its system disk, and turns itself off. Lastly, we remove its Kubernetes node, as
well as its `Machine` in git, in a commit of its own. Data on its other disks is kept.

**`thyra node replace`** takes a machine out in the same way, and waits for the one that takes its
place. That one gets the same name, role, static address, classes, extensions, and patches. We ask
which machine it is:

- The same one reboots once it's wiped, and starts from its boot medium if that's still in it
  (`--reboot` answers this in advance). Some firmware keeps trying the wiped disk, so you may have
  to pick the medium in its boot menu. The machine keeps everything its `Machine` says. If the ISO
  on the medium is an old one, we tell you before anything is wiped.
- For another one, the old machine turns itself off, and you boot the new one from the ISO with
  that name. It doesn't get the patches that go by the old hardware, e.g. a port name by its MAC
  address, or a disk by its serial number. We tell you which ones those are.

### A machine that is gone

A machine that doesn't answer can't be drained or wiped. If you say yes to take it out anyway
(`--yes` alone isn't enough), `remove` and `replace` do the rest without it. Another control plane
takes it out of etcd, before we remove it from Kubernetes and git.

Make sure you don't start it from its old system disk after that. The cluster's keys are still on
it, so it would try to join as it was. The boot ISO doesn't install over it either. With Talos on
the disk it stops, and says so on its screen. To wipe the disk and start over, pick *Reset system
disk* in the ISO's boot menu (*Reset Talos installation* on a machine without UEFI).

## Hardware

Talos picks its install disk, names its links and loads its drivers by what it finds on
the machine, through the CEL selectors in your documents. `thyra hardware` finds the same
things first, from any Linux the machine boots (a Debian or Ubuntu live image, a rescue
system), so the documents can be written for the hardware and checked against it before
Talos ever runs there.

```
# on the machine, booted into a live Linux, with the linux-amd64 (or -arm64) binary
# (a release's, or build/thyra-linux-amd64 from just thyra install)
sudo ./thyra hardware report --name node-1     # node-1-hardware.yaml, and a summary

# on your workstation, in the cluster's repository
thyra hardware check node-1-hardware.yaml       # exits 1 when something would fail
```

The report reads the SMBIOS UUID (what Thyra knows the machine by, as Talos decodes it),
the firmware (UEFI, Secure Boot, Setup Mode), CPU, memory and ECC counters, the TPM (its
PCR banks and the key types it takes), every disk with its SMART health, every physical
link, PCI devices with their drivers, and watchdogs. It changes nothing and starts no
self-test. Disks and links carry the field names of Talos's selectors (`disk.model`,
`disk.transport`, `link.bus_path`, `link.permanent_addr`) and are read the way Talos
reads them (the same libraries and sysfs files), so a selector written against the
report matches on Talos. The kernel's names for disks (`nvme0n1`) are there to recognise
them by, not to select by: the kernel numbers disks in the order it finds them.

`thyra hardware check` renders the machine's config with throwaway secrets and runs
Talos's own CEL against the report: the install disk must be exactly one, and not the
stick the live Linux ran from; each volume's disk selector; each `LinkAliasConfig` must
match exactly one link (Talos skips one that matches more); the UUID against
`machines/`, the architecture, Secure Boot and the TPM; system extensions the hardware
probably wants that the schematic lacks (microcode, GPU drivers, NIC firmware); and disk
and memory health. A report is matched to its Machine by UUID, else by name; a machine
not in `machines/` yet is checked as `--role` (controlplane by default) in `--class`.

Serial numbers and MACs are in the report: keep reports out of a public repository if
that matters to you.

### A hardware watchdog

A watchdog on the board restarts a machine that hangs so hard that nothing else can: Talos
pings it, and after a minute without a ping it resets the board. Bootstrap looks for one on
each machine while that waits, names what it finds, and asks whether to use it. When it finds
none, the watchdog may be turned off in the firmware (on Intel boards the setting is often
called TCO timer). In a cluster that runs already, turn it on there, add this as
`common/watchdog.yaml`, commit it and run `thyra sync`:

```yaml
apiVersion: v1alpha1
kind: WatchdogTimerConfig
device: /dev/watchdog0
timeout: 1m
```

## Rendering

`thyra render` turns `machineconfig/` into one machine config per machine. It takes the slim
`v1alpha1` document Talos generates from a secrets bundle, and merges the documents onto
it in this order:

```mermaid
flowchart LR
  bundle["secrets bundle"] --> v1["v1alpha1 document<br/>(talosctl gen config, in Go)"]
  v1 --> common["common/"] --> host["HostnameConfig<br/>(the Machine's name)"] --> role["controlplane/<br/>or worker/"] --> classes["classes/&lt;class&gt;/<br/>(spec.classes, in order)"] --> node["the Machine's<br/>spec.patches"]
  node --> vars["fill in ${VARIABLES}<br/>from the Cluster"] --> validate["validate<br/>(strict, metal)"] --> cfg["machine config"]
```

A class is a folder under `classes/` that a Machine names in `spec.classes`; a class
without a folder is an error, so a typo can't leave a machine without its documents.
`thyra render --check` before any machine is listed renders a sample of each role with
every class.

`${UPPER_CASE}` names come from the Cluster: `TALOS_VERSION`, `SCHEMATIC_ID`,
`TALOS_INSTALLER_IMAGE`, `CLUSTER_NAME`, `TALOS_ARCH`, and your own in
`spec.variables`. A missing one is an error.
Talos's own `${uuid}`-style placeholders are lower case and left alone. The renderer is
one Go package that CI, your laptop and Thyra all share, so they can't disagree about
what a machine gets.

```
thyra render node-1                  # .thyra/render/node-1.yaml (--all: every machine)
thyra render --all --check --throwaway-secrets   # every config, with throwaway secrets
```

A rendered config holds the cluster's private keys, so it goes to `.thyra/render/`, which
git ignores. `--out <folder>` puts it elsewhere, and warns when git would commit it.

Run the check in your cluster repository's CI: it needs no real secret, and catches a
broken document before Thyra ever sees it. Thyra's own CI checks what `thyra init` writes
the same way.

## Enrolment

A new machine boots a Talos ISO from its boot medium: whatever it boots first, such as
a USB stick, an SD card or an eMMC. The ISO carries a kernel argument that points Talos at
Thyra with a token only that machine knows:

```
talos.config=https://thyra.example.com:8443/v1/config?uuid=${uuid}&serial=${serial}&mac=${mac}&token=<per-node token>
```

Talos fills in the variables. The serial number and MAC are only shown, for you to
compare with the machine in front of you. A machine without a serial number (most
VMs) makes Talos wait 90 seconds for one before each ask; `thyra machines` says so, and
`spec.enrolment.serial: false` in the Cluster builds ISOs that don't ask for it.

Another one, `talos.events.sink=thyra.example.com:8443`, has Talos tell Thyra what it does
while it boots. A machine that has Talos on a disk already stops before it asks for
anything, and this way `thyra bootstrap` and `thyra machines` can say so.

```mermaid
sequenceDiagram
  autonumber
  participant N as New machine (boot ISO)
  participant T as Thyra
  participant G as git (machines/)
  participant Y as You

  N->>T: GET /v1/config?uuid, serial, mac, token
  T-->>N: 503 (pending), so Talos backs off and asks again
  T->>Y: thyra machines: pending, with serial, MAC and address
  Y->>G: add the machine with its tokenSha256 (a commit)
  T->>G: read the checkout's head
  T->>T: render its config with the bundle it holds, approve it
  N->>T: GET /v1/config (next try)
  T->>T: sha256(token) matches?
  T-->>N: 200, the config, once. Deleted from memory.
  N->>N: install onto the OS disk, reboot
  T->>N: next sync adopts it through the Talos API
```

*A machine is approved by being listed in git while `thyra serve` (or bootstrap) runs
with the bundle.*

Note that Thyra serves a config once. A machine that asks again after it enrolled is
never approved by itself, since that is either a reinstall or another machine with the
same uuid, and a human should look first. With a `thyra serve` that holds no bundle,
you can still render and push a single config by hand with `thyra approve`, held in
memory for up to 2 hours.

A few Talos 1.14.7 behaviours, read from its source, shape this:

- **Talos backs off exponentially** while it waits: gaps of 1, 3, 7, 15, 31 and 63
  seconds, then about 2, 4, 8, 17, 34 and 68 minutes, and it stops after 3 hours (a power
  cycle starts it over). That is why an approval waits 2 hours, not 15 minutes.
- **The maintenance API stays closed while it waits.** Talos only opens it after the
  download has failed for good, so nobody on the network can push a config to a waiting
  machine.
- **Never answer 204.** Talos takes it as an empty, successful config.
- Talos only fills in `uuid`, `serial`, `mac`, `hostname` and `code`. It can't report
  disks or a TPM key on this path.

### Before a machine installs

Talos opens no API before it has a config, and with a config it installs at once, onto the
first disk its selector matches. So `thyra bootstrap` hands a new machine two configs. The
first is one to wait with: DHCP on every link, keys made for it alone, and an install
selector that matches no disk. Talos then wipes nothing, says `pending` in its
`UnattendedInstallStatus`, and answers on its API. None of the cluster's secrets are in that
config. Bootstrap reads the hardware there, over those keys, and you settle what depends on
it. If the machine's own config says more about its network than DHCP on every port, the
machine tries that part next, so that a mistake shows while its disks are untouched. The
second is the real config, which goes to the machine through the same API, and with which it
installs.

`.thyra/waiting/<name>/` has the machine as it asked and the keys to it, until it has
installed, so a bootstrap that was interrupted can continue from there. A machine that's turned
off and on asks for a config again, and bootstrap gives it the one it should have by then.

`thyra node add` and `thyra node replace` do the same. A machine that you add by hand, with
a `Machine` and `thyra serve`, gets its real config when it first asks: check its selector
with `thyra hardware check` before.

### The bootstrap image on the boot medium

Each machine's boot medium (a USB stick, an SD card, an eMMC) holds an ISO built for that
machine: our schematic plus the kernel argument above.

```
thyra node token node-1          # once: prints the tokenSha256 for its Machine
thyra node iso node-1            # .thyra/iso/node-1-<version>.iso, built here with the imager
thyra node flash node-1          # pick the medium, write it and read it back (or: node-1 disk4)
```

`thyra bootstrap` does all three for the machines it waits for. `node-1` stands for any
machine name; Thyra knows nothing about the hardware.

The ISO is built on your laptop with the Talos imager rather than by Image Factory, so the
token never leaves it. The imager builds boot media from its own kernel and initramfs, so
Thyra hands it every extension in the Cluster's schematic (pinned through the Talos
version's extensions catalog) and the schematic's `extraKernelArgs`. With a private CA,
the ISO also carries the CA (see Certificates).

It rarely needs rebuilding. The ISO only runs until a machine has its config: what ends
up on the OS disk is the installer named in the served config, and later Talos upgrades
come from Thyra, never from the boot medium. Rebuild and reflash only when

- the served config uses documents the ISO's Talos doesn't know (it validates the config
  before it installs, so keep it on the same minor version),
- the machine's token is rotated, or Thyra's address changes,
- or the ISO lacks a driver the machine needs to reach Thyra, in practice the NIC.

`thyra node flash` writes any medium plugged into your laptop: a USB stick, an SD card, an
eMMC module in a USB adapter. It works on macOS (`disk4`) and Linux
(`/dev/sdb`, or better a `/dev/disk/by-id/usb-…` name). It refuses internal disks, disks
with anything mounted, the disk the laptop runs from and anything larger than 256 GB
(`FLASH_ALLOW_INTERNAL=true`, `FLASH_MAX_GB`), makes you type the disk's name, and
compares the written bytes with the ISO afterwards. Without a disk it lists the external
ones, with their model and size, to pick by number. Writing needs root: thyra asks for
sudo's password (your login's) once, before it writes.

In a checkout of this repository, `just flash-image <image> <disk> [checksum]` writes any other OS the same way, say a
Debian installer for a machine outside the cluster, or a rescue system. The image is a
local file or an http(s) URL, a hybrid ISO or a raw disk image, optionally compressed
(`.xz`, `.gz`, `.zst`, `.bz2`). The checksum checks the file as published: a sha256 or
sha512 hash, or the path or URL of a `SHA256SUMS`/`SHA512SUMS` list, in which it finds
the image's file name. Downloads and decompressed copies are cached in `build/images/`
(`FLASH_CACHE`). Virtual machine disks (`.qcow2`, `.vmdk`, …) and archives are refused:
convert or unpack them first.

```
just flash-image \
  https://cdimage.debian.org/debian-cd/current/amd64/iso-cd/debian-<version>-amd64-netinst.iso disk4 \
  https://cdimage.debian.org/debian-cd/current/amd64/iso-cd/SHA512SUMS
```

### Rewriting a boot medium in place

A boot medium built into the machine, such as an eMMC, is awkward to take out. Talos has
no shell and no API that writes a raw disk, so before a machine is in the cluster its
medium is rewritten on the laptop (above), or the machine boots a fresh ISO from a USB
stick once. Once it runs in the cluster, Thyra writes the medium where it is:

```
thyra node flash node-1 --in-place               # the disk on node-1 that holds a boot ISO
thyra node flash node-1 --in-place --disk sda    # or name it: mmcblk0, /dev/sda, /dev/disk/by-id/...
```

1. It builds the machine's ISO here if it is stale, as `thyra node iso` does.
2. It asks the machine over the Talos API, with the cluster's certificates, which disk to
   write. Without `--disk` that is the one disk holding an ISO. It never picks a blank
   disk by itself, and refuses Talos's system disk, a disk with a Talos partition
   (`META`, `STATE`, `EPHEMERAL`, `BOOT`) or a Talos volume, a disk holding anything but
   an ISO (`bluestore`, `xfs`, ...), read-only and virtual disks, and disks smaller than
   the ISO.
3. It starts a privileged pod pinned to the node in `kube-system`, the namespace Talos
   exempts from Pod Security, with only the node's `/dev` mounted and no service account
   token.
4. The ISO goes to the pod over the Kubernetes API's exec stream, so the token in it is
   never stored anywhere but here. The pod checks that the disk is still the one Talos
   named (same size, nothing mounted or stacked on it), writes, flushes, and compares the
   medium's first bytes with the ISO's sha256.
5. It removes the pod, whatever happened.

You type the disk's name to confirm, as with a medium on the laptop; `--confirm <disk>`
does that in a script. The node keeps running from its system disk throughout: the new
medium matters the next time the machine can't boot that disk, such as in
`thyra node replace`.

### Talos Linux or HeimdallOS

`spec.talos.distribution` says which Talos the machines run: `talos`, Sidero Labs'
[Talos Linux](https://www.talos.dev) (what a `cluster.yaml` without it means), or
`heimdallos`, [HeimdallOS](https://github.com/HeimdallOS/heimdall), a community fork that
keeps Talos's API and machine configuration. `thyra init` writes `heimdallos` unless you
pick Talos Linux (`--distribution talos`, or `2` when it asks). Thyra, `talosctl` and tuppr talk to both the
same way, and the Talos documents in `machineconfig/` are the same. What differs is where the
images come from:

| | Talos Linux | HeimdallOS |
|---|---|---|
| imager and `installer-base` | `ghcr.io/siderolabs` | `ghcr.io/heimdallos` (amd64 only, for now) |
| versions | `v1.15.0` | its own, e.g. `v1.15.0-heimdall.3` (Talos 1.15's API) |
| Image Factory | yes | none: `spec.talos.installer` is required, and `thyra talos installer` builds it |
| official extensions | `ghcr.io/siderolabs/extensions:<version>` | the same catalog, at `spec.talos.extensionsVersion` |

HeimdallOS builds no extensions of its own yet. Its images carry the kernel of Sidero's
pkgs, so the siderolabs/extensions release built against the same pkgs loads on it:
`spec.talos.extensionsVersion: v1.15.0-rc.0` for `v1.15.0-heimdall.3`. Thyra refuses a
HeimdallOS Cluster with official extensions and no `extensionsVersion`. Move the two
versions together, by hand: the newest extensions are not always built for that kernel.

A new HeimdallOS cluster:

```sh
thyra init --zot here   # HeimdallOS v1.15.0-heimdall.3, installer in zot
```

With tuppr, an upgrade swaps the tag of the installer a machine was installed from, so the
new version's installer must be in the registry first: set the new version in
`cluster.yaml`, run `thyra talos installer`, then let the version bump through (both
versions are bumped by the same Renovate comment). Thyra doesn't move a running cluster
from one distribution to the other: that is a `talosctl upgrade --image` to the other's
installer on each machine, then a commit of the new `distribution`, `version` and
`installer`, after which `thyra plan` shows nothing to do.

### Where Talos images come from

A machine runs two images in its life, and both come from the Cluster's
`spec.talos.schematic`, an Image Factory schematic as the Factory takes it. Thyra works
out its ID itself (`thyra talos schematic --id`); `thyra talos schematic --register`
registers it with the Factory, and `thyra bootstrap` does that for you.

- **The boot ISO** is always built here (`thyra node iso`), as above, for
  `spec.talos.arch` (`amd64` unless you set `arm64`).
- **The installer**, which is what ends up on the OS disk and what upgrades install, is
  `TALOS_INSTALLER_IMAGE` in `machineconfig/common/install.yaml`. By default (Talos Linux) that is
  the [Image Factory](https://factory.talos.dev)'s:
  `factory.talos.dev/metal-installer/<SCHEMATIC_ID>:<TALOS_VERSION>`. `TALOS_FACTORY_URL`
  points `thyra talos schematic --register` at a self-hosted Image Factory instead.

To run without Image Factory, or with Secure Boot, build the installer yourself: set
`spec.talos.installer` to a repository the machines can pull from (the path, without the
tag), and `thyra talos installer` builds it from the distribution's `installer-base`
plus the schematic and pushes it as `<installer>/<schematic id>:<version>`, one
repository per schematic as the Image Factory lays them out: another set of extensions is
another image, never a tag pushed over. It builds one for the Cluster's schematic and one
for each machine with extensions of its own; `--missing` only those the registry lacks,
`--machine <name>` only that machine's. `--push-to` (`TALOS_REGISTRY`)
overrides where it is pushed, for when your laptop reaches the registry by another name
than the machines do. A `host:port` registry is taken to speak plain HTTP, and the
machines then need a `RegistryMirrorConfig` saying so
([docs/secure-boot.md](docs/secure-boot.md) has one).

#### Signed installers

thyra signs every installer it builds, as [cosign](https://docs.sigstore.dev) does: the
signature is an image of its own beside the installer, tagged `sha256-<digest>.sig`. The key
is the cluster's, ECDSA P-256 like cosign's, made in `.thyra/image-signing/` with the first
installer. Nothing goes to a public transparency log. This isn't Secure Boot, whose keys
sign what is inside the image, for the firmware: this one says who pushed the image.

```sh
thyra talos sign        # sign the installers the registry has already, without a build
cosign verify --key .thyra/image-signing/cosign.pub --insecure-ignore-tlog=true \
  <installer>/<schematic id>:<version>
```

An installer the registry had before is only signed when you ask, since anyone who can push
there may have made it. thyra also gives its [zot](#a-registry-cache-thyra-zot) the public
key, and zot's web UI then shows the installer as signed, by a key it trusts. A zot set up
before thyra signed anything needs `thyra zot up` and `thyra talos sign` once.

The machines don't check signatures unless you tell them to, with a document such as
`machineconfig/common/image-verification.yaml`:

```yaml
apiVersion: v1alpha1
kind: ImageVerificationConfig
rules:
  - image: zot.example.com:5443/heimdallos/installer/*
    publicKey:
      certificate: |
        (what is in .thyra/image-signing/cosign.pub)
```

Talos then refuses to install or upgrade from an installer there that this key didn't
sign. Sign what is there first, and back the key up: with a new one, the machines need the
new `cosign.pub` before they take another installer.

Images zot caches from other registries keep their makers' signatures, but zot fetches a
signature only when someone asks for it (`cosign verify`, Flux, or a Talos rule for that
registry). Until then its web UI says "Not signed", whatever the registry it came from has.

#### A private installer

The installer's repository doesn't have to be public. `thyra talos registry-login <host>`
(and `thyra init`, when it asks for the installer) keeps a read-only login for the
machines in `.thyra/registry-auth.yaml`, as Talos `RegistryAuthConfig` documents. Like the
secrets bundle, it never goes into git: Thyra adds it to every machine's config when it
renders with the secrets, and `thyra serve` holds it with the bundle. Talos uses it for
every pull from that registry, the installer at install and at each upgrade included.
For ghcr.io, that is your user name and a classic token with only `read:packages`.

#### System extensions

The Cluster's `spec.talos.schematic` holds the extensions every machine gets. A machine
can have its own on top (a GPU's driver, say), in its `Machine`:

```yaml
spec:
  role: worker
  extensions: [siderolabs/nvidia-open-gpu-kernel-modules-production]
```

It then has a schematic of its own, and its own installer; new machines install the
Cluster's. `thyra talos extensions` does the editing:

```sh
thyra talos extensions available intel       # the catalogue of spec.talos.extensionsVersion
thyra talos extensions add i915 lldpd        # every machine (cluster.yaml)
thyra talos extensions add zfs --machine node-3
thyra talos extensions remove zfs --machine node-3
thyra talos extensions list                  # each schematic, its installer, what each machine runs
```

`add` checks the names against the extensions catalogue (`i915` is enough for
`siderolabs/i915`, and a typo gets a "did you mean"), edits `cluster.yaml` or the
`Machine` with its comments kept, writes what some extensions need before they do
anything (`common/<name>.yaml` for every machine, the `Machine`'s `spec.patches` for one:
`lldpd`'s and `nut-client`'s `ExtensionServiceConfig`, `zfs`'s `KernelModuleConfig`, ...),
points at the extension's README, and builds (or registers) the installer. One every
machine now has leaves the `Machine`s that listed it. `remove` says which files still
configure what it took off. Then commit and `thyra sync`: each machine whose
schematic changed reinstalls, one at a time and drained, as in
[Reinstalls](#reinstalls-a-new-schematic-or-installer).

#### Addresses: DHCP or static

Thyra reaches a machine at the address in its Machine, and the cluster's endpoint is
the first control plane's, so a machine must keep its address. (If another machine
answers there, Thyra tells by its `uuid`, and leaves it alone.) With
`spec.network.addresses: dhcp` (the default) that is your DHCP server's job: reserve one
per machine. With `static` (`thyra init --addresses static`), bootstrap asks each new
machine's address, gateway and DNS servers before it installs. The defaults are what DHCP
gave it on the link it reached Thyra from. Then it writes them into the Machine's
`spec.patches`:

```yaml
patches:
  - apiVersion: v1alpha1
    kind: LinkAliasConfig            # the link, by its MAC: names differ between boards
    name: lan
    selector:
      match: mac(link.permanent_addr) == "00:1e:06:45:00:02"
  - apiVersion: v1alpha1
    kind: LinkConfig
    name: lan
    addresses:
      - address: 192.168.1.203/24
    routes:
      - gateway: 192.168.1.1
  - apiVersion: v1alpha1
    kind: ResolverConfig
    nameservers:
      - address: 192.168.1.1
```

With a `LinkConfig`, Talos no longer runs DHCP on the other ports by itself, so a port that
needs it gets a `DHCPv4Config`. Make sure to keep the address out of your DHCP server's pool,
or reserve it there.

`thyra node address <name>` does the same for a machine that's already in the cluster. It
reads what DHCP gave the machine over the Talos API, asks for the gateway and DNS servers, and
writes it into the machine's file. Next, commit that and run `thyra sync`, which changes the
network without a reboot. The machine keeps its address, since etcd and Cilium find it there.
To give it another one, remove the machine and add it again.

#### Moving the endpoint

The cluster's endpoint is also the issuer of the tokens that pods get for the Kubernetes API, and
the API server only accepts tokens from its own issuer. If you change `endpoint` once the cluster
is up and running, it turns down the tokens that pods already have until they're renewed, which
takes up to an hour. Cilium, Flux, and everything else that talks to Kubernetes is cut off until
then. To avoid this, keep the old endpoint as the issuer in `controlplane/issuer.yaml`:

```yaml
apiVersion: v1alpha1
kind: KubeServiceAccountConfig
issuer:
  issuerURL: https://192.168.1.203:6443 # the endpoint so far
```

It's only a name, so nothing has to answer there any more. Commit it together with the new
endpoint, and run `thyra sync`. If it's missing, `thyra sync` stops before it changes anything.

#### Networks: VLANs, bridges for VMs, and subnets

By default, Talos runs DHCP on every port, and uses 10.244.0.0/16 for pods and 10.96.0.0/12
for services. With `--advanced`, `thyra bootstrap` also asks about your networks. It does so
once the first machine's ports have names, and before any disk is wiped. We then settle

- whether VMs should be able to join `lan`, and who should use each of the other ports. That's
  either the machines (e.g. for storage), VMs, both, or nobody. If it's the machines, we also
  need their subnet there, or `dhcp`.
- which VLANs there are, by their IDs, with a name for each, the port that carries it, and who
  uses it.
- which network Kubernetes and etcd should use, if the machines are on several.
- an address for the Kubernetes API which the control planes share. It becomes the cluster's
  endpoint, and stays reachable when one of them is down.
- the subnets for pods and services, which are hard to change later.

Next, we ask which address each machine should have on every network with a subnet, and suggest
the same host part as it has on `lan`. The machine then tries its networks while its disks are
untouched. If Thyra can't reach it there within a minute, Talos goes back to the network it
had, and we ask again. `thyra init --advanced` only asks whether you want any of this, and
leaves the rest to `thyra bootstrap`.

The result is plain Talos documents. To change them later, edit them, commit, and run
`thyra sync`, which has each machine try them in the same way.

| File | Holds |
| --- | --- |
| `common/networks.yaml` | the VLANs, a bridge `br-<name>` for each network that VMs can join, the ports that use DHCP, the subnet that Kubernetes uses, as well as the subnets for pods and services |
| `controlplane/etcd.yaml` | the subnet that etcd uses |
| `controlplane/vip.yaml` | the address that the control planes share |
| `controlplane/issuer.yaml` | the endpoint so far, if the cluster is already up and running, so that its pods' tokens stay valid when that [moves](#moving-the-endpoint) to the shared address |
| `machines/<name>.yaml` | the machine's own addresses, as well as the MAC address that a bridge takes from its port, so that the machine keeps its DHCP lease |
| `bootstrap/10-cilium.yaml` | the values that Cilium needs to leave Multus and the VMs' VLANs alone, and to find the machine's address on a bridge |

If Flux takes over Cilium, its `HelmRelease` needs the same values.

VMs join a network through its bridge. With [Multus](https://github.com/k8snetworkplumbingwg/multus-cni)
installed, we name that bridge in a `NetworkAttachmentDefinition`, and the VM then names that as
one of its networks:

```yaml
apiVersion: k8s.cni.cncf.io/v1
kind: NetworkAttachmentDefinition
metadata:
  name: iot
spec:
  config: |
    {
      "cniVersion": "0.3.1",
      "name": "iot",
      "type": "bridge",
      "bridge": "br-iot"
    }
```

The VM asks the DHCP server on that network for its address, whereas a pod needs an `ipam` in
there as well. Talos already has the plugins `bridge` and `host-local`, and you can find an
example with both in `hack/lab/pods/guest.yaml`. Thyra doesn't install Multus or KubeVirt. Note
that Multus's own manifest only gives its daemon 50 MiB of memory, so make sure to raise that
limit. Also note that the `bridge` plugin turns off IPv6 router advertisements on a bridge once
something joins it, so a machine shouldn't depend on those for its address on `br-lan`.

If the cluster is already up and running, `thyra bootstrap --advanced` asks the same questions,
except about what can't change any more, which is the subnets for pods and services, and the
network that Kubernetes and etcd use. Every machine has to answer, since we read their ports.
We then commit the result, leave the machines as they are, and list what's left for you to do:

1. Give Cilium the new values, either in its `HelmRelease` or with `cilium upgrade`, and
   restart it. Make sure to do this first if VMs can join `lan`. With `forceDeviceDetection`,
   Cilium follows a machine's address to the bridge by itself. Without it, the machine's pods
   can't reach anything outside the cluster once the address has moved.
2. Run `thyra sync`. The machines don't reboot. If you use Flannel, and VMs can join `lan`,
   restart Flannel afterwards, since it stays on the port that had the address when it started.
3. If the control planes now share an address, set it as `endpoint` in `cluster.yaml`, commit,
   and run `thyra sync` again. Thyra reaches Kubernetes through the endpoint, so one of the
   control planes needs to have the address by then.

#### Partitions

By default, Talos uses the whole install disk for container images, logs, and etcd's data. With
`--advanced`, `thyra bootstrap` asks how much of it Talos should use, right after you've picked
the first machine's install disk. The rest of that disk, and the other disks, can then hold
volumes for your own data. For each volume, we ask for

- its name, e.g. `data`.
- the disk it should be on, and how big it should be. Press Enter to give it all that's left.
- whether it should have a filesystem, or be raw. Pods find one with a filesystem in
  `/var/mnt/<name>`, e.g. with a `hostPath`. A raw one is for software that wants a partition of
  its own, e.g. Ceph, and can be found at `/dev/disk/by-partlabel/r-<name>`. Note that Ceph skips
  a partition with `ceph` in its name, so we ask for another name then.

Every machine gets the same partitions, so we only ask about the next machines if a volume
doesn't fit on their disks. They can go on without it. A disk that you don't pick is left as it
is. Talos only makes a volume where there's free space, so if a disk already holds something, we
ask if you want to wipe that disk as well. It's then on the list of disks that you confirm before
anything is wiped. Once a machine is installed, we check that its volumes are there.
`thyra init --advanced` only asks whether you want partitions, since it can't see the disks yet.

The answers end up in `common/volumes.yaml` as plain Talos documents, e.g.

```yaml
# Talos's own partition: container images, logs, and etcd's data.
apiVersion: v1alpha1
kind: VolumeConfig
name: EPHEMERAL
provisioning:
  maxSize: 100GB
---
# Pods find it in /var/mnt/data. Without a maxSize it gets all that's left.
apiVersion: v1alpha1
kind: UserVolumeConfig
name: data
provisioning:
  diskSelector:
    match: system_disk
  minSize: 1GB
```

To add a volume later, add it there, commit, and run `thyra sync`. If there's free space for it,
Talos makes it right away, without a reboot. Note that

- Talos takes a disk with an old MBR partition table for an empty one, and writes over it. We ask
  before that during the bootstrap, though `thyra sync` can't, so make sure to check the disk.
- how much Talos uses itself is settled when a machine is installed. To change that, you have to
  reinstall the machine, e.g. with `thyra node replace <name>`. If it's the only control plane, you
  have to [reset it](#resetting-a-machine) and start a new cluster there instead.
- reinstalling a machine wipes its install disk, with the volumes on it. A volume on another disk
  keeps its data, since Talos finds it again by its name.
- taking a volume out of the file doesn't delete it. Its partition stays until you drop it with
  `talosctl wipe disk <partition> --drop-partition`.
- if you encrypt Talos's own partition, as in [docs/secure-boot.md](docs/secure-boot.md), a
  volume with a filesystem is encrypted in the same way.

#### A registry cache: thyra zot

Every image the machines pull can come through a [zot](https://zotregistry.dev) that
thyra runs: the installer at each install and upgrade, Kubernetes' own images, and your
workloads'. zot fetches an image from its registry the first time a machine asks for it
and keeps it, so a reinstall or an upgrade of every node fetches it once.

```sh
thyra init --zot here            # or answer yes when init asks
thyra bootstrap                  # starts zot here before the first machine boots
thyra zot status                 # whether it answers, and what it holds
```

`thyra zot config` writes `machineconfig/common/registry-cache.yaml`: a `RegistryMirrorConfig`
for each of docker.io, ghcr.io, registry.k8s.io, quay.io, factory.talos.dev and the
installer's registry (`--upstream` adds more; `http://host:port` for one without TLS),
each pointing at zot under that registry's name, and the CA as a `TrustedRootsConfig`.
A machine that can't reach zot pulls from the registry itself, so a cache that is gone
never stops an install. zot speaks TLS with a certificate from `.thyra/ca` and lets no
one in without a login: the machines' own, read only, is in `.thyra/registry-auth.yaml`
with the secrets; `admin` (`.thyra/zot/admin-password`) is yours. For private registries
zot uses the logins in `registry-auth.yaml` too, so the machines only need zot's.

To see what it holds, `thyra zot status` lists its repositories, and zot's web UI is at
`https://<zot>/home`: sign in as `admin`. Its certificate is for zot's address, not
localhost, and comes from your own CA, so a browser warns until you trust
`.thyra/ca/ca.crt` (on macOS, `security add-trusted-cert -r trustRoot -k
~/Library/Keychains/login.keychain-db .thyra/ca/ca.crt`). With the CA trusted, any registry client works too,
such as `crane ls <zot>/heimdallos/installer` after `crane auth login`.

zot listens on port 5443 unless `--zot host:port` says otherwise. Not 5000, the
registry's usual port: on macOS the AirPlay Receiver holds 5000 (and 7000), and podman
then starts zot without the port, so the machines and thyra reach AirPlay instead.
`thyra init` offers only ports nothing here holds (zot's, and Thyra's 8443: the next
free one up when it is taken), and thyra checks again before it starts zot.

zot can hold your own installer too, so Secure Boot needs no registry account: with a
cache, `thyra init` offers `<zot>/talos/installer` as the installer's repository (and
`--secure-boot --zot here` takes it without asking). thyra pushes it with the `admin`
login and the CA in `.thyra`, so docker or podman need no login, and the machines pull it
with theirs. It is zot's own repository, not a cached one: it lives in `.thyra/zot/data`,
and a zot that moves (into the cluster, say) needs it pushed again, with
`thyra talos installer` after you change `spec.talos.installer`.

Where it runs:

| | |
|---|---|
| `thyra zot up` / `down` | here, as a container (podman or docker); its images in `.thyra/zot/data` |
| `thyra zot bundle <folder> --address nas.lan` | a folder with `compose.yaml`, the config, logins and certificate, to copy to a NAS or any container host and `docker compose up -d` |
| `thyra zot cluster --address <LB IP>` | in the cluster: zot's Helm chart (a HelmRelease for Flux under `clusters/<name>/zot/`, else values for `helm`), and its Secret, which thyra puts in the cluster, never in git. Flux or helm runs zot; thyra only writes its config |

A laptop goes away, so a zot that bootstrap started there is for the bootstrap, and for
the times you run Thyra there. Moving it is a new address in `registry-cache.yaml`: the
command for the new place rewrites it, and a commit and `thyra sync` (no reboot)
points the machines there.

In the cluster, zot pulls its own image and the CNI's through the mirrors that point at
it; since a machine falls back to the registry when zot doesn't answer, that works. Pin
the LoadBalancer IP (`--address`), give it a volume (`--storage-class`, one replica), and
push your own installer to it with `thyra talos installer` before an upgrade: tuppr's
controller looks the image up itself, so it needs the CA and a login, through its chart's
values.

### Gates

A gate is a named check that passes or fails. The rollout waits for every gate to pass
before each machine changes, and again after, for up to `gateTimeout` (30 minutes by
default). While a gate fails, the rollout is `blocked`.

The gate kinds are compiled into Thyra rather than scripts in the repository, so a commit
can never make Thyra run code.

- `etcd` – every member answers without errors, asked through the Talos API.
- `nodes` – every Kubernetes node is Ready.
- `condition` – a field of any Kubernetes object, picked by a JSONPath, equals a value.
  This is where clusters differ, e.g. Ceph's health.
- `http` – a URL answers with the expected status (200 by default).
- `tuppr` – no [tuppr](#upgrades) upgrade has a node in flight. Always checked, listed or
  not; it passes where tuppr isn't installed.

Without `machineconfig/rollout.yaml`, the gates are `etcd`, `nodes` and `tuppr`. With a
RolloutPolicy there, they are what you list, and `tuppr`:

```yaml
apiVersion: thyroros.dev/v1alpha1
kind: RolloutPolicy
metadata:
  name: rollout
spec:
  paused: false        # true holds every apply and upgrade, so pausing is a commit too
  drain: true          # cordon and evict before a reinstall
  drainTimeout: 15m
  gateTimeout: 30m
  readyFor: 30s        # a changed machine stays ready this long before the next; 0s doesn't wait
  rebootMode: default  # or powercycle: reinstalls reboot through the firmware, not kexec
  gates:
    - type: etcd
    - type: nodes
    - name: ceph
      type: condition
      apiVersion: ceph.rook.io/v1
      resource: cephclusters
      namespace: rook-ceph
      object: rook-ceph
      jsonPath: '{.status.ceph.health}'
      equals: HEALTH_OK
```

After Thyra changes a machine (an apply, or a reinstall), the machine must stay ready for
`readyFor` in a row before the rollout goes on: Talos's own machine status (its services,
static pods and Kubernetes node) ready, and every static pod running its new manifest,
since kubelet restarts a changed one tens of seconds later while the machine still says it
is ready. A change that breaks a machine a little later, such as an API server that
restarts into a crash loop, stops the rollout there. A machine that wasn't ready before
the change isn't waited for, and the gates still are. The idea and the static pod check
come from [topf](https://github.com/postfinance/topf)'s stabilisation.

A machine tries a change to its network first, which includes its firewall rules. It keeps the
change once Thyra has reached it there for ten seconds in a row. If Thyra can't reach it, Talos
goes back to the old network by itself after a minute, and the rollout stops. This means that a
mistake in a network document doesn't cut a machine off.

`rebootMode: powercycle` makes a reinstall reboot through the firmware instead of Talos's
default (a kexec where it can), for hardware that misbehaves after a kexec.

### Upgrades

New Talos and Kubernetes versions are [tuppr](https://github.com/home-operations/tuppr)'s
to roll out, not Thyra's. tuppr is a controller in the cluster: its `TalosUpgrade` holds
the Talos version every machine runs and its `KubernetesUpgrade` the Kubernetes one. It
upgrades one machine at a time behind its own health checks, and Kubernetes in the order
Kubernetes needs (every API server before any kubelet, then CoreDNS and kube-proxy), as
`talosctl upgrade-k8s` does. `--tuppr` on `thyra init` grants it the Talos API, and with
`--flux-operator` writes it for Flux to install:

```
machineconfig/controlplane/tuppr-talos-api-access.yaml   os:admin for pods in system-upgrade
clusters/<name>/tuppr.yaml                       two Flux Kustomizations: tuppr, then the upgrades
infrastructure/tuppr/controller/                 the namespace and tuppr's Helm chart
infrastructure/tuppr/upgrades/                   the TalosUpgrade and the KubernetesUpgrade
```

For Thyra, `spec.talos.version` and `spec.kubernetesVersion` in the Cluster are what new
machines install and get. Keep them the same as tuppr's: the Renovate comments on both
are the same, so one update bumps them together. Running machines keep what they run:

- A new Talos version plans as `apply`, for the installer image in the config, and the
  reason says tuppr moves the machines.
- A new Kubernetes version plans as `apply` too, but at sync Thyra reads the version each
  machine runs and renders its config for that one, so an apply never undoes, or gets
  ahead of, a `KubernetesUpgrade`. A machine half way through a Kubernetes upgrade (API
  server moved, kubelet not yet) stops the sync until tuppr is done.
- While tuppr has a node in flight (draining, upgrading, rebooting, or in a hook), the
  `tuppr` gate holds Thyra's rollout. It is always checked, and passes where tuppr isn't
  installed.

`thyra init` writes `kubernetesVersion` into `cluster.yaml` (`--kubernetes-version`,
default the one Thyra's Talos library ships). Left out, it would follow Thyra's releases.

Talos API access for tuppr means a standing `os:admin` grant: anyone who can run a pod in
`system-upgrade` can do anything on every machine. Thyra itself has admin access only
while a sync, serve or bootstrap runs on your machine. Keep that namespace to tuppr.

#### Reinstalls: a new schematic or installer

tuppr only moves a machine whose Talos version differs from its target, so a new
schematic (another extension, another kernel argument) or another `spec.talos.installer`
at the same version is Thyra's. It plans as `upgrade` and Thyra reinstalls each machine at
the Talos version it runs. If that isn't the Cluster's version, the sync stops and says
so: let the `TalosUpgrade` finish first, and change the schematic in a commit of its own.
Each schematic has its own installer (`<installer>/<schematic id>:<version>`), so a new
one never hides behind an old tag. Before it drains a machine, the sync checks that the
registry has the installer it reinstalls from; after the reboot, that the machine runs
every extension its schematic holds, and it stops the rollout if not. `thyra plan` warns
about any installer the machines need that isn't there yet, also the one for a new
`version` in `cluster.yaml` that a tuppr `TalosUpgrade` will pull.

```mermaid
sequenceDiagram
  participant T as Thyra
  participant K as Kubernetes API
  participant N as Machine

  T->>K: gates pass? (tuppr idle too)
  T->>K: cordon
  loop until no pods left, or drainTimeout
    T->>K: evict (Eviction API, so PodDisruptionBudgets hold)
  end
  T->>N: read boot_id
  T->>N: upgrade to the new installer, same version
  Note over N: Talos takes the etcd upgrade lock<br/>and checks etcd health first
  N->>N: install, reboot
  loop until a new boot_id on the same version, or 30 min
    T->>N: boot_id, version?
  end
  loop until ready for readyFor in a row
    T->>N: machine status, static pods?
  end
  loop until the API answers
    T->>K: uncordon
  end
  T->>N: dry-run, apply if the config differs
  T->>K: gates pass?
```

*A reinstall of one machine. DaemonSet, static and finished Pods are left on the node.*

The uncordon retries because the API server may not answer straight after the reboot: it
may run on the very machine that just came back, or a VIP may be moving. A machine that
comes back on another version means the reinstall didn't take, since Talos falls back to
the previous boot entry, and the rollout stops there.

### Bootstrap and etcd snapshots

`thyra etcd bootstrap` starts etcd on the first control plane in `machines/` (by file
name). Bootstrapping
twice starts a second etcd cluster, so it is careful about it. It asks every control plane
for etcd members first and stops if any has some. A control plane that doesn't answer
could be running etcd already, so it keeps asking for `--wait` (5 minutes by default: a
machine that was just installed is still rebooting) and then stops, unless
`--allow-unreachable` says those aren't installed yet. Talos itself refuses as well, on a
machine whose etcd data isn't empty.

`thyra etcd snapshot` saves a snapshot from the first control plane that answers. It
mints a certificate with only the `os:etcd:backup` role, which can do nothing else. A
snapshot contains every Kubernetes Secret, so it goes to `.thyra/snapshots/`, which git
ignores, unless `--out` names another file. Copy it off your machine yourself.

```
thyra etcd bootstrap                # once; thyra bootstrap runs it for you
thyra etcd snapshot                 # .thyra/snapshots/etcd-<cluster>-<time>.snapshot
```

### Resetting a machine

To install a machine again, or to take it out for good, use `thyra node replace` and
`thyra node remove` ([above](#adding-replacing-and-removing-machines)): they see to the rest
of the cluster too. `thyra node reset <name>` is the wipe alone, with Talos's reset, as
`talosctl reset` and topf's `reset` do. By default it drains the node, leaves etcd (a
control plane), wipes the whole system disk, Talos included, and shuts the machine down. It
finds the machine at the head, reaches it with a certificate minted from the bundle, asks
before it starts (`--yes` doesn't), and forgets the machine in the state folder. Git still
lists it, so the next plan installs it again when it enrols.

```
thyra node reset node-3                       # wiped and turned off
thyra node reset node-3 --system-labels-to-wipe STATE,EPHEMERAL --wait
                                              # Talos stays installed, boots into maintenance mode
thyra node reset node-3 --wipe-mode user-disks --user-disks-to-wipe /dev/nvme1n1
```

`--graceful=false` skips the drain and leaving etcd, for a broken cluster or the last
control plane. A machine in maintenance mode gets a config only through enrolment: Thyra
never sends one over the unauthenticated maintenance API, so to install it again, boot it
from its boot medium.

The only control plane can't be replaced, since the cluster is on it. To start a new cluster
there with the same settings, reset it and run bootstrap again. It is asked about like a new
machine once it has booted from its boot medium, but keeps what its `Machine` says. So
bootstrap asks only what git leaves open, such as the disk where the install selector picks
several, and before it wipes one:

```
thyra node reset node-1 --graceful=false --reboot
thyra bootstrap                               # 0 more machines
```

`thyra node reset` can't wipe a machine that doesn't answer. Pick *Reset system disk* in the ISO's
boot menu instead. `thyra bootstrap` then asks if the machine was wiped, since it may also just be
turned off.

With `--advanced`, it also asks about [partitions](#partitions) and
[networks](#networks-vlans-bridges-for-vms-and-subnets), if the cluster doesn't have any yet.

## Running Thyra

`thyra bootstrap`, `thyra node add` and `thyra node replace` run Thyra for as long as they
need it. Machines reach it at the Context's `spec.thyra.url`, so that address has to stay
yours: your machine's IP, or a name that points at it. The address Thyra sees a machine at
is the machine's own when nothing sits in between, such as a NAT or a proxy.

`thyra serve`, in your cluster's repository, runs it by itself with the same settings (from
`.thyra/`), for those who write each `Machine` by hand. It holds the secrets bundle in
memory while it runs (`--hold`, 12 hours at most by default), hands each machine listed in
git its config, also while a sync waits on its gates, and syncs the head, which adopts a
machine once it has installed. `thyra machines` shows what asked for a config, with its uuid
and address, and `thyra node token <name>` prints the `tokenSha256` for its `Machine`.

`thyra talosconfig --out <file>` and `thyra kubeconfig --out <file>` mint your own access
again, for `talosctl` and `kubectl`. The certificates come from the secrets bundle and
can't be revoked, so they expire: after 12 hours unless you ask for longer (a week at most).
Thyra itself never uses those files, nor your shell's `KUBECONFIG`, which may name another
cluster. Each command mints its own access from the bundle and keeps it in memory: `thyra
plan` and `thyra status` for ten minutes, `thyra sync` for as long as it may take. To make
the gates and drains use a kubeconfig of yours, name it with `--kubeconfig` or
`THYRA_KUBECONFIG`.

Secure Boot with keys of your own is optional: see [docs/secure-boot.md](docs/secure-boot.md).

### Certificates: a private CA

Machines fetch their configs from Thyra over HTTPS, so they have to trust its
certificate. `thyra init` makes a CA in `.thyra/ca/` once, and a certificate for Thyra
that it signs, and:

- `thyra serve` (and bootstrap's Thyra) serves that certificate,
- the CLI trusts the CA (`THYRA_CA_CERT`), not through the system's trust store,
- `thyra node iso` adds a `talos.config.early` kernel argument that carries the CA as a
  `TrustedRootsConfig`. Talos loads it before it fetches `talos.config`, so the machine
  trusts Thyra from its first boot. The CA certificate is public, so this is safe.
  `thyra node iso` refuses when the certificate doesn't name Thyra's address.

The CA has an ECDSA P-384 key (`--key-type ecdsa-p256` for P-256), and the certificates
it signs use the same curve. Its key type is set when it is made, since boot media carry
it. ECDSA only: an RSA or ML-DSA CA certificate doesn't fit in a kernel argument (an
ML-DSA-65 one is about 5.5 KB; the x86 command line holds 2 KB). Connections already use
hybrid post-quantum key exchange (X25519MLKEM768), Go's default since 1.24.

`thyra ca [names...]` makes a new server certificate, e.g. `thyra ca thyra.example.com
192.0.2.5` for a name and your machine's IP. It lasts 397 days; run `thyra ca` again to
renew it (the CA stays). Thyra reloads the files every hour, so no restart is needed. The
CA lasts ten years. Back up `ca.key` with the secrets bundle: whoever holds it can mint
certificates the machines accept. A new CA means building the ISOs again.

### Secrets

Nothing secret is committed: `.thyra/` holds the cluster's secrets bundle, Thyra's admin
token, the node tokens, the private CA, the Secure Boot keys and the image signing key, and
git ignores it.
`thyra serve` only ever gets the sha256 of the admin token and of each node token.
Registry logins for the machines (`registry-auth.yaml`) go with the bundle and are held
in memory, like it. Back up the bundle, `ca/ca.key` and `secureboot/`: the cluster can't
be managed without the first, and machines trust the others.

### Starting over

`thyra init` and `thyra bootstrap` offer to start over if there's already a cluster here, and
`thyra reset --scaffold` does the same on its own. What they made is moved to
`.thyra.reset-<time>/`, and you're asked every question again. That's `.thyra/`,
`machineconfig/`, `bootstrap/`, and what init wrote for Flux, though your own files stay where
they are. Nothing is deleted. The folder keeps each file's place, so you can undo it by moving
them back. Git ignores it, since it holds secrets, and you can delete it once you don't need it
any more. `thyra reset` alone leaves the documents in git as they are.

The keys in `.thyra/` are kept, as well as the boot media and images made with them, unless you
say no when we ask (`--keep-keys=false`). New keys cut you off from what has the old ones:

- the Talos secrets: you can't reach a cluster that runs with the old ones any more, be it with
  Thyra, `talosctl`, or `kubectl`. You can only wipe its machines from their boot media.
- the Secure Boot keys: a machine with the old ones in its firmware doesn't boot anything signed
  with the new ones, until you enrol those there ([docs/secure-boot.md](docs/secure-boot.md)).
- the private CA and the machines' tokens: the boot media you've written so far stop working.

The machines aren't touched, so one that runs the old cluster continues to do so. To use it again,
[wipe it](#resetting-a-machine) first, while Thyra still knows it.

### Commands

`thyra help` lists them all, and `thyra completion bash|zsh|fish` writes shell completions. In your cluster's repository none of them needs a flag for
the repository, the secrets or Thyra's URL.

| Command | What it does |
|---|---|
| `thyra init`, `thyra bootstrap` | start a cluster: [Getting started](#getting-started) |
| `thyra reset [--scaffold] [--keep-keys=false]` | start over in this repository: [Starting over](#starting-over) |
| `thyra node list [--output json]` | every machine: the Talos and Kubernetes versions it runs, its node, and what a sync would do to it |
| `thyra node add\|replace\|remove <name>` | machines that come and go: [Adding, replacing, and removing machines](#adding-replacing-and-removing-machines) |
| `thyra node address <name>` | a static address for a machine in the cluster: [Addresses](#addresses-dhcp-or-static) |
| `thyra node token\|iso\|flash <name>` | a machine's enrolment token, boot ISO, and writing it to a medium |
| `thyra node reset <name>` | wipe a machine as `talosctl reset` does (drained and out of etcd first), and forget it in the state folder: [Resetting a machine](#resetting-a-machine) |
| `thyra serve [--hold 12h]` | the server alone, to enrol machines by hand: it holds the secrets, hands machines in git their configs, and syncs the head |
| `thyra talos schematic [--id] [--register]`, `keys`, `installer [--missing] [--machine <name>]`, `sign` | the Image Factory schematic (`--register` registers every machine's); Secure Boot keys; our own installers, one per schematic, [signed](#signed-installers); a signature for the ones the registry has already |
| `thyra talos extensions list\|available\|add\|remove` | system extensions, for every machine or one (`--machine`): [System extensions](#system-extensions) |
| `thyra zot up\|down\|status\|config\|bundle\|cluster` | a registry cache for the machines: [A registry cache](#a-registry-cache-thyra-zot) |
| `thyra talos registry-login <host> [--user]` | keep a login the machines pull images with (a private installer, zot); `--user` shares it with every cluster |
| `thyra hardware report`, `thyra hardware check <report>…` | a machine's hardware, read from a live Linux on it, and whether the cluster's selectors fit it: [Hardware](#hardware) |
| `thyra render <name>… \| --all` | render and validate machine configs |
| `thyra plan [--detailed-exitcode]` | what the head would change; with `--detailed-exitcode` it exits 2 when that is something, 0 when nothing, 1 on errors (as `tofu plan` does), for a scheduled check that every commit is applied |
| `thyra status` | the rollout: state, machine, step and gates |
| `thyra sync [<machine>…]` | apply the head from here, in the foreground: to every machine, or to those named |
| `thyra etcd bootstrap`, `thyra etcd snapshot` | start etcd, once; save a snapshot |
| `thyra talosconfig`, `thyra kubeconfig` | mint your own short-lived access for `talosctl` and `kubectl` |
| `thyra ca` | Thyra's certificate from the private CA |
| `thyra machines`, `approve`, `revoke`, `forget` | the machine table, by hand |
| `thyra cluster env`, `thyra version` | for scripts |

Outside a cluster repository, the commands that follow the repository take `--repo`,
`--branch`, `--path`, `--state-dir` and `--secrets`, or
`THYRA_REPO`, `THYRA_BRANCH` and so on, and the client commands take `--url` and
`--token`, or `THYRA_URL` and `THYRA_ADMIN_TOKEN`.

## Test lab

`just lab up` starts Thyra on this machine and four Talos VMs shaped like small bare-metal nodes, and
`just lab e2e` drives Thyra through everything above against them. It is the "single-host
virtualisation lab" layer of [Dataverket](https://github.com/dataverket-org)'s test
environments (their ADR 003), and borrows from their akkurat-nok-nett workshop: machines
boot a fixed ISO, ask an HTTP service what to do, and install.

```mermaid
flowchart TB
  subgraph l0["Unit tests (every push)"]
    u["go test: fakes for Talos,<br/>client-go fake clientset, httptest"]
  end
  subgraph l2["Lab (CI on changes to thyra/ or hack/, nightly, by hand)"]
    direction LR
    th["thyra serve<br/>on the bridge gateway"]
    subgraph vms["Talos VMs (QEMU, KVM or hvf)"]
      v1["lab-01"]
      v2["lab-02"]
      v3["lab-03"]
    end
    e2e["thyra/e2e<br/>(build tag e2e)"]
    e2e -- "CLI and HTTP only" --> th
    vms -- "talos.config" --> th
    th -- "Talos API" --> vms
  end
  subgraph l3["Hardware (by hand)"]
    hw["your machines: their boot medium,<br/>NICs and real disks"]
  end
  l0 --> l2 --> l3
```

*The layers of testing. The lab talks to Thyra the way you do, through the CLI and HTTP.*

```
just lab up        # Thyra on :18080, and VMs that boot and wait as pending machines
just lab status    # the VMs, and what Thyra has seen
just lab e2e       # every scenario in order; `just lab e2e enrol` runs one
just lab destroy   # stop Thyra, remove the VMs (downloaded ISOs stay in build/lab-cache)
```

The VMs run the host's architecture, so nothing is nested or emulated:

| Host | VMs | Extensions | Needs |
|---|---|---|---|
| Apple silicon Mac | arm64, QEMU with `hvf` | none, unless `LAB_SCHEMATIC` names a schematic file | `brew install qemu siderolabs/tap/talosctl just yq jq go zstd` |
| x86_64 Linux | amd64, QEMU with KVM | the same | `/dev/kvm`, QEMU, talosctl, just, yq, jq, go, zstd, passwordless sudo |

`talosctl cluster create` needs sudo on both, for the bridge and the VMs' network. With
`LAB_HOST=<ssh host>`, the lab recipes copy this checkout to that machine and run there,
so a Mac can drive the x86 lab. `.thyra/` and `build/` are not copied.

Each VM has a virtio OS disk, an mmc disk in place of a boot medium, and an NVMe disk in
place of a data drive. They boot an Image Factory ISO whose kernel arguments point
`talos.config` at Thyra on the bridge gateway (`10.5.0.1`), the way a node's boot ISO does. One
enrolment token, made fresh by `just lab up`, serves every VM. `talosctl` only makes the
network and the VMs (`--skip-injecting-config`), and every config comes from Thyra.

Thyra serves HTTPS with a certificate from a private CA that `just lab up` makes for the lab
(`build/lab/tls/`). The VMs trust it the way nodes do with `THYRA_TLS=files`: a
`talos.config.early` kernel argument carries a `TrustedRootsConfig` with the CA, which
Talos loads before it fetches `talos.config`. The CLI and the scenarios trust it through
`THYRA_CA_CERT`. `LAB_TLS=off` runs the lab over plain HTTP instead.

The scenarios run in order, each building on the one before:

| Scenario | What it checks |
|---|---|
| `token` | Thyra serves an approved config only for the right token, and only once |
| `enrol` | the VMs show up as pending. After a Machine each, `thyra render` and `thyra approve`, each fetches its config, installs onto its OS disk, comes back with its name, and leaves the boot medium and data disks alone |
| `bootstrap` | `thyra etcd bootstrap` starts etcd on lab-01, and a second run leaves it alone. `talosctl health` passes and etcd has one member per VM |
| `sync` | a change that isn't committed leaves the plan alone. The commit that sets a sysctl plans as an apply, `thyra sync` rolls it out, and every node has the value |
| `gates` | an `http` gate held at 503 blocks the rollout at the first node's `gate_before` with nothing changed, and it finishes in node order once the gate opens. `paused: true` stops a sync until it is lifted |
| `upgrade` | a second schematic at the same Talos version plans an upgrade (a reinstall) everywhere. `thyra sync` drains, reinstalls and uncordons one machine at a time, and each comes back on a new boot with the new kernel argument |
| `serve` | a `thyra serve` holding the bundle rolls out a new commit by itself while it runs; stopped, it leaves a plan with nothing to do |
| `reset` | `thyra node reset` wipes the last machine's STATE and EPHEMERAL partitions after it left etcd; it comes back in maintenance mode, and the next plan installs it again. Every plan in the lab also checks `--detailed-exitcode` |

They run on three amd64 VMs in CI, in about ten minutes. `reset` runs last, and leaves
the lab with one control plane fewer.

Settings, all from the environment: `LAB_NODES` (4), `LAB_MEMORY` (3GiB), `LAB_CPUS` (2),
`LAB_ARCH`, `LAB_SCHEMATIC` (a schematic file; vanilla Talos without), `LAB_TLS` (`private-ca` or `off`), `LAB_THYRA_PORT` (18080), and `LAB_CIDR`
(10.5.0.0/24) with `LAB_GATEWAY` (10.5.0.1).

### The walkthrough

`just lab walkthrough` is the other way round from the scenarios: instead of driving Thyra's
binary with settings of its own, it does what [Getting started](#getting-started) says, as a new
user would, with Secure Boot on. It builds the CLI, starts an empty repository with a remote, runs
`thyra init`, edits the schematic (an extension and a kernel argument), registers it, pushes a
signed installer to a registry it starts, and runs `thyra bootstrap --nodes 2 --shared-iso` on a
terminal. When the ISO is there it powers on VMs that have UEFI firmware in setup mode, a TPM, two
NICs and a second disk. It answers what bootstrap asks, the install disk among it, and pulls a
cable to tell the NICs apart. A third machine joins with `thyra node add`, while the first two
stay as they are. For each machine Thyra must have named the disk it wipes, and each must have
installed once. Then every node must report `secureBoot: true` and run the schematic's extension
and kernel argument; a second `thyra bootstrap` must change nothing; a sysctl must roll out with
`thyra sync`, and an upgrade to a second signed installer too. A machine that a network document
cuts off must come back by itself. A pod must find a volume on every machine's second disk. With
`thyra bootstrap --advanced`, VMs can join `lan` and VLAN 30, and the control planes share an
address for the Kubernetes API. A pod in place of a VM joins both networks through Multus, and has
to answer there, while the pods on all machines still reach each other, the Kubernetes API, and
what is outside the cluster. Then `thyra node replace --reboot` installs the third machine again,
which must come back with the settings it had and what was on its second disk, and
`thyra node remove` takes it out. In the end that one comes back with an old install on another
disk, and Thyra must say that it stopped. It needs Linux on amd64 with KVM, `swtpm`, `crane`,
`kubectl` and a container engine that can run privileged containers, and CI runs it next to the
lab: once on Talos Linux with three control planes, Flannel and DHCP, and with partitions and
these networks from the start, and once on HeimdallOS with one control plane and two workers,
Cilium and static addresses, where the volume (written by hand) and the networks come once the
cluster is up (`WALK_DISTRIBUTION=heimdallos`, at `HEIMDALLOS_VERSION`, where every node must also
run that version). `WALK_SECUREBOOT=false` leaves Secure Boot out, and
`just lab walkthrough destroy` removes everything.

## Security notes

What each secret lets its holder do, and what Thyra doesn't protect against:

- **The branch Thyra follows** decides what the cluster runs. Thyra doesn't check commit
  signatures: a commit an agent or a colleague pushed counts once you have pulled it into
  the checkout. Look at `thyra plan` before `thyra sync`. While `thyra serve` or
  `thyra bootstrap` runs, a new head rolls out by itself, so look before you pull; and
  with `--repo <url>` in place of the checkout, whoever can push to that branch decides.
- **The admin token** can approve any config for a machine that is waiting to enrol, and
  revoke or forget one, while `thyra serve` runs. It can't read the secrets bundle or
  reach an installed machine.
- **The secrets bundle** is the cluster, and it sits on your machine: whoever holds that
  holds the cluster. Certificates minted from the bundle (by a sync, `thyra talosconfig`)
  can't be revoked, only left to expire.
- **A boot medium holds its node's enrolment token**, with Secure Boot too: the token is
  signed, not hidden. Until the node has enrolled, whoever reads the medium can ask for
  its config, cluster keys included, while it is approved. After that Thyra serves that
  uuid nothing without a human.
- `GET /v1/config` is open to the network by design and isn't rate limited. The token is
  256 bits, so guessing isn't the worry; filling the machine table (256 entries, pending
  ones evicted first) is only a nuisance, and it lasts only while `thyra serve` runs.
- **What a machine tells Thyra while it boots** travels in clear text, since Talos can't
  encrypt it, and Thyra can't check who sends it. It can only make Thyra say that the
  machine at the sender's address stopped. If a machine can't get its config for three hours,
  Talos would also send the URL it tried, with its token. Thyra prevents that: it lets a
  machine go on with what it sends only once that has its config. Somebody who takes over
  Thyra's address for those three hours would still get the token.
- An `http` gate fetches a URL from wherever Thyra runs. Gates come from the same commits,
  so that is as trusted as the rest of `machineconfig/`.

## Caveats

- Bootstrap and reinstalls pass in the lab, but have only been through on one real machine so
  far. `thyra node add`, `replace` and `remove` have only been through in the lab.
- `bootstrap/` (Cilium, then Flux) is applied in the lab with Cilium on HeimdallOS; Flux
  coming up from it isn't tested in the lab yet, and neither is tuppr installed by Flux from
  `--tuppr`, nor a `TalosUpgrade` or `KubernetesUpgrade` next to Thyra.
- A `TalosUpgrade` or `KubernetesUpgrade` comes through Flux: a version change rolls out
  once it is pushed, without a `thyra sync`.
- Flux applies whatever is on the branch unless its `GitRepository` verifies commit
  signatures (source-controller 1.9 and later take SSH keys; `FluxInstance` needs a patch
  for it). Protect the branch until then.
- Nothing takes etcd snapshots on a schedule, or keeps them anywhere but your machine.
- Nothing applies a commit until you run `thyra sync` (or `thyra serve`): there is
  no Thyra in the cluster. `thyra plan --detailed-exitcode` on a schedule shows commits
  that aren't applied yet. It goes by what Thyra applied last, so it doesn't show what was
  changed on a machine by other means.

## Licence

Copyright 2026 Vegard Hagen. Licensed under the [Apache License, Version 2.0](LICENSE).
The static pod check in `thyra/rollout/staticpods.go` is adapted from
[topf](https://github.com/postfinance/topf), MIT, Copyright 2025 PostFinance AG: see
[NOTICE](NOTICE).
