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
