# Shared helpers for justfile recipes: `source hack/lib.sh` at the top of a recipe.
# Loads the Cluster in talos/cluster.yaml (its Talos version, schematic ID, installer and
# so on, through `thyra cluster env`) and .secrets/thyra.env (if present) into the
# environment.
# shellcheck shell=bash

set -euo pipefail
shopt -s inherit_errexit # so a failure inside $(...) stops the recipe too

# thyra_cli <args...>: build Thyra from thyra/ and run it here, so relative paths work.
# It only builds when something in thyra/ is newer than the binary, and says so, since
# the first build downloads and compiles every dependency (a minute or two).
thyra_cli() {
  local bin=build/bin/thyra
  if [ ! -x "$bin" ] || [ -n "$(find thyra -newer "$bin" -print -quit)" ]; then
    echo "Building the Thyra CLI from thyra/ (the first build takes a minute or two)..." >&2
    go build -C thyra -o "$PWD/$bin" .
  fi
  "$bin" "$@"
}

# The folder with cluster.yaml.
THYRA_PATH=${THYRA_PATH:-talos}
export THYRA_PATH

set -a
cluster_env=$(thyra_cli cluster env --dir "$THYRA_PATH")
eval "$cluster_env"
unset cluster_env
# shellcheck source=/dev/null
[ -f .secrets/thyra.env ] && source .secrets/thyra.env
# Where Thyra follows the repo from (set THYRA_REPO in .secrets/thyra.env: the repository
# with your cluster's talos/ folder), keeps its state, and finds the keys it trusts.
THYRA_REPO=${THYRA_REPO:-}
THYRA_STATE_DIR=${THYRA_STATE_DIR:-${XDG_STATE_HOME:-$HOME/.local/state}/thyra}
THYRA_ALLOWED_SIGNERS=${THYRA_ALLOWED_SIGNERS:-${XDG_CONFIG_HOME:-$HOME/.config}/thyra/allowed_signers}
# Where nodes and the CLI reach Thyra. Set THYRA_DOMAIN in .secrets/thyra.env: a name
# your nodes resolve to Thyra (with acme), or the laptop's IP (with a private CA).
THYRA_DOMAIN=${THYRA_DOMAIN:-thyra.example.com}
THYRA_URL=${THYRA_URL:-https://$THYRA_DOMAIN:8443}
# THYRA_TLS: acme (the default, and preferred) gets a public certificate from Let's Encrypt.
# files serves a certificate from your own CA (`just thyra ca`): the CLI trusts that CA,
# node ISOs carry it, and the cluster's Thyra gets it in its Secret.
THYRA_TLS=${THYRA_TLS:-acme}
if [ "$THYRA_TLS" = files ]; then
  THYRA_TLS_CERT=${THYRA_TLS_CERT:-.secrets/thyra-ca/server.crt}
  THYRA_TLS_KEY=${THYRA_TLS_KEY:-.secrets/thyra-ca/server.key}
  THYRA_CA_CERT=${THYRA_CA_CERT:-.secrets/thyra-ca/ca.crt}
fi
# The container engine for the imager and Thyra's image: podman, else docker.
if [ -z "${CONTAINER_CLI:-}" ]; then
  CONTAINER_CLI=podman
  command -v podman > /dev/null 2>&1 || ! command -v docker > /dev/null 2>&1 || CONTAINER_CLI=docker
fi
set +a

# shellcheck disable=SC2034 # used by the recipes that source this file
SECRETS=.secrets
IMAGER="ghcr.io/siderolabs/imager:$TALOS_VERSION"
# shellcheck disable=SC2034 # used by 'just talos installer'
INSTALLER_BASE="ghcr.io/siderolabs/installer-base:$TALOS_VERSION"

die() { echo "$*" >&2; exit 1; }

# sha256 of a string, as lowercase hex
sha256() { printf '%s' "$1" | shasum -a 256 | cut -d' ' -f1; }

require_file() { [ -f "$1" ] || die "$1 is missing: $2"; }

# require_var <name> <hint>: stop unless the variable is set and not empty.
require_var() { [ -n "${!1:-}" ] || die "$1 is not set: $2"; }

# private_dir <dir>...: create folders only this user can read (secrets, rendered configs).
private_dir() { mkdir -p "$@" && chmod 700 "$@"; }

# schematic_args: set the array args to the imager arguments that stand for the Cluster's
# schematic: every official extension, pinned, and its extra kernel arguments.
# The imager builds boot media from its own kernel and initramfs and takes nothing from an
# installer image, so whatever the schematic adds has to be named here.
schematic_args() {
  local refs ref karg schematic=build/schematic.yaml
  args=()
  mkdir -p build
  thyra_cli cluster schematic --dir "$THYRA_PATH" > "$schematic"
  refs=$(hack/extension-images.sh "$TALOS_VERSION" "$schematic")
  for ref in $refs; do args+=(--system-extension-image "$ref"); done
  grep -Eq '^[^#]*extraKernelArgs' "$schematic" || return 0
  command -v yq > /dev/null || die "yq is missing: the schematic has extraKernelArgs ('just in <recipe>' has yq)"
  while read -r karg; do
    [ -z "$karg" ] || args+=(--extra-kernel-arg "$karg")
  done < <(yq -r '.customization.extraKernelArgs // [] | .[]' "$schematic")
}

# require_thyra_setup: stop unless .secrets/thyra.env holds what Thyra needs to serve, and
# its certificate fits THYRA_DOMAIN, so a boot ISO never points at a Thyra that can't answer.
require_thyra_setup() {
  require_file "$SECRETS/thyra.env" "run 'just thyra init' first (step 3 in 'just help')"
  require_var THYRA_ADMIN_TOKEN "run 'just thyra init' (step 3 in 'just help')"
  [[ "$THYRA_DOMAIN" != *example.com ]] || die "THYRA_DOMAIN is still $THYRA_DOMAIN: set it in $SECRETS/thyra.env (step 4 in 'just help')"
  if [ "$THYRA_TLS" = files ]; then
    require_file "$THYRA_TLS_CERT" "run 'just thyra ca $THYRA_DOMAIN' (step 5 in 'just help')"
    local check=(-checkhost "$THYRA_DOMAIN")
    [[ ! "$THYRA_DOMAIN" =~ ^[0-9.]+$ ]] || check=(-checkip "$THYRA_DOMAIN")
    openssl x509 -in "$THYRA_TLS_CERT" -noout "${check[@]}" | grep -q 'does match' ||
      die "$THYRA_TLS_CERT is not for $THYRA_DOMAIN: run 'just thyra ca $THYRA_DOMAIN'"
  else
    require_var CF_DNS_API_TOKEN "set it in $SECRETS/thyra.env for a Let's Encrypt certificate, or use a private CA (THYRA_TLS=files, see 'just help')"
    require_var ACME_EMAIL "set it in $SECRETS/thyra.env"
  fi
}

# require_container_cli: stop with a hint when there is no container engine to run.
require_container_cli() {
  command -v "$CONTAINER_CLI" > /dev/null 2>&1 && return
  die "No container engine: $CONTAINER_CLI is not installed (looked for podman, then docker).
Install one, e.g. on macOS: brew install podman && podman machine init --rootful &&
podman machine start. Or set CONTAINER_CLI to the one you have."
}

# secureboot: whether the Cluster has spec.talos.secureBoot: true.
secureboot() { [ "${SECUREBOOT:-false}" = true ]; }

# require_secureboot_keys: stop unless the Secure Boot keys exist ('just talos keys').
require_secureboot_keys() {
  require_file "$SECRETS/secureboot/uki-signing-key.pem" "run 'just talos keys' (docs/secure-boot.md)"
  require_file "$SECRETS/secureboot/pcr-signing-key.pem" "run 'just talos keys' (docs/secure-boot.md)"
}

# require_secureboot_installer: with Secure Boot, machines must install an installer
# signed with our keys, since the firmware trusts nothing else.
require_secureboot_installer() {
  require_var TALOS_INSTALLER "with secureBoot: true, set spec.talos.installer in $THYRA_PATH/cluster.yaml to the installer 'just talos installer' pushes"
  [[ "$TALOS_INSTALLER" != factory.talos.dev/* ]] ||
    die "TALOS_INSTALLER is the Image Factory's, but Secure Boot needs one signed with our keys ('just talos installer')"
}

# imager <output dir> <imager args...>: run the Talos imager with its output in <dir>.
imager() {
  local out=$1
  shift
  require_container_cli
  rm -rf "$out" && mkdir -p "$out"
  local keys=()
  if secureboot; then
    require_secureboot_keys
    keys=(-v "$PWD/$SECRETS/secureboot:/secureboot:ro")
  fi
  "$CONTAINER_CLI" run --rm --privileged -v "$PWD/$out:/out" "${keys[@]}" "$IMAGER" "$@"
}

# private_ca <dir> <name or IP>...: a private CA (made once, kept while <dir>/ca.crt exists)
# and a fresh server certificate it signs for the given names, valid 397 days, as
# ca.{crt,key} and server.{crt,key}.
# ECDSA P-256, so the CA stays small enough for a kernel argument (talos_trust_early).
private_ca() {
  local dir=$1 san="" i=0 d=0 name
  shift
  [ $# -gt 0 ] || die "private_ca: name the server (a DNS name or IP address)"
  private_dir "$dir"
  for name in "$@"; do
    if [[ $name =~ ^[0-9.]+$ || $name == *:* ]]; then i=$((i + 1)); san+="IP.$i = $name"$'\n'
    else d=$((d + 1)); san+="DNS.$d = $name"$'\n'; fi
  done
  cat > "$dir/openssl.cnf" <<CNF
[req]
distinguished_name = dn
[dn]
[ca]
basicConstraints = critical, CA:TRUE, pathlen:0
keyUsage = critical, keyCertSign, cRLSign
subjectKeyIdentifier = hash
[server]
basicConstraints = critical, CA:FALSE
keyUsage = critical, digitalSignature
extendedKeyUsage = serverAuth
subjectAltName = @alt
[alt]
$san
CNF
  if [ ! -f "$dir/ca.crt" ]; then
    openssl ecparam -name prime256v1 -genkey -noout -out "$dir/ca.key"
    openssl req -x509 -new -key "$dir/ca.key" -sha256 -days 3650 -subj "/CN=Thyra private CA" \
      -config "$dir/openssl.cnf" -extensions ca -out "$dir/ca.crt"
  fi
  openssl ecparam -name prime256v1 -genkey -noout -out "$dir/server.key"
  openssl req -new -key "$dir/server.key" -subj "/CN=$1" -config "$dir/openssl.cnf" -out "$dir/server.csr"
  openssl x509 -req -in "$dir/server.csr" -CA "$dir/ca.crt" -CAkey "$dir/ca.key" -CAcreateserial \
    -days 397 -sha256 -extfile "$dir/openssl.cnf" -extensions server -out "$dir/server.crt" 2> /dev/null
  rm -f "$dir/server.csr"
  chmod 600 "$dir"/*.key
}

# talos_trust_early <ca.crt>: the value of a talos.config.early kernel argument that makes
# Talos trust the CA before it fetches talos.config (a TrustedRootsConfig, zstd and base64).
talos_trust_early() {
  command -v zstd > /dev/null || die "zstd is missing (brew install zstd, or your package manager)"
  { printf 'apiVersion: v1alpha1\nkind: TrustedRootsConfig\nname: thyra-ca\ncertificates: |\n'
    sed 's/^/  /' "$1"; } | zstd -q -19 -c | base64 | tr -d '\n'
}

# thyra_repo_cli <command> <args...>: thyra_cli with the repo, path, state and trusted
# signers that the plan, sync and etcd commands follow.
thyra_repo_cli() {
  require_var THYRA_REPO "set it in $SECRETS/thyra.env: the repository with your cluster's talos/ folder"
  thyra_cli "$@" --repo "$THYRA_REPO" --path "$THYRA_PATH" --state-dir "$THYRA_STATE_DIR" \
    --allowed-signers "$THYRA_ALLOWED_SIGNERS"
}
