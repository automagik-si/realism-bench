#!/usr/bin/env bash
# Installs the packages of scripts/build-npm.sh --pack on this machine and tries them. npm finds them in a
# stand-in for its registry (scripts/npm-stand-in.js), so it chooses the program itself, as it does for a user.
# usage: scripts/try-npm.sh <folder with the .tgz files>
#
# On Linux it also starts a run with a test agent and checks that the sandbox hides the home folder. It
# changes no setting of the system, so it fails where `bwrap` does not work.
set -euo pipefail

tarballs="$(cd "${1:?usage: try-npm.sh <folder with the .tgz files>}" && pwd)"
scripts="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
version="$(node "$scripts/check-npm-tarballs.js" "$tarballs")"
platform="$(node -p 'process.platform + "-" + process.arch')"
work="$(mktemp -d)"
secret="$(mktemp "$HOME/.try-npm.XXXXXX")"
trap 'kill "${stand_in:-}" 2>/dev/null || true; rm -rf "$work" "$secret" "$secret.new"' EXIT

# Test what the package brings, and its default.
unset REALISM_BENCH_TASKS_DIR REALISM_BENCH_SANDBOX REALISM_BENCH_SANDBOX_BIND REALISM_BENCH_BINARY_PATH
cd "$work"
node "$scripts/npm-stand-in.js" "$tarballs" "$work/address" &
stand_in=$!
for _ in 1 2 3 4 5 6 7 8 9 10; do [[ -s address ]] || sleep 1; done
export npm_config_registry npm_config_cache="$work/cache" npm_config_audit=false npm_config_fund=false npm_config_update_notifier=false
npm_config_registry="$(cat address)"
unset npm_config_omit npm_config_include npm_config_optional

project() { mkdir "$work/$1" && cd "$work/$1" && echo '{"private": true}' >package.json; }
rb=node_modules/.bin/realism-bench
package="realism-bench-$platform"
starts() { # <version> <command...>: the command must start the program of this version
  local want="$1" out
  shift
  out="$("$@" --version)"
  echo "$out"
  [[ "$out" == "realism-bench $want "* ]] || { echo "it should be $want" >&2; exit 1; }
}
refuses() { # <reason>: nothing may start
  if "$rb" --version >out.txt 2>&1; then cat out.txt; echo "it must not start" >&2; exit 1; fi
  if grep '^realism-bench [0-9]' out.txt; then echo "it started a program" >&2; exit 1; fi
  grep "$1" out.txt
}

echo "== A new project"
project new
npm install --ignore-scripts "realism-bench@$version"

if ! node -e 'const [a, b] = process.versions.node.split(".").map(Number); process.exit(a > 22 || (a === 22 && b >= 12) || (a === 20 && b >= 19) ? 0 : 1)'; then
  refuses "the scenes need Node"
  exit
fi

starts "$version" "$rb"
[[ "$(ls -d node_modules/realism-bench-*)" == "node_modules/$package" ]] # only the program for this system
cmp node_modules/realism-bench/LICENSE "node_modules/$package/LICENSE"
notices="node_modules/$package/THIRD_PARTY_NOTICES.txt"
for text in github.com/BurntSushi/toml "UNICODE LICENSE V3" "Meta Platforms" "VoidZero Inc. and Vite contributors" "The Fredoka Project Authors"; do
  grep -q "$text" "$notices" || { echo "the notices miss: $text" >&2; exit 1; }
done

echo "== Without installing"
cd "$work"
starts "$version" npx --yes "realism-bench@$version"

echo "== From 2.0.0, and back"
project upgrade
npm install --ignore-scripts --save-exact realism-bench@2.0.0
starts 2.0.0 "$rb"
npm install --ignore-scripts "realism-bench@$version"
starts "$version" "$rb"
npm install --ignore-scripts --save-exact realism-bench@2.0.0
starts 2.0.0 "$rb"

# npm can leave the program of another version in place, here because the project names it itself.
echo "== An old program that the project names itself"
project stale
npm install --ignore-scripts --save-exact realism-bench@2.0.0 "$package@2.0.0"
npm install --ignore-scripts --save-exact --omit=optional "realism-bench@$version"
refuses "is version 2.0.0"
again="npm install --include=optional --save-exact realism-bench@$version"
grep -qF "$again" out.txt
$again --ignore-scripts
starts "$version" "$rb"
own="node_modules/realism-bench/node_modules/$package"
rm "$own/bin/realism-bench" # an incomplete copy, with the whole old one beside it
refuses "the program is missing"
rm -r "$own"
$again --ignore-scripts
starts "$version" "$rb"
npm uninstall --ignore-scripts "$package" # as docs/upgrade-from-2.0.0.md says
npm install --ignore-scripts --include=optional --save-exact realism-bench@2.0.0
starts 2.0.0 "$rb"

echo "== No program at all"
project none
npm install --ignore-scripts --omit=optional "realism-bench@$version"
refuses "is not installed"
$again --ignore-scripts
starts "$version" "$rb"
[[ "$(node -p 'Object.keys(require("./package.json").dependencies).join()')" == realism-bench ]] # fits every system

echo "== Work with it"
cd "$work/new"
# The scenes build with this Node.
cp -R node_modules/realism-bench/tasks/_starter-scene scene
(cd scene && npm ci --ignore-scripts --no-audit --no-fund && npm run build)
test -s scene/dist/index.html

cat >agent.sh <<'AGENT'
#!/bin/sh
if [ -e "$SECRET" ]; then echo visible; else echo hidden; fi >home.txt
echo x >"$SECRET.new" || true
AGENT
chmod +x agent.sh
export REALISM_BENCH_HOME="$work/store" SECRET="$secret"
"$rb" run r-rain-window --suite 2.0 --harness custom --cmd "$PWD/agent.sh {prompt_file}" --model try/none \
  --headless --no-eval --no-submit 2>&1 | tee run.log
saw="$(find "$REALISM_BENCH_HOME/runs" -name home.txt -exec cat {} +)"
left=no
[[ ! -e "$secret.new" ]] || left=yes
echo "$platform: the home folder is $saw for the agent, and its file there stays: $left"
if [[ "$platform" == linux-* ]]; then
  [[ "$saw $left" == "hidden no" ]]
else
  [[ "$saw" == visible ]] && grep -q "NOT sandboxed" run.log
fi
