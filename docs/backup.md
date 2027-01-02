# Backups

If you lose the keys to a Talos cluster there's no way to get back in, since there's no password to reset and no
shell to log in to. In this article we'll make sure that this doesn't happen to you, before we go through how to
restore the cluster if disaster strikes anyway.

A cluster consists of three parts

- The git repository — the configuration of the machines, and hopefully also most of what's running on them.
- The `.thyra/` folder — the keys, which git ignores.
- etcd — the current state of Kubernetes, including *Secrets* and everything else that isn't in git.

Your git host already has a copy of the first one. `thyra backup` takes care of the other two.

The backup also has the registry logins that you've saved for all of your clusters with
`thyra os registry-login --user`, since the machines need them as well.

Note that data your pods keep on volumes isn't included. For that you need something else, e.g.
[Velero](https://velero.io).

## Creating a backup

With the cluster up and running, we can create a backup by running

```sh
thyra backup
```

which asks for a passphrase to encrypt it with. You should then have a file called something like
`thyra-home-2026-12-23-0800.tar.gz.age` in your home folder. You can also save it somewhere else by adding a
folder

```sh
thyra backup /Volumes/nas/thyra
```

A backup on the same disk as the original isn't much of a backup, so make sure to copy the file to another
place. Nobody can open it without the passphrase, and this includes you, so keep that in e.g. a password
manager.

The keys rarely change, but the state of Kubernetes does so all the time. It's therefore a good idea to create a
new backup now and then.

### In a script

To create backups on a schedule, we can supply the passphrase on standard input

```sh
thyra backup /mnt/backups < ~/.config/thyra/backup-passphrase
```

If etcd doesn't answer, the command fails instead of leaving you with half a backup. If you only want the keys,
add `--keys-only`.

## Restoring the keys

If you have a new computer, but the cluster is still running, you only need to restore the keys.

We start by cloning the repository, before we restore the backup inside it

```sh
git clone https://github.com/example/home-cluster.git && cd home-cluster
thyra restore ~/thyra-home-2026-12-23-0800.tar.gz.age
```

With the keys in place, you should now be able to see how the cluster is doing by running

```sh
thyra status
```

Thyra never overwrites keys that are already there, and it refuses a backup that belongs to another cluster.
There's therefore no harm in trying.

If you want to replace the keys you have, move `.thyra/` out of the repository first. Don't just rename it, since
git only ignores a folder called `.thyra/`, and your old keys could end up in a commit.

## Restoring the cluster

If the machines are gone or have been wiped, we also have to restore etcd.

First, restore the keys as described above. This also gives you a snapshot of etcd in `.thyra/snapshots/`. We
then start the cluster in the same way as [the first time](bootstrap.md#bringing-up-the-machines), except that
we tell it to use the snapshot

```sh
thyra bootstrap --restore-etcd .thyra/snapshots/etcd-home-20261223T070000Z.snapshot
```

If you still have the old boot media you can use them again, since the backup includes their tokens.

Once the bootstrap is done, Kubernetes should be back to how it was when the backup was created. If you had
volumes on separate disks, and those disks survived, the data on them should still be there as well.

### Missing machines

If one of the machines didn't make it, remove its file from `machineconfig/machines/` and commit the change
before running the bootstrap.

Kubernetes still remembers the machine from the snapshot, so we have to remove it there as well by running

```sh
kubectl delete node <name>
```

### Multus

If you use Multus, a pod might come back without its extra networks. This is explained in
[Networks and disks](networks-and-disks.md#multus).

## Going back in time

You can also restore a snapshot to a cluster that's still running, e.g. if you've deleted something you
shouldn't have.

etcd can't be running while we do this, so we first have to wipe all the control plane nodes by running

```sh
thyra node reset <name> --graceful=false --reboot
```

for each of them. We can then restore the snapshot in the same way as above. Note that everything that's
happened in Kubernetes since the backup is lost.

## Without Thyra

A backup is a plain old tar archive, compressed with gzip and encrypted with [age](https://age-encryption.org).
If Thyra should disappear from the face of the earth, you can still open it by running

```sh
age -d thyra-home-2026-12-23-0800.tar.gz.age | tar xz
```

You can then use the snapshot with `talosctl bootstrap --recover-from`.
