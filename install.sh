#!/bin/sh
# Install handline from GitHub Releases with SHA-256 verification.
#
# Usage:
#   curl -fsSL https://raw.githubusercontent.com/handline-sh/handline/main/install.sh | sh
#   sh install.sh [--version v0.1.0] [--dir ~/.local/bin]
#
# Environment overrides:
#   HANDLINE_VERSION      Release tag (e.g. v0.1.0); defaults to latest stable release.
#   HANDLINE_INSTALL_DIR  Destination directory; defaults to $HOME/.local/bin.
#   HANDLINE_REPO         GitHub repository; defaults to handline-sh/handline.

set -eu

REPO="${HANDLINE_REPO:-handline-sh/handline}"
VERSION="${HANDLINE_VERSION:-}"
INSTALL_DIR="${HANDLINE_INSTALL_DIR:-${HOME}/.local/bin}"

usage() {
    cat <<'EOF'
Usage: install.sh [--version <tag>] [--dir <path>]

Installs the handline binary from GitHub Releases and verifies its SHA-256
checksum against checksums.txt before placing it in the target directory.

Options:
  --version <tag>  Install a specific release tag (for example v0.1.0)
  --dir <path>     Install directory (default: $HOME/.local/bin)
  -h, --help       Show this help text
EOF
}

fail() {
    printf 'handline install: %s\n' "$1" >&2
    exit 1
}

need_cmd() {
    command -v "$1" >/dev/null 2>&1 || fail "missing required command: $1"
}

while [ "$#" -gt 0 ]; do
    case "$1" in
        --version)
            [ "$#" -ge 2 ] || fail "--version requires a tag argument"
            VERSION="$2"
            shift 2
            ;;
        --dir)
            [ "$#" -ge 2 ] || fail "--dir requires a directory path"
            INSTALL_DIR="$2"
            shift 2
            ;;
        -h|--help)
            usage
            exit 0
            ;;
        *)
            fail "unknown argument: $1"
            ;;
    esac
done

need_cmd tar
need_cmd mktemp

if command -v curl >/dev/null 2>&1; then
    FETCHER="curl"
elif command -v wget >/dev/null 2>&1; then
    FETCHER="wget"
else
    fail "curl or wget is required"
fi

if command -v sha256sum >/dev/null 2>&1; then
    HASH_TOOL="sha256sum"
elif command -v shasum >/dev/null 2>&1; then
    HASH_TOOL="shasum"
else
    fail "sha256sum or shasum is required to verify downloads"
fi

fetch_to_file() {
    url="$1"
    out="$2"
    if [ "$FETCHER" = "curl" ]; then
        curl -fsSL --proto '=https' --tlsv1.2 -o "$out" "$url"
    else
        wget -qO "$out" "$url"
    fi
}

fetch_text() {
    url="$1"
    if [ "$FETCHER" = "curl" ]; then
        curl -fsSL --proto '=https' --tlsv1.2 "$url"
    else
        wget -qO- "$url"
    fi
}

sha256_file() {
    if [ "$HASH_TOOL" = "sha256sum" ]; then
        sha256sum "$1" | awk '{print $1}'
    else
        shasum -a 256 "$1" | awk '{print $1}'
    fi
}

OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
case "$OS" in
    linux|darwin) ;;
    *) fail "unsupported operating system: $OS (handline supports Linux and macOS)" ;;
esac

ARCH="$(uname -m)"
case "$ARCH" in
    x86_64|amd64) ARCH="amd64" ;;
    arm64|aarch64) ARCH="arm64" ;;
    *) fail "unsupported architecture: $ARCH (handline supports amd64 and arm64)" ;;
esac

if [ -z "$VERSION" ]; then
    API_URL="https://api.github.com/repos/${REPO}/releases/latest"
    RELEASE_JSON="$(fetch_text "$API_URL")" || fail "failed to query latest release from ${API_URL} (pass --version <tag> for pre-releases)"
    VERSION="$(printf '%s\n' "$RELEASE_JSON" | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)"
    [ -n "$VERSION" ] || fail "could not determine latest release tag from ${API_URL}"
fi

case "$VERSION" in
    v*) VER_NO_V="${VERSION#v}" ;;
    *)
        VER_NO_V="$VERSION"
        VERSION="v${VERSION}"
        ;;
esac

case "$VERSION" in
    *[!A-Za-z0-9._+-]*)
        fail "invalid version tag: $VERSION"
        ;;
esac

ARCHIVE="handline_${VER_NO_V}_${OS}_${ARCH}.tar.gz"
BASE_URL="https://github.com/${REPO}/releases/download/${VERSION}"

TMP_DIR="$(mktemp -d)"
STAGE=""
cleanup() {
    rm -rf "$TMP_DIR"
    if [ -n "$STAGE" ]; then
        rm -f "$STAGE"
    fi
}
trap cleanup EXIT
trap 'cleanup; exit 130' INT
trap 'cleanup; exit 143' TERM

printf 'Downloading %s (%s/%s)...\n' "$VERSION" "$OS" "$ARCH"
fetch_to_file "${BASE_URL}/${ARCHIVE}" "${TMP_DIR}/${ARCHIVE}" || fail "failed to download ${BASE_URL}/${ARCHIVE}"
fetch_to_file "${BASE_URL}/checksums.txt" "${TMP_DIR}/checksums.txt" || fail "failed to download ${BASE_URL}/checksums.txt"

EXPECTED="$(awk -v f="$ARCHIVE" '$2 == f || $2 == ("*" f) { print $1; exit }' "${TMP_DIR}/checksums.txt")"
[ -n "$EXPECTED" ] || fail "checksum for ${ARCHIVE} not found in checksums.txt"

ACTUAL="$(sha256_file "${TMP_DIR}/${ARCHIVE}")"
if [ "$ACTUAL" != "$EXPECTED" ]; then
    fail "checksum mismatch for ${ARCHIVE} (expected ${EXPECTED}, got ${ACTUAL})"
fi
printf 'Verified SHA-256: %s\n' "$ACTUAL"

tar -xzf "${TMP_DIR}/${ARCHIVE}" -C "$TMP_DIR" handline || fail "failed to extract handline from ${ARCHIVE}"
[ -f "${TMP_DIR}/handline" ] || fail "handline binary missing from ${ARCHIVE}"

mkdir -p "$INSTALL_DIR" || fail "could not create ${INSTALL_DIR}"
DEST="${INSTALL_DIR}/handline"
if [ -d "$DEST" ]; then
    fail "cannot overwrite directory at ${DEST}"
fi
STAGE="${INSTALL_DIR}/.handline.tmp.$$"
cp "${TMP_DIR}/handline" "$STAGE"
chmod 0755 "$STAGE"
mv -f "$STAGE" "$DEST"
STAGE=""

printf 'Installed handline %s to %s\n' "$VERSION" "$DEST"

case ":${PATH}:" in
    *":${INSTALL_DIR}:"*)
        printf '\nNext step:\n  handline up\n'
        ;;
    *)
        printf '\n%s is not in your PATH yet. Add it with:\n' "$INSTALL_DIR"
        printf '  export PATH="%s:$%s"\n' "$INSTALL_DIR" "PATH"
        printf '\nThen start the service:\n  "%s" up\n' "$DEST"
        ;;
esac
