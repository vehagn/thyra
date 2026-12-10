# https://just.systems — run `just` to list recipes.
# Recipes with more than one line source hack/lib.sh for versions, secrets and helpers.

set shell := ["bash", "-euo", "pipefail", "-c"]

coordinator_ip := "10.0.30.10" # TODO: confirm (proposed VLAN 30 address)
thyra_url := "https://thyra.stonegarden.dev:8443"
thyra_image := "ghcr.io/vehagn/thyra/thyra"
container_cli := env("CONTAINER_CLI", "podman")

# Where Talos images come from: "factory" (Image Factory) or "local" (built here with the imager)
image_source := env("IMAGE_SOURCE", "factory")
# Image Factory to use: the public one, or the coordinator's own (TALOS_FACTORY=10.0.30.10:8080)
factory := env("TALOS_FACTORY", "factory.talos.dev")
factory_is_public := if factory == "factory.talos.dev" { "true" } else { "false" }
factory_url := if factory_is_public == "true" { "https://" + factory } else { "http://" + factory }
# true adds the self-hosted Image Factory (talos/coordinator/optional/) to the coordinator
image_factory := env("IMAGE_FACTORY", "false")
local_installer := coordinator_ip + ":5000/homelab/talos-installer"

build := "build/coordinator"
config := build / "coordinator.yaml"
talosctl := "talosctl --talosconfig " + build / "talosconfig"
lib := "source hack/lib.sh"

[private]
default:
    @just --list --unsorted

# Register talos/schematic.yaml with the Image Factory and print its ID for versions.env
talos-schematic:
    curl -fsSX POST --data-binary @talos/schematic.yaml {{factory_url}}/schematics | jq -r .id

# Create the coordinator's Talos secrets, the Thyra admin token and the factory key (once)
coordinator-init:
    #!/usr/bin/env bash
    {{lib}}
    private_dir "$SECRETS"
    [ -f "$SECRETS/coordinator-secrets.yaml" ] || talosctl gen secrets -o "$SECRETS/coordinator-secrets.yaml"
    [ -f "$SECRETS/coordinator.env" ] || cat > "$SECRETS/coordinator.env" <<ENV
    # Bearer token for the Thyra admin API (CLI). Only its sha256 goes into the machine config.
    THYRA_ADMIN_TOKEN=$(openssl rand -hex 32)
    # Cloudflare API token with Zone:DNS:Edit, for Thyra's certificate.
    CF_DNS_API_TOKEN=
    ENV
    # Signs the optional Image Factory's cache. Made even if the factory is off, so turning
    # it on later needs no new key.
    [ -f "$SECRETS/image-factory-signing.key" ] || openssl ecparam -name prime256v1 -genkey -noout -out "$SECRETS/image-factory-signing.key"
    chmod 600 "$SECRETS"/*
    echo "Now set CF_DNS_API_TOKEN in $SECRETS/coordinator.env, and run 'just thyra-password'"

# Render the coordinator's machine config and talosconfig into build/coordinator
coordinator-render:
    #!/usr/bin/env bash
    {{lib}}
    require_file "$SECRETS/coordinator-secrets.yaml" "run 'just coordinator-init'"
    require_var CF_DNS_API_TOKEN "set it in $SECRETS/coordinator.env"
    require_var THYRA_ADMIN_TOKEN "run 'just coordinator-init'"
    require_var THYRA_ADMIN_PASSWORD_HASH "set a password for Thyra's web login with 'just thyra-password'"
    require_schematic
    THYRA_ADMIN_TOKEN_SHA256=$(sha256 "$THYRA_ADMIN_TOKEN")
    export THYRA_ADMIN_TOKEN_SHA256
    extra=()
    if [ "{{image_factory}}" = true ]; then
      require_file "$SECRETS/image-factory-signing.key" "run 'just coordinator-init'"
      extra=(--patch talos/coordinator/optional/image-factory.yaml
        --etc-file "image-factory/cache-signing-key.key=$SECRETS/image-factory-signing.key")
    fi
    rm -rf {{build}}
    thyra_cli render coordinator --secrets "$SECRETS/coordinator-secrets.yaml" \
      --out {{build}} --talosconfig-endpoint {{coordinator_ip}} "${extra[@]}"

# First install: push the config to a coordinator booted from the Talos ISO
coordinator-install ip: coordinator-render
    talosctl apply-config --insecure --nodes {{ip}} --file {{config}}

# Re-render and apply the config to the running coordinator (extra args go to talosctl)
coordinator-apply *args: coordinator-render
    {{talosctl}} apply-config --file {{config}} {{args}}

# Show what coordinator-apply would change
coordinator-diff: (coordinator-apply "--dry-run")

# Upgrade the coordinator to TALOS_VERSION and SCHEMATIC_ID from versions.env
coordinator-upgrade:
    {{lib}}; require_schematic; {{talosctl}} upgrade --image "factory.talos.dev/metal-installer/$SCHEMATIC_ID:$TALOS_VERSION"

# Containers, volumes and recent logs on the coordinator
coordinator-status:
    {{talosctl}} get containerstatus
    {{talosctl}} get volumestatus
    for c in zot thyra; do {{talosctl}} logs --namespace taloscontainers "$c" --tail 20; done

# Create the cluster's Talos secrets bundle (once). Thyra borrows it during a sync.
cluster-init:
    #!/usr/bin/env bash
    {{lib}}
    private_dir "$SECRETS"
    [ -f "$SECRETS/cluster-secrets.yaml" ] || talosctl gen secrets -o "$SECRETS/cluster-secrets.yaml"
    chmod 600 "$SECRETS/cluster-secrets.yaml"

# Render machines from talos/machines.yaml into build/cluster (no names: all of them)
render *names:
    #!/usr/bin/env bash
    {{lib}}
    require_file "$SECRETS/cluster-secrets.yaml" "run 'just cluster-init'"
    require_schematic
    targets=({{names}})
    [ ${#targets[@]} -gt 0 ] || targets=(--all)
    thyra_cli render --secrets "$SECRETS/cluster-secrets.yaml" --out build/cluster "${targets[@]}"

# Render and validate every config with throwaway secrets, as CI does
render-check:
    #!/usr/bin/env bash
    {{lib}}
    export THYRA_ADMIN_TOKEN_SHA256=check THYRA_ADMIN_PASSWORD_HASH=check CF_DNS_API_TOKEN=check SCHEMATIC_ID=check
    thyra_cli render --check --throwaway-secrets --all coordinator \
      --patch talos/coordinator/optional/image-factory.yaml

# Run Thyra's tests
thyra-test:
    go -C thyra vet ./...
    go -C thyra test ./...

# Build the Thyra container image locally (CI publishes tagged releases to ghcr.io)
thyra-image tag="dev":
    {{container_cli}} build -f thyra/Containerfile -t {{thyra_image}}:{{tag}} thyra

# Run the Thyra CLI against the coordinator, e.g. `just thyra machines`
thyra *args:
    @{{lib}}; THYRA_URL={{thyra_url}} thyra_cli {{args}}

# List machines Thyra has seen (pending, approved, enrolled)
thyra-machines: (thyra "machines")

# Hand a rendered config to one machine; it waits up to ttl for the machine to fetch it
thyra-approve uuid config token_sha256 ttl="2h": (thyra "approve" uuid "--config" config "--token-sha256" token_sha256 "--ttl" ttl)

# Drop a config that is still waiting for a machine
thyra-revoke uuid: (thyra "revoke" uuid)

# Remove a machine from Thyra's list
thyra-forget uuid: (thyra "forget" uuid)

# Set the password for Thyra's web login (user "admin"); only its bcrypt hash is kept
thyra-password:
    #!/usr/bin/env bash
    {{lib}}
    env="$SECRETS/coordinator.env"
    require_file "$env" "run 'just coordinator-init'"
    read -rsp "New password for Thyra's web login (12 to 72 characters): " pw; echo
    read -rsp "Again: " again; echo
    [ "$pw" = "$again" ] || die "the passwords differ"
    hash=$(printf '%s' "$pw" | thyra_cli hash-password)
    # Single quotes: the hash is full of $ and the file is sourced by bash.
    { grep -v '^THYRA_ADMIN_PASSWORD_HASH=' "$env" || true
      printf "THYRA_ADMIN_PASSWORD_HASH='%s'\n" "$hash"; } > "$env.new"
    mv "$env.new" "$env" && chmod 600 "$env"
    echo "Saved in $env. 'just coordinator-apply' puts it on the coordinator."

# Open the Thyra web page
thyra-ui:
    open {{thyra_url}} 2>/dev/null || xdg-open {{thyra_url}}

# Create a node's enrolment token (once) and print its sha256 for talos/machines.yaml
node-token name:
    #!/usr/bin/env bash
    {{lib}}
    private_dir "$SECRETS" "$SECRETS/nodes"
    t="$SECRETS/nodes/{{name}}.token"
    [ -f "$t" ] || { openssl rand -hex 32 > "$t"; chmod 600 "$t"; }
    echo "tokenSha256 for {{name}}: $(sha256 "$(tr -d '\n' < "$t")")"

# source=factory starts from the Image Factory installer for our schematic; source=local
# starts from installer-base and adds the extensions here (needs crane and yq). Either way
# the token is added on this machine and never sent anywhere.
#
# Build a node's bootstrap ISO: our extensions plus a talos.config pointing at Thyra with its token
node-iso name source=image_source: (node-token name)
    #!/usr/bin/env bash
    {{lib}}
    token=$(tr -d '\n' < "$SECRETS/nodes/{{name}}.token")
    case "{{source}}" in
      factory)
        require_schematic
        args=(--base-installer-image "{{factory}}/metal-installer/$SCHEMATIC_ID:$TALOS_VERSION")
        # The self-hosted factory on the coordinator speaks plain HTTP.
        [ "{{factory_is_public}}" = true ] || args+=(--insecure) ;;
      local)
        local_base_args ;;
      *) die "source must be factory or local" ;;
    esac
    out=build/iso/{{name}}
    iso="build/iso/{{name}}-$TALOS_VERSION.iso"
    private_dir build/iso
    imager "$out" iso --arch amd64 "${args[@]}" \
      --extra-kernel-arg "talos.config={{thyra_url}}/v1/config?uuid=\${uuid}&serial=\${serial}&mac=\${mac}&token=$token"
    mv "$out/metal-amd64.iso" "$iso" && rm -rf "$out"
    echo "$iso (contains the node's token: don't share it)"

# Build the installer image locally from installer-base and our extensions, and push it to zot
talos-installer:
    #!/usr/bin/env bash
    {{lib}}
    local_base_args
    imager build/installer installer --arch amd64 "${args[@]}"
    ref="{{local_installer}}:$TALOS_VERSION"
    crane push --insecure build/installer/installer-amd64.tar "$ref"
    echo "Pushed $ref@$(crane digest --insecure "$ref")"
    echo "Use it as UnattendedInstallConfig .installer.image to install from the local build."

# Write a node's ISO to its eMMC module in a USB adapter on this Mac (disk: e.g. disk4)
node-iso-flash name disk:
    #!/usr/bin/env bash
    {{lib}}
    iso="build/iso/{{name}}-$TALOS_VERSION.iso"
    require_file "$iso" "run 'just node-iso {{name}}'"
    diskutil info {{disk}} | grep -Eq 'Device Location: +External' || die "{{disk}} is not an external disk, refusing"
    diskutil info {{disk}} | grep -E 'Media Name|Disk Size'
    read -rp "Erase {{disk}} and write $iso to it? Type the disk name to confirm: " ok
    [ "$ok" = "{{disk}}" ] || die "aborted"
    diskutil unmountDisk {{disk}}
    sudo dd if="$iso" of=/dev/r{{disk}} bs=4m status=progress
    sync && diskutil eject {{disk}}

# Test lab (hack/lab/, see README.md): Talos VMs that boot like the H5s, with Thyra on this
# machine. arm64 VMs on an Apple silicon Mac, amd64 on x86 Linux with KVM; no nesting.
# Set LAB_HOST=<ssh host> to run the lab recipes on a Linux machine from here instead.

# Start Thyra and LAB_NODES (4) Talos VMs that wait in Thyra as pending machines
lab-up:
    hack/lab/up.sh

# Show the lab's VMs and the machines Thyra has seen
lab-status:
    hack/lab/status.sh

# Run the end-to-end scenarios against the lab: all, or one of token, enrol, bootstrap, sync-signed
e2e scenario="":
    hack/lab/e2e.sh {{scenario}}

# Stop Thyra and remove the lab's VMs and state (keeps downloaded ISOs)
lab-destroy:
    hack/lab/destroy.sh
