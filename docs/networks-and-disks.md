# Networks and disks

By default, Thyra keeps things simple. The machines get their addresses from DHCP, everything runs on a single
network, and Talos gets the whole disk to itself.

In this article we take a look at what you can do if you need more than that. We'll start with static addresses,
before we move on to VLANs and networks for virtual machines. Lastly, we'll set aside parts of the disks for
your own data.

## Addresses

The machines need to keep the same addresses, since this is how both Thyra and the other machines find them.
There are two ways to do this.

The easiest one is to leave the machines on DHCP, and reserve an address for each of them in your router. This
is the default.

If you'd rather have static addresses in the configuration, start the cluster with

```sh
thyra init --addresses static
```

Thyra then asks for the address, gateway, and DNS servers of each machine during the bootstrap, and suggests the
ones it already got from DHCP. The answers are saved in the machine's file as regular Talos documents

```yaml
patches:
  - apiVersion: v1alpha1
    kind: LinkAliasConfig            # the port, by its MAC address
    name: lan
    selector:
      match: mac(link.permanent_addr) == "02:00:00:00:00:01"
  - apiVersion: v1alpha1
    kind: LinkConfig
    name: lan
    addresses:
      - address: 192.0.2.11/24
    routes:
      - gateway: 192.0.2.1
  - apiVersion: v1alpha1
    kind: ResolverConfig
    nameservers:
      - address: 192.0.2.1
```

Make sure that your DHCP server doesn't hand out the same address to someone else.

### Existing machines

To switch a machine from DHCP to a static address, we can run

```sh
thyra node address node-1
```

and commit the result before running `thyra sync`. The machine doesn't have to restart.

Note that this keeps the address the machine already has. If you want to give it a new one, you have to remove
the machine and add it again, since etcd and Cilium don't take kindly to a machine that moves.

## Moving the endpoint

The endpoint is the address of the Kubernetes API, and is `endpoint` in `cluster.yaml`. It starts out as the
address of the first control plane node, so if that machine is down you can't reach the API, even if the other
ones are fine. You might therefore want to change it to an address that the control plane nodes
[share](#a-shared-address).

There's a catch though. Pods use tokens to talk to the Kubernetes API, and the endpoint is written in the tokens
as their issuer. If we change it, the API server stops accepting the tokens it has already handed out, and it
can take up to an hour before all of them are renewed. In the meantime Cilium, Flux, and everything else that
talks to Kubernetes is locked out.

To avoid this, we can keep the old endpoint as the issuer by adding `machineconfig/controlplane/issuer.yaml`

```yaml
apiVersion: v1alpha1
kind: KubeServiceAccountConfig
issuer:
  issuerURL: https://192.0.2.11:6443 # the endpoint so far
```

Commit this together with the new `endpoint` and run `thyra sync`. The issuer is only a name, so it doesn't
matter that nobody answers on the old address any more.

If you forget, Thyra stops before changing anything and reminds you.

## Networks

Many machines have more than one network port, and you might want to use one of them for e.g. storage. You might
also want to run virtual machines with [KubeVirt](https://kubevirt.io), and give them access to your home
network.

We can set this up by starting the cluster with

```sh
thyra bootstrap --advanced
```

which asks about the networks once the first machine is up and its ports have been named.

For each port you can choose if it's for the machines, for virtual machines, for both, or for nobody. You can
also add Virtual LANs (VLANs), which is a way to run several separate networks over the same cable. Each of them
needs an ID, a name, and a port.

If the machines should have an address on a network, you're also asked for its subnet. Thyra then suggests an
address for each machine that ends in the same number as the one it already has.

The subnets for pods and services are `10.244.0.0/16` and `10.96.0.0/12` by default. If you already use one of
these for something else, now is the time to change it, since it's hard to do so later.

Each machine tries out its networks before anything is installed. If Thyra can't reach it within a minute, the
machine goes back to the network it had, and you can try again.

### A shared address

You can also give the control plane nodes an address that they share, which is often called a virtual IP (VIP).
One of them answers on it at a time, and another one takes over if that machine goes down. Thyra uses it as the
[endpoint](#moving-the-endpoint) of the cluster.

Make sure to pick an address that nobody else uses, on the same subnet as the machines.

### IPv6

A new cluster can use IPv6 alongside IPv4, which is called
[dual-stack](https://kubernetes.io/docs/concepts/services-networking/dual-stack/). Every machine and pod then
gets an address of each kind. You don't need IPv6 from your internet provider for this, since we can use private
addresses, also known as unique local addresses (ULA).

If you answer yes to using IPv6, you're asked for three subnets

| Subnet for | Prefix length | Suggestion |
|---|---|---|
| the machines | `/64` | `fd…:1::/64` |
| pods | `/48` to `/62` | `fd…:f000::/56` |
| services | `/108` to `/120` | `fd…:ff00::/112` |

The suggestions start with the same random prefix, so that they won't collide with other networks. If your router
already has an IPv6 subnet for the machines, use that one for them instead. Each machine gets a `/64` of the pods'
subnet, so a `/56` is enough for 256 machines.

You can also give the machines an IPv6 gateway, which they need to reach other networks over IPv6.

Next, each machine is asked for its own IPv6 address. The suggestion ends in the same number as its IPv4 address,
e.g. `fd…:1::11` for `192.0.2.11`. It's always a static address, even if the machine gets its IPv4 address from
DHCP.

IPv4 comes first everywhere. This means that Thyra, etcd, and the Kubernetes API still use IPv4, and so does the
shared address. A *Service* only gets an IPv6 address as well if you ask for it with

```yaml
spec:
  ipFamilyPolicy: PreferDualStack
```

If your router announces the machines' subnet, each machine also makes up an IPv6 address of its own. Kubernetes
ignores these, since it only looks for addresses at the start of the subnet, i.e. in the first `/96`.

There are no questions about this in a cluster that's already running. It's possible to add IPv6 by hand, though
each machine then has to leave Kubernetes and join again to get a subnet for its pods.

### The files

The answers end up as Talos documents in `machineconfig/`, so you can change them later in the same way as
[everything else](changes.md).

| File | Contains |
|---|---|
| `common/networks.yaml` | VLANs, bridges, subnets, and the IPv6 gateway |
| `controlplane/etcd.yaml` | the subnet that etcd uses |
| `controlplane/flannel.yaml` | the port that Flannel uses, if you have both Flannel and IPv6 |
| `controlplane/vip.yaml` | the shared address |
| `controlplane/issuer.yaml` | the old endpoint, if it has changed |
| `machines/<name>.yaml` | the addresses of each machine |

Cilium also needs a few settings to work with this, which Thyra adds to `bootstrap/10-cilium.yaml`. If you use
Flux, they're also added to the *HelmRelease* in `infrastructure/network/cilium/`.

### Virtual machines

A virtual machine joins a network through a bridge, which works like a virtual switch in the machine it's
running on. Thyra creates a bridge called `br-<name>` for each network that's open for virtual machines.

To connect a virtual machine to a bridge we need [Multus](https://github.com/k8snetworkplumbingwg/multus-cni),
which lets a pod have more than one network. You have to install both this and KubeVirt yourself.

With Multus in place, we can describe a network called `iot` by creating a *NetworkAttachmentDefinition*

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

and list `iot` as one of the networks of the virtual machine. It should then get an address from the DHCP server
on that network, just like a physical machine would.

A regular pod doesn't ask for an address by itself, so there you also need an `ipam` section. You can find an
example of this in `hack/lab/pods/guest.yaml`.

### Multus

There are a few things to be aware of when using Multus.

The manifest it comes with only gives it 50 MiB of memory, which isn't enough. Make sure to raise the limit.

When a machine has just been installed, a pod can start before Multus is ready. It then only gets the regular
network of the cluster. To fix this, delete the pod, or restart it if it's a virtual machine.

The bridge plugin also turns off IPv6 router advertisements on the bridge, so a machine can't depend on those
for its own address there.

### Existing clusters

You can also run `thyra bootstrap --advanced` in a cluster that's already up and running. The questions are the
same, except for the ones about pods, services, IPv6, and the network that Kubernetes and etcd use, since those
can't be changed any more.

All the machines have to be turned on for this. Nothing happens to them yet, though, as Thyra only commits the
new configuration and tells you what to do next.

We first have to give Cilium its new settings. If you use Flux, they're in the *HelmRelease* already, so all you
have to do is to push the commit. Otherwise, use `cilium upgrade` and restart Cilium. The order matters, since a
machine's address might move from its port to a bridge. If Cilium doesn't know where to look, the pods on that
machine lose contact with the outside world.

Next, we run `thyra sync` to change the networks. The machines don't have to restart. If you use Flannel instead
of Cilium, and virtual machines can now join `lan`, you have to restart Flannel afterwards.

Lastly, if you've added a shared address, set it as `endpoint` in `cluster.yaml`, commit the change, and run
`thyra sync` once more.

## Encryption between pods

Kubernetes encrypts its own traffic, but it doesn't do the same for your pods. If two pods on different machines
talk to each other over plain HTTP, anyone on that network can listen in.

Cilium can fix this by sending the traffic through
[WireGuard](https://docs.cilium.io/en/stable/security/network/encryption-wireguard/). To turn it on in a new
cluster, run

```sh
thyra init --pod-encryption
```

which adds the following to the settings for Cilium

```yaml
encryption:
  enabled: true
  type: wireguard
```

Each machine generates its own key, so there's nothing for you to keep track of. If there's a firewall between
the machines, it has to allow UDP port 51871.

You don't get this for free. Encryption uses some CPU and slows down the network a bit. We haven't measured by
how much, but expect it to be more noticeable on a fast network.

### What's not included

Not everything is encrypted. Traffic between two pods on the same machine never leaves it, so that's left alone.

Pods that use `hostNetwork` aren't covered either, since they have the same address as the machine. This might
apply to e.g. Ceph, which has its own setting for encryption. Cilium can also encrypt this traffic with
`nodeEncryption`, though that's a beta feature and doesn't include the control plane nodes.

Lastly, the extra networks you add with Multus are outside of Cilium's reach.

### Turning it on later

If the cluster is already running, add the settings above to the *HelmRelease* for Cilium, or use
`cilium upgrade`. Once Cilium has restarted, we can check the result by running

```sh
kubectl -n kube-system exec daemonset/cilium -- cilium-dbg encrypt status
```

which should say `Wireguard`, and list one peer for each of the other machines.

## Partitions

Talos uses the whole disk it's installed on by default, though it rarely needs all of it. With
`thyra bootstrap --advanced` you can decide how much Talos should get, and use the rest for your own data.

You can add as many volumes as you like, both on this disk and on the others. Each of them has a name, a disk,
and a size. They also come in two types.

A volume with a filesystem is available for pods in `/var/mnt/<name>`, e.g. as a `hostPath`.

A raw volume is an empty partition for software that wants to manage it itself, e.g. Ceph. You'll find it in
`/dev/disk/by-partlabel/r-<name>`. Curiously, Ceph ignores partitions with `ceph` in their name, so Thyra asks
you to call it something else.

All the machines get the same volumes. If one of them doesn't have room for a volume, you can choose to go
without it on that machine. To give a machine its own set of volumes, take a look at
[Different machines](machines.md#different-machines).

If a disk already has something on it, you're asked if you want to wipe it. The default is to leave it alone.

### Adding a volume

The volumes are described in `machineconfig/common/volumes.yaml`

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

Here the first document limits Talos to 100 GB, and the second one gives the rest of the disk to a volume called
`data`.

To add another volume, add a document for it, commit the change, and run `thyra sync`. If there's enough free
space, Talos creates it right away without a restart.

If the rest of the disk is [encrypted](secure-boot.md#encrypting-the-disks), you probably want this for the new
volume as well. Volumes from the bootstrap already are, so you can copy the `encryption` part from one of them, or
from `EPHEMERAL` in `common/encryption.yaml` without `lockToState`. The TPM only hands out keys early
in the boot, so Talos says that an encrypted volume has `failed` until you've restarted the machine with e.g.
`talosctl --nodes <address> reboot`.

Be careful with old disks when doing this. Talos thinks that a disk with an MBR partition table is empty, and
will happily write over it. The bootstrap warns you about this, but `thyra sync` can't.

### Changing or removing a volume

How much of the disk Talos gets is decided when it's installed, so to change it you have to
[replace the machine](machines.md#replacing-a-machine) with itself.

This also wipes the other volumes on the same disk. Volumes on the other disks are kept, and Talos finds them
again by their name.

If you remove a volume from the file, its partition is still there. To delete it for good, run

```sh
talosctl --nodes <address> wipe disk <partition> --drop-partition
```
