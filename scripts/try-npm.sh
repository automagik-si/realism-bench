#!/usr/bin/env bash
# Installs the packages of scripts/build-npm.sh --pack on this machine and tries them.
# usage: scripts/try-npm.sh <folder with the .tgz files>
#
# On Linux it also starts a run with a test agent and checks that the sandbox hides the home folder. It
# changes no setting of the system, so it fails where `bwrap` does not work.
set -euo pipefail

tarballs="$(cd "${1:?usage: try-npm.sh <folder with the .tgz files>}" && pwd)"
version="$(node -p "require('$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/npm/realism-bench/package.json').version")"
platform="$(node -p 'process.platform + "-" + process.arch')"
work="$(mktemp -d)"
secret="$(mktemp "$HOME/.try-npm.XXXXXX")"
trap 'rm -rf "$work" "$secret" "$secret.new"' EXIT

unset REALISM_BENCH_TASKS_DIR REALISM_BENCH_SANDBOX # test what the package brings, and its default
cd "$work"
echo '{"private": true}' >package.json
npm install --omit=optional --ignore-scripts --no-audit --no-fund \
  "$tarballs/realism-bench-$platform-$version.tgz" "$tarballs/realism-bench-$version.tgz"
rb="$work/node_modules/.bin/realism-bench"
reported="$("$rb" --version)"
echo "$platform: $reported"
[[ "$reported" == "realism-bench $version "* ]]
cmp node_modules/realism-bench/LICENSE "node_modules/realism-bench-$platform/LICENSE"

cat >agent.sh <<'AGENT'
#!/bin/sh
if [ -e "$SECRET" ]; then echo visible; else echo hidden; fi >home.txt
echo x >"$SECRET.new" || true
AGENT
chmod +x agent.sh
export REALISM_BENCH_HOME="$work/store" SECRET="$secret"
"$rb" run r-rain-window --suite 2.0 --harness custom --cmd "$work/agent.sh {prompt_file}" --model try/none \
  --headless --no-eval --no-submit 2>&1 | tee run.log
saw="$(find store/runs -name home.txt -exec cat {} +)"
left=no
[[ ! -e "$secret.new" ]] || left=yes
echo "$platform: the home folder is $saw for the agent, and its file there stays: $left"
if [[ "$platform" == linux-* ]]; then
  [[ "$saw $left" == "hidden no" ]]
else
  [[ "$saw" == visible ]] && grep -q "NOT sandboxed" run.log
fi
