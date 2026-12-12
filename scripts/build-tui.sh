#!/usr/bin/env bash
# Build the complete, unmodified Martty ACP client as a companion executable.
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
REVISION=93c8b70a4c6366fe7f6dccd055e21b73c3b91805
SOURCE="${MARTTY_SOURCE_DIR:-${XDG_CACHE_HOME:-$HOME/.cache}/solcode/martty/$REVISION}"
OUTPUT="${1:-$ROOT/dist}"
TARGET="${2:-}"
case "$TARGET" in
  linux/amd64) TARGET=x86_64-unknown-linux-gnu ;;
  linux/arm64) TARGET=aarch64-unknown-linux-gnu ;;
  darwin/amd64) TARGET=x86_64-apple-darwin ;;
  darwin/arm64) TARGET=aarch64-apple-darwin ;;
  windows/amd64) TARGET=x86_64-pc-windows-msvc ;;
  windows/arm64) TARGET=aarch64-pc-windows-msvc ;;
esac
if [[ ! -d "$SOURCE/.git" ]]; then
  mkdir -p "$SOURCE"
  git -C "$SOURCE" init -q
  git -C "$SOURCE" remote add origin https://github.com/openma-ai/Martty.git
  git -C "$SOURCE" fetch --depth 1 origin "$REVISION"
  git -C "$SOURCE" checkout --detach FETCH_HEAD
fi
if [[ "$(git -C "$SOURCE" rev-parse HEAD)" != "$REVISION" ]]; then
  printf 'Martty source must be at %s\n' "$REVISION" >&2
  exit 1
fi
ARGS=(build --locked --release --manifest-path "$SOURCE/Cargo.toml")
BINARY="$SOURCE/target/release/martty"
if [[ -n "$TARGET" ]]; then
  ARGS+=(--target "$TARGET")
  BINARY="$SOURCE/target/$TARGET/release/martty"
fi
NAME=solcode-tui
case "${TARGET:-$(go env GOOS)}" in
  *windows*) BINARY+=.exe; NAME+=.exe ;;
esac
CARGO_TARGET_DIR="$SOURCE/target" cargo "${ARGS[@]}"
mkdir -p "$OUTPUT/martty-notices"
cp "$BINARY" "$OUTPUT/$NAME"
cp "$SOURCE/LICENSE" "$OUTPUT/martty-notices/LICENSE"
printf 'Martty https://github.com/openma-ai/Martty\nRevision: %s\n' "$REVISION" > "$OUTPUT/martty-notices/UPSTREAM"
