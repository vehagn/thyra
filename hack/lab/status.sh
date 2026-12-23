#!/usr/bin/env bash
# just lab status: the VMs, and the machines Thyra has seen.
source hack/lab/lib.sh
lab_remote lab status "$@"
lab_env
lab_talosctl_cluster show
echo
if kill -0 "$(cat "$LAB_DIR/thyra.pid" 2> /dev/null)" 2> /dev/null; then
  curl -fsS ${THYRA_CA_CERT:+--cacert "$THYRA_CA_CERT"} -H "Authorization: Bearer $THYRA_ADMIN_TOKEN" "$THYRA_URL/v1/machines" |
    jq -r '["STATE", "UUID", "ADDRESS", "LAST SEEN"], (.machines[] | [.state, .uuid, .remoteAddr, .lastSeen]) | @tsv' | column -t -s "$(printf '\t')"
else
  echo "Thyra is not running (log: $LAB_DIR/thyra.log)"
fi
