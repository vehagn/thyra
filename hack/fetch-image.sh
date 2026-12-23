#!/usr/bin/env bash
# Turn an image (a local file or an http(s) URL) into a raw, uncompressed file that
# thyra node flash can write, and print that file's path on stdout.
#
#   hack/fetch-image.sh <image> [checksum]
#
# <image>     a path or URL to a raw disk image or hybrid ISO, e.g. a Debian netinst ISO or
#             a .raw image, optionally compressed: .xz, .gz, .zst or .bz2.
# [checksum]  checks the file as published (before it's decompressed). Any of:
#               <hex>                    sha256 (64 characters) or sha512 (128)
#               sha256:<hex>, sha512:<hex>
#               a path or URL to a checksum list (SHA256SUMS, SHA512SUMS): the line for the
#               image's file name is used, and the hash length says which algorithm
#             Without one, the image is used as it is, with a warning.
#
# Downloads and decompressed copies go to FLASH_CACHE (default build/images/), and are
# reused on the next run when they still match the checksum.
set -euo pipefail
shopt -s inherit_errexit

die() { echo "$*" >&2; exit 1; }
say() { echo "$*" >&2; } # stdout carries only the result

[ $# -ge 1 ] && [ $# -le 2 ] || die "usage: $0 <image file or URL> [checksum]"
src=$1
checksum=${2:-}
cache=${FLASH_CACHE:-build/images}

is_url() { [[ "$1" =~ ^https?:// ]]; }

# hash_file <bits> <file>: lowercase hex digest.
hash_file() {
  if command -v shasum > /dev/null 2>&1; then
    shasum -a "$1" < "$2" | cut -d' ' -f1
  else
    "sha$1sum" < "$2" | cut -d' ' -f1
  fi
}

# fetch <url> <file>: download, resuming nothing, so a cut-off download never looks whole.
fetch() {
  command -v curl > /dev/null 2>&1 || die "curl is needed to download $1"
  say "Downloading $1"
  curl -fL --retry 5 --retry-all-errors --proto '=https,http' --progress-bar -o "$2.part" "$1" || { rm -f "$2.part"; die "download of $1 failed"; }
  mv "$2.part" "$2"
}

name=${src%%\?*}
name=${name##*/}
[ -n "$name" ] || die "can't tell a file name from $src"

# Work out the expected hash, if any.
want=
if [ -n "$checksum" ]; then
  sum=$checksum
  case "$sum" in sha256:* | sha512:*) sum=${sum#*:} ;; esac
  if [[ "$sum" =~ ^[0-9a-fA-F]{64}$|^[0-9a-fA-F]{128}$ ]]; then
    want=$(tr 'A-F' 'a-f' <<< "$sum")
  else
    # A checksum list: GNU style "<hex>  name" / "<hex> *name", or BSD style "SHA256 (name) = <hex>".
    if is_url "$checksum"; then
      command -v curl > /dev/null 2>&1 || die "curl is needed to download $checksum"
      list=$(curl -fsSL --retry 5 --retry-all-errors --proto '=https,http' "$checksum") || die "could not download $checksum"
    else
      [ -f "$checksum" ] || die "checksum $checksum is neither a sha256/sha512 hash nor a file or URL"
      list=$(cat "$checksum")
    fi
    want=$(awk -v n="$name" '
      { f = $2; sub(/^\*/, "", f); sub(/^\.\//, "", f) }
      NF >= 2 && f == n && $1 ~ /^[0-9a-fA-F]+$/ { print tolower($1); exit }
      $2 == "(" n ")" && $3 == "=" { print tolower($4); exit }
    ' <<< "$list")
    [ -n "$want" ] || die "$name is not listed in $checksum"
  fi
fi
case ${#want} in
  0) bits= ;;
  64) bits=256 ;;
  128) bits=512 ;;
  *) die "checksum for $name is neither sha256 nor sha512 (${#want} hex characters)" ;;
esac

verify() { # verify <file>: true when there's no checksum or it matches
  [ -n "$bits" ] || return 0
  say "Checking sha$bits of $1"
  [ "$(hash_file "$bits" "$1")" = "$want" ]
}

mkdir -p "$cache"

# Get the file as published.
if is_url "$src"; then
  file=$cache/$name
  if [ -f "$file" ] && [ -n "$bits" ] && verify "$file"; then
    say "Using the cached $file"
  else
    fetch "$src" "$file"
    verify "$file" || { rm -f "$file"; die "$name does not match its sha$bits checksum, removed it"; }
  fi
else
  file=$src
  [ -f "$file" ] || die "$file not found"
  verify "$file" || die "$file does not match its sha$bits checksum"
fi
[ -n "$bits" ] || say "warning: no checksum given, $name is not verified"

# Refuse formats dd can't write as they are.
case "$name" in
  *.qcow2 | *.vmdk | *.vdi | *.vhd | *.vhdx)
    die "$name is a virtual machine disk, not a raw image: convert it first, e.g. qemu-img convert -O raw $name ${name%.*}.raw" ;;
  *.tar | *.tar.* | *.tgz | *.zip | *.7z)
    die "$name is an archive: unpack it and pass the disk image inside" ;;
esac

# Decompress next to the cache, once.
case "$name" in
  *.xz) tool=(xz -dc) ;;
  *.gz) tool=(gzip -dc) ;;
  *.zst) tool=(zstd -dc) ;;
  *.bz2) tool=(bzip2 -dc) ;;
  *) echo "$file"; exit 0 ;;
esac
command -v "${tool[0]}" > /dev/null 2>&1 || die "${tool[0]} is needed to decompress $name (e.g. brew install ${tool[0]})"
raw=$cache/${name%.*}
# Reuse an earlier decompression only if it came from this very file.
stamp="$(cd "$(dirname "$file")" && pwd)/$name $(wc -c < "$file" | tr -d ' ')"
if [ -f "$raw" ] && [ "$raw" -nt "$file" ] && [ "$(cat "$raw.from" 2> /dev/null)" = "$stamp" ]; then
  say "Using the decompressed $raw"
else
  say "Decompressing $name"
  "${tool[@]}" < "$file" > "$raw.part" || { rm -f "$raw.part"; die "could not decompress $file"; }
  mv "$raw.part" "$raw"
  echo "$stamp" > "$raw.from"
fi
echo "$raw"
