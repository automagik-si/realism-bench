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
ask() {
  local cache
  cache="$(mktemp -d "$work/cache.XXXXXX")" || return 1
  npm view "$1" "$2" --cache "$cache"
}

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

# Prints the version that people get now of a package. Everything but a plain version is an error, also no
# answer: all five packages have been on npm since 2.0.0.
newest() {
  local answer
  answer="$(ask "$1" dist-tags.latest)" || return 1
  [[ "$answer" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "npm gives no plain version for $1: ${answer:-nothing}" >&2; return 1; }
  echo "$answer"
}

# Says whether a version is older or newer than this one, or the same. Nothing outside this shell takes part, and
# whoever asks must treat any other answer as an error.
compared() {
  local n='([0-9]+)\.([0-9]+)\.([0-9]+)' i
  [[ "$1 $version" =~ ^$n\ $n$ ]] || return 1
  for i in 1 2 3; do
    if ((10#${BASH_REMATCH[i]} > 10#${BASH_REMATCH[i + 3]})); then echo newer; return; fi
    if ((10#${BASH_REMATCH[i]} < 10#${BASH_REMATCH[i + 3]})); then echo older; return; fi
  done
  echo same
}

# Whoever publishes an older version takes the newer one away from everybody. So this needs a real answer.
may_replace_newest() { # <package> <what was published so far>
  local latest
  latest="$(newest "$1")" || { echo "npm does not say which version of $1 people get now. $2" >&2; return 1; }
  case "$(compared "$latest")" in
  older | same) ;;
  newer) echo "npm already gives a newer version of $1, $latest. $2" >&2; return 1 ;;
  *) echo "$latest and $version cannot be compared. $2" >&2; return 1 ;;
  esac
}

names=(realism-bench-linux-x64 realism-bench-linux-arm64 realism-bench-darwin-arm64 realism-bench-darwin-x64 realism-bench)
if [[ "$dry" -eq 0 ]]; then
  who="$(npm whoami)"
  [[ -n "$who" ]] || { echo "npm does not say who is logged in. Nothing was published." >&2; exit 1; }
  for name in "${names[@]}"; do
    may_replace_newest "$name" "Nothing was published." || exit 1
  done
  echo "Publishing $version as $who to $(npm config get registry)"
fi

missing=" "
for name in "${names[@]}"; do
  want="$(integrity "$name-$version.tgz")" # stops here if there is none
  there="$(on_npm "$name")" || { echo "npm does not say whether it has $name@$version. Nothing was published." >&2; exit 1; }
  if [[ -z "$there" ]]; then
    missing+="$name "
  elif [[ "$there" != "$want" ]]; then
    echo "npm already has $name@$version with other content: $there. Nothing was published." >&2
    exit 1
  fi
done

for name in "${names[@]}"; do
  file="$name-$version.tgz"
  want="$(integrity "$file")"
  if [[ "$missing" == *" $name "* ]]; then
    # Again, because the uploads before took time.
    [[ "$dry" -eq 1 ]] || may_replace_newest "$name" "$name was not published." || exit 1
    npm publish "./$file" "${args[@]}"
    [[ "$dry" -eq 0 ]] || continue
    there=""
    for _ in 1 2 3 4 5 6; do # npm needs a moment
      there="$(on_npm "$name")" || there=""
      [[ -z "$there" ]] || break
      sleep "${PUBLISH_NPM_PAUSE:-10}"
    done
    if [[ -z "$there" || "$there" != "$want" ]]; then
      echo "npm does not have the tested content of $name@$version (it says: ${there:-nothing}). Stopped." >&2
      exit 1
    fi
  fi
  echo "$name@$version is on npm with the tested content"
done

[[ "$dry" -eq 0 ]] || exit 0
for _ in 1 2 3 4 5 6; do
  latest="$(newest realism-bench)" || latest=""
  [[ "$latest" != "$version" ]] || break
  sleep "${PUBLISH_NPM_PAUSE:-10}"
done
if [[ "$latest" == "$version" ]]; then
  echo "npm gives $version as realism-bench@latest"
  exit
fi
case "$(compared "$latest")" in
older)
  echo "All five packages are on npm, but people still get $latest. To change that:" >&2
  echo "npm dist-tag add realism-bench@$version latest" >&2
  ;;
newer) echo "All five packages are on npm, and people get the newer version $latest. Leave it like that." >&2 ;;
*)
  echo "All five packages are on npm, but npm does not say which version people get now. Look again later:" >&2
  echo "npm view realism-bench dist-tags.latest" >&2
  ;;
esac
exit 1
