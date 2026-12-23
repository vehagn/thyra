# How a machine gets its config

## Enrolment

A new machine starts from a boot medium with an ISO that we've built for it, e.g. on a USB stick, an SD card, or
an eMMC. The ISO tells Talos to fetch its configuration from Thyra by using a kernel argument

```
talos.config=https://thyra.example.com:8443/v1/config?uuid=${uuid}&serial=${serial}&mac=${mac}&token=<per-node token>
```

where the token is only known to that machine. Talos fills in the rest itself. The serial number and MAC address
are only there so that you can compare them with the machine in front of you.

If a machine doesn't have a serial number, which is the case for most virtual machines, Talos waits 90 seconds
for one each time it asks. You can avoid this by setting `spec.enrolment.serial` to `false` in `cluster.yaml`
before the ISOs are built.

The ISO also has the argument `talos.events.sink=thyra.example.com:8443`, which makes Talos report what it does
during boot. A machine that already has Talos on a disk stops before it asks for anything, and this is how
`thyra bootstrap` can tell you about it.

```mermaid
%%{init: {"theme": "base", "themeVariables": {"primaryColor": "#dde7d3", "primaryBorderColor": "#6d8558", "primaryTextColor": "#26321c", "lineColor": "#857d69", "actorLineColor": "#a39c89", "signalColor": "#857d69", "signalTextColor": "#2e2c27", "labelBoxBkgColor": "#f6f3ea", "labelBoxBorderColor": "#a39c89", "labelTextColor": "#2e2c27", "loopTextColor": "#2e2c27", "noteBkgColor": "#f6f3ea", "noteBorderColor": "#a39c89", "noteTextColor": "#2e2c27", "sequenceNumberColor": "#f6f3ea"}}}%%
sequenceDiagram
  autonumber
  participant N as New machine (boot ISO)
  participant T as Thyra
  participant G as git (machines/)
  participant Y as You

  rect rgb(251, 250, 245)
    N->>T: GET /v1/config?uuid, serial, mac, token
    T-->>N: 503 (pending), so Talos backs off and asks again
    T->>Y: thyra bootstrap found it, with serial, MAC and address
    Y->>G: its Machine, with the token's sha256 (bootstrap writes and commits it)
    T->>G: read the checkout's head
    T->>T: render its config with the bundle it holds, approve it
    N->>T: GET /v1/config (next try)
    T->>T: sha256(token) matches?
    T-->>N: 200, the config, once. Deleted from memory.
    Note over N: install onto<br/>the OS disk, reboot
    T->>N: next sync adopts it through the Talos API
  end
```

*A machine is approved once it's listed in git, while `thyra serve` or `thyra bootstrap` runs with the keys.*

Thyra only hands out a configuration once. If a machine asks again after that, it's either being reinstalled, or
it's another machine with the same UUID, so a human should take a look first. To reinstall a machine you can use
`thyra node replace`. If you use `thyra serve`, you can also restart it, since it only remembers who has asked
while it runs.

### While a machine waits

Talos waits longer and longer between each time it asks. It starts with a second, and after a while there's more
than an hour between each try. It gives up after three hours, and has to be restarted to begin again. Once
you've approved a machine, it therefore has two hours to fetch its configuration.

The Talos API stays closed in the meantime, so nobody else on the network can give the machine a configuration.

Note that this is based on the source code of Talos 1.14.7, and may be different in other versions.

## Before a machine installs

Talos doesn't open its API before it has a configuration, and when it gets one it installs right away on the
first disk that matches. This means that we can't look at the hardware first. To get around this,
`thyra bootstrap` gives each new machine two configurations.

The first one is only for waiting. It uses DHCP on every port, has temporary keys made for this machine alone,
and a disk selector that doesn't match anything. Talos then leaves the disks alone, but opens its API. None of
the cluster's keys are included.

We can then read the hardware and settle everything that depends on it. If the machine should have another
network than plain DHCP, it tries that next, so that you'll find any mistakes while the disks are still
untouched.

The second one is the real configuration. We send it through the same API, and the machine installs.

Until then, the machine's details and its temporary keys are saved in `.thyra/waiting/<name>/`, so you can
continue if bootstrap is interrupted. If you restart the machine it asks again, and gets the configuration it
should have at that point.

`thyra node add` and `thyra node replace` work in the same way. If you instead write a `Machine` by hand and use
`thyra serve`, the machine gets its real configuration the first time it asks. It then installs on the first
disk that matches, without anyone looking at it first. We therefore recommend `thyra node add`.

## The boot medium

`thyra bootstrap` and `thyra node add` build the ISOs for you. You can also build one yourself, and write it to
a disk by running

```sh
thyra node iso node-1
thyra node flash node-1
```

which saves it in `.thyra/iso/`, before listing the external disks to pick from. If you already know which one
it is, you can add its name, e.g. `thyra node flash node-1 disk4`.

The ISO is built on your computer with the Talos imager instead of by the Image Factory, so nobody else gets to
see the token. It has the same system extensions and kernel arguments as the schematic in `cluster.yaml`. If you
use a private CA, its [certificate](security.md#certificates-a-private-ca) is also included.

### When to build a new one

The ISO is only used until the machine is installed. What ends up on the disk is the installer from the
configuration, and later upgrades don't use the boot medium either. You therefore only need a new ISO if

- you've moved to a new minor version of Talos, since an old one may not understand the new configuration.
- the token of the machine, or the address of Thyra, has changed.
- it lacks a driver that the machine needs to reach Thyra, usually for the network card.

### Writing the disk

`thyra node flash` works on both macOS and Linux. On macOS disks have names like `disk4`, and on Linux
`/dev/sdb`, though the names in `/dev/disk/by-id/` are safer.

To avoid wiping the wrong disk it refuses internal disks, the disk your computer runs from, and disks larger
than 256 GB. On Linux it also refuses a disk with something mounted, whereas macOS mounts everything you plug
in, so there we unmount it first. You then have to type the name of the disk to confirm, and we compare the disk
to the ISO afterwards.

If you know what you're doing, you can set `FLASH_ALLOW_INTERNAL=true` for an internal disk, or `FLASH_MAX_GB`
for a larger one.

Writing to a disk needs root access, so you're asked for your password by `sudo`.

### Other operating systems

In a checkout of this repository you can write other images in the same way, e.g. a Debian installer for a
machine outside the cluster

```sh
just flash-image \
  https://cdimage.debian.org/debian-cd/current/amd64/iso-cd/debian-<version>-amd64-netinst.iso disk4 \
  https://cdimage.debian.org/debian-cd/current/amd64/iso-cd/SHA512SUMS
```

The image can be a file or a URL, and may be compressed with xz, gzip, zstd, or bzip2. The last argument is an
optional checksum. This is either a SHA-256 or SHA-512 hash, or a `SHA256SUMS` or `SHA512SUMS` file that lists
the image.

Downloads are kept in `build/images/`, which you can change with `FLASH_CACHE`. Disks for virtual machines, e.g.
`.qcow2`, and archives have to be converted or unpacked first.

## Rewriting a boot medium in place

A boot medium that's built into the machine, e.g. an eMMC, can be awkward to take out. Once the machine is part
of the cluster, we can write a new ISO to it from there by running

```sh
thyra node flash node-1 --in-place
```

This finds the disk that already contains a boot ISO. If there isn't one, or if there are several, you can name
the disk with e.g. `--disk mmcblk0`.

We first build a new ISO if the old one is outdated. Next, we ask the machine about its disks, and refuse to
write to any disk that's in use by Talos, contains something other than an ISO, is read-only, or is too small.
An empty disk is only used if you name it.

After you've typed the name of the disk to confirm, we start a *Pod* on that machine in `kube-system` to do the
writing. It's privileged, and can see the host's processes and `/dev`, though it doesn't get a service account
token. It checks once more that it's the right disk and that it isn't mounted, before it writes the ISO and
compares the result. Lastly, the pod is removed, even if something went wrong.

The ISO is sent directly to the pod through the Kubernetes API, so the token isn't stored anywhere else in the
cluster.

The machine keeps running from its own disk while this happens. The new ISO is used the next time it can't start
from that, e.g. during `thyra node replace`. In a script you can confirm with `--confirm <disk>`.

If the machine isn't part of the cluster yet, you have to write the medium on your computer, or start the
machine from a USB stick instead.

## Running Thyra by itself

`thyra bootstrap`, `thyra node add`, and `thyra node replace` run Thyra for as long as they need it. The
machines reach it at `spec.thyra.url` in `.thyra/context.yaml`, so make sure that this address stays the same.

If you'd rather write each `Machine` by hand, you can run Thyra by itself with

```sh
thyra serve
```

which hands out configurations to the machines in git, and applies new commits as they come. Its log shows which
machines have asked for a configuration, with their UUID and address. You can find the `tokenSha256` for a
`Machine` by running `thyra node iso <name>`.

It keeps the cluster's keys in memory while it runs, and drops them after 12 hours. You can change this with
`--hold`.

Note that Thyra can't see the real address of a machine if there's a proxy or Network Address Translation (NAT)
between them.

## Access for kubectl and talosctl

You can create credentials for `kubectl` and `talosctl` by running

```sh
thyra kubeconfig
thyra talosconfig
```

which saves them in `.thyra/`. They can't be revoked, so they only last for 12 hours. You can ask for up to a
week with `--ttl`.

Thyra doesn't use these files itself, and it also ignores your `KUBECONFIG`, since that may be for another
cluster. Each command instead creates its own credentials, and keeps them in memory. If you'd like the health
gates to use a kubeconfig of your own, you can name it with `--kubeconfig` or `THYRA_KUBECONFIG`.
