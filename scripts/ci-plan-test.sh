#!/usr/bin/env bash
# Tests scripts/ci-plan.sh, and that the CI matrix names every shard of scripts/ci-go-test.sh.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
root="$PWD"
plan="$root/scripts/ci-plan.sh"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
failed=0

expect() { # <what> <want> <got>
  if [[ "$3" != "$2" ]]; then
    echo "::error::$1: got '$3', want '$2'"
    failed=1
  fi
}

expect "the matrix in ci.yml lists every shard" 1 \
  "$(grep -cF "shard: $(scripts/ci-go-test.sh --shards)" .github/workflows/ci.yml || true)"

# --- verdict ---
verdict() { # <what> <want> <checks> <plan> <go-test> <voicegate> <package>
  local got=green
  "$plan" verdict "$(jq -n --arg c "$3" --arg p "$4" --arg g "$5" --arg v "$6" --arg n "$7" \
    '{checks: {result: $c, outputs: {voicegate: $p}}, "go-test": {result: $g, outputs: {}}, voicegate: {result: $v, outputs: {}}, package: {result: $n, outputs: {}}}')" >/dev/null 2>&1 || got=red
  expect "$1" "$2" "$got"
}
verdict "all jobs ran" green success true success success success
verdict "voicegate skipped on purpose" green success false success skipped success
verdict "voicegate skipped, but it was needed" red success true success skipped success
verdict "voicegate skipped without a plan" red success "" success skipped success
verdict "voicegate failed" red success true success failure success
verdict "voicegate failed, though not needed" red success false success failure success
verdict "voicegate cancelled" red success false success cancelled success
verdict "checks failed, which skips voicegate" red failure false success skipped success
verdict "checks skipped" red skipped false success skipped success
verdict "tests skipped" red success false skipped skipped success
verdict "tests failed" red success false failure skipped success
verdict "tests cancelled" red success false cancelled skipped success
verdict "package skipped" red success false success skipped skipped
for needs in '{}' '' 'null' '{"voicegate":{"result":"skipped"}}' '{"checks":{"result":"success","outputs":{"voicegate":"false"}}}'; do
  expect "verdict on '$needs'" red "$("$plan" verdict "$needs" >/dev/null 2>&1 && echo green || echo red)"
done

# --- voicegate, in a small repository ---
export GIT_AUTHOR_NAME=ci GIT_AUTHOR_EMAIL=ci@example.com GIT_COMMITTER_NAME=ci GIT_COMMITTER_EMAIL=ci@example.com
export GIT_CONFIG_GLOBAL=/dev/null GITHUB_BASE_REF=dev
mkdir "$tmp/repo"
cd "$tmp/repo"
git init -q -b dev
add() { # <file>...: commit a change to each file
  local file
  for file in "$@"; do
    mkdir -p "$(dirname "$file")"
    echo "$RANDOM$RANDOM" >>"$file"
  done
  git add -A
  git commit -qm "change $*"
}
add README.md internal/voicegate/audio.go go.mod
merged() { # <file>...: merge a pull request that changes the files
  git switch -qC change dev
  add "$@"
  git switch -q dev
  git merge -q --no-ff --no-edit change
}
voicegate() { # <what> <want> <event> <before>
  expect "voicegate: $1" "$2" "$(GITHUB_EVENT_NAME="$3" BEFORE="$4" "$plan" voicegate 2>/dev/null)"
}
for file in internal/voicegate/audio.go cmd/voice-gate/main.go go.mod go.sum .github/workflows/ci.yml scripts/ci-go-test.sh "internal/voicegate/testdata/ü 1.txt"; do
  merged README.md "$file"
  voicegate "a pull request changes $file" true pull_request ""
  voicegate "a push changes $file" true push "$(git rev-parse 'HEAD^1')"
done
merged README.md internal/server/server.go internal/voicegate2.go docs/go.mod
voicegate "a pull request changes other files" false pull_request ""
GITHUB_BASE_REF=feature voicegate "a pull request into another branch" true pull_request ""
GITHUB_BASE_REF="" voicegate "a pull request without a base" true pull_request ""
voicegate "a push changes other files" false push "$(git rev-parse 'HEAD^1')"
voicegate "a push of several merges" true push "$(git rev-parse 'HEAD~2')"
voicegate "a push of a new branch" true push 0000000000000000000000000000000000000000
voicegate "the weekly run" true schedule ""
voicegate "a run by hand" true workflow_dispatch ""
voicegate "no event" true "" ""
git clone -q --depth 1 "file://$PWD" "$tmp/shallow"
expect "voicegate: no history" true "$(cd "$tmp/shallow" && GITHUB_EVENT_NAME=pull_request "$plan" voicegate 2>/dev/null)"

[[ "$failed" -eq 0 ]] && echo "The decisions of CI are right."
exit "$failed"
