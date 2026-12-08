#!/usr/bin/env bash
# Runs govulncheck and fails on any vulnerable function the adapter calls. An advisory listed in
# hack/govulncheck-allow.txt passes only while the adapter reaches it through package init, so a
# real call into the vulnerable code still fails.
set -euo pipefail
cd "$(dirname "$0")/.."
allowed=$(sed -e 's/#.*//' -e '/^[[:space:]]*$/d' hack/govulncheck-allow.txt | jq -Rn '[inputs | gsub("\\s"; "")]')
go run golang.org/x/vuln/cmd/govulncheck@v1.9.0 -format json ./... |
  jq -r --argjson allowed "$allowed" '
    select(.finding.trace[0].function != null) | .finding
    | select((.osv | IN($allowed[])) and .trace[0].function == "init" | not)
    | "\(.osv) \(.trace[0].package).\(.trace[0].function)"' |
  sort -u | {
    if read -r first; then
      { echo "$first"; cat; } | sed 's/^/reachable vulnerability: /'
      exit 1
    fi
  }
