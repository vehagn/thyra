# Machines

A cluster is rarely finished once it's up and running. You might want to add another machine, replace one that's
broken, or reinstall one because you've tinkered with it a bit too much.

In this article we'll go through how to add, replace, and remove machines with Thyra. We also take a look at how
to deal with different types of hardware, and with machines that no longer answer.

To see which machines you have, run

```sh
thyra node list
```

which shows what git, Talos, and Kubernetes each have to say about them.

## Adding a machine

We can add a machine called `node-4` by running

```sh
thyra node add node-4
```

This works in the same way as when we [started the cluster](bootstrap.md#bringing-up-the-machines). Thyra builds
a boot ISO, waits for you to boot the machine, and shows its hardware. You then confirm which disk to wipe,
before Talos is installed and the machine joins the cluster.

You can also add several machines at the same time by listing all their names.

The other machines are left alone. If you've committed changes for them as well, those have to wait for the next
`thyra sync`. Changes you haven't committed have to be either committed or undone first, since only the new
machine would get them.

The new machine gets the same version of Kubernetes as the control plane nodes are running, even if `cluster.yaml`
says something else.

If you have fewer than three control plane nodes, Thyra asks if the new machine should be one. You can answer
in advance by saying how many you want in total, e.g. `--controlplane-nodes 3`.

### Different machines

The machines don't have to be identical. Before installing a new one, Thyra asks which extra settings it should get

```
     1. none     only what every machine gets, as listed under Settings
     2. gpu      machineconfig/classes/gpu/, like node-4
     3. mini-pc  machineconfig/classes/mini-pc/, with realtek-firmware, like node-3, node-4
     4. custom   we ask about its disk, partitions, and port names
? Which extra settings should node-5 get? (You can pick several, e.g. 2,3) [1] ›
```

The first option gives it the same disk selector, partitions, and port names as the rest of the cluster. If you
pick `custom` you're asked about all of these again, just for this machine.

You can then give this type of machine a name, e.g. `gpu`. The settings are saved in a folder called
`machineconfig/classes/gpu/`, and the next time you add a similar machine you can pick `gpu` from the list. In
Thyra this is called a class. If you don't give it a name, the settings go in the machine's own file instead.

| File | Contains |
|---|---|
| `install.yaml` | the disk to install on |
| `links.yaml` | the names of the network ports |
| `volumes.yaml` | the partitions |
| `class.yaml` | the [system extensions](images.md#system-extensions) |

All of them except `class.yaml` are regular Talos documents, so you can add others as well, e.g. a kernel setting
that only makes sense on machines with a GPU. They're applied on top of the ones in `common/`.

The last one is Thyra's own, and looks like this

```yaml
apiVersion: thyroros.dev/v1alpha1
kind: Class
metadata:
  name: gpu

spec:
  extensions:
    - siderolabs/i915
```

You can write it yourself, or have Thyra do it by running `thyra os extensions add i915 --class gpu`. The name has
to be the same as the folder's. Machines of this type get the extensions on top of the ones in `cluster.yaml`.

Since the extensions are also on the boot ISO, Thyra has to know the type before it builds one. If any of your
classes have extensions, you're therefore asked which settings a machine should get before you boot it.

A machine can have more than one class. Answering `3,2` above makes `node-5` a mini PC with a GPU, and its file in
`machineconfig/machines/` then says

```yaml
  classes: [mini-pc, gpu]
```

The documents are applied in this order, so if two classes have different values for the same setting, the last one
wins. The order doesn't matter for the extensions, since the machine gets all of them. You can also pick `custom`
together with a class, e.g. `3,4`, if the machine only needs a few settings of its own on top.

To change which classes a machine has, edit the list and commit the change before running `thyra sync`. If this
changes its extensions, the machine has to be [reinstalled](changes.md#reinstalling).

In a script you can pick classes with e.g. `--class mini-pc,gpu`, both for `thyra node add` and `thyra bootstrap`.

Note that Thyra doesn't ask about VLANs here, since those are the same for the whole cluster. If they depend on
a port called `storage`, the new machine also needs a port with that name to join them. You'll get a warning if
it doesn't.

Also note that `thyra bootstrap` can't make new classes, since it uses the settings of the first machine for all of
them. You can pick from those that are already there, but if a machine needs settings of its own, it's easier to leave it
out of the bootstrap and add it afterwards.

### Another architecture

A cluster can have both amd64 and arm64 machines, as long as [the distribution](images.md#talos-linux-or-heimdallos)
has images for both. Start the cluster with the machines of one architecture, and then add the others by running

```sh
thyra node add node-5 --arch arm64
```

This builds a boot ISO for arm64. If you build your own installer, Thyra also adds arm64 to that, and each
machine then pulls the one which fits. The architecture ends up in the machine's file

```yaml
spec:
  arch: arm64
```

Machines that don't say anything here have the architecture in `cluster.yaml`, which is amd64 if it isn't there
either.

With `--shared-iso`, the machines only share an ISO with those of the same architecture. The one for arm64 is
called `shared-arm64`, so you can write it to a boot medium with `thyra node flash shared-arm64`.

If you replace a machine with one of another architecture, use `--arch` with `thyra node replace` as well.

Note that the pods also need images for both architectures. Most of the well-known ones have that, but if you have
one that doesn't, you can keep it on the right machines with a `nodeSelector` on `kubernetes.io/arch`.

## Replacing a machine

Whether you want to reinstall a machine or swap it for a new one, the command is the same

```sh
thyra node replace node-2
```

This moves the pods to other machines, takes the machine out of the cluster, and wipes its system disk. Next, it
waits for a machine to take its place. The new one gets the same name, role, and settings.

Note that a pod without e.g. a *Deployment* behind it isn't recreated on another machine. Thyra lists those
before it asks if you want to go ahead.

The machine that takes its place gets [a new token](enrolment.md#a-new-token), so the old boot ISO no longer
works.

Thyra asks if it's the same machine that's coming back. If it is, Thyra writes a new ISO to its boot medium
before anything is wiped. If the medium isn't in the machine, you're asked to write the ISO yourself. The machine
then restarts by itself, and should start from the boot medium. Some machines insist on starting from the disk that was just wiped, and
then you have to pick the boot medium in the firmware's boot menu.

If the machine doesn't answer, or you've already started it from its boot medium, there's nothing Thyra can write to.
It then keeps its token, and you start it from the boot medium it has. Thyra finds the old installation, and asks before
it wipes it

```
node-2 has started from its boot medium, and Talos is already installed on nvme0n1 (Samsung SSD 980, 1.0 TB)
Wipe it, and install node-2? [y/N]
```

If you say no, the machine starts from its disk again, and nothing has changed. A boot medium that
[always comes first](enrolment.md#leaving-it-in) does the same.

If it's another machine, the old one is turned off, and you can boot the new one from an ISO with the same name.
Settings that belong to the old hardware, e.g. the MAC address of a network port, aren't carried over. Thyra
lists what it left out.

You can't replace the only control plane node, since that's where the cluster lives. We'll get back to that
[below](#starting-over-on-the-same-machine).

## Removing a machine

To remove a machine for good, run

```sh
thyra node remove node-3
```

which moves its pods, takes it out of etcd if it's a control plane node, wipes its system disk, and turns it off.
The machine's file is then removed from git in a commit of its own. Data on the other disks is left as it is.

The token of the machine is thrown away as well, so its boot ISO no longer works. If you add the machine again,
you get a new ISO. An ISO that the machines share (`--shared-iso`) keeps its token, since the others might still
need it.

If the address of the machine is also the address of the cluster, you have to
[move the endpoint](networks-and-disks.md#moving-the-endpoint) first.

## Dead machines

Hardware breaks, and a machine that doesn't answer can't clean up after itself. If you try to remove it, or put another
one in its place, Thyra asks if you want to go ahead without it. If you say yes, one of the other control plane
nodes removes it from etcd, before it's removed from Kubernetes and git.

Note that the disk of the old machine still has the keys to the cluster. If you manage to bring it back to life,
don't let it start from that disk, since it will try to join the cluster again.

To wipe the disk, start the machine from its boot ISO, even though the token in it is an old one, and pick *Reset system disk* in the boot menu. If the
machine doesn't use UEFI, it's called *Reset Talos installation*.

## Resetting a machine

The commands above take care of the whole cluster. If you only want to wipe a machine, and do the rest yourself,
you can run

```sh
thyra node reset node-3
```

The machine still leaves the cluster nicely before its system disk is wiped and it's turned off. It's also still
in git, so `thyra plan` will want to install it again.

You can limit what's wiped. To keep Talos installed, but wipe the state of the machine and its containers, run

```sh
thyra node reset node-3 --system-labels-to-wipe STATE,EPHEMERAL --wait
```

or to only wipe one of the other disks

```sh
thyra node reset node-3 --wipe-mode user-disks --user-disks-to-wipe /dev/nvme1n1
```

If the cluster is too broken for the machine to leave it nicely, you can skip that part with `--graceful=false`.

### Starting over on the same machine

With a single control plane node there's no other machine that can keep the cluster alive during a reinstall.
What we can do is to start a new cluster with the same settings by running

```sh
thyra node reset node-1 --graceful=false --reboot
thyra bootstrap
```

and answering that there are no other machines to wait for.

This deletes everything you have in Kubernetes, so make sure to have a [backup](backup.md) if there's something
you'd like to keep.

## Hardware watchdog

A watchdog is a timer on the motherboard which restarts the machine unless someone resets it regularly. If Talos
hangs, nobody resets the timer, and the machine gets a fresh start without you having to get out of bed.

Thyra looks for a watchdog when you start a cluster, and asks if you want to use it. If you have one that isn't
found, it might be turned off in the firmware. Intel boards often call the setting TCO timer.

To use it in a cluster you already have, create `machineconfig/common/watchdog.yaml` with

```yaml
apiVersion: v1alpha1
kind: WatchdogTimerConfig
device: /dev/watchdog0
timeout: 1m
```

and commit it before running `thyra sync`. If a machine hangs for more than a minute, it should now restart by
itself.
