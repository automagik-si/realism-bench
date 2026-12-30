#!/usr/bin/env bash
# Tries scripts/publish-npm.sh with a stand-in for the npm command: nothing leaves this machine.
# usage: scripts/publish-npm-test.sh <folder with the .tgz files and their SHA256SUMS>
set -euo pipefail

tarballs="$(cd "${1:?usage: publish-npm-test.sh <folder with the .tgz files>}" && pwd)"
publish="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/publish-npm.sh"
version="$(basename "$(ls "$tarballs"/realism-bench-[0-9]*.tgz)" .tgz)"
version="${version#realism-bench-}"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
export STATE="$work/state" PUBLISH_NPM_PAUSE=0
p="$work/packages"

mkdir "$work/bin"
cat >"$work/bin/npm" <<'NPM'
#!/usr/bin/env bash
case "$1" in
whoami)
  [[ ! -e "$STATE/no-login" ]] || { echo "npm error code E401" >&2; exit 1; }
  echo tester
  ;;
config) echo "a stand-in" ;;
view)
  # One question that gets no answer, once this many packages are there.
  if [[ "$2 $3" == "realism-bench dist-tags.latest" && "$(cat "$STATE/silent-after" 2>/dev/null)" == "$(wc -l <"$STATE/uploads")" ]]; then
    [[ -e "$STATE/silent-always" ]] || rm "$STATE/silent-after"
    echo "npm error code E503" >&2
    exit 1
  fi
  # As npm does: without a connection, an answer in the cache is good enough.
  cache="$STATE/cache"
  [[ " $* " != *" --cache "* ]] || cache="${*##*--cache }"
  if [[ -e "$STATE/down" ]]; then
    cat "$cache/$2" 2>/dev/null || { echo "npm error code E503" >&2; exit 1; }
    exit
  fi
  [[ -e "$STATE/npm/$2" ]] || { echo "npm error code E404" >&2; exit 1; }
  mkdir -p "$cache"
  tee "$cache/$2" <"$STATE/npm/$2"
  ;;
publish)
  file="$(basename "$2" .tgz)"
  echo "${file%-*}" >>"$STATE/uploads"
  [[ " $* " == *" --dry-run "* ]] || echo "sha512-$(openssl dgst -sha512 -binary "$2" | base64 -w0)" >"$STATE/npm/${file%-*}@${file##*-}"
  [[ " $* " == *" --dry-run "* || -e "$STATE/other-tag" ]] || echo "${file##*-}" >"$STATE/npm/${file%-*}"
  # Somebody else publishes a newer version, once this many packages are there.
  [[ "$(cat "$STATE/newer-after" 2>/dev/null)" != "$(wc -l <"$STATE/uploads")" ]] || echo 10.0.0 >"$STATE/npm/$(cat "$STATE/newer-name" 2>/dev/null || echo realism-bench)"
  ;;
esac
NPM
chmod +x "$work/bin/npm"
export PATH="$work/bin:$PATH"

fresh() {
  rm -rf "$p" "$STATE"
  mkdir -p "$STATE/npm"
  for name in realism-bench{,-linux-x64,-linux-arm64,-darwin-arm64,-darwin-x64}; do
    echo 2.0.0 >"$STATE/npm/$name" # what npm gives without a version
  done
  : >"$STATE/uploads"
  cp -R "$tarballs" "$p"
}
advice="npm dist-tag add"
says() { grep -q "$1" "$work/out" || { echo "FAILED: it does not say: $1"; cat "$work/out"; failed=1; }; }
silent() { ! grep -q "$1" "$work/out" || { echo "FAILED: it says: $1"; cat "$work/out"; failed=1; }; }
sums() { (cd "$p" && sha256sum -- *.tgz >SHA256SUMS); }
failed=0
expect() { # <what> <works|stops> <uploads> [arguments]
  local what="$1" want="$2" uploads="$3" got=works
  shift 3
  "$publish" "$p" "$@" >"$work/out" 2>&1 || got=stops
  if [[ "$got" == "$want" && "$(wc -l <"$STATE/uploads")" -eq "$uploads" ]]; then
    echo "ok: $what"
  else
    echo "FAILED: $what: it $got after $(wc -l <"$STATE/uploads") uploads"
    cat "$work/out"
    failed=1
  fi
}

fresh
expect "the tested packages" works 5
[[ "$(tail -n 1 "$STATE/uploads")" == realism-bench ]] || { echo "FAILED: the main package must come last"; failed=1; }
: >"$STATE/uploads"
expect "a second time" works 0
fresh
expect "a trial" works 5 --dry-run
fresh
echo 10.0.0 >"$STATE/npm/realism-bench"
expect "npm already gives a newer version" stops 0
fresh
touch "$STATE/other-tag"
expect "people still get the old version afterwards" stops 5
says "$advice"
: >"$STATE/uploads"
expect "a second time, and people still get the old version" stops 0

fresh
echo 10.0.0 >"$STATE/npm/realism-bench"
echo 0 >"$STATE/silent-after"
expect "the first question gets no answer, and npm has a newer version" stops 0
fresh
echo 10.0.0 >"$STATE/npm/realism-bench-darwin-x64"
expect "npm already gives a newer version of one program" stops 0
fresh
echo 1 >"$STATE/newer-after"
echo realism-bench-darwin-x64 >"$STATE/newer-name"
expect "a newer version of one program appears before its turn" stops 3
fresh
echo "$version-rc.1" >"$STATE/npm/realism-bench"
expect "people get a trial version now" stops 0
fresh
echo 1.10.10 >"$STATE/npm/realism-bench"
expect "an older version with larger numbers" works 5
fresh
echo 10.0.0 >"$STATE/npm/realism-bench"
printf '#!/bin/sh\nexit 2\n' >"$work/bin/sort"
chmod +x "$work/bin/sort"
expect "a newer version, and sort does not work" stops 0
rm "$work/bin/sort"
fresh
echo something >"$STATE/npm/realism-bench"
expect "the answer is no version" stops 0
fresh
rm "$STATE/npm/realism-bench"
expect "npm does not know the package" stops 0
fresh
echo 4 >"$STATE/newer-after"
expect "a newer version appears before the main package" stops 4
fresh
echo 4 >"$STATE/silent-after"
expect "no answer right before the main package" stops 4
fresh
echo 5 >"$STATE/newer-after"
expect "a newer version appears after the main package" stops 5
silent "$advice"
fresh
echo 5 >"$STATE/silent-after"
expect "one question afterwards gets no answer" works 5
fresh
echo 5 >"$STATE/silent-after"
touch "$STATE/silent-always"
expect "npm never says what people get afterwards" stops 5
silent "$advice"

fresh
echo x >>"$p/realism-bench-$version.tgz"
expect "a changed package" stops 0
fresh
mv "$p/realism-bench-linux-x64-$version.tgz" "$p/realism-bench-linux-x64-${version//./_}.tgz"
sums
echo x >"$p/realism-bench-linux-x64-$version.tgz"
expect "a package with a similar name in the list" stops 0
fresh
grep linux-x64 "$p/SHA256SUMS" >"$work/line"
sed -i "/realism-bench-$version/d" "$p/SHA256SUMS"
cat "$work/line" >>"$p/SHA256SUMS"
expect "a package named twice, the main one not at all" stops 0
fresh
rm "$p"/*darwin-x64*
sums
expect "a missing package" stops 0
fresh
cp "$p/realism-bench-linux-arm64-$version.tgz" "$p/realism-bench-linux-x64-$version.tgz"
sums
expect "the program of another system" stops 0
fresh
mkdir "$work/main"
tar -xzf "$p/realism-bench-$version.tgz" -C "$work/main"
sed -i "s/linux-x64\": \"$version\"/linux-x64\": \"2.0.0\"/" "$work/main/package/package.json"
tar -czf "$p/realism-bench-$version.tgz" -C "$work/main" package
sums
expect "a main package that asks for an old program" stops 0

fresh
touch "$STATE/no-login"
expect "nobody is logged in" stops 0
fresh
touch "$STATE/down"
expect "npm does not answer" stops 0
fresh
expect "the first time" works 5
: >"$STATE/uploads"
touch "$STATE/down"
expect "npm does not answer after an upload" stops 0
fresh
: >"$STATE/npm/realism-bench@$version"
expect "npm has the version and gives no checksum" stops 0
fresh
echo sha512-other >"$STATE/npm/realism-bench@$version"
expect "npm has the version with other content" stops 0
exit "$failed"
