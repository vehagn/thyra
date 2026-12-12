# Shared helpers for this repository's recipes and test scripts (hack/lab/*.sh):
# `source hack/lib.sh`. Clusters themselves are set up with the thyra CLI (thyra init,
# thyra bootstrap) in a repository of their own; nothing here is needed for that.
# shellcheck shell=bash

set -euo pipefail
shopt -s inherit_errexit # so a failure inside $(...) stops the script too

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

# The Talos version the tests run: the one Thyra is built against, unless set.
TALOS_VERSION=${TALOS_VERSION:-$(thyra_cli version --talos)}
export TALOS_VERSION

# The container engine for the imager and Thyra's image: podman, else docker.
if [ -z "${CONTAINER_CLI:-}" ]; then
  CONTAINER_CLI=podman
  command -v podman > /dev/null 2>&1 || ! command -v docker > /dev/null 2>&1 || CONTAINER_CLI=docker
fi
export CONTAINER_CLI

die() { echo "$*" >&2; exit 1; }

# sha256 of a string, as lowercase hex
sha256() { printf '%s' "$1" | shasum -a 256 | cut -d' ' -f1; }

require_file() { [ -f "$1" ] || die "$1 is missing: $2"; }

require_tool() { command -v "$1" > /dev/null || die "$1 is missing: $2"; }

# private_dir <dir>...: create folders only this user can read (secrets, rendered configs).
private_dir() { mkdir -p "$@" && chmod 700 "$@"; }

# require_container_cli: stop with a hint when there is no container engine to run.
require_container_cli() {
  command -v "$CONTAINER_CLI" > /dev/null 2>&1 && return
  die "No container engine: $CONTAINER_CLI is not installed (looked for podman, then docker).
Install one, e.g. on macOS: brew install podman && podman machine init --rootful &&
podman machine start. Or set CONTAINER_CLI to the one you have."
}

# private_ca <dir> <name or IP>...: a private CA (made once, kept while <dir>/ca.crt exists)
# and a fresh server certificate it signs for the given names, valid 397 days, as
# ca.{crt,key} and server.{crt,key}. The lab's; a cluster's comes from thyra ca.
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
