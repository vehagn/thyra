#!/usr/bin/env bash
# just lab up: Thyra on this machine and LAB_NODES Talos VMs that boot like bare-metal nodes do.
#
# The VMs boot an ISO whose kernel arguments point talos.config at Thyra, as the eMMC ISO
# does, and wait as pending machines. Nothing is enrolled yet: `just lab e2e` does that, the
# way an operator would. talosctl only makes the network and the VMs here
# (--skip-injecting-config): every config comes from Thyra.
source hack/lab/lib.sh
lab_remote lab up "$@"

require_tool talosctl "install talosctl $TALOS_VERSION"
require_tool "qemu-system-$([ "$LAB_ARCH" = amd64 ] && echo x86_64 || echo aarch64)" "install QEMU"
for t in curl jq yq go openssl zstd; do require_tool "$t" "see README.md, Test lab"; done
if [ "$(uname -s)" = Linux ]; then
  [ -w /dev/kvm ] || die "/dev/kvm is missing or not writable: the lab needs KVM, without nesting"
fi
if [ -d "$LAB_DIR/state/$LAB_NAME" ]; then
  die "the lab exists already: 'just lab status', or 'just lab destroy' first"
fi

private_dir "$LAB_DIR" "$LAB_DIR/configs"
mkdir -p "$LAB_CACHE"

echo "1. Lab secrets: an admin token for Thyra, one enrolment token, a Talos secrets bundle"
admin_token=$(openssl rand -hex 32)
# One token for every VM. A real node has its own; here the point is that Thyra checks it.
# It goes into the boot ISO through Image Factory, so it must never be a real one.
enrol_token=$(openssl rand -hex 32)
talosctl gen secrets --talos-version "$TALOS_VERSION" -o "$LAB_DIR/secrets.yaml" > /dev/null
chmod 600 "$LAB_DIR/secrets.yaml"
case "$LAB_TLS" in
  private-ca)
    # A CA of the lab's own, and a certificate for Thyra on the bridge and on localhost.
    private_ca "$LAB_DIR/tls" "$LAB_GATEWAY" 127.0.0.1 localhost
    scheme=https ca_cert="$LAB_DIR/tls/ca.crt" ;;
  off) scheme=http ca_cert="" ;;
  *) die "LAB_TLS must be private-ca or off" ;;
esac

echo "2. Schematics and the boot ISO ($LAB_ARCH, $LAB_SCHEMATIC extensions)"
case "$LAB_SCHEMATIC" in
  repo) install_schematic=$(thyra_cli cluster schematic --dir talos) ;;
  plain) install_schematic='customization: {}' ;;
  *) die "LAB_SCHEMATIC must be repo or plain" ;;
esac
schematic_id() { curl -fsS -X POST --data-binary @- "$LAB_FACTORY/schematics" | jq -r .id; }
install_id=$(printf '%s\n' "$install_schematic" | schematic_id)
# The upgrade scenario moves the nodes to this one: the same Talos with one more kernel
# argument, so an upgrade needs no second Talos release and is easy to see in /proc/cmdline.
upgrade_id=$(printf '%s\n' "$install_schematic" |
  yq '.customization.extraKernelArgs += ["thyra.lab=upgraded"]' | schematic_id)
config_url="$scheme://$LAB_GATEWAY:$LAB_THYRA_PORT/v1/config"
# ${uuid}, ${serial} and ${mac} stay literal: Talos fills them in at boot.
# shellcheck disable=SC2016
kernel_arg="talos.config=$config_url"'?uuid=${uuid}&serial=${serial}&mac=${mac}'"&token=$enrol_token"
boot_args='.customization.extraKernelArgs = [strenv(KARG)]'
early=""
if [ "$LAB_TLS" = private-ca ]; then
  # The CA is public, so it may go to Image Factory; Talos trusts it before it fetches.
  early="talos.config.early=$(talos_trust_early "$LAB_DIR/tls/ca.crt")"
  boot_args='.customization.extraKernelArgs = [strenv(KARG), strenv(EARLY)]'
fi
boot_id=$(printf '%s\n' "$install_schematic" | KARG="$kernel_arg" EARLY="$early" yq "$boot_args" | schematic_id)
iso="$LAB_CACHE/boot-$boot_id-$TALOS_VERSION-$LAB_ARCH.iso"
if [ ! -f "$iso" ]; then
  curl -fL --progress-bar -o "$iso.part" "$LAB_FACTORY/image/$boot_id/$TALOS_VERSION/metal-$LAB_ARCH.iso"
  mv "$iso.part" "$iso"
fi
echo "   install schematic $install_id, upgrade schematic $upgrade_id, boot ISO $iso"

echo "3. The lab's talos/ folder: the repo's common/, the lab's Cluster and install disk"
rm -rf "$LAB_DIR/talos"
mkdir -p "$LAB_DIR/talos/nodes" "$LAB_DIR/talos/worker"
cp -R talos/common "$LAB_DIR/talos/common"
# The repo's install disk selector is for real hardware; the lab installs onto its virtio
# disk (hack/lab/talos/controlplane/install.yaml), and its NVMe disk stands in for a data disk.
rm -f "$LAB_DIR/talos/common/install.yaml"
cp -R hack/lab/talos/. "$LAB_DIR/talos/"
mkdir -p "$LAB_DIR/talos/machines"
# What Thyra reads from a repository: the version and the lab's install schematic.
printf '%s\n' "$install_schematic" > "$LAB_DIR/schematic.yaml"
yq -i ".spec.talos.version = \"$TALOS_VERSION\" | .spec.talos.arch = \"$LAB_ARCH\" | .spec.talos.schematic = load(\"$LAB_DIR/schematic.yaml\")" \
  "$LAB_DIR/talos/cluster.yaml"
[ "$(thyra_cli cluster schematic --id --dir "$LAB_DIR/talos")" = "$install_id" ] ||
  die "Thyra works out another schematic ID than the Image Factory's $install_id"

cat > "$LAB_DIR/lab.env" <<ENV
LAB_DIR=$LAB_DIR
LAB_NAME=$LAB_NAME
LAB_NODES=$LAB_NODES
LAB_ARCH=$LAB_ARCH
LAB_GATEWAY=$LAB_GATEWAY
LAB_CIDR=$LAB_CIDR
LAB_TALOS_DIR=$LAB_DIR/talos
LAB_SECRETS=$LAB_DIR/secrets.yaml
LAB_ENROL_TOKEN=$enrol_token
LAB_CONFIG_URL=$config_url
THYRA_URL=$scheme://127.0.0.1:$LAB_THYRA_PORT
THYRA_CA_CERT=$ca_cert
THYRA_ADMIN_TOKEN=$admin_token
THYRA_BIN=$LAB_DIR/thyra
TALOS_VERSION=$TALOS_VERSION
SCHEMATIC_ID=$install_id
LAB_UPGRADE_SCHEMATIC_ID=$upgrade_id
ENV
chmod 600 "$LAB_DIR/lab.env"

echo "4. Thyra on $scheme://$LAB_GATEWAY:$LAB_THYRA_PORT"
go build -C thyra -o "$LAB_DIR/thyra" .
tls=(--tls off)
[ -z "$ca_cert" ] || tls=(--tls files --cert "$LAB_DIR/tls/server.crt" --key "$LAB_DIR/tls/server.key")
nohup "$LAB_DIR/thyra" serve --listen ":$LAB_THYRA_PORT" --data "$LAB_DIR/thyra-data" "${tls[@]}" \
  --admin-token-sha256 "$(sha256 "$admin_token")" > "$LAB_DIR/thyra.log" 2>&1 &
echo $! > "$LAB_DIR/thyra.pid"
for _ in $(seq 50); do
  curl -fs ${ca_cert:+--cacert "$ca_cert"} "$scheme://127.0.0.1:$LAB_THYRA_PORT/healthz" > /dev/null && break
  sleep 0.2
done
if ! curl -fs ${ca_cert:+--cacert "$ca_cert"} "$scheme://127.0.0.1:$LAB_THYRA_PORT/healthz" > /dev/null; then
  tail -n 20 "$LAB_DIR/thyra.log" >&2
  die "Thyra did not start: see $LAB_DIR/thyra.log"
fi

echo "5. $LAB_NODES VMs: an OS disk, an mmc disk standing in for the boot medium, an NVMe data disk"
# The OS disk is the first disk, because talosctl stops attaching the ISO once the first disk
# has partitions: that is how a VM boots from disk after its install. An mmc disk must be a
# power of two in size. talosctl allocates the disk files in full, so they add up: about
# 18 GB a VM with these sizes (a CI runner has well under 100 GB free).
# talosctl writes the configs it generated (and we don't use) to the working directory.
mkdir -p "$LAB_DIR/talosctl"
(cd "$LAB_DIR/talosctl" && lab_talosctl_cluster create dev \
  --arch "$LAB_ARCH" --talos-version "$TALOS_VERSION" \
  --cidr "$LAB_CIDR" --controlplanes "$LAB_NODES" --workers 0 \
  --memory "$LAB_MEMORY" --cpus "$LAB_CPUS" \
  --iso-path "$iso" --skip-injecting-config --wait=false \
  --disk-driver virtio --disk 10240 \
  --extra-disks 2 --extra-disks-on-controlplanes --extra-disks-size 4096 \
  --extra-disks-drivers mmc,nvme)

echo
echo "The VMs are booting and will show up in Thyra as pending: 'just lab status'."
echo "Then 'just lab e2e' enrols and bootstraps them."
