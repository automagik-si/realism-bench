#!/usr/bin/env bash
# Prints the licenses of everything by others that is inside the program for GOOS and GOARCH.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."

part() { printf '\n%s\n%s\n\n' "================================================================================" "$1"; }

echo "The realism-bench program contains the following work by others."
modules="$(CGO_ENABLED=0 go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}' ./cmd/realism-bench | sort -u)"
while read -r path version dir; do
  [[ -n "$path" ]] || continue
  found=0
  for file in "$dir"/LICEN[SC]E* "$dir"/COPYING* "$dir"/NOTICE* "$dir"/PATENTS*; do
    [[ -f "$file" ]] || continue
    # A NOTICE or PATENTS file adds to a license and is none.
    [[ ! -s "$file" || "$(basename "$file")" == NOTICE* || "$(basename "$file")" == PATENTS* ]] || found=1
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
part "Notices inside single source files of the Go standard library and the modules"
scripts/source-notices.py

# Data of Unicode in uniseg, x/text and the standard library, work that the modules took from others without
# its license, and what is in the web pages. No module carries the first two, and a build of the program
# does not need npm ci, so these texts are kept here.
cat npm/unicode-notice.txt npm/go-notices.txt npm/web-notices.txt
