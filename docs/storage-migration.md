# Moving the TrueNAS pool into the Talos cluster

Status: **deferred** (2026-12-11). Vegard is installing TrueNAS on bare metal instead; this plan
is kept for a later move. Research only; every command in sections 1 and 2
is read-only.

Today Cantor (ASUS PRIME N100I-D D4, N100, 32 GB) runs Proxmox. On it, a TrueNAS VM owns
`pool-0`: five WD Red Plus 8 TB in one RAID-Z2 vdev. The old cluster mounts
`192.168.1.117:/mnt/pool-0/data` (and `data/media`, `data/media/audiobooks`, `.../podcasts`)
over NFS. Cantor also runs the old cluster's `ctrl-02` VM and holds the Sonarr, Radarr and
Lidarr config volumes on Proxmox's own `local-zfs`, which is not part of `pool-0`.

The goal is to make that box a fifth Talos node in the new cluster, with `pool-0` imported as
it is, and to lose nothing on the way.

## Recommendation

1. **Make Cantor a Talos worker with the ZFS extension and import `pool-0` unchanged.** No
   data is copied: the disks keep their ZFS labels and Talos imports the pool where it lies.
   Feature flags are not a problem as long as TrueNAS is on an OpenZFS no newer than Talos's
   (see below), and nobody runs `zpool upgrade`.
2. **Go in two hops.** First swap the TrueNAS VM for a Talos VM on the same Proxmox host,
   with the same disks passed through. Rollback is then "stop one VM, start the other".
   After a few weeks of soak, move Talos onto bare metal and retire Proxmox.
3. **Serve the existing data as plain files, not as OpenEBS volumes.** Export the existing
   datasets with a kernel NFS server pod (Talos ships `nfsd` as a module). Use OpenEBS ZFS
   LocalPV only for *new* volumes under a dedicated parent dataset (`pool-0/k8s`). Importing
   the 20 TB media dataset into OpenEBS gains nothing and puts it one `kubectl delete pvc`
   away from `zfs destroy` (the upstream import guide even uses `reclaimPolicy: Delete`).
4. **Yes, Cantor should leave Proxmox in the end.** Once `ctrl-02` retires with the old
   cluster, the only thing left on it is storage, and Proxmox would just be a second OS to
   patch and a layer between ZFS and the disks. Keep Proxmox only for the first hop.
5. **Back up what can't be replaced before touching anything.** RAID-Z2 is not a backup,
   and this move is the moment to find out what has no second copy.

## Verified facts

| Fact | Source |
|---|---|
| Talos v1.14.7 uses pkgs `v1.14.0-66-ga1a4897`; the ZFS extension there is **OpenZFS 2.4.4** | `pkg/machinery/gendata/data/pkgs` at v1.14.7; extensions `Pkgfile` (`ZFS_DRIVER_VERSION: 2.4.4`) |
| The extension's `zfs-service` runs `zpool import -fal` when `/dev/zfs` appears: it **force-imports every pool it can see**, loads keys, mounts. On stop it runs `zfs unmount -au` then `zpool export -a`, bounded to 8 s | `storage/zfs/zfs-service/main.go`, `zfs-service.yaml` in siderolabs/extensions |
| The module is loaded with a `KernelModuleConfig` document (Talos 1.14 multi-doc kind, `parameters` for e.g. `zfs_arc_max`) | `pkg/machinery/config/types/runtime/kernel_module.go` |
| Pools must mount under `/var/...`; the rest of the root is read-only. Existing pools "are automatically detected and used"; turn off `sharenfs`/`sharesmb`, and SELinux `context` properties may need `none` | extension README |
| Talos kernel: `CONFIG_NFSD=m`, `CONFIG_NFSD_V4=y` (kernel NFS server available as a module); `CONFIG_SMB_SERVER` off (Samba in userspace is fine) | siderolabs/pkgs `kernel/build/config-amd64` at a1a4897 |
| TrueNAS 25.10 ships OpenZFS 2.3.x (2.3.9 by 25.10.7); TrueNAS 26 and 27 (released 8 Dec 2026) ship OpenZFS 2.4 | TrueNAS 25.10 version notes; Phoronix |
| NFSv4 ACLs (`acltype=nfsv4`) on Linux are a TrueNAS patch, not upstream OpenZFS ("not yet supported on Linux") | TrueNAS forum thread on NFSv4 ACLs on Linux; OpenZFS docs |
| OpenEBS ZFS LocalPV runs the host's `zfs` through `chroot /host` (`zfs.bin` in the chart), so on Talos set `zfs.bin=/usr/local/sbin/zfs`; userland then matches the kernel module | zfs-localpv chart `templates/zfs-node.yaml`, `values.yaml` |
| On Talos, workers may not set their own taints (NodeRestriction) | `KubeNodeConfig` docs in Talos 1.14 |
| Official TrueNAS CSI driver exists (`truenas/truenas-csi`, NFS/iSCSI/NVMe-oF, TrueNAS 25.10+) | github.com/truenas/truenas-csi |

Compatibility rule: a pool imports read-write on any OpenZFS that knows every *active*
feature. TrueNAS ≤ 27 (OpenZFS ≤ 2.4) into Talos 1.14 (2.4.4) is fine. It breaks if TrueNAS is
updated to a release on OpenZFS 2.5 **and** the pool is upgraded, so do not update TrueNAS
before the move, and dismiss the "upgrade pool" prompt.

## Options compared

| | ZFS on a Talos node (recommended) | Keep TrueNAS, consume via CSI/NFS | Rook-Ceph on the HDDs |
|---|---|---|---|
| Data move | None, import in place | None | Full wipe; 20+ TB copied out and back |
| GitOps | Talos docs via Thyra, exports and jobs via Flux | TrueNAS config lives in its database | Yes |
| Rollback | Swap back to TrueNAS (pool is portable) | n/a | Hard |
| You lose | TrueNAS UI, its alerts, SMART tests, snapshot and replication tasks: rebuild them (section 6) | Nothing | — |
| Fit | One box, five disks: exactly what ZFS is for | Also fine; a second OS to run | Single host, 5 OSDs need `failureDomain: osd`, ~4 GB RAM per OSD; no redundancy across hosts anyway |

Keeping TrueNAS (bare metal, plain NFS PVs or `truenas-csi`) is the lowest-risk option and
remains the fallback. The ZFS-on-Talos route wins on "GitOps everything" and one fewer
appliance, at the cost of rebuilding the chores TrueNAS does for you.

## 1. Check first (read-only)

Paste the outputs somewhere safe; several later steps depend on them.

**On the Proxmox host (Cantor):**

```sh
qm list; pct list                       # what else runs here
qm config <truenas-vmid>                 # hostpci* = controller passthrough; scsiN/sataN=/dev/disk/by-id/... = disk passthrough
lspci -nnk | grep -iA3 'sata\|sas\|raid'  # which controller; driver vfio-pci if passed through
lsblk -o NAME,SIZE,MODEL,SERIAL,WWN      # if the 8 TB disks show up here, it is disk passthrough
zpool list                               # must show rpool only, never pool-0
```

The board has one SATA port, one M.2 (Gen3 x2) and a PCIe x1 slot, so five HDDs need an add-in
controller (M.2 or PCIe ASM1166/JMB585 or an HBA). Note which, and where the Proxmox boot disk
sits: it decides whether Talos can get its own install disk on bare metal.

With **disk** passthrough the host kernel also sees the pool. Proxmox only auto-imports pools
in its cachefile, but never run `zpool import pool-0` on the host while TrueNAS runs.

**In the TrueNAS shell:**

```sh
cat /etc/version; zfs version
zpool status -v pool-0                   # all ONLINE, 0 errors, date of last scrub
zpool get all pool-0 > /tmp/pool-props.txt
zpool get all pool-0 | grep 'feature@' | grep -v disabled
zpool get altroot,multihost,cachefile pool-0   # multihost must be off (Talos has no hostid)
zfs list -r -o name,used,avail,refer,mountpoint pool-0
zfs list -t volume -r pool-0             # zvols? (VM disks, iSCSI)
zfs get -r -s local all pool-0 > /tmp/local-props.txt
zfs get -r encryption,keyformat,keylocation,encryptionroot pool-0
zfs get -r acltype,aclmode,xattr,casesensitivity,sharenfs,sharesmb pool-0
zfs get -r -s local mountpoint pool-0    # any dataset with its own mountpoint
for d in /dev/sd?; do smartctl -H -A $d | grep -E 'result|Realloc|Pending|Offline_Unc|CRC'; done
midclt call sharing.nfs.query | jq '.[].path'
midclt call sharing.smb.query | jq '.[].path'
midclt call pool.snapshottask.query | jq '.[] | {dataset, schedule, lifetime_value, lifetime_unit}'
midclt call replication.query | jq length; midclt call cloudsync.query | jq length
midclt call app.query | jq '.[].name'    # TrueNAS apps keep data in pool-0/.ix-apps
midclt call systemdataset.config | jq .pool   # system dataset on pool-0 blocks export
midclt call user.query '[["builtin","=",false]]' | jq '.[] | {username, uid}'
```

What the answers mean:

- **Features**: every enabled/active feature must appear in `zpool upgrade -v` on Talos
  (run it from a debug pod on a lab Talos node with the ZFS extension). On OpenZFS ≤ 2.4 this
  holds.
- **Encryption**: if any dataset is encrypted, export the keys (Storage → pool → Export Keys,
  and the config backup with the secret seed). TrueNAS keeps `keylocation=prompt` and feeds the
  key itself; on Talos the import succeeds but those datasets stay locked until a
  `zfs load-key` is run. Decide where the key lives before the move.
- **`acltype=nfsv4`** (the SMB preset): upstream Linux ZFS doesn't enforce NFSv4 ACLs, so
  only the mode bits apply. Nothing is lost, but access can change. Plan `acltype=posix` plus
  `chown`/`chmod` for those datasets, and test with a copy first.
- **SMART**: with the controller passed through, `smartctl` works in the VM; with
  disk passthrough run it on the host. Any pending or reallocated sectors: replace that disk
  *before* the move, not during.
- **Apps, zvols, system dataset**: each needs a plan (move system dataset to `boot-pool`;
  apps go to the cluster).

## 2. Back up first

1. **Decide what is irreplaceable** (photos, documents, app configs) versus re-acquirable
   (media). Size it: `zfs list -o name,used -r pool-0`.
2. **Two copies of the irreplaceable set outside `pool-0`**: an external disk (a single-disk
   pool and a TrueNAS replication task, or `zfs send -R pool-0/x@pre-talos | zfs recv`) and
   one offsite (TrueNAS Cloud Sync or restic to Backblaze B2 / a Hetzner Storage Box).
   **Restore a few files from each** to prove they work.
3. **TrueNAS config backup** (System → General → Manage Configuration → Download, *include the
   password secret seed*) and the encryption key export, kept off the box.
4. **Proxmox**: `vzdump` the TrueNAS VM (its boot disk only; the passed-through disks are not
   included) and the `ctrl-02` VM, and copy the `local-zfs` volumes the old cluster uses
   (`vm-9999-pv-sonarr`, `-radarr`, `-lidarr`). Save `/etc/pve`.
5. **Scrub and wait for it to finish clean** (`zpool status` shows `0B repaired`, no errors).
6. **Checksums for the irreplaceable set**, so you can prove nothing changed:
   `cd /mnt/pool-0/<ds> && find . -type f -print0 | xargs -0 sha256sum > /root/<ds>.sha256`
   (keep a copy off the box). A scrub on the other side verifies every block anyway; this is
   for peace of mind and catches a wrong mount.

## 3. Rehearse in the lab

Before the real disks, run the whole cutover on throwaway data:

- A TrueNAS VM of **the same version** with five small virtual disks, `pool-0` in RAID-Z2,
  datasets shaped like the real ones (same `acltype`, encryption, a local mountpoint).
- Export it as in step 5 and import it into a Talos 1.14.7 VM with the ZFS extension and the
  same Talos documents planned for Cantor. Check the mounts, the NFS export, the OpenEBS
  volume, the rollback (import back into TrueNAS) and `--rewind-to-checkpoint`.

This fits the Thyra lab harness (`just lab ...`) and catches the two things most likely to
surprise: where the datasets mount, and how `zfs-service` behaves when a mount or key load
fails (it `log.Fatal`s and is restarted until it succeeds).

## 4. Prepare the cluster side

**Thyra and Talos config (one change needed in Thyra first):**

- **Per-machine schematic.** Today one `SCHEMATIC_ID` in `versions.env` feeds the install
  image and every upgrade (`rollout.go` builds `metal-installer/<SCHEMATIC_ID>`). The storage
  node needs its own schematic with `siderolabs/zfs` (plus `intel-ucode`, `i915` if wanted, and
  the NIC firmware for Cantor's Realtek 1 GbE). Without this, the first Talos upgrade would
  reinstall Cantor *without ZFS*: the pool isn't lost, but storage is down until fixed.
  Suggested shape: `talos/schematics/<name>.yaml`, a `schematic: storage` field in
  `machines.yaml`, and `SCHEMATIC_ID_<NAME>` vars, with the plan showing a schematic change as
  an upgrade as it already does.
- **`talos/nodes/<storage-node>/`** (worker):
  - `install.yaml`: override `diskSelector` to match the Talos disk **by serial**. The common
    selector has `wipe: true`; it must never be able to match an HDD.
  - `zfs.yaml`: `KernelModuleConfig` `zfs` with `parameters: [zfs_arc_max=12884901888]`
    (12 GiB; leaves room for pods on 32 GB), and `KernelModuleConfig` `nfsd`.
  - `KubeNodeConfig` labels, e.g. `storage: zfs`, for node affinity. Workers can't set their
    own taints, so either apply a `NoSchedule` taint once by hand (or have Thyra do it) or
    simply don't taint; pods that need the disks pin themselves with affinity.
- **Rook-Ceph**: list the H5 NVMe devices explicitly and keep the storage node out of the
  Ceph node list. Never `useAllDevices`.
- **Gates**: add a gate for the storage node's rollouts (pool `ONLINE`, no resilver or scrub
  running), and run `zpool export` before Thyra reboots it, since the extension only gets 8 s.

**Flux:**

- `nfs-server`: privileged pod, `hostNetwork`, pinned to the storage node, NFSv4-only (just
  TCP 2049, no rpcbind), `rpc.nfsd` + `rpc.mountd` from a small Alpine `nfs-utils`
  Containerfile. `hostPath` `/var/mnt/pool-0` with `mountPropagation: HostToContainer`.
  Exports in a ConfigMap. Pods on the storage node itself use `hostPath` rather than
  loopback NFS.
- Consumers: static NFS PVs (or `csi-driver-nfs`) pointing at a stable name, e.g.
  `nas.<domain>`, not an IP. The export path changes from `/mnt/pool-0/data` to
  `/var/mnt/pool-0/data`.
- `openebs/zfs-localpv` with `zfs.bin=/usr/local/sbin/zfs`, a StorageClass with
  `poolname: pool-0/k8s`, `reclaimPolicy: Retain` and the storage node in `allowedTopologies`.
- Samba only if desktops use SMB: a userspace Samba pod on `hostNetwork` port 445.
- The chores in section 6.

## 5. Cutover, hop 1: Talos VM on Proxmox

Order matters. Each step lists its rollback.

1. **Move the old cluster's apps to the new cluster first, still using TrueNAS NFS.** That
   separates "apps move" from "storage moves". Then stop every consumer of `pool-0`
   (scale to zero), so nothing writes during the move.
2. **TrueNAS: move the system dataset to `boot-pool`**, stop apps, stop NFS/SMB services.
3. **Fix mountpoints for Talos.** TrueNAS imports with `altroot=/mnt`, so `pool-0` normally
   mounts at `/pool-0` without it, which fails on Talos's read-only root:
   ```sh
   zfs snapshot -r pool-0@pre-talos
   zfs set mountpoint=/var/mnt/pool-0 pool-0      # children inherit; fix any with a local mountpoint
   zfs set sharenfs=off sharesmb=off pool-0       # only if they were set
   zpool checkpoint pool-0
   ```
   *Rollback:* `zfs inherit mountpoint pool-0`.
4. **Export**: Storage → `pool-0` → Export/Disconnect. **Untick "Destroy data on this pool"**
   and **untick "Delete saved configurations"** (keeps shares and tasks for a rollback).
   Then shut down the TrueNAS VM and set it to not start at boot (`qm set <id> --onboot 0`).
   *Rollback:* start the VM, Storage → Import Pool.
5. **Create the Talos VM** with exactly the passthrough TrueNAS had (`hostpci` controller, or
   the same `/dev/disk/by-id` disks), a small virtual install disk, and a NIC on the node VLAN.
   Never run both VMs with the disks at the same time: `zfs-service` force-imports.
6. **Enrol it through Thyra** as the storage node. On first boot with the module loaded,
   `zfs-service` imports `pool-0`.
7. **Verify** from a debug pod
   (`kubectl -n kube-system debug -it --profile sysadmin --image=alpine node/<node>`, then
   `chroot /host`):
   ```sh
   zpool status pool-0; zfs list -r -o name,used,mountpoint,mounted pool-0
   cd /var/mnt/pool-0/<ds> && sha256sum -c --quiet /path/to/<ds>.sha256
   zpool scrub pool-0          # let it finish; expect 0 errors
   ```
8. **Bring up NFS, repoint consumers**, scale apps back up.

**Rollback at any point in hop 1:** scale consumers down, stop the NFS pod,
`zpool export pool-0` from the debug pod, shut down the Talos VM, start the TrueNAS VM,
`zfs inherit mountpoint pool-0`, import. If something went badly wrong on the Talos side,
import with `zpool import --rewind-to-checkpoint pool-0` instead: it puts the whole pool back
exactly as it was at step 3, **discarding everything written since**.

**Discard the checkpoint** (`zpool checkpoint -d pool-0`) after a few days of normal use.
While it exists, freed space isn't reclaimed and vdev changes are blocked. Keep
`@pre-talos` snapshots as long as space allows.

## 6. What TrueNAS did that now needs a replacement

| TrueNAS did | In the cluster |
|---|---|
| Scheduled scrubs | Monthly CronJob on the storage node: `chroot /host zpool scrub pool-0` |
| SMART tests and alerts | `smartctl_exporter` DaemonSet (privileged) + Prometheus alerts; Talos has no smartd |
| Pool health alerts | node-exporter ZFS metrics or `zfs_exporter`, alert on pool state and errors |
| Periodic snapshots | `zrepl` (snapshots, pruning, replication) or a small CronJob script |
| Replication / Cloud Sync | `zrepl` to an offsite ZFS target, or restic/kopia to B2 |
| Users and permissions | Numeric UIDs/GIDs in Git; files keep their owners |
| UPS shutdown | `nut-client` extension (already planned for the H5s) |

Do these **before** the soak, not after: the soak is when you want alerts.

## 7. Hop 2: bare metal, Proxmox gone

After two to four weeks without surprises:

1. Rehouse the box (Node 304) as a separate step, with TrueNAS or the Talos VM still in
   charge, so only one thing changes at a time.
2. Export `pool-0` from the Talos VM, shut Proxmox down.
3. **Physically disconnect or wipe the Proxmox disk** before Talos boots on bare metal.
   Proxmox's root is ZFS (`rpool`), and `zfs-service` force-imports *every* pool it finds,
   including `rpool`, with datasets that want to mount at `/`. Copy anything you still want
   from it first (backups from step 2).
4. Install Talos to the chosen disk (selector by serial), using the same node documents minus
   the VM specifics. The pool imports as before.
5. Rollback from here: TrueNAS installed on any disk or USB stick, restore the config backup,
   import `pool-0`. The pool doesn't care which OS had it last.

## 8. Never

- `zpool upgrade pool-0`, on either side, until TrueNAS is gone for good.
- Two systems with access to the disks at once (`zfs-service` uses `-f`).
- `zfs destroy`, `wipefs` or `zpool create` from a debug pod on the storage node without
  reading the device names twice.
- A PV for existing data with `reclaimPolicy: Delete`.
- `talosctl reset` on the storage node without `--system-labels-to-wipe` limited to
  `STATE`,`EPHEMERAL`.

## Open questions for Vegard

1. TrueNAS version, and controller vs disk passthrough (section 1 answers both).
2. Which datasets are irreplaceable, how big, and where the backups go.
3. Encryption, SMB shares, TrueNAS apps or zvols in use?
4. Does Cantor get a NIC on the new node VLAN, and a spare disk for Talos?
5. OK to add per-machine schematics to Thyra (needed before Cantor joins)?
