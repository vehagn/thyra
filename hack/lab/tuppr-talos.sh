# shellcheck shell=bash
# shellcheck disable=SC2154 # everything comes from hack/lab/walkthrough.sh, which sources this
# WALK_TUPPR_TALOS=<image>: once the machines run, tuppr upgrades Talos on them rather than thyra sync,
# from an installer in zot. First the released tuppr tries, then the one in that image.
#
# This is only for trying a change to tuppr, on a branch: thyra sync does Talos upgrades.

step "The installer moves into zot itself: $LAB_GATEWAY:$zot_port/$WALK_DISTRIBUTION/installer"
INSTALLER="$LAB_GATEWAY:$zot_port/$WALK_DISTRIBUTION/installer" yq -i '.spec.talos.installer = strenv(INSTALLER)' "$cluster"
run talos installer
commit "walkthrough: the installer is in zot"
run sync --yes
for a in "${addrs[@]}"; do booted "$a"; done

step "The installer for $newest, which nothing but tuppr installs"
VERSION=$newest yq -i '.spec.talos.version = strenv(VERSION)' "$cluster"
run talos installer
commit "walkthrough: $WALK_DISTRIBUTION $newest"
want="$LAB_GATEWAY:$zot_port/$WALK_DISTRIBUTION/installer/$(cd "$repo" && thyra talos schematic --id):$newest"
note "the machines should end up with $want"

step "tuppr, with zot's CA and the machines' login for it"
kubectl create namespace system-upgrade
login=$(printf 'talos:%s' "$(cat "$repo/.thyra/zot/machine-password")" | base64 -w0)
kubectl -n system-upgrade create secret generic zot \
  --from-file=ca.crt="$repo/.thyra/ca/ca.crt" \
  --from-file=config.json=<(jq -n --arg r "$LAB_GATEWAY:$zot_port" --arg a "$login" '{auths: {($r): {auth: $a}}}')
cat > "$WALK_DIR/tuppr-values.yaml" <<'VALUES'
controller: {logLevel: debug}
env:
  - {name: DOCKER_CONFIG, value: /var/run/secrets/zot}
  - {name: SSL_CERT_DIR, value: /var/run/secrets/zot}
volumes:
  - {name: zot, secret: {secretName: zot}}
volumeMounts:
  - {name: zot, mountPath: /var/run/secrets/zot, readOnly: true}
VALUES
# tuppr <helm arguments...>: install it, or change the one that's there.
tuppr() {
  helm upgrade --install tuppr oci://ghcr.io/home-operations/charts/tuppr --version "${TUPPR_CHART:-0.5.16}" \
    --namespace system-upgrade --values "$WALK_DIR/tuppr-values.yaml" --wait --timeout 5m "$@" \
    || { kubectl -n system-upgrade describe pods | tail -n 60; die "tuppr doesn't start"; }
  kubectl -n system-upgrade get deployment tuppr -o jsonpath='{.spec.template.spec.containers[0].image}{"\n"}' | sed 's/^/   /'
}
# Kubernetes is away while the machine at its address restarts.
status() { kubectl get talosupgrade cluster -o jsonpath="{.status.$1}" 2> /dev/null || true; }
look() {
  {
    kubectl get talosupgrade cluster -o yaml
    kubectl get nodes -o wide
    kubectl -n system-upgrade get pods -o wide
    kubectl -n system-upgrade logs deployment/tuppr --tail=100
    kubectl -n system-upgrade logs -l app.kubernetes.io/part-of=tuppr --tail=60 --prefix
  } || true
}
cat > "$WALK_DIR/talos-upgrade.yaml" <<UPGRADE
apiVersion: tuppr.home-operations.com/v1alpha1
kind: TalosUpgrade
metadata: {name: cluster}
spec:
  talos: {version: $newest}
UPGRADE
# tuppr runs the talosctl of the version that the machines run. HeimdallOS has none of its own.
[ "$WALK_DISTRIBUTION" = talos ] || cat >> "$WALK_DIR/talos-upgrade.yaml" <<UPGRADE
  talosctl:
    image: {repository: ghcr.io/siderolabs/talosctl, tag: $TALOS_VERSION}
UPGRADE
sed 's/^/   | /' "$WALK_DIR/talos-upgrade.yaml"

step "The released tuppr loses the port"
tuppr
wait_for "tuppr takes a TalosUpgrade" 120 kubectl apply -f "$WALK_DIR/talos-upgrade.yaml"
wrong() { status message | grep -F "$LAB_GATEWAY:$newest"; }
asks_wrong() { wrong || { look; return 1; }; }
wait_for "it asks for $LAB_GATEWAY:$newest" 300 asks_wrong
note "$(status message)"
for a in "${addrs[@]}"; do booted "$a"; done

step "The changed tuppr upgrades from $WALK_VERSION to $newest"
"$CONTAINER_CLI" push -q "127.0.0.1:$registry_port/${WALK_TUPPR_TALOS#*/}"
kubectl delete talosupgrade cluster
# The released chart names its image by digest, which wins over the tag.
tuppr --set image.digest= --set image.repository="${WALK_TUPPR_TALOS%:*}" --set image.tag="${WALK_TUPPR_TALOS##*:}"
wait_for "tuppr takes a TalosUpgrade" 120 kubectl apply -f "$WALK_DIR/talos-upgrade.yaml"
start=$SECONDS said="" ran=""
until [ "$(status phase)" = Completed ]; do
  # What tuppr runs, once for each machine.
  while read -r job; do
    [[ "$ran" == *"$job"* ]] || { note "$job"; ran+="$job"$'\n'; }
  done < <(kubectl -n system-upgrade get jobs -o json 2> /dev/null \
    | jq -r '.items[].spec.template.spec.containers[0] | "\(.image) \(.args // [] | join(" "))"' || true)
  now="$(status phase): $(status message)"
  [ "$now" = "$said" ] || [ "$now" = ": " ] || note "$((SECONDS - start))s $now"
  said=$now
  ! wrong > /dev/null || { look; die "it still asks for $LAB_GATEWAY:$newest"; }
  if [ "$(status phase)" = Failed ] || [ $((SECONDS - start)) -ge 2400 ]; then look; die "tuppr didn't upgrade the machines"; fi
  sleep 5
done
note "tuppr is done after $((SECONDS - start))s"
[ "$(grep -cF -- "--image=$want" <<< "$ran")" = "$WALK_NODES" ] || die "want an upgrade to $want for each machine: $ran"
WALK_VERSION=$newest
for a in "${addrs[@]}"; do
  booted "$a"
  config=$(talosctl -n "$a" -e "$a" get machineconfig v1alpha1 -o json | jq -r .spec)
  [[ "$config" == *"$want"* ]] || die "$a doesn't have $want as its installer: $(grep -F "installer" <<< "$config")"
  note "$a installs from $want"
done
kubectl get nodes -o wide | sed 's/^/   /'
in_cluster "$WALK_NODES"
step "Done: tuppr upgraded $WALK_DISTRIBUTION from zot"
