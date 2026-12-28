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
generates the keys, and builds the signed images during the bootstrap. You're also asked if you want to
[encrypt the disks](#encrypting-the-disks).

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

Lastly, commit the change. The next boot ISOs are then signed as well. If you also want to encrypt the disks, take
a look [below](#machines-you-already-have).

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

Secure Boot decides what a machine can start, but it doesn't encrypt anything. Someone who takes the disk out of
a machine can still read everything on it, including the keys to the cluster. Encrypting the disks takes care of
that.

The keys are kept in a small chip called a Trusted Platform Module (TPM), which only hands them over if the
machine was started with an image signed by you. This means that there's no passphrase to type when the machine
restarts.

When you say yes to Secure Boot, `thyra init` also asks if you want to encrypt the disks, and the default is yes. If
you'd rather not, answer no or add `--encrypt-disks=false`.

Make sure that the TPM is turned on in the firmware. It's often called Intel PTT or AMD fTPM. The bootstrap checks
this before it touches the disks, and stops if the machine has no TPM.

Your answer ends up in `machineconfig/common/encryption.yaml`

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
      lockToState: true
```

Here `STATE` is where Talos keeps the configuration of the machine, and `EPHEMERAL` is where you'll find etcd,
container images, and logs. `checkSecurebootStatusOnEnroll` stops the installation if Secure Boot isn't turned on,
and `lockToState` makes sure that the second partition can only be opened together with the first one.

[Volumes](networks-and-disks.md#partitions) with a filesystem that you add during the bootstrap are encrypted in
the same way. Raw volumes aren't, since the software that uses them gets the partition as it is. The same goes for
whole disks that you hand over to e.g. Ceph, which has its own setting for encryption.

### Testing

Once Talos is installed, we can check that the partitions are encrypted by running

```sh
talosctl --nodes <address> get volumestatus EPHEMERAL -o yaml
```

where you should see `encryptionProvider: luks2`, and the same for `STATE`.

### What it doesn't cover

This protects a disk that's stolen, sold, or sent in for repair. It doesn't help much if someone runs off with the
whole machine, since it unlocks the disks by itself when it starts. They still have to get past Talos though,
which has no login and only answers those with a key.

The disks are only as safe as your [Secure Boot keys](security.md#keys-in-the-cluster). Someone with both the keys
and the machine can sign an image that unlocks the disks.

### When the TPM says no

The TPM also refuses to hand over the keys if something about Secure Boot itself has changed. This can happen if you
turn it off, change its keys, or clear the TPM. Some firmware updates do this as well.

The machine then can't read its own disks, and there's no other key. This is less dramatic than it sounds, since
everything on `STATE` and `EPHEMERAL` can be recreated by
[replacing the machine](machines.md#replacing-a-machine) with itself. Your own volumes can't, so make sure to have
a backup of the data on them. If you only have one control plane, you also need a
[snapshot of etcd](backup.md).

It's therefore a good idea to update the firmware of one machine at a time, and to check that it comes back before
you move on to the next one.

### Machines you already have

Talos only encrypts a partition when it's created, so the disks of a running machine stay as they are. If you
add or remove the file above, `thyra plan` and `thyra sync` stop and tell you which machines have to be installed
again. Talos itself accepts the change without a complaint, and then fails to read the disk after the next restart.

To encrypt the disks of a running cluster, make sure that it uses Secure Boot, add the file, and commit it. Next,
[replace each machine](machines.md#replacing-a-machine) with itself, one at a time

```sh
thyra node replace node-1
```

The volumes that you already have in `volumes.yaml` aren't affected by this.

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

Encrypted disks have only been tested on the virtual machines so far. We haven't tested arm64 or the two options for
the boot ISO at all.
