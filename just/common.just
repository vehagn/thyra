# Settings and names every module shares. Each module imports this file and runs its
# recipes from the repository root (set working-directory), so paths read the same
# everywhere.

set shell := ["bash", "-euo", "pipefail", "-c"]

thyra_image := "ghcr.io/vehagn/thyra/thyra"
# Container engine: CONTAINER_CLI, else podman, else docker (hack/lib.sh picks the same way)
container_cli := env("CONTAINER_CLI", `command -v podman >/dev/null 2>&1 || ! command -v docker >/dev/null 2>&1 && echo podman || echo docker`)
