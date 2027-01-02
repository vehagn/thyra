#!/usr/bin/env bash
# just lab up: a cluster on LAB_NODES Talos VMs that boot like bare-metal nodes do, set up with
# thyra init and thyra bootstrap. The VMs start from Thyra's own boot ISO. talosctl only makes the
# network and the VMs (--skip-injecting-config).
source hack/lab/lib.sh
lab_remote lab up "$@"

require_tool talosctl "install talosctl $TALOS_VERSION"
require_tool "qemu-system-$([ "$LAB_ARCH" = amd64 ] && echo x86_64 || echo aarch64)" "install QEMU"
for t in yq go git; do require_tool "$t" "see docs/developing.md, Test lab"; done
[ -z "$LAB_REGISTRY_PORT" ] || require_tool crane "it's the registry with our own installer"
require_container_cli
if [ "$(uname -s)" = Linux ]; then
  [ -w /dev/kvm ] || die "/dev/kvm is missing or not writable: the lab needs KVM, without nesting"
fi
[ ! -d "$LAB_DIR" ] || die "the lab exists already: 'just lab status', or 'just lab destroy' first"

private_dir "$LAB_DIR"
go generate -C thyra ./bootmedium
go build -C thyra -o "$LAB_DIR/thyra" .
repo="$LAB_DIR/cluster" log="$LAB_DIR/bootstrap.log"

"$LAB_DIR/thyra" init "$repo" --yes --name lab --distribution talos --os-version "$TALOS_VERSION" --arch "$LAB_ARCH" \
  --cni flannel --thyra-url "https://$LAB_GATEWAY:$LAB_THYRA_PORT" --install-disk 'disk.transport == "virtio"' \
  ${LAB_REGISTRY_PORT:+--installer "$LAB_GATEWAY:$LAB_REGISTRY_PORT/installer"}
if [ -n "$LAB_REGISTRY_PORT" ]; then
  # It keeps its images in memory. The machines reach it on the bridge, which has no TLS.
  nohup crane registry serve --address ":$LAB_REGISTRY_PORT" > "$LAB_DIR/registry.log" 2>&1 &
  echo $! > "$LAB_DIR/registry.pid"
  cat > "$repo/machineconfig/common/registry.yaml" <<YAML
apiVersion: v1alpha1
kind: RegistryMirrorConfig
name: $LAB_GATEWAY:$LAB_REGISTRY_PORT
endpoints:
  - url: http://$LAB_GATEWAY:$LAB_REGISTRY_PORT
YAML
fi
git -C "$repo" config user.name "Thyra lab"
git -C "$repo" config user.email lab@example.com
git -C "$repo" config commit.gpgsign false
# VMs have no serial number, and Talos would wait 90 seconds for one before each ask.
yq -i '.spec.enrolment.serial = false' "$repo/cluster.yaml"
lab_rollout "$repo"

lab_address add
# In the background, since the VMs can only start once it has built their ISO.
(cd "$repo" && exec "$LAB_DIR/thyra" bootstrap --yes --shared-iso --nodes "$LAB_NODES" --timeout 40m) > "$log" 2>&1 &
bootstrap=$!
trap 'kill "$bootstrap" 2> /dev/null || true' EXIT
until grep -q "== Boot $LAB_NODES " "$log"; do
  kill -0 "$bootstrap" 2> /dev/null || { cat "$log"; die "thyra bootstrap stopped early"; }
  sleep 2
done

# talosctl stops attaching the ISO once the disk has partitions: that is how a VM boots from disk
# after its install. It writes the configs it generated (and we don't use) to the working directory.
mkdir -p "$LAB_DIR/talosctl"
lab_address remove
(cd "$LAB_DIR/talosctl" && lab_talosctl_cluster create dev \
  --arch "$LAB_ARCH" --talos-version "$TALOS_VERSION" \
  --cidr "$LAB_CIDR" --controlplanes "$LAB_NODES" --workers 0 \
  --memory "$LAB_MEMORY" --cpus "$LAB_CPUS" \
  --iso-path "$repo/.thyra/iso/shared-$TALOS_VERSION.iso" --skip-injecting-config --wait=false \
  --disk-driver virtio --disk 10240)

tail -n +1 -f "$log" &
tail=$!
rc=0
wait "$bootstrap" || rc=$?
sleep 1
kill "$tail"
[ "$rc" = 0 ] || die "thyra bootstrap failed (its Thyra's log: $repo/.thyra/state/thyra.log)"

echo
echo "The cluster is in $repo. To try something on it, go there and use $LAB_DIR/thyra."
