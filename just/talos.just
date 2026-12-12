import "common.just"

set working-directory := ".."

[private]
default:
    @just --list talos --unsorted

# Register the Cluster's schematic (spec.talos.schematic) with the Image Factory, so it serves its installer
schematic:
    #!/usr/bin/env bash
    {{lib}}
    id=$(thyra_cli cluster schematic --dir "$THYRA_PATH" | curl -fsSX POST --data-binary @- {{factory_url}}/schematics | jq -r .id)
    [ "$id" = "$SCHEMATIC_ID" ] || die "the Image Factory says the schematic is $id, Thyra worked out $SCHEMATIC_ID"
    echo "Registered schematic $id: machines install and upgrade from {{factory}}/metal-installer/$id:$TALOS_VERSION"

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

# Render machines from talos/machines/ into build/cluster (no names: all of them)
render *names:
    #!/usr/bin/env bash
    {{lib}}
    require_file "$SECRETS/cluster-secrets.yaml" "run 'just cluster init'"
    targets=({{names}})
    [ ${#targets[@]} -gt 0 ] || targets=(--all)
    thyra_cli render --dir "$THYRA_PATH" --secrets "$SECRETS/cluster-secrets.yaml" --out build/cluster "${targets[@]}"

# Render and validate every machine's config with throwaway secrets, as CI does
check:
    @{{lib}}; thyra_cli render --dir "$THYRA_PATH" --check --throwaway-secrets --all

# The repository is TALOS_REGISTRY, else spec.talos.installer in cluster.yaml: e.g.
# ghcr.io/<you>/talos-installer (crane auth login ghcr.io first) or a registry of your own.
# A host:port registry is pushed to over plain HTTP, and machines then need a
# RegistryMirrorConfig that says so (docs/secure-boot.md). With secureBoot: true it is
# signed with our keys, and has to be rebuilt and pushed for every Talos version before
# the upgrade.
#
# Build the installer image locally from installer-base and our extensions, and push it
installer:
    #!/usr/bin/env bash
    {{lib}}
    registry=${TALOS_REGISTRY:-${TALOS_INSTALLER:-}}
    [ -n "$registry" ] || die "set spec.talos.installer in $THYRA_PATH/cluster.yaml (or TALOS_REGISTRY): the repository to push to"
    command -v crane > /dev/null || die "crane is missing: it pushes the image ('just in talos installer' has it)"
    schematic_args
    kind=installer file=installer-$TALOS_ARCH.tar
    ! secureboot || kind=secureboot-installer file=installer-$TALOS_ARCH-secureboot.tar
    echo "Building the $kind with the Talos imager..."
    imager build/installer "$kind" --arch "$TALOS_ARCH" --base-installer-image "$INSTALLER_BASE" "${args[@]}"
    ref="$registry:$TALOS_VERSION"
    # A host:port registry is taken to speak plain HTTP.
    insecure=()
    [[ "${registry%%/*}" != *:* ]] || insecure=(--insecure)
    crane push "${insecure[@]}" "build/installer/$file" "$ref"
    echo "Pushed $ref@$(crane digest "${insecure[@]}" "$ref")"
    if [ "${TALOS_INSTALLER:-}" = "$registry" ]; then
      echo "Machines install and upgrade from it (spec.talos.installer in $THYRA_PATH/cluster.yaml)."
    else
      echo "spec.talos.installer in $THYRA_PATH/cluster.yaml is '${TALOS_INSTALLER:-}': machines pull from there, so it must name this same repository as they reach it."
    fi
