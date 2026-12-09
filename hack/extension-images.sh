#!/usr/bin/env bash
# Print the pinned image reference of every official extension in talos/schematic.yaml,
# looked up in the extensions catalog for a Talos version. One reference per line.
#   hack/extension-images.sh v1.14.7
# Needs crane and yq.
set -euo pipefail
version=$1
catalog=$(crane export "ghcr.io/siderolabs/extensions:$version" - | tar -xO image-digests)
yq -r '.customization.systemExtensions.officialExtensions[]' talos/schematic.yaml | while read -r ext; do
  ref=$(grep -m1 "^ghcr.io/$ext:" <<<"$catalog" || true)
  [ -n "$ref" ] || { echo "extension-images: $ext not in the $version catalog" >&2; exit 1; }
  echo "$ref"
done
