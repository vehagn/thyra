# Settings and names every module shares. Each module imports this file and runs its
# recipes from the repository root (set working-directory), so paths read the same
# everywhere.

set shell := ["bash", "-euo", "pipefail", "-c"]

thyra_domain := env("THYRA_DOMAIN", "thyra.stonegarden.dev") # TODO: confirm the name
thyra_url := "https://" + thyra_domain + ":8443"
thyra_image := "ghcr.io/vehagn/thyra/thyra"
# Container engine: CONTAINER_CLI, else podman, else docker (hack/lib.sh picks the same way)
container_cli := env("CONTAINER_CLI", `command -v podman >/dev/null 2>&1 || ! command -v docker >/dev/null 2>&1 && echo podman || echo docker`)

# Where Talos images come from: "factory" (Image Factory) or "local" (built here with the imager)
image_source := env("IMAGE_SOURCE", "factory")
# Image Factory to use: the public one, or a self-hosted one (TALOS_FACTORY=host:port, plain HTTP)
factory := env("TALOS_FACTORY", "factory.talos.dev")
factory_is_public := if factory == "factory.talos.dev" { "true" } else { "false" }
factory_url := if factory_is_public == "true" { "https://" + factory } else { "http://" + factory }

# Multi-line recipes start with this: versions, secrets and shell helpers.
lib := "source hack/lib.sh"
