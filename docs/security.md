# Security

## Secrets

Nothing in git is secret. The keys to the cluster are in `.thyra/`, together with the admin token, the machines'
tokens, the private CA, and the keys for Secure Boot and for signing images. Git ignores this folder, and only
you can read it.

Make sure to create a [backup](backup.md) with `thyra backup`, and to keep it somewhere safe. You can't manage
the cluster without these keys. The backup is encrypted with your passphrase using
[age](https://age-encryption.org), so make sure to pick a good one.

While Thyra runs it has the cluster's keys in memory, as well as the registry logins for the machines. It only
gets the SHA-256 hash of the admin token and the machines' tokens, and not the tokens themselves.

## Certificates: a private CA

The machines fetch their configuration from Thyra over HTTPS, so they need to trust its certificate.
`thyra init` therefore creates a private certificate authority (CA) in `.thyra/ca/`, and signs a certificate for
Thyra with it.

We add the CA's certificate to each boot ISO with the kernel argument `talos.config.early`. Talos loads this
before it fetches anything, so it trusts Thyra from the very first boot. The certificate is public, so this is
safe to do.

The certificate for Thyra lasts for 397 days. You can renew it, or add other names and addresses, by running
e.g.

```sh
thyra ca thyra.example.com 192.0.2.5
```

A Thyra that's already running picks up the new certificate within an hour. The CA itself lasts for ten years.
If you replace it, you have to build new ISOs.

The keys are ECDSA P-384 by default, or P-256 with `--key-type ecdsa-p256`. Other types don't work here, since
an RSA or ML-DSA certificate is too large for a kernel argument. The connections still use post-quantum key
exchange (X25519MLKEM768).

## What each secret gives access to

**The cluster's keys** in `cluster-secrets.yaml` give access to everything. The certificates we create from them
can't be revoked, and only stop working when they expire.

**The private CA** can sign certificates that the machines accept when they fetch their configuration.

**The admin token** can give any configuration to a machine that's waiting to enrol, while Thyra runs. It can't
be used to read the cluster's keys, or to reach a machine that's already installed.

**A boot medium** contains the token of its machine. This is also the case with Secure Boot, since the token is
signed but not hidden. Anyone who can read the medium can fetch the machine's configuration, including the
cluster's keys, from when you approve the machine until it has fetched it itself. After that we don't hand it
out again without you.

## What Thyra doesn't protect against

**Anyone who can push to your branch** can change what the machines run, once you've pulled their commits and
run `thyra sync`. We don't check commit signatures, though we do show the changes and ask first. Note that
`thyra serve` and `thyra bootstrap` apply new commits by themselves while they run, so take a look before you
pull. If you use `--repo <url>` instead of a checkout, the commits don't even have to be pulled.

**Anyone on the network** can ask Thyra for a configuration while it runs. A token is 256 bits, so nobody is
going to guess it, but they can fill up the list of 256 waiting machines. If this happens, the ones that we
haven't heard from for the longest are removed first, though never the ones you've approved.

**What a machine reports during boot** isn't encrypted, since Talos doesn't support it, and we can't check who
sent it. A false report can only make Thyra say that a machine has stopped.

If a machine can't fetch its configuration for three hours, Talos also tries to report the URL it used, which
includes the token. We hold back such reports until the machine has its configuration, so the token isn't sent.
Someone who takes over the address of Thyra during those hours could still get hold of it.

**An `http` gate** fetches a URL from your computer. The gates come from the same commits as the rest of the
configuration, so you can trust them just as much.
