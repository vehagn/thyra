# Thyra

Thyra keeps a bare-metal [Talos](https://www.talos.dev) cluster in line with git. It
hands new machines their config when they first boot, and from then on applies every
signed commit to `talos/` through the Talos API, one machine at a time and behind health
checks you choose. [Flux](https://fluxcd.io) looks after everything inside Kubernetes,
and Thyra looks after everything below it.

Thyra knows nothing about your hardware, and its health checks are pluggable, so it
should fit any Talos cluster. The `talos/` folder here is an example, and what the test
lab starts from. Your cluster's own `talos/` lives in a repository of yours, which you
point Thyra at (`THYRA_REPO`).

The name is the Greek θύρα, "door", and also the name of a tenth-century Danish queen.

If you're not one for details, the [Overview](#overview) has the whole picture in one
diagram, and [Commands](#commands) lists everything you run.

## Overview

Thyra is one Go binary, shipped as a scratch container image. It is a server (the
enrolment endpoint, a web page and an admin API) and the CLI that drives it. It starts
on a laptop, since there is no cluster to run in yet, and moves into the cluster once
the cluster is healthy.

```mermaid
flowchart LR
  subgraph git["git: your cluster's repository"]
    talos["talos/<br/>Cluster, Machines,<br/>RolloutPolicy,<br/>Talos documents"]
    flux["deploy/, Flux folders<br/>(everything in Kubernetes)"]
  end

  subgraph ws["Your laptop"]
    secrets[".secrets/<br/>Talos secrets bundle,<br/>admin token, node tokens"]
    signers["allowed_signers<br/>(your SSH public keys)"]
    cli["thyra CLI / just"]
  end

  thyra["Thyra<br/>(laptop container first,<br/>then a Deployment)"]
  nodes["Talos nodes"]
  k8s["Kubernetes API"]
  fluxc["Flux"]

  talos -- "fetch every minute,<br/>verify SSH signature" --> thyra
  signers -. "given to Thyra,<br/>never read from git" .-> thyra
  cli -- "unlock: lend the bundle<br/>(memory only, 2 h)" --> thyra
  secrets --- cli
  nodes -- "GET /v1/config<br/>at first boot" --> thyra
  thyra -- "Talos API: dry-run, apply,<br/>upgrade, bootstrap" --> nodes
  thyra -- "gates, drain,<br/>sync lease" --> k8s
  flux --> fluxc --> k8s
```

*Thyra and Flux split the repository by layer. Each has its own folders and never writes
to the other's.*

Three ideas shape the rest of this document.

- **Git is the record.** A machine joins the cluster by having a `Machine` in
  `talos/machines/`. A setting changes by being committed. There is no Approve button.
- **Only signed commits count.** Thyra checks every commit's SSH signature itself,
  against keys you give it. A commit can't add its own key, since that list never comes
  from the repository.
- **Locked by default.** Thyra holds no admin credentials. Rendering a config and
  applying it both need the cluster's secrets bundle, which stays on your laptop until you
  lend it. While locked, Thyra plans and reports, and changes wait for you.

## Layout

```
talos/
  cluster.yaml        Cluster: endpoint, Talos version, schematic, installer, Secure Boot,
                      enrolment URL (a new version or schematic is an upgrade)
  machines/<name>.yaml  Machine: role, uuid, address, enrolment token hash (no secrets)
  rollout.yaml        optional RolloutPolicy: health gates, drain and pause
  common/             Talos documents every machine gets
  controlplane/       Talos documents for control-plane nodes
  worker/             Talos documents for worker nodes
  nodes/<name>/       per-node Talos documents
thyra/                Thyra (Go)
  api/v1alpha1/       Thyra's own documents: Cluster, Machine, RolloutPolicy (thyroros.dev)
  render/             machine configs from talos/
  source/             fetching git and verifying signatures
  plan/               what a commit would change, without secrets
  gates/              health gates
  rollout/            sync: dry-run, apply, drain, upgrade, bootstrap, sync lease
  state/              what Thyra remembers between runs
  e2e/                end-to-end scenarios against the test lab (build tag e2e)
charts/thyra/         Thyra in the cluster: the Helm chart, published as OCI
hack/lab/             the test lab: Talos VMs that boot like bare-metal nodes
docs/sketches/        untested designs (the in-cluster boot medium writer)
hack/flash.sh         writes and verifies a boot medium (`just node flash`)
hack/fetch-image.sh   downloads, checks and decompresses other OS images (`just node flash-image`)
.devcontainer/        development container with every tool the recipes need
justfile              everything you run (`just` lists the recipes)
.secrets/             gitignored: secrets bundle, Thyra's tokens and password hash, node tokens
build/                gitignored: rendered configs, ISOs, the lab
```

Thyra's own documents are Kubernetes-style, in the group `thyroros.dev` (θυρωρός, the
doorkeeper), and are read strictly: an unknown field is an error, not ignored. The folder
Thyra reads is `talos/` unless `--path` (`THYRA_PATH`) names another, e.g. one per
cluster. Every file in `common/`, `controlplane/`, `worker/` and `nodes/<name>/` is a
plain Talos 1.14 document, one concern per file, with no merge patches and no templating
beyond a few variables.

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
```

## Lifecycle

A cluster goes through three stages, and Thyra changes where it runs between the first
two.

```mermaid
flowchart TB
  subgraph s1["1. Bootstrap, from the laptop"]
    direction LR
    a1["just thyra local"] --> a2["nodes boot their<br/>boot medium and enrol"] --> a3["thyra sync"] --> a4["thyra etcd<br/>bootstrap"] --> a5["Flux comes up"]
  end
  subgraph s2["2. Handover"]
    direction LR
    b1["Flux installs<br/>the Thyra chart"] --> b2["thyra handover<br/>(state, no secrets)"] --> b3["DNS name moves<br/>to the cluster"]
  end
  subgraph s3["3. Day two, in the cluster"]
    direction LR
    c1["signed commit"] --> c2["plan on the<br/>web page"] --> c3["thyra unlock"] --> c4["rollout, one<br/>node at a time"]
  end
  s1 --> s2 --> s3
```

*From the laptop to the cluster. The nodes only know Thyra's DNS name, so the move needs
no change on them.*

## Rendering

`thyra render` turns `talos/` into one machine config per machine. It takes the slim
`v1alpha1` document Talos generates from a secrets bundle, and merges the documents onto
it in this order:

```mermaid
flowchart LR
  bundle["secrets bundle"] --> v1["v1alpha1 document<br/>(talosctl gen config, in Go)"]
  v1 --> common["common/"] --> host["HostnameConfig<br/>(the Machine's name)"] --> role["controlplane/<br/>or worker/"] --> node["nodes/(name)/"]
  node --> vars["fill in ${VARIABLES}<br/>from the Cluster"] --> validate["validate<br/>(strict, metal)"] --> cfg["machine config"]
```

`${UPPER_CASE}` names come from the Cluster: `TALOS_VERSION`, `SCHEMATIC_ID`,
`TALOS_INSTALLER_IMAGE`, `CLUSTER_NAME`, `TALOS_ARCH`, and your own in
`spec.variables`. A missing one is an error.
Talos's own `${uuid}`-style placeholders are lower case and left alone. The renderer is
one Go package that CI, your laptop and Thyra all share, so they can't disagree about
what a machine gets.

```
just talos render node-1       # build/cluster/node-1.yaml (no name: every machine)
just talos check        # every config, with throwaway secrets, as CI does
```

CI runs the check on every push with a throwaway secrets bundle. That catches a broken
document before Thyra ever sees it, and CI never needs a real secret.

## Enrolment

A new machine boots a Talos ISO from its boot medium: whatever it boots first, such as
a USB stick, an SD card or an eMMC. The ISO carries one kernel argument, which points
Talos at Thyra with a token only that machine knows:

```
talos.config=https://thyra.example.com:8443/v1/config?uuid=${uuid}&serial=${serial}&mac=${mac}&token=<per-node token>
```

Talos fills in the variables. The serial number and MAC are only shown, for you to
compare with the machine in front of you. A machine without a serial number (most
VMs) makes Talos wait 90 seconds for one before each ask; `thyra machines` says so, and
`THYRA_URL_SERIAL=false just node iso …` builds an ISO that doesn't ask for it.

```mermaid
sequenceDiagram
  autonumber
  participant N as New machine (boot ISO)
  participant T as Thyra
  participant G as git (machines/)
  participant Y as You

  N->>T: GET /v1/config?uuid, serial, mac, token
  T-->>N: 503 (pending), so Talos backs off and asks again
  T->>Y: web page: pending, with serial, MAC and address
  Y->>G: add the machine with its tokenSha256 (signed commit)
  Y->>T: thyra unlock (lend the secrets bundle)
  T->>G: fetch, verify signature
  T->>T: render its config, approve until the lend ends
  N->>T: GET /v1/config (next try)
  T->>T: sha256(token) matches?
  T-->>N: 200, the config, once. Deleted from memory.
  N->>N: install onto the OS disk, reboot
  T->>N: next sync adopts it through the Talos API
```

*A machine is approved by being listed in git while Thyra holds the bundle.*

Note that Thyra serves a config once. A machine that asks again after it enrolled is
never approved by itself, since that is either a reinstall or another machine with the
same uuid, and a human should look first. Without lending the bundle, you can still
render and push a single config by hand with `just thyra approve`, held in memory for up
to 2 hours.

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

### The bootstrap image on the boot medium

Each machine's boot medium (a USB stick, an SD card, an eMMC) holds an ISO built for that
machine: our schematic plus the kernel argument above.

```
just node token node-1           # once: prints the tokenSha256 for its Machine
just node iso node-1             # build/iso/node-1-<version>.iso, built locally with the imager
just node flash node-1 disk4     # write it to the medium and read it back
```

`node-1` stands for any machine name; the recipes know nothing about the hardware.

The ISO is built on your laptop with the Talos imager rather than by Image Factory, so the
token never leaves it. The imager builds boot media from its own kernel and initramfs, so
the recipe hands it every extension in the Cluster's schematic (pinned through the
extensions catalog, which needs `crane` and `yq`) and the schematic's `extraKernelArgs`.
A schematic without extensions needs neither tool.

It rarely needs rebuilding. The ISO only runs until a machine has its config: what ends
up on the OS disk is the installer named in the served config, and later Talos upgrades
come from Thyra, never from the boot medium. Rebuild and reflash only when

- the served config uses documents the ISO's Talos doesn't know (it validates the config
  before it installs, so keep it on the same minor version),
- the machine's token is rotated, or Thyra's address changes,
- or the ISO lacks a driver the machine needs to reach Thyra, in practice the NIC.

`just node flash` writes any medium plugged into your laptop: a USB stick, an SD card, an
eMMC module in a USB adapter. It works on macOS (`disk4`) and Linux
(`/dev/sdb`, or better a `/dev/disk/by-id/usb-…` name). It refuses internal disks, disks
with anything mounted, the disk the laptop runs from and anything larger than 256 GB
(`FLASH_ALLOW_INTERNAL=true`, `FLASH_MAX_GB`), makes you type the disk's name, and
compares the written bytes with the ISO afterwards.

`just node flash-image <image> <disk> [checksum]` writes any other OS the same way, say a
Debian installer for a machine outside the cluster, or a rescue system. The image is a
local file or an http(s) URL, a hybrid ISO or a raw disk image, optionally compressed
(`.xz`, `.gz`, `.zst`, `.bz2`). The checksum checks the file as published: a sha256 or
sha512 hash, or the path or URL of a `SHA256SUMS`/`SHA512SUMS` list, in which it finds
the image's file name. Downloads and decompressed copies are cached in `build/images/`
(`FLASH_CACHE`). Virtual machine disks (`.qcow2`, `.vmdk`, …) and archives are refused:
convert or unpack them first.

```
just node flash-image \
  https://cdimage.debian.org/debian-cd/current/amd64/iso-cd/debian-<version>-amd64-netinst.iso disk4 \
  https://cdimage.debian.org/debian-cd/current/amd64/iso-cd/SHA512SUMS
```

Talos has no shell, so there's no `dd` on the node itself. Once the cluster runs, a
privileged Job pinned to the node can write the medium in place, sketched (untested) in
[docs/sketches/boot-medium-flash-job.yaml](docs/sketches/boot-medium-flash-job.yaml). It
names the medium by its `/dev/disk/by-id` name, so eMMC, USB and SD are the same Job, and
it refuses anything carrying a Talos `META`, `STATE` or `EPHEMERAL` partition.

### Where Talos images come from

A machine runs two images in its life, and both come from the Cluster's
`spec.talos.schematic`, an Image Factory schematic as the Factory takes it. Thyra works
out its ID itself; `just talos schematic` registers it with the Factory.

- **The boot ISO** is always built here (`just node iso`), as above, for
  `spec.talos.arch` (`amd64` unless you set `arm64`).
- **The installer**, which is what ends up on the OS disk and what upgrades install, is
  `TALOS_INSTALLER_IMAGE` in `talos/common/install.yaml`. By default that is the
  [Image Factory](https://factory.talos.dev)'s:
  `factory.talos.dev/metal-installer/<SCHEMATIC_ID>:<TALOS_VERSION>`. `TALOS_FACTORY`
  points `just talos schematic` at a self-hosted Image Factory instead.

To run without Image Factory, or with Secure Boot, build the installer yourself: set
`spec.talos.installer` to a repository the machines can pull from (the path, without the
tag), and `just talos installer` builds it from Sidero's `installer-base` plus the
schematic and pushes it as `<installer>:<version>`. `TALOS_REGISTRY`
overrides where it is pushed, for when your laptop reaches the registry by another name
than the machines do. A `host:port` registry is taken to speak plain HTTP, and the
machines then need a `RegistryMirrorConfig` saying so
([docs/secure-boot.md](docs/secure-boot.md) has one).

## Following the repository

Thyra fetches its branch every minute with [go-git](https://github.com/go-git/go-git), so
the image needs no git binary. It reads SHA-1 and SHA-256 repositories alike, and
Thyra's own repository uses SHA-256 objects. Every fetch ends in a plan, or in a
refusal that says why.

```mermaid
flowchart TB
  fetch["fetch branch head"] --> signed{"SSH signature from<br/>a key in allowed_signers?"}
  signed -- no --> refused["refused<br/>(unsigned, unknown key)"]
  signed -- yes --> desc{"descends from the<br/>last applied commit?"}
  desc -- "no (force-push)" --> refused
  desc -- yes --> render["render every machine<br/>with the plan bundle"]
  render --> cmp{"compare with the renders<br/>stored at the last sync"}
  cmp -- same --> idle["idle"]
  cmp -- differs --> paused{"rollout.yaml<br/>paused?"}
  paused -- yes --> p["paused"]
  paused -- no --> waiting["waiting_for_sync"]
```

*What happens to every fetched commit. A refused head is shown on the web page with the
reason.*

- **Signatures.** Sign commits with an SSH key (`git config gpg.format ssh`,
  `user.signingkey`, `commit.gpgsign true`), and give Thyra an `allowed_signers` file in
  the format of git's `gpg.ssh.allowedSignersFile`. Thyra verifies the signature itself,
  in the `git` namespace. It never reads the file from the repository, so a commit can't
  trust itself.
- **Plans without secrets.** Thyra renders every machine with a throwaway bundle, made
  once and kept in its state folder (`plan-secrets.yaml`), and compares that with what it
  stored at the last sync. The diff shows every change to every document, but no real
  key, so a locked Thyra can show it.
- **Actions.** Each machine plans as `none`, `install` (listed, never seen installed),
  `apply` (its config changed), `upgrade` (the Talos version or schematic changed) or
  `remove` (no longer listed).
- **State.** The state folder holds the last applied commit, a redacted render per
  machine, the rollout's progress and a bare clone. There are no secrets in it, and
  losing it costs a re-read: the next sync compares with the live configs instead.

```
thyra plan   --repo . --allowed-signers ~/.config/thyra/allowed_signers --state-dir build/state [--diff] [--output json]
thyra status --repo . --allowed-signers ... --state-dir build/state [--output json]
```

## Locked and unlocked

A config contains the cluster's keys, so rendering one needs the secrets bundle. Applying
it and upgrading Talos both need `os:admin`, since Talos 1.14 has fixed roles and no
custom ones. Thyra therefore holds neither, and you lend it the bundle when you want
changes to happen. This is the [OpenTofu](https://opentofu.org) model: Thyra keeps state
and plans, and you bring the key to apply.

```mermaid
stateDiagram-v2
  direction LR
  [*] --> Locked
  Locked --> Unlocked: thyra unlock (the bundle, for 2 h)
  Unlocked --> Locked: thyra lock, or the ttl runs out
  Unlocked --> Unlocked: new signed commit: sync<br/>machine listed in git asks: approve

  state Locked {
    l1: plans and shows the diff
    l2: gates on the web page
    l3: new machines wait
  }
  state Unlocked {
    u1: bundle in memory only
    u2: mints 2-hour os:admin and<br/>system:masters certificates
    u3: syncs each commit once per lend
  }
```

*Changes wait for an unlock, and that trade-off is accepted.*

| | Locked (normal) | Unlocked |
|---|---|---|
| Talos | read-only, if given a talosconfig, for the etcd gate | a 2-hour `os:admin` certificate minted from the bundle |
| Kubernetes | read-only, for the gates | a 2-hour `system:masters` certificate, or the Pod's service account in the cluster |
| Secrets bundle | not where Thyra runs | in memory until `thyra lock` or the ttl |
| Plan and gates | yes | yes |
| Apply, upgrade, approve new machines | no: "waiting for sync" | yes |
| If Thyra's host is compromised | an attacker can read cluster health | admin over the nodes until the certificates expire |

Talos can't revoke a client certificate, so the short lifetime is what bounds the risk.
The lend defaults to 2 hours and can't exceed `THYRA_MAX_TTL` (6 hours).

While unlocked, Thyra syncs each signed commit once per lend. That first sync also adopts
machines that are installed but not yet recorded. After that it syncs again only when
there is something to apply, or when a machine has just fetched its config. A failed
rollout isn't retried until a new commit or a new unlock.

On the laptop, `thyra sync` does the same in the foreground with the bundle read from
`.secrets/`, so nothing is lent over the network:

```
thyra sync --repo . --allowed-signers ... --state-dir build/state --secrets .secrets/cluster-secrets.yaml [--output json]
```

## Rollouts

A sync walks the plan one machine at a time and stops at the first one that fails. Every
step is recorded in the state folder, so `thyra status` and the web page can follow it.

```mermaid
flowchart TB
  start(["next machine"]) --> reach{"answers on the Talos API<br/>with the admin certificate?"}
  reach -- "no, and it's an install" --> skip["skip: not enrolled yet,<br/>stays install"]
  reach -- no --> fail(["failed: rollout stops"])
  reach -- yes --> up{"upgrade?<br/>(or adopted on another version)"}
  up -- yes --> g1["gate_before"] --> drain["drain"] --> upgrade["upgrade, wait for<br/>a new boot on the new version"] --> uncordon["uncordon"] --> dry
  up -- no --> dry{"Talos dry-run:<br/>live config differs?"}
  dry -- no --> done(["done"])
  dry -- yes --> g2["gate_before<br/>(unless just upgraded)"] --> apply["apply (no reboot)"] --> g3["gate_after"] --> done
  uncordon -.->|config the same| g3
```

*One machine of a rollout. The steps are the ones `thyra status` reports.*

Talos 1.14 applies every config change without a reboot. The `AUTO` mode resolves to
`NO_REBOOT`, and `REBOOT` is refused on an installed machine. So an apply needs no drain,
and only Talos upgrades reboot. What an apply can still do is break a node, a bad network
document for instance, which is what the gates are for.

The first sync after a failure starts over. Machines that already match are found by the
dry-run and left alone, so every step is safe to repeat. The applied commit only moves
once every machine is done.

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

Without `talos/rollout.yaml`, the gates are `etcd` and `nodes`. With a RolloutPolicy
there, they are what you list:

```yaml
apiVersion: thyroros.dev/v1alpha1
kind: RolloutPolicy
metadata:
  name: rollout
spec:
  paused: false        # true holds every apply and upgrade, so pausing is a commit too
  drain: true          # cordon and evict before an upgrade
  drainTimeout: 15m
  gateTimeout: 30m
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

### Upgrades

A new `spec.talos.version` or schematic in the Cluster plans as `upgrade` on every
machine, and so does another `spec.talos.installer`. Thyra compares the image reference, not
its content: an installer pushed again under the same name and version is not noticed, so
push a changed one to a new repository (`.../talos-installer-2`) and name that.

```mermaid
sequenceDiagram
  participant T as Thyra
  participant K as Kubernetes API
  participant N as Machine

  T->>K: gates pass?
  T->>K: cordon
  loop until no pods left, or drainTimeout
    T->>K: evict (Eviction API, so PodDisruptionBudgets hold)
  end
  T->>N: read boot_id
  T->>N: upgrade to the installer image
  Note over N: Talos takes the etcd upgrade lock<br/>and checks etcd health first
  N->>N: install, reboot
  loop until a new boot_id on the new version, or 30 min
    T->>N: boot_id, version?
  end
  loop until the API answers
    T->>K: uncordon
  end
  T->>N: dry-run, apply if the config differs
  T->>K: gates pass?
```

*An upgrade of one machine. DaemonSet, static and finished Pods are left on the node.*

The uncordon retries because the API server may not answer straight after the reboot: it
may run on the very machine that just came back, or a VIP may be moving. A machine that
comes back on its old version means the upgrade didn't take, since Talos falls back to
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
mints a certificate with only the `os:etcd:backup` role, which can do nothing else.
Snapshots contain Kubernetes Secrets, and where they should go is still open.

```
just cluster bootstrap              # once, after the first control plane is installed
just cluster snapshot --out etcd.snapshot
```

## Running Thyra

### Bring-up

You need Go, `talosctl` 1.14, `just`, `jq`, `curl`, `openssl`, `perl`, `zstd` and `podman` or
Docker (podman when both are there; `CONTAINER_CLI` picks). Extensions in the schematic and
`just talos installer` also need `crane` and `yq`. The
devcontainer (`.devcontainer/`) has all of them pinned and checksummed. It runs
privileged so the Talos imager can run inside it, and `just in <command>` runs any
command or recipe in it, e.g. `just in node iso node-1`. `just node flash` and `just thyra ui`
need the laptop's USB ports and a browser, so run those two outside it.

The recipes come in groups: `just` lists the groups (`talos`, `cluster`, `thyra`, `node`
and `lab`), and `just thyra` lists what is in one. They live in `just/`.

Secure Boot with keys of your own is optional: see [docs/secure-boot.md](docs/secure-boot.md).

1. Edit `talos/cluster.yaml`: the cluster's name, Talos version and schematic. `just talos
   schematic` registers the schematic with the Image Factory.
2. `just cluster init` makes the cluster's secrets bundle in `.secrets/`.
3. `just thyra init`, then put a Cloudflare token (Zone:DNS:Edit, ideally on a spare zone
   that `_acme-challenge.thyra.example.com` is a CNAME to) and the ACME email in
   `.secrets/thyra.env`, and set `THYRA_REPO` there to the repository with your cluster's
   `talos/` folder. Thyra fetches it from a container, so give an `https://` URL. For a
   private repository add `THYRA_REPO_TOKEN`, a read-only access token (it is only ever
   sent over https). Or use a private CA instead: `THYRA_TLS=files` there and
   `just thyra ca` (see Certificates below). Set the web login password with `just thyra password`.
4. Put your SSH signing key in `~/.config/thyra/allowed_signers` as
   `you@example.com namespaces="git" ssh-ed25519 AAAA…`, and sign your commits with it.
5. Point `THYRA_DOMAIN` (in `.secrets/thyra.env`, e.g. `thyra.example.com`) at
   the laptop's address on the nodes' network, and let the nodes reach port 8443. A local DNS
   record is enough, since the certificate only needs the public DNS-01 challenge. With a
   private CA, `THYRA_DOMAIN` may be the laptop's IP. Boot ISOs carry the address, and
   `just node iso` refuses until Thyra's settings and certificate fit it.
6. `just thyra image` builds the image (or use a published `thyra/v*` tag), and
   `just thyra local` runs it. Its state stays in `~/.local/state/thyra`.
7. Build and flash each machine's boot medium (`just node iso`, `just node flash`), add a `Machine` for it in `talos/machines/` with its
   address and token hash, commit, and `just thyra unlock`. `just thyra machines` shows each machine
   that asked, with the address it was seen from. That is the machine's own address when
   nothing sits in between. `just thyra local` runs on the host's network on Linux for
   that reason; on macOS, where containers live in a VM, it shows the VM's gateway
   instead, as it would behind a proxy or a load balancer. Then take the address from
   the machine's console or your DHCP server's leases, by the MAC that Thyra shows.
8. Once the first control plane is installed, `just cluster bootstrap`.
9. `just cluster talosconfig` and `just cluster kubeconfig` write your own access to
   `.secrets/`, for `talosctl` and `kubectl`. Like Thyra's, the certificates are minted
   from the secrets bundle and can't be revoked, so they expire: after 12 hours unless
   you ask for longer (a week at most). Run the recipe again for a new one.

### Certificates: public or private CA

Nodes fetch their configs from Thyra over HTTPS, so they have to trust its certificate.
There are two ways, and the first is preferred:

- **Public (`THYRA_TLS=acme`, the default).** Thyra gets a Let's Encrypt certificate
  through a DNS-01 challenge at Cloudflare. Nodes trust it out of the box, nothing has
  to be built into their ISOs, and nothing needs renewing by hand.
- **Private CA (`THYRA_TLS=files`).** For when there is no public domain or DNS API, or
  you'd rather not depend on one. `just thyra ca [names...]` makes a CA in
  `.secrets/thyra-ca/` once, and a certificate for Thyra that it signs. It works for
  the whole lifecycle, not only testing:
  - `just thyra local` serves that certificate, and needs no Cloudflare token or ACME email.
  - The CLI trusts the CA through `THYRA_CA_CERT` (`--ca-cert`), set by the recipes, not
    through the system's trust store.
  - `just node iso` adds a `talos.config.early` kernel argument that carries the CA as a
    `TrustedRootsConfig`. Talos loads it before it fetches `talos.config`, so the node
    trusts Thyra from its first boot. The CA certificate is public, so this is safe.
  - `just thyra cluster-secret` puts the certificate in the cluster Thyra's Secret, so it
    keeps serving the same one after the handover, and `just thyra handover` checks it
    against the CA.

  Name every address Thyra is reached at, for example
  `just thyra ca thyra.example.com 192.0.2.5 192.0.2.20`: the domain, the laptop's
  IP and the cluster's LoadBalancer IP. The server certificate lasts 397 days. Run
  `just thyra ca` again to renew it (the CA stays), then `just thyra cluster-secret`.
  Thyra reloads the files every hour, so no restart is needed. The CA lasts ten years.
  Keep `ca.key` with the cluster's secrets bundle and back it up: whoever holds it can
  mint certificates the nodes accept. A new CA means building the node ISOs again.

Switching from the private CA to Let's Encrypt later only means rebuilding the node ISOs
without it, since an installed node doesn't fetch from Thyra again.

### Secrets

Nothing secret is committed. `.secrets/` holds the cluster's secrets bundle, Thyra's admin
token and env file, and the node tokens. Thyra only ever gets the sha256 of the admin
token, the bcrypt hash of the password, and the sha256 of each node token. Rendered
configs contain the cluster's keys, so `build/` is gitignored too.

### Handover into the cluster

Once the cluster is up and Flux runs, Thyra moves in.

```mermaid
sequenceDiagram
  participant L as Thyra on the laptop
  participant Y as You
  participant F as Flux
  participant C as Thyra in the cluster
  participant D as DNS

  Y->>C: just thyra cluster-secret<br/>(tokens, password hash, allowed_signers)
  F->>C: Helm chart: Deployment, PVC,<br/>LoadBalancer Service, RBAC
  C->>C: own certificate for the same name (DNS-01)
  Y->>L: just thyra handover, to the LB address
  L->>C: PUT /v1/state (applied commit, redacted renders, no secrets)
  L->>L: mark the state handed over: syncs from here are refused
  Y->>D: thyra.example.com → the Service's address
  Y->>C: just thyra unlock
  Note over L,C: every sync, from either, holds the<br/>kube-system/thyra-sync Lease
```

*The handover. Nodes keep asking the same name, so nothing on them changes.*

Thyra is installed with its Helm chart (`charts/thyra`). Each `thyra/v*` release publishes
the chart next to the image, as `oci://ghcr.io/vehagn/thyra/charts/thyra` with the same
version: tag `thyra/v0.1.0` is chart `0.1.0`, which runs image `v0.1.0`. With Flux that is an
`OCIRepository` and a `HelmRelease`. By hand it is

```
helm install thyra oci://ghcr.io/vehagn/thyra/charts/thyra --version 0.1.0 \
  --namespace thyra --set domain=thyra.example.com \
  --set repo.url=https://github.com/example/cluster
```

The values that matter are `domain` and `repo.url` (both required), `persistence.storageClass`,
`service.annotations` (a fixed address for the DNS record) and `rbac.gateRules` (what the
condition gates in `talos/rollout.yaml` read, e.g. Rook's `cephclusters`). See
`charts/thyra/values.yaml`. `just thyra chart` lints and renders it as CI does.

The Secret is made outside git on purpose. A signer list that came from the repository
would let a commit trust itself. For the same reason, Flux should verify commit
signatures with the same keys, since Flux deploys Thyra too.

During the move both Thyras can see the cluster. Every sync, from either one, holds the
`kube-system/thyra-sync` Lease and renews it while it runs, so the two can't roll out at
the same time. Before the cluster has an API there is nothing to hold a lease in, and only
the laptop exists.

## Web page and CLI

Thyra serves a small page at `https://thyra.example.com:8443/` (`just thyra ui`). It
shows the followed commit and its signer, the applied commit, the rollout's state, whether
Thyra holds the bundle (with a **Lock now** button), each machine's planned action and the
gates. Below that are the machines asking for a config, with their state, serial, MAC,
address and token hash.

The login is local to Thyra on purpose. Thyra has to work before there is a cluster, so it
can't depend on an identity provider running in one. You log in as `admin` with the
password from `just thyra password`, and get an HttpOnly, Secure, SameSite=Strict cookie
(`__Host-thyra`) for 12 hours. Sessions live in memory, so a restart logs you out. Five
failed logins lock an address out for 15 minutes. The CLI uses the admin token instead.

### Commands

| Command | What it does |
|---|---|
| `thyra serve` | the server: enrolment, web page, admin API, and following the repository |
| `thyra render <name>… \| --all` | render and validate machine configs |
| `thyra plan` | what the signed head would change |
| `thyra status` | the rollout: state, machine, step and gates |
| `thyra sync --secrets <bundle>` | apply the signed head from here, in the foreground |
| `thyra unlock --secrets <bundle> [--ttl 2h]` / `thyra lock` | lend the bundle to a running Thyra, or take it back |
| `thyra etcd bootstrap --secrets <bundle>` | start etcd, once |
| `thyra etcd snapshot --secrets <bundle>` | save an etcd snapshot |
| `thyra cluster env \| schematic [--id]` | the Cluster's variables as shell assignments, or its schematic |
| `thyra handover --url <other> [--connect host:port]` | move the state folder to another Thyra |
| `thyra talosconfig --secrets <bundle>`, `thyra kubeconfig --secrets <bundle>` | mint your own short-lived access for `talosctl` and `kubectl` |
| `thyra machines`, `approve`, `revoke`, `forget` | the machine table, by hand |
| `thyra hash-password` | bcrypt a password for the web login |

The commands that follow the repository take `--repo`, `--branch`, `--allowed-signers`,
`--state-dir`, `--talosconfig` and `--kubeconfig`, or `THYRA_REPO`, `THYRA_BRANCH` and so
on. The client commands take `--url` and `--token`, or `THYRA_URL` and
`THYRA_ADMIN_TOKEN`. Every one of them has a `just` recipe that fills these in:

```
just thyra plan [--diff]       just thyra unlock [ttl]      just cluster bootstrap
just thyra sync                just thyra lock              just cluster snapshot
just thyra machines            just thyra handover <addr>   just thyra cli <anything>
just cluster talosconfig [ttl] just cluster kubeconfig [ttl]
```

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
  subgraph l2["Lab (CI on changes to thyra/, talos/ or hack/, nightly, by hand)"]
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
| Apple silicon Mac | arm64, QEMU with `hvf` | none (`LAB_SCHEMATIC=plain`), as a schematic may hold x86-only extensions | `brew install qemu siderolabs/tap/talosctl just yq jq go zstd` |
| x86_64 Linux | amd64, QEMU with KVM | the repository's, from `talos/cluster.yaml` (`LAB_SCHEMATIC=repo`) | `/dev/kvm`, QEMU, talosctl, just, yq, jq, go, zstd, passwordless sudo |

`talosctl cluster create` needs sudo on both, for the bridge and the VMs' network. With
`LAB_HOST=<ssh host>`, the lab recipes copy this checkout to that machine and run there,
so a Mac can drive the x86 lab. `.secrets/` and `build/` are not copied.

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
| `sync-signed` | unsigned commits and commits signed by an unknown key are refused. A trusted commit that sets a sysctl plans as an apply, `thyra sync` rolls it out, and every node has the value |
| `gates` | an `http` gate held at 503 blocks the rollout at the first node's `gate_before` with nothing changed, and it finishes in node order once the gate opens. `paused: true` stops a sync until it is lifted |
| `upgrade` | a second schematic plans an upgrade everywhere. `thyra sync` drains, upgrades and uncordons one machine at a time, and each comes back on a new boot with the new kernel argument |
| `handover` | `thyra handover` moves the lab's state to a second `thyra serve`. Syncs from the old state are refused, and the new Thyra, unlocked, rolls out the next commit by itself |

All seven pass on three amd64 VMs in CI, in about ten minutes. `handover` runs last and
leaves the lab's own state untouched, so every scenario can run again on the same lab.

Settings, all from the environment: `LAB_NODES` (4), `LAB_MEMORY` (3GiB), `LAB_CPUS` (2),
`LAB_ARCH`, `LAB_SCHEMATIC` (`repo` or `plain`), `LAB_TLS` (`private-ca` or `off`), `LAB_THYRA_PORT` (18080), and `LAB_CIDR`
(10.5.0.0/24) with `LAB_GATEWAY` (10.5.0.1).

### The walkthrough

`just lab walkthrough` is the other way round from the scenarios: instead of driving
Thyra's binary with settings of its own, it runs the recipes from `just help` in order,
in a scratch copy of this checkout that plays your cluster repository, with Secure Boot
on. It makes the keys, the signed installer (pushed to a registry it starts) and the boot
ISO, runs Thyra in its container, boots VMs that have UEFI firmware in setup mode and a
TPM, commits signed, unlocks, bootstraps and syncs. In the end every node must report
`secureBoot: true`, run the schematic's extension and kernel argument, take a config
change, and upgrade to a second signed installer. It needs Linux with KVM, `swtpm`,
`crane`, `kubectl` and a container engine that can run privileged containers, and CI runs
it next to the lab. `WALK_SECUREBOOT=false` leaves Secure Boot out, and
`just lab walkthrough destroy` removes everything.

## Security notes

What each secret lets its holder do, and what Thyra doesn't protect against:

- **A signing key** decides what the cluster runs. Thyra checks the signature of the
  branch's head commit only, and a head must descend from the last applied commit. So
  anyone who can push to the repository can move the branch to *any* commit a trusted key
  ever signed on top of the applied one, such as an unmerged feature branch. Sign only
  what you would deploy.
- **Removing a key from `allowed_signers` is how you revoke it.** The `valid-before`
  option is checked against the commit's own date, as git does, and whoever holds the key
  chooses that date.
- **The admin token and the web password** are equal: either can approve any config for
  a machine that is waiting to enrol, lock, and replace Thyra's state (the handover).
  Neither can read the secrets bundle or reach an installed machine.
- **The secrets bundle** is the cluster. Certificates minted from it (by a sync, an
  unlock, `just cluster talosconfig`) can't be revoked, only left to expire.
- **A boot medium holds its node's enrolment token**, with Secure Boot too: the token is
  signed, not hidden. Until the node has enrolled, whoever reads the medium can ask for
  its config, cluster keys included, while it is approved. After that Thyra serves that
  uuid nothing without a human.
- `GET /v1/config` is open to the network by design and isn't rate limited. The token is
  256 bits, so guessing isn't the worry; filling the machine table (256 entries, pending
  ones evicted first) is only a nuisance. The web login is limited to five failures per
  address in 15 minutes, which behind a load balancer that hides client addresses is
  shared by everyone. The chart's Service keeps them (`externalTrafficPolicy: Local`).
- An `http` gate fetches a URL from wherever Thyra runs. Gates come from signed commits,
  so that is as trusted as the rest of `talos/`.

## Caveats

- Bootstrap, upgrades and the handover pass in the lab, but haven't been through on real hardware yet.
- Installing Flux Operator through Talos config, and the Flux folders themselves, are not
  here yet.
- Flux applies whatever is on the branch. Until its GitRepository verifies signatures
  too, an unsigned commit could change Thyra's own Deployment.
- The DNS switch at the handover is done by hand.
- Where etcd snapshots go, and how often, is open.
