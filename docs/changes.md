# Changing a running cluster

## Status, plan, and sync

A change is a commit. Edit the documents in `machineconfig/`, commit, and run `thyra sync`:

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

We first ask every machine what it runs, and compare that to the last commit. This also finds a machine that was
changed some other way, e.g. with `talosctl`. Next, we show what would change, and only go ahead once you've
said yes. If something would stop the sync half way, e.g. a machine that doesn't answer or an installer that the
registry doesn't have, we stop before the first machine.

| `SYNC` says | What the sync does |
|---|---|
| in sync | nothing |
| new config | applies the config without a restart |
| reinstall | drains the machine, installs it again with other extensions or another installer, and restarts it |

The machines are changed one at a time, each behind the health checks in [Gates](#gates). To change only some of
them, name them, e.g. `thyra sync node-2`. If a sync is interrupted, you can run it again to continue. A machine
that it had drained is then put back to work.

`thyra plan` shows the same without changing anything, and `thyra status` also shows whether the cluster is
healthy, as well as how far a sync in another terminal is. `thyra plan --diff` has every line that would change,
with secrets left out. `thyra plan --offline` doesn't ask the machines, and compares to what the last sync left.

Some flags are for the odd case:

- `--skip-gate nodes` leaves a gate out this once. This is for when the cluster is unhealthy because of the very
  thing that you want to fix.
- `--yes` doesn't ask, for scripts. Without a terminal, a sync that would change something is an error if you
  leave it out.
- `--rewritten`, together with `--yes`, goes on even if the branch no longer has the commit that was synced
  last, e.g. after an amend, a rebase, or a reset. On a terminal we ask about that instead, since such a sync
  may take changes back.
- `thyra plan --detailed-exitcode` exits with 2 when there's something to sync, 0 when there's nothing, and 1 on
  errors, as `tofu plan` does. You can run that on a schedule to find commits that nobody synced.

## Gates

A gate is a health check that has to pass before we change a machine, and again afterwards. If one of them
fails, the sync waits for up to 30 minutes before it gives up.

You can see what each gate says by running `thyra status`. If one of them already fails when you run
`thyra sync`, we tell you before asking whether to go ahead. To leave out a gate this once, name it with
`--skip-gate`.

| Type | Passes when |
|---|---|
| `etcd` | every member of etcd answers without errors |
| `nodes` | every Kubernetes node is Ready |
| `tuppr` | no [tuppr](#upgrades) upgrade is working on a machine, or tuppr isn't installed |
| `condition` | a field in a Kubernetes object has a certain value, e.g. the health of Ceph |
| `http` | a URL answers with the expected status, by default 200 |

By default we use the first three. To add your own, create a *RolloutPolicy* in `machineconfig/rollout.yaml`. It
replaces the defaults, so remember to list `etcd` and `nodes` as well. The `tuppr` gate is always checked.

As an example, this policy also waits for Ceph to be healthy. The other values are the defaults.

```yaml
apiVersion: thyroros.dev/v1alpha1
kind: RolloutPolicy
metadata:
  name: rollout
spec:
  paused: false        # true stops every change until you set it back
  drain: true          # move the pods away before a reinstall
  drainTimeout: 15m
  gateTimeout: 30m
  readyFor: 30s        # how long a changed machine has to stay ready before the next one
  rebootMode: default  # or powercycle, to restart through the firmware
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

The types of gates are built into Thyra. This means that a commit can add a check, but never make Thyra run
code.

### After a change

A machine has to stay ready for 30 seconds in a row after a change before we move on to the next one. This is
the `readyFor` in the policy, and `0s` turns it off.

A machine is ready when Talos says that its services, static pods, and Kubernetes node are. We also check that
each static pod runs its new manifest, since it can take the kubelet some time to restart one. If a change
breaks a machine a bit later, e.g. because the API server crashes when it restarts, the sync therefore stops
there.

If the machine wasn't ready before the change either, we don't wait for this, though the gates still have to
pass.

The idea and the check of the static pods come from [topf](https://github.com/postfinance/topf).

### Changes to the network

A machine tries out changes to its network or firewall before it keeps them. Thyra has to reach it for ten
seconds in a row with the new settings. If that doesn't happen within a minute, Talos goes back to the old
network by itself, and the sync stops.

This means that a mistake in a network document shouldn't cut off a machine.

### Restarts

Talos normally restarts straight into the new kernel, which is called a kexec, and skips the firmware. Some
hardware doesn't handle this well. If that's the case for yours, set `rebootMode` to `powercycle` to restart
through the firmware when a machine is reinstalled.

## Upgrades

New versions of Talos and Kubernetes are rolled out by [tuppr](https://github.com/home-operations/tuppr), and
not by Thyra. tuppr is a controller that runs in the cluster. It has a `TalosUpgrade` that says which Talos
version the machines should run, and a `KubernetesUpgrade` that does the same for Kubernetes.

It upgrades one machine at a time with health checks of its own. Kubernetes is upgraded in the order it needs,
i.e. every API server before any kubelet, the same way as `talosctl upgrade-k8s` does it.

With `--tuppr`, `thyra init` gives tuppr access to the Talos API. If you also use Flux, it writes the manifests
to install tuppr. Without Flux you have to install it yourself, so in that case it's off by default.

| File | Contains |
|---|---|
| `machineconfig/controlplane/tuppr-talos-api-access.yaml` | access to the Talos API for pods in `system-upgrade` |
| `clusters/<name>/tuppr.yaml` | two Flux *Kustomizations*, one for tuppr and one for the upgrades |
| `infrastructure/tuppr/controller/` | the namespace and tuppr's Helm chart |
| `infrastructure/tuppr/upgrades/` | the `TalosUpgrade` and the `KubernetesUpgrade` |

The versions in `cluster.yaml` are what Thyra installs on new machines, so make sure to keep them the same as
tuppr's. They have the same comments for [Renovate](https://docs.renovatebot.com), so it should update them
together.

The machines you already have keep the version they run. If you change `spec.talos.version`, a sync only updates
the name of the installer in their configuration. For `spec.kubernetesVersion`, we read the version that each
machine runs and keep that, so a sync never gets ahead of tuppr, or takes back an upgrade.

A sync also stays out of the way of an ongoing upgrade. If tuppr is working on a machine the `tuppr` gate waits
for it, and if a machine is half way through a Kubernetes upgrade the sync stops.

### Access

To do its job tuppr needs `os:admin` access to the Talos API. This means that anyone who can run a pod in
`system-upgrade` can do anything on every machine, so make sure to keep that namespace to tuppr.

Thyra only has this access while a command runs on your computer.

### Without tuppr

You can also upgrade by hand with `talosctl`, using the access you get from `thyra talosconfig`. Note that we
haven't tried this together with Thyra.

We start by setting the new `version` in `cluster.yaml`. If you build your own installer, run
`thyra talos installer` to create one for that version. Next, commit the change and run `thyra sync`, so that
the configuration of the machines names the new installer.

We can then upgrade one machine at a time by running

```sh
talosctl --nodes <address> upgrade --image <installer>
```

where `thyra talos extensions list` shows the installer for each machine. Wait for `thyra status` to say that
the cluster is healthy before moving on to the next one.

Kubernetes is upgraded for all the machines at once by running

```sh
talosctl --nodes <address> upgrade-k8s --to <version>
```

against one of the control planes. Lastly, set the same `kubernetesVersion` in `cluster.yaml`.

### Reinstalls: a new schematic or installer

A [schematic](images.md#where-talos-images-come-from) is the list of system extensions and kernel arguments for
a machine. If you change it, or the installer in `spec.talos.installer`, the machine has to be installed again.
tuppr only looks at the version, so this is Thyra's job.

`thyra plan` shows this as a reinstall, and `thyra sync` reinstalls the machines one at a time with the version
they already run.

Before draining a machine we check that the registry has the installer. After the restart, we check that the
machine has all of its extensions, and stop if it doesn't.

If a machine runs another version than the one in `cluster.yaml`, the sync stops as well. Let tuppr finish the
upgrade first, and change the schematic in a commit of its own.

```mermaid
%%{init: {"theme": "base", "themeVariables": {"primaryColor": "#dde7d3", "primaryBorderColor": "#6d8558", "primaryTextColor": "#26321c", "lineColor": "#857d69", "actorLineColor": "#a39c89", "signalColor": "#857d69", "signalTextColor": "#2e2c27", "labelBoxBkgColor": "#f6f3ea", "labelBoxBorderColor": "#a39c89", "labelTextColor": "#2e2c27", "loopTextColor": "#2e2c27", "noteBkgColor": "#f6f3ea", "noteBorderColor": "#a39c89", "noteTextColor": "#2e2c27", "sequenceNumberColor": "#f6f3ea"}}}%%
sequenceDiagram
  participant T as Thyra
  participant K as Kubernetes API
  participant N as Machine

  rect rgb(251, 250, 245)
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
  end
```

*A reinstall of one machine. DaemonSet, static, and finished Pods stay on the machine.*

The API server might not answer right after the restart, e.g. because it runs on the machine that was just
reinstalled. We therefore keep trying to put the machine back to work until it does.

If the machine comes back with another version, the reinstall didn't work, and Talos has gone back to what it
ran before. The sync then stops.

## Etcd

`thyra bootstrap` starts etcd on the first control plane in `machines/`, sorted by file name, and the others
then join it.

Starting etcd twice would give us two clusters. To avoid this we first ask every control plane for its etcd
members, and leave etcd alone if there are any. If a control plane doesn't answer, it might be running etcd
already, so then we stop. Talos also refuses to start etcd on a machine that already has data for it.

You can create a snapshot of etcd by running `thyra etcd snapshot`, which uses the first control plane that
answers. The certificate for this only has the `os:etcd:backup` role, so it can't be used for anything else.

Note that a snapshot contains every *Secret* in Kubernetes. It's therefore saved in `.thyra/snapshots/`, which
git ignores, unless you pick another file with `--out`. To get an encrypted file with both a snapshot and the
keys, use `thyra backup` instead. Restoring a snapshot is explained in [Backups](backup.md).

## Rendering

`thyra render` creates the complete configuration for each machine from the documents in `machineconfig/`. It
starts with the document that Talos generates from the cluster's keys, and merges yours into it in this order

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneX", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart LR
  bundle["secrets bundle"] --> v1["v1alpha1 document<br/>(talosctl gen config, in Go)"]
  v1 --> common["common/"] --> host["HostnameConfig<br/>(the Machine's name)"] --> role["controlplane/<br/>or worker/"] --> classes["classes/&lt;class&gt;/<br/>(spec.classes, in order)"] --> node["the Machine's<br/>spec.patches"]
  node --> vars["fill in ${VARIABLES}<br/>from the Cluster"] --> validate["validate<br/>(strict, metal)"] --> cfg["machine config"]
  linkStyle default stroke:#857d69,stroke-width:2px
```

A class is a folder in `classes/` with documents for one type of machine, see
[Different machines](machines.md#different-machines). If a `Machine` lists a class that doesn't have a folder
you get an error, so a typo won't leave a machine without its documents.

You can use variables such as `${TALOS_VERSION}` in the documents. The available ones are `TALOS_VERSION`,
`SCHEMATIC_ID`, `TALOS_INSTALLER_IMAGE`, `CLUSTER_NAME`, and `TALOS_ARCH`, as well as your own from
`spec.variables` in `cluster.yaml`. A variable that doesn't exist is an error. Lower-case placeholders like
`${uuid}` belong to Talos, and are left alone.

To see the configuration of a machine, run

```sh
thyra render node-1
```

which saves it to `.thyra/render/node-1.yaml`. Use `--all` for every machine, or `--out <folder>` to save them
somewhere else. Note that these files contain the cluster's private keys. We warn you if you pick a folder where
git would commit them.

You can also check the documents without the real keys by running

```sh
thyra render --all --check --throwaway-secrets
```

This is a good fit for the CI of your cluster's repository, since it finds a broken document before you try to
sync it. If you haven't added any machines yet, it checks one made-up machine for each role with all of your
classes.
