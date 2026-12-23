# Talos images

## Talos Linux or HeimdallOS

You can run either [Talos Linux](https://www.talos.dev) from Sidero Labs, or
[HeimdallOS](https://github.com/HeimdallOS/heimdall), which is a community fork of it. `thyra init` suggests
HeimdallOS, and you can pick the other one with `--distribution talos`.

HeimdallOS has the same API and configuration as Talos Linux, so Thyra, `talosctl`, and tuppr work the same way
with both. What differs is where the images come from

| | Talos Linux | HeimdallOS |
|---|---|---|
| Images | `ghcr.io/siderolabs` | `ghcr.io/heimdallos`, only for amd64 at the moment |
| Versions | e.g. `v1.15.0` | its own, e.g. `v1.15.0-heimdall.3`, which has the API of Talos 1.15 |
| Installer | from the Image Factory, or built by Thyra | built by Thyra, since there's no Image Factory |
| System extensions | the ones for the same version | the ones for `spec.talos.extensionsVersion` |

HeimdallOS doesn't build its own system extensions yet. It runs a kernel from Sidero Labs though, so we can use
the official extensions built for that kernel. You therefore have to say which release they come from, e.g.
`v1.15.0-rc.0` for HeimdallOS `v1.15.0-heimdall.3`. `thyra init` does this for you, but make sure to change both
when you upgrade.

If you leave out `distribution` in `cluster.yaml` it means Talos Linux.

### Switching to the other one

Thyra doesn't move a running cluster from one distribution to the other. You can do it by hand by running
`talosctl upgrade --image` with the other installer on each machine. Next, change `distribution`, `version`, and
`installer` in `cluster.yaml` and commit it. If everything went well, `thyra plan` should then have nothing to
do.

## Where Talos images come from

A machine uses two images. The first is the boot ISO, which it starts from the first time. The second is the
installer, which ends up on its disk, and is also used for upgrades.

Both are made from the schematic in `cluster.yaml`, which is a list of system extensions and kernel arguments in
the same format as the [Image Factory](https://factory.talos.dev) uses. Each schematic has an ID, which you can
see by running `thyra talos schematic --id`.

We always build the [boot ISO](enrolment.md#the-boot-medium) on your computer. For Talos Linux the installer
comes from the Image Factory by default, i.e.

```
factory.talos.dev/metal-installer/<schematic id>:<version>
```

The Image Factory needs to know about the schematic first. `thyra bootstrap` takes care of this, and you can do
it yourself with `thyra talos schematic --register`. If you host your own Image Factory, you can point to it
with `TALOS_FACTORY_URL`.

### Building your own installer

With HeimdallOS or Secure Boot we have to build the installer ourselves. You can also do this to avoid depending
on the Image Factory.

We start by setting `spec.talos.installer` in `cluster.yaml` to a repository that the machines can pull from,
without a tag. We can then build the installer and push it by running

```sh
thyra talos installer
```

The result is `<installer>/<schematic id>:<version>`. Each schematic gets a repository of its own, so a new set
of extensions never overwrites an old image. If some of the machines have their own extensions, they also get
their own installer.

You can use `--machine <name>` to only build the one for that machine, or `--missing` to only build those that
the registry doesn't have yet.

If your computer reaches the registry under a different name than the machines do, you can push to that name
with `--push-to`. A registry written as `host:port` is assumed to use plain HTTP, unless it's Thyra's own zot.
The machines have to be [told about that](secure-boot.md#a-registry-of-your-own) as well.

Note that when tuppr upgrades a machine, it only changes the version at the end of the image. The new installer
therefore has to be in the registry first. To upgrade, change the version in `cluster.yaml` and run
`thyra talos installer`, before you let tuppr have the new version.

### A private registry

The installer can be in a private repository. We then need a login that the machines can use, which we can save
by running

```sh
thyra talos registry-login ghcr.io
```

For ghcr.io this is your username, and a classic token with only the `read:packages` permission.

The login is saved in `.thyra/registry-auth.yaml`, and never in git. Thyra adds it to the configuration of every
machine, and Talos then uses it for everything it pulls from that registry.

### Signed installers

We sign every installer we build in the same way as [cosign](https://docs.sigstore.dev). This lets you check who
pushed an image. Note that it's something else than Secure Boot, where the firmware checks what's inside the
image.

The key is made together with the first installer, and is kept in `.thyra/image-signing/`. The signature is
pushed next to the installer, and nothing is sent to a public log. You can check a signature by running

```sh
cosign verify --key .thyra/image-signing/cosign.pub --insecure-ignore-tlog=true \
  <installer>/<schematic id>:<version>
```

Installers that were already in the registry aren't signed by themselves, since we can't know who made them. If
you trust them, you can sign them by running `thyra talos sign`.

The machines don't check signatures unless you tell them to. To do so, we can add a document in e.g.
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

Talos then refuses to use an installer from there that isn't signed with this key. Make sure to sign the ones
you already have first, and to keep a backup of the key.

## System extensions

A system extension adds something to Talos, e.g. a driver. The ones in the schematic in `cluster.yaml` are for
every machine, and a machine can also have its own. We can add and remove them by running

```sh
thyra talos extensions available intel       # search the catalogue
thyra talos extensions add i915 lldpd        # for every machine
thyra talos extensions add zfs --machine node-3
thyra talos extensions remove zfs --machine node-3
thyra talos extensions list                  # what each machine should have, and what it runs
```

which edits `cluster.yaml`, or the file for that machine. You can leave out `siderolabs/` from the names, and we
suggest the right one if you make a typo.

Some extensions need a bit of configuration before they do anything, e.g. `lldpd`, `nut-client`, and `zfs`. We
add this to a file in `common/`, or under `spec.patches` for a single machine. If you remove an extension, we
tell you which files still configure it.

You're then asked if we should build the installer. Lastly, commit the changes and run `thyra sync`, which
[reinstalls](changes.md#reinstalls-a-new-schematic-or-installer) the machines that need it one at a time.

## A registry cache: thyra zot

[zot](https://zotregistry.dev) is a small container registry that can cache images from other registries. With
`--zot`, the machines pull all of their images through it, i.e. the installer, Kubernetes, and your own
workloads. Each image is then only downloaded once, instead of once for each machine.

We can add it to a new cluster by running

```sh
thyra init --zot here
```

`thyra bootstrap` then starts zot on your computer before the first machine boots. Later on, you can see if it's
running and what it contains with `thyra zot status`.

By default it caches docker.io, ghcr.io, registry.k8s.io, quay.io, and factory.talos.dev, as well as the
registry with your installer. You can add others by running `thyra zot config --upstream <registry>`. The result
is saved in `machineconfig/common/registry-cache.yaml`.

If a machine can't reach zot, it pulls from the original registry instead. This means that nothing stops working
if the cache is gone, except for images that are only in zot.

### Logging in

zot uses a certificate from the private CA in `.thyra/ca/`, and needs a login for everything. The machines have
one that can only read, and yours is `admin` with the password in `.thyra/zot/admin-password`.

You can take a look at the images in the web UI at `https://<zot>/home`. Your browser will warn you about the
certificate unless you trust the CA. On macOS you can do that by running

```sh
security add-trusted-cert -r trustRoot -k ~/Library/Keychains/login.keychain-db .thyra/ca/ca.crt
```

If zot should cache images from a private registry, add a login for it with `thyra talos registry-login`. The
machines then only need the one for zot.

Installers that Thyra has built are shown as signed in the web UI, since we give zot the public key. Images from
other registries might say "Not signed" even if they are, because zot only fetches a signature when someone asks
for it.

If you set up zot with a version of Thyra that didn't sign installers, run `thyra zot up` and `thyra talos sign`
once.

### Your own installer in zot

zot can also keep the installer we build, so you don't need an account with a registry. This is the default if
you have a cache, and the installer is then in `<zot>/heimdallos/installer` or `<zot>/talos/installer`.

Note that this isn't a cached image, so there's no other copy of it. If you move zot somewhere else, you have to
change `spec.talos.installer` and run `thyra talos installer` again.

### Where to run it

Your computer isn't always on, so running zot there is best suited for the bootstrap, and for when you use
Thyra. You can also run it somewhere more permanent

| Command | Runs zot |
|---|---|
| `thyra zot up` and `thyra zot down` | on your computer, in a container |
| `thyra zot bundle <folder> --address nas.lan` | on a NAS or any other container host. Copy the folder there, and run `docker compose up -d` |
| `thyra zot cluster --address <IP>` | in the cluster, with zot's Helm chart. You get a `HelmRelease` if you use Flux, or else values for `helm` |

Each of them updates `registry-cache.yaml` with the new address. Commit this, and run `thyra sync` to point the
machines there. They don't have to restart.

In the cluster, the address has to be a fixed IP address for the *LoadBalancer*. Make sure to also pick a
storage class with `--storage-class`, since the images are otherwise gone if the *Pod* restarts. Thyra creates
the *Secret* with the logins directly in the cluster, and not in git.

If you use tuppr with an installer in zot, tuppr also needs the CA and a login, since it looks up the image
itself. You can add these in the values of its Helm chart.

### Ports

zot uses port 5443. The usual port for a registry is 5000, but on macOS that's taken by the AirPlay Receiver.
You can pick another one with `--zot host:port`.

If port 5443, or 8443 for Thyra itself, is already in use, `thyra init` suggests the next one that's free.
