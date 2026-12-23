#!/usr/bin/env bash
# The decisions of the CI workflows, tested by scripts/ci-plan-test.sh.
#
#   ci-plan.sh voicegate         print whether the voicegate jobs must run: true or false
#   ci-plan.sh tested            print whether HEAD has the content of a pull request that passed CI
#   ci-plan.sh verdict <needs>   fail unless every job succeeded (<needs>: the needs context as JSON)
#
# When the answer is not certain, more runs.
set -euo pipefail

case "${1:-}" in
voicegate)
  # Only cmd/voice-gate imports internal/voicegate, which imports no other package of the module, so
  # nothing else can break it. HEAD is a merge: of a pull request into its base, or on dev, where
  # BEFORE is the commit before the push.
  if [[ "${GITHUB_EVENT_NAME:-}" == "pull_request" ||
    ("${GITHUB_EVENT_NAME:-}" == "push" && "${BEFORE:-}" == "$(git rev-parse -q --verify 'HEAD^1')") ]] &&
    git rev-parse -q --verify 'HEAD^2' >/dev/null &&
    git diff --quiet 'HEAD^1' HEAD -- internal/voicegate cmd/voice-gate go.mod go.sum .github/workflows 'scripts/ci-*'; then
    echo false
  else
    echo true
  fi
  ;;
tested)
  # A pull request is tested as merged into dev. That was the content of HEAD only if the pull
  # request held all of dev already.
  if git merge-base --is-ancestor 'HEAD^1' 'HEAD^2' && git diff --quiet 'HEAD^2' HEAD &&
    passed="$(gh api --method GET "repos/$GITHUB_REPOSITORY/actions/workflows/ci.yml/runs" -f event=pull_request \
      -f status=success -f head_sha="$(git rev-parse 'HEAD^2')" --jq .total_count)" &&
    [[ "$passed" =~ ^[1-9][0-9]*$ ]]; then
    echo true
  else
    echo false
  fi
  ;;
verdict)
  jq -r 'to_entries[] | "\(.key): \(.value.result)"' <<<"$2"
  # Only the voicegate jobs may be skipped, and only when the plan says so.
  jq -e '. as $needs | has("checks") and all(to_entries[]; .value.result == "success" or
    (.key == "voicegate" and .value.result == "skipped" and $needs.checks.outputs.voicegate == "false"))' <<<"$2" >/dev/null
  ;;
*)
  echo "usage: ci-plan.sh voicegate | tested | verdict <needs>" >&2
  exit 2
  ;;
esac
