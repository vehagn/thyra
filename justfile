# https://just.systems — recipes for working on Thyra itself. A cluster needs none of
# them: install the thyra CLI (just thyra install, or a release binary), then thyra init
# and thyra bootstrap in your cluster's own repository (README.md).

import "just/common.just"

# Thyra: install the CLI, test, check what thyra init writes
mod thyra "just/thyra.just"

# Test lab: Talos VMs that boot like bare-metal nodes, the end-to-end scenarios, the walkthrough
mod lab "just/lab.just"

[private]
default:
    @just --list --unsorted

# Tags main's head thyra/v<version>, signed, with the release notes in the tag's message
# (the commits since the last release, opened in your editor to tidy), and pushes main and
# the tag. CI then tests, builds the binaries for Linux and macOS and makes the GitHub
# release from the notes, with the binaries and SHA256SUMS. hack/release.sh says more.
#
# Release a version of the thyra CLI, e.g. `just release 0.1.0` (or 0.2.0-rc.1, a pre-release)
release version:
    bash hack/release.sh "{{version}}"

# image is a local file or an http(s) URL: a hybrid ISO or a raw disk image, optionally
# .xz, .gz, .zst or .bz2 (decompressed into build/images/ first). checksum checks the file
# as published: a sha256 or sha512 hash, or the path or URL of a SHA256SUMS/SHA512SUMS list.
# The disk checks are thyra node flash's, e.g.
#   just flash-image https://cdimage.debian.org/debian-cd/current/amd64/iso-cd/debian-<version>-amd64-netinst.iso disk4 \
#     https://cdimage.debian.org/debian-cd/current/amd64/iso-cd/SHA512SUMS
#
# Write any OS image (Debian, a rescue system, ...) from a file or URL to a boot medium and verify it
flash-image image disk checksum="":
    #!/usr/bin/env bash
    source hack/lib.sh
    raw=$(hack/fetch-image.sh "{{image}}" "{{checksum}}")
    thyra_cli node flash "$raw" "{{disk}}"

# Run a command or recipe inside the development container, e.g. `just in thyra test`
[positional-arguments]
in +cmd:
    #!/usr/bin/env bash
    source hack/lib.sh
    require_container_cli
    # `just in thyra test` means `just thyra test` when thyra is one of our recipes or groups.
    if just --summary | tr ' ' '\n' | sed 's/::.*//' | grep -qxF -- "$1"; then set -- just "$@"; fi
    # The image from .devcontainer/, built once and cached by the container engine.
    image=localhost/thyra-devcontainer
    {{container_cli}} build -q -t "$image" -f .devcontainer/Containerfile .devcontainer > /dev/null
    # Privileged for the Talos imager (loop devices).
    args=(--rm --privileged -v "$PWD:/workspace" -w /workspace
      -v thyra-gomod:/go/pkg/mod -v thyra-containers:/var/lib/containers)
    [ ! -t 0 ] || args+=(-it)
    exec {{container_cli}} run "${args[@]}" "$image" "$@"
