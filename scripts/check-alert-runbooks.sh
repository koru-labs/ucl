#!/usr/bin/env bash
#
# Checks that the JSON-RPC alert rules and their runbook have not drifted apart:
# every alert must carry a runbook_url, that URL's anchor must match the alert
# name, and the runbook must have a heading with that name. Run from the
# repository root, or through `make check-alerts`.

set -euo pipefail

rules="observability/alerts/ucl-jsonrpc.rules.yml"
runbook="docs/docs/operate/rpc-alerting.md"

for f in "$rules" "$runbook"; do
  if [[ ! -f "$f" ]]; then
    echo "check-alert-runbooks: $f not found; run this from the repository root" >&2
    exit 1
  fi
done

alerts=$(sed -n 's/^ *- alert: *//p' "$rules")
urls=$(sed -n 's|^ *runbook_url: *||p' "$rules")

if [[ -z "$alerts" ]]; then
  echo "check-alert-runbooks: no alerts found in $rules" >&2
  exit 1
fi

alert_count=$(grep -c . <<<"$alerts")
url_count=$(grep -c . <<<"$urls")

if [[ "$alert_count" -ne "$url_count" ]]; then
  echo "check-alert-runbooks: $alert_count alerts but $url_count runbook_url annotations" >&2
  exit 1
fi

status=0

while read -r alert; do
  anchor=$(tr '[:upper:]' '[:lower:]' <<<"$alert")

  if ! grep -qF "#${anchor}" <<<"$urls"; then
    echo "check-alert-runbooks: $alert has no runbook_url ending in #${anchor}" >&2
    status=1
  fi

  if ! grep -qE "^#+ +${alert}\$" "$runbook"; then
    echo "check-alert-runbooks: $alert has no section in $runbook" >&2
    status=1
  fi
done <<<"$alerts"

if [[ "$status" -eq 0 ]]; then
  echo "check-alert-runbooks: ${alert_count} alerts documented"
fi

exit "$status"
