#!/usr/bin/env bash
set -euo pipefail

check="$(cd "$(dirname "$0")" && pwd)/check.sh"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
failed=0

# expect NAME pass|hold|pending|usage STDIN ARGS...
expect() {
  local name=$1 want=$2 stdin=$3 got=0 result
  shift 3
  "$check" "$@" <<< "$stdin" > /dev/null 2>&1 || got=$?
  case $got in
    0) result=pass ;;
    64) result=usage ;;
    75) result=pending ;;
    *) result=hold ;;
  esac
  if [ "$result" = "$want" ]; then
    echo "ok   $name"
  else
    echo "FAIL $name: got $result (exit $got), want $want"
    failed=1
  fi
}

gomod() {
  local file=$tmp/$1
  printf "module example.com/app\n\ngo %s\n\nrequire (\n" "$2" > "$file"
  printf "\t%s\n" "${@:3}" >> "$file"
  echo ")" >> "$file"
}

gomod base.mod 1.26.11 "github.com/stretchr/testify v1.12.1" "github.com/golang/snappy v1.0.0" "golang.org/x/net v0.40.0 // indirect"
gomod named.mod 1.26.11 "github.com/stretchr/testify v1.12.2" "github.com/golang/snappy v1.0.0" "golang.org/x/net v0.40.0 // indirect"
gomod transitive.mod 1.26.11 "github.com/stretchr/testify v1.12.2" "github.com/golang/snappy v1.0.0" "golang.org/x/net v0.41.0 // indirect"
gomod added.mod 1.26.11 "github.com/stretchr/testify v1.12.2" "github.com/golang/snappy v1.0.0" "golang.org/x/net v0.40.0 // indirect" "golang.org/x/sys v0.30.0 // indirect"
gomod go-bump.mod 1.27 "github.com/stretchr/testify v1.12.2" "github.com/golang/snappy v1.0.0" "golang.org/x/net v0.40.0 // indirect"
cp "$tmp/named.mod" "$tmp/replace.mod"
echo 'replace github.com/golang/snappy => example.com/snappy v1.0.0' >> "$tmp/replace.mod"

built='{"memiavl/go.mod":"aaa","store/go.sum":"bbb","gone.txt":""}'

expect "module: allowed module auto-merges" pass "" module github.com/stretchr/testify
expect "module: compression codec needs review" hold "" module github.com/golang/snappy
expect "module: rocksdb binding needs review" hold "" module github.com/linxGnu/grocksdb
expect "module: db wrapper needs review" hold "" module github.com/cosmos/cosmos-db
expect "module: node config parser needs review" hold "" module github.com/spf13/cast
expect "module: unlisted module needs review" hold "" module github.com/klauspost/compress
expect "module: longer path of an allowed module needs review" hold "" module github.com/stretchr/testify/v2
expect "module: several modules need review" hold "" module "github.com/stretchr/testify, github.com/golang/snappy"
sed '/^AUTO_MERGE_MODULES=(/,/^)/c\
AUTO_MERGE_MODULES=()' "$check" > "$tmp/check-empty.sh"
if ! out=$(bash "$tmp/check-empty.sh" module github.com/stretchr/testify 2>&1) &&
  [[ $out == *"needs human review"* ]]; then
  echo "ok   module: empty allowlist holds everything"
else
  echo "FAIL module: empty allowlist"
  failed=1
fi

repo=$tmp/repo
git init -q "$repo"
printf 'a\n' > "$repo/keep"
printf 'b\n' > "$repo/gone"
git -C "$repo" add .
git -C "$repo" -c user.name=t -c user.email=t@t commit -qm base
printf 'c\n' > "$repo/keep"
printf 'd\n' > "$repo/with space"
rm "$repo/gone"
git -C "$repo" add -A
want=$(jq -nc --arg keep "$(git -C "$repo" rev-parse :keep)" --arg new "$(git -C "$repo" rev-parse ":with space")" \
  '{gone: "", keep: $keep, "with space": $new}')
got=$(git -C "$repo" diff --cached --raw -z --no-renames --no-abbrev | "$check" staged-files | jq -cS .)
if [ "$got" = "$(jq -cS . <<< "$want")" ]; then
  echo "ok   staged-files: added, modified and deleted paths"
else
  echo "FAIL staged-files: got $got, want $want"
  failed=1
fi
got=$("$check" staged-files < /dev/null)
if [ "$got" = "{}" ]; then
  echo "ok   staged-files: nothing staged"
else
  echo "FAIL staged-files: nothing staged gave $got"
  failed=1
fi

expect "base-version: matches" pass "" base-version github.com/stretchr/testify v1.12.1 "$tmp/base.mod"
expect "base-version: master moved on" hold "" base-version github.com/stretchr/testify v1.12.0 "$tmp/base.mod"
expect "base-version: indirect requirement" pass "" base-version golang.org/x/net v0.40.0 "$tmp/base.mod"
expect "base-version: unrequired module" hold "" base-version golang.org/x/sys v0.30.0 "$tmp/base.mod"
expect "base-version: empty version" hold "" base-version github.com/stretchr/testify "" "$tmp/base.mod"
expect "base-version: unreadable go.mod" hold "" base-version github.com/stretchr/testify v1.12.1 "$tmp/missing.mod"

expect "go-mod-scope: only the named module changes" pass "" go-mod-scope github.com/stretchr/testify "$tmp/base.mod" "$tmp/named.mod"
expect "go-mod-scope: no change" pass "" go-mod-scope github.com/stretchr/testify "$tmp/base.mod" "$tmp/base.mod"
expect "go-mod-scope: transitive bump" hold "" go-mod-scope github.com/stretchr/testify "$tmp/base.mod" "$tmp/transitive.mod"
expect "go-mod-scope: new requirement" hold "" go-mod-scope github.com/stretchr/testify "$tmp/base.mod" "$tmp/added.mod"
expect "go-mod-scope: go directive bump" hold "" go-mod-scope github.com/stretchr/testify "$tmp/base.mod" "$tmp/go-bump.mod"
expect "go-mod-scope: new replace" hold "" go-mod-scope github.com/stretchr/testify "$tmp/base.mod" "$tmp/replace.mod"
expect "go-mod-scope: unreadable go.mod" hold "" go-mod-scope github.com/stretchr/testify "$tmp/base.mod" "$tmp/missing.mod"

expect "go-files: built blobs" pass '{"files":[{"filename":"memiavl/go.mod","status":"modified","sha":"aaa"},{"filename":"gone.txt","status":"removed","sha":"old"}]}' go-files "$built"
expect "go-files: different blob" hold '{"files":[{"filename":"memiavl/go.mod","status":"modified","sha":"evil"}]}' go-files "$built"
expect "go-files: extra file" hold '{"files":[{"filename":"memiavl/db.go","status":"modified","sha":"ccc"}]}' go-files "$built"
expect "go-files: file kept that update-all deleted" hold '{"files":[{"filename":"gone.txt","status":"modified","sha":"old"}]}' go-files "$built"
expect "go-files: rename" hold '{"files":[{"filename":"memiavl/go.mod","previous_filename":"x.mod","status":"renamed","sha":"aaa"}]}' go-files "$built"
expect "go-files: malformed compare" hold 'not json' go-files "$built"
expect "go-files: empty compare" hold '' go-files "$built"

review_ok='{"app":{"slug":"github-actions"},"name":"dependency-review","status":"completed","conclusion":"success"}'
socket_ok='{"app":{"slug":"socket-security"},"name":"Socket Security: Pull Request Alerts","status":"completed","conclusion":"success"}'
socket_running='{"app":{"slug":"socket-security"},"name":"Socket Security: Pull Request Alerts","status":"in_progress","conclusion":null}'
socket_alerts='{"app":{"slug":"socket-security"},"name":"Socket Security: Pull Request Alerts","status":"completed","conclusion":"failure"}'
review_spoofed='{"app":{"slug":"other-app"},"name":"dependency-review","status":"completed","conclusion":"success"}'
review_neutral='{"app":{"slug":"github-actions"},"name":"dependency-review","status":"completed","conclusion":"neutral"}'
expect "scans: both passed" pass "{\"check_runs\":[$review_ok]} {\"check_runs\":[$socket_ok]}" scans
expect "scans: one still running" pending "{\"check_runs\":[$review_ok,$socket_running]}" scans
expect "scans: one not started" pending "{\"check_runs\":[$review_ok]}" scans
expect "scans: no check runs" pending '{"check_runs":[]}' scans
expect "scans: empty response" hold "" scans
expect "scans: alerts" hold "{\"check_runs\":[$review_ok,$socket_alerts]}" scans
expect "scans: failure while another runs" hold "{\"check_runs\":[$review_neutral,$socket_running]}" scans
expect "scans: same name from another app" pending "{\"check_runs\":[$review_spoofed,$socket_ok]}" scans
expect "scans: one of two runs failed" hold "{\"check_runs\":[$review_ok,$socket_ok,$socket_alerts]}" scans
expect "scans: malformed check runs" hold "not json" scans
expect "scans: extra argument" usage "" scans x

expect "unknown subcommand" usage "" usage
expect "missing argument" usage "" go-files

exit "$failed"
