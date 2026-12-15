#!/usr/bin/env bash
# Moves one upstream pin to a newer vX.Y.Z release tag, skipping prereleases. Prints the new tag
# when it changed the pin, and nothing when the pin is already there.
#
#   hack/bump-upstream.sh freehand   # ARG FREEHAND_COMMIT in the Dockerfile, to the newest release
#   hack/bump-upstream.sh kagent     # github.com/kagent-dev/kagent/go in go.mod and the docs'
#                                    # version, to the newest patch in the pinned minor
set -euo pipefail
cd "$(dirname "$0")/.."

# kagent tags the repository, not its go/ module, so Go sees only commits. ls-remote maps tags
# to commits; an annotated tag's commit is on its peeled ^{} line. Prints "<tag> <commit>" lines
# in version order.
tags_of() {
  git ls-remote --tags "$1" | awk '{
    ref = $2; sub("^refs/tags/", "", ref); peeled = sub(/\^\{\}$/, "", ref)
    if (ref ~ /^v[0-9]+\.[0-9]+\.[0-9]+$/ && (peeled || !(ref in commit))) commit[ref] = $1
  } END { for (ref in commit) print ref, commit[ref] }' | sort -V
}

newest() {
  local release
  release=$(tail -1)
  [ -n "$release" ] || { echo "no matching vX.Y.Z tags" >&2; exit 1; }
  echo "$release"
}

case "${1:-}" in
freehand)
  read -r tag commit < <(tags_of https://github.com/microsoft/FreeHand | newest)
  [ "$(sed -n 's/^ARG FREEHAND_COMMIT=//p' Dockerfile)" = "$commit" ] && exit 0
  COMMIT=$commit perl -pi -e 's/^ARG FREEHAND_COMMIT=.*/ARG FREEHAND_COMMIT=$ENV{COMMIT}/' Dockerfile
  ;;
kagent)
  repo=https://github.com/kagent-dev/kagent
  mod=github.com/kagent-dev/kagent/go
  tags=$(tags_of "$repo")
  current=$(go list -m -f '{{.Version}}' "$mod")
  old=$(awk -v c="${current##*-}" 'index($2, c) == 1 { print $1; exit }' <<<"$tags")
  [ -n "$old" ] || { echo "$mod $current is not a kagent release; pin one by hand" >&2; exit 1; }
  # A new minor can change the harness contract and needs a matching cluster, so move it by hand.
  read -r tag commit < <(awk -v minor="${old%.*}." 'index($1, minor) == 1' <<<"$tags" | newest)
  [ "$tag" = "$old" ] && exit 0
  go get "$mod@$commit" >&2
  go mod tidy
  OLD=${old#v} NEW=${tag#v} perl -pi -e '
    s/\bkagent \Q$ENV{OLD}\E\b/kagent $ENV{NEW}/g;
    s/`v\Q$ENV{OLD}\E` commit/`v$ENV{NEW}` commit/g;
    s/kagent: \{version: "\Q$ENV{OLD}\E"\}/kagent: {version: "$ENV{NEW}"}/g;
  ' README.md hack/local-cluster/README.md
  ;;
*)
  echo "usage: $0 freehand|kagent" >&2
  exit 2
  ;;
esac
echo "$tag"
