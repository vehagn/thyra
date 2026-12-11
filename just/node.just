import "common.just"

set working-directory := ".."

[private]
default:
    @just --list node --unsorted

# Create a node's enrolment token (once) and print its sha256 for talos/machines.yaml
token name:
    #!/usr/bin/env bash
    {{lib}}
    private_dir "$SECRETS" "$SECRETS/nodes"
    t="$SECRETS/nodes/{{name}}.token"
    [ -f "$t" ] || { openssl rand -hex 32 > "$t"; chmod 600 "$t"; }
    echo "tokenSha256 for {{name}}: $(sha256 "$(tr -d '\n' < "$t")")"

# source=factory starts from the Image Factory installer for our schematic; source=local
# starts from installer-base and adds the extensions here (needs crane and yq). Either way
# the token is added on this machine and never sent anywhere.
#
# Build a node's bootstrap ISO: our extensions plus a talos.config pointing at Thyra with its token
iso name source=image_source: (token name)
    #!/usr/bin/env bash
    {{lib}}
    require_thyra_setup
    token=$(tr -d '\n' < "$SECRETS/nodes/{{name}}.token")
    case "{{source}}" in
      factory)
        require_schematic
        args=(--base-installer-image "{{factory}}/metal-installer/$SCHEMATIC_ID:$TALOS_VERSION")
        # A self-hosted factory speaks plain HTTP.
        [ "{{factory_is_public}}" = true ] || args+=(--insecure) ;;
      local)
        local_base_args ;;
      *) die "source must be factory or local" ;;
    esac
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
    kind=iso file=metal-amd64.iso
    if secureboot; then
      require_secureboot_installer
      kind=secureboot-iso file=metal-amd64-secureboot.iso
      args+=(--secureboot-enroll-keys "${SECUREBOOT_ENROLL_KEYS:-force}")
      [ "${SECUREBOOT_MS_CERTS:-false}" != true ] || args+=(--secureboot-include-well-known-certs)
    fi
    imager "$out" "$kind" --arch amd64 "${args[@]}" \
      --extra-kernel-arg "talos.config=$THYRA_URL/v1/config?uuid=\${uuid}&serial=\${serial}&mac=\${mac}&token=$token"
    mv "$out/$file" "$iso" && rm -rf "$out"
    echo "$iso (contains the node's token: don't share it)"
    echo "Nodes booting it fetch their config from $THYRA_URL ($THYRA_TLS certificate)."
    ! secureboot || echo "Secure Boot: it enrols our keys if the firmware is in setup mode (see docs/secure-boot.md)."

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
