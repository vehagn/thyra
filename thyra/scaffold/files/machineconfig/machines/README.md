# Machines

Each machine has its own file in this folder, named after its hostname. It says what kind of machine it is, how
to recognise it, and what sets it apart from the others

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

You don't have to write these yourself, since `thyra bootstrap` and `thyra node add` create them for you. To
change something for only one machine, add it to `patches`.

If you want to get rid of a machine, run `thyra node remove <name>` instead of just deleting its file. This also
drains the machine and wipes it.

## The finished configuration

Thyra puts together the configuration of a machine from the documents in `common/`, the folder for its role, any
`classes` it has, and lastly its own `patches`. You can take a look at the result by running

```sh
thyra render <name>
```

which saves it in `.thyra/render/`. Note that it contains the keys to the cluster, so don't share it with
anyone.

The files in this folder don't contain anything secret. The token itself is only on the boot medium, and in
`.thyra/` on your computer.
