# Shared helpers for justfile recipes: `source hack/lib.sh` at the top of a recipe.
# Loads talos/versions.env and .secrets/coordinator.env (if present) into the environment.
# shellcheck shell=bash

set -euo pipefail
shopt -s inherit_errexit # so a failure inside $(...) stops the recipe too

set -a
source talos/versions.env
# shellcheck source=/dev/null
[ -f .secrets/coordinator.env ] && source .secrets/coordinator.env
set +a

SECRETS=.secrets
IMAGER="ghcr.io/siderolabs/imager:$TALOS_VERSION"
INSTALLER_BASE="ghcr.io/siderolabs/installer-base:$TALOS_VERSION"

die() { echo "$*" >&2; exit 1; }

# sha256 of a string, as lowercase hex
sha256() { printf '%s' "$1" | shasum -a 256 | cut -d' ' -f1; }

require_file() { [ -f "$1" ] || die "$1 is missing: $2"; }

require_schematic() {
  [[ "$SCHEMATIC_ID" != *TODO* ]] || die "set SCHEMATIC_ID in talos/versions.env ('just talos-schematic')"
}

# Imager arguments, one per line, to start from installer-base and add our extensions
# itself instead of using Image Factory. Call it on its own line, not in an && list, or
# a failure goes unnoticed:  lines=$(local_base_args); mapfile -t args <<<"$lines"
local_base_args() {
  local refs ref
  refs=$(hack/extension-images.sh "$TALOS_VERSION")
  printf '%s\n' --base-installer-image "$INSTALLER_BASE"
  for ref in $refs; do printf '%s\n' --system-extension-image "$ref"; done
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
