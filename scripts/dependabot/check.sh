#!/usr/bin/env bash
# Checks that decide whether a Dependabot PR may merge without human review.
# Every subcommand exits 0 only when the PR may auto-merge, so any error holds it.
set -euo pipefail

# Modules only test code calls; testify also links into binaries through versiondb/backend_test_utils.go,
# accepted as the exception. Any other module can reach the app hash or the on-disk state memiavl and
# versiondb write, even indirectly through the SDK, so it waits for a human.
AUTO_MERGE_MODULES=(
  github.com/stretchr/testify
)

# Checks that must pass on the PR head before a Go update is approved, as APP_SLUG/CHECK_NAME.
SCAN_CHECKS=(
  "github-actions/dependency-review"
  "socket-security/Socket Security: Pull Request Alerts"
)

usage() {
  cat >&2 <<'EOF'
usage: check.sh module NAME
       check.sh staged-files < GIT_DIFF_RAW_Z
       check.sh base-version NAME VERSION GO_MOD
       check.sh go-mod-scope NAME OLD_GO_MOD NEW_GO_MOD
       check.sh go-files EXPECTED_JSON < COMPARE_JSON
       check.sh scans < CHECK_RUNS_PAGES
EOF
  exit 64
}

# NAME is exactly one module that may auto-merge.
module() {
  local allowed
  # Guarded so an emptied list still works under set -u on bash 3.2.
  for allowed in ${AUTO_MERGE_MODULES[@]+"${AUTO_MERGE_MODULES[@]}"}; do
    [ "$1" = "$allowed" ] && return
  done
  echo "$1 needs human review" >&2
  return 1
}

# Maps each path in `git diff --cached --raw -z --no-renames --no-abbrev` (stdin) to its new blob,
# "" when deleted.
staged-files() {
  jq -Rsc 'split("\u0000") | .[:-1] | [range(0; length; 2) as $i |
    {key: .[$i + 1], value: (.[$i] | split(" ")[3] | if test("^0+$") then "" else . end)}] | from_entries'
}

# GO_MOD requires NAME at exactly VERSION.
base-version() {
  local have
  have=$(go mod edit -json "$3" | jq -r --arg name "$1" '.Require[]? | select(.Path == $name) | .Version')
  if [ "$have" != "$2" ]; then
    echo "$3 has $1 ${have:-unrequired}, not $2; wait for Dependabot's rebase" >&2
    return 1
  fi
}

# The new go.mod differs from the old one only in NAME's require line.
go-mod-scope() {
  local old new
  old=$(go mod edit -json "$2")
  new=$(go mod edit -json "$3")
  # Through stdin, not argv, which caps one argument at 128 KiB.
  printf '%s\n%s\n' "$old" "$new" | jq -es --arg name "$1" '
    def others: del(.Require[]? | select(.Path == $name));
    (.[0] | others) == (.[1] | others)' > /dev/null || {
    echo "$3 changes more than $1" >&2
    return 1
  }
}

# Every file in the compare result (stdin) has the blob update-all built ("" when it deleted it).
# EXPECTED_JSON maps each path to that blob.
go-files() {
  local unexpected
  unexpected=$(jq -rn --argjson want "$1" 'input | .files[] |
    select(.previous_filename != null or
      $want[.filename] != (if .status == "removed" then "" else .sha end)) | .filename')
  if [ -n "$unexpected" ]; then
    echo "files update-all did not build: $unexpected" >&2
    return 1
  fi
}

# Every SCAN_CHECKS check in the check-runs pages (stdin) succeeded. Exits 75 (EX_TEMPFAIL), meaning
# retry later, while any is missing or running and none has failed.
scans() {
  local result
  result=$(jq -rs 'if length == 0 then error("no check-runs pages") else . end |
    [.[].check_runs[]] as $runs | $ARGS.positional[] |
    index("/") as $i | .[:$i] as $app | .[$i + 1:] as $name |
    [$runs[] | select(.app.slug == $app and .name == $name)] as $got |
    if any($got[]; .status == "completed" and .conclusion != "success") then "failed: \($name)"
    elif ($got | length) == 0 or any($got[]; .status != "completed") then "pending: \($name)"
    else empty end' --args "${SCAN_CHECKS[@]}")
  [ -z "$result" ] && return
  echo "$result" >&2
  if grep -q '^failed' <<< "$result"; then
    return 1
  fi
  return 75
}

case "${1:-}" in
  module) [ $# = 2 ] || usage ;;
  staged-files) [ $# = 1 ] || usage ;;
  base-version | go-mod-scope) [ $# = 4 ] || usage ;;
  go-files) [ $# = 2 ] || usage ;;
  scans) [ $# = 1 ] || usage ;;
  *) usage ;;
esac
"$@"
