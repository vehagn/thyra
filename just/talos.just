import "common.just"

set working-directory := ".."

[private]
default:
    @just --list talos --unsorted

# Register talos/schematic.yaml with the Image Factory and write its ID to talos/versions.env
schematic:
    #!/usr/bin/env bash
    set -euo pipefail
    id=$(curl -fsSX POST --data-binary @talos/schematic.yaml {{factory_url}}/schematics | jq -r .id)
    [[ "$id" =~ ^[0-9a-f]{64}$ ]] || { echo "unexpected schematic ID: $id" >&2; exit 1; }
    perl -pi -e "s/^SCHEMATIC_ID=.*/SCHEMATIC_ID=$id/" talos/versions.env
    echo "SCHEMATIC_ID=$id in talos/versions.env: commit it, so Thyra installs and upgrades with it."

# Render machines from talos/machines.yaml into build/cluster (no names: all of them)
render *names:
    #!/usr/bin/env bash
    {{lib}}
    require_file "$SECRETS/cluster-secrets.yaml" "run 'just cluster init'"
    require_schematic
    targets=({{names}})
    [ ${#targets[@]} -gt 0 ] || targets=(--all)
    thyra_cli render --secrets "$SECRETS/cluster-secrets.yaml" --out build/cluster "${targets[@]}"

# Render and validate every machine's config with throwaway secrets, as CI does
check:
    @{{lib}}; SCHEMATIC_ID=check thyra_cli render --check --throwaway-secrets --all

# TALOS_REGISTRY is a repository such as the cluster's zot: host:port/homelab/talos-installer.
#
# Build the installer image locally from installer-base and our extensions, and push it to TALOS_REGISTRY
installer:
    #!/usr/bin/env bash
    {{lib}}
    require_var TALOS_REGISTRY "the repository to push to, e.g. 10.0.50.20:5000/homelab/talos-installer"
    local_base_args
    imager build/installer installer --arch amd64 "${args[@]}"
    ref="$TALOS_REGISTRY:$TALOS_VERSION"
    crane push --insecure build/installer/installer-amd64.tar "$ref"
    echo "Pushed $ref@$(crane digest --insecure "$ref")"
    echo "Set TALOS_INSTALLER=$TALOS_REGISTRY in talos/versions.env to upgrade from it."
