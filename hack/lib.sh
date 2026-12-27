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
    go generate -C thyra ./bootmedium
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
