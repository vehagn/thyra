# Settings and helpers for the VM lab (hack/lab/*.sh). Sourced after hack/lib.sh.
# Every setting can be overridden from the environment, e.g. LAB_NODES=1 just lab up.
# shellcheck shell=bash
# shellcheck disable=SC2034 # the settings are used by the scripts that source this file

# shellcheck source=hack/lib.sh
source hack/lib.sh

# The lab's cluster, its thyra, and the VMs. `just lab destroy` removes it.
LAB_DIR="$PWD/build/lab"
LAB_NAME=${LAB_NAME:-thyra-lab}
LAB_NODES=${LAB_NODES:-3}
LAB_MEMORY=${LAB_MEMORY:-3GiB}
LAB_CPUS=${LAB_CPUS:-2}
# The VMs get 10.5.0.2 and up; the host is the bridge gateway, and Thyra listens there.
LAB_CIDR=${LAB_CIDR:-10.5.0.0/24}
LAB_GATEWAY=${LAB_GATEWAY:-10.5.0.1}
LAB_THYRA_PORT=${LAB_THYRA_PORT:-18080}

# The VMs run the host's own architecture, so no CPU is emulated: arm64 on an Apple
# silicon Mac (QEMU with hvf), amd64 on x86 Linux (QEMU with KVM).
host_arch() {
  case "$(uname -m)" in
    x86_64 | amd64) echo amd64 ;;
    arm64 | aarch64) echo arm64 ;;
    *) die "unsupported host architecture $(uname -m)" ;;
  esac
}
LAB_ARCH=${LAB_ARCH:-$(host_arch)}

# lab_remote <recipe> [args...]: with LAB_HOST set, run the recipe on that machine over SSH
# instead, after copying this checkout there (secrets and build output stay here). Lets a
# Mac drive the x86 tier on a Linux box. Returns only when not remote.
lab_remote() {
  [ -n "${LAB_HOST:-}" ] && [ -z "${LAB_REMOTE:-}" ] || return 0
  local dir=${LAB_HOST_DIR:-thyra-lab}
  echo "Running 'just $*' on $LAB_HOST:$dir"
  rsync -a --delete --exclude /build/ --exclude /.thyra/ --exclude .git/ ./ "$LAB_HOST:$dir/"
  # shellcheck disable=SC2029 # expanded here on purpose
  ssh -t "$LAB_HOST" "cd $dir && LAB_REMOTE=1 just $(printf '%q ' "$@")"
  exit
}

# sudo for talosctl cluster: it makes bridges and tap devices (Linux) or vmnet (macOS).
# Keeps HOME so talosctl finds its caches, and PATH so sudo finds the same tools.
lab_sudo() { sudo --preserve-env=HOME,PATH "$@"; }

# lab_address add|remove: LAB_GATEWAY on this machine's loopback. thyra bootstrap checks that Thyra
# answers there before it builds the ISO, and the bridge that has it later comes with the VMs, which
# need the ISO. Remove it again before they start.
lab_address() {
  if [ "$(uname -s)" = Darwin ]; then
    if [ "$1" = add ]; then sudo ifconfig lo0 alias "$LAB_GATEWAY/32"; else sudo ifconfig lo0 -alias "$LAB_GATEWAY"; fi
  elif [ "$1" = add ]; then
    lab_sudo ip address replace "$LAB_GATEWAY/32" dev lo
  else
    lab_sudo ip address delete "$LAB_GATEWAY/32" dev lo
  fi
}

lab_talosctl_cluster() {
  lab_sudo talosctl cluster "$@" --name "$LAB_NAME" --state "$LAB_DIR/state"
}

# lab_cluster: go to the lab's cluster repository, with its thyra and its access.
lab_cluster() {
  [ -f "$LAB_DIR/cluster/.thyra/talosconfig" ] || die "there's no cluster in the lab: run 'just lab up'"
  cd "$LAB_DIR/cluster"
  export PATH="$LAB_DIR:$PATH" TALOSCONFIG="$PWD/.thyra/talosconfig" KUBECONFIG="$PWD/.thyra/kubeconfig"
  LAB_NODES=$(find machineconfig/machines -name 'node-*.yaml' | wc -l)
}
