#!/usr/bin/env bash
# Prints the licenses of everything by others that is inside the program for GOOS and GOARCH.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."

part() { printf '\n%s\n%s\n\n' "================================================================================" "$1"; }

echo "The realism-bench program contains the following work by others."
modules="$(go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}' ./cmd/realism-bench | sort -u)"
while read -r path version dir; do
  [[ -n "$path" ]] || continue
  found=0
  for file in "$dir"/LICEN[SC]E* "$dir"/COPYING* "$dir"/NOTICE* "$dir"/PATENTS*; do
    [[ -f "$file" ]] || continue
    [[ "$(basename "$file")" == PATENTS* ]] || found=1
    part "$path $version, $(basename "$file")"
    cat "$file"
  done
  if [[ "$found" -eq 0 ]]; then
    echo "no license found for $path $version" >&2
    exit 1
  fi
done <<<"$modules"
part "The Go standard library, $(go env GOVERSION)"
cat "$(go env GOROOT)/LICENSE"

# The web pages. npm ci is not needed for a build of the program, so these texts are kept here.
cat npm/web-notices.txt
