#!/usr/bin/env bash
# Publishes the packages that were tested, byte for byte. It builds nothing.
# usage: scripts/publish-npm.sh <folder with the .tgz files and their SHA256SUMS> [--dry-run] [--otp=123456]
#
# Everything is checked before the first upload, on a copy that nobody else changes. The programs go first. The
# main package follows only when npm has all four with the tested content.
set -euo pipefail

usage() { sed -n '3p' "$0" | cut -c3- >&2; exit 2; }
folder=""
dry=0
args=(--access public)
for arg in "$@"; do
  case "$arg" in
    --dry-run) dry=1; args+=(--dry-run) ;;
    --otp=*) args+=("$arg") ;;
    -*) usage ;;
    *) [[ -z "$folder" ]] || usage; folder="$arg" ;;
  esac
done
[[ -n "$folder" ]] || usage

scripts="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
mkdir "$work/packages"
cp "$folder"/*.tgz "$folder/SHA256SUMS" "$work/packages/"
version="$(node "$scripts/check-npm-tarballs.js" "$work/packages")"
cd "$work/packages"

integrity() { node -e 'console.log("sha512-" + require("crypto").createHash("sha512").update(require("fs").readFileSync(process.argv[1])).digest("base64"))' "$1"; }

# Each question gets an empty cache: npm answers from an old one when it cannot reach the registry.
ask() { npm view "$1" "$2" --cache "$(mktemp -d "$work/cache.XXXXXX")"; }

# Prints what npm has of this version, or nothing if npm says that it has none. Any other answer is an error.
on_npm() {
  local answer
  if answer="$(ask "$1@$version" dist.integrity 2>"$work/error")"; then
    [[ "$answer" == sha512-* ]] || { echo "npm gives no checksum for $1@$version: ${answer:-nothing}" >&2; return 1; }
    echo "$answer"
  elif ! grep -q 'code E404' "$work/error"; then
    cat "$work/error" >&2
    return 1
  fi
}

if [[ "$dry" -eq 0 ]]; then
  who="$(npm whoami)"
  [[ -n "$who" ]] || { echo "npm does not say who is logged in. Nothing was published." >&2; exit 1; }
  # An unknown newest version is no newer one: the package may be new, and every package is asked for below.
  latest="$(ask realism-bench dist-tags.latest)" || latest=""
  if [[ -n "$latest" && "$latest" != "$version" && "$(printf '%s\n' "$latest" "$version" | sort -V | tail -n 1)" == "$latest" ]]; then
    echo "npm already gives a newer version, $latest. Nothing was published." >&2
    exit 1
  fi
  echo "Publishing $version as $who to $(npm config get registry)"
fi

names=(realism-bench-linux-x64 realism-bench-linux-arm64 realism-bench-darwin-arm64 realism-bench-darwin-x64 realism-bench)
missing=" "
for name in "${names[@]}"; do
  there="$(on_npm "$name")" || { echo "npm does not say whether it has $name@$version. Nothing was published." >&2; exit 1; }
  if [[ -z "$there" ]]; then
    missing+="$name "
  elif [[ "$there" != "$(integrity "$name-$version.tgz")" ]]; then
    echo "npm already has $name@$version with other content: $there. Nothing was published." >&2
    exit 1
  fi
done

for name in "${names[@]}"; do
  file="$name-$version.tgz"
  if [[ "$missing" == *" $name "* ]]; then
    npm publish "./$file" "${args[@]}"
    [[ "$dry" -eq 0 ]] || continue
    there=""
    for _ in 1 2 3 4 5 6; do # npm needs a moment
      there="$(on_npm "$name")" || there=""
      [[ -z "$there" ]] || break
      sleep "${PUBLISH_NPM_PAUSE:-10}"
    done
    if [[ "$there" != "$(integrity "$file")" ]]; then
      echo "npm does not have the tested content of $name@$version (it says: ${there:-nothing}). Stopped." >&2
      exit 1
    fi
  fi
  echo "$name@$version is on npm with the tested content"
done

[[ "$dry" -eq 0 ]] || exit 0
for _ in 1 2 3 4 5 6; do
  latest="$(ask realism-bench dist-tags.latest)" || latest=""
  [[ "$latest" != "$version" ]] || break
  sleep "${PUBLISH_NPM_PAUSE:-10}"
done
if [[ "$latest" != "$version" ]]; then
  echo "All five packages are on npm, but people still get ${latest:-an unknown version}. To change that:" >&2
  echo "npm dist-tag add realism-bench@$version latest" >&2
  exit 1
fi
echo "npx realism-bench@latest gives $version"
