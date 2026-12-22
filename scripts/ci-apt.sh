#!/usr/bin/env bash
# Installs Ubuntu packages in CI and keeps their .deb files in a directory that CI caches.
# Usage: scripts/ci-apt.sh CACHE_DIR PACKAGE...
set -euo pipefail

cache="$1"
shift
# A mirror can also be slow without ever stalling, so the whole script has a limit too.
limit="${CI_APT_LIMIT_SECONDS:-360}"

apt_get() {
  local status=0 left=$((limit - SECONDS))
  if ((left > 0)); then
    sudo timeout --kill-after=10 "$left" apt-get -q \
      -o Acquire::Retries=3 -o Acquire::http::Timeout=15 -o Acquire::https::Timeout=15 "$@" || status=$?
  else
    status=124
  fi
  if ((status == 124 || status == 137)); then
    echo "::error::apt-get $1 did not finish: installing '$packages' passed its limit of ${limit}s. The Ubuntu mirror is probably slow; run the job again." >&2
  fi
  return "$status"
}

packages="$*"
install=(install -y --no-install-recommends "$@")
mkdir -p "$cache/partial"
apt_get update

# apt checks the hash of what it downloads, but only the size of a file it already has.
# So drop every cached file that does not match the hash in the package index just fetched.
empty="$(mktemp -d)"
mkdir "$empty/partial"
wanted="$(apt_get "${install[@]}" --print-uris -o Acquire::ForceHash=SHA256 -o Dir::Cache::archives="$empty" |
  sed -nE "s/^'[^']*' ([^ ]+) [0-9]+ SHA256:([0-9a-f]{64})\$/\2  \1/p")"
kept=0
for deb in "$cache"/*.deb; do
  [[ -e "$deb" ]] || continue
  if grep -qxF "$(sha256sum <"$deb" | cut -d' ' -f1)  ${deb##*/}" <<<"$wanted"; then
    kept=$((kept + 1))
  else
    echo "Dropping ${deb##*/}: not the file the package index asks for"
    rm -f "$deb"
  fi
done
echo "$kept of $(grep -c . <<<"$wanted" || true) packages to install come from the cache"

apt_get "${install[@]}" -o Dir::Cache::archives="$cache"
