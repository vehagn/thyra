# Secure Boot

Secure Boot is a feature in the firmware of a computer that makes it refuse to start anything that isn't signed
by someone it trusts. This makes it harder for someone with access to the machine to swap the operating system
for another one.

In this article we'll set up a cluster where the machines only trust your own keys. We first create the keys and
the signed images, before we prepare the firmware. Lastly, we take a look at how to encrypt the disks, and what
to think about when upgrading.

If you're in a hurry, it boils down to running

```sh
thyra init --secure-boot
thyra bootstrap
```

and putting the [firmware](#preparing-the-firmware) in setup mode before you boot the machines.

## Why your own keys?

Talos supports Secure Boot by packing the kernel, the initial file system, and the kernel arguments into a
single signed file. This is called a Unified Kernel Image (UKI).

The [Image Factory](https://factory.talos.dev) can give you such an image signed by Sidero Labs. The problem is
that Thyra adds a [token](enrolment.md) to the kernel arguments of each boot ISO, and we can't change a file
that's already signed without breaking the signature.

We therefore have to build and sign the images ourselves, which is also a bit safer. The machines then only
start images that *you* have made, and not e.g. a random USB stick with a Linux distribution signed by
Microsoft.

## Creating the images

For a new cluster, all we need to do is to answer yes when `thyra init` asks about Secure Boot. Thyra then
generates the keys, and builds the signed images during the bootstrap.

You'll find the keys in `.thyra/secureboot/`. Make sure to include them in a [backup](backup.md), since a
machine that trusts these keys won't start anything signed by others.

The signed installer has to be in a registry where the machines can reach it. By default Thyra keeps it in its
own [registry cache](images.md#registry-cache), or you can pick another place with e.g.
`--installer ghcr.io/<you>/talos-installer`. The installer doesn't contain anything secret.

### An existing configuration

If you've already run `thyra init` without Secure Boot, you can turn it on by hand.

First, create the keys by running

```sh
thyra talos keys
```

Next, set `secureBoot: true` and the name of your `installer` in `cluster.yaml`

```yaml
spec:
  talos:
    secureBoot: true
    installer: ghcr.io/<you>/talos-installer
```

and build the installer with

```sh
thyra talos installer
```

Lastly, commit the change. The next boot ISOs are then signed as well.

## Preparing the firmware

The machine has to learn about your keys the first time it boots. For this to work, its firmware has to be in
setup mode, which means that it's willing to accept new keys.

Unfortunately every vendor has their own names for this. On AMI firmware you'll usually find it under
**Security** and then **Secure Boot**, where the steps are something like

1. Set **Secure Boot** to **Enabled**.
2. Set the mode to **Custom**.
3. Pick **Reset to Setup Mode**, or **Delete All Secure Boot Variables**.
4. Save the changes and restart.

If the firmware asks if you want to restore the factory keys, say no.

With the firmware in setup mode, start the machine from its boot ISO. It adds your keys to the firmware and
restarts, and from then on Secure Boot is turned on. The rest of the bootstrap is the same as
[without Secure Boot](bootstrap.md#bringing-up-the-machines).

### Testing

Once Talos is installed, we can check that everything worked by running

```sh
export TALOSCONFIG=$PWD/.thyra/talosconfig
talosctl --nodes <address> get securitystate -o yaml
```

where you should see `secureBoot: true`.

If you change your mind later, you can put the firmware back in setup mode, or restore its factory keys.

### Options

Two environment variables change what's on the boot ISO.

By default the keys are added to the firmware automatically. If you'd rather pick this from the boot menu
yourself, set `SECUREBOOT_ENROLL_KEYS=manual` when you build the ISO.

Some graphics and network cards have their own firmware, which is signed by Microsoft. If the machine doesn't
start without it, you can trust Microsoft's certificates as well by setting `SECUREBOOT_MS_CERTS=true`. This
also means that the machine starts everything else they've signed.

## Encrypting the disks

With Secure Boot in place, we can also encrypt the disks. The keys are kept in a small chip called a Trusted
Platform Module (TPM), which only hands them over if the machine was started with an image signed by you. If
someone steals the disk they can't read it, and there's no passphrase to type when the machine restarts.

Make sure that the TPM is turned on in the firmware. It's sometimes called Intel PTT or AMD fTPM.

We can then add `machineconfig/common/encryption.yaml`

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

where `checkSecurebootStatusOnEnroll` stops the installation if Secure Boot isn't turned on.

The disks are only encrypted when Talos is installed, so this should be in place before you bootstrap the
cluster. A machine you already have must be [replaced with itself](machines.md#replacing-a-machine) first.

If you've added your own [volumes](networks-and-disks.md#partitions) during the bootstrap, the ones with a
filesystem are encrypted in the same way.

## Upgrades

Since the images are signed by you, nobody else can build the next version. Before you
[upgrade](changes.md#upgrades), change the version in `cluster.yaml` and run

```sh
thyra talos installer
```

to build an installer for it. Once it's in the registry, you can commit the change and run `thyra sync`.

If you change the [system extensions](images.md#system-extensions), Thyra offers to build the new installer for
you.

The cluster can also [build the installers by itself](images.md#building-in-the-cluster), though it then needs a
copy of your keys.

## A registry without TLS

If your registry only supports plain HTTP, we have to tell the machines about it, since Talos uses HTTPS by
default. We can do this by adding e.g. `machineconfig/common/registry.yaml`

```yaml
apiVersion: v1alpha1
kind: RegistryMirrorConfig
name: registry.example.com:5000
endpoints:
  - url: http://registry.example.com:5000
```

before the machines are installed. Thyra goes by the same file when it pushes the installer. Without it, Thyra
checks the registry's certificate, and never sends your login over plain HTTP. If the registry's certificate comes
from a CA of your own, your computer has to trust that CA as well.

You don't need this for the registry cache that Thyra runs, since both the machines and Thyra already trust its
certificate.

## Caveats

We test all of this on virtual machines, both with Talos Linux and HeimdallOS, and it has also been used on real
hardware. So far that's only been one type of machine though, so your mileage may vary.

Encrypting the disks hasn't been tested yet, and neither has arm64 or the two options for the boot ISO.
