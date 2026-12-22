#!/usr/bin/env bash
# Runs one shard of the Go test suite under the race detector and reports every skipped test.
#
#   scripts/ci-go-test.sh --shards    print the shard names as a JSON array (the CI matrix)
#   scripts/ci-go-test.sh <shard>     test that shard; the raw event log goes to go-test.json
#
# A slow package gets its own shard. "rest" is every other package in the module, so a new
# package is tested without editing this file.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."

DEDICATED=(internal/voicegate internal/harness internal/runner internal/server internal/eval)

if [[ "${1:-}" == "--shards" ]]; then
  jq -cn '$ARGS.positional' --args "${DEDICATED[@]}" rest
  exit 0
fi

shard="${1:?usage: ci-go-test.sh --shards | <shard>}"
if [[ "$shard" == "rest" ]]; then
  all="$(go list ./...)"
  module="$(go list -m)"
  packages="$(grep -vxFf <(printf "$module/%s\n" "${DEDICATED[@]}") <<<"$all")"
else
  packages="./$shard"
fi

log=go-test.json
status=0
# Package results stream while the run is in progress; details follow at the end.
# shellcheck disable=SC2086 # one word per package
go test -race -count=1 -timeout "${GO_TEST_TIMEOUT:-40m}" -json $packages | tee "$log" |
  jq -Rr --unbuffered 'fromjson? | select(.Test == null and (.Action | IN("pass", "fail", "skip")))
    | "\(.Action)\t\(.Package)\t\(.Elapsed // 0)s"' || status=$?

if [[ "$status" -ne 0 ]]; then
  echo
  echo "==> Output of failed builds and tests"
  # A test that hung or crashed the process has no result of its own, so show every test of a
  # failed package that neither passed nor was skipped.
  jq -Rnj '[inputs | fromjson?] as $events
    | (reduce ($events[] | select(.Action == "fail" and .Test == null)) as $e ({}; .[$e.Package] = true)) as $failed
    | (reduce ($events[] | select(.Test != null and (.Action | IN("pass", "skip")))) as $e
        ({}; .["\($e.Package) \($e.Test)"] = true)) as $fine
    | $events[]
    | select(.Action == "build-output"
        or (.Action == "output" and $failed[.Package] and ($fine["\(.Package) \(.Test)"] | not)))
    | .Output' "$log"
fi

skipped="$(jq -Rnr '[inputs | fromjson? | select(.Test != null)] as $events
  | (reduce ($events[] | select(.Action == "output" and (.Output | test("^\\s+\\S+\\.go:\\d+: ")))) as $e
      ({}; .["\($e.Package) \($e.Test)"] += ($e.Output | gsub("^\\s+|\\s+$"; "")))) as $why
  | $events[] | select(.Action == "skip")
  | "- \(.Package | sub("^.*/v2/"; "")) \(.Test): \($why["\(.Package) \(.Test)"] // "no reason given")"' "$log")"
{
  echo
  echo "### Skipped tests in $shard: $(grep -c . <<<"$skipped" || true)"
  echo "${skipped:-none}"
} | tee -a "${GITHUB_STEP_SUMMARY:-/dev/null}"

exit "$status"
