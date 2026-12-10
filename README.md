# homelab-mk3

Bare-metal Talos on four Odroid H5s, provisioned by a coordinator instead of PXE, with
Flux Operator on top. This first cut contains the coordinator only.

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
  coordinator/        the coordinator's documents: install, network, volumes, zot, thyra
    optional/         documents rendered only when asked for (the self-hosted Image Factory)
thyra/                Thyra, the enrolment service (Go): runs on the coordinator now, may move into the cluster
docs/sketches/        untested designs (the in-cluster eMMC writer)
hack/lib.sh           shared helpers the justfile recipes source
hack/lab/             the test lab: Talos VMs that boot like the H5s, with Thyra on this machine
thyra/e2e/            end-to-end scenarios against the lab (build tag e2e)
hack/extension-images.sh  pinned extension image refs for a Talos version (local builds)
.devcontainer/        development container with every tool the recipes need
justfile              everything you run (`just` lists the recipes)
.secrets/             gitignored: Talos secrets bundle, admin token and password hash, Cloudflare token
build/                gitignored: rendered configs and talosconfig
```

Every file under `talos/` is a plain Talos 1.14 document, one concern per file.
`thyra render` turns them into machine configs. It takes the `v1alpha1` document Talos
generates from a secrets bundle (a slim one for the coordinator, with no etcd or
Kubernetes) and merges the documents onto it in order: `common/`, then for a node a
`HostnameConfig` with its name from `machines.yaml`, its role folder and `nodes/<name>/`.
`${UPPER_CASE}` names are filled in from the environment (`talos/versions.env` and
`.secrets/coordinator.env`), and a missing one is an error. Talos's own `${uuid}`-style
placeholders are lower case and left alone. The same code will render configs inside
Thyra when it reconciles the cluster, so what you render locally is what Thyra applies.

```
just render h5-01        # build/cluster/h5-01.yaml (no name: every machine)
just render-check        # every config, with throwaway secrets, as CI does
```

## The coordinator

Plain Talos, no Kubernetes, no etcd. It runs two Talos containers (`ContainerConfig`):

- **zot** on port 5000: an on-demand pull-through mirror for docker.io, ghcr.io,
  registry.k8s.io, quay.io and factory.talos.dev, stored on a 150 GiB partition of the
  system disk.
- **Thyra**, the enrolment service, on port 8443 (HTTPS, Let's Encrypt via Cloudflare
  DNS-01): machines booted from their eMMC ask it for a config, and get one only after
  you approve them. The name is the Greek θύρα, "door", and also the name of a
  tenth-century Danish queen.
- **Image Factory** on port 8080, optional (`IMAGE_FACTORY=true`): see
  [Where Talos images come from](#where-talos-images-come-from).

It installs to the Kingston DC2000B and leaves the eMMC and the Micron 7450 alone, so
the Micron is still raw for Ceph when this H5 joins the cluster.

### Bring-up

You need Go, `talosctl` 1.14, `just`, `jq`, `curl`, `openssl`, `perl` and `podman` (or
`CONTAINER_CLI=docker`). Local image builds also need `crane` and `yq`. Or open the repo in
the devcontainer (`.devcontainer/`), which has all of them pinned and checksummed. It runs
privileged so the Talos imager can run inside it. `node-iso-flash` and `thyra-ui` need
macOS and a browser, so run those two on the Mac itself.

1. `just talos-schematic` and put the ID in `talos/versions.env`.
2. Fill in the TODOs in `talos/coordinator/network.yaml` (onboard port MAC, address,
   gateway) and `talos/coordinator/thyra.yaml` (domain, ACME email). `coordinator_ip`
   in `justfile` must match.
3. Publish the Thyra image: push the repo to GitHub and tag `thyra/v0.1.0`; CI
   builds it for amd64 and arm64 and pushes it to ghcr.io. Pin the digest in
   `talos/coordinator/thyra.yaml`. (`just thyra-image` builds one locally for testing.)
4. Point `thyra.stonegarden.dev` at the coordinator's address (a local DNS record on the
   UCG Fiber is enough; the certificate only needs the public DNS-01 challenge).
5. `just coordinator-init`, then put a Cloudflare token (Zone:DNS:Edit) in
   `.secrets/coordinator.env`, and set the web login password with `just thyra-password`.
6. Boot the coordinator H5 from a USB stick with the Image Factory ISO for the schematic.
   It comes up in maintenance mode with a DHCP address.
7. `just coordinator-install <that address>`. It installs to the DC2000B, reboots onto
   its static address and starts zot and thyra.
8. `just coordinator-status` and `just thyra-machines` to check.

Day two: `just coordinator-diff`, `coordinator-apply`, `coordinator-upgrade`.

### Secrets

Nothing secret is committed. `.secrets/` holds the Talos secrets bundles (the
coordinator's, and the cluster's from `just cluster-init`), the Thyra admin token and the
Cloudflare token. Losing the coordinator's bundle only means reinstalling the coordinator, since it holds no state worth keeping. The rendered config
does contain the Cloudflare token and the coordinator's Talos CA key, so `build/` is
gitignored too. Where `.secrets/` lives long-term follows the secrets decision for the
cluster.

## Enrolment flow

A node's eMMC holds the Talos ISO with one kernel argument:

```
talos.config=https://thyra.stonegarden.dev:8443/v1/config?uuid=${uuid}&serial=${serial}&mac=${mac}&token=<per-node token>
```

1. The node asks; the service records it as pending and answers 503.
2. The web page or `just thyra-machines` shows it with its serial, MAC and source address.
3. You approve: a rendered config is pushed with the sha256 of the node's token and held
   in memory for up to 2 hours (`THYRA_TTL`).
4. On its next ask, with the right token, the node gets the config once. It is then
   deleted from memory.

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

Two independent choices, both off by default.

**Building ISOs and installers locally (`IMAGE_SOURCE=local`).** `just node-iso` normally
starts from the factory's installer for our schematic. With `local` it starts from
Sidero's `installer-base` and adds the extensions itself, taking their pinned refs from
the `ghcr.io/siderolabs/extensions` manifest for the Talos version
(`hack/extension-images.sh`, needs `crane` and `yq`). No Image Factory is involved at
all. `just talos-installer` does the same for the installer image and pushes it to zot as
`10.0.30.10:5000/homelab/talos-installer:<version>`; put that (by digest) in an
`UnattendedInstallConfig` or `talosctl upgrade --image` to install from it.

**Running our own Image Factory (`IMAGE_FACTORY=true`).** Adds Sidero's Image Factory
(v1.8.0) as a third container on the coordinator, on port 8080, from
`talos/coordinator/optional/`. It reads releases and extensions from ghcr.io and keeps
schematics, its cache and the installers it builds in zot. Its cache signing key is made
by `just coordinator-init` and stays in `.secrets/`. Use it by setting
`TALOS_FACTORY=10.0.30.10:8080` for `just talos-schematic` and `just node-iso`, and for
nodes, as `10.0.30.10:8080/metal-installer/<schematic>:<version>` in their install config
(it is plain HTTP, so nodes need a `RegistryMirrorConfig` with an `http://` endpoint for
it). The coordinator itself keeps installing from factory.talos.dev or the local
installer, since it can't depend on a service it runs.

Which to use: local builds cover everything this setup needs, with fewer moving parts.
The factory is worth it if you want its web UI, or want other machines (a laptop, a test
VM) to fetch images from it by schematic the way they would from factory.talos.dev.

### Web page and CLI

The service serves a small page at `https://thyra.stonegarden.dev:8443/` (`just thyra-ui`).
You log in as `admin` with the password set by `just thyra-password`. The page lists
every machine with its state, serial, MAC, address and token hash, refreshing every 5
seconds. From there you can revoke a waiting config, forget a machine, or copy the
approve command.

The login is local to Thyra on purpose. The identity provider (Kanidm) will run in the
cluster, and Thyra has to work before there is a cluster, so it can't depend on one; OIDC
can be added as a second option later. The coordinator only gets a bcrypt hash of the
password. A login gives an HttpOnly, Secure, SameSite=Strict cookie (`__Host-thyra`) for
12 hours (`THYRA_SESSION_TTL`). Sessions live in memory, so restarting Thyra logs you out.
Five failed logins from one address lock that address out for 15 minutes, and changes made
with a session must come from the page itself. The CLI keeps using the admin token.

There is deliberately no Approve button. Approving means rendering a config, which needs
the cluster's secrets, and those stay on your workstation, never on the coordinator. It
also keeps git the record: you add the machine to `talos/machines.yaml`, then approve.

The same binary is the CLI (`thyra help`), wrapped by just:

```
just thyra-machines
just thyra-approve <uuid> <config.yaml> <token-sha256> [ttl]
just thyra-revoke <uuid>
just thyra-forget <uuid>
just thyra <any thyra subcommand>
```

### Following the repository

Thyra follows a branch of this repository and acts only on commits signed with a key you
trust. For now it plans and reports; applying comes with `thyra sync`.

- **Signatures:** the branch head must carry an SSH signature (`git config gpg.format ssh`,
  `commit.gpgsign true`) from a key in the allowed_signers file you give Thyra
  (`--allowed-signers`, the format of git's `gpg.ssh.allowedSignersFile`, namespace
  `git`). The file is never read from the repo, so a commit can't add its own key. An
  unsigned head, an unknown key, or a branch that no longer contains the last applied
  commit (a force-push) is refused, and the reason is shown.
- **Plans without secrets:** every machine is rendered with a throwaway bundle kept in the
  state folder (`plan-secrets.yaml`) and compared with the render stored at the last sync.
  The diff shows every change to the documents but no real key. Whether a change needs a
  reboot is only known at sync, from the Talos API's dry-run.
- **Gates:** `talos/rollout.yaml` lists what must be healthy before and after each node:
  `etcd` (Talos API, `os:reader` is enough), `nodes` (all Ready), `condition` (any
  Kubernetes object's field by JSONPath, e.g. `CephCluster` `.status.ceph.health` equal to
  `HEALTH_OK`) and `http`. Without the file: `etcd` and `nodes`. `paused: true` holds
  every apply.
- **State:** `--state-dir` keeps the last applied commit, the redacted renders, the
  rollout's progress and a bare clone. No secrets. Losing it means the next sync starts
  from the live configs.
- **Addresses:** a machine's `address` in `machines.yaml` is where Thyra reaches its Talos
  API, for the gates now and for syncs later.

```
thyra plan   --repo . --allowed-signers ~/.config/thyra/allowed_signers --state-dir build/state [--diff] [--output json]
thyra status --repo . --allowed-signers ... --state-dir build/state --talosconfig build/reader.talosconfig [--output json]
thyra status --url https://thyra.stonegarden.dev:8443      # from a running Thyra: GET /v1/rollout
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
| `bootstrap` | etcd bootstraps on lab-01; `talosctl health` passes and etcd has one member per VM |
| `sync-signed` | `thyra plan` refuses unsigned commits and commits signed by an unknown key; a trusted commit that sets a sysctl plans as an apply, `thyra sync` rolls it out, and every node has the value. Skips itself until Thyra has `plan` |

`talosctl bootstrap` stands in for Thyra until Thyra bootstraps the cluster itself. Rollouts
with reboots, gates, upgrades and the handover into the cluster join as Thyra gains them.

Settings, all from the environment: `LAB_NODES` (4), `LAB_MEMORY` (3GiB), `LAB_CPUS` (2),
`LAB_ARCH`, `LAB_SCHEMATIC` (`h5` or `plain`), `LAB_THYRA_PORT` (18080), `LAB_CIDR`
(10.5.0.0/24) with `LAB_GATEWAY` (10.5.0.1).

## Talos 1.14 findings

- **ContainerConfig works with plain `talosctl`.** It is an ordinary machine config
  document; nothing in the source refers to Omni. Containers run in containerd's
  `taloscontainers` namespace and show up with `talosctl get containerstatus` and
  `talosctl logs --namespace taloscontainers <name>`.
- **A `v1alpha1` document is still required.** `CompleteForBoot()` returns false without
  one ("for now, v1alpha1 config is required"), and CRI, which runs the containers, only
  starts once it exists. For the coordinator it shrinks to machine type, Talos API CA and
  trustd token, with `cluster: {}`.
- **Machine type is `controlplane`.** A worker has no CA key and asks a control plane's
  trustd for its API certificate, which a lone machine doesn't have. Etcd only starts when
  an etcd CA is configured, and there is none.
- `talosctl gen config --skip-k8s-etcd` produces exactly this. The flag is hidden and
  marked experimental.

## Handover: the coordinator becomes node four

The coordinator role is two containers and two DNS names, not a machine. Nodes only know
`thyra.stonegarden.dev` (in their eMMC ISO) and the registry mirror address (in
`RegistryMirrorConfig`). Moving the role means starting the containers somewhere else and
repointing those names; nothing on the nodes changes. The H5 then wipes its DC2000B,
boots its eMMC with a node ISO and enrols like the others. Its Micron was never touched.

Where the role moves is still open (see below).
