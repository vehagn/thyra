# How a machine joins the cluster

A new machine knows nothing about the cluster it's about to join, and we don't want to hand out the keys to just
anyone who asks. In this article we take a look at how Thyra solves this.

You don't need to know any of this to use Thyra, since `thyra bootstrap` and `thyra node add` take care of it
for you. It might come in handy if something doesn't work though, or if you're just curious. We'll follow a
machine from when it's turned on until Talos is installed, before we dig into the boot medium it starts from.

## Asking for a configuration

Talos can fetch its configuration from a URL given as a kernel argument. Thyra builds a boot ISO for each
machine with an argument similar to

```
talos.config=https://192.0.2.5:8443/v1/config?uuid=${uuid}&serial=${serial}&mac=${mac}&token=<token>
```

When the machine starts from this ISO, Talos fills in the variables and asks Thyra for a configuration.

The token is what matters here. It's different for each machine, and only a hash of it is stored in git. The
serial number and MAC address are only there to help you recognise the machine.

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
    T->>T: sha256(token) belongs to one of the new machines?
    N->>T: GET /v1/config (next try)
    T-->>N: 200, a configuration to wait with
    T->>N: read its hardware through the Talos API
    T->>Y: ask about the disk, the network, and so on
    Y->>G: its Machine, with the token's sha256 (thyra bootstrap writes and commits it)
    T->>N: its real configuration, through the Talos API
    Note over N: install onto<br/>the OS disk, reboot
  end
```

*How a new machine gets into the cluster.*

Thyra only answers while `thyra bootstrap` or `thyra node add` is running, and only the machines that the
command is waiting for. All others are turned away.

A machine that isn't answered keeps asking, though it waits longer and longer between each try. After three
hours it gives up altogether. If you've left a machine on over lunch and nothing seems to happen, the quickest
fix is to restart it.

### Two configurations

We'd like to know what disks and network ports a machine has before we decide what to do with them.
Unfortunately, Talos doesn't let us ask until it has a configuration, and once it has one it starts installing
itself right away.

To get around this, Thyra gives the machine two configurations. The first one has a disk selector that doesn't
match any disk, so Talos has nowhere to install itself. It opens its API though, which is all we need to read
the hardware. This configuration has its own temporary keys, and nothing that belongs to the cluster.

Once you've answered all the questions, Thyra sends the second configuration through the same API. This is the
real one, and the machine now installs Talos and restarts.

If the machine should have e.g. a static address or a VLAN, it tries that out before the installation. If you've
made a mistake, you'll therefore find out while the disks are still untouched.

If you stop the bootstrap at this point, the machines just keep waiting. Run the same command again to pick up
where you left off.

### Without a serial number

Most virtual machines don't have a serial number, which Talos spends 90 seconds looking for each time it asks.
You can skip this by setting `spec.enrolment.serial` to `false` in `cluster.yaml` before the ISOs are built.

## The boot medium

The ISOs are built during the bootstrap, but we can also build one and write it to e.g. a USB stick or an SD
card by running

```sh
thyra node iso node-1
thyra node flash node-1
```

which lists the disks you can choose from.

The ISO is built on your own computer instead of by the Image Factory, so that nobody else gets to see the
token. It has the [system extensions](images.md#system-extensions) from `cluster.yaml` and the machine's class,
since it might need one of them to use the network. If the machine is new, tell Thyra about the class with e.g.
`--class mini-pc`.

### Choosing the disk

Writing an ISO to the wrong disk is a great way to ruin your day. `thyra node flash` therefore refuses to write
to internal disks, the disk your computer runs from, and disks larger than 256 GB. It also asks you to type the
name of the disk before it does anything, and checks the result afterwards.

If you know what you're doing, you can allow internal disks with `FLASH_ALLOW_INTERNAL=true`, or a larger size
with e.g. `FLASH_MAX_GB=512`.

### Leaving it in

Once Talos is installed, you can take the boot medium out, or put the disk first in the firmware's boot order. The
machine then starts straight from its disk.

You can also leave the medium in, and put it first in the boot order. This is mostly useful with e.g. an eMMC, since you
can then install the machine again without plugging anything in.

When a machine that already has Talos starts from its boot medium, it asks Thyra what to do.

- If Thyra doesn't answer, the machine starts from its disk. This is what usually happens, since Thyra only runs
  while you use it.
- If Thyra is running, but isn't waiting for this machine, it starts from its disk as well.
- If you're [replacing the machine](machines.md#replacing-a-machine), it waits until you've said if its disk can be
  wiped.

The machine says what it's about to do on its screen, and restarts after 10 seconds. If you want more time to read it, or
less, set `spec.enrolment.restartAfter` in `cluster.yaml` to e.g. `30s`, and build a new ISO.

While a machine runs from its boot medium, it's called e.g. `node-1-boot-iso`, unless your DHCP server gives it another
name. It gets its own name when Talos is installed.

The machine gives up on Thyra within 15 seconds of having a network, or after a minute without one. It then restarts
once to get to the disk, so each start takes a bit longer than when the disk comes first in the boot order.

#### Waiting longer for Thyra

If you'd rather have a machine wait for Thyra, you can set `waitForThyra` in its Machine

```yaml
kind: Machine
metadata:
  name: node-1
spec:
  waitForThyra: 180s
```

or `spec.enrolment.waitForThyra` in `cluster.yaml` for all of them. `180s` gives you three minutes to start Thyra, whereas
`0` has the machine wait until Thyra answers. The setting is part of the ISO, so you need to write a new one with e.g.
`thyra node flash node-1 --in-place`.

Be careful with `0`, since the machine then waits every time it starts, e.g. after a power cut, or when `thyra sync`
restarts it to upgrade Talos. If you set it for the whole cluster, nothing comes back before you've started Thyra. To
get a waiting machine going without Thyra, pick its disk in the firmware's boot menu.

This only works with UEFI. The machine asks the firmware to start from the disk the next time, though not every firmware
listens. If it's back at the boot medium after five attempts in a row, it stops and says so on the screen. You
then have to put the disk first in the boot order.

ISOs from before Thyra could do this stop with a message that Talos is already installed. To replace the ISO inside a
running machine, take a look at [Without taking it out](#without-taking-it-out).

### When to build a new one

An old boot medium is usually fine, since it's only used to install Talos. You only need a new one if

- you've upgraded to a new minor version of Talos.
- the address of Thyra has changed.
- the machine has a new token.
- it needs another driver to reach the network.

### A new token

A machine gets a new token when you [replace it](machines.md#replacing-a-machine), or when you remove it and add
it again. In between it keeps the one it has. If you've lost track of a boot medium, you can make it useless by
running

```sh
thyra node iso node-1 --new-token
```

This builds an ISO with a new token, and puts the hash of it in the *Machine*. Commit that, and write the ISO to
the boot medium you're going to use from now on. For an ISO that the machines share (`--shared-iso`), use
`shared` as the name. The one for [another architecture](machines.md#another-architecture) has the same token, so
build that again too, with `thyra node iso shared --arch arm64`.

### Without taking it out

Some machines have a boot medium that's hard to get to, e.g. an eMMC soldered to the board. If the machine is
already part of the cluster, we can write a new ISO to it from the inside by running

```sh
thyra node flash node-1 --in-place
```

Thyra looks for the disk that already has a boot ISO on it. If it can't find one, or finds several, you can
point it out with e.g. `--disk mmcblk0`.

The writing is done by a *Job* with a privileged *Pod* in the `kube-system` namespace. It refuses to touch a disk that
Talos is using, or one that contains something else.

The *Job* stays for a week, so you can look at what it wrote and how it went by running

```sh
kubectl -n kube-system get jobs -l app.kubernetes.io/name=thyra-flash
kubectl -n kube-system logs job/<name>
```

The log is kept on the machine itself. If you wipe the machine, e.g. by replacing it, the log is gone, though the *Job*
still says which disk it wrote to and if it went well.

The machine carries on as before, and only uses the new ISO the next time it starts from it, e.g. when you
[replace the machine](machines.md#replacing-a-machine).

### Other images

If you've cloned [Thyra's repository](https://github.com/vehagn/thyra), you can use the same code to write other
images, e.g. Debian for a machine outside the cluster

```sh
just flash-image \
  https://cdimage.debian.org/debian-cd/current/amd64/iso-cd/debian-<version>-amd64-netinst.iso disk4 \
  https://cdimage.debian.org/debian-cd/current/amd64/iso-cd/SHA512SUMS
```

where the last argument is an optional checksum. The image can be a local file as well, and may be compressed.

## Reaching Thyra

The machines find your computer at the address in `spec.thyra.url` in `.thyra/context.yaml`, which is also
what's written on the boot ISOs. Make sure that your computer keeps this address until you're done installing.

If you have a firewall, it also has to let the machines in on that port, which is 8443 by default.

## Access to the cluster

Once the cluster is up and running, we can create credentials for `kubectl` and `talosctl` by running

```sh
thyra kubeconfig
thyra talosconfig
```

which saves them in `.thyra/`.

There's no way to revoke these, so they only last for 12 hours. If you're tired of creating new ones, you can
ask for up to a week with `--ttl 168h`.

Thyra doesn't use these files itself. Each command instead creates its own credentials, and forgets them when
it's done.
