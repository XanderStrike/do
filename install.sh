#!/bin/sh
# doit install script — curl ... | sh
# Detects platform, fetches the latest release, installs as "doit".
# Works for first-time installs and upgrades alike.

set -e

REPO="xanderstrike/do"
GITEA_API="https://git.standke.dev/api/v1"
GITEA_DL="https://git.standke.dev"

# --- detect platform ---------------------------------------------------------

OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
ARCH="$(uname -m)"

case "$OS" in
    darwin|linux) ;;
    *) echo "error: unsupported OS: $OS" >&2; exit 1 ;;
esac

case "$ARCH" in
    x86_64|amd64)        ARCH="amd64" ;;
    aarch64|arm64)       ARCH="arm64" ;;
    armv7l|armv6l|armhf) ARCH="arm-v7" ;;
    *) echo "error: unsupported architecture: $ARCH" >&2; exit 1 ;;
esac

ASSET="do-${OS}-${ARCH}"

# --- find the latest release -------------------------------------------------

echo "looking up latest release..."
TAG=$(curl -fsSL "${GITEA_API}/repos/${REPO}/releases/latest" \
    | grep -o '"tag_name":"[^"]*"' | head -1 | cut -d'"' -f4)

if [ -z "$TAG" ]; then
    echo "error: could not determine latest release" >&2
    exit 1
fi

echo "latest release: ${TAG}"

# --- pick install directory --------------------------------------------------

INSTALL_DIR="${DOIT_INSTALL_DIR:-${HOME}/.local/bin}"

if [ ! -d "$INSTALL_DIR" ]; then
    mkdir -p "$INSTALL_DIR"
fi

# --- download ----------------------------------------------------------------

URL="${GITEA_DL}/${REPO}/releases/download/${TAG}/${ASSET}"
TMPFILE="$(mktemp)"
trap 'rm -f "$TMPFILE"' EXIT

echo "downloading ${ASSET}..."
if ! curl -fSL --progress-bar -o "$TMPFILE" "$URL"; then
    echo "error: download failed — no binary for ${ASSET} in ${TAG}" >&2
    exit 1
fi

chmod +x "$TMPFILE"

# --- install -----------------------------------------------------------------

DEST="${INSTALL_DIR}/doit"

# if an existing install differs, note it's an upgrade
if [ -f "$DEST" ]; then
    echo "upgrading doit in ${INSTALL_DIR}"
else
    echo "installing doit to ${INSTALL_DIR}"
fi

mv "$TMPFILE" "$DEST"
trap - EXIT

# --- path check --------------------------------------------------------------

case ":$PATH:" in
    *":${INSTALL_DIR}:"*) ;;
    *) cat <<EOF

  doit installed to ${DEST}, which is not on your PATH.
  Add this to your shell profile:

      export PATH="${INSTALL_DIR}:\$PATH"

EOF
        ;;
esac

echo "done! doit ${TAG} installed."
