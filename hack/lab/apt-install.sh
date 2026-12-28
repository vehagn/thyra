#!/usr/bin/env bash
# hack/lab/apt-install.sh <package...>: apt-get install on GitHub's runners. The mirror that they try
# first is now and then so slow that this takes 15 minutes rather than 15 seconds, and apt sticks to a
# mirror for as long as it sends something. So we give it two minutes, and then go on with the next one.
set -euo pipefail

mirrors=/etc/apt/apt-mirrors.txt
download() { sudo timeout 120 apt-get update -q && sudo timeout 120 apt-get install -yq --no-install-recommends --download-only "$@"; }

if ! download "$@"; then
  echo "Trying another mirror than $(head -n 1 "$mirrors")"
  sudo sed -i 1d "$mirrors"
  sudo apt-get update -q
fi
sudo apt-get install -yq --no-install-recommends "$@"
