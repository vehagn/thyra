# Shared helpers for justfile recipes: `source hack/lib.sh` at the top of a recipe.
# Loads talos/versions.env and .secrets/thyra.env (if present) into the environment.
# shellcheck shell=bash

set -euo pipefail
shopt -s inherit_errexit # so a failure inside $(...) stops the recipe too

set -a
source talos/versions.env
# shellcheck source=/dev/null
[ -f .secrets/thyra.env ] && source .secrets/thyra.env
# Where Thyra follows the repo from, keeps its state, and finds the keys it trusts.
THYRA_REPO=${THYRA_REPO:-https://github.com/vehagn/thyra}
THYRA_STATE_DIR=${THYRA_STATE_DIR:-${XDG_STATE_HOME:-$HOME/.local/state}/thyra}
THYRA_ALLOWED_SIGNERS=${THYRA_ALLOWED_SIGNERS:-${XDG_CONFIG_HOME:-$HOME/.config}/thyra/allowed_signers}
set +a

# shellcheck disable=SC2034 # used by the recipes that source this file
SECRETS=.secrets
IMAGER="ghcr.io/siderolabs/imager:$TALOS_VERSION"
INSTALLER_BASE="ghcr.io/siderolabs/installer-base:$TALOS_VERSION"

die() { echo "$*" >&2; exit 1; }

# sha256 of a string, as lowercase hex
sha256() { printf '%s' "$1" | shasum -a 256 | cut -d' ' -f1; }

require_file() { [ -f "$1" ] || die "$1 is missing: $2"; }

# require_var <name> <hint>: stop unless the variable is set and not empty.
require_var() { [ -n "${!1:-}" ] || die "$1 is not set: $2"; }

# private_dir <dir>...: create folders only this user can read (secrets, rendered configs).
private_dir() { mkdir -p "$@" && chmod 700 "$@"; }

require_schematic() {
  [[ "$SCHEMATIC_ID" != *TODO* ]] || die "set SCHEMATIC_ID in talos/versions.env ('just talos-schematic')"
}

# local_base_args: set the array args to the imager arguments that start from
# installer-base and add our extensions here, instead of using Image Factory.
local_base_args() {
  local refs ref
  refs=$(hack/extension-images.sh "$TALOS_VERSION")
  args=(--base-installer-image "$INSTALLER_BASE")
  for ref in $refs; do args+=(--system-extension-image "$ref"); done
}

# imager <output dir> <imager args...>: run the Talos imager with its output in <dir>.
imager() {
  local out=$1
  shift
  rm -rf "$out" && mkdir -p "$out"
  "${CONTAINER_CLI:-podman}" run --rm --privileged -v "$PWD/$out:/out" "$IMAGER" "$@"
}

# thyra_cli <args...>: build Thyra from thyra/ and run it here, so relative paths work.
thyra_cli() {
  go build -C thyra -o "$PWD/build/bin/thyra" .
  build/bin/thyra "$@"
}
