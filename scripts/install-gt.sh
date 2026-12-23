#!/usr/bin/env bash
#
# Gemini Terminal (gt) CLI One-Line Installer
# Usage:
#   curl -fsSL http://<hub-host>:8000/install.sh | bash
#   or via GitHub Releases:
#   curl -fsSL https://raw.githubusercontent.com/Tonyogo/gt-hub/main/scripts/install-gt.sh | bash
#

set -euo pipefail

# Hub server URL and release placeholders (dynamically replaced by gt-hub server if fetched via /install.sh)
INJECTED_HUB_URL="${INJECTED_HUB_URL:-}"
INJECTED_GT_REPO="${INJECTED_GT_REPO:-Tonyogo/gt-hub}"
INJECTED_GT_VERSION="${INJECTED_GT_VERSION:-latest}"

GT_RUNTIME="${GT_RUNTIME:-auto}"
GT_REPO="${GT_REPO:-$INJECTED_GT_REPO}"
GT_VERSION="${GT_VERSION:-$INJECTED_GT_VERSION}"
GT_INSTALL_DIR="${GT_INSTALL_DIR:-}"
GT_DOWNLOAD_URL="${GT_DOWNLOAD_URL:-}"
GT_SERVER_URL="${GT_SERVER_URL:-}"
GT_SHA256="${GT_SHA256:-}"
GT_NO_MODIFY_PATH="${GT_NO_MODIFY_PATH:-0}"

HUB_URL="${INJECTED_HUB_URL:-$GT_SERVER_URL}"
HUB_URL="${HUB_URL%/}"

RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
BLUE='\033[0;34m'
NC='\033[0m'

TMP_DIR=""
STAGE_FILE=""
cleanup() {
  if [ -n "$STAGE_FILE" ] && [ -f "$STAGE_FILE" ]; then
    rm -f "$STAGE_FILE" 2>/dev/null || true
  fi
  if [ -n "$TMP_DIR" ] && [ -d "$TMP_DIR" ]; then
    rm -rf "$TMP_DIR" 2>/dev/null || true
  fi
}
trap cleanup EXIT

TMP_DIR=$(mktemp -d 2>/dev/null || mktemp -d /tmp/gt-install.XXXXXX)

echo -e "${BLUE}=== Installing Gemini Terminal CLI (gt) ===${NC}"

# Function to print Node.js installation instructions tailored to OS (used only in Node fallback mode)
print_node_guide() {
  echo -e "\n${RED}[Error] Node.js 18+ is required to run gt CLI in Node fallback mode.${NC}" >&2
  echo -e "Current environment does not meet the requirements." >&2
  echo -e "Please install or upgrade Node.js on your system:\n" >&2

  if [[ "${OSTYPE:-}" == "darwin"* ]] || command -v sw_vers >/dev/null 2>&1; then
    echo -e "  ${YELLOW}macOS (Homebrew):${NC}" >&2
    echo -e "  brew install node@20\n" >&2
  elif [ -f /etc/os-release ]; then
    OS_ID=$(grep -E '^ID=' /etc/os-release 2>/dev/null | cut -d= -f2 | tr -d '"' | tr -d "'" || true)
    OS_LIKE=$(grep -E '^ID_LIKE=' /etc/os-release 2>/dev/null | cut -d= -f2 | tr -d '"' | tr -d "'" || true)
    OS_COMBINED="$OS_ID $OS_LIKE"
    case "$OS_COMBINED" in
      *ubuntu*|*debian*|*raspbian*)
        echo -e "  ${YELLOW}Debian / Ubuntu:${NC}" >&2
        echo -e "  curl -fsSL https://deb.nodesource.com/setup_20.x | sudo -E bash - && sudo apt-get install -y nodejs\n" >&2
        ;;
      *rhel*|*centos*|*rocky*|*almalinux*|*fedora*)
        echo -e "  ${YELLOW}RHEL / CentOS / Rocky / Fedora:${NC}" >&2
        echo -e "  curl -fsSL https://rpm.nodesource.com/setup_20.x | sudo bash - && sudo yum install -y nodejs\n" >&2
        ;;
      *)
        echo -e "  ${YELLOW}Linux (Debian / Ubuntu):${NC}" >&2
        echo -e "  curl -fsSL https://deb.nodesource.com/setup_20.x | sudo -E bash - && sudo apt-get install -y nodejs\n" >&2
        echo -e "  ${YELLOW}Linux (RHEL / CentOS / Rocky):${NC}" >&2
        echo -e "  curl -fsSL https://rpm.nodesource.com/setup_20.x | sudo bash - && sudo yum install -y nodejs\n" >&2
        ;;
    esac
  else
    echo -e "  ${YELLOW}Linux (Debian / Ubuntu):${NC}" >&2
    echo -e "  curl -fsSL https://deb.nodesource.com/setup_20.x | sudo -E bash - && sudo apt-get install -y nodejs\n" >&2
    echo -e "  ${YELLOW}Linux (RHEL / CentOS / Rocky):${NC}" >&2
    echo -e "  curl -fsSL https://rpm.nodesource.com/setup_20.x | sudo bash - && sudo yum install -y nodejs\n" >&2
  fi

  echo -e "Official Node.js downloads & guide: https://nodejs.org" >&2
  exit 1
}

http_get() {
  local target_url="$1"
  local dest="$2"
  local mode="${3:-default}"
  if command -v curl >/dev/null 2>&1; then
    if [ "$mode" = "fast" ]; then
      curl -fsSL --connect-timeout 5 --max-time 12 "$target_url" -o "$dest" 2>/dev/null || return 1
    else
      curl -fsSL --connect-timeout 10 --max-time 60 "$target_url" -o "$dest" 2>/dev/null || return 1
    fi
  elif command -v wget >/dev/null 2>&1; then
    local timeout=60
    [ "$mode" = "fast" ] && timeout=12
    wget -q -T "$timeout" -O "$dest" "$target_url" 2>/dev/null || return 1
  else
    echo -e "${RED}[Error] Neither curl nor wget was found.${NC}" >&2
    return 1
  fi
  return 0
}

compute_sha256() {
  local file="$1"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$file" | awk '{print tolower($1)}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$file" | awk '{print tolower($1)}'
  elif command -v openssl >/dev/null 2>&1; then
    openssl dgst -sha256 "$file" | awk '{print tolower($NF)}'
  else
    echo -e "${RED}[Error] No SHA-256 verification tool found (sha256sum, shasum, or openssl).${NC}" >&2
    return 1
  fi
}

verify_sha256() {
  local file="$1"
  local expected="$2"
  local actual
  expected=$(printf '%s' "$expected" | tr '[:upper:]' '[:lower:]')
  if ! [[ "$expected" =~ ^[a-f0-9]{64}$ ]]; then
    echo -e "${RED}[Error] Invalid SHA-256 digest: '$expected'.${NC}" >&2
    return 1
  fi
  actual=$(compute_sha256 "$file") || return 1
  if [ "$actual" != "$expected" ]; then
    echo -e "${RED}[Error] SHA-256 verification failed!${NC}" >&2
    echo -e "  Expected: $expected" >&2
    echo -e "  Actual  : $actual" >&2
    return 1
  fi
  echo -e "${GREEN}✓ Verified SHA-256 checksum ($actual)${NC}"
  return 0
}

detect_platform() {
  local os arch translated
  os=$(uname -s 2>/dev/null || echo "")
  arch=$(uname -m 2>/dev/null || echo "")
  case "$os" in
    Linux)
      case "$arch" in
        x86_64|amd64) echo "linux-x64" ;;
        aarch64|arm64) echo "linux-arm64" ;;
        *) echo "" ;;
      esac
      ;;
    Darwin)
      case "$arch" in
        arm64|aarch64) echo "darwin-arm64" ;;
        x86_64|amd64)
          translated=$(sysctl -n sysctl.proc_translated 2>/dev/null || echo "0")
          if [ "$translated" = "1" ]; then
            echo "darwin-arm64"
          else
            echo "darwin-x64"
          fi
          ;;
        *) echo "" ;;
      esac
      ;;
    *)
      echo ""
      ;;
  esac
}

parse_json_field() {
  local file="$1"
  local field="$2"
  sed -n "s/.*\"${field}\"[[:space:]]*:[[:space:]]*\"\([^\"]*\)\".*/\1/p" "$file" | head -n 1
}

resolve_latest_tag() {
  local tag=""

  # 1. Try Hub /gt/latest first
  if [ -n "$HUB_URL" ]; then
    if http_get "${HUB_URL}/gt/latest" "$TMP_DIR/latest.json" fast; then
      tag=$(parse_json_field "$TMP_DIR/latest.json" "tag")
      if [[ "$tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+ ]]; then
        printf '%s' "$tag"
        return 0
      fi
    fi
  fi

  # 2. Fallback to GitHub Releases redirect or REST API
  if command -v curl >/dev/null 2>&1; then
    local effective_url
    effective_url=$(curl -fsSL --connect-timeout 5 --max-time 12 -o /dev/null -w '%{url_effective}' "https://github.com/${GT_REPO}/releases/latest" 2>/dev/null || true)
    if [[ "$effective_url" =~ /releases/tag/(v[0-9]+\.[0-9]+\.[0-9]+[^/?#]*) ]]; then
      printf '%s' "${BASH_REMATCH[1]}"
      return 0
    fi
  fi

  if http_get "https://api.github.com/repos/${GT_REPO}/releases/latest" "$TMP_DIR/gh_latest.json" fast; then
    tag=$(parse_json_field "$TMP_DIR/gh_latest.json" "tag_name")
    if [[ "$tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+ ]]; then
      printf '%s' "$tag"
      return 0
    fi
  fi

  return 1
}

download_release_file() {
  local tag="$1"
  local filename="$2"
  local dest="$3"

  if [ -n "$HUB_URL" ]; then
    echo -e "Downloading ${BLUE}${filename}${NC} from Hub (${HUB_URL})..."
    if http_get "${HUB_URL}/gt/releases/${tag}/${filename}" "$dest"; then
      return 0
    fi
    echo -e "${YELLOW}[Warning] Hub download failed for ${filename}. Falling back to GitHub Releases...${NC}" >&2
  fi

  local gh_url="https://github.com/${GT_REPO}/releases/download/${tag}/${filename}"
  echo -e "Downloading ${BLUE}${filename}${NC} from ${gh_url}..."
  if http_get "$gh_url" "$dest"; then
    return 0
  fi

  return 1
}

try_install_rust() {
  if [ -z "$PLATFORM" ] && [ -z "$GT_DOWNLOAD_URL" ]; then
    echo -e "${YELLOW}[Warning] Unsupported OS/architecture for native gt binary: $(uname -s)/$(uname -m).${NC}" >&2
    return 1
  fi

  if [ -n "$PLATFORM" ]; then
    echo -e "${GREEN}✓ Detected platform: $PLATFORM (native binary)${NC}"
  fi

  if [ -n "$GT_DOWNLOAD_URL" ]; then
    echo -e "Downloading gt CLI from ${BLUE}$GT_DOWNLOAD_URL${NC}..."
    local payload_path="$TMP_DIR/download_payload"
    if ! http_get "$GT_DOWNLOAD_URL" "$payload_path"; then
      echo -e "${YELLOW}[Warning] Failed to download gt CLI from $GT_DOWNLOAD_URL.${NC}" >&2
      return 1
    fi
    if [ -n "$GT_SHA256" ]; then
      verify_sha256 "$payload_path" "$GT_SHA256" || exit 1
    fi
    case "$GT_DOWNLOAD_URL" in
      *.tar.gz|*.tgz)
        rm -rf "$TMP_DIR/unpack"
        mkdir -p "$TMP_DIR/unpack"
        if ! tar -xzf "$payload_path" -C "$TMP_DIR/unpack"; then
          echo -e "${YELLOW}[Warning] Failed to extract archive from $GT_DOWNLOAD_URL.${NC}" >&2
          return 1
        fi
        local extracted_bin
        extracted_bin=$(find "$TMP_DIR/unpack" -maxdepth 3 -type f -name gt | head -n 1 || true)
        if [ -z "$extracted_bin" ]; then
          echo -e "${YELLOW}[Warning] Could not locate 'gt' binary inside downloaded archive.${NC}" >&2
          return 1
        fi
        cp "$extracted_bin" "$TMP_DIR/gt" || return 1
        ;;
      *)
        cp "$payload_path" "$TMP_DIR/gt" || return 1
        ;;
    esac
  else
    local tag=""
    if [ "$GT_VERSION" = "latest" ]; then
      tag=$(resolve_latest_tag || true)
      if [ -z "$tag" ]; then
        echo -e "${YELLOW}[Warning] Failed to resolve latest gt release version from Hub or GitHub.${NC}" >&2
        return 1
      fi
    else
      case "$GT_VERSION" in
        v*) tag="$GT_VERSION" ;;
        *) tag="v$GT_VERSION" ;;
      esac
    fi

    local ver="${tag#v}"
    local asset="gt-${ver}-${PLATFORM}.tar.gz"
    echo -e "${GREEN}✓ Target release: $tag ($asset)${NC}"

    local sums_path="$TMP_DIR/SHA256SUMS.txt"
    local asset_path="$TMP_DIR/$asset"

    if ! download_release_file "$tag" "SHA256SUMS.txt" "$sums_path"; then
      echo -e "${YELLOW}[Warning] Failed to download SHA256SUMS.txt for $tag.${NC}" >&2
      return 1
    fi

    local expected_sha
    expected_sha=$(awk -v f="$asset" '$2 == f || $2 == "./"f || $2 == "*"f {print $1; exit}' "$sums_path" || true)
    if [ -z "$expected_sha" ]; then
      echo -e "${YELLOW}[Warning] Missing checksum entry for $asset in SHA256SUMS.txt.${NC}" >&2
      return 1
    fi

    if ! download_release_file "$tag" "$asset" "$asset_path"; then
      echo -e "${YELLOW}[Warning] Failed to download $asset for $tag.${NC}" >&2
      return 1
    fi

    verify_sha256 "$asset_path" "$expected_sha" || exit 1

    rm -rf "$TMP_DIR/unpack"
    mkdir -p "$TMP_DIR/unpack"
    if ! tar -xzf "$asset_path" -C "$TMP_DIR/unpack"; then
      echo -e "${YELLOW}[Warning] Failed to extract $asset.${NC}" >&2
      return 1
    fi
    local extracted_bin
    extracted_bin=$(find "$TMP_DIR/unpack" -maxdepth 3 -type f -name gt | head -n 1 || true)
    if [ -z "$extracted_bin" ]; then
      echo -e "${YELLOW}[Warning] Could not locate 'gt' binary inside $asset.${NC}" >&2
      return 1
    fi
    cp "$extracted_bin" "$TMP_DIR/gt" || return 1
  fi

  chmod +x "$TMP_DIR/gt" || return 1
  if ! "$TMP_DIR/gt" -v >/dev/null 2>&1; then
    echo -e "${YELLOW}[Warning] Downloaded native gt binary failed self-check ('$TMP_DIR/gt -v').${NC}" >&2
    return 1
  fi

  return 0
}

install_node_bundle() {
  if ! command -v node >/dev/null 2>&1; then
    echo -e "${RED}[Error] Node.js is not found on your system.${NC}" >&2
    print_node_guide
  fi

  local node_raw_ver NODE_MAJOR
  node_raw_ver=$(node -v 2>/dev/null || echo "")
  NODE_MAJOR=$(echo "$node_raw_ver" | sed -E 's/^v//' | cut -d. -f1)

  if [ -z "$NODE_MAJOR" ] || ! [[ "$NODE_MAJOR" =~ ^[0-9]+$ ]] || [ "$NODE_MAJOR" -lt 18 ]; then
    echo -e "${RED}[Error] Node.js version is $node_raw_ver. gt CLI requires Node.js v18 or later.${NC}" >&2
    print_node_guide
  fi

  echo -e "${GREEN}✓ Detected Node.js $node_raw_ver (Node fallback runtime)${NC}"

  if command -v python3 >/dev/null 2>&1; then
    echo -e "${GREEN}✓ Detected Python 3 runtime (PTY fallback with dynamic resize supported)${NC}"
  fi

  local bundle_url
  if [ -n "$GT_DOWNLOAD_URL" ]; then
    bundle_url="$GT_DOWNLOAD_URL"
  elif [ -n "$HUB_URL" ]; then
    bundle_url="${HUB_URL}/gt"
  else
    echo -e "${RED}[Error] Hub URL is required for Node fallback bundle (/gt). Set GT_SERVER_URL or GT_DOWNLOAD_URL.${NC}" >&2
    exit 1
  fi

  echo -e "Downloading gt Node bundle from ${BLUE}$bundle_url${NC}..."
  if ! http_get "$bundle_url" "$TMP_DIR/gt"; then
    echo -e "${RED}[Error] Failed to download gt bundle from $bundle_url.${NC}" >&2
    exit 1
  fi

  if [ -n "$GT_SHA256" ]; then
    verify_sha256 "$TMP_DIR/gt" "$GT_SHA256" || exit 1
  fi

  if ! grep -q "gt (Gemini Terminal)" "$TMP_DIR/gt"; then
    echo -e "${RED}[Error] Downloaded bundle failed gt signature verification.${NC}" >&2
    exit 1
  fi

  chmod +x "$TMP_DIR/gt"
  if ! "$TMP_DIR/gt" -v >/dev/null 2>&1; then
    echo -e "${RED}[Error] Downloaded gt bundle failed self-check ('$TMP_DIR/gt -v').${NC}" >&2
    exit 1
  fi
}

PLATFORM=$(detect_platform)

case "$GT_RUNTIME" in
  auto)
    if [ -n "$GT_DOWNLOAD_URL" ] || [ -n "$PLATFORM" ]; then
      if ! try_install_rust; then
        if [ -n "$HUB_URL" ] && [ -z "$GT_DOWNLOAD_URL" ]; then
          echo -e "${YELLOW}[Warning] Failed to acquire native gt binary. Falling back to Node.js JS bundle from ${HUB_URL}/gt...${NC}" >&2
          install_node_bundle
        else
          echo -e "${RED}[Error] Failed to acquire native gt binary and no Hub URL is available for Node fallback.${NC}" >&2
          exit 1
        fi
      fi
    else
      echo -e "${YELLOW}[Warning] No prebuilt native binary for $(uname -s)/$(uname -m). Falling back to Node.js JS bundle...${NC}" >&2
      install_node_bundle
    fi
    ;;
  go|rust)
    if ! try_install_rust; then
      echo -e "${RED}[Error] Failed to install native gt binary (GT_RUNTIME=$GT_RUNTIME).${NC}" >&2
      exit 1
    fi
    ;;
  node)
    install_node_bundle
    ;;
  *)
    echo -e "${RED}[Error] Invalid GT_RUNTIME='$GT_RUNTIME'. Expected auto, go, rust, or node.${NC}" >&2
    exit 1
    ;;
esac

# Determine target install directory
USE_SUDO=0
if [ -n "$GT_INSTALL_DIR" ]; then
  TARGET_DIR="$GT_INSTALL_DIR"
  if [ ! -d "$TARGET_DIR" ]; then
    mkdir -p "$TARGET_DIR" 2>/dev/null || true
  fi
  if [ ! -w "$TARGET_DIR" ]; then
    if command -v sudo >/dev/null 2>&1 && sudo -n true 2>/dev/null; then
      USE_SUDO=1
    else
      echo -e "${RED}[Error] GT_INSTALL_DIR='$TARGET_DIR' is not writable.${NC}" >&2
      exit 1
    fi
  fi
elif [ -w "/usr/local/bin" ]; then
  TARGET_DIR="/usr/local/bin"
elif command -v sudo >/dev/null 2>&1 && sudo -n true 2>/dev/null; then
  TARGET_DIR="/usr/local/bin"
  USE_SUDO=1
else
  TARGET_DIR="$HOME/.local/bin"
  mkdir -p "$TARGET_DIR"
fi

# Ensure target directory is in PATH (prepended so it takes precedence)
if [ "$GT_NO_MODIFY_PATH" != "1" ] && [[ ":$PATH:" != *":$TARGET_DIR:"* ]]; then
  SHELL_PROFILE=""
  CURRENT_SHELL=$(basename "${SHELL:-bash}")
  if [ "$CURRENT_SHELL" = "zsh" ]; then
    SHELL_PROFILE="$HOME/.zshrc"
  elif [ "$CURRENT_SHELL" = "bash" ]; then
    if [ -f "$HOME/.bashrc" ]; then
      SHELL_PROFILE="$HOME/.bashrc"
    elif [ -f "$HOME/.bash_profile" ]; then
      SHELL_PROFILE="$HOME/.bash_profile"
    else
      SHELL_PROFILE="$HOME/.bashrc"
    fi
  elif [ -f "$HOME/.profile" ]; then
    SHELL_PROFILE="$HOME/.profile"
  elif [ -f "$HOME/.bashrc" ]; then
    SHELL_PROFILE="$HOME/.bashrc"
  elif [ -f "$HOME/.zshrc" ]; then
    SHELL_PROFILE="$HOME/.zshrc"
  fi

  if [ -n "$SHELL_PROFILE" ]; then
    if ! grep -qs "$TARGET_DIR" "$SHELL_PROFILE" 2>/dev/null; then
      echo "export PATH=\"$TARGET_DIR:\$PATH\"" >> "$SHELL_PROFILE"
      echo -e "${YELLOW}[Notice] Added $TARGET_DIR to $SHELL_PROFILE. Please run 'source $SHELL_PROFILE' or restart your terminal.${NC}"
    fi
  fi
  export PATH="$TARGET_DIR:$PATH"
fi

TARGET_BIN="$TARGET_DIR/gt"
STAGE_FILE="$TARGET_DIR/.gt.tmp.$$"

# Atomic same-filesystem install (avoids ETXTBSY when upgrading a running binary)
if [ "$USE_SUDO" -eq 1 ]; then
  sudo mkdir -p "$TARGET_DIR"
  sudo install -m 0755 "$TMP_DIR/gt" "$STAGE_FILE"
  sudo mv -f "$STAGE_FILE" "$TARGET_BIN"
else
  mkdir -p "$TARGET_DIR"
  install -m 0755 "$TMP_DIR/gt" "$STAGE_FILE"
  mv -f "$STAGE_FILE" "$TARGET_BIN"
fi
STAGE_FILE=""

echo -e "${GREEN}✓ Successfully installed gt CLI to $TARGET_BIN${NC}"
echo ""

"$TARGET_BIN" -v || true

if [ "$GT_NO_MODIFY_PATH" != "1" ]; then
  RESOLVED_GT=$(command -v gt 2>/dev/null || true)
  if [ -n "$RESOLVED_GT" ] && [ "$RESOLVED_GT" != "$TARGET_BIN" ]; then
    echo -e "${YELLOW}[Warning] 'gt' in PATH currently resolves to $RESOLVED_GT instead of $TARGET_BIN.${NC}"
    echo -e "${YELLOW}          Prepend $TARGET_DIR to your PATH or remove the older binary.${NC}"
  fi
fi

# If agent daemon is already running, restart it to apply updated binary
if [ -x "$TARGET_BIN" ]; then
  if "$TARGET_BIN" agent status 2>/dev/null | grep -q "Status     : Running"; then
    echo -e "${YELLOW}[Notice] Detected active agent daemon. Restarting to apply updated version...${NC}"
    "$TARGET_BIN" agent restart 2>/dev/null || true
  fi
fi

EFFECTIVE_HUB_URL="${HUB_URL:-http://<hub-host>:8000}"

echo ""
echo -e "${GREEN}Quickstart:${NC}"
echo "  1. Authenticate with your hub server:"
echo "     gt auth login \"$EFFECTIVE_HUB_URL\" <your-admin-key>"
echo ""
echo "  2. Set node name and start host agent daemon (background):"
echo "     gt agent name <node-name>"
echo "     gt agent start"
echo ""
echo "  3. Check agent status & logs:"
echo "     gt agent status"
echo "     gt agent logs -f"
echo ""
echo "  4. List remote agent nodes:"
echo "     gt nodes"
echo "     gt ps"
echo ""
echo "  5. Execute commands remotely:"
echo "     gt exec <node> uptime"
echo ""
