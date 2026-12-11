#!/usr/bin/env bash
# Write a raw disk image or hybrid ISO (a node's Talos ISO, a Debian installer, anything
# else bootable) to a removable boot medium and read it back.
#
#   hack/flash.sh <image> <disk>
#
# <image> is an uncompressed local file: hack/fetch-image.sh downloads, checks and
# decompresses one first (`just node flash-image`).
#
# The medium can be anything the machine boots from: an eMMC module in a USB adapter, a USB
# stick, an SD card. <disk> is the whole disk:
#   macOS: disk4 or /dev/disk4 (see `diskutil list external`)
#   Linux: /dev/sdb, /dev/mmcblk0, or a stable /dev/disk/by-id/usb-... name
#
# It refuses a disk that is internal, mounted (on Linux), part of the running system,
# smaller than the image, or larger than FLASH_MAX_GB (default 256), and asks you to type
# the disk's name before it writes. FLASH_ALLOW_INTERNAL=true lifts the internal check, for
# an eMMC or SD slot built into the machine you run this on.
set -euo pipefail
shopt -s inherit_errexit

die() { echo "$*" >&2; exit 1; }

[ $# -eq 2 ] || die "usage: $0 <image> <disk>"
image=$1
disk=$2
max_gb=${FLASH_MAX_GB:-256}
allow_internal=${FLASH_ALLOW_INTERNAL:-false}

[ -f "$image" ] || die "$image not found"
image_bytes=$(wc -c < "$image" | tr -d ' ')

case "$(uname -s)" in
  Darwin)
    name=${disk#/dev/}
    [[ "$name" =~ ^disk[0-9]+$ ]] || die "$disk is not a whole disk (want diskN, not diskNsM)"
    info=$(diskutil info "$name") || die "$name not found"
    field() { awk -F': *' -v k="$1" '$1 ~ "^ *"k"$" {print $2; exit}' <<<"$info"; }
    if [ "$allow_internal" != true ]; then
      [ "$(field 'Device Location')" = External ] || die "$name is not an external disk, refusing (FLASH_ALLOW_INTERNAL=true to override)"
    fi
    # The disk the running system boots from, or one holding its APFS container.
    boot=$(diskutil info / | awk -F': *' '/Part of Whole/ {print $2; exit}')
    [ "$name" != "$boot" ] || die "$name holds the running system, refusing"
    disk_bytes=$(field 'Disk Size' | sed -E 's/.*\(([0-9]+) Bytes\).*/\1/')
    label="$(field 'Device / Media Name') ($(field 'Protocol'))"
    write_dev=/dev/r$name   # raw device: much faster to write
    read_dev=/dev/$name     # buffered device: cmp can read any length from it
    unmount() { diskutil unmountDisk "$name" >/dev/null; }
    finish() { diskutil eject "$name" >/dev/null && echo "Ejected $name."; }
    dd_flush=()             # macOS dd has no conv=fsync; the sync below flushes
    ;;
  Linux)
    dev=$(readlink -f "$disk")
    [ -b "$dev" ] || die "$disk is not a block device"
    name=$(basename "$dev")
    [ "$(lsblk -dno TYPE "$dev")" = disk ] || die "$dev is not a whole disk"
    tran=$(lsblk -dno TRAN "$dev" | tr -d ' ')
    rm=$(lsblk -dno RM "$dev" | tr -d ' ')
    if [ "$allow_internal" != true ] && [ "$tran" != usb ] && [ "$rm" != 1 ]; then
      die "$dev is neither on USB nor removable (transport '${tran:-none}'), refusing (FLASH_ALLOW_INTERNAL=true to override)"
    fi
    # Nothing on it may be mounted or in use (swap, LVM, RAID, the root filesystem).
    if lsblk -nro MOUNTPOINTS "$dev" 2>/dev/null | grep -q .; then
      die "$dev or one of its partitions is mounted, refusing: $(lsblk -nro NAME,MOUNTPOINTS "$dev" | awk 'NF>1' | tr '\n' ' ')"
    fi
    for h in /sys/class/block/"$name"/holders/* /sys/class/block/"$name"/"$name"*/holders/*; do
      [ -e "$h" ] && die "$dev is in use by $(basename "$h"), refusing"
    done
    disk_bytes=$(lsblk -bdno SIZE "$dev" | tr -d ' ')
    label="$(lsblk -dno VENDOR,MODEL "$dev" | xargs) (${tran:-unknown transport})"
    write_dev=$dev
    read_dev=$dev
    unmount() { :; }
    finish() { echo "Done. Remove $dev."; }
    dd_flush=(conv=fsync)
    ;;
  *) die "unsupported OS $(uname -s)" ;;
esac

sudo=sudo
[ "$(id -u)" -eq 0 ] && sudo=

[[ "$disk_bytes" =~ ^[0-9]+$ ]] || die "could not read the size of $disk"
[ "$disk_bytes" -ge "$image_bytes" ] || die "$name ($disk_bytes bytes) is smaller than $image ($image_bytes bytes)"
[ "$disk_bytes" -le $((max_gb * 1000 * 1000 * 1000)) ] ||
  die "$name is $((disk_bytes / 1000 / 1000 / 1000)) GB, more than FLASH_MAX_GB=$max_gb: is it really the boot medium?"

echo "Image: $image ($image_bytes bytes)"
echo "Disk:  $name, $label, $((disk_bytes / 1000 / 1000)) MB"
read -rp "Erase $name and write the image to it? Type the disk name to confirm: " ok
[ "$ok" = "$name" ] || die "aborted"

unmount
$sudo dd if="$image" of="$write_dev" bs=4194304 status=progress ${dd_flush[@]+"${dd_flush[@]}"}
sync
unmount # macOS mounts the ISO's volumes as soon as it's written
# Read back exactly the image's length and compare byte for byte.
$sudo cmp -n "$image_bytes" "$image" "$read_dev"
echo "Verified: $(shasum -a 256 < "$image" | cut -d' ' -f1)"
finish
