import "common.just"

set working-directory := ".."

[private]
default:
    @just --list cluster --unsorted

# Create the cluster's Talos secrets bundle (once). Thyra borrows it during a sync.
init:
    #!/usr/bin/env bash
    {{lib}}
    private_dir "$SECRETS"
    [ -f "$SECRETS/cluster-secrets.yaml" ] || talosctl gen secrets -o "$SECRETS/cluster-secrets.yaml"
    chmod 600 "$SECRETS/cluster-secrets.yaml"

# Start etcd on the first control plane (once; refuses if etcd runs anywhere)
bootstrap *args:
    @{{lib}}; thyra_repo_cli etcd bootstrap --secrets "$SECRETS/cluster-secrets.yaml" {{args}}

# Save an etcd snapshot (os:etcd:backup certificate only); --out <file> to choose where
snapshot *args:
    @{{lib}}; thyra_repo_cli etcd snapshot --secrets "$SECRETS/cluster-secrets.yaml" {{args}}

# A certificate for talosctl, minted from the secrets bundle for the control planes in
# talos/machines/. It can't be revoked, so it expires: 12h by default, 168h at most.
#
# Write .secrets/talosconfig: your own Talos API access (os:admin) for ttl
talosconfig ttl="12h":
    #!/usr/bin/env bash
    {{lib}}
    require_file "$SECRETS/cluster-secrets.yaml" "run 'just cluster init'"
    thyra_cli talosconfig --dir "$THYRA_PATH" --secrets "$SECRETS/cluster-secrets.yaml" --ttl {{ttl}} --out "$SECRETS/talosconfig"
    echo "export TALOSCONFIG=$PWD/$SECRETS/talosconfig    # then e.g. talosctl get members"

# Write .secrets/kubeconfig: your own cluster-admin access for ttl, minted the same way
kubeconfig ttl="12h":
    #!/usr/bin/env bash
    {{lib}}
    require_file "$SECRETS/cluster-secrets.yaml" "run 'just cluster init'"
    thyra_cli kubeconfig --dir "$THYRA_PATH" --secrets "$SECRETS/cluster-secrets.yaml" --ttl {{ttl}} --out "$SECRETS/kubeconfig"
    echo "export KUBECONFIG=$PWD/$SECRETS/kubeconfig    # then e.g. kubectl get nodes"
