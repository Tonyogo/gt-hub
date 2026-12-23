#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

BUILD_ALL=0
SKIP_FRONTEND=0
VERSION_OVERRIDE=""
OUT_DIR="dist/releases"

usage() {
  cat <<USAGE
Usage: scripts/build-go.sh [--all] [--skip-frontend] [--version <ver>] [--out <dir>]

Options:
  --all             Build and archive all 6 target platforms + SHA256SUMS.txt
  --skip-frontend   Skip frontend build and copy to internal/web/dist
  --version <ver>   Override version (default: package.json version)
  --out <dir>       Output directory for release archives (default: dist/releases)
USAGE
}

while [ $# -gt 0 ]; do
  case "$1" in
    --all)
      BUILD_ALL=1
      shift
      ;;
    --skip-frontend)
      SKIP_FRONTEND=1
      shift
      ;;
    --version)
      VERSION_OVERRIDE="${2:-}"
      shift 2
      ;;
    --version=*)
      VERSION_OVERRIDE="${1#*=}"
      shift
      ;;
    --out)
      OUT_DIR="${2:-}"
      shift 2
      ;;
    --out=*)
      OUT_DIR="${1#*=}"
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "Unknown option: $1" >&2
      usage >&2
      exit 1
      ;;
  esac
done

resolve_version() {
  if [ -n "$VERSION_OVERRIDE" ]; then
    printf '%s' "${VERSION_OVERRIDE#v}"
    return
  fi
  if [ -f "package.json" ] && command -v node >/dev/null 2>&1; then
    node -p "require('./package.json').version" | tr -d '[:space:]' | sed 's/^v//'
    return
  fi
  if [ -f "package.json" ]; then
    sed -n 's/.*"version"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' package.json | head -n 1 | sed 's/^v//'
    return
  fi
  printf '0.0.0-dev'
}

VERSION="$(resolve_version)"
GIT_COMMIT="$(git rev-parse --short HEAD 2>/dev/null || echo 'unknown')"
BUILD_TIME="$(date -u '+%Y-%m-%dT%H:%M:%SZ')"
LDFLAGS="-s -w -X github.com/Tonyogo/gt-hub/internal/version.Version=${VERSION} -X github.com/Tonyogo/gt-hub/internal/version.GitCommit=${GIT_COMMIT} -X github.com/Tonyogo/gt-hub/internal/version.BuildTime=${BUILD_TIME}"

if [ "$SKIP_FRONTEND" -eq 0 ]; then
  if [ ! -d "frontend/node_modules" ]; then
    npm --prefix frontend ci --no-audit --no-fund
  fi
  npm --prefix frontend run build
  rm -rf internal/web/dist
  cp -R dist/frontend internal/web/dist
fi

BUILD_TAGS=()
if [ -f "internal/web/dist/index.html" ]; then
  BUILD_TAGS=(-tags embed_web)
  echo "[build-go] Embedding frontend from internal/web/dist (-tags embed_web)"
else
  echo "[build-go] internal/web/dist/index.html not found; building without embedded frontend"
fi

echo "[build-go] Version=${VERSION} Commit=${GIT_COMMIT} Built=${BUILD_TIME}"

build_one() {
  local goos="$1"
  local goarch="$2"
  local out_path="$3"
  CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" go build -trimpath "${BUILD_TAGS[@]}" -ldflags "$LDFLAGS" -o "$out_path" ./cmd/gt
}

compute_sha256_file() {
  local dir="$1"
  shift
  if command -v sha256sum >/dev/null 2>&1; then
    (cd "$dir" && sha256sum "$@" | awk '{print tolower($1) "  " $2}')
  elif command -v shasum >/dev/null 2>&1; then
    (cd "$dir" && shasum -a 256 "$@" | awk '{print tolower($1) "  " $2}')
  else
    echo "Error: neither sha256sum nor shasum found" >&2
    exit 1
  fi
}

create_zip() {
  local src_bin="$1"
  local archive_path="$2"
  local entry_name="$3"
  rm -f "$archive_path"
  if command -v zip >/dev/null 2>&1; then
    local stage_dir
    stage_dir="$(mktemp -d)"
    cp "$src_bin" "$stage_dir/$entry_name"
    local abs_archive
    abs_archive="$(cd "$(dirname "$archive_path")" && pwd)/$(basename "$archive_path")"
    (cd "$stage_dir" && zip -q -9 "$abs_archive" "$entry_name")
    rm -rf "$stage_dir"
  elif command -v python3 >/dev/null 2>&1; then
    python3 -c '
import sys, zipfile
src, dest, arc = sys.argv[1], sys.argv[2], sys.argv[3]
with zipfile.ZipFile(dest, "w", compression=zipfile.ZIP_DEFLATED, compresslevel=9) as zf:
    zf.write(src, arcname=arc)
' "$src_bin" "$archive_path" "$entry_name"
  else
    echo "Error: neither zip nor python3 available to create $archive_path" >&2
    exit 1
  fi
}

if [ "$BUILD_ALL" -eq 0 ]; then
  HOST_OS="$(go env GOOS)"
  HOST_ARCH="$(go env GOARCH)"
  BIN_NAME="gt"
  [ "$HOST_OS" = "windows" ] && BIN_NAME="gt.exe"
  mkdir -p dist
  echo "[build-go] Building host binary dist/${BIN_NAME} (${HOST_OS}/${HOST_ARCH})..."
  build_one "$HOST_OS" "$HOST_ARCH" "dist/${BIN_NAME}"
  echo "[build-go] Done: dist/${BIN_NAME}"
  exit 0
fi

mkdir -p "$OUT_DIR"
TMP_STAGE="$(mktemp -d)"
trap 'rm -rf "$TMP_STAGE"' EXIT

TARGETS=(
  "linux:amd64:linux-x64:tar.gz"
  "linux:arm64:linux-arm64:tar.gz"
  "darwin:amd64:darwin-x64:tar.gz"
  "darwin:arm64:darwin-arm64:tar.gz"
  "windows:amd64:win32-x64:zip"
  "windows:arm64:win32-arm64:zip"
)

ARCHIVES=()
for spec in "${TARGETS[@]}"; do
  IFS=':' read -r goos goarch platform fmt_ext <<< "$spec"
  bin_name="gt"
  [ "$goos" = "windows" ] && bin_name="gt.exe"
  target_stage="${TMP_STAGE}/${platform}"
  mkdir -p "$target_stage"
  bin_path="${target_stage}/${bin_name}"
  archive_name="gt-${VERSION}-${platform}.${fmt_ext}"
  archive_path="${OUT_DIR}/${archive_name}"

  echo "[build-go] Building ${platform} (${goos}/${goarch}) -> ${archive_path}"
  build_one "$goos" "$goarch" "$bin_path"

  if [ "$fmt_ext" = "tar.gz" ]; then
    tar -czf "$archive_path" -C "$target_stage" "$bin_name"
  else
    create_zip "$bin_path" "$archive_path" "$bin_name"
  fi
  ARCHIVES+=("$archive_name")
done

compute_sha256_file "$OUT_DIR" "${ARCHIVES[@]}" > "${OUT_DIR}/SHA256SUMS.txt"
echo "[build-go] Wrote ${OUT_DIR}/SHA256SUMS.txt"
cat "${OUT_DIR}/SHA256SUMS.txt"
