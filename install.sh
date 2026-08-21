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
    armv7l|armhf)        ARCH="arm-v7" ;;
    armv6l)              ARCH="arm-v6" ;;
    riscv64)             ARCH="riscv64" ;;
    loongarch64)         ARCH="loong64" ;;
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

# --- model config ------------------------------------------------------------
# If there's no config file and no DO_* env overrides, collect the first
# url/model/key interactively and write it to the XDG config home.

XDG_CONFIG_HOME="${XDG_CONFIG_HOME:-${HOME}/.config}"
CONFIG_DIR="${XDG_CONFIG_HOME}/do"
CONFIG_FILE="${CONFIG_DIR}/config.json"

# minimal JSON escaping so quotes/backslashes in values don't break the file
escape_json() {
    printf '%s' "$1" | sed 's/\\/\\\\/g; s/"/\\"/g'
}

if [ -f "$CONFIG_FILE" ] || [ -n "$DO_BASE_URL" ] || [ -n "$DO_API_KEY" ] || [ -n "$DO_MODEL" ]; then
    echo "model config: using existing config or env overrides"
elif [ ! -e /dev/tty ]; then
    echo "no model config found — set DO_BASE_URL/DO_API_KEY/DO_MODEL or create ${CONFIG_FILE}"
else
    echo
    echo "no model config found — let's set one up (or skip and use DO_BASE_URL/DO_API_KEY/DO_MODEL)."
    # read from /dev/tty: when run as `curl ... | sh` stdin is the pipe,
    # not the terminal, so prompt on the tty directly.
    TTY=/dev/tty

    printf "base_url [https://api.openai.com/v1]: "
    IFS= read -r BASE_URL < "$TTY"
    [ -z "$BASE_URL" ] && BASE_URL="https://api.openai.com/v1"

    printf "model [gpt-4o]: "
    IFS= read -r MODEL < "$TTY"
    [ -z "$MODEL" ] && MODEL="gpt-4o"

    printf "api_key: "
    stty -echo < "$TTY"
    trap 'stty echo < /dev/tty' EXIT INT TERM
    IFS= read -r API_KEY < "$TTY"
    stty echo < "$TTY"
    trap - EXIT INT TERM
    printf "\n"

    mkdir -p "$CONFIG_DIR"
    cat > "$CONFIG_FILE" <<EOF
{
  "presets": [
    {
      "name": "default",
      "base_url": "$(escape_json "$BASE_URL")",
      "api_key": "$(escape_json "$API_KEY")",
      "model": "$(escape_json "$MODEL")"
    }
  ]
}
EOF
    chmod 600 "$CONFIG_FILE"
    echo "wrote model config to ${CONFIG_FILE}"
fi

# --- path check --------------------------------------------------------------

case ":$PATH:" in
    *":${INSTALL_DIR}:"*) ;;
    *)
        cat <<EOF

  doit installed to ${DEST}, which is not on your PATH.
  Add this to your shell profile:

      export PATH="${INSTALL_DIR}:\$PATH"

EOF
        # offer to have doit wire up the PATH itself
        if [ -e /dev/tty ]; then
            printf "  Have doit add this to your shell profile? [Y/n] "
            IFS= read -r ANSWER < /dev/tty
            case "$ANSWER" in
                ""|[yY]|[yY][eE][sS])
                    "$DEST" "add ${INSTALL_DIR} to my PATH in my current shell's profile" \
                        || echo "  doit exited with an error — add the line above manually." >&2
                    ;;
            esac
        fi
        ;;
esac

echo "done! doit ${TAG} installed."
