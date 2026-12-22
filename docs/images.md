# Talos images

## Talos Linux or HeimdallOS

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

## Where Talos images come from

A machine runs two images in its life, and both come from the Cluster's
`spec.talos.schematic`, an Image Factory schematic as the Factory takes it. Thyra works
out its ID itself (`thyra talos schematic --id`); `thyra talos schematic --register`
registers it with the Factory, and `thyra bootstrap` does that for you.

- **The boot ISO** is always built here ([thyra node iso](enrolment.md#the-boot-medium)), for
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
([secure-boot.md](secure-boot.md) has one).

### Signed installers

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

### A private installer

The installer's repository doesn't have to be public. `thyra talos registry-login <host>`
(and `thyra init`, when it asks for the installer) keeps a read-only login for the
machines in `.thyra/registry-auth.yaml`, as Talos `RegistryAuthConfig` documents. Like the
secrets bundle, it never goes into git: Thyra adds it to every machine's config when it
renders with the secrets, and `thyra serve` holds it with the bundle. Talos uses it for
every pull from that registry, the installer at install and at each upgrade included.
For ghcr.io, that is your user name and a classic token with only `read:packages`.

## System extensions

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
configure what it took off. Then commit, and run `thyra sync`. Each machine whose
schematic changed reinstalls, one at a time and drained, as in
[Reinstalls](changes.md#reinstalls-a-new-schematic-or-installer).

## A registry cache: thyra zot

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
