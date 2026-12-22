# Secure Boot

Secure Boot makes a machine's firmware boot only images signed with keys it trusts. With
Talos this means a Unified Kernel Image (UKI): the kernel, the initramfs and the kernel
command line in one file, signed as a whole. Thyra's recipes can sign every boot image
and installer with keys of your own. It is optional and off by default
(`secureBoot: false` in the Cluster's `spec.talos`), and nothing here is specific to one kind of
hardware, nor to one distribution: HeimdallOS's imager signs with your keys the same way.

## Why our own keys

The Image Factory offers Secure Boot images too, signed with Sidero Labs' key. Those
don't fit Thyra. A node's enrolment token is on its boot ISO's kernel command line, and
with Secure Boot the command line is part of what is signed. So nobody can add the token
to a Factory-signed image afterwards, and the Factory never sees a token. Images built
here with our own keys can carry the token, and are signed after it is added.

Our own keys also mean the machines boot nothing signed by anyone else: not a Factory
image, and not a Linux USB stick signed by Microsoft (unless you choose otherwise below).

## What changes

| | Without Secure Boot | With Secure Boot |
|---|---|---|
| Boot ISO (`thyra node iso`) | `iso`, token added as a kernel argument | `secureboot-iso`, token in the signed UKI command line |
| Installer | Image Factory's, for the schematic (HeimdallOS: ours, unsigned) | Ours, signed: `thyra talos installer` pushes it to `spec.talos.installer` |
| Upgrades | tuppr upgrades from the Factory installer (HeimdallOS: ours, pushed first) | tuppr upgrades from `<installer>:<version>`, which must be pushed first |
| Keys | none | `.thyra/secureboot/`, kept with the secrets bundle |

Every machine installs from `TALOS_INSTALLER_IMAGE` (`machineconfig/common/install.yaml`), which
Thyra makes from the Cluster's `spec.talos.installer` and `spec.talos.version`. tuppr
upgrades a machine by swapping the tag of that image for the new version, so installs and
upgrades always come from the same repository.

## Turning it on

For a new cluster, `thyra init --secure-boot --installer <repository>` (or the same flags
on `thyra bootstrap`; with `--zot`, the installer goes to `<zot>/talos/installer` unless
`--installer` says otherwise) does steps 1 and 2, and `thyra bootstrap` does 3 to 5, pushing the
installer when its registry doesn't have it yet. By hand, in your cluster's repository:

1. Make the keys once with `thyra talos keys`. They go in `.thyra/secureboot/`:
   `uki-signing-key.pem` and `uki-signing-cert.pem` sign the images,
   `pcr-signing-key.pem` signs the TPM policy (the same keys `talosctl gen secureboot`
   makes). Back them up with the secrets bundle. Machines that enrolled them won't boot
   images signed with new ones, and a disk sealed to the TPM only opens with them.
2. In `machineconfig/cluster.yaml`, set `secureBoot: true` and set `installer` (both under
   `spec.talos`) to a repository the machines can pull from, in any OCI registry: e.g.
   `ghcr.io/<you>/talos-installer`, Harbor, Docker Hub, or the registry cache thyra runs
   (`<zot>/talos/installer`, see [A registry cache](images.md#a-registry-cache-thyra-zot)). For a private one, keep
   a login for the machines with `thyra talos registry-login <host>`. The installer
   holds no secrets: only the public certificate. A `host:port` registry is taken to
   speak plain HTTP: see [A registry of your own](#a-registry-of-your-own).
3. Run `thyra talos installer`. It builds the signed installer from installer-base and
   the extensions in the Cluster's schematic with the Talos imager, and pushes it as
   `<installer>/<schematic id>:<version>` (and one for each machine with extensions of
   its own), with the credentials in your Docker config
   (`crane auth login ghcr.io` or `docker login` first, for ghcr.io).
4. Commit `cluster.yaml` and push.
5. Run `thyra node iso <name>` and `thyra node flash <name> <disk>` for each node. The ISO
   now enrols our keys when it boots.

Do steps 1 to 3 before a node's first ISO. The order matters: `thyra node iso` refuses
until `spec.talos.installer` is set, but it can't know whether the installer was pushed,
and a node that enrols before it was will fail to install and try again every few minutes.

`SECUREBOOT_MS_CERTS=true` adds Microsoft's UEFI certificates to the keys the ISO
enrols. You only need it for hardware whose option ROMs (e.g. a discrete GPU or a NIC
with its own boot ROM) are signed by Microsoft, and it lets Microsoft-signed media boot
too. `SECUREBOOT_ENROLL_KEYS` decides how systemd-boot enrols. The default is `force`:
it enrols on its own when the firmware is in setup mode. `manual` adds a menu entry
instead.

## A registry of your own

thyra's own zot speaks TLS with the workspace's CA, which the machines trust, and thyra
pushes to it with zot's admin login: nothing below applies to it.

For another registry, `thyra talos installer` pushes over plain HTTP when `spec.talos.installer` (or `--push-to`)
starts with `host:port`. Talos pulls over HTTPS unless told otherwise, so the machines
need this document, e.g. as `machineconfig/common/registry.yaml`, before they enrol:

```yaml
apiVersion: v1alpha1
kind: RegistryMirrorConfig
name: registry.example.com:5000
endpoints:
  - url: http://registry.example.com:5000
```

When your laptop reaches the registry by another name than the machines do, push with
`thyra talos installer --push-to <the laptop's name for it>/talos-installer`, and keep
the machines' name in `spec.talos.installer`.

## In the firmware

The names differ between vendors (on AMI firmware they live under **Security** →
**Secure Boot**), but the steps are the same.

1. If you want TPM disk encryption, make sure the TPM is on (Intel PTT or AMD fTPM).
2. Set **Secure Boot** to **Enabled**, and the mode to **Custom**.
3. Put the firmware in **setup mode**. This means deleting the platform key, often called
   **Reset to Setup Mode** or **Delete All Secure Boot Variables**. Don't restore the
   factory keys afterwards.
4. Save, and boot the node's ISO. systemd-boot enrols our PK, KEK and db and reboots.
   With the platform key in place the firmware leaves setup mode and enforces Secure Boot.
5. Talos boots and waits for Thyra as before. `talosctl get securitystate` on the node
   shows `secureBoot: true` once it is installed.

Only images signed with our keys boot after this. That includes the boot media: an ISO
built without Secure Boot no longer boots on that machine. To undo it, put the
firmware back in setup mode, or restore its factory keys.

## Disk encryption with the TPM

With Secure Boot in place, Talos can seal the disk encryption keys in the TPM. They
unseal only when the machine boots our signed images. Talos binds them to PCR 7 (the
Secure Boot state and keys), and to the PCR policy signed with `pcr-signing-key.pem`,
which upgrades keep. This is the document to add, e.g. as
`machineconfig/common/encryption.yaml`:

```yaml
apiVersion: v1alpha1
kind: VolumeConfig
name: STATE
encryption:
  provider: luks2
  keys:
    - slot: 0
      tpm:
        checkSecurebootStatusOnEnroll: true
---
apiVersion: v1alpha1
kind: VolumeConfig
name: EPHEMERAL
encryption:
  provider: luks2
  keys:
    - slot: 0
      tpm:
        checkSecurebootStatusOnEnroll: true
```

It only takes effect when a volume is created, so add it before a machine installs. A
machine that is already installed needs a reset (wiping STATE and EPHEMERAL) to get it.
`checkSecurebootStatusOnEnroll` stops the install rather than seal keys while Secure
Boot is off. Keep it out of the repo until every machine boots with Secure Boot, since
the documents in `common/` apply to all of them.

## Upgrades

A new Talos version is tuppr's ([Upgrades](changes.md#upgrades)): it upgrades each machine to
`<installer>/<schematic id>:<new version>`, the image in its config with the tag swapped. With Secure
Boot that image is ours, so it must exist before the version changes. When Renovate (or
you) bumps the version, run `thyra talos installer` with the new version first, then merge
the `TalosUpgrade` and `cluster.yaml` together. Boot ISOs only need rebuilding for a new
minor version, or to re-enrol a node.

A change to the schematic (an extension, a kernel argument) is Thyra's: tuppr only moves
versions. It needs a new installer, and a new schematic has a new ID, so its installer is
a new repository (`<installer>/<new id>`) and never hides behind an old tag. Thyra
reinstalls each machine at the version it runs:

```
thyra talos extensions add lldpd   # edits cluster.yaml, builds and pushes the signed installer
git commit -am "feat: add lldpd" && git push
thyra sync             # a reinstall of every machine, one at a time
```

## What has been verified

`just lab walkthrough` runs this whole document in CI on every push, on three amd64 VMs
with UEFI firmware in setup mode and a TPM 2.0 (Talos 1.15.0-rc.0, and HeimdallOS): keys made by
`thyra init --secure-boot`, a signed installer with a system extension pushed to a registry of
our own, a signed boot ISO that enrols the keys, an unattended install, and
`SecurityState` reporting Secure Boot on every machine. It then reinstalls all three from a
second signed installer, one at a time, and checks that Secure Boot is still on. tuppr's
upgrades with an installer of our own are not in the lab yet.

Not verified yet: real hardware (firmware differs in how it reaches setup mode and
whether it accepts the enrolment), arm64, `SECUREBOOT_MS_CERTS=true`, enrolment modes
other than `force`, and the TPM disk encryption snippet above.
