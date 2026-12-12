#!/usr/bin/env bash
# Print the pinned image reference of every official extension in an Image Factory
# schematic (`thyra cluster schematic` writes the Cluster's), looked up in the extensions
# catalog for a Talos version. One reference per line, and nothing for a schematic without
# extensions.
#   hack/extension-images.sh v1.14.7 build/schematic.yaml
# Needs yq and crane when there are extensions.
set -euo pipefail
version=$1 schematic=$2
# No extensions, no tools needed: the usual case for a first try.
grep -Eq '^[^#]*officialExtensions' "$schematic" || exit 0
for t in yq crane; do
  command -v "$t" > /dev/null || { echo "extension-images: $t is missing: the schematic has extensions, and their images are looked up with yq and crane ('just in <recipe>' has both)" >&2; exit 1; }
done
exts=$(yq -r '.customization.systemExtensions.officialExtensions // [] | .[]' "$schematic")
[ -n "$exts" ] || exit 0
catalog=$(crane export "ghcr.io/siderolabs/extensions:$version" - | tar -xO image-digests)
while read -r ext; do
  ref=$(grep -m1 "^ghcr.io/$ext:" <<< "$catalog" || true)
  [ -n "$ref" ] || { echo "extension-images: $ext is not in the $version catalog" >&2; exit 1; }
  echo "$ref"
done <<< "$exts"
