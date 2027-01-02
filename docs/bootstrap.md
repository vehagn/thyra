# Starting a cluster

In this article we'll set up a Kubernetes cluster from scratch with Thyra, starting with an empty folder and a
few blank machines.

We first create a repository with the configuration using `thyra init`. Next, we boot the machines and install
Talos on them with `thyra bootstrap`. Lastly, we take a look at what ended up in the repository, and how to
continue with Flux.

This article assumes that you have the tools listed in the [README](../README.md#prerequisites). If you're only
curious about which questions you'll get and what they lead to, take a look at the
[decision trees](init-and-bootstrap.md) instead.

## Creating the repository

We start in an empty folder, or in a git repository you already have, by running

```sh
thyra init
```

This asks for the name of the cluster, which folder to put the files in, how the machines should get their
addresses, and if you want extras like Secure Boot, a registry cache, or Flux.

Before anything is written, you'll see a list of all the settings. If you spot a mistake you can answer no to go
through the questions again.

If the repository is on another computer, we can clone it at the same time with `--clone <url>`. To try out
Thyra on a branch of its own, add `--branch <name> --new-branch`.

Most of the questions also have a [flag](#flags), so you can answer them in advance. E.g.

```sh
thyra init --name home --secure-boot --flux-operator
```

only asks about the rest. With `--yes` you get the defaults for everything else.

### Checking the configuration

You should now have a file called `cluster.yaml`, which has the versions, the address of the cluster, and the list
of system extensions. Next to it is a folder called `machineconfig/` with the configuration for the machines.

Take a look at the files before moving on. If a machine needs special firmware for its network card, now is a
good time to add the [extension](images.md#system-extensions), since the machine won't be able to reach Thyra
without it. If only some of the machines need it, you can put it in a [class](machines.md#different-machines).

## Bringing up the machines

With the configuration in place, we can start the bootstrap by running

```sh
thyra bootstrap
```

You can also skip `thyra init` and go straight to this step, in which case you get the same questions here.

Thyra first asks how many machines you have, and how many of them should be control plane nodes. These run
etcd, which needs a majority of its members to work. You should therefore have either one or three of them. With
two, the cluster stops if you lose either one, which is worse than having only one.

If you've made any [classes](machines.md#different-machines), you can pick one or more for each machine.
If you only have one and it has extensions, pressing Enter picks it.

Next, it shows which files it's about to commit and suggests a message. You can press Enter to use it, or type
your own.

### Boot media

Each machine needs a boot medium of its own, since it contains a token that tells Thyra which machine is asking.
Thyra builds an ISO for each of them and puts them in `.thyra/iso/`.

To write an ISO to a USB stick or an SD card, open another terminal and run

```sh
thyra node flash node-1
```

which lists the external disks and lets you pick one.

If you don't care which machine gets which name, you can use the same ISO for all of them by starting the
bootstrap with `--shared-iso`.

With the boot media in hand, plug them in and turn on the machines.

### Picking the hardware

A machine should show up in the terminal a minute or two after you've turned it on. It's now running Talos from
the boot medium, and its disks haven't been touched.

Thyra lists the CPU, memory, disks, and network ports of the machine, before asking what to do with them.

You then pick the disk to install Talos on, even if there's only one that fits. Thyra remembers the model of the
disk, so you don't have to answer again for other machines with the same hardware.

You can also name the network ports. Talos calls them things like `enp2s0`, though `lan` and `storage` are
easier to remember. If you're not sure which port is which, pull out one of the cables and see which port Thyra
asks about. Machines with the same hardware get the same names.

If you chose static addresses, you'll be asked for those as well. The machine tries out its new address right
away, and goes back to the old one if Thyra can't reach it within a minute. A typo shouldn't cost you more than
that.

Lastly, Thyra might suggest a few system extensions based on what it found, e.g. microcode for the CPU, as well
as using the [hardware watchdog](machines.md#hardware-watchdog) if there is one.

### Installing Talos

Once you've been through all the machines, you'll see a list of the disks that are about to be wiped. This is
the point of no return, so make sure that you've picked the right ones.

If you say yes, Thyra adds a file for each machine to `machineconfig/machines/` and commits them. The machines
then get their configuration, install Talos, and restart from their own disks.

When they're back, Thyra starts etcd on the first control plane node and waits for the others to join. Next, it
installs Cilium and Flux, and waits until all the nodes are ready.

If something goes wrong along the way, or if you have to leave, you can run `thyra bootstrap` again to continue
where you left off.

### Testing

If everything went well, there should now be a `kubeconfig` in `.thyra/`. We can use this to take a look at the
cluster by running

```sh
export KUBECONFIG=$PWD/.thyra/kubeconfig
kubectl get nodes
```

which should list all your machines as `Ready`.

You'll also find a `talosconfig` for `talosctl`. Both of them stop working after 12 hours, and you can get new
ones with `thyra kubeconfig` and `thyra talosconfig`.

Now that the cluster is up and running, make sure to create a [backup](backup.md) of it by running
`thyra backup`.

## Troubleshooting

If a machine doesn't show up after a few minutes, take a look at its screen.

If there's an old installation of Talos on one of its disks, Thyra asks if you want to wipe it. Talos refuses to
start from the boot medium until that's done. With `--yes`, or an ISO from an older version of Thyra, you have to do it
yourself. Restart the machine and pick *Reset system disk* in the boot menu. Machines without UEFI call this
*Reset Talos installation*.

If the machine is waiting for its configuration, it might not be able to reach your computer. Check that nothing
is blocking port 8443, and that the address in `.thyra/context.yaml` is the one your computer has on that
network.

## The repository

With all the options turned on, the repository should look something like this

```
.thyra/                    ignored by git, and only you can read it
  context.yaml             settings for this computer: the repository, branch, folder, and Thyra's URL
  cluster-secrets.yaml     the Talos secrets bundle, i.e. the keys to the cluster
  ca/                      the private CA and Thyra's certificate
  secureboot/              the Secure Boot signing keys
  image-signing/           the key that signs the installers Thyra builds, and cosign.pub to check them with
  registry-auth.yaml       logins that the machines pull images with
  registry-push.yaml       logins that the cluster pushes installers with, if it builds them
  repo-token               the token that Flux reads a private repository with
  flux-ssh/                or the SSH key that it does this with, and the host keys it trusts
  zot/                     the registry cache: configuration, logins, certificate, and images
  nodes/<name>.token       the enrolment token of each machine
  iso/                     the boot media, which contain those tokens
  waiting/<name>/          a machine that's waiting to install: its hardware, and temporary keys to it
  talosconfig, kubeconfig  your own access, which lasts for 12 hours
  state/                   what Thyra remembers between runs, and its log (no secrets)
  render/, snapshots/      rendered configurations and etcd snapshots, secrets included
  build/                   temporary files from building images
cluster.yaml               the Cluster: endpoint, versions, schematic, installer, and Secure Boot
machineconfig/
  machines/<name>.yaml     a Machine: role, UUID, address, and Talos documents for only this one
  rollout.yaml             optional: health gates, and how to drain
  common/                  Talos documents for every machine
  controlplane/            Talos documents for the control plane nodes
  worker/                  Talos documents for the workers
  classes/<class>/         optional: Talos documents for one type of machine, and its extensions in class.yaml
bootstrap/                 what Thyra applies once when Kubernetes answers, i.e. Cilium and Flux
clusters/<name>/           with Flux: what it syncs, including Flux itself, as listed in kustomization.yaml
infrastructure/             with Flux: what it installs, in a folder for each category
  network/cilium/          Cilium
  gitops/flux-operator/    the Flux Operator
  system/tuppr/            with tuppr: tuppr and its upgrades
  system/installer-builder/   optional: the Job that builds the installers in the cluster
```

The files in `machineconfig/` are regular Talos documents, except for `rollout.yaml`, `class.yaml`, and the ones in
`machines/`. These are Thyra's own, as is `cluster.yaml`.

If you'd rather have the files for each tool in a folder of their own, you can answer `thyra` when `thyra init`
asks where they should go, and `flux/clusters/home` when it asks which folder Flux should sync. This gives you

```text
thyra/cluster.yaml
thyra/machineconfig/
thyra/bootstrap/
flux/clusters/home/
flux/infrastructure/
```

To do the same with flags, run

```sh
thyra init --path thyra/machineconfig --flux-operator --flux-path flux/clusters/home
```

where `cluster.yaml` and `bootstrap/` always end up next to `machineconfig/`, and `infrastructure/` next to
`clusters/`.

Thyra goes by the last commit on your computer, and doesn't need access to your git host. You can therefore wait
with pushing the changes, though Flux won't see them until you do.

The settings for your own computer are in `.thyra/context.yaml`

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
    url: https://192.0.2.5:8443      # where the machines reach Thyra
```

where the last line is the address that the machines use to reach your computer during the bootstrap.

### On another computer

If you clone the repository on another computer, you'll get everything except `.thyra/`. To manage the cluster
from there you also need the keys, which you can get by restoring a [backup](backup.md#restoring-the-keys) or by
copying the folder.

If the keys are missing, `thyra init` offers to create new ones. This is only useful if you want a new cluster,
since the machines you already have won't accept them.

## Bootstrap manifests

Kubernetes needs a Container Network Interface (CNI) plugin before it can run regular workloads. This is a bit
of a chicken-and-egg problem if you want Flux to install it, since Flux is a regular workload itself.

To get around this, Thyra applies the manifests in `bootstrap/` as soon as Kubernetes answers. By default you'll
find

- `10-cilium.yaml` — a *Job* that installs [Cilium](https://cilium.io), which also replaces kube-proxy.
- `20-flux.yaml` — a *Job* that installs the [Flux Operator](https://fluxoperator.dev), if you asked for it.

They're applied in alphabetical order, and Thyra waits for the *Jobs* in one file to finish before moving on to
the next. You can add your own files here, e.g. to install Argo CD instead of Flux.

Each file is only applied once, and the names of the ones that are done are kept in a *ConfigMap* called
`thyra-bootstrap` in the `kube-system` namespace. If you change a file afterwards you have to apply it yourself
with `kubectl apply`.

From here on, Cilium is yours to look after. If you use Flux, it takes over both Cilium and the Flux Operator from
what's in `infrastructure/`, so you can upgrade them and change their settings with a commit. Without Flux, you can
do the same with `cilium upgrade`.

## Flux

[Flux](https://fluxcd.io) does for Kubernetes what Thyra does for the machines, i.e. it makes sure that what's
running is the same as what's in git.

If you say yes to Flux, Thyra creates a *FluxInstance* in `clusters/<name>/flux-system/flux-instance.yaml`. This
tells the Flux Operator to install Flux, and to sync `clusters/<name>/`. Since the *FluxInstance* is in that
folder too, you can change Flux itself with a commit.

Flux applies what's listed in `clusters/<name>/kustomization.yaml`, so remember to add your own files to it. What
Thyra adds is in `infrastructure/`, grouped by category

```text
clusters/home/
  kustomization.yaml             lists flux-instance.yaml and each flux-ks.yaml
  flux-system/flux-instance.yaml
infrastructure/network/cilium/
  flux-ks.yaml                   tells Flux to apply this folder
  kustomization.yaml             lists what to apply
  helm-release.yaml              the version of Cilium, and its settings
infrastructure/gitops/flux-operator/
  flux-ks.yaml
  kustomization.yaml
  helm-release.yaml
infrastructure/system/tuppr/controller/
  flux-ks.yaml
  kustomization.yaml
  namespace.yaml
  helm-release.yaml
infrastructure/system/tuppr/config/
  flux-ks.yaml
  kustomization.yaml
  kubernetes-upgrade.yaml        the version that tuppr upgrades to
```

where each `flux-ks.yaml` also says what has to be in place first, e.g. that `config/` needs `controller/`. This
makes it easy to share the same folders between clusters.

Cilium and the Flux Operator are already running when Flux starts, since it can't do without them. Flux therefore
takes over what `bootstrap/` installed, instead of installing them once more. If you take one of them off the list
in `kustomization.yaml`, Flux stops looking after it, but leaves it running.

Cilium's operator only runs in one copy to begin with, since two of them need a machine each. Once you have more
than one, you can change `replicas` in its `helm-release.yaml` to 2.

If `clusters/<name>/` already has manifests but no `kustomization.yaml`, Flux applies all of them. Thyra leaves it
like that, and instead puts its own list in `clusters/<name>/thyra/`.

The *FluxInstance* asks for version `2.x`, which means that new releases of Flux are installed automatically. If
you'd rather decide when to upgrade, you can change this to a specific version.

Flux needs to be able to pull the repository from your git host. Thyra therefore asks if you want to push before
it starts Flux.

### SSH key

Flux pulls over HTTPS by default, which works without a login if the repository is public. If your own remote is
over SSH, e.g. `git@github.com:owner/repo.git`, `thyra init` asks if you'd like to create an SSH key for Flux
instead. You can also add `--flux-ssh-key`.

Thyra saves the key in `.thyra/flux-ssh/` and shows you the public part of it. Add this to the repository as a
deploy key, which on GitHub is found under *Settings* and *Deploy keys*. Flux only needs to read, so leave *Allow
write access* unchecked.

Flux also has to know that it's talking to the right git host. Thyra copies the host keys from your own
`~/.ssh/known_hosts`. If the git host isn't in there, you're told how to add it.

During the bootstrap, Thyra creates a *Secret* with the key, and checks that the key can read the repository
before it starts Flux. If it can't, you get another chance to add it.

To change a cluster that's already running, you have to edit `url` and `pullSecret` in the *FluxInstance* and
create the *Secret* yourself, since Thyra only applies the files in `bootstrap/` once.

### Private repositories

If the repository is private, Flux needs either an SSH key or a token to read it. We can supply a token by
running

```sh
THYRA_REPO_TOKEN=<token> thyra init
```

which saves it in `.thyra/`. Thyra then creates a *Secret* with the token during the bootstrap. Make sure to use
a token that can only read this one repository.

Some git hosts also require a certain username, which you can set with `THYRA_REPO_USER`.

The token only works over HTTPS, so if your remote is `git@github.com:owner/repo.git`, Thyra changes it to
`https://github.com/owner/repo.git`.

### Verifying commits

By default, Flux applies everything on the branch, no matter who pushed it. If you sign your commits, we can
make Flux check the signature first by patching the *GitRepository* in `flux-instance.yaml`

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

Here `git-signing-keys` is a *Secret* in the `flux-system` namespace with the public keys you trust, which you
have to create yourself. The
[Flux documentation](https://fluxcd.io/flux/components/source/gitrepositories/#verification) explains what it
should look like.

Note that Flux only checks the latest commit, and that we haven't tested this together with Thyra yet.

## Starting over

If you're not happy with the result, you can start from the beginning by running

```sh
thyra reset --scaffold
```

You'll get the same offer if you run `thyra init` or `thyra bootstrap` in a repository that already has a
cluster.

Nothing is deleted. The files that Thyra created are moved to a folder called `.thyra.reset-<time>/`, and you
can move them back if you change your mind. Remember to delete the folder at some point, since it contains the
old keys.

The registry cache is stopped if it runs on your computer. If it was started from another folder, you're asked
first, since another cluster may be using it.

You're also asked which keys you want to keep, and we recommend keeping all of them. With new keys you can't
reach the machines from the old cluster any more, and the boot media you've already made stop working. If you use
Secure Boot, you also have to enrol the new keys on every machine.

If you want a fresh start without having to enrol new keys, you can keep only the Secure Boot keys by running

```sh
thyra reset --scaffold --keep-keys secure-boot
```

Everything else in `.thyra/` is then replaced. You still need to write new boot media, though the machines start
from them right away, since they're signed with the keys that the machines already trust. Remember to answer yes
to Secure Boot when you set up the new cluster.

Note that this only affects the files on your computer. If the old cluster is still running, make sure to
[wipe the machines](machines.md#resetting-a-machine) first, while Thyra still knows about them.

## Flags

Both `thyra init` and `thyra bootstrap` accept the following flags

| Flag | Default | Description |
|---|---|---|
| `--advanced` | asks | ask more questions, see below |
| `--yes` | | use the defaults instead of asking |
| `--clone <url>` | | clone a repository first |
| `--branch <name>`, `--new-branch` | the current branch | use another branch, or create it |
| `--path` | `machineconfig` | the folder for the configuration, e.g. `thyra/home/machineconfig` if you have several clusters. `bootstrap/` goes next to it |
| `--name` | the name of the folder | the name of the cluster |
| `--distribution` | `heimdallos` | [HeimdallOS](images.md#talos-linux-or-heimdallos), or `talos` for Talos Linux |
| `--os-version`, `--kubernetes-version` | the ones Thyra is made for | the versions to install |
| `--extensions-version` | the one that fits | the release to take [system extensions](images.md#system-extensions) from |
| `--arch` | `amd64` | the architecture of the machines, or `arm64`. You can [add others](machines.md#another-architecture) later |
| `--addresses` | `dhcp` | how the machines get their [addresses](networks-and-disks.md#addresses), or `static` |
| `--thyra-url` | this computer, port 8443 | where the machines can reach Thyra |
| `--cni` | `cilium` | the CNI plugin, or `flannel` |
| `--pod-encryption` | | [encrypt the traffic](networks-and-disks.md#encryption-between-pods) between pods with Cilium |
| `--ntp` | `time.cloudflare.com` | time servers, separated by commas |
| `--secure-boot` | | use [Secure Boot](secure-boot.md) with your own keys |
| `--encrypt-disks=false` | on with Secure Boot | don't [encrypt the disks](secure-boot.md#encrypting-the-disks) |
| `--zot here` or `--zot <host>` | | use a [registry cache](images.md#registry-cache) |
| `--installer <repository>` | the registry cache | where to keep [your own installer](images.md#your-own-installer) |
| `--install-disk <selector>` | asks, or `disk.transport == "nvme"` with `--yes` | the disk to install on, as a Talos disk selector |
| `--control-plane-workloads=false` | | keep regular pods off the control plane nodes |
| `--flux-operator` | | install [Flux](#flux) |
| `--flux-path`, `--repo-url` | `clusters/<name>`, your remote | the folder and repository that Flux syncs. `infrastructure/` goes next to `clusters/` |
| `--flux-ssh-key` | asks if your remote is over SSH | create an [SSH key](#ssh-key) for Flux |
| `--build-in-cluster` | | let the cluster [build its own installers](images.md#building-in-the-cluster), which needs Flux |
| `--tuppr` | on with Flux | let [tuppr](changes.md#kubernetes) upgrade Kubernetes |
| `--key-type` | `ecdsa-p384` | the type of key for the [private CA](security.md#certificates), or `ecdsa-p256` |
| `--pqc=false` | | turn off [post-quantum certificates](security.md#post-quantum-certificates) |

These are only for `thyra bootstrap`

| Flag | Default | Description |
|---|---|---|
| `--nodes 3` or `--nodes a,b,c` | asks | how many machines to wait for, or their names |
| `--controlplane-nodes` | asks | how many control plane nodes the cluster should have in total |
| `--class <class>` | asks if you have any | the [type](machines.md#different-machines) of the new machines (several with commas) |
| `--shared-iso` | | use the same ISO for all the machines, which are then named in the order of their addresses |
| `--restore-etcd <snapshot>` | | start from a [backup](backup.md#restoring-the-cluster) |
| `--no-push` | | don't push anything, and leave Flux for the next time you run the bootstrap |
| `--timeout` | `1h` | how long to wait for the machines at each step |
| `--allow-unreachable-installer` | | continue even if your computer can't reach the registry with the installer |

With the advanced settings you also get to choose the versions, the time servers, and the other settings that otherwise
have a default. Once the machines are running you're asked about [partitions](networks-and-disks.md#partitions)
and [networks](networks-and-disks.md#networks) as well.

If you use `--yes`, Thyra never guesses which disk to wipe. If the disk selector matches more than one disk, or
none at all, the bootstrap stops instead.
