#!/bin/sh
# Runs install.sh against a fake release: a `curl` stub in PATH serves local files.
set -e

SCRIPT="$(cd "$(dirname "$0")" && pwd)/install.sh"
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

mkdir "$WORK/bin" "$WORK/release" "$WORK/payload"
cat > "$WORK/bin/curl" <<'STUB'
#!/bin/sh
out=""
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out=$2; shift ;;
    -w) shift ;;
    https://*) url=$1 ;;
  esac
  shift
done
case "$url" in
  */releases/latest) printf 'https://github.com/o/r/releases/tag/v9.9.9' ;;
  *) cp "$FAKE_RELEASE/${url##*/}" "$out" 2>/dev/null || exit 22 ;;
esac
STUB
chmod +x "$WORK/bin/curl"

os=$(uname -s | tr '[:upper:]' '[:lower:]')
case $(uname -m) in x86_64|amd64) arch=amd64 ;; *) arch=arm64 ;; esac
archive="weside-cli_9.9.9_${os}_${arch}.tar.gz"
printf '#!/bin/sh\necho fake\n' > "$WORK/payload/weside"

release() {
  rm -f "$WORK/release/"*
  tar -czf "$WORK/release/$archive" -C "$WORK/payload" weside
  if command -v sha256sum >/dev/null 2>&1; then
    (cd "$WORK/release" && sha256sum "$archive" > checksums.txt)
  else
    (cd "$WORK/release" && shasum -a 256 "$archive" > checksums.txt)
  fi
}

install_cli() {
  rm -rf "$WORK/target"
  PATH="$WORK/bin:$PATH" FAKE_RELEASE="$WORK/release" WESIDE_INSTALL_DIR="$WORK/target" \
    sh "$SCRIPT" > "$WORK/log" 2>&1
}

expect_failure() {
  if install_cli; then echo "FAIL $1: exit 0"; exit 1; fi
  grep -q "$2.*Nothing was installed" "$WORK/log" || { echo "FAIL $1:"; cat "$WORK/log"; exit 1; }
  [ ! -e "$WORK/target/weside" ] || { echo "FAIL $1: installed anyway"; exit 1; }
  echo "ok $1"
}

release
install_cli || { cat "$WORK/log"; exit 1; }
[ -x "$WORK/target/weside" ] || { echo "FAIL success: not installed"; exit 1; }
echo "ok success"

release; rm "$WORK/release/$archive"
expect_failure "missing archive" "could not download $archive"

release; rm "$WORK/release/checksums.txt"
expect_failure "missing checksums" "could not download checksums.txt"

release; echo "0000  $archive" > "$WORK/release/checksums.txt"
expect_failure "wrong checksum" "does not match"

release; echo "0000  other.tar.gz" > "$WORK/release/checksums.txt"
expect_failure "no checksum entry" "has no entry"
