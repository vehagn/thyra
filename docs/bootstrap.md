# Starting a cluster

## What bootstrap does

`thyra init` starts the repository, or adds Thyra to the one you're in, and `thyra bootstrap` goes the rest of
the way. The [README](../README.md#getting-started) has what you need for that. If you run `thyra bootstrap`
right away, it asks what `thyra init` would have asked. Here we go through what they do, and
[init-and-bootstrap.md](init-and-bootstrap.md) has both as decision trees.

`thyra init` asks for e.g. the cluster's name, how the machines get their addresses, and whether you want Secure
Boot or Flux. You can answer a question in advance with a [flag](#flags). Before anything is written, you get to
see all the settings, and can go through the questions again.

`--clone <url>` clones a repository first, and `--branch <name> --new-branch` starts a branch for the cluster.
It then writes `machineconfig/`, and keeps every secret in `.thyra/`, which git ignores. Nothing is committed
yet, so that's the moment to look through the documents.

If there's already a cluster here (`machineconfig/cluster.yaml` exists), both commands show its settings
instead, and ask if you want to keep them, which is the default, or [start over](#starting-over). To change one,
edit its file.

In a clone, git has the machines but not their keys. `thyra init` and `thyra bootstrap` then stop, or ask before
they make new ones, since we can't reach the machines with those. To go on with the cluster on another computer,
copy the whole `.thyra/` there first, or restore it from a [backup](backup.md).

### Before it starts

Before `thyra bootstrap` asks anything, it checks what it needs later, i.e. that podman or Docker answers, and
that git knows your name and can commit.

It then shows the files it's about to commit, and asks for the message. Press Enter to take the suggestion in
brackets, which is in the style of [conventional commits](https://www.conventionalcommits.org), e.g.
`feat(home): add the cluster's config`. You can also type `d` to see the whole diff, or `n` to stop. The commit
is made with your own git, so it's signed if you have `commit.gpgsign` turned on.

Thyra reads the repository on your computer, so the machines don't need you to push anything. We therefore only
ask about that once, after the last commit. Flux fetches from origin though, so if you have Flux we ask right
before starting it instead. With `--yes` we push without asking, and with `--no-push` we don't push at all.

### Boot media

Next, we build a boot ISO for each machine in `.thyra/iso/`. Each ISO contains a token that only that machine
knows.

You can write an ISO to a USB stick, an SD card, or an eMMC in an adapter by running

```sh
thyra node flash node-1
```

which lists the external disks to pick from, and reads the disk back afterwards to check it.

If you picked a [registry cache](images.md#a-registry-cache-thyra-zot) on this computer (`--zot here`), it's
also started now.

### Waiting for the machines

Thyra now runs on your computer with the cluster's keys, and waits for you to boot the machines. Each machine
asks for its configuration with its token, and first gets one to
[wait with](enrolment.md#before-a-machine-installs). It then keeps running from its boot medium with its disks
untouched, while we take a look at the hardware.

A machine with an old Talos installation on one of its disks stops before it asks for anything. If this happens
you'll see a message with its address. To fix it, restart the machine and choose *Reset system disk* in the boot
menu of the ISO, which wipes the disk with the old installation. On a machine without UEFI it's called *Reset
Talos installation*.

Note that ISOs from older versions of Thyra can't report this, so you'll only see it on the machine's own
screen. Bootstrap explains what to look for if no machine has shown up after two minutes.

### Hardware

For each machine we list the system, CPU, memory, Secure Boot state, disks with what's on them, and network
ports. We then ask about the things that depend on the hardware.

The install disk is only a question if the selector in `common/install.yaml` matches none of the disks, or more
than one. We save your pick as a selector for that disk model, so it also works for other machines of the same
type. If it doesn't fit all of them, it's saved in the `Machine` of the one that's different.

The network ports get names, e.g. `lan` and `ceph`, which you can use in the configuration instead of names like
`enp2s0`. We only ask for the first machine, and save the names in `common/links.yaml` as `LinkAliasConfig`
documents. They go by the port's position on the PCI bus, so they fit every machine of the same type.

We list all the ports first, starting with the one that the machine used to reach Thyra. You'll see the speed
and address of each. From Talos 1.15 we also list the switch port it's connected to, if the switch announces
this with the Link Layer Discovery Protocol (LLDP).

If you're not sure which port is which, you can pull out a cable or plug one in, and we ask for the name of that
port. Press Enter to go through the list instead. Try to leave the port that reached Thyra alone, since the
machine stops answering until you plug it back in.

System extensions are suggested if the hardware needs any that you don't already have, e.g. CPU microcode,
`i915` for an Intel GPU, or firmware for a network card. An extension that every machine in a new cluster needs
is added to `cluster.yaml`, while one that only some of them need is added to their own `Machine` files.

A [hardware watchdog](machines.md#a-hardware-watchdog) is suggested if a machine has one.

With `--addresses static` we also ask for the [address](networks-and-disks.md#addresses-dhcp-or-static),
gateway, and DNS servers of each machine. With `--advanced` we ask about
[partitions](networks-and-disks.md#partitions) and
[networks](networks-and-disks.md#networks-vlans-bridges-for-vms-and-subnets), though only for the first machine.

If a machine should have another network than plain DHCP, e.g. a static address or a bond, it tries that right
away. If Thyra can't reach it within a minute, the machine goes back to DHCP by itself, and we ask again.

Lastly, we list the disks that Talos is about to wipe, and wait for you to say yes.

With `--yes` we don't ask any of this. We instead stop if a selector doesn't match exactly one disk, or if a
machine doesn't answer on its new network.

### Installation

With the hardware settled, we add a `Machine` for each machine to `machineconfig/machines/`, set the cluster's
endpoint to the first control plane, and commit the changes. If you use an installer of your own, we also build
it with the extensions you picked, and push it to your registry if it isn't there already.

Each machine then gets its real configuration, installs once, and reboots from its own disk.

### Kubernetes

When the control planes are back, we start etcd on the first one. The workers come next, since a control plane
has to sign their certificates.

As soon as Kubernetes answers, we apply the manifests in [`bootstrap/`](#what-starts-first-bootstrap), i.e.
Cilium and then Flux. We then wait until every node is Ready, and etcd runs on every control plane.

If everything went well, you should now have a working cluster, with credentials for `kubectl` and `talosctl` in
`.thyra/kubeconfig` and `.thyra/talosconfig`. They last for 12 hours, and you can create new ones with
`thyra kubeconfig` and `thyra talosconfig`.

Thyra then stops, and no longer has the keys in memory.

### If it's interrupted

You can run `thyra bootstrap` again to continue. We skip the steps that are already done, and first ask if you
want to continue with the machines that are still waiting. On a Mac, we also keep the computer from going to
sleep in the meantime.

Once the cluster is up and running, you can add
[more machines](machines.md#adding-replacing-and-removing-machines) with `thyra node add`, and roll out
[changes](changes.md) with `thyra sync`.

## Flags

`thyra init` and `thyra bootstrap` take the same flags, except for the ones about bringing up machines. Those
are only for `thyra bootstrap`, and are listed in a table of their own.

| Flag | Used for |
|---|---|
| `--clone <url>` | cloning a repository first, instead of using the one you're in |
| `--branch <name>`, `--new-branch` | using another branch, or creating it |
| `--path machineconfig` | the folder for `cluster.yaml` and the Talos documents. With several clusters in a repository you can have one each, e.g. `clusters/home/machineconfig` |
| `--name` | the name of the cluster (default: the name of the folder) |
| `--distribution` | `heimdallos` (default) or `talos`, see [Talos Linux or HeimdallOS](images.md#talos-linux-or-heimdallos) |
| `--talos-version` | the version of the distribution (default: the one this Thyra knows, which `thyra version` shows for Talos Linux) |
| `--extensions-version` | the siderolabs/extensions release to get system extensions from, for HeimdallOS |
| `--kubernetes-version` | the Kubernetes version for new machines (default: the one that comes with Thyra's Talos library) |
| `--arch` | `amd64` (default) or `arm64` |
| `--addresses` | `dhcp` (default) or `static`, see [Addresses](networks-and-disks.md#addresses-dhcp-or-static) |
| `--cni` | the Container Network Interface (CNI) plugin. Either `cilium` (default), which also replaces kube-proxy, or `flannel`, which comes with Talos together with kube-proxy |
| `--pod-encryption` | [encrypting the traffic](networks-and-disks.md#encryption-between-pods) between pods on different machines, with Cilium |
| `--thyra-url https://<address>:8443` | the address where the machines can reach Thyra, i.e. this computer on their network (default: our best guess) |
| `--secure-boot` | [Secure Boot](secure-boot.md) with keys of your own |
| `--installer <repository>` | where to keep an installer that we build, in any OCI registry (default with a registry cache: `<zot>/heimdallos/installer` or `<zot>/talos/installer`) |
| `--zot here` or `--zot <host[:port]>` | a [registry cache](images.md#a-registry-cache-thyra-zot) that the machines pull images through |
| `--flux-operator`, `--flux-path`, `--repo-url` | starting [Flux](#flux), the folder it syncs, and the repository it fetches |
| `--tuppr` | letting [tuppr](https://github.com/home-operations/tuppr) upgrade Talos and Kubernetes, see [Upgrades](changes.md#upgrades) |
| `--advanced` | asking about everything that otherwise gets a default, see below |
| `--ntp <servers>` | NTP servers for the machines, separated by commas (default: `time.cloudflare.com`) |
| `--install-disk <selector>` | the disk to install on, as a Talos disk selector (default: `disk.transport == "nvme"`) |
| `--control-plane-workloads=false` | keeping ordinary pods off the control planes |
| `--key-type` | the key of the private CA, `ecdsa-p384` (default) or `ecdsa-p256` |
| `--pqc=false` | turning off post-quantum certificates for the Talos API, see below |
| `--yes` | answering every question with its default, for scripts |

With `--advanced` we also ask for the versions, the architecture, NTP servers, encryption between pods, the install disk, whether the
control planes should run workloads, the type of key for the CA, and post-quantum certificates.
`thyra bootstrap` then asks about [partitions](networks-and-disks.md#partitions) and
[networks](networks-and-disks.md#networks-vlans-bridges-for-vms-and-subnets) once it has seen the hardware.

Post-quantum certificates use ML-DSA-65, and are on by default from Talos 1.15. This only applies to the Talos
API, since not all the components of etcd and Kubernetes support it yet, so those still use ECDSA. The key
exchange is a post-quantum hybrid (X25519MLKEM768) either way.

The following flags are only for `thyra bootstrap`

| Flag | Used for |
|---|---|
| `--nodes 3` or `--nodes a,b,c` | how many machines to wait for, or their names. Machines you already have are left alone |
| `--controlplanes 3` | how many control planes the cluster should have in total, including machines you add later. The rest are workers |
| `--shared-iso` | one ISO with one token for all the machines, which then get their names in the order of their addresses |
| `--restore-etcd <snapshot>` | starting etcd from a snapshot, see [Backups](backup.md#restoring-the-cluster) |
| `--no-push` | not pushing the commits. Flux is then left for a later run, once you've pushed them yourself |
| `--timeout 1h` | how long to wait for the machines at each step |
| `--allow-unreachable-installer` | continuing even if this computer can't reach the registry with the installer. The machines still have to |

If you leave out `--controlplanes` we ask when there's a choice. The default is three if you have at least three
machines, and otherwise one. We never suggest two, since etcd with two members stops working if either of them
is down.

## Your cluster's repository

With everything turned on, the repository looks like this

```
.thyra/                    ignored by git, and only you can read it
  context.yaml             settings for this computer: the repository, branch, folder, and Thyra's URL
  cluster-secrets.yaml     the Talos secrets bundle, i.e. the keys to the cluster
  admin-token              for Thyra's admin API
  ca/                      the private CA and Thyra's certificate
  secureboot/              the Secure Boot signing keys
  image-signing/           the key that signs the installers we build, and cosign.pub to check them with
  registry-auth.yaml       logins that the machines pull images with
  repo-token               the token that Flux reads a private repository with
  zot/                     the registry cache: configuration, logins, certificate, and images
  nodes/<name>.token       the enrolment token of each machine
  iso/                     the boot media, which contain those tokens
  waiting/<name>/          a machine that's waiting to install: its hardware, and temporary keys to it
  talosconfig, kubeconfig  your own access, which lasts for 12 hours
  state/                   what Thyra remembers between runs, and its log (no secrets)
  render/, snapshots/      rendered configurations and etcd snapshots, secrets included
  build/                   temporary files from building images
machineconfig/
  cluster.yaml             the Cluster: endpoint, versions, schematic, installer, and Secure Boot
  machines/<name>.yaml     a Machine: role, UUID, address, and Talos documents for only this one
  rollout.yaml             optional: health gates, and how to drain
  common/                  Talos documents for every machine
  controlplane/            Talos documents for the control planes
  worker/                  Talos documents for the workers
  classes/<class>/         optional: Talos documents for one type of machine
bootstrap/                 what we apply once when Kubernetes answers, i.e. Cilium and Flux
clusters/<name>/           with Flux: what it syncs, including Flux itself
infrastructure/tuppr/      with tuppr and Flux: tuppr and its upgrades
```

Make sure to create a [backup](backup.md) with `thyra backup` once the cluster is up, and again if you've added
more keys. Without `cluster-secrets.yaml` you can no longer manage the machines, only wipe them.

Every command finds its settings in `.thyra/`, much like `git` finds `.git`. This means that you can run e.g.
`thyra plan` without any flags. The settings are in a *Context*, which looks like this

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

Thyra reads the checkout itself, and doesn't need access to the remote. A change therefore counts once it's
committed, even if it isn't pushed. It's still a good idea to push what you've applied, so that Flux and your
other checkouts see the same.

### Your own settings

If you have several clusters, you can keep registry logins for all of them in
`~/.config/thyra/registry-auth.yaml` by running `thyra talos registry-login --user <host>`. If `XDG_CONFIG_HOME`
is set, the file is in `$XDG_CONFIG_HOME/thyra/` instead.

If a repository has its own login for the same registry, that one is used. The keys of a cluster are never saved
here, and stay in the `.thyra/` folder of its repository.

Flags take precedence over `THYRA_*` environment variables, which in turn take precedence over the settings in
`.thyra/`.

## What starts first: bootstrap/

A Talos configuration only contains what a machine needs to boot and join the cluster. What the cluster needs
before anything else can run is plain Kubernetes manifests in `bootstrap/`.

`thyra bootstrap` applies these files once, in alphabetical order, as soon as Kubernetes answers. It waits for
the *Jobs* in one file to finish before moving on to the next.

| File | Contains |
|---|---|
| `10-cilium.yaml` | a *Job* that runs `cilium install` on a control plane, with the values that Talos needs |
| `20-flux.yaml` | a *Job* that runs `flux-operator install` with your `FluxInstance` |

Cilium comes first since the nodes aren't Ready without a CNI, and nothing else can be scheduled. Talos's own
Flannel and kube-proxy are turned off in `machineconfig/controlplane/cni.yaml`.

The cluster keeps a list of the applied files in the *ConfigMap* `kube-system/thyra-bootstrap`. If you run
`thyra bootstrap` again it only applies new files. If you've changed one, we tell you but don't apply it again.
You can do that yourself by running

```sh
kubectl apply -f bootstrap/<file>
```

From here on it's up to you, or Flux, to look after what was installed. If you e.g. create a `HelmRelease` named
`cilium` in `kube-system` with the same values, Flux takes over Cilium.

## Flux

[Flux](https://fluxcd.io) keeps what runs in Kubernetes in line with git, just like Thyra does for the machines.
Thyra doesn't need it, but can start it for you with the [Flux Operator](https://fluxoperator.dev).

If you say yes to Flux, or use `--flux-operator`, `thyra init` writes a `FluxInstance` to
`clusters/<name>/flux-system/flux-instance.yaml`. This tells Flux to sync `clusters/<name>/` from your
repository, which includes the `FluxInstance` itself. You can pick another folder with `--flux-path`, and
another repository with `--repo-url`.

The operator keeps itself up to date. It also upgrades Flux to new releases within the `version` in the
`FluxInstance`, which is `2.x`. If you'd rather decide yourself, you can change this to e.g. a single minor
version.

Flux fetches the repository over HTTPS, so if your remote uses SSH, e.g. `git@github.com:owner/repo.git`, we
write it as `https://github.com/owner/repo.git`.

For a private repository Flux also needs a token. Make one that can only read the repository, and set it as
`THYRA_REPO_TOKEN` when you run `thyra init`. It's saved in `.thyra/repo-token`, and `thyra bootstrap` creates a
*Secret* with it before starting Flux. If your git host needs a certain username, you can set that with
`THYRA_REPO_USER`.

If you use Argo CD instead, you can put its manifests in `bootstrap/`, or install it with `kubectl` once the
cluster is up.

### Verifying commits

By default, Flux applies whatever is on the branch, so make sure to protect it. Flux can also check that the
latest commit is signed by a key you trust, though the `FluxInstance` doesn't have a setting for this. Instead
we can patch the `GitRepository` it creates

```yaml
spec:
  kustomize:
    patches:
      - target:
          kind: GitRepository
        patch: |
          - op: add
            path: /spec/verify
            value:
              mode: HEAD
              secretRef:
                name: git-signing-keys
```

where `git-signing-keys` is a *Secret* in `flux-system` with your public keys. You have to create this yourself.
Take a look at the [Flux documentation](https://fluxcd.io/flux/components/source/gitrepositories/#verification)
for what it should contain. We haven't tried this together with Thyra.

## Starting over

`thyra init` and `thyra bootstrap` offer to start over if there's already a cluster here, and
`thyra reset --scaffold` does the same on its own. What they made is moved to `.thyra.reset-<time>/`, and you're
asked every question again.

That's `.thyra/`, `machineconfig/`, `bootstrap/`, and what init wrote for Flux, though your own files stay where
they are. Nothing is deleted. The folder keeps each file's place, so you can undo it by moving them back. Git
ignores it, since it holds secrets, and you can delete it once you don't need it any more. `thyra reset` alone
leaves the documents in git as they are.

The keys in `.thyra/` are kept, as well as the boot media and images made with them, unless you say no when we
ask (`--keep-keys=false`). New keys cut you off from what has the old ones:

- the Talos secrets: you can't reach a cluster that runs with the old ones any more, be it with Thyra,
  `talosctl`, or `kubectl`. You can only wipe its machines from their boot media.
- the Secure Boot keys: a machine with the old ones in its firmware doesn't boot anything signed with the new
  ones, until you enrol those there ([secure-boot.md](secure-boot.md)).
- the private CA and the machines' tokens: the boot media you've written so far stop working.

The machines aren't touched, so one that runs the old cluster continues to do so. To use it again,
[wipe it](machines.md#resetting-a-machine) first, while Thyra still knows it.
