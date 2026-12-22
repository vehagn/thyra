# Machines

## Adding, replacing, and removing machines

```
thyra node list             # every machine, as git, Talos, and Kubernetes see it
thyra node add node-4       # another machine, or several by name
thyra node replace node-2   # install a machine again, or put another one in its place
thyra node remove node-3    # take one out for good
```

The other machines are left alone. If git has changes for them as well, those wait for
`thyra sync`. To change just one machine, edit its `Machine`, commit it, and run
`thyra sync node-2`. If one of these commands is interrupted, you can run it again to continue.
They ask for the message of each commit, with a suggestion in brackets
(`chore(home): remove node-3`). With `--yes` nothing is asked, and they stop where only you can
decide.

**`thyra node add`** does for new machines what [bootstrap](bootstrap.md#what-bootstrap-does) did for the
first ones. They get the same settings as the others, e.g. for the install disk, port names,
networks, and partitions, so we list those and don't ask about them again. We then check that
there's a cluster to join, i.e. that Kubernetes answers, and that etcd is healthy if one of them
will be a control plane. Next, we build the boot ISOs, show the hardware of each machine you boot,
and ask for the rest while the disks are still untouched. Lastly, we commit their Machines, and
each of them installs once. It's done when the new machines are Ready, and any new control planes
are in etcd. `--controlplanes 3` says how many control planes the cluster should have in total. If
you leave it out, we ask when there's a choice.

**`thyra node remove`** first checks that the cluster can do without the machine, and asks you to
confirm. The only control plane has to stay, and so does the one whose own address is the
cluster's endpoint, until you [move that](networks-and-disks.md#moving-the-endpoint). The machine is then drained,
leaves etcd, wipes its system disk, and turns itself off. Lastly, we remove its Kubernetes node, as
well as its `Machine` in git, in a commit of its own. Data on its other disks is kept.

**`thyra node replace`** takes a machine out in the same way, and waits for the one that takes its
place. That one gets the same name, role, static address, classes, extensions, and patches. We ask
which machine it is:

- The same one reboots once it's wiped, and starts from its boot medium if that's still in it
  (`--reboot` answers this in advance). Some firmware keeps trying the wiped disk, so you may have
  to pick the medium in its boot menu. The machine keeps everything its `Machine` says. If the ISO
  on the medium is an old one, we tell you before anything is wiped.
- For another one, the old machine turns itself off, and you boot the new one from the ISO with
  that name. It doesn't get the patches that go by the old hardware, e.g. a port name by its MAC
  address, or a disk by its serial number. We tell you which ones those are.

### A machine that is gone

A machine that doesn't answer can't be drained or wiped. If you say yes to take it out anyway
(`--yes` alone isn't enough), `remove` and `replace` do the rest without it. Another control plane
takes it out of etcd, before we remove it from Kubernetes and git.

Make sure you don't start it from its old system disk after that. The cluster's keys are still on
it, so it would try to join as it was. The boot ISO doesn't install over it either. With Talos on
the disk it stops, and says so on its screen. To wipe the disk and start over, pick *Reset system
disk* in the ISO's boot menu (*Reset Talos installation* on a machine without UEFI).

## Resetting a machine

To install a machine again, or to take it out for good, use `thyra node replace` and
`thyra node remove` (see [Adding, replacing, and removing machines](#adding-replacing-and-removing-machines)): they see to the rest
of the cluster too. `thyra node reset <name>` is the wipe alone, with Talos's reset, as
`talosctl reset` and topf's `reset` do. By default it drains the node, leaves etcd (a
control plane), wipes the whole system disk, Talos included, and shuts the machine down. It
finds the machine at the head, reaches it with a certificate minted from the bundle, asks
before it starts (`--yes` doesn't), and forgets the machine in the state folder. Git still
lists it, so the next plan installs it again when it enrols.

```
thyra node reset node-3                       # wiped and turned off
thyra node reset node-3 --system-labels-to-wipe STATE,EPHEMERAL --wait
                                              # Talos stays installed, boots into maintenance mode
thyra node reset node-3 --wipe-mode user-disks --user-disks-to-wipe /dev/nvme1n1
```

`--graceful=false` skips the drain and leaving etcd, for a broken cluster or the last
control plane. A machine in maintenance mode gets a config only through enrolment: Thyra
never sends one over the unauthenticated maintenance API, so to install it again, boot it
from its boot medium.

The only control plane can't be replaced, since the cluster is on it. To start a new cluster
there with the same settings, reset it and run bootstrap again. It is asked about like a new
machine once it has booted from its boot medium, but keeps what its `Machine` says. So
bootstrap asks only what git leaves open, such as the disk where the install selector picks
several, and before it wipes one:

```
thyra node reset node-1 --graceful=false --reboot
thyra bootstrap                               # 0 more machines
```

`thyra node reset` can't wipe a machine that doesn't answer. Pick *Reset system disk* in the ISO's
boot menu instead. `thyra bootstrap` then asks if the machine was wiped, since it may also just be
turned off.

With `--advanced`, it also asks about [partitions](networks-and-disks.md#partitions) and
[networks](networks-and-disks.md#networks-vlans-bridges-for-vms-and-subnets), if the cluster doesn't have any yet.

## Hardware

Talos picks its install disk, names its links and loads its drivers by what it finds on
the machine, through the CEL selectors in your documents. `thyra hardware` finds the same
things first, from any Linux the machine boots (a Debian or Ubuntu live image, a rescue
system), so the documents can be written for the hardware and checked against it before
Talos ever runs there.

```
# on the machine, booted into a live Linux, with the linux-amd64 (or -arm64) binary
# (a release's, or build/thyra-linux-amd64 from just thyra install)
sudo ./thyra hardware report --name node-1     # node-1-hardware.yaml, and a summary

# on your workstation, in the cluster's repository
thyra hardware check node-1-hardware.yaml       # exits 1 when something would fail
```

The report reads the SMBIOS UUID (what Thyra knows the machine by, as Talos decodes it),
the firmware (UEFI, Secure Boot, Setup Mode), CPU, memory and ECC counters, the TPM (its
PCR banks and the key types it takes), every disk with its SMART health, every physical
link, PCI devices with their drivers, and watchdogs. It changes nothing and starts no
self-test. Disks and links carry the field names of Talos's selectors (`disk.model`,
`disk.transport`, `link.bus_path`, `link.permanent_addr`) and are read the way Talos
reads them (the same libraries and sysfs files), so a selector written against the
report matches on Talos. The kernel's names for disks (`nvme0n1`) are there to recognise
them by, not to select by: the kernel numbers disks in the order it finds them.

`thyra hardware check` renders the machine's config with throwaway secrets and runs
Talos's own CEL against the report: the install disk must be exactly one, and not the
stick the live Linux ran from; each volume's disk selector; each `LinkAliasConfig` must
match exactly one link (Talos skips one that matches more); the UUID against
`machines/`, the architecture, Secure Boot and the TPM; system extensions the hardware
probably wants that the schematic lacks (microcode, GPU drivers, NIC firmware); and disk
and memory health. A report is matched to its Machine by UUID, else by name; a machine
not in `machines/` yet is checked as `--role` (controlplane by default) in `--class`.

Serial numbers and MACs are in the report: keep reports out of a public repository if
that matters to you.

### A hardware watchdog

A watchdog on the board restarts a machine that hangs so hard that nothing else can: Talos
pings it, and after a minute without a ping it resets the board. Bootstrap looks for one on
each machine while that waits, names what it finds, and asks whether to use it. When it finds
none, the watchdog may be turned off in the firmware (on Intel boards the setting is often
called TCO timer). In a cluster that runs already, turn it on there, add this as
`common/watchdog.yaml`, commit it and run `thyra sync`:

```yaml
apiVersion: v1alpha1
kind: WatchdogTimerConfig
device: /dev/watchdog0
timeout: 1m
```
