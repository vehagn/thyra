# Secure Boot

Secure Boot makes a machine's firmware boot only images signed with keys it trusts. With
Talos this means a Unified Kernel Image (UKI): the kernel, the initramfs and the kernel
command line in one file, signed as a whole. Thyra's recipes can sign every boot image
and installer with keys of your own. It is optional and off by default
(`SECUREBOOT=false` in `talos/versions.env`), and nothing here is specific to one kind of
hardware.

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
| Boot ISO (`just node iso`) | `iso`, token added as a kernel argument | `secureboot-iso`, token in the signed UKI command line |
| Installer | Image Factory's, for `SCHEMATIC_ID` | Ours, signed: `just talos installer` pushes it to `TALOS_INSTALLER` |
| Upgrades | Thyra upgrades from the Factory installer | Thyra upgrades from `TALOS_INSTALLER:<version>`, which must be pushed first |
| Keys | none | `.secrets/secureboot/`, kept with the secrets bundle |

Every machine installs from `TALOS_INSTALLER_IMAGE` (`talos/common/install.yaml`), which
Thyra makes from `TALOS_INSTALLER` and `TALOS_VERSION`. The same image is used for
upgrades, so installs and upgrades always match.

## Turning it on

1. Make the keys once with `just talos keys`. They go in `.secrets/secureboot`:
   `uki-signing-key.pem` and `uki-signing-cert.pem` sign the images,
   `pcr-signing-key.pem` signs the TPM policy. Back them up with the secrets bundle.
   Machines that enrolled them won't boot images signed with new ones, and a disk sealed
   to the TPM only opens with them.
2. In `talos/versions.env`, set `SECUREBOOT=true` and set `TALOS_INSTALLER` to a repository
   the machines can pull from without credentials. This is e.g.
   `ghcr.io/<you>/talos-installer` (public), or later the cluster's zot. The installer
   holds no secrets: only the public certificate.
3. Run `just talos installer`. It builds the signed installer from installer-base and
   the extensions in `talos/schematic.yaml`, and pushes it as
   `TALOS_INSTALLER:TALOS_VERSION`. It needs `crane` and `yq`, so `just in talos installer`
   works too, and `crane auth login ghcr.io` comes first for ghcr.io.
4. Commit `versions.env` signed and push.
5. Run `just node iso <name>` and `just node flash <name> <disk>` for each node. The ISO
   now enrols our keys when it boots.

`SECUREBOOT_MS_CERTS=true` adds Microsoft's UEFI certificates to the keys the ISO
enrols. You only need it for hardware whose option ROMs (e.g. a discrete GPU or a NIC
with its own boot ROM) are signed by Microsoft, and it lets Microsoft-signed media boot
too. `SECUREBOOT_ENROLL_KEYS` decides how systemd-boot enrols. The default is `force`:
it enrols on its own when the firmware is in setup mode. `manual` adds a menu entry
instead.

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
built with `SECUREBOOT=false` no longer boots on that machine. To undo it, put the
firmware back in setup mode, or restore its factory keys.

## Disk encryption with the TPM

With Secure Boot in place, Talos can seal the disk encryption keys in the TPM. They
unseal only when the machine boots our signed images. Talos binds them to PCR 7 (the
Secure Boot state and keys), and to the PCR policy signed with `pcr-signing-key.pem`,
which upgrades keep. This is the document to add, e.g. as
`talos/common/encryption.yaml`:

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

Thyra upgrades a machine to `TALOS_INSTALLER:<TALOS_VERSION>`. With Secure Boot that
image is ours, so it must exist before `TALOS_VERSION` changes in git. When Renovate (or
you) bumps the version, run `just talos installer` with the new version first, then merge.
Boot ISOs only need rebuilding for a new minor version, or to re-enrol a node.

## Not verified yet

The pieces come from the Talos 1.14.7 imager and talosctl sources: the `secureboot-iso`
and `secureboot-installer` outputs, the keys in `/secureboot`, `--secureboot-enroll-keys`,
and the database built from the signing certificate. None of it has run on real hardware
or in the lab yet.
