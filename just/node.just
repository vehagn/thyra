import "common.just"

set working-directory := ".."

[private]
default:
    @just --list node --unsorted

# Create a node's enrolment token (once) and print its sha256 for its Machine (spec.tokenSha256)
token name:
    #!/usr/bin/env bash
    {{lib}}
    private_dir "$SECRETS" "$SECRETS/nodes"
    t="$SECRETS/nodes/{{name}}.token"
    [ -f "$t" ] || { openssl rand -hex 32 > "$t"; chmod 600 "$t"; }
    echo "tokenSha256 for {{name}}: $(sha256 "$(tr -d '\n' < "$t")")"

# The Talos imager builds it on this machine, so the token is never sent anywhere. The
# extensions and extra kernel arguments of the Cluster's schematic go in (extensions need
# crane and yq, which `just in node iso <name>` has).
#
# Build a node's bootstrap ISO: our extensions plus a talos.config pointing at Thyra with its token
iso name: (token name)
    #!/usr/bin/env bash
    {{lib}}
    require_thyra_setup
    token=$(tr -d '\n' < "$SECRETS/nodes/{{name}}.token")
    schematic_args
    echo "The ISO will fetch its config from $THYRA_URL (THYRA_DOMAIN in $SECRETS/thyra.env)."
    out=build/iso/{{name}}
    iso="build/iso/{{name}}-$TALOS_VERSION.iso"
    private_dir build/iso
    # A Thyra with a private CA: Talos trusts its CA before it fetches talos.config.
    if [ "$THYRA_TLS" = files ]; then
      require_file "$THYRA_CA_CERT" "run 'just thyra ca'"
      args+=(--extra-kernel-arg "talos.config.early=$(talos_trust_early "$THYRA_CA_CERT")")
    fi
    # Secure Boot: a UKI signed with our keys. Its kernel command line, token included, is
    # part of what is signed, and the ISO enrols our keys while the firmware is in setup mode.
    kind=iso file=metal-$TALOS_ARCH.iso
    if secureboot; then
      require_secureboot_installer
      kind=secureboot-iso file=metal-$TALOS_ARCH-secureboot.iso
      args+=(--secureboot-enroll-keys "${SECUREBOOT_ENROLL_KEYS:-force}")
      [ "${SECUREBOOT_MS_CERTS:-false}" != true ] || args+=(--secureboot-include-well-known-certs)
    fi
    # A machine without a serial number (most VMs) waits 90 seconds for one before each
    # ask, so the serial can be left out. It is only shown, for a human to compare.
    serial='&serial=${serial}'
    [ "${THYRA_URL_SERIAL:-true}" = true ] || serial=
    echo "Building the ISO with the Talos imager (it pulls the imager image the first time)..."
    imager "$out" "$kind" --arch "$TALOS_ARCH" "${args[@]}" \
      --extra-kernel-arg "talos.config=$THYRA_URL/v1/config?uuid=\${uuid}$serial&mac=\${mac}&token=$token"
    mv "$out/$file" "$iso" && rm -rf "$out"
    echo "$iso (contains the node's token: don't share it)"
    echo "Nodes booting it fetch their config from $THYRA_URL ($THYRA_TLS certificate)."
    if secureboot; then
      echo "Secure Boot: it enrols our keys if the firmware is in setup mode (see docs/secure-boot.md)."
      echo "Machines install $TALOS_INSTALLER_IMAGE: push it with 'just talos installer' before they enrol."
    fi

# The medium is anything the node boots enrolment from: an eMMC module in a USB adapter, a
# USB stick, an SD card. disk is the whole disk: disk4 on macOS (`diskutil list external`),
# /dev/sdb or /dev/disk/by-id/usb-... on Linux. It refuses internal, mounted or oversized
# disks (FLASH_ALLOW_INTERNAL, FLASH_MAX_GB), asks before it erases, and reads the image back.
#
# Write a node's ISO to its boot medium (eMMC in an adapter, USB stick, SD card) and verify it
flash name disk:
    #!/usr/bin/env bash
    {{lib}}
    iso="build/iso/{{name}}-$TALOS_VERSION.iso"
    require_file "$iso" "run 'just node iso {{name}}'"
    hack/flash.sh "$iso" "{{disk}}"


# image is a local file or an http(s) URL: a hybrid ISO or a raw disk image, optionally
# .xz, .gz, .zst or .bz2 (decompressed into build/images/ first). checksum checks the file
# as published: a sha256 or sha512 hash, or the path or URL of a SHA256SUMS/SHA512SUMS list.
# Downloads are cached in build/images/. The disk checks are the same as for `flash`, e.g.
#   just node flash-image https://cdimage.debian.org/debian-cd/current/amd64/iso-cd/debian-<version>-amd64-netinst.iso disk4 \
#     https://cdimage.debian.org/debian-cd/current/amd64/iso-cd/SHA512SUMS
#
# Write any OS image (Debian, a rescue system, ...) from a file or URL to a boot medium and verify it
flash-image image disk checksum="":
    #!/usr/bin/env bash
    set -euo pipefail
    raw=$(hack/fetch-image.sh "{{image}}" "{{checksum}}")
    hack/flash.sh "$raw" "{{disk}}"
