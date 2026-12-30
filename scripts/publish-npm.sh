#!/usr/bin/env bash
# Publishes the packages that were tested, byte for byte. It builds nothing.
# usage: scripts/publish-npm.sh <folder with the .tgz files and their SHA256SUMS> [--dry-run] [--otp=123456]
#
# The programs go first. The main package follows only when npm has all four with the tested content.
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
cd "$folder"

if command -v sha256sum >/dev/null; then sha256sum --check --strict SHA256SUMS; else shasum -a 256 --check --strict SHA256SUMS; fi
[[ "$(wc -l <SHA256SUMS)" -eq 5 ]] || { echo "SHA256SUMS must name the five packages" >&2; exit 1; }
main="$(ls realism-bench-[0-9]*.tgz)"
version="${main#realism-bench-}"
version="${version%.tgz}"

integrity() { node -e 'console.log("sha512-" + require("crypto").createHash("sha512").update(require("fs").readFileSync(process.argv[1])).digest("base64"))' "$1"; }
on_npm() { npm view "$1@$version" dist.integrity --prefer-online 2>/dev/null || true; }

[[ "$dry" -eq 1 ]] || echo "Publishing $version as $(npm whoami)"
for name in realism-bench-linux-x64 realism-bench-linux-arm64 realism-bench-darwin-arm64 realism-bench-darwin-x64 realism-bench; do
  file="$name-$version.tgz"
  grep -q "  $file\$" SHA256SUMS || { echo "SHA256SUMS does not name $file" >&2; exit 1; }
  there="$(on_npm "$name")"
  if [[ -z "$there" ]]; then
    npm publish "./$file" "${args[@]}"
    [[ "$dry" -eq 0 ]] || continue
    for _ in 1 2 3 4 5 6; do # npm needs a moment
      there="$(on_npm "$name")"
      [[ -z "$there" ]] || break
      sleep 10
    done
  fi
  if [[ "$there" != "$(integrity "$file")" ]]; then
    echo "npm does not have the tested content of $name@$version (it says: ${there:-nothing}). Stopped." >&2
    exit 1
  fi
  echo "$name@$version is on npm with the tested content"
done
