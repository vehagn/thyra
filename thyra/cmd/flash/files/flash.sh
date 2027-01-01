#!/bin/sh
# This runs in the pod: it checks the disk is still the one Talos named, writes what comes on stdin, and
# compares the medium's first bytes with the ISO's hash. What it says ends up in the Job's log, and the reason
# it fails also in the pod's status. It exits with 2 if the medium holds something else than the ISO.
#
# $1 kernel name, $2 the disk's size, $3 the ISO's size, $4 its sha256.
set -eu
name=$1 want_bytes=$2 iso_bytes=$3 sum=$4
dev=/host/dev/$name
sys=/sys/class/block/$name
fail() { echo "$1" | tee /dev/termination-log >&2; exit "${2:-1}"; }
[ -b "$dev" ] || fail "$dev isn't a disk"
if [ ! -d "$sys" ] || [ -e "$sys/partition" ]; then fail "$name isn't a whole disk"; fi
have=$(blockdev --getsize64 "$dev")
[ "$have" = "$want_bytes" ] || fail "$name has $have bytes, though Talos said $want_bytes. Nothing was written"
for h in "$sys"/holders/* "$sys"/"$name"*/holders/*; do
  [ -e "$h" ] && fail "$name is in use by $(basename "$h")"
done
if grep -Eq "^/dev/${name}(p?[0-9]+)? " /proc/1/mounts; then fail "$name is mounted on the node"; fi
echo "Writing $iso_bytes bytes to $name"
dd of="$dev" bs=4M conv=fsync
blockdev --flushbufs "$dev"
blockdev --rereadpt "$dev" 2>/dev/null || true
echo "Reading it back"
got=$(head -c "$iso_bytes" "$dev" | sha256sum | cut -d' ' -f1)
[ "$got" = "$sum" ] || fail "what we read back from $name has the sha256 $got, and the ISO has $sum" 2
echo "$name holds the image, sha256 $got"
