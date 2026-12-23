# Machines

## Adding, replacing, and removing machines

```
thyra node list             # every machine, as git, Talos, and Kubernetes see it
thyra node add node-4       # another machine, or several by name
thyra node replace node-2   # install a machine again, or put another one in its place
thyra node remove node-3    # take one out for good
```

The other machines are left alone. If git has changes for them as well, those wait for `thyra sync`. To change
just one machine, edit its `Machine`, commit it, and run `thyra sync node-2`. If one of these commands is
interrupted, you can run it again to continue. They ask for the message of each commit, with a suggestion in
brackets (`chore(home): remove node-3`). With `--yes` nothing is asked, and they stop where only you can decide.

**`thyra node add`** does for new machines what [bootstrap](bootstrap.md#what-bootstrap-does) did for the first
ones.

We first list the settings that every machine gets, e.g. for the install disk, port names, networks, and
partitions. We then check that there's a cluster to join, i.e. that Kubernetes answers, and that etcd is healthy
if one of them will be a control plane.

Next, we build the boot ISOs, show the hardware of each machine you boot, and ask which settings it should get,
as well as the rest, while the disks are still untouched. If the machine is like the others, press Enter. If it
isn't, see [Different machines](#different-machines).

Lastly, we commit their Machines, and each of them installs once. It's done when the new machines are Ready, and
any new control planes are in etcd.

`--controlplanes 3` says how many control planes the cluster should have in total. If you leave it out, we ask
when there's a choice.

**`thyra node remove`** first checks that the cluster can do without the machine, and asks you to confirm. The
only control plane has to stay, and so does the one whose own address is the cluster's endpoint, until you
[move that](networks-and-disks.md#moving-the-endpoint). The machine is then drained, leaves etcd, wipes its
system disk, and turns itself off. Lastly, we remove its Kubernetes node, as well as its `Machine` in git, in a
commit of its own. Data on its other disks is kept.

**`thyra node replace`** takes a machine out in the same way, and waits for the one that takes its place. That
one gets the same name, role, static address, classes, extensions, and patches. We ask which machine it is:

- The same one reboots once it's wiped, and starts from its boot medium if that's still in it (`--reboot`
  answers this in advance). Some firmware keeps trying the wiped disk, so you may have to pick the medium in its
  boot menu. The machine keeps everything its `Machine` says. If the ISO on the medium is an old one, we tell
  you before anything is wiped.
- For another one, the old machine turns itself off, and you boot the new one from the ISO with that name. It
  doesn't get the patches that go by the old hardware, e.g. a port name by its MAC address, or a disk by its
  serial number. We tell you which ones those are.

### Different machines

The machines in a cluster don't have to be alike. For each one you add, `thyra node add` asks which settings it
should get:

```
     1. same       what every machine gets, as listed under Settings
     2. gpu        machineconfig/classes/gpu/, like node-4
     3. different  we ask about its disk, partitions, and port names
? Which settings should node-5 get? [1] ›
```

If you pick *different*, we ask for the install disk, the partitions, and what each port should be called. You
can still use the same partitions as the others if there's room for them.

Next, we ask what this type of machine should be called. If you give it a name, e.g. `gpu`, the settings are
saved in `classes/gpu/`, and you can pick them by that name for the next machine. This is called a class. If you
press Enter instead, the settings are only for this machine, and go in its own file under `spec.patches`.

| File | Contains |
| --- | --- |
| `classes/<class>/install.yaml` | the install disk |
| `classes/<class>/links.yaml` | the names of the ports |
| `classes/<class>/volumes.yaml` | the partitions |

The files only contain what's different from `common/`, so any other changes you make there still apply to every
machine. They're plain Talos documents, where `$patch: delete` removes a document that comes from `common/`.

You can also add other documents to the folder, e.g. a `SysctlConfig`, or create a class by hand. A machine can
have several classes, which are listed under `spec.classes` in its file.

To answer in advance you can use `--class gpu`, which applies to every machine you name. With only `--yes`, the
new machines get the same settings as the others.

We still suggest system extensions based on the hardware of each machine. If only some of the machines need one,
it's added to their own files instead of the class.

Note that we don't ask about networks, since they're the same for every machine. If the others have a VLAN on
`storage`, and the new machine doesn't have a port with that name, it can't join it, and you'll get a warning
about it.

`thyra bootstrap` doesn't ask about this. It uses the answers for the first machine for all of them, and only
asks again if the disks don't fit. If one of your machines is different, you should therefore add it with
`thyra node add` once the cluster is up and running.

Talos's share of the disk is decided when it's installed. To change it later, edit the class or the machine's
file, commit the change, and reinstall the machine with `thyra node replace`.

### A machine that is gone

A machine that doesn't answer can't be drained or wiped. If you say yes to take it out anyway (`--yes` alone
isn't enough), `remove` and `replace` do the rest without it. Another control plane takes it out of etcd, before
we remove it from Kubernetes and git.

Make sure you don't start it from its old system disk after that. The cluster's keys are still on it, so it
would try to join as it was. The boot ISO doesn't install over it either. With Talos on the disk it stops, and
says so on its screen. To wipe the disk and start over, pick *Reset system disk* in the ISO's boot menu (*Reset
Talos installation* on a machine without UEFI).

## Resetting a machine

`thyra node reset` wipes a machine without doing anything else. You usually want `thyra node replace` or
`thyra node remove` [instead](#adding-replacing-and-removing-machines), since they also take care of the rest of
the cluster.

By default, the machine is first drained and leaves etcd. It then wipes its whole system disk, including Talos,
and turns itself off. Git still has the machine afterwards, so `thyra plan` will want to install it again.

```sh
thyra node reset node-3
```

If you only want to wipe some of it, you can keep Talos on the disk, or wipe another disk

```sh
thyra node reset node-3 --system-labels-to-wipe STATE,EPHEMERAL --wait
thyra node reset node-3 --wipe-mode user-disks --user-disks-to-wipe /dev/nvme1n1
```

where the first one restarts the machine, and waits until it's in maintenance mode. To install it again after
that, start it from its boot medium. Thyra doesn't send a configuration to a machine in maintenance mode, since
it can't know who's answering.

If draining the machine or leaving etcd can't work, e.g. because the cluster is broken, you can skip this with
`--graceful=false`.

If the machine doesn't answer, we can't wipe it from here. Pick *Reset system disk* in the boot menu of the ISO
instead. `thyra bootstrap` then asks if the machine was wiped, since it may also just be turned off.

### The only control plane

The only control plane can't be replaced, since the cluster is on it. You can instead start a new cluster with
the same settings by running

```sh
thyra node reset node-1 --graceful=false --reboot
thyra bootstrap
```

and answering that you have 0 more machines. Note that this deletes everything in Kubernetes.

The machine keeps what its `Machine` says, so we only ask about what's missing, e.g. the disk if the selector
matches several. We also ask before anything is wiped. With `--advanced`, you can add
[partitions](networks-and-disks.md#partitions) and
[networks](networks-and-disks.md#networks-vlans-bridges-for-vms-and-subnets) if the cluster doesn't have any
yet.

## A hardware watchdog

A watchdog is a timer on the motherboard that restarts the machine if it hangs. Talos resets the timer
regularly, and if that hasn't happened for a minute, the machine is restarted.

`thyra bootstrap` looks for one on each new machine, and asks if you want to use it. If it doesn't find any, the
watchdog may be turned off in the firmware. On Intel boards the setting is often called TCO timer.

To add it to a cluster that's already running, turn it on in the firmware and create `common/watchdog.yaml`

```yaml
apiVersion: v1alpha1
kind: WatchdogTimerConfig
device: /dev/watchdog0
timeout: 1m
```

before you commit it and run `thyra sync`.
