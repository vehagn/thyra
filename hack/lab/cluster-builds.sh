#!/usr/bin/env bash
# just lab cluster-builds: a cluster that builds its own installers (thyra init --build-in-cluster), on
# two Talos VMs with Secure Boot. Everything that happens after the first install starts with a commit:
# a new version in cluster.yaml, and nothing else. Flux then starts the build, which signs the installer
# with the keys in the cluster and pushes it, and tuppr upgrades the machines to it.
#
# This is how a user has it, except that the git server and the registry are here, and that Thyra's
# container image is built from this checkout. The registry has a port in its address, asks for a login, and
# has a certificate from the cluster's private CA, like zot.
#
# Needs the same as the walkthrough. Settings: WALK_DISTRIBUTION (heimdallos, or talos), WALK_FROM (the
# version to start with), WALK_FROM_EXTENSIONS (its extensions, for HeimdallOS), and the lab's
# LAB_MEMORY (5GiB here: a build may take 3 of them), LAB_CPUS, LAB_CIDR and LAB_GATEWAY.
LAB_MEMORY=${LAB_MEMORY:-5GiB}
source hack/lab/lib.sh

WALK_DISTRIBUTION=${WALK_DISTRIBUTION:-heimdallos}
case $WALK_DISTRIBUTION in
  talos) newest=$TALOS_VERSION from=${WALK_FROM:-v1.15.0-rc.0} ;;
  heimdallos)
    newest=${HEIMDALLOS_VERSION:-v1.15.0-heimdall.4} newest_extensions=${HEIMDALLOS_EXTENSIONS:-v1.15.0}
    from=${WALK_FROM:-v1.15.0-heimdall.3} from_extensions=${WALK_FROM_EXTENSIONS:-v1.15.0-rc.0}
    ;;
  *) die "WALK_DISTRIBUTION is $WALK_DISTRIBUTION: want talos or heimdallos" ;;
esac
dir="$PWD/build/cluster-builds" repo="$PWD/build/cluster-builds/cluster"
# Short, because swtpm's socket is in there (see the walkthrough).
state=/tmp/thyra-builds name=builds
# The registry and the git server have an address of their own, so that they're there before the VMs are.
services=10.9.0.1 registry=10.9.0.1:5443 link=thyra-services

step() { printf '\n== %s\n' "$*"; }
note() { printf '   %s\n' "$*"; }
run() {
  printf '   $ thyra %s\n' "$*"
  (cd "$repo" && thyra "$@")
}
address() { yq .spec.address "$repo/machineconfig/machines/$1.yaml"; }
# wait_for <what> <seconds> <command...>: poll until the command succeeds.
wait_for() {
  local what=$1 limit=$2 start=$SECONDS
  shift 2
  until "$@" > /dev/null 2>&1; do
    [ $((SECONDS - start)) -lt "$limit" ] || { "$@" || true; die "gave up waiting for $what after ${limit}s"; }
    sleep 5
  done
  note "$what (after $((SECONDS - start))s)"
}

if [ "${1:-}" = destroy ]; then
  for p in "$dir"/*.pid; do [ ! -f "$p" ] || kill "$(cat "$p")" 2> /dev/null || true; done
  "$CONTAINER_CLI" rm -f thyra-builds-registry > /dev/null 2>&1 || true
  lab_address remove 2> /dev/null || true # if it stopped before the VMs started
  [ ! -d "$state/$name" ] || lab_sudo talosctl cluster destroy --name "$name" --state "$state"
  lab_sudo ip link delete "$link" 2> /dev/null || true
  lab_sudo rm -rf "$dir" "$state"
  exit
fi

[ -w /dev/kvm ] || die "/dev/kvm is missing or not writable: this needs Linux with KVM"
for t in talosctl go crane yq jq git openssl kubectl swtpm ip; do require_tool "$t" "see docs/developing.md, Test lab"; done
require_container_cli
if [ -d "$dir" ] || [ -d "$state" ]; then die "it's there already: 'just lab cluster-builds destroy' first"; fi

# explain: what the cluster has to say, when this stops early.
explain() {
  local rc=$?
  [ "$rc" != 0 ] || return 0
  [ -z "${KUBECONFIG:-}" ] || {
    kubectl get nodes -o wide
    kubectl -n flux-system get gitrepositories,kustomizations,helmreleases -A
    kubectl get pods -A -o wide
    kubectl -n installer-builder describe jobs,pods
    kubectl -n installer-builder logs job/installer-builder --all-containers --tail=100
    kubectl get talosupgrades -o yaml
    kubectl -n system-upgrade logs deployment/tuppr --tail=60
    kubectl -n system-upgrade logs -l app.kubernetes.io/part-of=tuppr --tail=60
  } 2>&1 || true
}
trap explain EXIT

private_dir "$dir"
mkdir -p "$dir/bin" "$dir/image" "$dir/registry" "$dir/docker" "$dir/talosctl"
export XDG_CONFIG_HOME="$dir/config" DOCKER_CONFIG="$dir/docker"
go generate -C thyra ./bootmedium
CGO_ENABLED=0 go build -C thyra -trimpath -o "$dir/bin/thyra" .
export PATH="$dir/bin:$PATH"

step "A repository that Flux can pull, and a cluster that builds its own installers"
lab_sudo ip link add "$link" type dummy
lab_sudo ip address add "$services/32" dev "$link"
lab_sudo ip link set "$link" up
mkdir -p "$dir/git"
git init -q --bare -b main "$dir/git/cluster.git"
go build -o "$dir/bin/gitserver" hack/lab/gitserver.go
nohup "$dir/bin/gitserver" "$services:3000" "$dir/git" > "$dir/git.log" 2>&1 &
echo $! > "$dir/git.pid"
git init -q -b main "$repo"
git -C "$repo" config user.name "Thyra lab"
git -C "$repo" config user.email lab@example.com
git -C "$repo" config commit.gpgsign false
git -C "$repo" remote add origin "$dir/git/cluster.git"

extensions=()
[ "$WALK_DISTRIBUTION" = talos ] || extensions=(--extensions-version "$from_extensions")
run init --yes --name builds --distribution "$WALK_DISTRIBUTION" --os-version "$from" "${extensions[@]}" --arch "$LAB_ARCH" \
  --secure-boot --installer "$registry/talos/installer" --build-in-cluster --tuppr \
  --flux-operator --repo-url "http://$services:3000/cluster.git" \
  --cni cilium --thyra-url "https://$LAB_GATEWAY:8443" --install-disk 'disk.transport == "virtio"'
# A kernel argument to see on the machines, and an extension, so that the build has to fetch one. The extension
# comes from a class, which the build in the cluster has to know about too.
yq -i '.spec.enrolment.serial = false | .spec.os.schematic.customization.extraKernelArgs = ["thyra.lab=1"]' "$repo/cluster.yaml"
mkdir -p "$repo/machineconfig/classes/lab"
run os extensions add util-linux-tools --class lab --no-build

step "A registry with a login, and a certificate from the cluster's private CA"
ca="$repo/.thyra/ca"
openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -keyout "$dir/registry/tls.key" -subj "/CN=$services" -out "$dir/registry/tls.csr" 2> /dev/null
openssl x509 -req -in "$dir/registry/tls.csr" -CA "$ca/ca.crt" -CAkey "$ca/ca.key" -CAcreateserial -CAserial "$dir/registry/serial" -days 2 \
  -extfile <(printf 'subjectAltName=IP:%s\nextendedKeyUsage=serverAuth\n' "$services") -out "$dir/registry/tls.crt" 2> /dev/null
for user in us machines cluster; do
  "$CONTAINER_CLI" run --rm --entrypoint htpasswd docker.io/library/httpd:2.4-alpine -Bbn "$user" "$user-password"
done > "$dir/registry/htpasswd"
"$CONTAINER_CLI" run -d --name thyra-builds-registry --network host -v "$dir/registry:/auth:ro" \
  -e REGISTRY_HTTP_ADDR="$registry" -e REGISTRY_HTTP_TLS_CERTIFICATE=/auth/tls.crt -e REGISTRY_HTTP_TLS_KEY=/auth/tls.key \
  -e REGISTRY_AUTH=htpasswd -e REGISTRY_AUTH_HTPASSWD_REALM=lab -e REGISTRY_AUTH_HTPASSWD_PATH=/auth/htpasswd \
  docker.io/library/registry:3 > /dev/null
wait_for "the registry answers" 60 curl -sS --cacert "$ca/ca.crt" -o /dev/null "https://$registry/v2/"
# What Thyra and crane log in with here, and trust besides the usual CAs.
jq -n --arg host "$registry" --arg auth "$(printf us:us-password | base64)" '{auths: {($host): {auth: $auth}}}' > "$DOCKER_CONFIG/config.json"
export SSL_CERT_DIR="$ca"
yq -n '{"apiVersion": "v1alpha1", "kind": "TrustedRootsConfig", "name": "registry", "certificates": load_str("'"$ca/ca.crt"'")}' \
  > "$repo/machineconfig/common/registry-ca.yaml"
run os registry-login "$registry" --username machines --password-stdin <<< machines-password
run os registry-login "$registry" --username cluster --password-stdin --push <<< cluster-password

step "Thyra's container image, from this checkout"
cp "$dir/bin/thyra" "$dir/image/thyra-linux-$LAB_ARCH"
"$CONTAINER_CLI" build -q --platform "linux/$LAB_ARCH" --build-arg "TARGETARCH=$LAB_ARCH" -f thyra/Containerfile -t thyra-builds "$dir/image"
"$CONTAINER_CLI" save thyra-builds -o "$dir/image.tar"
crane push "$dir/image.tar" "$registry/thyra:lab"
IMAGE="$registry/thyra:lab" yq -i '.spec.template.spec.initContainers[0].image = strenv(IMAGE)' "$repo/infrastructure/system/installer-builder/job.yaml"

step "thyra bootstrap builds the first installer here, since there's no cluster yet"
lab_address add
(cd "$repo" && exec thyra bootstrap --yes --class lab --shared-iso --nodes 2 --controlplane-nodes 1 --timeout 15m) > "$dir/bootstrap.log" 2>&1 &
bootstrap=$!
until grep -q "== Boot 2 " "$dir/bootstrap.log"; do
  kill -0 "$bootstrap" 2> /dev/null || { cat "$dir/bootstrap.log"; die "thyra bootstrap stopped early"; }
  sleep 2
done
lab_address remove
(cd "$dir/talosctl" && lab_sudo talosctl cluster create dev --name "$name" --state "$state" \
  --arch "$LAB_ARCH" --talos-version "$TALOS_VERSION" --cidr "$LAB_CIDR" --controlplanes 2 --workers 0 \
  --memory "$LAB_MEMORY" --cpus "$LAB_CPUS" --with-tpm2 --disk-driver virtio --disk 20480 \
  --iso-path "$repo/.thyra/iso/shared-$from.iso" --skip-injecting-config --wait=false)
rc=0
wait "$bootstrap" || rc=$?
sed 's/^/   | /' "$dir/bootstrap.log"
[ "$rc" = 0 ] || { tail -n 50 "$repo/.thyra/state/thyra.log"; die "thyra bootstrap failed"; }
export TALOSCONFIG="$repo/.thyra/talosconfig" KUBECONFIG="$repo/.thyra/kubeconfig"
! git -C "$repo" ls-files | grep -E '\.key$|\.pem$|^\.thyra' || die "there are keys in git"

# applied <Kustomization>: Flux has applied the last commit, and all of it is healthy.
applied() {
  kubectl -n flux-system get kustomization "$1" -o json | jq -e --arg head "$(git -C "$repo" rev-parse HEAD)" \
    '(.status.lastAppliedRevision // "" | endswith($head)) and any(.status.conditions[]; .type == "Ready" and .status == "True")'
}
job() { kubectl -n installer-builder get job installer-builder -o json; }
# version: what tuppr is told to upgrade to.
version() { kubectl get talosupgrade os -o jsonpath='{.spec.talos.version}'; }
upgraded() { kubectl get talosupgrade os -o json | jq -e --arg v "$1" '.spec.talos.version == $v and .status.phase == "Completed"'; }
# runs <version>: both machines do, with Secure Boot and the schematic, and nothing is left to sync.
runs() {
  local n a list
  for n in node-1 node-2; do
    a=$(address "$n")
    [ "$(talosctl -n "$a" -e "$a" get version -o json | jq -r .spec.version)" = "$1" ] || die "$n doesn't run $1"
    [ "$(talosctl -n "$a" -e "$a" get securitystate -o json | jq -r .spec.secureBoot)" = true ] || die "$n runs without Secure Boot"
    [[ "$(talosctl -n "$a" -e "$a" read /proc/cmdline)" == *thyra.lab=1* ]] || die "$n doesn't have the kernel argument"
    talosctl -n "$a" -e "$a" get extensions | grep util-linux-tools > /dev/null || die "$n doesn't have the extension"
  done
  run node list
  list=$(cd "$repo" && thyra node list --output json)
  jq -e 'length == 2 and all(.[]; .state == "Ready" and .plan == "none")' <<< "$list" > /dev/null || die "want 2 machines with nothing to sync: $list"
}

# by_flux <HelmRelease> <namespace> <deployment>: it took over what the bootstrap installed.
by_flux() {
  kubectl -n "$2" get helmrelease "$1" -o json | jq -e 'any(.status.conditions[]; .type == "Ready" and .status == "True")' \
    && kubectl -n "$2" get deployment "$3" -o json | jq -e '.metadata.labels["helm.toolkit.fluxcd.io/name"] == "'"$1"'" and .status.readyReplicas == .spec.replicas'
}

step "Flux takes over Cilium and the Flux Operator"
wait_for "Flux has applied Cilium" 900 applied cilium
wait_for "Cilium is its HelmRelease's" 60 by_flux cilium kube-system cilium-operator
wait_for "Flux has applied the Flux Operator" 900 applied flux-operator
wait_for "the operator is its HelmRelease's" 60 by_flux flux-operator flux-system flux-operator
! kubectl -n flux-system get resourceset flux-operator 2> /dev/null || die "the operator still updates itself"
kubectl -n flux-system wait --for=condition=Ready fluxinstance/flux --timeout=5m
kubectl -n kube-system rollout status daemonset/cilium --timeout=5m
kubectl get helmreleases -A

step "Flux finds the installer in the registry, so the first build has nothing to do"
wait_for "Flux has applied the build" 900 applied installer-builder
kubectl -n installer-builder logs job/installer-builder | sed 's/^/   | /'
kubectl -n installer-builder logs job/installer-builder | grep "is already in the registry" > /dev/null || die "the first build didn't find the installer"
wait_for "tuppr has the version" 900 applied tuppr-config
[ "$(version)" = "$from" ] || die "tuppr is told to upgrade to $(version)"
runs "$from"

step "A new version in cluster.yaml, and nothing else: $from to $newest"
VERSION=$newest yq -i '.spec.os.version = strenv(VERSION)' "$repo/cluster.yaml"
[ "$WALK_DISTRIBUTION" = talos ] || EXTENSIONS=$newest_extensions yq -i '.spec.os.extensionsVersion = strenv(EXTENSIONS)' "$repo/cluster.yaml"
git -C "$repo" commit -qam "feat: $WALK_DISTRIBUTION $newest"
git -C "$repo" push -q origin main
git -C "$repo" show --stat --format='   %s' HEAD
if run sync --yes > "$dir/sync.log" 2>&1; then die "thyra sync upgraded Talos too"; fi
tr -s ' \n' ' ' < "$dir/sync.log" | grep -o "cluster upgrades the OS by itself" || { cat "$dir/sync.log"; die "the refusal didn't say why"; }
kubectl -n flux-system annotate --overwrite gitrepository flux-system "reconcile.fluxcd.io/requestedAt=$(date +%s)"
builds_newest() { job | jq -e --arg v ":$newest" '.spec.template.spec.containers[0].image | endswith($v)'; }
wait_for "Flux has started the build" 600 builds_newest
start=$SECONDS
until job | jq -e '.status.succeeded == 1' > /dev/null; do
  [ "$(version)" = "$from" ] || die "tuppr was told about $newest before its installer was there"
  ! job | jq -e 'any(.status.conditions[]?; .type == "Failed" and .status == "True")' > /dev/null || die "the build failed"
  [ $((SECONDS - start)) -lt 1500 ] || die "the build isn't done after 25 minutes"
  sleep 5
done
note "the build took $((SECONDS - start))s"
kubectl -n installer-builder logs job/installer-builder | sed 's/^/   | /'
for i in $(crane catalog "$registry" | grep '^talos/installer/'); do note "$i: $(crane ls "$registry/$i" | paste -sd ' ')"; done
[ "$(crane catalog "$registry" | grep -c '^talos/installer/')" = 1 ] || die "there should only be an installer with the extension of the class"
run os installer --missing > "$dir/missing.log" 2>&1
sed 's/^/   | /' "$dir/missing.log"
grep -q "is already in the registry" "$dir/missing.log" || die "the cluster didn't push the installer"
! grep -q "isn't signed" "$dir/missing.log" || die "the installer isn't signed with our key"

wait_for "tuppr has upgraded both machines to $newest" 1800 upgraded "$newest"
kubectl wait --for=condition=Ready nodes --all --timeout=5m
runs "$newest"

step "thyra os cluster-builds gives the cluster the keys again, and changes nothing in git"
run os cluster-builds
[ -z "$(git -C "$repo" status --porcelain)" ] || die "it changed files: $(git -C "$repo" status --short)"

step "Done"
note "The cluster built, signed, and installed $newest by itself. 'just lab cluster-builds destroy' removes it."
