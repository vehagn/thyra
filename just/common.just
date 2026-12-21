# Settings and names every module shares. Each module imports this file and runs its
# recipes from the repository root (set working-directory), so paths read the same
# everywhere.

set shell := ["bash", "-euo", "pipefail", "-c"]

# Container engine: CONTAINER_CLI, else podman, else docker (hack/lib.sh picks the same way)
container_cli := env("CONTAINER_CLI", `command -v podman >/dev/null 2>&1 || ! command -v docker >/dev/null 2>&1 && echo podman || echo docker`)

# Thyra's version for a build from this checkout: the release tag (v0.1.0), or how far past
# it (v0.1.0-3-g1a2b3c4d5e6f, -dirty with changes), or dev before the first release.
thyra_version := `git describe --tags --match 'thyra/v*' --dirty 2>/dev/null | sed 's#^thyra/##' | grep . || echo dev`
