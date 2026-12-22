#!/usr/bin/env bash
set -euo pipefail

# Install realism-bench (Realism Mark CLI) on Linux or macOS.
#
# Usage:
#   ./install.sh [--prefix DIR] [--symlink] [--skip-build] [--skip-web]
#   curl -fsSL https://raw.githubusercontent.com/automagik-si/realism-bench/dev/install.sh | bash

REPO_URL="${LMARK_REPO:-https://github.com/automagik-si/realism-bench.git}"
REPO_REF="${LMARK_REF:-dev}"
PREFIX="${LMARK_INSTALL_DIR:-$HOME/.local/bin}"
SYMLINK=0
SKIP_BUILD=0
SKIP_WEB=0

usage() {
  cat <<'EOF'
Usage: install.sh [OPTIONS]

Options:
  --prefix DIR     Install realism-bench into DIR (default: ~/.local/bin or $LMARK_INSTALL_DIR)
  --symlink        Symlink bin/realism-bench instead of copying (local checkout only)
  --skip-build     Reuse existing bin/realism-bench without running go build
  --skip-web       Skip rebuilding web/dist when it already exists
  --repo URL       Git repository URL for remote installs
  --ref REF        Git branch/tag for remote installs (default: dev)
  -h, --help       Show this help
EOF
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    --prefix)
      PREFIX="$2"
      shift 2
      ;;
    --symlink)
      SYMLINK=1
      shift
      ;;
    --skip-build)
      SKIP_BUILD=1
      shift
      ;;
    --skip-web)
      SKIP_WEB=1
      shift
      ;;
    --repo)
      REPO_URL="$2"
      shift 2
      ;;
    --ref)
      REPO_REF="$2"
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "error: unknown option: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

find_go() {
  if command -v go >/dev/null 2>&1; then
    command -v go
    return 0
  fi
  for candidate in \
    /usr/local/go/bin/go \
    "$HOME/go/bin/go" \
    "$HOME/.local/go/bin/go" \
    "$HOME"/go/pkg/mod/golang.org/toolchain@*/bin/go; do
    if [ -x "$candidate" ]; then
      echo "$candidate"
      return 0
    fi
  done
  return 1
}

SCRIPT_DIR=""
if [ -n "${BASH_SOURCE[0]:-}" ] && [ -f "${BASH_SOURCE[0]}" ]; then
  SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
fi

CLEANUP_DIR=""
cleanup() {
  if [ -n "$CLEANUP_DIR" ] && [ -d "$CLEANUP_DIR" ]; then
    rm -rf "$CLEANUP_DIR"
  fi
}
trap cleanup EXIT

if [ -n "$SCRIPT_DIR" ] && [ -f "$SCRIPT_DIR/go.mod" ] && [ -d "$SCRIPT_DIR/cmd/realism-bench" ]; then
  SRC_DIR="$SCRIPT_DIR"
else
  if [ "$SYMLINK" -eq 1 ]; then
    echo "error: --symlink requires running inside a local realism-bench checkout" >&2
    exit 1
  fi
  command -v git >/dev/null 2>&1 || { echo "error: git is required for remote install" >&2; exit 1; }
  CLEANUP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/realism-bench-install.XXXXXX")"
  echo "Cloning $REPO_URL ($REPO_REF)..."
  git clone --depth 1 --branch "$REPO_REF" "$REPO_URL" "$CLEANUP_DIR/src"
  SRC_DIR="$CLEANUP_DIR/src"
fi

BIN_PATH="$SRC_DIR/bin/realism-bench"

if [ "$SKIP_BUILD" -eq 0 ] || [ ! -x "$BIN_PATH" ]; then
  GO_BIN="$(find_go || true)"
  if [ -z "$GO_BIN" ]; then
    echo "error: Go toolchain not found on PATH (install Go 1.26.9+ or use 'npx realism-bench')." >&2
    exit 1
  fi
  if [ "$SKIP_WEB" -eq 0 ] && [ -d "$SRC_DIR/web" ] && [ ! -f "$SRC_DIR/web/dist/index.html" ]; then
    if command -v npm >/dev/null 2>&1; then
      echo "Building embedded web UI..."
      (cd "$SRC_DIR/web" && npm install && npm run build)
    else
      echo "warning: web/dist/index.html missing and npm not found; proceeding with go build" >&2
    fi
  fi
  mkdir -p "$SRC_DIR/bin"
  echo "Building realism-bench with $GO_BIN..."
  (cd "$SRC_DIR" && "$GO_BIN" build -o "$BIN_PATH" ./cmd/realism-bench)
fi

mkdir -p "$PREFIX"
DST="$PREFIX/realism-bench"
if [ "$SYMLINK" -eq 1 ]; then
  ln -sf "$BIN_PATH" "$DST"
  echo "Linked $DST -> $BIN_PATH"
else
  install -m 0755 "$BIN_PATH" "$DST"
  echo "Installed $DST"
fi

echo ""
"$DST" --version
case ":$PATH:" in
  *":$PREFIX:"*) ;;
  *)
    echo "note: $PREFIX is not in your PATH. Add it to your shell profile:"
    echo "  export PATH=\"$PREFIX:\$PATH\""
    ;;
esac
echo "Done. Run 'realism-bench' or 'realism-bench run r-rain-window --suite 2.0 --harness alex --headless'."
