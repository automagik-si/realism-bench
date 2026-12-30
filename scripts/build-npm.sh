#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

if ! command -v go >/dev/null 2>&1; then
  GO_CACHED="$(find "$HOME/go/pkg/mod/golang.org" -maxdepth 2 -type d -name bin 2>/dev/null | sort -V | tail -n 1 || true)"
  if [[ -n "$GO_CACHED" ]]; then
    export PATH="$GO_CACHED:$PATH"
  fi
fi

VERSION=""
REBUILD_WEB=0
DO_PACK=0
for arg in "$@"; do
  case "$arg" in
    --rebuild-web) REBUILD_WEB=1 ;;
    --pack) DO_PACK=1 ;;
    -*) echo "Unknown flag: $arg" >&2; exit 2 ;;
    *) VERSION="$arg" ;;
  esac
done

if [[ -z "$VERSION" ]]; then
  VERSION="$(node -p "require('./npm/realism-bench/package.json').version")"
fi

echo "==> Building realism-bench npm packages (v${VERSION})"

if [[ "$REBUILD_WEB" -eq 1 || ! -f "web/dist/index.html" ]]; then
  echo "==> Building embedded web UI (web/dist)"
  (cd web && npm run build)
fi

DIST_DIR="$ROOT_DIR/dist/npm"
python3 - "$DIST_DIR" <<'PY'
import os, shutil, sys
d = sys.argv[1]
if os.path.exists(d):
    shutil.rmtree(d)
os.makedirs(d, exist_ok=True)
PY

TARGETS=(
  "linux:amd64:linux:x64:realism-bench-linux-x64"
  "linux:arm64:linux:arm64:realism-bench-linux-arm64"
  "darwin:arm64:darwin:arm64:realism-bench-darwin-arm64"
  "darwin:amd64:darwin:x64:realism-bench-darwin-x64"
)

for entry in "${TARGETS[@]}"; do
  IFS=':' read -r goos goarch npmos npmcpu pkgname <<< "$entry"
  pkgdir="$DIST_DIR/$pkgname"
  mkdir -p "$pkgdir/bin"

  echo "==> Compiling $pkgname ($goos/$goarch)"
  CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" \
    go build -trimpath -ldflags="-s -w -X main.Version=${VERSION}" \
    -o "$pkgdir/bin/realism-bench" ./cmd/realism-bench
  chmod +x "$pkgdir/bin/realism-bench"
  cp "$ROOT_DIR/LICENSE" "$pkgdir/LICENSE"
  GOOS="$goos" GOARCH="$goarch" "$ROOT_DIR/scripts/third-party-notices.sh" > "$pkgdir/THIRD_PARTY_NOTICES.txt"

  cat > "$pkgdir/package.json" <<EOF
{
  "name": "${pkgname}",
  "version": "${VERSION}",
  "description": "Prebuilt native binary for realism-bench (${npmos}-${npmcpu})",
  "license": "Apache-2.0",
  "os": ["${npmos}"],
  "cpu": ["${npmcpu}"],
  "files": ["bin/realism-bench", "LICENSE", "THIRD_PARTY_NOTICES.txt"],
  "preferUnplugged": true
}
EOF
done

MAIN_DIR="$DIST_DIR/realism-bench"
mkdir -p "$MAIN_DIR/bin"
cp "$ROOT_DIR/npm/realism-bench/bin/realism-bench.js" "$MAIN_DIR/bin/realism-bench.js"
chmod +x "$MAIN_DIR/bin/realism-bench.js"
cp "$ROOT_DIR/README.md" "$ROOT_DIR/LICENSE" "$MAIN_DIR/"

python3 - "$ROOT_DIR/tasks" "$MAIN_DIR/tasks" <<'PY'
import shutil, sys
src, dst = sys.argv[1], sys.argv[2]
def ignore_junk(directory, files):
    out = [f for f in files if f.endswith(".go") or f in ("node_modules", "dist", ".git", ".realism-bench")]
    if directory == src and "viewer" in files:
        out.append("viewer")
    return out
shutil.copytree(src, dst, ignore=ignore_junk)
PY

node - "$ROOT_DIR/npm/realism-bench/package.json" "$MAIN_DIR/package.json" "$VERSION" <<'NODE'
const fs = require("fs");
const [src, dst, version] = process.argv.slice(2);
const pkg = JSON.parse(fs.readFileSync(src, "utf8"));
pkg.version = version;
for (const dep of Object.keys(pkg.optionalDependencies || {})) {
  pkg.optionalDependencies[dep] = version;
}
fs.writeFileSync(dst, JSON.stringify(pkg, null, 2) + "\n");
NODE

echo ""
echo "==> Binary sizes:"
ls -lh "$DIST_DIR"/realism-bench-*/bin/realism-bench

if [[ "$DO_PACK" -eq 1 ]]; then
  TAR_DIR="$DIST_DIR/tarballs"
  mkdir -p "$TAR_DIR"
  echo ""
  echo "==> Packing tarballs into $TAR_DIR:"
  for pkg in realism-bench-linux-x64 realism-bench-linux-arm64 realism-bench-darwin-arm64 realism-bench-darwin-x64 realism-bench; do
    (cd "$DIST_DIR/$pkg" && npm pack --pack-destination "$TAR_DIR" >/dev/null)
  done
  (cd "$TAR_DIR" && node -e '
    const { createHash } = require("crypto"), fs = require("fs");
    for (const f of fs.readdirSync(".").filter((f) => f.endsWith(".tgz")).sort())
      console.log(createHash("sha256").update(fs.readFileSync(f)).digest("hex") + "  " + f);
  ' > SHA256SUMS && cat SHA256SUMS)
fi

echo ""
echo "==> Done! Staged packages in: $DIST_DIR"
