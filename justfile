# https://just.systems — `just` lists the groups, `just <group>` lists a group's recipes.
# Recipes with more than one line source hack/lib.sh for versions, secrets and helpers.

import "just/common.just"

# Talos: schematic, rendering configs, installer images
mod talos "just/talos.just"

# The cluster: secrets bundle, etcd bootstrap and snapshots
mod cluster "just/cluster.just"

# Thyra: run it, follow the repo, sync, lend the secrets, hand over
mod thyra "just/thyra.just"

# Nodes: enrolment tokens, boot ISOs, flashing boot media
mod node "just/node.just"

# Test lab: Talos VMs that boot like the H5s, and the end-to-end scenarios
mod lab "just/lab.just"

[private]
default:
    @just --list --unsorted

# Every recipe in every group, and the order to bring up a first node in
help:
    @just --list --list-submodules --unsorted
    @echo
    @echo 'First node (THYRA_TLS and THYRA_DOMAIN in .secrets/thyra.env, see README: Bring-up):'
    @echo '  just talos schematic          write the Image Factory schematic ID to talos/versions.env'
    @echo '  just cluster init             the cluster secrets bundle, once'
    @echo '  just thyra init               admin token and .secrets/thyra.env, once'
    @echo '  just thyra ca <name or IP>    with THYRA_TLS=files: a private CA and certificate'
    @echo '  just thyra password           the web login'
    @echo '  allowed_signers               your SSH signing key in ~/.config/thyra/allowed_signers'
    @echo '  just thyra image              then: just thyra local (keep it running)'
    @echo '  just node iso <name>          the boot ISO with the node token'
    @echo '  just node flash <name> <disk> write it to a USB stick, SD card or eMMC'
    @echo '  boot the node                 just thyra machines shows it as pending'
    @echo '  edit talos/machines.yaml      add it (tokenSha256, uuid, address), and the endpoint in'
    @echo '                                talos/cluster.yaml; commit signed, push'
    @echo '  just thyra unlock             Thyra hands it its config; it installs and reboots'
    @echo '  just cluster bootstrap        start etcd, once per cluster'
    @echo '  just thyra sync               from now on: commit signed, then sync (or unlock)'
    @echo
    @echo 'Any recipe runs in the devcontainer with just in, e.g. just in node iso node-1.'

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
      -v homelab-mk3-gomod:/go/pkg/mod -v homelab-mk3-containers:/var/lib/containers)
    config=${XDG_CONFIG_HOME:-$HOME/.config}/thyra
    state=${XDG_STATE_HOME:-$HOME/.local/state}/thyra
    [ ! -d "$config" ] || args+=(-v "$config:/root/.config/thyra:ro")
    [ ! -d "$state" ] || args+=(-v "$state:/root/.local/state/thyra")
    for v in THYRA_DOMAIN IMAGE_SOURCE TALOS_FACTORY TALOS_REGISTRY LAB_HOST; do
      [ -z "${!v:-}" ] || args+=(-e "$v")
    done
    [ ! -t 0 ] || args+=(-it)
    exec {{container_cli}} run "${args[@]}" "$image" "$@"
