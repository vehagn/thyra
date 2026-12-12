# Settings and helpers for the VM lab (hack/lab/*.sh). Sourced after hack/lib.sh.
# Every setting can be overridden from the environment, e.g. LAB_NODES=3 just lab up.
# shellcheck shell=bash
# shellcheck disable=SC2034 # the settings are used by the scripts that source this file

# shellcheck source=hack/lib.sh
source hack/lib.sh

# hack/lib.sh points Thyra at the real repository, its signers and state (and
# .secrets/thyra.env at the real server). The lab's Thyra must not follow any of them: the
# scenarios pass their own throwaway repo and keys.
unset THYRA_REPO THYRA_BRANCH THYRA_ALLOWED_SIGNERS THYRA_STATE_DIR THYRA_TALOSCONFIG \
  THYRA_KUBECONFIG THYRA_URL THYRA_ADMIN_TOKEN THYRA_ADMIN_TOKEN_SHA256 THYRA_ADMIN_PASSWORD_HASH \
  THYRA_TLS THYRA_TLS_CERT THYRA_TLS_KEY THYRA_CA_CERT

# Where the lab keeps its state: secrets, Thyra's data, the VMs. `just lab destroy` removes
# it. Downloaded ISOs go in build/lab-cache and survive a destroy.
LAB_DIR="$PWD/build/lab"
LAB_CACHE="$PWD/build/lab-cache"
LAB_NAME=${LAB_NAME:-thyra-lab}
LAB_NODES=${LAB_NODES:-4}
LAB_MEMORY=${LAB_MEMORY:-3GiB}
LAB_CPUS=${LAB_CPUS:-2}
# The VMs get 10.5.0.2 and up; the host is the bridge gateway, and Thyra listens there.
LAB_CIDR=${LAB_CIDR:-10.5.0.0/24}
LAB_GATEWAY=${LAB_GATEWAY:-10.5.0.1}
LAB_THYRA_PORT=${LAB_THYRA_PORT:-18080}
LAB_FACTORY=${LAB_FACTORY:-https://factory.talos.dev}
# private-ca: Thyra serves HTTPS with a lab CA (made by `just lab up`) that the VMs trust through a
# talos.config.early kernel argument and the CLI through THYRA_CA_CERT. off: plain HTTP.
LAB_TLS=${LAB_TLS:-private-ca}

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

# Which extensions the lab installs. repo is talos/schematic.yaml, the cluster's own (which
# may hold x86-only extensions such as microcode). plain has none, for arm64 or a quick run.
if [ "$LAB_ARCH" = amd64 ]; then
  LAB_SCHEMATIC=${LAB_SCHEMATIC:-repo}
else
  LAB_SCHEMATIC=${LAB_SCHEMATIC:-plain}
fi

# lab_remote <recipe> [args...]: with LAB_HOST set, run the recipe on that machine over SSH
# instead, after copying this checkout there (secrets and build output stay here). Lets a
# Mac drive the x86 tier on a Linux box. Returns only when not remote.
lab_remote() {
  [ -n "${LAB_HOST:-}" ] && [ -z "${LAB_REMOTE:-}" ] || return 0
  local dir=${LAB_HOST_DIR:-thyra-lab}
  echo "Running 'just $*' on $LAB_HOST:$dir"
  rsync -a --delete --exclude /build/ --exclude /.secrets/ --exclude .git/ ./ "$LAB_HOST:$dir/"
  # shellcheck disable=SC2029 # expanded here on purpose
  ssh -t "$LAB_HOST" "cd $dir && LAB_REMOTE=1 just $(printf '%q ' "$@")"
  exit
}

# sudo for talosctl cluster: it makes bridges and tap devices (Linux) or vmnet (macOS).
# Keeps HOME so talosctl finds its caches, and PATH so sudo finds the same tools.
lab_sudo() { sudo --preserve-env=HOME,PATH "$@"; }

lab_talosctl_cluster() {
  lab_sudo talosctl cluster "$@" --name "$LAB_NAME" --state "$LAB_DIR/state"
}

require_tool() { command -v "$1" > /dev/null || die "$1 is missing: $2"; }

# lab_env: load what `just lab up` recorded (URLs, tokens, IDs) for the other recipes.
lab_env() {
  require_file "$LAB_DIR/lab.env" "run 'just lab up'"
  set -a
  # shellcheck source=/dev/null
  source "$LAB_DIR/lab.env"
  set +a
}
