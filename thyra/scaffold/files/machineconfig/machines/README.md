# machines

Each machine has a file here, named after its hostname. It contains everything about that machine, including the
Talos documents that only this one gets

```yaml
apiVersion: thyroros.dev/v1alpha1
kind: Machine
metadata:
  name: node-1             # lower-case letters, digits, and hyphens
spec:
  role: controlplane       # or worker
  uuid: 03000200-0400-0500-0006-000700080009   # from its firmware, and what Thyra recognises it by
  serial: ""
  mac: "02:00:00:00:00:01"
  tokenSha256: ""          # SHA-256 hash of the token on its boot medium
  address: 192.0.2.11      # where Thyra can reach it once it's installed
  classes: []              # optional: folders in classes/, for this type of machine
  patches:                 # optional: Talos documents for only this machine
    - apiVersion: v1alpha1
      kind: LinkAliasConfig
      name: lan
      selector:
        match: mac(link.permanent_addr) == "02:00:00:00:00:01"
```

`thyra bootstrap` and `thyra node add` create these files for you, and you can add `patches` by hand. To take
out a machine, run `thyra node remove <name>` instead of deleting its file, since the machine should also be
drained and wiped.

The configuration of a machine is made from the documents in `common/`, then its role, then its classes, and
lastly its own `patches`. You can see the result by running `thyra render <name>`, which saves it in
`.thyra/render/`. Note that it contains the cluster's keys.

Nothing in this folder is secret. The token itself is only on the boot medium, and in `.thyra/` on your
computer.
