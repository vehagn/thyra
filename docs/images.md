# Talos images

A machine uses two images on its way into the cluster. It first starts from a boot ISO, and is then installed
from another image called the installer. The installer is also what's used for upgrades later on.

In this article we take a look at where these images come from, and how to add drivers and other extensions to
them. Lastly, we'll set up a registry cache, so that we don't have to download everything once for each machine.

## Talos Linux or HeimdallOS

Thyra supports two flavours of Talos. [Talos Linux](https://www.talos.dev) is the original from Sidero Labs,
whereas [HeimdallOS](https://github.com/HeimdallOS/heimdall) is a community fork of it.

They have the same API and configuration, so `talosctl` and everything else in this documentation works the same
way with both. HeimdallOS is the default, and you can pick Talos Linux by running

```sh
thyra init --distribution talos
```

The main difference is how the images are made. Sidero Labs has an [Image Factory](https://factory.talos.dev)
which builds an installer for you, while for HeimdallOS we have to build it ourselves. Don't worry, Thyra takes
care of this.

HeimdallOS only supports amd64 at the time of writing, whereas Talos Linux also supports arm64. Thyra asks the
registry if there are images for an architecture, so arm64 should work as soon as HeimdallOS has them.
[The machines](machines.md#another-architecture) in a cluster don't need to have the same one.

HeimdallOS also doesn't have its own system extensions yet, though it can use the ones from Talos Linux as long as
they're built for the same kernel. This is why you'll find an `extensionsVersion` next to the `version` in
`cluster.yaml`. Make sure to change both of them when you [upgrade](changes.md#upgrades).

You can switch a running cluster from one to the other by changing `distribution`, `version`, and `installer` in
`cluster.yaml`, and then upgrading it. We haven't tested this, and don't recommend it unless you like to live
dangerously.

## Schematics

What goes into an image is described by a schematic, which is a list of system extensions and kernel arguments.
You'll find it in `cluster.yaml`

```yaml
spec:
  os:
    schematic:
      customization:
        extraKernelArgs:
          - net.ifnames=0
        systemExtensions:
          officialExtensions:
            - siderolabs/intel-ucode
```

The format is the same as the one used by the Image Factory. Each schematic has an ID which is calculated from
its content, so two clusters with the same extensions also have the same ID. If you're curious about yours, run
`thyra os schematic --id`.

The Image Factory has to know about a schematic before it can build an installer for it. Thyra registers it
during the bootstrap, or you can do it yourself with `thyra os schematic --register`. If you host your own
Image Factory, set `TALOS_FACTORY_URL` to its address.

## System extensions

Talos comes with only the bare necessities. If you need e.g. a driver for a GPU, or support for ZFS, you have to
add a system extension.

We can search for one by running

```sh
thyra os extensions available intel
```

and then add it to all the machines with

```sh
thyra os extensions add i915
```

or to just one of them with

```sh
thyra os extensions add zfs --machine node-3
```

If you have several machines of the same type, you can also add it to their
[class](machines.md#different-machines)

```sh
thyra os extensions add realtek-firmware --class mini-pc
```

The boot ISOs have the extensions from `cluster.yaml` and the class, but not the ones that only a single machine
has. Firmware for a network card therefore has to be in one of the first two, since the machine can't reach Thyra
without it.

This updates the files in `machineconfig/`, and offers to build the new installer. Some extensions don't do
anything without a bit of configuration, e.g. `lldpd`. Thyra then adds a file you can start from.

To remove an extension again, replace `add` with `remove`.

Next, commit the change and run `thyra sync`. Since the extensions are part of the image, the machines have to
be [reinstalled](changes.md#reinstalling), which Thyra does one at a time.

Lastly, we can check which extensions the machines are running with

```sh
thyra os extensions list
```

## Your own installer

There are two situations where we have to build the installer ourselves. One is if you're using HeimdallOS, and
the other is if you're using [Secure Boot](secure-boot.md), since nobody else has your keys. You can also do it
if you'd just rather not depend on the Image Factory.

The machines need somewhere to pull the installer from, so we start by picking a repository in a container
registry. If you use the [registry cache](#registry-cache) this is already taken care of. Otherwise, set
`spec.os.installer` in `cluster.yaml` to e.g. `ghcr.io/<you>/talos-installer`.

We can then build and push the installer by running

```sh
thyra os installer
```

This uses the logins you already have in Docker or podman. The result is called
`<installer>/<schematic id>:<version>`, so a change to the extensions never overwrites an image that's already
in use.

If some of your machines have extensions of their own, or from a class, they get their own installers too. The
order of the extensions is part of the ID. You can move them from `cluster.yaml` to a class without having to build
a new installer, as long as all of them are moved and their order stays the same.

By default this happens on your computer. If you'd rather not have to think about it, you can let the
[cluster build them](#building-in-the-cluster) instead.

### Private repositories

If the repository is private, the machines need a login to pull from it. We can add one by running

```sh
thyra os registry-login ghcr.io
```

which saves it in `.thyra/`, and adds it to the configuration of every machine.

Make sure to use a token that can only read packages. For GitHub this is a classic token with the
`read:packages` scope.

If you have several clusters, add `--user` to save the login in `~/.config/thyra/` and use it for all of them.

### Signatures

Thyra signs the installers it builds in the same way as [cosign](https://docs.sigstore.dev), so that you can
check that nobody has swapped them for something else. We can verify a signature by running

```sh
cosign verify --key .thyra/image-signing/cosign.pub --insecure-ignore-tlog=true \
  <installer>/<schematic id>:<version>
```

The scary-sounding flag is there because Thyra doesn't publish its signatures in a public log.

The machines don't check the signatures by default. To make them do so, we can add e.g.
`machineconfig/common/image-verification.yaml`

```yaml
apiVersion: v1alpha1
kind: ImageVerificationConfig
rules:
  - image: zot.example.com:5443/heimdallos/installer/*
    publicKey:
      certificate: |
        (what is in .thyra/image-signing/cosign.pub)
```

Talos should then refuse to install anything from that repository unless it's signed with your key.

If you have installers from before Thyra started signing them, you can sign those by running `thyra os sign`.
It signs whatever the registry has at that moment, and shows you the digest. Building the installer again is the only
way to be sure that it's yours.
Note that this isn't the same as Secure Boot, where it's the firmware that checks the content of the image.

## Building in the cluster

Building an installer by hand for each new version of Talos gets old fairly quickly. If you use
[Flux](bootstrap.md#flux), the cluster can do it for you. All that's left is to change the version in
`cluster.yaml` and push it.

> [!WARNING]
> The keys that the installers are signed with then have to be in the cluster as well. Anyone who gets hold of
> them can sign an operating system that your machines trust. This is why it's turned off by default, and you
> should read about [the dangers](security.md#keys-in-the-cluster) before you turn it on.

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneX", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart LR
  push["You push a new version<br/>in cluster.yaml"] --> flux["Flux starts a Job"]
  flux --> build["The Job builds the installer,<br/>signs it, and pushes it"]
  build -- "once it's done" --> tuppr["tuppr upgrades the machines,<br/>one at a time"]
  linkStyle default stroke:#857d69,stroke-width:2px
```

For a new cluster, answer yes when `thyra init` asks if it should build new installers in the cluster, or use
`--build-in-cluster`. For a cluster you already have, run

```sh
thyra os cluster-builds
```

and push the files that it adds to `infrastructure/` and `clusters/`. It asks before it copies the keys.

The *Job* runs Thyra inside the same container image that we otherwise use to build the installers, and only
builds the ones that the registry doesn't have. To see how it's doing, run

```sh
kubectl -n installer-builder logs -f job/installer-builder
```

The *Job* is removed five minutes after it's done. If it failed, Flux starts a new one within ten minutes or so.
A build can use up to 3 GiB of memory on one of the machines, which has to be amd64 for HeimdallOS.

If you turned this on before version 0.4.0, the *Job* and its namespace are called `talos-installer`, and keep that
name.

The very first installer is still built on your computer, since there's no cluster to build it in yet.

If you write a `class.yaml` by hand, run `thyra os cluster-builds` to add it to the list of files that the *Job*
gets. The *Job* also needs version 0.4.0 or newer of Thyra to understand it, so make sure to change the version in
`job.yaml` if you have an older one.

### The registry

The registry has to be up when the cluster builds an installer, and when a machine restarts with a new one. zot
on your laptop is therefore not a good fit, though you can give it [a permanent home](#a-permanent-home). It
also has to use TLS, and we don't turn this on for a registry that doesn't.

If the installers are in zot, the cluster uses the same login as you do. For any other registry it needs one of
its own that's allowed to push, which we can add by running

```sh
thyra os registry-login --push ghcr.io
```

For GitHub this is a classic token with the `write:packages` scope. The machines never see this login.

If you change the login, the keys, or the registry later on, run `thyra os cluster-builds` again to give the
cluster the new ones.

### Who upgrades the machines

Once the installer is in place, [tuppr](changes.md#kubernetes) upgrades the machines to it. Flux doesn't tell
tuppr about the new version before the build is done, so there's no risk of it being too early. `thyra sync`
then leaves the version of Talos alone.

There are a few more things to be aware of

- tuppr waits for the nodes and etcd to be healthy, but it doesn't read the
  [health checks](changes.md#health-checks) in `rollout.yaml`. If you have some of your own, e.g. for Ceph, add
  them to the *TalosUpgrade* in `infrastructure/tuppr/config/` as well, which is in `os-upgrade.yaml`.
- An upgrade of Kubernetes waits for the installer as well, since Flux applies both upgrades together. If a build
  fails, you have to fix it before you can upgrade Kubernetes.
- Change the version of Talos and the extensions in separate commits. tuppr only changes the version, so it
  would look for an installer with the old extensions and the new version, which nobody has built.
- For new extensions, the cluster builds the installer, and you run `thyra sync` to reinstall the machines.
- If you ran `thyra os cluster-builds` on a cluster that already had tuppr,
  `infrastructure/tuppr/controller/tuppr.yaml` is left as it was. tuppr then has no login for a private registry,
  and before version 0.5.17 it can't handle a port in the registry's address, e.g. `zot.example.com:5443`. To get
  the same file as a new cluster, delete it and run the command again.

## Registry cache

With three machines, every image is downloaded from the internet three times. This adds up quickly when you're
installing Talos over and over again to get everything just right.

[zot](https://zotregistry.dev) is a small container registry that can cache images from other registries. We can
put it in front of the machines by running

```sh
thyra init --zot here
```

which runs zot in a container on your computer. The first machine to ask for an image has to wait for the
download, while the others get it straight from zot.

If zot isn't running, the machines go directly to the original registry instead. You can therefore turn off your
computer without breaking the cluster.

By default zot caches Docker Hub, `ghcr.io`, `registry.k8s.io`, `quay.io`, and `factory.talos.dev`. You can add
another registry by running

```sh
thyra zot config --upstream registry.gitlab.com
```

followed by a commit and `thyra sync`.

### Looking inside

To see if zot is running and what it contains, run

```sh
thyra zot status
```

zot also comes with a web UI at `https://<zot>/home`. The username is `admin`, and you'll find the password in
`.thyra/zot/admin-password`.

Your browser will complain about the certificate, since it's signed by Thyra's own
[certificate authority](security.md#certificates). You can either ignore this or trust the certificate
authority. On macOS you can do the latter by running

```sh
security add-trusted-cert -r trustRoot \
  -k ~/Library/Keychains/login.keychain-db .thyra/ca/ca.crt
```

Don't be alarmed if the web UI says that an image isn't signed. zot only downloads a signature when someone asks
for it, so this doesn't tell you much about images from other registries.

### A permanent home

Running zot on your computer is handy during the bootstrap, though it doesn't do much good while the computer is
turned off. If you have a better place for it, Thyra can help you move it there.

For a NAS, or anything else that can run containers, we can create a folder with everything zot needs by running

```sh
thyra zot bundle zot-nas --address nas.lan
```

Copy the folder to the NAS, and start zot with `docker compose up -d`.

You can also run it in the cluster itself with

```sh
thyra zot cluster --address 192.168.1.50 --storage-class <name>
```

where the address is one that you've set aside for a *LoadBalancer* service. This creates a *HelmRelease* if you
use Flux, or otherwise a file with values for Helm. Without a storage class, the images are gone every time the
*Pod* restarts.

Either way, the machines have to know about the new address. Thyra updates their configuration, so all you have
to do is to commit it and run `thyra sync`.

### The installer

If you build your own installer it's also kept in zot, which saves you from having to create an account at
another registry.

This isn't a cached copy, but the only one. If you move zot, you therefore have to change `spec.os.installer`
to the new address and run `thyra os installer` again.

### A new address

The machines know zot by the address that your computer had when you set it up. If your computer gets another one,
e.g. because it's on another network, they can't find zot any more. Neither can Thyra, so `thyra plan` tells you
that we can't reach the registry.

There's no rush to do anything about it. The machines get their images straight from the internet in the
meantime, and only need the installer in zot to install or upgrade Talos. If it's just for a while, go back to
the network you were on before you do either of those.

It's a good idea to reserve the address for your computer in your router. If you can't get the old one back, you
can move everything to the new one. If the installer is in zot, start by changing `spec.os.installer` in
`cluster.yaml` to the new address. Next, run

```sh
thyra zot up --address 192.168.1.20
thyra os installer
```

before you commit the changes and run `thyra sync`. Note that a new address for the installer means that Talos is
installed again on every machine, one at a time.

Before you add or replace a machine, Thyra needs the new address as well. Change `spec.thyra.url` in
`.thyra/context.yaml` and `spec.enrolment.url` in `cluster.yaml`, and run `thyra ca` for a certificate that fits.
The address is part of the boot ISOs, so the machines also have to boot from new ones. `thyra node replace`
writes one to the boot medium for you before it wipes the machine.

### Ports

zot listens on port 5443. The usual port for a registry is 5000, but macOS already uses that for AirPlay. If
5443 is taken as well, Thyra suggests the next one that's free.

## Another name for the registry

If your computer has to use another name for the registry than the machines do, e.g. because of a tunnel, you
can push the installer with

```sh
thyra os installer --push-to <the name you use>/talos-installer
```

and keep the name that the machines use in `cluster.yaml`.
