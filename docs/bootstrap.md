# Starting a cluster

## What bootstrap does

`thyra init` starts the repository, or adds Thyra to the one you're in, and `thyra bootstrap` goes the
rest of the way. The [README](../README.md#getting-started) has what you need for that. If you run
`thyra bootstrap` right away, it asks what `thyra init` would have asked. Here we go through what they do, and
[init-and-bootstrap.md](init-and-bootstrap.md) has both as decision trees.

`thyra init` asks for the cluster's name, the distribution, how the machines get their addresses,
the CNI, Secure Boot, a registry cache, and Flux, among others, and a flag answers a question in
advance. Before anything is written, you get to see all the settings, and can go through the questions
again.
`--clone <url>` clones a repository first, and `--branch <name> --new-branch` starts a branch for the
cluster. It then writes `machineconfig/`, and keeps every secret in `.thyra/`, which git ignores.
Nothing is committed yet, so that's the moment to look through the documents.

If there's already a cluster here (`machineconfig/cluster.yaml` exists), both commands show its settings
instead, and ask if you want to keep them, which is the default, or [start over](#starting-over). To
change one, edit its file.

In a clone, git has the machines but not their keys. `thyra init` and `thyra bootstrap` then stop, or
ask before they make new ones, since we can't reach the machines with those. To go on with the
cluster on another computer, copy the whole `.thyra/` there first, or restore it from a
[backup](backup.md).

Before `thyra bootstrap` asks anything, it checks what it needs later: that podman or Docker answers, and that
git knows your name and can commit. This is what happens then:

1. It shows what it is about to commit (each file, new or changed; `d` shows the whole
   diff) and asks for the commit message. Enter takes the one in brackets, in
   [conventional commits](https://www.conventionalcommits.org) style
   (`feat(home): add the cluster's config`), and `n` stops. It commits with your git
   (signed, if you have `commit.gpgsign` on). Thyra reads the local repository, so you don't have to
   push for the machines' sake. It only asks once, after the last commit. Flux pulls from origin
   though, so with Flux it asks right before starting it instead. `--yes` pushes, and `--no-push`
   doesn't.
2. It builds a boot ISO per machine into `.thyra/iso/`, each with a token only that
   machine knows. `thyra node flash <name>` writes one to a USB stick, an SD card or
   an eMMC in an adapter (it lists the external disks to pick from), and reads it back.
   With a registry cache (`--zot here`), it starts zot here too: [A registry cache](images.md#a-registry-cache-thyra-zot).
3. It runs Thyra on your machine, holding the secrets, and waits for the machines you
   boot from them. Each one asks Thyra for its config, presenting its token, and gets one
   to wait with ([Before a machine installs](enrolment.md#before-a-machine-installs)): it keeps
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
     use, as well as partitions for your own data, see [Partitions](networks-and-disks.md#partitions).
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
     [Addresses](networks-and-disks.md#addresses-dhcp-or-static).
   - with `--advanced`, and only for the first machine, VLANs, bridges for VMs, a storage
     network, and more, see [Networks](networks-and-disks.md#networks-vlans-bridges-for-vms-and-subnets).
   - whether to add the system extensions the hardware wants and the schematic lacks (CPU
     microcode, `i915` for an Intel GPU, NIC firmware). One that every machine of a new
     cluster wants goes to `cluster.yaml`, one that only some want to their `Machine`'s
     `spec.extensions`.
   - whether to use the hardware watchdog, where a machine has one:
     [A hardware watchdog](machines.md#a-hardware-watchdog).

   If a machine has a network of its own, e.g. a static address or a bond in `common/`, it
   tries that right away. If Thyra can't reach it there within a minute, the machine goes back
   to DHCP by itself, and bootstrap asks again.

   Last it lists the disks that Talos is about to wipe, and waits for your yes. With `--yes`
   it asks none of this, and stops when a selector doesn't pick exactly one disk, or when a
   machine doesn't answer on its network.
5. It adds a `Machine` for each to `machineconfig/machines/`, sets the cluster's endpoint to
   the first control plane, and commits (asking for the message, as in 1).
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
On a Mac, we keep it from going to sleep in the meantime.

`thyra node add` brings [more machines](machines.md#adding-replacing-and-removing-machines), and
`thyra sync` brings [later changes](changes.md) to them.

## Flags


`thyra init` and `thyra bootstrap` take the same ones, except for those about bringing up
machines, which only `thyra bootstrap` has: `--nodes`, `--controlplanes`, `--shared-iso`, `--no-push`,
`--timeout`, and `--allow-unreachable-installer`.

| Flag | |
|---|---|
| `--clone <url>`, `--branch <name>`, `--new-branch` | which repository and branch; by default the checkout you are in and its branch |
| `--path machineconfig` | the folder for `cluster.yaml` and the machine config documents, e.g. `clusters/home/machineconfig` for one per cluster |
| `--name`, `--talos-version`, `--arch` | the Cluster's name (default the folder's), Talos version (default the one Thyra knows, `thyra version`) and `amd64` or `arm64` |
| `--distribution heimdallos` (default) or `talos`, `--extensions-version` | which Talos: [HeimdallOS](images.md#talos-linux-or-heimdallos), whose installer thyra builds (to `--installer`, else `<zot>/heimdallos/installer`), or Talos Linux; `--extensions-version` is the siderolabs/extensions release its extensions come from |
| `--addresses dhcp` (default) or `static` | how machines get their addresses: [Addresses](networks-and-disks.md#addresses-dhcp-or-static) |
| `--cni cilium` (default) or `flannel` | the CNI: Cilium in place of Flannel and kube-proxy (`controlplane/cni.yaml` turns those off; `bootstrap/10-cilium.yaml` installs it), or Talos's own Flannel and kube-proxy |
| `--pod-encryption` | have Cilium encrypt the traffic between pods on different machines: [Encryption between pods](networks-and-disks.md#encryption-between-pods) |
| `--thyra-url https://<address>:8443` | where machines reach Thyra: this machine's address on their network (the default guesses it) |
| `--key-type ecdsa-p384` or `ecdsa-p256` | the key of a new private CA and of the certificates it signs (Thyra's, zot's); P-384 by default, as Talos 1.15 makes its own CAs |
| `--pqc` (default on Talos 1.15+; `--pqc=false` opts out) | a post-quantum Talos API (only `--advanced` asks): its CA, and every certificate it signs (apid's, talosctl's, Thyra's), ML-DSA-65, as `talosctl gen secrets --with-pqc` makes it. Talos 1.15 and later; etcd and Kubernetes stay ECDSA, since not all their components take ML-DSA yet. Key exchange is hybrid post-quantum (X25519MLKEM768) either way |
| `--secure-boot`, `--installer <repository>` | Secure Boot with keys of your own ([secure-boot.md](secure-boot.md)); its signed installer goes to `--installer`, any OCI registry, or by default to `<zot>/talos/installer` (zot here, when `--zot` names none) |
| `--flux-operator`, `--flux-path`, `--repo-url` | start Flux: [Flux](#flux) |
| `--tuppr` | let [tuppr](https://github.com/home-operations/tuppr) upgrade Talos and Kubernetes: [Upgrades](changes.md#upgrades) |
| `--kubernetes-version` | the Kubernetes new machines get, written into `cluster.yaml` (default the one Thyra's Talos library ships) |
| `--advanced` | ask, too, what is otherwise written with defaults: the Talos, extensions and Kubernetes versions, the architecture, NTP servers, encryption between pods (with Cilium), the install disk (picked from each machine's own disks during the bootstrap, or by a selector you write), whether control planes run workloads, the CA's key type, [the partitions](networks-and-disks.md#partitions), and [the networks](networks-and-disks.md#networks-vlans-bridges-for-vms-and-subnets) |
| `--ntp <servers>` | NTP servers for every machine, comma-separated, in `common/time.yaml` (default `time.cloudflare.com`) |
| `--install-disk <selector>` | the disk machines install onto and wipe, a Talos CEL disk selector in `common/install.yaml` (default `disk.transport == "nvme"`). On a machine where it doesn't pick exactly one, bootstrap asks which disk; with `--yes` it stops |
| `--control-plane-workloads=false` | keep ordinary pods off control planes: `controlplane/scheduling.yaml`, which drops their NoSchedule taint, is left out |
| `--zot here` or `--zot <host[:port]>` | a registry cache the machines pull through: [A registry cache](images.md#a-registry-cache-thyra-zot) |
| `--nodes 3` or `--nodes a,b,c` | the machines to wait for; the ones in `machines/` already are left as they are. Without it, bootstrap asks how many, or in a cluster that has machines how many more |
| `--controlplanes 3` | how many control planes the cluster should have in all, counting machines you add later; the rest are workers, and a machine keeps its role until it is reinstalled. Without it, bootstrap asks where there is a choice, before it builds anything. The default is three once there are three machines, else one, and never two: etcd with two members stops when either does |
| `--shared-iso` | one ISO for every machine (one token); they are named in the order of their addresses |
| `--yes`, `--no-push`, `--timeout 1h` | ask nothing (and push); commit but don't push, and leave Flux for a run after you have pushed; how long each wait for machines may take |
| `--allow-unreachable-installer` | continue even if this machine can't reach the installer's registry, as long as the machines can (the installer has to be there already) |

## Your cluster's repository

```
.thyra/                  git-ignored, only you can read it
  context.yaml           this workstation's Context: the repository, branch and folder, Thyra's URL
  cluster-secrets.yaml   the Talos secrets bundle: the keys to the cluster
  admin-token            for Thyra's admin API
  ca/                    the private CA and Thyra's certificate
  secureboot/            Secure Boot signing keys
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
  classes/<class>/       optional: Talos documents for the machines that list the class
bootstrap/               what bootstrap applies once when Kubernetes answers: Cilium, Flux
clusters/<name>/         with --flux-operator: what Flux syncs, Flux's own FluxInstance too
infrastructure/tuppr/    with --tuppr and --flux-operator: tuppr and its upgrades
```

Make a [backup](backup.md) with `thyra backup` once the cluster is up, and again when you've added
keys to it. Without `cluster-secrets.yaml` you can't manage the machines any more, only wipe them.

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

### Your own settings, for every cluster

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

## What starts first: bootstrap/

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

## Flux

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

## Starting over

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
  with the new ones, until you enrol those there ([secure-boot.md](secure-boot.md)).
- the private CA and the machines' tokens: the boot media you've written so far stop working.

The machines aren't touched, so one that runs the old cluster continues to do so. To use it again,
[wipe it](machines.md#resetting-a-machine) first, while Thyra still knows it.
