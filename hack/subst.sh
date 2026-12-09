#!/usr/bin/env bash
# Replace ${VAR} with $VAR's value for an explicit list of variables, and fail if any is
# unset or empty. Talos's own ${uuid}-style placeholders are left alone.
#   hack/subst.sh <in> <out> VAR...
set -euo pipefail
in=$1 out=$2
shift 2
for v in "$@"; do
  if [ -z "${!v:-}" ]; then
    echo "subst: $v is not set" >&2
    exit 1
  fi
done
SUBST_VARS="$*" perl -pe '
  BEGIN { %ok = map { $_ => 1 } split / /, $ENV{SUBST_VARS} }
  s/\$\{([A-Z0-9_]+)\}/$ok{$1} ? $ENV{$1} : $&/ge
' "$in" > "$out"
