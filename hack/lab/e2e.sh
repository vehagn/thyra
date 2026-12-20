#!/usr/bin/env bash
# just lab e2e [scenario]: run the end-to-end scenarios against the lab, in order.
# A scenario is a subtest of TestLab: token, enrol, bootstrap, sync-signed, gates, upgrade, handover, reset. With one named, the ones
# before it must have run already against this lab.
source hack/lab/lib.sh
lab_remote lab e2e "$@"
lab_env
run=TestLab
[ -n "${1:-}" ] && run="TestLab/^$1\$"
go -C thyra test -tags e2e ./e2e -run "$run" -v -count 1 -timeout 90m
