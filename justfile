# https://just.systems — `just` lists the groups, `just <group>` lists a group's recipes.
# Recipes with more than one line source hack/lib.sh for versions, secrets and helpers.

import "just/common.just"

# Talos: schematic, rendering configs, installer images
mod talos "just/talos.just"

# The cluster: secrets bundle, etcd bootstrap and snapshots
mod cluster "just/cluster.just"

# Thyra: run it, follow the repo, sync, lend the secrets, hand over
mod thyra "just/thyra.just"

# Nodes: enrolment tokens, boot ISOs, flashing boot media (Talos or any other OS image)
mod node "just/node.just"

# Test lab: Talos VMs that boot like bare-metal nodes, and the end-to-end scenarios
mod lab "just/lab.just"

[private]
default:
    @just --list --unsorted

# Every recipe in every group, then a step-by-step guide to the first node
help:
    #!/usr/bin/env bash
    just --list --list-submodules --unsorted
    cat <<'EOF'

    Step by step, the first node (README.md: Bring-up has the details):
       1. edit talos/cluster.yaml           name, Talos version, schematic (extensions); then just talos schematic registers it
       2. just cluster init                 make the cluster's secrets bundle in .secrets/ (once)
       3. just thyra init                   make the admin token and .secrets/thyra.env (once)
       4. edit .secrets/thyra.env           THYRA_DOMAIN and THYRA_REPO; public cert: CF_DNS_API_TOKEN and ACME_EMAIL; private CA: THYRA_TLS=files
       5. just thyra ca <names or IPs>      private CA only: the CA and Thyra's certificate (THYRA_DOMAIN too if an IP)
       6. just thyra password               set the web login password
       7. ~/.config/thyra/allowed_signers   add your SSH signing key; Thyra applies only commits it signed
       8. just thyra image                  build Thyra's container image
       9. just thyra local                  run Thyra on this machine (keep it running, use another terminal)
      10. just node iso <name>              make the node's token and its boot ISO
      11. just node flash <name> <disk>     write the ISO to its boot medium (USB stick, SD card, eMMC)
      12. boot the node from it             NVMe before USB in the firmware; the blank drive falls through
      13. just thyra machines               the node shows as pending: note its uuid and where it was seen from
      14. add talos/machines/<name>.yaml    a Machine: role, uuid, address, tokenSha256 from step 10
      15. edit talos/cluster.yaml           spec.endpoint: https://<first control plane's address>:6443
      16. git commit -S && git push         Thyra follows only signed commits
      17. just thyra unlock                 lend the secrets: Thyra hands out the config, the node installs
      18. just cluster bootstrap            start etcd on the first control plane (once per cluster)
      19. just cluster talosconfig          your own talosctl access for 12 hours (just cluster kubeconfig for kubectl)
      20. just thyra sync                   later changes: commit signed, push, then sync (or unlock)

    Any other OS (Debian, a rescue system): just node flash-image <file or URL> <disk> [checksum]
    writes it with the same disk checks, e.g. a Debian netinst ISO with its SHA512SUMS URL.

    Secure Boot (optional, docs/secure-boot.md): before step 10, just talos keys, set secureBoot: true
    and installer in talos/cluster.yaml (spec.talos), then just talos installer.
    Any recipe runs in the devcontainer with just in, e.g. just in node iso node-1.
    EOF

# Run a command or recipe inside the development container, e.g. `just in node iso node-1`
[positional-arguments]
in +cmd:
    #!/usr/bin/env bash
    source hack/lib.sh
    require_container_cli
    # `just in node iso x` means `just node iso x` when node is one of our recipes or groups.
    if just --summary | tr ' ' '\n' | sed 's/::.*//' | grep -qxF -- "$1"; then set -- just "$@"; fi
    # The image from .devcontainer/, built once and cached by the container engine.
    image=localhost/thyra-devcontainer
    {{container_cli}} build -q -t "$image" -f .devcontainer/Containerfile .devcontainer > /dev/null
    # Privileged for the Talos imager (loop devices). The repo, .secrets/ included, is
    # mounted as it is, and so are Thyra's signers and state when they exist.
    args=(--rm --privileged -v "$PWD:/workspace" -w /workspace
      -v thyra-gomod:/go/pkg/mod -v thyra-containers:/var/lib/containers)
    config=${XDG_CONFIG_HOME:-$HOME/.config}/thyra
    state=${XDG_STATE_HOME:-$HOME/.local/state}/thyra
    [ ! -d "$config" ] || args+=(-v "$config:/root/.config/thyra:ro")
    [ ! -d "$state" ] || args+=(-v "$state:/root/.local/state/thyra")
    for v in THYRA_DOMAIN THYRA_PATH THYRA_URL_SERIAL TALOS_FACTORY TALOS_REGISTRY SECUREBOOT_ENROLL_KEYS SECUREBOOT_MS_CERTS LAB_HOST; do
      [ -z "${!v:-}" ] || args+=(-e "$v")
    done
    [ ! -t 0 ] || args+=(-it)
    exec {{container_cli}} run "${args[@]}" "$image" "$@"
