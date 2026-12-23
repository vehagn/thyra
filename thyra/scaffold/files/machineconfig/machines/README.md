# machines

One `Machine` per file, `<name>.yaml`, named after the machine (its hostname).
Everything about one machine is here, including the Talos documents only it gets:

```yaml
apiVersion: thyroros.dev/v1alpha1
kind: Machine
metadata:
  name: node-1             # any DNS label: lower case, digits and hyphens
spec:
  role: controlplane       # or worker
  uuid: 03000200-0400-0500-0006-000700080009   # its firmware's: Thyra knows it by this
  serial: ""
  mac: "02:00:00:00:00:01"
  tokenSha256: ""          # sha256 of the token on its boot medium
  address: 192.0.2.11      # where Thyra reaches its Talos API once installed
  classes: []              # optional: folders in classes/, for what a type of machine shares
  patches:                 # optional: Talos documents for this machine alone
    - apiVersion: v1alpha1
      kind: LinkAliasConfig
      name: lan
      selector:
        match: mac(link.permanent_addr) == "02:00:00:00:00:01"
```

`thyra bootstrap` and `thyra node add` write a Machine for each machine they enrol; add
`patches` by hand. To take a machine out, run `thyra node remove <name>` rather than delete
its file: that also drains and wipes it.

A machine's config is common/, then <role>/, then its classes, then its `spec.patches`, with the hostname set to
its name. `thyra render <name>` writes it to `.thyra/render/`, with the cluster's keys in
it. Nothing here is secret: the token itself lives only on the boot medium and in your
local secrets.
