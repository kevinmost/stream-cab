#!/usr/bin/env bash
# Prints the diagnostic log of an arcade or cab, or a player's problem report, from the VPS. Run it with
# `mise run logs`, which describes the options and passes them in as usage_* variables.
set -euo pipefail

query=""
add() { # name, value
  [ -n "$2" ] || return 0
  # Percent-encoding also keeps the value from meaning anything to the shell on the VPS.
  query+="${query:+&}$1=$(jq -rn --arg v "$2" '$v | @uri')"
}
for name in report arcade cab at date window area; do
  var="usage_${name}"
  add "${name}" "${!var:-}"
done
if [ "${usage_errors:-false}" = "true" ]; then add errors 1; fi
if [ "${usage_json:-false}" = "true" ]; then add json 1; fi

url="http://ops/logs${query:+?${query}}"
if [ "${usage_local:-false}" = "true" ]; then
  exec curl -sS --fail-with-body --unix-socket "${DATA_DIR:-./data-server}/ops.sock" "${url}"
fi
HOST="${HUB_VPS_HOST:?Set HUB_VPS_HOST in fnox.toml or the environment}"
exec ssh -o BatchMode=yes -o StrictHostKeyChecking=yes "root@${HOST}" \
  "curl -sS --fail-with-body --unix-socket /var/lib/private/stream-cab/ops.sock '${url}'"
