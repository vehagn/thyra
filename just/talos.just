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

# Uses talosctl. The keys stay in .secrets/secureboot: back them up with the secrets
# bundle. Machines that enrolled them boot nothing else signed by others, and a TPM-sealed
# disk only opens with them.
#
# Make the Secure Boot keys (once): one signs the boot images, one the TPM PCR policy
keys:
    #!/usr/bin/env bash
    {{lib}}
    dir="$SECRETS/secureboot"
    [ ! -e "$dir/uki-signing-key.pem" ] || die "$dir already has keys; they can't be replaced on enrolled machines"
    private_dir "$SECRETS" "$dir"
    talosctl gen secureboot uki --common-name "${SECUREBOOT_NAME:-Talos Secure Boot}" -o "$dir"
    talosctl gen secureboot pcr -o "$dir"
    chmod 600 "$dir"/*
    echo "$dir: uki-signing-{key,cert}.pem, pcr-signing-key.pem. Back them up with the secrets bundle."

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

# The repository is TALOS_REGISTRY, else TALOS_INSTALLER from versions.env: e.g. a
# registry of your own (host:port/talos/talos-installer, plain HTTP) or ghcr.io/<you>/talos-installer
# (crane auth login ghcr.io first). With SECUREBOOT=true it is signed with our keys, and
# has to be rebuilt and pushed for every TALOS_VERSION before the upgrade.
#
# Build the installer image locally from installer-base and our extensions, and push it
installer:
    #!/usr/bin/env bash
    {{lib}}
    registry=${TALOS_REGISTRY:-${TALOS_INSTALLER:-}}
    [ -n "$registry" ] || die "set TALOS_INSTALLER in talos/versions.env (or TALOS_REGISTRY): the repository to push to"
    local_base_args
    kind=installer file=installer-amd64.tar
    ! secureboot || kind=secureboot-installer file=installer-amd64-secureboot.tar
    imager build/installer "$kind" --arch amd64 "${args[@]}"
    ref="$registry:$TALOS_VERSION"
    # A host:port registry is taken to speak plain HTTP.
    insecure=()
    [[ "${registry%%/*}" != *:* ]] || insecure=(--insecure)
    crane push "${insecure[@]}" "build/installer/$file" "$ref"
    echo "Pushed $ref@$(crane digest "${insecure[@]}" "$ref")"
    echo "Set TALOS_INSTALLER=$TALOS_REGISTRY in talos/versions.env to upgrade from it."
