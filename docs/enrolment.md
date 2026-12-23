# How a machine gets its config

## Enrolment

A new machine boots a Talos ISO from its boot medium: whatever it boots first, such as
a USB stick, an SD card or an eMMC. The ISO carries a kernel argument that points Talos at
Thyra with a token only that machine knows:

```
talos.config=https://thyra.example.com:8443/v1/config?uuid=${uuid}&serial=${serial}&mac=${mac}&token=<per-node token>
```

Talos fills in the variables. The serial number and MAC are only shown, for you to
compare with the machine in front of you. A machine without a serial number (most
VMs) makes Talos wait 90 seconds for one before each ask. `spec.enrolment.serial: false` in the
Cluster builds ISOs that don't ask for it.

Another one, `talos.events.sink=thyra.example.com:8443`, has Talos tell Thyra what it does
while it boots. A machine that has Talos on a disk already stops before it asks for
anything, and this way `thyra bootstrap` can say so.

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

*A machine is approved by being listed in git while `thyra serve` (or bootstrap) runs
with the bundle.*

Note that Thyra serves a config once. A machine that asks again after it enrolled is
never approved by itself, since that is either a reinstall or another machine with the
same uuid, and a human should look first. `thyra node replace` is how you reinstall one. With
`thyra serve`, start it again: it only remembers who asked while it runs.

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

## Before a machine installs

Talos opens no API before it has a config, and with a config it installs at once, onto the
first disk its selector matches. So `thyra bootstrap` hands a new machine two configs. The
first is one to wait with: DHCP on every link, keys made for it alone, and an install
selector that matches no disk. Talos then wipes nothing, says `pending` in its
`UnattendedInstallStatus`, and answers on its API. None of the cluster's secrets are in that
config. Bootstrap reads the hardware there, over those keys, and you settle what depends on
it. If the machine's own config says more about its network than DHCP on every port, the
machine tries that part next, so that a mistake shows while its disks are untouched. The
second is the real config, which goes to the machine through the same API, and with which it
installs.

`.thyra/waiting/<name>/` has the machine as it asked and the keys to it, until it has
installed, so a bootstrap that was interrupted can continue from there. A machine that's turned
off and on asks for a config again, and bootstrap gives it the one it should have by then.

`thyra node add` and `thyra node replace` do the same. A machine that you add by hand, with
a `Machine` and `thyra serve`, gets its real config when it first asks, and installs on the
first disk that its selector matches. Nobody looks at its disks before that, so we recommend
`thyra node add`.

## The boot medium

Each machine's boot medium (a USB stick, an SD card, an eMMC) holds an ISO built for that
machine: our schematic plus the kernel argument from [Enrolment](#enrolment).

```
thyra node iso node-1            # .thyra/iso/node-1-<version>.iso, built here with the imager
thyra node flash node-1          # pick the medium, write it and read it back (or: node-1 disk4)
```

`thyra bootstrap` builds the ISOs of the machines it waits for. `node-1` stands for any
machine name; Thyra knows nothing about the hardware.

The ISO is built on your laptop with the Talos imager rather than by Image Factory, so the
token never leaves it. The imager builds boot media from its own kernel and initramfs, so
Thyra hands it every extension in the Cluster's schematic (pinned through the Talos
version's extensions catalog) and the schematic's `extraKernelArgs`. With a private CA,
the ISO also carries the CA (see Certificates).

It rarely needs rebuilding. The ISO only runs until a machine has its config: what ends
up on the OS disk is the installer named in the served config, and later Talos upgrades
come from Thyra, never from the boot medium. Rebuild and reflash only when

- the served config uses documents the ISO's Talos doesn't know (it validates the config
  before it installs, so keep it on the same minor version),
- the machine's token is rotated, or Thyra's address changes,
- or the ISO lacks a driver the machine needs to reach Thyra, in practice the NIC.

`thyra node flash` writes any medium plugged into your laptop: a USB stick, an SD card, an
eMMC module in a USB adapter. It works on macOS (`disk4`) and Linux
(`/dev/sdb`, or better a `/dev/disk/by-id/usb-…` name). It refuses internal disks, disks
with anything mounted, the disk the laptop runs from and anything larger than 256 GB
(`FLASH_ALLOW_INTERNAL=true`, `FLASH_MAX_GB`), makes you type the disk's name, and
compares the written bytes with the ISO afterwards. Without a disk it lists the external
ones, with their model and size, to pick by number. Writing needs root: thyra asks for
sudo's password (your login's) once, before it writes.

In a checkout of this repository, `just flash-image <image> <disk> [checksum]` writes any other OS the same way, say a
Debian installer for a machine outside the cluster, or a rescue system. The image is a
local file or an http(s) URL, a hybrid ISO or a raw disk image, optionally compressed
(`.xz`, `.gz`, `.zst`, `.bz2`). The checksum checks the file as published: a sha256 or
sha512 hash, or the path or URL of a `SHA256SUMS`/`SHA512SUMS` list, in which it finds
the image's file name. Downloads and decompressed copies are cached in `build/images/`
(`FLASH_CACHE`). Virtual machine disks (`.qcow2`, `.vmdk`, …) and archives are refused:
convert or unpack them first.

```
just flash-image \
  https://cdimage.debian.org/debian-cd/current/amd64/iso-cd/debian-<version>-amd64-netinst.iso disk4 \
  https://cdimage.debian.org/debian-cd/current/amd64/iso-cd/SHA512SUMS
```

## Rewriting a boot medium in place

A boot medium built into the machine, such as an eMMC, is awkward to take out. Talos has
no shell and no API that writes a raw disk, so before a machine is in the cluster its
medium is rewritten on your computer (`thyra node flash`), or the machine boots a fresh ISO from a USB
stick once. Once it runs in the cluster, Thyra writes the medium where it is:

```
thyra node flash node-1 --in-place               # the disk on node-1 that holds a boot ISO
thyra node flash node-1 --in-place --disk sda    # or name it: mmcblk0, /dev/sda, /dev/disk/by-id/...
```

1. It builds the machine's ISO here if it is stale, as `thyra node iso` does.
2. It asks the machine over the Talos API, with the cluster's certificates, which disk to
   write. Without `--disk` that is the one disk holding an ISO. It never picks a blank
   disk by itself, and refuses Talos's system disk, a disk with a Talos partition
   (`META`, `STATE`, `EPHEMERAL`, `BOOT`) or a Talos volume, a disk holding anything but
   an ISO (`bluestore`, `xfs`, ...), read-only and virtual disks, and disks smaller than
   the ISO.
3. It starts a privileged pod pinned to the node in `kube-system`, the namespace Talos
   exempts from Pod Security, with only the node's `/dev` mounted and no service account
   token.
4. The ISO goes to the pod over the Kubernetes API's exec stream, so the token in it is
   never stored anywhere but here. The pod checks that the disk is still the one Talos
   named (same size, nothing mounted or stacked on it), writes, flushes, and compares the
   medium's first bytes with the ISO's sha256.
5. It removes the pod, whatever happened.

You type the disk's name to confirm, as with a medium on the laptop; `--confirm <disk>`
does that in a script. The node keeps running from its system disk throughout: the new
medium matters the next time the machine can't boot that disk, such as in
`thyra node replace`.

## Running Thyra by itself

`thyra bootstrap`, `thyra node add` and `thyra node replace` run Thyra for as long as they
need it. Machines reach it at the Context's `spec.thyra.url`, so that address has to stay
yours: your machine's IP, or a name that points at it. The address Thyra sees a machine at
is the machine's own when nothing sits in between, such as a NAT or a proxy.

`thyra serve`, in your cluster's repository, runs it by itself with the same settings (from
`.thyra/`), for those who write each `Machine` by hand. It holds the secrets bundle in
memory while it runs (`--hold`, 12 hours at most by default), hands each machine listed in
git its config, also while a sync waits on its gates, and syncs the head, which adopts a
machine once it has installed. Its log says which machines asked for a config, with their uuid
and address, and `thyra node iso <name>` prints the `tokenSha256` for a `Machine`.

`thyra talosconfig` and `thyra kubeconfig` mint your own access again, for `talosctl` and
`kubectl`. On a terminal they write it to `.thyra/`, or to `--out <file>`. The certificates come from the secrets bundle and
can't be revoked, so they expire: after 12 hours unless you ask for longer (a week at most).
Thyra itself never uses those files, nor your shell's `KUBECONFIG`, which may name another
cluster. Each command mints its own access from the bundle and keeps it in memory: `thyra
plan` and `thyra status` for ten minutes, `thyra sync` for as long as it may take. To make
the gates and drains use a kubeconfig of yours, name it with `--kubeconfig` or
`THYRA_KUBECONFIG`.

Secure Boot with keys of your own is optional: see [secure-boot.md](secure-boot.md).
