# Security

## Secrets

Nothing secret is committed: `.thyra/` holds the cluster's secrets bundle, Thyra's admin
token, the node tokens, the private CA, the Secure Boot keys and the image signing key, and
git ignores it.
`thyra serve` only ever gets the sha256 of the admin token and of each node token.
Registry logins for the machines (`registry-auth.yaml`) go with the bundle and are held
in memory, like it.

Make a [backup](backup.md) with `thyra backup`, and keep it somewhere safe. The cluster can't be
managed without the bundle, and the machines trust `ca/ca.key` and `secureboot/`. The backup is
encrypted with your passphrase ([age](https://age-encryption.org), scrypt and ChaCha20-Poly1305),
so whoever finds the file can only guess at that.

## Certificates: a private CA

Machines fetch their configs from Thyra over HTTPS, so they have to trust its
certificate. `thyra init` makes a CA in `.thyra/ca/` once, and a certificate for Thyra
that it signs, and:

- `thyra serve` (and bootstrap's Thyra) serves that certificate,
- bootstrap trusts the CA, not through the system's trust store,
- `thyra node iso` adds a `talos.config.early` kernel argument that carries the CA as a
  `TrustedRootsConfig`. Talos loads it before it fetches `talos.config`, so the machine
  trusts Thyra from its first boot. The CA certificate is public, so this is safe.
  `thyra node iso` refuses when the certificate doesn't name Thyra's address.

The CA has an ECDSA P-384 key (`--key-type ecdsa-p256` for P-256), and the certificates
it signs use the same curve. Its key type is set when it is made, since boot media carry
it. ECDSA only: an RSA or ML-DSA CA certificate doesn't fit in a kernel argument (an
ML-DSA-65 one is about 5.5 KB; the x86 command line holds 2 KB). Connections already use
hybrid post-quantum key exchange (X25519MLKEM768), Go's default since 1.24.

`thyra ca [names...]` makes a new server certificate, e.g. `thyra ca thyra.example.com
192.0.2.5` for a name and your machine's IP. It lasts 397 days; run `thyra ca` again to
renew it (the CA stays). Thyra reloads the files every hour, so no restart is needed. The
CA lasts ten years. Whoever holds `ca.key` can mint certificates the machines accept. A new CA means building the ISOs again.

## What each secret lets its holder do

- **The branch Thyra follows** decides what the cluster runs. Thyra doesn't check commit
  signatures: a commit an agent or a colleague pushed counts once you have pulled it into
  the checkout. `thyra sync` shows what that changes, and asks first. While `thyra serve` or
  `thyra bootstrap` runs, a new head rolls out by itself, so look before you pull; and
  with `--repo <url>` in place of the checkout, whoever can push to that branch decides.
- **The admin token** can hand any config to a machine that is waiting to enrol, while
  `thyra serve` or `thyra bootstrap` runs. It can't read the secrets bundle or
  reach an installed machine.
- **The secrets bundle** is the cluster, and it sits on your machine: whoever holds that
  holds the cluster. Certificates minted from the bundle (by a sync, `thyra talosconfig`)
  can't be revoked, only left to expire.
- **A boot medium holds its node's enrolment token**, with Secure Boot too: the token is
  signed, not hidden. Until the node has enrolled, whoever reads the medium can ask for
  its config, cluster keys included, while it is approved. After that Thyra serves that
  uuid nothing without a human.
- `GET /v1/config` is open to the network by design and isn't rate limited. The token is
  256 bits, so guessing isn't the worry; filling the machine table (256 entries, pending
  ones evicted first) is only a nuisance, and it lasts only while `thyra serve` runs.
- **What a machine tells Thyra while it boots** travels in clear text, since Talos can't
  encrypt it, and Thyra can't check who sends it. It can only make Thyra say that the
  machine at the sender's address stopped. If a machine can't get its config for three hours,
  Talos would also send the URL it tried, with its token. Thyra prevents that: it lets a
  machine go on with what it sends only once that has its config. Somebody who takes over
  Thyra's address for those three hours would still get the token.
- An `http` gate fetches a URL from wherever Thyra runs. Gates come from the same commits,
  so that is as trusted as the rest of `machineconfig/`.
