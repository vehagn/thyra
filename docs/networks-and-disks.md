# Networks and disks

## Addresses: DHCP or static

A machine has to keep its address. Thyra uses the one in its `Machine` to reach it, and the address of the first
control plane is also the cluster's endpoint, unless you pick a
[shared one](#networks-vlans-bridges-for-vms-and-subnets).

By default the machines use DHCP, so make sure to reserve an address for each of them in your DHCP server. If an
address ends up at another machine, Thyra recognises this by its UUID, and leaves that machine alone.

You can also use static addresses with `thyra init --addresses static`. We then ask for the address, gateway,
and DNS servers of each new machine before it's installed, and suggest the ones it got from DHCP. The answers
are saved under `spec.patches` in its `Machine`

```yaml
patches:
  - apiVersion: v1alpha1
    kind: LinkAliasConfig            # the port, by its MAC address
    name: lan
    selector:
      match: mac(link.permanent_addr) == "00:1e:06:45:00:02"
  - apiVersion: v1alpha1
    kind: LinkConfig
    name: lan
    addresses:
      - address: 192.168.1.203/24
    routes:
      - gateway: 192.168.1.1
  - apiVersion: v1alpha1
    kind: ResolverConfig
    nameservers:
      - address: 192.168.1.1
```

As soon as one port has a `LinkConfig`, Talos no longer uses DHCP on the others by itself. We therefore add a
`DHCPv4Config` for those that need it. Make sure to keep the address out of your DHCP server's pool, or reserve
it there.

`thyra node address <name>` does the same for a machine that's already in the cluster. It reads what DHCP gave
the machine over the Talos API, asks for the gateway and DNS servers, and writes it into the machine's file.
Next, commit that and run `thyra sync`, which changes the network without a reboot. The machine keeps its
address, since etcd and Cilium find it there. To give it another one, remove the machine and add it again.

## Moving the endpoint

The cluster's endpoint is also the issuer of the tokens that pods get for the Kubernetes API, and the API server
only accepts tokens from its own issuer. If you change `endpoint` once the cluster is up and running, it turns
down the tokens that pods already have until they're renewed, which takes up to an hour. Cilium, Flux, and
everything else that talks to Kubernetes is cut off until then. To avoid this, keep the old endpoint as the
issuer in `controlplane/issuer.yaml`:

```yaml
apiVersion: v1alpha1
kind: KubeServiceAccountConfig
issuer:
  issuerURL: https://192.168.1.203:6443 # the endpoint so far
```

It's only a name, so nothing has to answer there any more. Commit it together with the new endpoint, and run
`thyra sync`. If it's missing, `thyra sync` stops before it changes anything.

## Networks: VLANs, bridges for VMs, and subnets

By default, Talos runs DHCP on every port, and uses 10.244.0.0/16 for pods and 10.96.0.0/12 for services. With
`--advanced`, `thyra bootstrap` also asks about your networks. It does so once the first machine's ports have
names, and before any disk is wiped. We then settle

- whether VMs should be able to join `lan`, and who should use each of the other ports. That's either the
  machines (e.g. for storage), VMs, both, or nobody. If it's the machines, we also need their subnet there, or
  `dhcp`.
- which VLANs there are, by their IDs, with a name for each, the port that carries it, and who uses it.
- which network Kubernetes and etcd should use, if the machines are on several.
- an address for the Kubernetes API which the control planes share. It becomes the cluster's endpoint, and stays
  reachable when one of them is down.
- the subnets for pods and services, which are hard to change later.

Next, we ask which address each machine should have on every network with a subnet, and suggest the same host
part as it has on `lan`. The machine then tries its networks while its disks are untouched. If Thyra can't reach
it there within a minute, Talos goes back to the network it had, and we ask again. `thyra init --advanced` only
asks whether you want any of this, and leaves the rest to `thyra bootstrap`.

The result is plain Talos documents. To change them later, edit them, commit, and run `thyra sync`, which has
each machine try them in the same way.

| File | Holds |
| --- | --- |
| `common/networks.yaml` | the VLANs, a bridge `br-<name>` for each network that VMs can join, the ports that use DHCP, the subnet that Kubernetes uses, as well as the subnets for pods and services |
| `controlplane/etcd.yaml` | the subnet that etcd uses |
| `controlplane/vip.yaml` | the address that the control planes share |
| `controlplane/issuer.yaml` | the endpoint so far, if the cluster is already up and running, so that its pods' tokens stay valid when that [moves](#moving-the-endpoint) to the shared address |
| `machines/<name>.yaml` | the machine's own addresses, as well as the MAC address that a bridge takes from its port, so that the machine keeps its DHCP lease |
| `bootstrap/10-cilium.yaml` | the values that Cilium needs to leave Multus and the VMs' VLANs alone, and to find the machine's address on a bridge |

If Flux takes over Cilium, its `HelmRelease` needs the same values.

VMs join a network through its bridge. With [Multus](https://github.com/k8snetworkplumbingwg/multus-cni)
installed, we name that bridge in a `NetworkAttachmentDefinition`, and the VM then names that as one of its
networks:

```yaml
apiVersion: k8s.cni.cncf.io/v1
kind: NetworkAttachmentDefinition
metadata:
  name: iot
spec:
  config: |
    {
      "cniVersion": "0.3.1",
      "name": "iot",
      "type": "bridge",
      "bridge": "br-iot"
    }
```

The VM asks the DHCP server on that network for its address, whereas a pod needs an `ipam` in there as well.
Talos already has the plugins `bridge` and `host-local`, and you can find an example with both in
`hack/lab/pods/guest.yaml`. Thyra doesn't install Multus or KubeVirt. Note that Multus's own manifest only gives
its daemon 50 MiB of memory, so make sure to raise that limit. Also note that the `bridge` plugin turns off IPv6
router advertisements on a bridge once something joins it, so a machine shouldn't depend on those for its
address on `br-lan`.

Note that a pod can start before Multus on a newly installed machine, e.g. after `thyra node replace` or when
[restoring a backup](backup.md). It's then only connected to the cluster's own network. To fix this you can
delete the pod, or restart the virtual machine if it's one of those.

If the cluster is already up and running, `thyra bootstrap --advanced` asks the same questions, except about
what can't change any more. That's the subnets for pods and services, and the network that Kubernetes and etcd
use. Every machine has to answer, since we read their ports. We then commit the result, leave the machines as
they are, and list what's left for you to do:

1. Give Cilium the new values, either in its `HelmRelease` or with `cilium upgrade`, and restart it. Make sure
   to do this first if VMs can join `lan`. With `forceDeviceDetection`, Cilium follows a machine's address to
   the bridge by itself. Without it, the machine's pods can't reach anything outside the cluster once the
   address has moved.
2. Run `thyra sync`. The machines don't reboot. If you use Flannel, and VMs can join `lan`, restart Flannel
   afterwards, since it stays on the port that had the address when it started.
3. If the control planes now share an address, set it as `endpoint` in `cluster.yaml`, commit, and run
   `thyra sync` again. Thyra reaches Kubernetes through the endpoint, so one of the control planes needs to have
   the address by then.

## Encryption between pods

Traffic between pods on different machines is only encrypted if the apps do it themselves, whereas Kubernetes, etcd, and
the Talos API always use TLS.

With `--pod-encryption`, or a yes to the question in `thyra init --advanced`, Cilium encrypts it with
[WireGuard](https://docs.cilium.io/en/stable/security/network/encryption-wireguard/). Flannel can't do that, so
we only ask if you've picked Cilium.

The result is these values in `bootstrap/10-cilium.yaml`

```yaml
encryption:
  enabled: true
  type: wireguard
```

Each machine makes its own key and shares the public half through Kubernetes, so there are no keys to
keep. The machines need to reach each other on UDP port 51871.

It costs some CPU and speed. We haven't measured how much, though it's most likely to show on a fast
network, e.g. 10 Gb/s. Note that it leaves out

- traffic to a machine's own address, which includes pods with `hostNetwork: true`. Ceph is one
  of those if you run it that way, and has its own setting for encryption. Cilium can include the
  machines with `nodeEncryption`, though that's in beta, and it skips the control planes.
- the VMs' and pods' other networks, i.e. those that they join through a bridge and Multus.
- traffic between pods on the same machine, which never leaves it.

If the cluster is already up and running, give Cilium the values above, either in its `HelmRelease` or
with `cilium upgrade`. We can then restart it, and check that it works by running

```sh
kubectl -n kube-system rollout restart daemonset/cilium
kubectl -n kube-system exec daemonset/cilium -- cilium-dbg encrypt status
```

which should say `Wireguard`, and have one peer for each of the other machines.

## Partitions

By default, Talos uses the whole install disk for container images, logs, and etcd's data. With `--advanced`,
`thyra bootstrap` asks how much of it Talos should use, right after you've picked the first machine's install
disk. The rest of that disk, and the other disks, can then hold volumes for your own data. For each volume, we
ask for

- its name, e.g. `data`.
- the disk it should be on, and how big it should be. Press Enter to give it all that's left.
- whether it should have a filesystem, or be raw. Pods find one with a filesystem in `/var/mnt/<name>`, e.g.
  with a `hostPath`. A raw one is for software that wants a partition of its own, e.g. Ceph, and can be found at
  `/dev/disk/by-partlabel/r-<name>`. Note that Ceph skips a partition with `ceph` in its name, so we ask for
  another name then.

Every machine gets the same partitions, so we only ask about the next machines if a volume doesn't fit on their
disks. They can go on without it. One that you add later can also have
[partitions of its own](machines.md#different-machines).

A disk that you don't pick is left as it is. Talos only makes a volume where there's free space, so if a disk
already holds something, we ask if you want to wipe that disk as well. It's then on the list of disks that you
confirm before anything is wiped. Once a machine is installed, we check that its volumes are there.
`thyra init --advanced` only asks whether you want partitions, since it can't see the disks yet.

The answers end up in `common/volumes.yaml` as plain Talos documents, e.g.

```yaml
# Talos's own partition: container images, logs, and etcd's data.
apiVersion: v1alpha1
kind: VolumeConfig
name: EPHEMERAL
provisioning:
  maxSize: 100GB
---
# Pods find it in /var/mnt/data. Without a maxSize it gets all that's left.
apiVersion: v1alpha1
kind: UserVolumeConfig
name: data
provisioning:
  diskSelector:
    match: system_disk
  minSize: 1GB
```

To add a volume later, add it there, commit, and run `thyra sync`. If there's free space for it, Talos makes it
right away, without a reboot. Note that

- Talos takes a disk with an old MBR partition table for an empty one, and writes over it. We ask before that
  during the bootstrap, though `thyra sync` can't, so make sure to check the disk.
- how much Talos uses itself is settled when a machine is installed. To change that, you have to reinstall the
  machine, e.g. with `thyra node replace <name>`. If it's the only control plane, you have to
  [reset it](machines.md#resetting-a-machine) and start a new cluster there instead.
- reinstalling a machine wipes its install disk, with the volumes on it. A volume on another disk keeps its
  data, since Talos finds it again by its name.
- taking a volume out of the file doesn't delete it. Its partition stays until you drop it with
  `talosctl wipe disk <partition> --drop-partition`.
- if you encrypt Talos's own partition, as in [secure-boot.md](secure-boot.md), a volume with a filesystem is
  encrypted in the same way.
