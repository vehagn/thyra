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

We first ask every machine what it runs, and compare that to the last commit. This also finds a
machine that was changed some other way, e.g. with `talosctl`. Next, we show what would change, and
only go ahead once you've said yes. If something would stop the sync half way, e.g. a machine that
doesn't answer or an installer that the registry doesn't have, we stop before the first machine.

| `SYNC` says | What the sync does |
|---|---|
| in sync | nothing |
| new config | applies the config without a restart |
| reinstall | drains the machine, installs it again with other extensions or another installer, and restarts it |

The machines are changed one at a time, each behind the health checks in [Gates](#gates). To change
only some of them, name them, e.g. `thyra sync node-2`. If a sync is interrupted, you can run it again
to continue. A machine that it had drained is then put back to work.

`thyra plan` shows the same without changing anything, and `thyra status` also shows whether the
cluster is healthy, as well as how far a sync in another terminal is. `thyra plan --diff` has every
line that would change, with secrets left out. `thyra plan --offline` doesn't ask the machines, and
compares to what the last sync left.

Some flags are for the odd case:

- `--skip-gate nodes` leaves a gate out this once. This is for when the cluster is unhealthy because
  of the very thing that you want to fix.
- `--yes` doesn't ask, for scripts. Without a terminal, a sync that would change something is an
  error if you leave it out.
- `--rewritten`, together with `--yes`, goes on even if the branch no longer has the commit that was
  synced last, e.g. after an amend, a rebase, or a reset. On a terminal we ask about that instead,
  since such a sync may take changes back.
- `thyra plan --detailed-exitcode` exits with 2 when there's something to sync, 0 when there's
  nothing, and 1 on errors, as `tofu plan` does. You can run that on a schedule to find commits that
  nobody synced.

## Gates

A gate is a named check that passes or fails. The rollout waits for every gate to pass
before each machine changes, and again after, for up to `gateTimeout` (30 minutes by
default). `thyra status` shows what each of them says, and `thyra sync` tells you before it asks if
one fails already. To go on without one this once, name it with `--skip-gate`.

The gate kinds are compiled into Thyra rather than scripts in the repository, so a commit
can never make Thyra run code.

- `etcd`: every member answers without errors, asked through the Talos API.
- `nodes`: every Kubernetes node is Ready.
- `condition`: a field of any Kubernetes object, picked by a JSONPath, equals a value.
  This is where clusters differ, e.g. Ceph's health.
- `http`: a URL answers with the expected status (200 by default).
- `tuppr`: no [tuppr](#upgrades) upgrade has a node in flight. Always checked, listed or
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

## Upgrades

New Talos and Kubernetes versions are [tuppr](https://github.com/home-operations/tuppr)'s
to roll out, not Thyra's. tuppr is a controller in the cluster: its `TalosUpgrade` holds
the Talos version every machine runs and its `KubernetesUpgrade` the Kubernetes one. It
upgrades one machine at a time behind its own health checks, and Kubernetes in the order
Kubernetes needs (every API server before any kubelet, then CoreDNS and kube-proxy), as
`talosctl upgrade-k8s` does. `--tuppr` on `thyra init` grants it the Talos API, and with
`--flux-operator` writes it for Flux to install. Without Flux you have to install
it yourself, so there the default is to leave it out:

```
machineconfig/controlplane/tuppr-talos-api-access.yaml   os:admin for pods in system-upgrade
clusters/<name>/tuppr.yaml                       two Flux Kustomizations: tuppr, then the upgrades
infrastructure/tuppr/controller/                 the namespace and tuppr's Helm chart
infrastructure/tuppr/upgrades/                   the TalosUpgrade and the KubernetesUpgrade
```

For Thyra, `spec.talos.version` and `spec.kubernetesVersion` in the Cluster are what new
machines install and get. Keep them the same as tuppr's: the Renovate comments on both
are the same, so one update bumps them together. Running machines keep what they run:

- A new Talos version is a new config, for the installer image in it. The machines themselves
  are upgraded by tuppr.
- A new Kubernetes version is a new config too, but at sync Thyra reads the version each
  machine runs and renders its config for that one, so an apply never undoes, or gets
  ahead of, a `KubernetesUpgrade`. A machine half way through a Kubernetes upgrade (API
  server moved, kubelet not yet) stops the sync until tuppr is done.
- While tuppr has a node in flight (draining, upgrading, rebooting, or in a hook), the
  `tuppr` gate holds Thyra's rollout. It is always checked, and passes where tuppr isn't
  installed.

`thyra init` writes `kubernetesVersion` into `cluster.yaml` (`--kubernetes-version`,
default the one Thyra's Talos library ships). Left out, it would follow Thyra's releases.

### Without tuppr

You can also upgrade by hand with `talosctl`, which `thyra talosconfig` gives access to. We only
describe it here, and haven't tried it next to Thyra.

1. Set the new `version` in `cluster.yaml`. If you build your own installer, run
   `thyra talos installer` to make the one for that version.
2. Commit, and run `thyra sync`. The machines' config then names the new installer, though they
   still run the old version.
3. Upgrade one machine at a time with `talosctl --nodes <address> upgrade --image <installer>`, and
   wait for `thyra status` to say that the cluster is healthy before the next one.
   `thyra talos extensions list` shows each machine's installer.
4. For Kubernetes, run `talosctl --nodes <address> upgrade-k8s --to <version>` on one control plane,
   and set the same `kubernetesVersion` in `cluster.yaml`.

### Access

Talos API access for tuppr means a standing `os:admin` grant: anyone who can run a pod in
`system-upgrade` can do anything on every machine. Thyra itself has admin access only
while a sync, serve or bootstrap runs on your machine. Keep that namespace to tuppr.

### Reinstalls: a new schematic or installer

tuppr only moves a machine whose Talos version differs from its target, so a new
schematic (another extension, another kernel argument) or another `spec.talos.installer`
at the same version is Thyra's. `thyra plan` calls it a reinstall, and `thyra sync` installs each machine again at
the Talos version it runs. If that isn't the Cluster's version, the sync stops and says
so: let the `TalosUpgrade` finish first, and change the schematic in a commit of its own.
Each schematic has its own installer (`<installer>/<schematic id>:<version>`), so a new
one never hides behind an old tag. Before it drains a machine, the sync checks that the
registry has the installer it reinstalls from; after the reboot, that the machine runs
every extension its schematic holds, and it stops the rollout if not. `thyra plan` warns
about any installer the machines need that isn't there yet, also the one for a new
`version` in `cluster.yaml` that a tuppr `TalosUpgrade` will pull.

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

*A reinstall of one machine. DaemonSet, static and finished Pods are left on the node.*

The uncordon retries because the API server may not answer straight after the reboot: it
may run on the very machine that just came back, or a VIP may be moving. A machine that
comes back on another version means the reinstall didn't take, since Talos falls back to
the previous boot entry, and the rollout stops there.

## Etcd

`thyra bootstrap` starts etcd on the first control plane in `machines/`, sorted by file name, and the
others then join it.

Starting etcd twice would give us two clusters. To avoid this we first ask every control plane for
its etcd members, and leave etcd alone if there are any. If a control plane doesn't answer, it might be
running etcd already, so then we stop. Talos also refuses to start etcd on a machine that already has
data for it.

You can create a snapshot of etcd by running `thyra etcd snapshot`, which uses the first control plane that
answers. The certificate for this only has the `os:etcd:backup` role, so it can't be used for anything else.

Note that a snapshot contains every *Secret* in Kubernetes. It's therefore saved in `.thyra/snapshots/`,
which git ignores, unless you pick another file with `--out`. To get an encrypted file with both a
snapshot and the keys, use `thyra backup` instead. Restoring a snapshot is explained in
[Backups](backup.md).

## Rendering

`thyra render` turns `machineconfig/` into one machine config per machine. It takes the slim
`v1alpha1` document Talos generates from a secrets bundle, and merges the documents onto
it in this order:

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneX", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart LR
  bundle["secrets bundle"] --> v1["v1alpha1 document<br/>(talosctl gen config, in Go)"]
  v1 --> common["common/"] --> host["HostnameConfig<br/>(the Machine's name)"] --> role["controlplane/<br/>or worker/"] --> classes["classes/&lt;class&gt;/<br/>(spec.classes, in order)"] --> node["the Machine's<br/>spec.patches"]
  node --> vars["fill in ${VARIABLES}<br/>from the Cluster"] --> validate["validate<br/>(strict, metal)"] --> cfg["machine config"]
  linkStyle default stroke:#857d69,stroke-width:2px
```

A class is a folder under `classes/` that a Machine names in `spec.classes`, by hand or with
[`thyra node add`](machines.md#different-machines); a class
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
