import "common.just"

set working-directory := ".."

# Example values for the chart's required settings, to lint and render it as CI does.
chart_check_values := "domain=thyra.example.com,repo.url=https://github.com/example/cluster"

[private]
default:
    @just --list thyra --unsorted

# Create Thyra's admin token and env file (once); then set the Cloudflare token and email in it
init:
    #!/usr/bin/env bash
    {{lib}}
    private_dir "$SECRETS"
    [ -f "$SECRETS/thyra.env" ] || cat > "$SECRETS/thyra.env" <<ENV
    # Where nodes and the CLI reach Thyra: a name your network resolves to it, or its IP.
    # Boot ISOs carry it, so settle it before 'just node iso'.
    THYRA_DOMAIN=thyra.example.com
    # The git repository with your cluster's talos/ folder, which Thyra follows (an https
    # URL, since Thyra fetches it from a container), and its branch.
    THYRA_REPO=
    THYRA_BRANCH=main
    # Only for a private repository: a read-only access token for it (sent over https only).
    #THYRA_REPO_TOKEN=
    # acme: a Let's Encrypt certificate through Cloudflare DNS (set the two below).
    # files: a certificate from your own CA ('just thyra ca'), e.g. for an IP.
    THYRA_TLS=acme
    # Bearer token for the Thyra admin API (CLI). Thyra itself only gets its sha256.
    THYRA_ADMIN_TOKEN=$(openssl rand -hex 32)
    # Cloudflare API token with Zone:DNS:Edit, for Thyra's certificate (ACME DNS-01).
    CF_DNS_API_TOKEN=
    # Let's Encrypt account email.
    ACME_EMAIL=
    ENV
    chmod 600 "$SECRETS/thyra.env"
    echo "Now set THYRA_DOMAIN, THYRA_REPO, and CF_DNS_API_TOKEN and ACME_EMAIL (or THYRA_TLS=files) in"
    echo "$SECRETS/thyra.env, run 'just thyra password',"
    echo "and put your SSH signing key in $THYRA_ALLOWED_SIGNERS (see README: Following the repository)."

# Run Thyra on this machine in a container, following the repo; nodes reach it at THYRA_DOMAIN
local tag="dev":
    #!/usr/bin/env bash
    {{lib}}
    require_file "$SECRETS/thyra.env" "run 'just thyra init'"
    require_var THYRA_ADMIN_TOKEN "run 'just thyra init'"
    tls=()
    if [ "$THYRA_TLS" = files ]; then
      require_file "$THYRA_TLS_CERT" "run 'just thyra ca'"
      tls=(-e THYRA_TLS=files -e THYRA_TLS_CERT=/tls/server.crt -e THYRA_TLS_KEY=/tls/server.key
        -v "$(cd "$(dirname "$THYRA_TLS_CERT")" && pwd):/tls:ro")
    else
      require_var CF_DNS_API_TOKEN "set it in $SECRETS/thyra.env"
      require_var ACME_EMAIL "set it in $SECRETS/thyra.env"
      tls=(-e CF_DNS_API_TOKEN -e ACME_EMAIL)
    fi
    require_var THYRA_ADMIN_PASSWORD_HASH "set a password for the web login with 'just thyra password'"
    require_var THYRA_REPO "set it in $SECRETS/thyra.env: the repository with your cluster's talos/ folder"
    require_file "$THYRA_ALLOWED_SIGNERS" "list the SSH keys whose signed commits Thyra trusts"
    private_dir "$THYRA_STATE_DIR"
    require_container_cli
    repo_token=()
    [ -z "${THYRA_REPO_TOKEN:-}" ] || repo_token=(-e THYRA_REPO_TOKEN -e THYRA_REPO_USER="${THYRA_REPO_USER:-git}")
    # Rootless podman maps the container user to you, so it can write the state folder.
    user=(--user "$(id -u):$(id -g)")
    [ "{{container_cli}}" != podman ] || user+=(--userns keep-id)
    # On the host's network Thyra sees each machine's own address. Behind a published
    # port it often sees the container gateway's instead (rootless podman, a VM-backed
    # container runtime as on macOS), and elsewhere than Linux there is no other way.
    network=(-p 8443:8443)
    case "${THYRA_LOCAL_NETWORK:-$([ "$(uname -s)" = Linux ] && echo host || echo publish)}" in
      host) network=(--network host) ;;
      publish) echo "Thyra runs behind a published port: 'just thyra machines' may show the container gateway's address, not the machines' own." >&2 ;;
      *) die "THYRA_LOCAL_NETWORK is host or publish" ;;
    esac
    exec {{container_cli}} run --rm --name thyra "${network[@]}" "${user[@]}" \
      -v "$THYRA_STATE_DIR:/state" -v "$THYRA_ALLOWED_SIGNERS:/etc/thyra/allowed_signers:ro" \
      -e THYRA_DOMAIN="$THYRA_DOMAIN" -e THYRA_DATA=/state/acme -e THYRA_STATE_DIR=/state \
      -e THYRA_REPO="$THYRA_REPO" -e THYRA_BRANCH="${THYRA_BRANCH:-main}" -e THYRA_ALLOWED_SIGNERS=/etc/thyra/allowed_signers \
      -e THYRA_ADMIN_TOKEN_SHA256="$(sha256 "$THYRA_ADMIN_TOKEN")" -e THYRA_ADMIN_PASSWORD_HASH \
      "${repo_token[@]}" "${tls[@]}" {{thyra_image}}:{{tag}}

# For THYRA_TLS=files (in .secrets/thyra.env): local serves this certificate, the CLI
# trusts the CA, node iso adds the CA to the ISO's kernel arguments, and
# cluster-secret hands the certificate to the cluster's Thyra. The CA is made once
# and kept; each run makes a new server certificate (run it again to renew, within 397
# days). Name every address nodes and you reach Thyra at: the domain, the laptop's IP,
# the cluster LoadBalancer IP. Default: the Thyra domain, localhost and 127.0.0.1.
#
# Make Thyra's certificate from a private CA of your own, instead of Let's Encrypt
ca *names:
    #!/usr/bin/env bash
    {{lib}}
    names=({{names}})
    [ ${#names[@]} -gt 0 ] || names=("$THYRA_DOMAIN" localhost 127.0.0.1)
    private_ca "$SECRETS/thyra-ca" "${names[@]}"
    echo "$SECRETS/thyra-ca: ca.crt, server.crt for ${names[*]}"
    openssl x509 -in "$SECRETS/thyra-ca/server.crt" -noout -enddate
    echo "Back up $SECRETS/thyra-ca/ca.key with the secrets bundle: nodes trust what it signs."
    [ "$THYRA_TLS" = files ] || echo "Set THYRA_TLS=files in $SECRETS/thyra.env to use it."

# Set the password for Thyra's web login (user "admin"); only its bcrypt hash is kept
password:
    #!/usr/bin/env bash
    {{lib}}
    env="$SECRETS/thyra.env"
    require_file "$env" "run 'just thyra init'"
    read -rsp "New password for Thyra's web login (12 to 72 characters): " pw; echo
    read -rsp "Again: " again; echo
    [ "$pw" = "$again" ] || die "the passwords differ"
    hash=$(printf '%s' "$pw" | thyra_cli hash-password)
    # Single quotes: the hash is full of $ and the file is sourced by bash.
    { grep -v '^THYRA_ADMIN_PASSWORD_HASH=' "$env" || true
      printf "THYRA_ADMIN_PASSWORD_HASH='%s'\n" "$hash"; } > "$env.new"
    mv "$env.new" "$env" && chmod 600 "$env"
    echo "Saved in $env. Restart Thyra ('just thyra local') to use it."

# What the signed head of the repo would change (only reads; extra args go to thyra plan)
plan *args:
    #!/usr/bin/env bash
    {{lib}}
    # The gates are checked with your own access, once 'just cluster talosconfig' and
    # 'just cluster kubeconfig' have written it. Without it they show as not passing.
    [ -n "${THYRA_TALOSCONFIG:-}" ] || [ ! -f "$SECRETS/talosconfig" ] || export THYRA_TALOSCONFIG="$SECRETS/talosconfig"
    [ -n "${THYRA_KUBECONFIG:-}${KUBECONFIG:-}" ] || [ ! -f "$SECRETS/kubeconfig" ] || export THYRA_KUBECONFIG="$SECRETS/kubeconfig"
    thyra_repo_cli plan {{args}}

# Apply the signed head of the repo, one machine at a time behind the gates (extra args go to thyra sync)
sync *args:
    @{{lib}}; require_file "$SECRETS/cluster-secrets.yaml" "run 'just cluster init'"; thyra_repo_cli sync --secrets "$SECRETS/cluster-secrets.yaml" {{args}}

# Run Thyra's tests
test:
    go -C thyra vet ./...
    go -C thyra test ./...

# Build the Thyra container image locally (CI publishes tagged releases to ghcr.io)
image tag="dev":
    @{{lib}}; require_container_cli; {{container_cli}} build -f thyra/Containerfile -t {{thyra_image}}:{{tag}} thyra

# Run the Thyra CLI against the running Thyra, e.g. `just thyra cli machines --output json`
cli *args:
    @{{lib}}; require_var THYRA_ADMIN_TOKEN "run 'just thyra init' (step 3 in 'just help')"; thyra_cli {{args}}

# List machines Thyra has seen (pending, approved, enrolled)
machines: (cli "machines")

# Hand a rendered config to one machine; it waits up to ttl for the machine to fetch it
approve uuid config token_sha256 ttl="2h": (cli "approve" uuid "--config" config "--token-sha256" token_sha256 "--ttl" ttl)

# Drop a config that is still waiting for a machine
revoke uuid: (cli "revoke" uuid)

# Remove a machine from Thyra's list
forget uuid: (cli "forget" uuid)

# Lend the cluster's secrets bundle to the running Thyra: it syncs and enrols from git until ttl
unlock ttl="2h":
    @{{lib}}; require_file "$SECRETS/cluster-secrets.yaml" "run 'just cluster init'"; thyra_cli unlock --secrets "$SECRETS/cluster-secrets.yaml" --ttl {{ttl}}

# Take the secrets bundle back from the running Thyra
lock: (cli "lock")

# Create the in-cluster Thyra's Secret from .secrets/thyra.env and your allowed_signers (kubectl)
cluster-secret:
    #!/usr/bin/env bash
    {{lib}}
    require_var THYRA_ADMIN_TOKEN "run 'just thyra init'"
    require_var THYRA_ADMIN_PASSWORD_HASH "run 'just thyra password'"
    require_file "$THYRA_ALLOWED_SIGNERS" "list the SSH keys whose signed commits Thyra trusts"
    # The namespace the chart installs into, at the restricted Pod Security level.
    kubectl create namespace thyra --dry-run=client -o yaml |
      kubectl label --local -f - pod-security.kubernetes.io/enforce=restricted -o yaml | kubectl apply -f -
    # The Secret's keys are both env (THYRA_*) and files under /etc/thyra.
    repo_token=()
    [ -z "${THYRA_REPO_TOKEN:-}" ] || repo_token=(--from-literal=THYRA_REPO_TOKEN="$THYRA_REPO_TOKEN" --from-literal=THYRA_REPO_USER="${THYRA_REPO_USER:-git}")
    if [ "$THYRA_TLS" = files ]; then
      require_file "$THYRA_TLS_CERT" "run 'just thyra ca'"
      tls=(--from-literal=THYRA_TLS=files --from-literal=THYRA_TLS_CERT=/etc/thyra/tls.crt
        --from-literal=THYRA_TLS_KEY=/etc/thyra/tls.key
        --from-file=tls.crt="$THYRA_TLS_CERT" --from-file=tls.key="$THYRA_TLS_KEY")
    else
      tls=(--from-literal=CF_DNS_API_TOKEN="$CF_DNS_API_TOKEN" --from-literal=ACME_EMAIL="$ACME_EMAIL")
    fi
    kubectl -n thyra create secret generic thyra --dry-run=client -o yaml \
      --from-literal=THYRA_ADMIN_TOKEN_SHA256="$(sha256 "$THYRA_ADMIN_TOKEN")" \
      --from-literal=THYRA_ADMIN_PASSWORD_HASH="$THYRA_ADMIN_PASSWORD_HASH" \
      "${repo_token[@]}" "${tls[@]}" --from-file=allowed_signers="$THYRA_ALLOWED_SIGNERS" | kubectl apply -f -

# Move the laptop's Thyra state to the Thyra in the cluster; connect = its LB address:8443
handover connect:
    @{{lib}}; thyra_cli handover --state-dir "$THYRA_STATE_DIR" --connect {{connect}}

# Open the Thyra web page
ui:
    @{{lib}}; open "$THYRA_URL" 2>/dev/null || xdg-open "$THYRA_URL"


# Lint and render the Helm chart (charts/thyra) as CI does before it publishes it
chart:
    helm lint charts/thyra --set {{chart_check_values}}
    helm template thyra charts/thyra --namespace thyra --set {{chart_check_values}} > /dev/null
