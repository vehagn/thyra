# Security

Thyra holds the keys to your whole cluster, so it's only fair to ask what it does with them. In this article we
first take a look at where the keys are and what they give access to, before we go through the certificates.
Lastly, we list what Thyra *doesn't* protect you against.

## Keys

Everything secret is in the `.thyra/` folder, which git ignores and only you can read. Thyra never puts any of
it in the rest of the repository.

The most important file is `cluster-secrets.yaml`. Anyone who has it can do whatever they like with both Talos
and Kubernetes, and the credentials they create with it can't be revoked.

You can't manage the cluster without this file either, so make sure to create a [backup](backup.md) and keep it
somewhere safe.

Thyra only runs when you run it. It reads the keys when a command needs them, and nothing is left running in the
background with access to your cluster.

### Keys in the cluster

If you let the [cluster build its own installers](images.md#building-in-the-cluster), it needs the keys that the
installers are signed with. Thyra then copies these to a *Secret* in the `installer-builder` namespace, straight
from `.thyra/` and without going through git.

- The [Secure Boot](secure-boot.md) keys.
- The key for [signing](images.md#signatures) the container images.
- A login that can push to the registry.

This is turned off by default, and Thyra tells you what you're getting into before it copies anything. These are
the dangers in a bit more detail.

First, more people can get hold of the keys. This goes for everyone who can read *Secrets* or create pods in
that namespace, and for everyone who can push to the branch that Flux syncs, since Flux applies whatever is
there. Make sure to protect the branch, and to not run anything else in the namespace.

Next, the keys are worth more than the cluster itself. Someone who has taken over the cluster can already do as
they please with it. With the Secure Boot keys they can also sign another operating system, which your machines
start as if it was yours. If they get their hands on one of the machines as well, they can use it to unlock
[disks](secure-boot.md#encrypting-the-disks) that are encrypted with the TPM.

The keys also still work after you've thrown the intruder out. Installing the cluster again doesn't help. You'd
have to create new keys, and replace the old ones in the firmware of every machine.

Lastly, nobody asks you before an upgrade. If tuppr upgrades Talos, a new version is installed on the machines
once it's pushed, one at a time. With `thyra sync` you get to see the changes first.

If any of this bothers you, keep building the installers on your own computer. It's one more command for each
upgrade, and the keys never leave `.thyra/`.

Note that *Secrets* are stored in etcd, so the keys are also in its snapshots. The keys to the cluster itself,
in `cluster-secrets.yaml`, are never copied.

## Boot media

The boot ISO of a machine contains a token, which is what the machine uses to
[ask for its configuration](enrolment.md). While `thyra bootstrap` or `thyra node add` is installing that
machine, anyone with a copy of the ISO can do the same, and the configuration contains the keys to the cluster.

The rest of the time the token is useless, since nobody is there to answer. It never expires though, so it's
still a good idea to not leave USB sticks lying around. If you lose one, give the machine
[a new token](enrolment.md#a-new-token).

Note that [Secure Boot](secure-boot.md) doesn't change this. It makes sure that nobody has tampered with the
ISO, but it doesn't hide what's on it.

## Certificates

The machines fetch their configuration over HTTPS, so they need a way to check that they're really talking to
Thyra. A public certificate would work, though having to get a domain name just to install a few machines is a
bit much.

Instead, `thyra init` creates its own certificate authority (CA) in `.thyra/ca/`. The public part of it is added
to each boot ISO, so the machines trust Thyra from the very start.

The certificate that Thyra uses lasts for 397 days. If it has expired, or if your computer has a new address, we
can create another one by running

```sh
thyra ca 192.0.2.5
```

The CA itself lasts for ten years. If you replace it, you also have to build new boot ISOs.

It uses ECDSA P-384 by default, and you can pick P-256 instead with `--key-type ecdsa-p256`.

## Post-quantum certificates

A large enough quantum computer would be able to break most of the cryptography we use today. Nobody has built
one yet, but Talos has started to prepare for it, and so has Thyra.

From Talos 1.15, the certificates for the Talos API use ML-DSA-65, which should be safe against such a computer.
You then need `talosctl` 1.15 or later to talk to the machines. If this is a problem, you can go back to ECDSA
with `thyra init --pqc=false`.

etcd and Kubernetes don't support this yet, so their certificates are still ECDSA. The same goes for Thyra's own
CA, since an ML-DSA certificate is too big to fit in the kernel arguments of a boot ISO.

This isn't as bad as it sounds. A certificate only has to hold up while a connection is being made, whereas the
encryption of the traffic has to hold up for as long as somebody might keep a recording of it. That part already
uses a post-quantum key exchange (X25519MLKEM768).

## What Thyra doesn't protect against

### The git repository

Anyone who can push to your repository can change what your machines run, as soon as you pull their commits and
run `thyra sync`. Thyra shows you the changes first, but it doesn't check who made them.

### The local network

While Thyra is waiting for machines, anyone on the network can ask it for a configuration. They won't get one
without a token, which at 256 bits is not something you guess. They can however make a nuisance of themselves by
filling up the list of waiting machines.

The UUID of a machine isn't a secret, since it's in git. That's why Thyra tells the machines apart by their
tokens as well, so nobody can take the place of another machine by pretending to have its UUID.

### Reports during boot

Talos tells Thyra how the boot is going, but does so without encryption. Someone on the network could read these
reports, or send false ones to make it look like a machine has stopped.

If a machine can't get its configuration, Talos reports the address it tried, and that includes the token. Thyra
holds the reports back until the machine has its configuration, so the token isn't sent to anyone as long as it's
Thyra that answers. If something else answers at Thyra's address, or nobody does and Thyra starts later on, the
token could be read by someone listening in. They would then have to use it before the machine does.

### Health checks

A [health check](changes.md#health-checks) of type `http` makes your computer fetch a URL. It's described in
git, so you should trust it just as much as the rest of the repository.
