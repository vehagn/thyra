# Secure Boot

With Secure Boot, a machine only starts images that are signed with a key its firmware trusts. Talos supports
this with a Unified Kernel Image (UKI), which is a single signed file with the kernel, the initramfs, and the
kernel arguments.

It's optional and off by default. If you turn it on, we sign the boot ISOs and installers with your own keys.
This works with both Talos Linux and HeimdallOS, and isn't specific to any type of hardware.

## Why our own keys

The Image Factory also has images for Secure Boot, which are signed by Sidero Labs. We can't use those, since
the boot ISO contains a token for each machine as a kernel argument. The arguments are part of what's signed, so
we can't add the token to an image that's already signed.

If we build and sign the images ourselves, we can add the token first. It also means that nobody else gets to
see it.

With your own keys, the machines don't start anything that's signed by others. This includes images from the
Image Factory, as well as e.g. a USB stick with Ubuntu, which is signed by Microsoft.

## What changes

| | Without Secure Boot | With Secure Boot |
|---|---|---|
| Boot ISO | not signed | signed, including the token |
| Installer | from the Image Factory, or your own | your own, signed |
| Upgrades with tuppr | the Image Factory has the new installer, unless you build your own | you have to build and push the new installer first |
| Keys | none | in `.thyra/secureboot/` |

## Turning it on

For a new cluster you can run

```sh
thyra init --secure-boot
```

or say yes when it asks. This creates the keys, and `thyra bootstrap` then builds and pushes the signed
installer, as well as the boot ISOs.

The installer needs a registry that the machines can pull from. If you have a
[registry cache](images.md#a-registry-cache-thyra-zot), it's kept there by default. You can also pick another
one with `--installer <repository>`, e.g. `ghcr.io/<you>/talos-installer`. The installer doesn't contain any
secrets, only the public certificate.

Make sure to have a [backup](backup.md) of the keys. Once a machine trusts them, it won't start images signed
with other ones. If you also encrypt the disks with the TPM, they can only be opened with these keys.

### By hand

If you'd rather do it step by step, we start by creating the keys

```sh
thyra talos keys
```

which are saved in `.thyra/secureboot/`. The `uki-signing-key.pem` signs the images, whereas
`pcr-signing-key.pem` is for [disk encryption](#disk-encryption-with-the-tpm).

Next, set `secureBoot: true` and `installer` under `spec.talos` in `cluster.yaml`. If the registry is private,
also [add a login](images.md#a-private-registry) for the machines.

We can then build the installer and push it by running

```sh
thyra talos installer
```

which uses the logins from Docker or podman on your computer.

Lastly, commit `cluster.yaml`, and create the boot medium for each machine by running

```sh
thyra node iso <name>
thyra node flash <name>
```

Make sure that the installer is pushed before you boot a machine, otherwise it can't be installed.

### Options

These environment variables are used when the boot ISOs are built

| Variable | Used for |
|---|---|
| `SECUREBOOT_ENROLL_KEYS` | how the keys are added to the firmware. The default is `force`, which does it automatically in setup mode. `manual` adds it to the boot menu instead |
| `SECUREBOOT_MS_CERTS=true` | also trusting Microsoft's certificates. You only need this if e.g. a graphics or network card has firmware signed by Microsoft. The machine then also starts other media signed by Microsoft |

## A registry of your own

You can skip this section if you use the zot that Thyra runs, since the machines already trust it.

If `spec.talos.installer` starts with `host:port`, we push to it over plain HTTP. Talos uses HTTPS by default,
so we have to tell the machines about this before they're installed, e.g. in
`machineconfig/common/registry.yaml`

```yaml
apiVersion: v1alpha1
kind: RegistryMirrorConfig
name: registry.example.com:5000
endpoints:
  - url: http://registry.example.com:5000
```

If your computer uses another name for the registry than the machines do, keep the machines' name in
`cluster.yaml`, and push with

```sh
thyra talos installer --push-to <your name for it>/talos-installer
```

## In the firmware

The names of the settings differ between vendors, but the steps are the same. On AMI firmware they're usually
under **Security** and **Secure Boot**.

1. If you want to encrypt the disks with the Trusted Platform Module (TPM), make sure that it's turned on. It's
   often called Intel PTT or AMD fTPM.
2. Set **Secure Boot** to **Enabled**, and the mode to **Custom**.
3. Put the firmware in setup mode by deleting the platform key. This is often called **Reset to Setup Mode** or
   **Delete All Secure Boot Variables**. Don't restore the factory keys afterwards.
4. Save, and start the machine from its boot ISO. It adds your keys to the firmware and restarts, now with
   Secure Boot on.

Talos then starts and asks Thyra for its configuration as usual. Once it's installed, you can check that it
worked by running

```sh
talosctl --nodes <address> get securitystate -o yaml
```

which should contain `secureBoot: true`.

The machine now only starts images signed with your keys, so an ISO that was built without Secure Boot no longer
works. To undo this, put the firmware in setup mode again, or restore its factory keys.

## Disk encryption with the TPM

With Secure Boot in place, Talos can encrypt its disks with keys that are sealed in the TPM. They can only be
opened when the machine starts an image signed with your keys, though this still works after an upgrade.

We can turn this on by adding e.g. `machineconfig/common/encryption.yaml`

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

A volume is only encrypted when it's created, so add this before you install the machines. A machine that's
already installed has to be reset first.

With `checkSecurebootStatusOnEnroll`, the installation stops if Secure Boot is off. The documents in `common/`
apply to every machine, so make sure that all of them use Secure Boot before you add it.

## Upgrades

[tuppr](changes.md#upgrades) upgrades the machines to `<installer>/<schematic id>:<new version>`. We build this
image ourselves, so it has to be in the registry before tuppr needs it.

To upgrade, first set the new version in `cluster.yaml` and run `thyra talos installer`. Then commit it together
with the new version in the `TalosUpgrade`.

A change to the system extensions or kernel arguments also needs a new installer, though here it's Thyra that
[reinstalls](changes.md#reinstalls-a-new-schematic-or-installer) the machines. As an example, we can add `lldpd`
by running

```sh
thyra talos extensions add lldpd   # builds, signs, and pushes the installer
git add machineconfig && git commit -m "feat: add lldpd"
thyra sync
```

## What has been tested

We test this in CI on virtual machines with a TPM and firmware in setup mode, both with Talos Linux and
HeimdallOS. The [walkthrough](developing.md#the-walkthrough) creates the keys, builds and signs an installer and
a boot ISO, and installs the machines. It then reinstalls them with another signed installer, and checks that
Secure Boot is still on.

It has also been used on real hardware, though only on one type of machine so far.

The following hasn't been tested yet

- arm64
- `SECUREBOOT_MS_CERTS=true`, and other values than `force` for `SECUREBOOT_ENROLL_KEYS`
- encrypting the disks with the TPM
- upgrades by tuppr with an installer of your own
