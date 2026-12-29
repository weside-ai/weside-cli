#!/bin/sh
# Install weside CLI
# Usage: curl -fsSL https://raw.githubusercontent.com/weside-ai/weside-cli/main/scripts/install.sh | sh

set -e

REPO="weside-ai/weside-cli"
INSTALL_DIR="${WESIDE_INSTALL_DIR:-/usr/local/bin}"
BINARY_NAME="weside"
ARCHIVE_PREFIX="weside-cli"

fail() {
  echo "Error: $1 Nothing was installed." >&2
  exit 1
}

# Detect OS
OS=$(uname -s | tr '[:upper:]' '[:lower:]')
case "$OS" in
  linux)  OS="linux" ;;
  darwin) OS="darwin" ;;
  *)      fail "the operating system $OS is not supported." ;;
esac

# Detect architecture
ARCH=$(uname -m)
case "$ARCH" in
  x86_64|amd64)  ARCH="amd64" ;;
  arm64|aarch64) ARCH="arm64" ;;
  *)             fail "the architecture $ARCH is not supported." ;;
esac

# Get latest release tag from the redirect of /releases/latest (no API rate limit)
echo "Fetching latest release..."
LATEST_URL=$(curl -fsSL -o /dev/null -w '%{url_effective}' "https://github.com/$REPO/releases/latest") ||
  fail "could not reach https://github.com/$REPO/releases/latest."
case "$LATEST_URL" in
  */releases/tag/v*) LATEST=${LATEST_URL##*/} ;;
  *)                 fail "could not determine the latest release of $REPO." ;;
esac

echo "Installing $BINARY_NAME $LATEST ($OS/$ARCH)..."

# Download archive and checksums
ARCHIVE="${ARCHIVE_PREFIX}_${LATEST#v}_${OS}_${ARCH}.tar.gz"
BASE_URL="https://github.com/$REPO/releases/download/$LATEST"

TMP_DIR=$(mktemp -d)
trap 'rm -rf "$TMP_DIR"' EXIT

curl -fsSL "$BASE_URL/$ARCHIVE" -o "$TMP_DIR/$ARCHIVE" ||
  fail "could not download $ARCHIVE from release $LATEST."
curl -fsSL "$BASE_URL/checksums.txt" -o "$TMP_DIR/checksums.txt" ||
  fail "could not download checksums.txt from release $LATEST."

# Verify checksum
EXPECTED=$(awk -v name="$ARCHIVE" '$2 == name { print $1 }' "$TMP_DIR/checksums.txt")
[ -n "$EXPECTED" ] || fail "checksums.txt of release $LATEST has no entry for $ARCHIVE."
if command -v sha256sum >/dev/null 2>&1; then
  ACTUAL=$(sha256sum "$TMP_DIR/$ARCHIVE" | awk '{ print $1 }')
elif command -v shasum >/dev/null 2>&1; then
  ACTUAL=$(shasum -a 256 "$TMP_DIR/$ARCHIVE" | awk '{ print $1 }')
else
  fail "neither sha256sum nor shasum is available to verify the download."
fi
[ "$ACTUAL" = "$EXPECTED" ] || fail "the checksum of $ARCHIVE does not match checksums.txt."

tar -xzf "$TMP_DIR/$ARCHIVE" -C "$TMP_DIR" || fail "could not unpack $ARCHIVE."
[ -f "$TMP_DIR/$BINARY_NAME" ] || fail "$ARCHIVE contains no file named $BINARY_NAME."

# Install binary, with sudo only if the directory is not writable
SUDO=""
if ! { mkdir -p "$INSTALL_DIR" 2>/dev/null && [ -w "$INSTALL_DIR" ]; }; then
  command -v sudo >/dev/null 2>&1 || fail "$INSTALL_DIR is not writable and sudo is not available."
  SUDO="sudo"
  $SUDO mkdir -p "$INSTALL_DIR" || fail "could not create $INSTALL_DIR."
fi
$SUDO install -m 755 "$TMP_DIR/$BINARY_NAME" "$INSTALL_DIR/$BINARY_NAME" ||
  fail "could not write to $INSTALL_DIR."

echo ""
echo "$BINARY_NAME $LATEST installed to $INSTALL_DIR/$BINARY_NAME"
echo ""
echo "Get started:"
echo "  weside auth login"
echo "  weside companions list"
echo "  weside chat -m 'Hello!'"
