# Backups

A cluster consists of three parts. The git repository has the configuration, `.thyra/` has the keys, and etcd has
the state of Kubernetes.

Your git host already has a copy of the first one. The keys are ignored by git though, and etcd only exists on
the control planes, so we need to back up those two ourselves.

## Creating a backup

With the cluster up and running, we can create a backup by running

```sh
thyra backup
```

which asks for a passphrase, and saves an encrypted file to your home folder. If you'd rather keep it somewhere
else, you can add a folder

```sh
thyra backup /Volumes/nas/thyra
```

Make sure to copy the file to another computer or disk, and to keep the passphrase somewhere else, e.g. in a password
manager. Nobody can open the backup without it, including you.

The state of Kubernetes changes all the time, so remember to create a new backup now and then.

Note that the data your pods keep on volumes isn't included, and needs a backup of its own. We also leave out
everything that can be created again, e.g. boot ISOs and the images in zot.

### In a script

A script can supply the passphrase on standard input

```sh
thyra backup /mnt/backups < ~/.config/thyra/backup-passphrase
```

If etcd doesn't answer, `thyra backup` stops with an error. You can use `--keys-only` to back up the keys without it.

## Restoring the keys

If you've lost the keys but the cluster is still running, e.g. because you have a new computer, you only need to
restore `.thyra/`.

We start by cloning the repository, before we restore the backup inside it

```sh
git clone https://github.com/example/home-cluster.git && cd home-cluster
thyra restore ~/thyra-home-2026-12-23-0800.tar.gz.age
```

If everything went well, you should now be able to see the cluster by running

```sh
thyra status
```

Before writing anything, `thyra restore` checks that the file is intact and that it belongs to this repository. It
never overwrites existing keys.

## Restoring the cluster

If the machines are gone or have been wiped, we also need to restore etcd.

First restore the keys as described above. This also gives us a snapshot of etcd, which we can then use to
bootstrap the cluster

```sh
thyra bootstrap --restore-etcd .thyra/snapshots/etcd-home-20261223T070000Z.snapshot
```

This is the same as a normal [bootstrap](bootstrap.md), except that etcd starts from the snapshot instead of from
nothing. You can use the boot media you already have, since the backup includes the tokens for them.

Kubernetes should then be back to how it was when the backup was created. Volumes on separate disks are left alone, so
the data on them should still be there.

If one of the machines is gone for good, remove its file from `machines/` and commit the change before you start.
Afterwards, you can remove it from Kubernetes by running

```sh
kubectl delete node <name>
```

If you use Multus, a pod might come back without its extra networks, which is explained in
[Networks and disks](networks-and-disks.md).

A snapshot only works together with the keys from the same cluster, since they're used to encrypt the *Secrets* in it.

## Rolling back a running cluster

You can also go back to an earlier snapshot, e.g. if etcd has lost most of its members, or if you've deleted something
you shouldn't have.

We can't restore a snapshot while etcd is running, so we first have to wipe every control plane by running

```sh
thyra node reset <name> --graceful=false --reboot
```

for each of them. We can then restore the snapshot in the same way as above.

## Without Thyra

A backup is a plain old tar archive, compressed with gzip and encrypted with [age](https://age-encryption.org). This
means that you can open it without Thyra by running

```sh
age -d thyra-home-2026-12-23-0800.tar.gz.age | tar xz
```

To restore the snapshot you can then use `talosctl bootstrap --recover-from`.
