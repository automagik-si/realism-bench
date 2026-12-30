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
own_file() { # the path that the last refusal named must start this version
  local file
  file="$(sed -n 's/.*start it like this: node "\(.*\)" --version$/\1/p' out.txt)"
  starts "$version" node "${file:?the message names no file}"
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
for text in github.com/BurntSushi/toml "UNICODE LICENSE V3" "Meta Platforms" "VoidZero Inc. and Vite contributors" "The Fredoka Project Authors" \
  "by Sun Microsystems" "The fiat-crypto Authors" "Alexei Boronine" "Nicholas Marriott" "The Snappy-Go Authors" \
  "isis agora lovecruft" "Thomas Pornin" "JSON Schema Specification Authors" "Academic Free License version 3.0"; do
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
again="npm install --include=dev --include=optional --save-exact realism-bench@$version"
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
npm install --ignore-scripts --include=dev --include=optional --save-exact realism-bench@2.0.0
starts 2.0.0 "$rb"

# With production settings npm leaves out what a project has for development. If the repair did that, the
# script of the project would start the 2.0.0 of the folder above.
echo "== For development, in a folder below 2.0.0"
project above
npm install --ignore-scripts --save-exact realism-bench@2.0.0
mkdir below && cd below
echo '{"private": true, "scripts": {"bench": "realism-bench"}}' >package.json
npm install --ignore-scripts --save-dev --save-exact --omit=optional "realism-bench@$version"
export NODE_ENV=production
refuses "is version 2.0.0"
$again --ignore-scripts
starts "$version" npm run --silent bench --
own_file # as the message says
npm install --ignore-scripts --include=dev --include=optional --save-exact realism-bench@2.0.0 # and back
starts 2.0.0 "$rb"
$again --ignore-scripts
starts "$version" npm run --silent bench --
unset NODE_ENV

# npx takes the copy on top of a project, whatever version it was asked for. What the page says must work.
echo "== Two versions in one project"
mkdir "$work/tools"
for pair in "2.0.0 $version" "$version 2.0.0"; do
  read -r top below <<<"$pair"
  echo "{\"name\": \"tools\", \"version\": \"1.0.0\", \"dependencies\": {\"realism-bench\": \"$below\"}}" >"$work/tools/package.json"
  (cd "$work" && npm pack --silent ./tools >/dev/null)
  project "two-$top"
  npm install --ignore-scripts --save-exact "realism-bench@$top" "$work/tools-1.0.0.tgz"
  starts "$top" "$rb"
  npm install --ignore-scripts --include=optional --prefix "$work/alone-$below" "realism-bench@$below"
  starts "$below" "$work/alone-$below/$rb"
  npm install --ignore-scripts --include=dev --include=optional --save-exact "realism-bench@$below"
  starts "$below" "$rb"
done

# Under another name, 2.0.0 can take the command that both share, here when npm ci makes it anew.
echo "== 2.0.0 under another name"
project alias
npm install --ignore-scripts --save-exact legacy@npm:realism-bench@2.0.0
npm install --ignore-scripts --omit=optional --save-exact "realism-bench@$version"
rm -rf "node_modules/$package"
if node node_modules/realism-bench/bin/realism-bench.js --version >out.txt 2>&1; then echo "it must not start" >&2; exit 1; fi
$again --ignore-scripts
own_file
npm ci --ignore-scripts
echo "the shared command starts: $("$rb" --version)"
own_file
npm install --ignore-scripts --include=optional --prefix "$work/alone" "realism-bench@$version"
starts "$version" "$work/alone/$rb"

echo "== npx without the program"
cd "$work"
if npm_config_omit=optional npm_config_cache="$work/cache2" npx --yes "realism-bench@$version" --version >out.txt 2>&1; then
  cat out.txt; echo "it must not start" >&2; exit 1
fi
grep -q "is not installed" out.txt
grep -qF -- "--prefix ~/realism-bench-$version" out.txt
if grep "save-exact" out.txt; then echo "this does not repair the copy of npx" >&2; exit 1; fi

echo "== No program at all"
project none
npm install --ignore-scripts --omit=optional "realism-bench@$version"
refuses "is not installed"
$again --ignore-scripts
starts "$version" "$rb"
[[ "$(node -p 'Object.keys(require("./package.json").dependencies).join()')" == realism-bench ]] # fits every system

echo "== Work with it"
cd "$work/new"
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
  [[ "$saw" == visible ]]
  grep -q "NOT sandboxed" run.log
fi

# The scene of this run builds with this Node, also if npm is set to leave out packages, and if one part of the
# settings is in a file and the other in the environment. Chrome's part is not the point here.
echo "include=peer" >npmrc
run="$(dirname "$(find "$REALISM_BENCH_HOME/runs" -name meta.json)")"
evaluate() { # <what npm leaves out> <command...>
  local omit="$1"
  shift
  npm_config_userconfig="$work/new/npmrc" npm_config_omit="$omit" "$@" eval --no-video --no-fps "$(basename "$run")" 2>&1 | tee eval.log || true
}
for omit in optional dev; do
  rm -rf "$run/workspace/node_modules" "$run/workspace/dist"
  evaluate "$omit" "$rb"
  [[ -s "$run/workspace/dist/index.html" ]]
done

# The start program of 2.0.0 can find this program in a folder above, and it does not look at Node.
echo "== Started by 2.0.0"
cd "$work"
mkdir -p new/old && cd new/old
echo '{"private": true}' >package.json
npm install --ignore-scripts --omit=optional --save-exact realism-bench@2.0.0
starts "$version" "$rb"
rm -rf "$run/workspace/node_modules" "$run/workspace/dist"
evaluate dev "$rb"
[[ -s "$run/workspace/dist/index.html" ]]

# Films must survive a Node that cannot build any scene.
echo "== With an old Node"
mkdir "$work/old-node"
printf '#!/bin/sh\necho v18.20.8\n' >"$work/old-node/node"
chmod +x "$work/old-node/node"
echo film >"$run/showcase.mp4"
PATH="$work/old-node:$PATH" evaluate dev "$work/new/node_modules/$package/bin/realism-bench"
grep -q "was not evaluated.*this computer has Node v18.20.8" eval.log
[[ "$(cat "$run/showcase.mp4")" == film ]]

# A scene that is broken itself gets its verdict, with new packages and with those it has.
fails() {
  for _ in new kept; do
    echo film >"$run/showcase.mp4"
    evaluate dev "$work/new/$rb"
    grep -q "FAIL (build=1," eval.log
    [[ ! -e "$run/showcase.mp4" ]]
  done
}
echo "== A scene that dropped a package it needs"
cp -R "$run/workspace" "$work/whole"
(
  cd "$run/workspace"
  npm uninstall --ignore-scripts three
  rm -rf node_modules
)
fails
[[ -d "$run/workspace/node_modules/vite" && ! -e "$run/workspace/node_modules/three" ]]
rm -rf "$run/workspace"
mv "$work/whole" "$run/workspace"
echo "== A broken scene"
echo "}" >>"$run/workspace/src/main.js"
rm -rf "$run/workspace/node_modules"
fails
