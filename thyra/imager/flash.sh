#!/usr/bin/env bash
# Write a raw disk image or hybrid ISO (a node's Talos ISO, a Debian installer, anything
# else bootable) to a removable boot medium and read it back. thyra node flash carries
# this script and runs it with bash, one step at a time:
#
#   list                  the disks it would write to, one per line:
#                         name <tab> bytes <tab> label
#   check <image> <disk>  the checks below; prints name <tab> bytes <tab> label
#   write <image> <disk> <checked>
#                         the checks again, which have to print the same as before; then
#                         unmount, write, flush (sudo, which thyra has asked already)
#   verify <image> <disk> read back the image's length and compare byte for byte
#   finish <disk>         eject (macOS), or say it can be removed
#
# <image> is an uncompressed local file. The medium can be anything the machine boots
# from: an eMMC module in a USB adapter, a USB stick, an SD card. <disk> is the whole disk:
#   macOS: disk4 or /dev/disk4 (see `diskutil list external`)
#   Linux: sdb or /dev/sdb, mmcblk0, or a stable /dev/disk/by-id/usb-... name
#
# check refuses a disk that is internal, mounted (on Linux), part of the running system,
# smaller than the image, or larger than FLASH_MAX_GB (default 256). FLASH_ALLOW_INTERNAL=true
# lifts the internal check, for an eMMC or SD slot built into the machine you run this on.
set -euo pipefail
shopt -s inherit_errexit

die() { echo "$*" >&2; exit 1; }

step=${1:-}
shift || true
max_gb=${FLASH_MAX_GB:-256}
allow_internal=${FLASH_ALLOW_INTERNAL:-false}

sudo=(sudo -n)
[ "$(id -u)" -eq 0 ] && sudo=()

# disk_info sets name, disk_bytes, label, write_dev, read_dev and internal for $1, and dies
# on what is never a boot medium (not a whole disk, the running system's disk).
disk_info() {
  local disk=$1
  case "$(uname -s)" in
    Darwin)
      name=${disk#/dev/}
      [[ "$name" =~ ^disk[0-9]+$ ]] || die "$disk isn't a whole disk. Name it like disk4, not disk4s1"
      info=$(diskutil info "$name" 2>/dev/null) || die "there's no disk $name"
      field() { awk -F': *' -v k="$1" '$1 ~ "^ *"k"$" {print $2; exit}' <<<"$info"; }
      internal=false
      [ "$(field 'Device Location')" = External ] || internal=true
      # The disk the running system boots from, or one holding its APFS container.
      boot=$(diskutil info / | awk -F': *' '/Part of Whole/ {print $2; exit}')
      [ "$name" != "$boot" ] || die "$name holds the system you're running, so we won't write to it"
      disk_bytes=$(field 'Disk Size' | sed -E 's/.*\(([0-9]+) Bytes\).*/\1/')
      label="$(field 'Device / Media Name') ($(field 'Protocol'))"
      write_dev=/dev/r$name   # raw device: much faster to write
      read_dev=/dev/$name     # buffered device: cmp can read any length from it
      ;;
    Linux)
      local dev
      [[ "$disk" == */* ]] || disk=/dev/$disk # a bare sdb, as list prints it
      dev=$(readlink -f "$disk")
      [ -b "$dev" ] || die "$disk isn't a disk"
      name=$(basename "$dev")
      [ "$(lsblk -dno TYPE "$dev")" = disk ] || die "$dev isn't a whole disk"
      local tran rm
      tran=$(lsblk -dno TRAN "$dev" | tr -d ' ')
      rm=$(lsblk -dno RM "$dev" | tr -d ' ')
      internal=true
      if [ "$tran" = usb ] || [ "$rm" = 1 ]; then internal=false; fi
      disk_bytes=$(lsblk -bdno SIZE "$dev" | tr -d ' ')
      label="$(lsblk -dno VENDOR,MODEL "$dev" | xargs) (${tran:-unknown transport})"
      write_dev=$dev
      read_dev=$dev
      ;;
    *) die "unsupported OS $(uname -s)" ;;
  esac
}

unmount() {
  case "$(uname -s)" in
    Darwin) diskutil unmountDisk "$name" >/dev/null ;;
  esac
}

# check dies unless <image> can go on <disk>, and prints the disk.
check() {
  local image=$1 image_bytes mounted gb
  [ -f "$image" ] || die "there's no file $image"
  image_bytes=$(wc -c < "$image" | tr -d ' ')
  disk_info "$2"
  if [ "$allow_internal" != true ] && [ "$internal" = true ]; then
    die "$name isn't an external or removable disk. To write to it anyway, set FLASH_ALLOW_INTERNAL=true"
  fi
  if [ "$(uname -s)" = Linux ]; then
    # Nothing on it may be mounted or in use (swap, LVM, RAID, the root filesystem).
    mounted=$(lsblk -nro MOUNTPOINTS "$write_dev" 2>/dev/null | tr -d '[:space:]') || true
    if [ -n "$mounted" ]; then
      die "unmount $write_dev first. It has $(lsblk -nro NAME,MOUNTPOINTS "$write_dev" | awk 'NF>1' | tr '\n' ' ')"
    fi
    for h in /sys/class/block/"$name"/holders/* /sys/class/block/"$name"/"$name"*/holders/*; do
      [ -e "$h" ] && die "$write_dev is in use by $(basename "$h"), so we won't write to it"
    done
  fi
  [[ "$disk_bytes" =~ ^[0-9]+$ ]] || die "couldn't read the size of $2"
  [ "$disk_bytes" -ge "$image_bytes" ] || die "$name is too small. It has $disk_bytes bytes, and the image has $image_bytes"
  gb=$(((disk_bytes + 999999999) / 1000 / 1000 / 1000))
  [ "$gb" -le "$max_gb" ] || die "$name has $gb GB, which is a lot for a boot medium. If it's the right one, set FLASH_MAX_GB=$gb"
  printf '%s\t%s\t%s\n' "$name" "$disk_bytes" "$label"
}

case "$step" in
  list)
    case "$(uname -s)" in
      Darwin) disks=$(diskutil list external physical 2>/dev/null | awk '/^\/dev\/disk[0-9]+/ {print $1}') ;;
      Linux) disks=$(lsblk -dnpo NAME,TYPE | awk '$2 == "disk" {print $1}') ;;
      *) die "unsupported OS $(uname -s)" ;;
    esac
    for d in $disks; do
      (disk_info "$d" 2>/dev/null && [ "$internal" = false ] && printf '%s\t%s\t%s\n' "$name" "$disk_bytes" "$label") || true
    done
    ;;
  check)
    [ $# -eq 2 ] || die "usage: $0 check <image> <disk>"
    check "$1" "$2"
    ;;
  write)
    [ $# -eq 3 ] || die "usage: $0 write <image> <disk> <what check printed>"
    # Another disk may have got the name since: that takes unplugging one and plugging in another.
    now=$(check "$1" "$2")
    [ "$now" = "$3" ] || die "$2 isn't the disk it was a moment ago. It's now $(tr '\t' ' ' <<<"$now"), so we didn't write to it"
    disk_info "$2"
    unmount
    flush=()
    [ "$(uname -s)" = Linux ] && flush=(conv=fsync) # macOS dd has none; the sync below flushes
    ${sudo[@]+"${sudo[@]}"} dd if="$1" of="$write_dev" bs=4194304 status=none ${flush[@]+"${flush[@]}"}
    sync
    unmount # macOS mounts the ISO's volumes as soon as it's written
    ;;
  verify)
    [ $# -eq 2 ] || die "usage: $0 verify <image> <disk>"
    disk_info "$2"
    image_bytes=$(wc -c < "$1" | tr -d ' ')
    ${sudo[@]+"${sudo[@]}"} cmp -n "$image_bytes" "$1" "$read_dev"
    ;;
  finish)
    [ $# -eq 1 ] || die "usage: $0 finish <disk>"
    disk_info "$1"
    case "$(uname -s)" in
      Darwin) diskutil eject "$name" >/dev/null ;;
    esac
    ;;
  *) die "usage: $0 list | check <image> <disk> | write <image> <disk> <checked> | verify <image> <disk> | finish <disk>" ;;
esac
