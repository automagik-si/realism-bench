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

# Test what the package brings, and its default.
unset REALISM_BENCH_TASKS_DIR REALISM_BENCH_SANDBOX REALISM_BENCH_SANDBOX_BIND REALISM_BENCH_BINARY_PATH
cd "$work"
echo '{"private": true}' >package.json
npm install --omit=optional --ignore-scripts --no-audit --no-fund \
  "$tarballs/realism-bench-$platform-$version.tgz" "$tarballs/realism-bench-$version.tgz"
rb="$work/node_modules/.bin/realism-bench"

if ! node -e 'const [a, b] = process.versions.node.split(".").map(Number); process.exit(a > 22 || (a === 22 && b >= 12) || (a === 20 && b >= 19) ? 0 : 1)'; then
  if "$rb" --version >out.txt 2>&1; then
    echo "it must not start with Node $(node --version)" >&2
    exit 1
  fi
  grep "the scenes need Node" out.txt
  exit
fi

reported="$("$rb" --version)"
echo "$platform: $reported"
[[ "$reported" == "realism-bench $version "* ]]
cmp node_modules/realism-bench/LICENSE "node_modules/realism-bench-$platform/LICENSE"
grep -q "github.com/BurntSushi/toml" "node_modules/realism-bench-$platform/THIRD_PARTY_NOTICES.txt"

# npm can leave the program of an older version in place. It must not be started.
native="node_modules/realism-bench-$platform"
cp -R "$native" native
sed -i.bak "s/\"version\": \"$version\"/\"version\": \"2.0.0\"/" "$native/package.json"
rm "$native/bin/realism-bench"
printf '#!/bin/sh\necho OLD PROGRAM\n' >"$native/bin/realism-bench"
chmod +x "$native/bin/realism-bench"
if "$rb" --version >out.txt 2>&1 || grep -q 'OLD PROGRAM' out.txt; then
  echo "it started the program of another version" >&2
  exit 1
fi
grep "is version 2.0.0" out.txt
rm -r "$native"
mv native "$native"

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
