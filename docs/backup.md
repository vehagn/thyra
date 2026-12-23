# Backups

What a cluster is made of is in three places. The git repository has its settings, `.thyra/` has its
keys, and etcd has all that Kubernetes knows. Git ignores `.thyra/`, and etcd is only on the control
planes, so those two need a backup:

```
thyra backup                        # thyra-<cluster>-<date>.tar.gz.age in your home folder
thyra backup /Volumes/nas/thyra     # or in another folder
```

That's one file, encrypted with a passphrase that you choose. Copy it to another computer or a disk,
and keep the passphrase somewhere else, e.g. in a password manager. Make one as soon as the cluster
is up, and a new one now and then, since etcd changes all the time.

A backup doesn't have what your pods keep on their volumes. Those need a backup of their own. It
also leaves out what we can make again: boot ISOs, rendered configs, zot's images, and your own
access files.

In a script, give the passphrase on standard input. If etcd doesn't answer, `thyra backup` stops with
an error rather than leave it out. `--keys-only` does leave it out.

```
thyra backup /mnt/backups < ~/.config/thyra/backup-passphrase
```

## The cluster runs, but its keys are gone

A new computer, say. Clone the cluster's repository, and get `.thyra/` back in there:

```
git clone https://github.com/example/home-cluster.git && cd home-cluster
thyra restore ~/thyra-home-2026-12-23-0800.tar.gz.age
thyra status
```

`thyra restore` never replaces keys that are there already. It checks the whole file before it writes
anything, and that it belongs to the repository you're in.

## The machines are gone, or wiped

Get the keys back as above, and start the cluster with etcd's snapshot from the backup. `thyra
restore` says what the file is called:

```
thyra bootstrap --restore-etcd .thyra/snapshots/etcd-home-20261223T070000Z.snapshot
```

That's a normal [bootstrap](bootstrap.md) of the machines in `machines/`, except that etcd starts
with what's in the snapshot instead of from nothing. Boot each machine from its boot medium. We ask
if they were wiped, and show which disks we wipe before we touch any. A machine only gets its config
with its own token, and the backup has those, so the boot media that you have still work.

Kubernetes then goes on from when the snapshot was made. Pods, Secrets, and what Flux has installed
are back, and `bootstrap/` isn't applied again. A disk that isn't Talos's own keeps what is on it,
so volumes there are found again. If a machine is gone for good, take it out of `machines/` and
commit that first, and run `kubectl delete node <name>` afterwards.

With Multus, a pod or VM that comes back before Multus does is missing its other networks until
you [start it again](networks-and-disks.md).

A snapshot only works with the keys of the cluster that it's from, since Kubernetes encrypts its
Secrets with one of them.

## Going back to a snapshot while the cluster runs

E.g. when etcd has lost most of its members, or something deleted what it shouldn't have. We never
restore over an etcd that runs, so wipe every control plane first, and then start it as above:

```
thyra node reset node-1 --graceful=false --reboot
thyra bootstrap --restore-etcd .thyra/snapshots/<file>
```

## Without Thyra

The file is a compressed tar archive, encrypted with [age](https://age-encryption.org), and
`thyra bootstrap --restore-etcd` does what `talosctl bootstrap --recover-from` does:

```
age -d thyra-home-2026-12-23-0800.tar.gz.age | tar xz
```
