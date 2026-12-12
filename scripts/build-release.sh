#!/usr/bin/env bash
# Build multi-platform release archives for GitHub Releases.
# Requires Python, Git, Rust >=1.98 and target stdlibs/C linkers for ALL targets.
# Prefer native per-platform scripts/build-computeruse.sh builds (as CI does).
#
# Usage:
#   ./scripts/build-release.sh v0.1.0
#   VERSION=v0.1.0 ./scripts/build-release.sh
#
# Output under ./dist:
#   solcode_<version>_<os>_<arch>.tar.gz | .zip
#   checksums.txt

set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

VERSION="${1:-${VERSION:-}}"
if [[ -z "$VERSION" ]]; then
  echo "usage: $0 <version>   e.g. v0.1.0" >&2
  exit 1
fi

DIST="${ROOT}/dist"
rm -rf "$DIST"
mkdir -p "$DIST"

export CGO_ENABLED=0
if command -v python3 >/dev/null 2>&1; then PYTHON=python3; else PYTHON=python; fi
trap 'rm -f internal/{computeruse,codegraphruntime}/bundle/assets/{runtime.archive,target.json}' EXIT
# Binary version for -version (can differ from asset tag, e.g. master+abc1234).
BIN_VERSION="${LDFLAGS_VERSION:-$VERSION}"
LDFLAGS="-s -w -X main.version=${BIN_VERSION}"

# Translate a POSIX (MSYS/Cygwin) path into a native path for helpers that are
# not path-translation aware, e.g. a native Windows python.exe/powershell.exe
# running under Git Bash, which would read "/d/a/x" as "C:\d\a\x".
# No-op on Linux/macOS.
native_path() {
  if command -v cygpath >/dev/null 2>&1; then
    cygpath -w "$1"
  else
    printf '%s' "$1"
  fi
}

targets=(
  "linux amd64 tar.gz"
  "linux arm64 tar.gz"
  "darwin amd64 tar.gz"
  "darwin arm64 tar.gz"
  "windows amd64 zip"
  "windows arm64 zip"
)

echo "Building solcode ${VERSION} ..."
for spec in "${targets[@]}"; do
  # shellcheck disable=SC2086
  set -- $spec
  goos="$1"
  goarch="$2"
  pack="$3"

  out_name="solcode"
  [[ "$goos" == "windows" ]] && out_name="solcode.exe"

  stage="${DIST}/stage_${goos}_${goarch}"
  mkdir -p "$stage"
  artifact="${DIST}/solcode_${VERSION}_${goos}_${goarch}.${pack}"

  echo "  -> ${goos}/${goarch}"
  "$PYTHON" scripts/prepare-computer-use.py --os "$goos" --arch "$goarch"
  "$PYTHON" scripts/prepare-codegraph.py --os "$goos" --arch "$goarch"
  cp -R "${ROOT}/internal/codegraphruntime/bundle/notices" "${stage}/codegraph-notices"
  cp -R "${ROOT}/internal/computeruse/bundle/notices" "${stage}/open-computer-use-notices"
  GOOS="$goos" GOARCH="$goarch" go build -trimpath -ldflags="$LDFLAGS" -o "${stage}/${out_name}" ./cmd/solcode
  bash scripts/build-tui.sh "$stage" "$goos/$goarch"
  tui_name="solcode-tui"
  [[ "$goos" == "windows" ]] && tui_name="solcode-tui.exe"

  (
    cd "$stage"
    if [[ "$pack" == "zip" ]]; then
      if command -v zip >/dev/null 2>&1; then
        zip -qr "${artifact}" "$out_name" "$tui_name" open-computer-use-notices codegraph-notices martty-notices
      else
        # Fallback: PowerShell on Windows Git Bash, or python
        if command -v powershell.exe >/dev/null 2>&1; then
          powershell.exe -NoProfile -Command "Compress-Archive -Path '$(native_path "$stage/$out_name")','$(native_path "$stage/open-computer-use-notices")','$(native_path "$stage/codegraph-notices")','$(native_path "$stage/$tui_name")','$(native_path "$stage/martty-notices")' -DestinationPath '$(native_path "$artifact")' -Force"
        else
          "$PYTHON" - "$(native_path "$artifact")" "$out_name" "$tui_name" <<'PY'
import sys
from pathlib import Path
import zipfile

artifact, out_name, tui_name = sys.argv[1], sys.argv[2], sys.argv[3]
with zipfile.ZipFile(artifact, "w", zipfile.ZIP_DEFLATED) as z:
    z.write(out_name, arcname=out_name)
    z.write(tui_name, arcname=tui_name)
    for directory in ("open-computer-use-notices", "codegraph-notices", "martty-notices"):
        for notice in Path(directory).iterdir():
            z.write(notice, arcname=str(notice))
PY
        fi
      fi
    else
      tar -czf "${artifact}" "$out_name" "$tui_name" open-computer-use-notices codegraph-notices martty-notices
    fi
  )
  rm -rf "$stage"
done

(
  cd "$DIST"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum solcode_${VERSION}_* > checksums.txt
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 solcode_${VERSION}_* > checksums.txt
  else
    echo "warning: no sha256 tool; skipping checksums.txt" >&2
  fi
)

echo
echo "Artifacts in ${DIST}:"
ls -la "$DIST"
echo
echo "Upload these files to a GitHub Release tagged ${VERSION}."
