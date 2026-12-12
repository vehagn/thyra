# machines

One `Machine` per file, `<name>.yaml`, named after the machine (its hostname):

```yaml
apiVersion: thyroros.dev/v1alpha1
kind: Machine
metadata:
  name: node-1             # any DNS label: lower case, digits and hyphens
spec:
  role: controlplane       # or worker
  uuid: 03000200-0400-0500-0006-000700080009
  serial: ""
  mac: "02:00:00:00:00:01"
  tokenSha256: ""          # sha256 of the token on its boot medium
  address: 192.0.2.11      # where Thyra reaches its Talos API once installed
```

A machine shows up as pending in Thyra (`thyra machines`) when it boots its boot medium.
Its config is common/, then <role>/, then nodes/<name>/, with the hostname set to its
name (`thyra render <name>` to see it). Nothing here is secret: the token itself lives
only on the boot medium and in your local secrets.
