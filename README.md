# homelab-mk3

Bare-metal Talos on four Odroid H5s, all of them cluster nodes, enrolled and kept in
line with git by Thyra instead of PXE, with Flux Operator on top. Thyra runs on a laptop
to bootstrap the cluster and moves into the cluster afterwards.

## Layout

```
talos/
  versions.env        Talos version and Image Factory schematic ID
  schematic.yaml      system extensions for every H5
  cluster.yaml        the cluster's name, endpoint and Kubernetes version
  machines.yaml       inventory of approved machines (no secrets)
  common/             documents every machine gets
  controlplane/       documents for control-plane nodes (empty for now)
  worker/             documents for worker nodes (empty for now)
  nodes/<name>/       per-node documents (empty for now)
  rollout.yaml        optional: rollout gates, drain and pause (see Following the repository)
thyra/                Thyra (Go): enrols machines and follows this repo; laptop first, then in the cluster
deploy/thyra/         Thyra in the cluster, for Flux (the handover)
docs/sketches/        untested designs (the in-cluster eMMC writer)
hack/lib.sh           shared helpers the justfile recipes source
hack/lab/             the test lab: Talos VMs that boot like the H5s, with Thyra on this machine
thyra/e2e/            end-to-end scenarios against the lab (build tag e2e)
hack/extension-images.sh  pinned extension image refs for a Talos version (local builds)
.devcontainer/        development container with every tool the recipes need
justfile              everything you run (`just` lists the recipes)
.secrets/             gitignored: the cluster's Talos secrets bundle, Thyra's admin token, password hash and Cloudflare token
build/                gitignored: rendered configs and talosconfig
```

Every file under `talos/` is a plain Talos 1.14 document, one concern per file.
`thyra render` turns them into machine configs. It takes the `v1alpha1` document Talos
generates from a secrets bundle and merges the documents onto it in order: `common/`, a
`HostnameConfig` with the machine's name from `machines.yaml`, its role folder and
`nodes/<name>/`. `${UPPER_CASE}` names are filled in from `talos/versions.env`, and a
missing one is an error. Talos's own `${uuid}`-style
placeholders are lower case and left alone. Thyra renders with the same code when it
reconciles the cluster, so what you render locally is what Thyra applies.

```
just render h5-01        # build/cluster/h5-01.yaml (no name: every machine)
just render-check        # every config, with throwaway secrets, as CI does (one sample
                         # machine per role while machines.yaml is empty)
```

## Running Thyra

Thyra is one binary, run in a container. It serves the enrolment endpoint, the web page and
the admin API on port 8443 (HTTPS, Let's Encrypt via Cloudflare DNS-01), and follows this
repository. The name is the Greek θύρα, "door", and also the name of a tenth-century
Danish queen.

There is no separate coordinator machine. For the bootstrap, Thyra runs on your laptop
(`just thyra-local`); once the cluster is healthy, Flux deploys it into the cluster and it
takes over (phase 5 of the reconciler design). Nodes only know the name
`thyra.stonegarden.dev`, in their eMMC ISO, so the move is a DNS change and nothing on the
nodes changes. The registry mirror (zot) and, if wanted, a self-hosted Image Factory run
in the cluster too, deployed by Flux.

### Bring-up

You need Go, `talosctl` 1.14, `just`, `jq`, `curl`, `openssl`, `perl` and `podman` (or
`CONTAINER_CLI=docker`). Local image builds also need `crane` and `yq`. Or open the repo in
the devcontainer (`.devcontainer/`), which has all of them pinned and checksummed. It runs
privileged so the Talos imager can run inside it. `node-iso-flash` and `thyra-ui` need
macOS and a browser, so run those two on the Mac itself.

1. `just talos-schematic` and put the ID in `talos/versions.env`.
2. `just cluster-init` makes the cluster's Talos secrets bundle in `.secrets/`.
3. `just thyra-init`, then put a Cloudflare token (Zone:DNS:Edit, ideally on a spare zone
   that `_acme-challenge.thyra.stonegarden.dev` is CNAMEd to) and the ACME email in
   `.secrets/thyra.env`, and set the web login password with `just thyra-password`.
4. Put your SSH signing key in `~/.config/thyra/allowed_signers` as
   `you@example.com namespaces="git" ssh-ed25519 AAAA…`, and sign commits with it
   (`git config gpg.format ssh`, `user.signingkey`, `commit.gpgsign true`).
5. Point `thyra.stonegarden.dev` at the laptop's address on the node VLAN (a local DNS
   record on the UCG Fiber is enough; the certificate only needs the public DNS-01
   challenge), and let the nodes reach port 8443.
6. `just thyra-image` builds the image (or use a published `thyra/v*` tag from ghcr.io),
   then `just thyra-local` runs it. Its state stays in `~/.local/state/thyra`.
7. Build and flash each node's eMMC (below), power it on, and enrol it.

### Secrets

Nothing secret is committed. `.secrets/` holds the cluster's Talos secrets bundle, the
Thyra admin token and env file, and the node tokens. Thyra gets only the sha256 of the
admin token and the bcrypt hash of the password. Rendered configs contain the cluster's
keys, so `build/` is gitignored too. Where `.secrets/` lives long-term follows the secrets
decision for the cluster.

### Handover: from the laptop into the cluster

Once the cluster is up (`just cluster-bootstrap`, a sync, and Flux), Thyra moves in:

1. `just thyra-cluster-secret` creates the Secret `thyra/thyra` from `.secrets/thyra.env`
   and your `allowed_signers`. It is made outside git on purpose: a signer list that came
   from the repository would let a commit trust itself.
2. Flux applies `deploy/thyra/` (a Deployment, a PVC for the state and certificate, a
   LoadBalancer Service, and RBAC to read health, drain nodes and hold the sync lease).
   It gets its own certificate for the same name through DNS-01.
3. `just thyra-handover <lb-address>:8443` sends the laptop's state folder (the applied
   commit and redacted renders; no secrets) to it, and marks the laptop's folder handed
   over, so syncs from the laptop are refused from then on.
4. Point `thyra.stonegarden.dev` at the Service's address, stop `just thyra-local`, and
   lend the bundle to the cluster's Thyra with `just thyra-unlock` when there is something
   to sync.

During the move both Thyras can see the cluster. Every sync, from either one, holds the
`kube-system/thyra-sync` Lease, so they can't roll out at the same time.

## Enrolment flow

A node's eMMC holds the Talos ISO with one kernel argument:

```
talos.config=https://thyra.stonegarden.dev:8443/v1/config?uuid=${uuid}&serial=${serial}&mac=${mac}&token=<per-node token>
```

1. The node asks; the service records it as pending and answers 503.
2. The web page or `just thyra-machines` shows it with its serial, MAC and source address.
3. It is approved, in one of two ways. Either Thyra holds the lent secrets bundle
   (`just thyra-unlock`) and the node is in `talos/machines.yaml` with its `tokenSha256`:
   Thyra renders its config and approves it by itself until the lend ends. Or you render
   and push the config yourself (`just thyra-approve`), with the sha256 of the node's
   token, held in memory for up to 2 hours (`THYRA_TTL`).
4. On its next ask, with the right token, the node gets the config once. It is then
   deleted from memory. A node that asks again after that is never approved by itself:
   that is a reinstall, or another machine with its uuid, and a human looks first.

### The bootstrap image on the eMMC

Each node's eMMC holds a Talos ISO built for that node: our schematic plus one kernel
argument pointing at Thyra with the node's token.

```
just node-token h5-01        # once; prints the tokenSha256 for talos/machines.yaml
just node-iso h5-01          # build/iso/h5-01-<version>.iso, built locally with the imager
just node-iso-flash h5-01 disk4
```

The ISO is built on your machine with the Talos imager rather than by Image Factory, so the
token never leaves it. The factory installer image is the base, so our extensions are in.

**When it needs updating: rarely.** The ISO only runs until a node has its config. What
gets installed on the DC2000B is the installer image named in the served config
(`UnattendedInstallConfig`), and the installed system is upgraded with `talosctl upgrade`,
never from the eMMC. Rebuild and reflash only when:

- the served config uses documents or fields the ISO's Talos version doesn't know. The
  ISO validates the config before installing, so keep it on the same minor version as the
  configs (1.14 now). A patch release doesn't matter;
- the node's token is rotated, or Thyra's address changes;
- the ISO lacks a driver the node needs to reach Thyra (the NIC, in practice).

**How to write it:**

- **Before the cluster exists, or as a fallback:** take the eMMC module out and write it
  from this Mac with an eMMC-to-USB adapter (`just node-iso-flash`). Talos has no shell,
  so there's no `dd` on the node itself.
- **Once the cluster runs:** a privileged Job on the node writes it, sketched in
  [docs/sketches/emmc-flash-job.yaml](docs/sketches/emmc-flash-job.yaml). Talos runs from
  the DC2000B and leaves the eMMC alone, so the node stays up. The Job is pinned to the
  node with `nodeName`, builds the ISO in an init container with the node's token from a
  Secret, finds the eMMC by its `/dev/disk/by-id` name rather than guessing
  `/dev/mmcblkN`, and refuses unless it is a whole mmc disk of the expected size that
  nothing holds or mounts. It writes with `conv=fsync` and reads the ISO's length back
  with `cmp`. It starts in `DRY_RUN`. Untested: it needs the cluster, and three things to
  check in the lab are listed at the top of the file.

### Where Talos images come from

**From Image Factory (the default).** `just node-iso` starts from the factory's installer
for our schematic. `TALOS_FACTORY=host:port` points the recipes at a self-hosted Image
Factory instead (plain HTTP); that would run in the cluster.

**Built locally (`IMAGE_SOURCE=local`).** `just node-iso` starts from Sidero's
`installer-base` and adds the extensions itself, taking their pinned refs from the
`ghcr.io/siderolabs/extensions` manifest for the Talos version
(`hack/extension-images.sh`, needs `crane` and `yq`). No Image Factory is involved at
all. `just talos-installer` does the same for the installer image and pushes it to
`TALOS_REGISTRY` (for example the cluster's zot); put that (by digest) in an
`UnattendedInstallConfig` or `talosctl upgrade --image` to install from it.

### Web page and CLI

The service serves a small page at `https://thyra.stonegarden.dev:8443/` (`just thyra-ui`).
You log in as `admin` with the password set by `just thyra-password`. The page lists
every machine with its state, serial, MAC, address and token hash, refreshing every 5
seconds. From there you can revoke a waiting config, forget a machine, or copy the
approve command.

The login is local to Thyra on purpose. The identity provider (Kanidm) will run in the
cluster, and Thyra has to work before there is a cluster, so it can't depend on one; OIDC
can be added as a second option later. Thyra only gets a bcrypt hash of the
password. A login gives an HttpOnly, Secure, SameSite=Strict cookie (`__Host-thyra`) for
12 hours (`THYRA_SESSION_TTL`). Sessions live in memory, so restarting Thyra logs you out.
Five failed logins from one address lock that address out for 15 minutes, and changes made
with a session must come from the page itself. The CLI keeps using the admin token.

There is deliberately no Approve button. Approving means rendering a config, which needs
the cluster's secrets, and those stay on your workstation unless you lend them. Git is the
record: a machine listed in `talos/machines.yaml` is approved while Thyra is unlocked.

The same binary is the CLI (`thyra help`), wrapped by just:

```
just thyra-machines
just thyra-approve <uuid> <config.yaml> <token-sha256> [ttl]
just thyra-revoke <uuid>
just thyra-forget <uuid>
just thyra-unlock [ttl]      # lend the secrets bundle (default 2h, at most THYRA_MAX_TTL)
just thyra-lock              # take it back now
just thyra <any thyra subcommand>
```

### Following the repository

Thyra follows a branch of this repository and acts only on commits signed with a key you
trust. `thyra plan` shows what the signed head would change; `thyra sync` applies it.

- **Signatures:** the branch head must carry an SSH signature (`git config gpg.format ssh`,
  `commit.gpgsign true`) from a key in the allowed_signers file you give Thyra
  (`--allowed-signers`, the format of git's `gpg.ssh.allowedSignersFile`, namespace
  `git`). The file is never read from the repo, so a commit can't add its own key. An
  unsigned head, an unknown key, or a branch that no longer contains the last applied
  commit (a force-push) is refused, and the reason is shown.
- **Plans without secrets:** every machine is rendered with a throwaway bundle kept in the
  state folder (`plan-secrets.yaml`) and compared with the render stored at the last sync.
  The diff shows every change to the documents but no real key. Whether a machine's live
  config really differs is known at sync, from the Talos API's dry-run.
- **Gates:** `talos/rollout.yaml` lists what must be healthy before and after each node:
  `etcd` (Talos API, `os:reader` is enough), `nodes` (all Ready), `condition` (any
  Kubernetes object's field by JSONPath, e.g. `CephCluster` `.status.ceph.health` equal to
  `HEALTH_OK`) and `http`. Without the file: `etcd` and `nodes`. `paused: true` holds
  every apply.
- **State:** `--state-dir` keeps the last applied commit, the redacted renders, the
  rollout's progress and a bare clone. No secrets. Losing it means the next sync starts
  from the live configs.
- **Addresses:** a machine's `address` in `machines.yaml` is where Thyra reaches its Talos
  API, for the gates and for syncs.
- **Sync:** `thyra sync --secrets <bundle>` borrows the cluster's secrets bundle while it
  runs. It mints a two-hour `os:admin` Talos certificate and a `system:masters` Kubernetes
  one from it, in memory only, and keeps neither. Then, one machine at a time, it asks
  Talos for a dry-run; a machine whose live config already matches is left alone, any
  other waits for the gates, gets its config, and must pass the gates again before the
  next one starts. The first failure stops the rollout and leaves the last applied commit
  where it was; the next sync starts over and skips what already matches. Progress goes
  to the state folder, so `thyra status` can follow it from another shell.
- **Unlocked:** a running Thyra does the same by itself while you lend it the bundle
  (`thyra unlock`, `PUT /v1/unlock?ttl=2h`). It keeps the bundle in memory only, until
  the ttl or `thyra lock`. Each signed commit is synced once per lend; after that only
  when there is something to apply or a machine has just fetched its config. A failed
  rollout isn't retried until a new commit or a new unlock. Locked, Thyra only plans:
  changes wait for you.
- **No reboots on apply:** in Talos 1.14 every config change applies live (`AUTO` resolves
  to `NO_REBOOT`, and `REBOOT` is refused on an installed machine), so an apply needs no
  drain.
- **Upgrades:** a new `TALOS_VERSION` or `SCHEMATIC_ID` in `versions.env` plans as
  `upgrade`. The sync waits for the gates, cordons the node and evicts its pods through
  the Eviction API (DaemonSet and static pods stay; PodDisruptionBudgets are respected;
  `drain: false` and `drainTimeout` in `rollout.yaml`), upgrades it to
  `factory.talos.dev/metal-installer/<SCHEMATIC_ID>:<TALOS_VERSION>` (or `TALOS_INSTALLER`
  from `versions.env`, without the tag), waits for a new boot on the new version,
  uncordons, applies the config if it differs, and checks the gates again. Talos itself
  holds an etcd lock and checks etcd health before it upgrades a control plane.
- **Adoption:** a machine Thyra has no record of is adopted at its first sync if it
  answers with the admin certificate, and upgraded if it runs another Talos version. A
  machine that doesn't answer hasn't enrolled; it is skipped and keeps planning as
  `install`.
- **Bootstrap:** `thyra bootstrap` (`just cluster-bootstrap`) starts etcd on the first
  control plane in `machines.yaml`. It asks every control plane for etcd members first
  and stops if one has any, or if one doesn't answer (`--allow-unreachable` when those
  aren't installed yet). Talos also refuses on a machine whose etcd data isn't empty.
- **etcd snapshots:** `thyra etcd-snapshot` (`just etcd-snapshot`) saves a snapshot from
  the first control plane that answers, with a certificate that has only
  `os:etcd:backup`. Where snapshots go, and how often, is still open.

```
thyra plan   --repo . --allowed-signers ~/.config/thyra/allowed_signers --state-dir build/state [--diff] [--output json]
thyra status --repo . --allowed-signers ... --state-dir build/state --talosconfig build/reader.talosconfig [--output json]
thyra status --url https://thyra.stonegarden.dev:8443      # from a running Thyra: GET /v1/rollout
thyra sync   --repo . --allowed-signers ... --state-dir build/state --secrets .secrets/cluster-secrets.yaml [--output json]
```

The server takes the same flags (or `THYRA_REPO`, `THYRA_BRANCH`, `THYRA_ALLOWED_SIGNERS`,
`THYRA_STATE_DIR`, `THYRA_TALOSCONFIG`, `THYRA_KUBECONFIG`, `THYRA_INTERVAL`), fetches
every minute, and serves the latest plan at `GET /v1/plan` and the rollout at
`GET /v1/rollout`, both behind the admin token or a login. go-git reads SHA-1 and SHA-256
repositories, so Thyra needs no git binary.

### Findings

Things learned from the Talos 1.14.7 source that shape this:

- **Talos backs off exponentially** while waiting: gaps of 1, 3, 7, 15, 31, 63 s, then
  about 2, 4, 8, 17, 34 and 68 minutes, and stops after 3 hours (a power cycle starts it
  over). Approve within the first few minutes after power-on, or the node may take half
  an hour to come back for its config. That is why the hold time is 2 hours, not 15 minutes.
- **The maintenance API is not open while it waits.** Talos only starts it after the
  config download fails for good, so an attacker on the VLAN can't push a config to a
  waiting node during that window.
- **Never answer 204.** Talos treats it as an empty, successful config.
- Talos only fills in `uuid`, `serial`, `mac`, `hostname` and `code`. It can't report
  disks or a TPM key on this path.

Rendering a node's config and pushing it in one step comes with the main cluster.

## Test lab

`just lab-up` starts Thyra on this machine and four Talos VMs shaped like the H5s. `just
e2e` then drives Thyra through what happens on bootstrap day. It is the "single-host
virtualisation lab" layer of Dataverket's test environments (their ADR 003), and borrows
from their akkurat-nok-nett workshop: machines boot a fixed ISO, ask an HTTP service what
to do, and install. The [design proposal](https://claude.ai/artifact/5osUuNkrwifQmqENNxSssp)
has the layers and the scenarios still to come.

```
just lab-up              # Thyra on :18080, 4 VMs that boot and wait as pending machines
just lab-status          # the VMs, and what Thyra has seen
just e2e                 # every scenario in order; `just e2e enrol` runs one
just lab-destroy         # stop Thyra, remove the VMs (downloaded ISOs stay in build/lab-cache)
```

The VMs run the host's architecture, so nothing is nested or emulated:

| Host | VMs | Extensions | Needs |
|---|---|---|---|
| Apple silicon Mac | arm64, QEMU with `hvf` | none (`LAB_SCHEMATIC=plain`): the H5 ones are x86 only | `brew install qemu siderolabs/tap/talosctl just yq jq go` |
| x86_64 Linux | amd64, QEMU with KVM | the H5s' own, from `talos/schematic.yaml` | `/dev/kvm`, QEMU, talosctl, just, yq, jq, go, passwordless sudo |

`talosctl cluster create` needs sudo on both, for the bridge or vmnet and the VMs' network.
With `LAB_HOST=<ssh host>`, the lab recipes copy this checkout to that machine and run
there, so a Mac can drive the x86 lab. `.secrets/` and `build/` are not copied.

Each VM has a virtio OS disk, an mmc disk in place of the eMMC, and an NVMe disk in place
of the Ceph drive. They boot an Image Factory ISO whose kernel arguments point `talos.config`
at Thyra on the bridge gateway, `10.5.0.1`, like the eMMC ISO does. One enrolment token
serves every VM, and it goes to Image Factory inside the schematic: it is a lab token,
made fresh by `lab-up`, never a real one. `talosctl` only makes the network and the VMs
(`--skip-injecting-config`); every config comes from Thyra.

The scenarios run in order, each after the one before it:

| Scenario | What it checks |
|---|---|
| `token` | Thyra serves an approved config only for the right token, and only once |
| `enrol` | the VMs show up as pending with the lab's token; after `machines.yaml`, `thyra render` and `thyra approve`, each fetches its config, installs onto its OS disk, comes back with its name, and leaves the eMMC and Ceph disks alone |
| `bootstrap` | `thyra bootstrap` starts etcd on lab-01, and a second run leaves it alone; `talosctl health` passes and etcd has one member per VM |
| `sync-signed` | `thyra plan` refuses unsigned commits and commits signed by an unknown key; a trusted commit that sets a sysctl plans as an apply, `thyra sync` rolls it out, and every node has the value |
| `gates` | A commit adds an `http` gate the test holds at 503: the rollout blocks at the first node's `gate_before` with no node changed, then finishes in node order once the gate opens. `paused: true` in `rollout.yaml` stops a sync from changing anything until it is lifted |
| `upgrade` | `versions.env` gets a second schematic (the lab's plus `thyra.lab=upgraded`): every machine plans an upgrade, `thyra sync` drains, upgrades and uncordons them one at a time, and each comes back on a new boot with the argument in `/proc/cmdline` |
| `handover` | `thyra handover` moves a copy of the lab's state to a second `thyra serve` (standing in for the in-cluster Thyra). Syncs from the old state are refused; lent the bundle with `thyra unlock`, the new Thyra rolls out the next commit by itself |

`handover` runs last: its new Thyra stops with the test, and the lab's own state is untouched,
so every scenario can run again on the same lab.

Settings, all from the environment: `LAB_NODES` (4), `LAB_MEMORY` (3GiB), `LAB_CPUS` (2),
`LAB_ARCH`, `LAB_SCHEMATIC` (`h5` or `plain`), `LAB_THYRA_PORT` (18080), `LAB_CIDR`
(10.5.0.0/24) with `LAB_GATEWAY` (10.5.0.1).

## Talos 1.14 findings

From the earlier design, where Thyra and zot ran as Talos containers on a separate
coordinator H5. Kept because they still hold if a Talos-only box is ever wanted again.

- **ContainerConfig works with plain `talosctl`.** It is an ordinary machine config
  document; nothing in the source refers to Omni. Containers run in containerd's
  `taloscontainers` namespace and show up with `talosctl get containerstatus` and
  `talosctl logs --namespace taloscontainers <name>`.
- **A `v1alpha1` document is still required.** `CompleteForBoot()` returns false without
  one ("for now, v1alpha1 config is required"), and CRI, which runs the containers, only
  starts once it exists. For a container-only machine it shrinks to machine type, Talos API CA and
  trustd token, with `cluster: {}`.
- **Machine type is `controlplane`.** A worker has no CA key and asks a control plane's
  trustd for its API certificate, which a lone machine doesn't have. Etcd only starts when
  an etcd CA is configured, and there is none.
- `talosctl gen config --skip-k8s-etcd` produces exactly this. The flag is hidden and
  marked experimental.
