# Changing a cluster

Changing a cluster with Thyra means changing files in git, and then asking Thyra to apply the last commit to the
machines. In this article we'll first go through a simple change, before we take a look at how Thyra keeps the
cluster healthy along the way. Lastly, we'll look into upgrades, and what to do when a machine has to be
reinstalled.

## A simple change

As an example, we can make the machines less eager to swap. Talos has a document for kernel settings, so we
create `machineconfig/common/sysctl.yaml` with

```yaml
apiVersion: v1alpha1
kind: SysctlConfig
params:
  vm.swappiness: "10"
```

Since the file is in `common/` it applies to every machine. We could also have put it in `controlplane/` or
`worker/`, or under `patches` in the file for a single machine.

Next, we commit the change and run `thyra sync`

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

Thyra first asks every machine what it's running, and compares the answers with the last commit. The `SYNC`
column shows what it's going to do with each machine

- `in sync` — nothing, since the machine already has everything.
- `new config` — apply the new configuration. The machine doesn't have to restart.
- `upgrade` — install a [newer version](#upgrades) of Talos, which includes a restart.
- `reinstall` — install Talos again with other [extensions](#reinstalling), which also includes a restart.

You can answer `d` to see exactly which lines are going to change, or yes to go ahead. The machines are then
updated one at a time.

If you only want to see what would happen, you can run `thyra plan` instead. To only update some of the
machines, add their names, e.g. `thyra sync node-2`.

A sync that was interrupted can be continued by running it again. In the meantime, `thyra status` shows how the
cluster is doing and how far the sync got.

## Health checks

Changing all the machines at once is a great way to take down a cluster. Thyra therefore checks that the cluster
is healthy before touching a machine, and again before moving on to the next one.

These checks are called gates. By default there are three of them

- `etcd` — all the members of etcd are up and running, and have a vote. There aren't any others than the control
  plane nodes in git either, since a member that's long gone still counts towards the majority.
- `nodes` — all the nodes are `Ready` in Kubernetes.
- `tuppr` — there isn't an [upgrade of Kubernetes](#kubernetes) going on.

If a gate fails, Thyra waits for up to 30 minutes for the cluster to recover before giving up.

### Adding your own

A cluster can look healthy to Kubernetes while e.g. the storage is still catching up after a restart. If you run
Ceph, you probably want to wait for it before restarting the next machine.

We can add a gate for this by creating a *RolloutPolicy* in `machineconfig/rollout.yaml`

```yaml
apiVersion: thyroros.dev/v1alpha1
kind: RolloutPolicy
metadata:
  name: rollout
spec:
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

The `condition` type can check any field of any object in Kubernetes. There's also an `http` type, which checks
that a `url` answers.

Note that the list replaces the default one, which is why we've also included `etcd` and `nodes`. The `tuppr`
gate is always there.

The *RolloutPolicy* has a few other settings you might want to change

| Setting | Default | Description |
|---|---|---|
| `paused` | `false` | stop all changes until you set it back |
| `drain` | `true` | move the pods to other machines before an upgrade or a reinstall |
| `drainTimeout` | `15m` | how long to wait for the pods to move |
| `gateTimeout` | `30m` | how long to wait for a gate |
| `readyFor` | `30s` | how long a machine has to be ready before moving on |
| `rebootMode` | `default` | use `powercycle` if your hardware doesn't like to restart without going through the firmware |

Pods without e.g. a *Deployment* behind them aren't recreated on another machine once they've been moved. If there
are any, `thyra sync` lists them before it asks if you want to go ahead.

### Skipping a check

Sometimes the cluster is unhealthy because of the very thing you're trying to fix. You can then leave out a gate
this one time by running e.g.

```sh
thyra sync --skip-gate nodes
```

### Mistakes

A change can break a machine in more subtle ways than turning it off. After each change, Thyra therefore waits
until the machine has been ready for 30 seconds in a row, and until all its static pods are running with the new
settings. If that doesn't happen, the sync stops before the mistake reaches the next machine.

The idea for this is borrowed from [topf](https://github.com/postfinance/topf).

Changes to the network are a bit special, since a mistake can cut off the machine completely. The machine
therefore only tries the new network at first. If Thyra can't reach it within a minute, the machine goes back to
the old one by itself, and the sync stops.

## Upgrades

To upgrade Talos, we change its version in `cluster.yaml`

```yaml
spec:
  os:
    version: v1.15.1
```

With HeimdallOS, change `extensionsVersion` in the same commit, to the release that's built for the same kernel.
Otherwise, extensions with kernel modules, e.g. `i915`, stop working after the upgrade. The two versions that
`thyra init` picks for a new cluster always go together.

If you use HeimdallOS or Secure Boot you have [your own installer](images.md#your-own-installer), and we have to
build it again for the new version by running

```sh
thyra os installer
```

You can also have the [cluster build it](images.md#building-in-the-cluster). In that case all you have to do is
to commit and push the change, and the machines are upgraded for you.

Next, we commit the change and run `thyra sync`

```
$ thyra sync
   … Asking the machines what they're running

== Sync home with da243f359e7c feat(home): upgrade Talos
     MACHINE  ROLE           SYNC
     node-1   control plane  upgrade  Talos v1.15.0 → v1.15.1
     node-2   worker         upgrade  Talos v1.15.0 → v1.15.1
     node-3   worker         upgrade  Talos v1.15.0 → v1.15.1
   · To upgrade or reinstall a machine, we first move its pods to other machines, and then restart it. Its data
     is kept
Apply these changes? (d: show the diff) [Y/n/d]
```

If you say yes, the machines are upgraded one at a time, in the same way as when they're
[reinstalled](#reinstalling).

You shouldn't skip any minor versions, since Talos is only
[tested with upgrades](https://docs.siderolabs.com/talos/v1.14/configure-your-talos-cluster/lifecycle-management/upgrading-talos)
from one to the next. Each version of Talos also only works with some versions of Kubernetes. If Talos doesn't
support the step you're about to take, Thyra tells you before it changes anything.

### Going back

A sync never installs an older version of Talos than the one a machine is running. If the new one turns out to
be a mistake, you can instead go back to the previous installation, which Talos keeps on the disk. We haven't
tested this together with Thyra, but it should be a matter of running

```sh
export TALOSCONFIG=$PWD/.thyra/talosconfig
talosctl --nodes <address> rollback
```

Remember to change the version in `cluster.yaml` back as well, otherwise the next sync upgrades the machine
again.

### Kubernetes

Kubernetes has its own version, which is `kubernetesVersion` in `cluster.yaml`. Thyra only uses it to start a new
cluster, so changing it doesn't upgrade anything by itself. A machine you add later on gets the version that the
control plane nodes are running.

Upgrading the machines you already have is instead a job for [tuppr](https://github.com/home-operations/tuppr),
which is a small controller that runs in the cluster.

You can add it by saying yes when `thyra init` asks, or with `--tuppr`. If you use Flux, you'll find the
manifests in `infrastructure/system/tuppr/`. Without Flux, Thyra only gives tuppr access to the Talos API, and
installing it is left as an exercise to the reader.

The version is in a *KubernetesUpgrade* in `infrastructure/system/tuppr/config/kubernetes-upgrade.yaml`. To upgrade,
we change it there, as well as in `cluster.yaml`, and push the change. Flux should then pick it up, and tuppr
takes it from there. Make sure to keep the two the same, otherwise your next machine starts out with an old
version.

With HeimdallOS, you'll also find a version of `talosctl` in the same file. This is the tool that tuppr does the
upgrade with, and HeimdallOS doesn't publish its own. If you've upgraded to a new minor version of HeimdallOS,
change this to the same minor version of Talos.

Both files have comments for [Renovate](https://docs.renovatebot.com), so that it can update the versions at the
same time. It doesn't read them by default though, so you have to add a
[custom manager](https://docs.renovatebot.com/modules/manager/regex) first.

Thyra and tuppr stay out of each other's way. A sync waits for an ongoing upgrade to finish, and never changes
which version of Kubernetes a machine is running. tuppr can upgrade Talos too, but the two of them might then
disagree on the version. A sync therefore doesn't upgrade Talos if there's a *TalosUpgrade* in the cluster. You
have one if tuppr upgrades to installers that the [cluster builds](images.md#building-in-the-cluster).

Note that tuppr has full access to the Talos API, and so does everyone who can create a pod in the
`system-upgrade` namespace. Make sure to not use that namespace for anything else.

If you'd rather do without tuppr, you can upgrade all of the machines with a single command

```sh
export TALOSCONFIG=$PWD/.thyra/talosconfig
talosctl --nodes <address of a control plane node> upgrade-k8s --to <version>
```

and then change `kubernetesVersion` in `cluster.yaml` to match.

## Reinstalling

Talos is immutable, so we can't add a driver to a machine that's already running. The
[system extensions](images.md#system-extensions) are instead baked into the image that Talos is installed from,
together with the kernel arguments.

This means that a machine has to be reinstalled if you change its extensions, or the ones in its class.
`thyra sync` takes care of this, and the diagram below shows what happens to each machine. It's the same as for
an [upgrade](#upgrades).

```mermaid
%%{init: {"theme": "base", "themeVariables": {"primaryColor": "#dde7d3", "primaryBorderColor": "#6d8558", "primaryTextColor": "#26321c", "lineColor": "#857d69", "actorLineColor": "#a39c89", "signalColor": "#857d69", "signalTextColor": "#2e2c27", "labelBoxBkgColor": "#f6f3ea", "labelBoxBorderColor": "#a39c89", "labelTextColor": "#2e2c27", "loopTextColor": "#2e2c27", "noteBkgColor": "#f6f3ea", "noteBorderColor": "#a39c89", "noteTextColor": "#2e2c27", "sequenceNumberColor": "#f6f3ea"}}}%%
sequenceDiagram
  participant T as Thyra
  participant K as Kubernetes API
  participant N as Machine

  rect rgb(251, 250, 245)
    T->>N: pull the new installer
    T->>K: gates pass? (tuppr idle too)
    T->>K: cordon
    loop until its pods are gone, or drainTimeout
      T->>K: evict (Eviction API, so PodDisruptionBudgets hold)
    end
    T->>N: read boot_id
    T->>N: install it
    T->>N: restart
    loop until a new boot_id on the right version, or 30 min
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
  end
```

*Installing Talos again, either from another image or in a newer version.*

In short, the pods are moved to other machines before Talos is installed again, and the machine is put back to
work once it's ready.

If the image isn't in the registry, Thyra tells you before it touches anything. The machine also pulls it before
its pods are moved, so if it can't, they stay where they are. After the restart, Thyra checks that the machine
has all the extensions it should, and stops if it doesn't.

You can stop a sync with Ctrl-C. If the machine hasn't restarted yet, it continues to run what it had before, and
you can run `thyra sync` again to start over with it.

If you're about to upgrade Talos anyway, you can change the extensions in the same commit. The machines then only
have to restart once. The exception is if tuppr upgrades Talos from installers that the
[cluster builds](images.md#building-in-the-cluster), since it can't do both at the same time.

## Rendering

The configuration of a machine is put together from several files. The diagram below shows the order, where the
later ones take precedence

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneX", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart LR
  bundle["secrets bundle"] --> v1["v1alpha1 document<br/>(talosctl gen config, in Go)"]
  v1 --> common["common/"] --> host["HostnameConfig<br/>(the Machine's name)"] --> role["controlplane/<br/>or worker/"] --> classes["classes/&lt;class&gt;/<br/>(spec.classes, in order)"] --> node["the Machine's<br/>spec.patches"]
  node --> vars["fill in ${VARIABLES}<br/>from the Cluster"] --> validate["validate<br/>(strict, metal)"] --> cfg["machine config"]
  linkStyle default stroke:#857d69,stroke-width:2px
```

If you're wondering what a machine ends up with, you can run

```sh
thyra render node-1
```

and take a look at `.thyra/render/node-1.yaml`. This is the complete configuration including the cluster's keys,
so be careful with who you share it with.

### Variables

The documents can contain variables, which saves you from having to repeat e.g. the version of Talos in several
places. The following are available

| Variable | Description |
|---|---|
| `${CLUSTER_NAME}` | the name of the cluster |
| `${OS_VERSION}` | the version of the OS |
| `${OS_ARCH}` | the architecture of the machine |
| `${OS_INSTALLER_IMAGE}` | the image to install from |
| `${SCHEMATIC_ID}` | the ID of the [schematic](images.md#schematics) |

You can add your own under `spec.variables` in `cluster.yaml`. If you misspell one of them, you'll get an error
instead of an empty value.

### Checking in CI

A broken document is best discovered before it reaches a machine. We can check all of them in CI by running

```sh
thyra render --all --check --throwaway-secrets
```

which uses made-up keys, so you don't have to give your CI access to the real ones.

You can also use CI to find out if someone forgot to sync a commit. If you run `thyra plan --detailed-exitcode`
on a schedule, it exits with 2 if there's something to sync, though this does require the keys to ask the
machines.

## Scripts

To run a sync from a script, add `--yes` to answer yes in advance.

If you've amended or rebased a commit that was already synced, Thyra can't tell if you meant to undo something.
On a terminal you'll be asked about it, whereas a script also needs `--rewritten` to go ahead.
