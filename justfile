# https://just.systems — run `just` to list recipes.
# Recipes with more than one line source hack/lib.sh for versions, secrets and helpers.

set shell := ["bash", "-euo", "pipefail", "-c"]

thyra_domain := env("THYRA_DOMAIN", "thyra.stonegarden.dev") # TODO: confirm the name
thyra_url := "https://" + thyra_domain + ":8443"
thyra_image := "ghcr.io/vehagn/thyra/thyra"
container_cli := env("CONTAINER_CLI", "podman")

# Where Talos images come from: "factory" (Image Factory) or "local" (built here with the imager)
image_source := env("IMAGE_SOURCE", "factory")
# Image Factory to use: the public one, or a self-hosted one (TALOS_FACTORY=host:port, plain HTTP)
factory := env("TALOS_FACTORY", "factory.talos.dev")
factory_is_public := if factory == "factory.talos.dev" { "true" } else { "false" }
factory_url := if factory_is_public == "true" { "https://" + factory } else { "http://" + factory }

lib := "source hack/lib.sh"

[private]
default:
    @just --list --unsorted

# Register talos/schematic.yaml with the Image Factory and print its ID for versions.env
talos-schematic:
    curl -fsSX POST --data-binary @talos/schematic.yaml {{factory_url}}/schematics | jq -r .id

# Create Thyra's admin token and env file (once); then set the Cloudflare token and email in it
thyra-init:
    #!/usr/bin/env bash
    {{lib}}
    private_dir "$SECRETS"
    [ -f "$SECRETS/thyra.env" ] || cat > "$SECRETS/thyra.env" <<ENV
    # Bearer token for the Thyra admin API (CLI). Thyra itself only gets its sha256.
    THYRA_ADMIN_TOKEN=$(openssl rand -hex 32)
    # Cloudflare API token with Zone:DNS:Edit, for Thyra's certificate (ACME DNS-01).
    CF_DNS_API_TOKEN=
    # Let's Encrypt account email.
    ACME_EMAIL=
    ENV
    chmod 600 "$SECRETS/thyra.env"
    echo "Now set CF_DNS_API_TOKEN and ACME_EMAIL in $SECRETS/thyra.env, run 'just thyra-password',"
    echo "and put your SSH signing key in $THYRA_ALLOWED_SIGNERS (see README: Following the repository)."

# Run Thyra on this machine in a container, following the repo; nodes reach it at thyra_domain
thyra-local tag="dev":
    #!/usr/bin/env bash
    {{lib}}
    require_file "$SECRETS/thyra.env" "run 'just thyra-init'"
    require_var THYRA_ADMIN_TOKEN "run 'just thyra-init'"
    require_var CF_DNS_API_TOKEN "set it in $SECRETS/thyra.env"
    require_var ACME_EMAIL "set it in $SECRETS/thyra.env"
    require_var THYRA_ADMIN_PASSWORD_HASH "set a password for the web login with 'just thyra-password'"
    require_file "$THYRA_ALLOWED_SIGNERS" "list the SSH keys whose signed commits Thyra trusts"
    private_dir "$THYRA_STATE_DIR"
    # Rootless podman maps the container user to you, so it can write the state folder.
    user=(--user "$(id -u):$(id -g)")
    [ "{{container_cli}}" != podman ] || user+=(--userns keep-id)
    exec {{container_cli}} run --rm --name thyra -p 8443:8443 "${user[@]}" \
      -v "$THYRA_STATE_DIR:/state" -v "$THYRA_ALLOWED_SIGNERS:/etc/thyra/allowed_signers:ro" \
      -e THYRA_DOMAIN={{thyra_domain}} -e THYRA_DATA=/state/acme -e THYRA_STATE_DIR=/state \
      -e THYRA_REPO="$THYRA_REPO" -e THYRA_ALLOWED_SIGNERS=/etc/thyra/allowed_signers \
      -e THYRA_ADMIN_TOKEN_SHA256="$(sha256 "$THYRA_ADMIN_TOKEN")" -e THYRA_ADMIN_PASSWORD_HASH \
      -e CF_DNS_API_TOKEN -e ACME_EMAIL \
      {{thyra_image}}:{{tag}}

# What the signed head of the repo would change (only reads; extra args go to thyra plan)
thyra-plan *args:
    @{{lib}}; thyra_cli plan --repo "$THYRA_REPO" --state-dir "$THYRA_STATE_DIR" --allowed-signers "$THYRA_ALLOWED_SIGNERS" {{args}}

# Apply the signed head of the repo, one machine at a time behind the gates (extra args go to thyra sync)
thyra-sync *args:
    @{{lib}}; require_file "$SECRETS/cluster-secrets.yaml" "run 'just cluster-init'"; thyra_cli sync --repo "$THYRA_REPO" --state-dir "$THYRA_STATE_DIR" --allowed-signers "$THYRA_ALLOWED_SIGNERS" --secrets "$SECRETS/cluster-secrets.yaml" {{args}}

# Start etcd on the first control plane in talos/machines.yaml (once; refuses if etcd runs anywhere)
cluster-bootstrap *args:
    @{{lib}}; thyra_cli bootstrap --repo "$THYRA_REPO" --state-dir "$THYRA_STATE_DIR" --allowed-signers "$THYRA_ALLOWED_SIGNERS" --secrets "$SECRETS/cluster-secrets.yaml" {{args}}

# Save an etcd snapshot (os:etcd:backup certificate only); --out <file> to choose where
etcd-snapshot *args:
    @{{lib}}; thyra_cli etcd-snapshot --repo "$THYRA_REPO" --state-dir "$THYRA_STATE_DIR" --allowed-signers "$THYRA_ALLOWED_SIGNERS" --secrets "$SECRETS/cluster-secrets.yaml" {{args}}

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

# Render and validate every machine's config with throwaway secrets, as CI does
render-check:
    @{{lib}}; SCHEMATIC_ID=check thyra_cli render --check --throwaway-secrets --all

# Run Thyra's tests
thyra-test:
    go -C thyra vet ./...
    go -C thyra test ./...

# Build the Thyra container image locally (CI publishes tagged releases to ghcr.io)
thyra-image tag="dev":
    {{container_cli}} build -f thyra/Containerfile -t {{thyra_image}}:{{tag}} thyra

# Run the Thyra CLI against the running Thyra, e.g. `just thyra machines`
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

# Lend the cluster's secrets bundle to the running Thyra: it syncs and enrols from git until ttl
thyra-unlock ttl="2h":
    @{{lib}}; require_file "$SECRETS/cluster-secrets.yaml" "run 'just cluster-init'"; THYRA_URL={{thyra_url}} thyra_cli unlock --secrets "$SECRETS/cluster-secrets.yaml" --ttl {{ttl}}

# Take the secrets bundle back from the running Thyra
thyra-lock: (thyra "lock")

# Set the password for Thyra's web login (user "admin"); only its bcrypt hash is kept
thyra-password:
    #!/usr/bin/env bash
    {{lib}}
    env="$SECRETS/thyra.env"
    require_file "$env" "run 'just thyra-init'"
    read -rsp "New password for Thyra's web login (12 to 72 characters): " pw; echo
    read -rsp "Again: " again; echo
    [ "$pw" = "$again" ] || die "the passwords differ"
    hash=$(printf '%s' "$pw" | thyra_cli hash-password)
    # Single quotes: the hash is full of $ and the file is sourced by bash.
    { grep -v '^THYRA_ADMIN_PASSWORD_HASH=' "$env" || true
      printf "THYRA_ADMIN_PASSWORD_HASH='%s'\n" "$hash"; } > "$env.new"
    mv "$env.new" "$env" && chmod 600 "$env"
    echo "Saved in $env. Restart Thyra ('just thyra-local') to use it."

# Create the in-cluster Thyra's Secret from .secrets/thyra.env and your allowed_signers (kubectl)
thyra-cluster-secret:
    #!/usr/bin/env bash
    {{lib}}
    require_var THYRA_ADMIN_TOKEN "run 'just thyra-init'"
    require_var THYRA_ADMIN_PASSWORD_HASH "run 'just thyra-password'"
    require_file "$THYRA_ALLOWED_SIGNERS" "list the SSH keys whose signed commits Thyra trusts"
    kubectl create namespace thyra --dry-run=client -o yaml | kubectl apply -f -
    kubectl -n thyra create secret generic thyra --dry-run=client -o yaml \
      --from-literal=THYRA_ADMIN_TOKEN_SHA256="$(sha256 "$THYRA_ADMIN_TOKEN")" \
      --from-literal=THYRA_ADMIN_PASSWORD_HASH="$THYRA_ADMIN_PASSWORD_HASH" \
      --from-literal=CF_DNS_API_TOKEN="$CF_DNS_API_TOKEN" --from-literal=ACME_EMAIL="$ACME_EMAIL" \
      --from-file=allowed_signers="$THYRA_ALLOWED_SIGNERS" | kubectl apply -f -

# Move the laptop's Thyra state to the Thyra in the cluster; connect = its LB address:8443
thyra-handover connect:
    @{{lib}}; THYRA_URL={{thyra_url}} thyra_cli handover --state-dir "$THYRA_STATE_DIR" --connect {{connect}}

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
        # A self-hosted factory speaks plain HTTP.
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

# TALOS_REGISTRY is a repository such as the cluster's zot: host:port/homelab/talos-installer.
#
# Build the installer image locally from installer-base and our extensions, and push it to TALOS_REGISTRY
talos-installer:
    #!/usr/bin/env bash
    {{lib}}
    require_var TALOS_REGISTRY "the repository to push to, e.g. 10.0.50.20:5000/homelab/talos-installer"
    local_base_args
    imager build/installer installer --arch amd64 "${args[@]}"
    ref="$TALOS_REGISTRY:$TALOS_VERSION"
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
