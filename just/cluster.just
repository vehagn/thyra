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

# Start etcd on the first control plane in talos/machines.yaml (once; refuses if etcd runs anywhere)
bootstrap *args:
    @{{lib}}; thyra_repo_cli bootstrap --secrets "$SECRETS/cluster-secrets.yaml" {{args}}

# Save an etcd snapshot (os:etcd:backup certificate only); --out <file> to choose where
snapshot *args:
    @{{lib}}; thyra_repo_cli etcd-snapshot --secrets "$SECRETS/cluster-secrets.yaml" {{args}}
