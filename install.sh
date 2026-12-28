#!/usr/bin/env bash

set -e

# Configuration
APP_NAME="govfs"
CLI_NAME="govfs-cli"
GITHUB_REPO="${GITHUB_REPO:-meteormin/govfs}"

OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
ARCH="$(uname -m | sed -e 's/x86_64/amd64/' -e 's/aarch64/arm64/')"
BIN_NAME="govfs-${OS}-${ARCH}"
CLI_BIN_NAME="govfs-cli-${OS}-${ARCH}"

# App Workspace
APP_DIR="$HOME/.$APP_NAME"
BIN_DIR="$APP_DIR/bin"
INSTALL_PATH="$BIN_DIR/$APP_NAME"
CLI_INSTALL_PATH="$BIN_DIR/$CLI_NAME"
CONFIG_PATH="$APP_DIR/config.toml"
NOTICE_NAME="THIRD_PARTY_NOTICES.txt"
NOTICE_PATH="$APP_DIR/$NOTICE_NAME"
BIN_URL="https://github.com/${GITHUB_REPO}/releases/latest/download/${BIN_NAME}"
CLI_BIN_URL="https://github.com/${GITHUB_REPO}/releases/latest/download/${CLI_BIN_NAME}"
CONFIG_URL="https://github.com/${GITHUB_REPO}/releases/latest/download/config.toml"
NOTICE_URL="https://github.com/${GITHUB_REPO}/releases/latest/download/$NOTICE_NAME"

echo "🚀 Starting installation for ${GITHUB_REPO}..."
echo "📍 Workspace: $APP_DIR"

echo "📦 Currently installed versions:"
if [[ -x "$INSTALL_PATH" ]]; then
    "$INSTALL_PATH" version || echo "⚠️  Could not determine $APP_NAME version."
else
    echo "$APP_NAME: not installed"
fi
if [[ -x "$CLI_INSTALL_PATH" ]]; then
    "$CLI_INSTALL_PATH" info || echo "⚠️  Could not determine $CLI_NAME version."
else
    echo "$CLI_NAME: not installed"
fi

echo "📁 Setup workspace directory..."
mkdir -p "$BIN_DIR"

if [[ -e "$CONFIG_PATH" ]]; then
    echo "ℹ️  Existing config.toml preserved: $CONFIG_PATH"
else
    echo "📥 Downloading config.toml from latest GitHub release..."
    if command -v curl >/dev/null 2>&1; then
        curl -sfL "$CONFIG_URL" -o "$CONFIG_PATH" || { echo "❌ Error: Failed to download config.toml."; exit 1; }
    else
        wget -qO "$CONFIG_PATH" "$CONFIG_URL" || { echo "❌ Error: Failed to download config.toml."; exit 1; }
    fi
fi

# 2. 서버 및 CLI 바이너리 다운로드 및 설치
TMP_DIR="$(mktemp -d "$BIN_DIR/.install.XXXXXXXX")"
TMP_BIN="$TMP_DIR/$BIN_NAME"
TMP_CLI_BIN="$TMP_DIR/$CLI_BIN_NAME"
TMP_NOTICE="$TMP_DIR/$NOTICE_NAME"
cleanup() {
    rm -f "$TMP_BIN" "$TMP_CLI_BIN" "$TMP_NOTICE"
    rmdir "$TMP_DIR"
}
trap cleanup EXIT

echo "📥 Downloading server binary ($BIN_NAME) from latest GitHub release..."
if command -v curl >/dev/null 2>&1; then
    curl -sfL "$BIN_URL" -o "$TMP_BIN" || { echo "❌ Error: Failed to download binary $BIN_NAME."; exit 1; }
else
    wget -qO "$TMP_BIN" "$BIN_URL" || { echo "❌ Error: Failed to download binary $BIN_NAME."; exit 1; }
fi

echo "📥 Downloading CLI binary ($CLI_BIN_NAME) from latest GitHub release..."
if command -v curl >/dev/null 2>&1; then
    curl -sfL "$CLI_BIN_URL" -o "$TMP_CLI_BIN" || { echo "❌ Error: Failed to download CLI binary $CLI_BIN_NAME."; exit 1; }
else
    wget -qO "$TMP_CLI_BIN" "$CLI_BIN_URL" || { echo "❌ Error: Failed to download CLI binary $CLI_BIN_NAME."; exit 1; }
fi

echo "📥 Downloading third-party notices..."
if ! (
    if command -v curl >/dev/null 2>&1; then
        curl -sfL "$NOTICE_URL" -o "$TMP_NOTICE"
    else
        wget -qO "$TMP_NOTICE" "$NOTICE_URL"
    fi
) || [[ ! -s "$TMP_NOTICE" ]]; then
    echo "❌ Error: Failed to download $NOTICE_NAME from the release."
    exit 1
fi

chmod +x "$TMP_BIN" "$TMP_CLI_BIN"
echo "📦 Versions to install:"
"$TMP_BIN" version
"$TMP_CLI_BIN" info

echo "⚙️  Installing binaries to $BIN_DIR..."
mv -f "$TMP_NOTICE" "$NOTICE_PATH"
mv -f "$TMP_BIN" "$INSTALL_PATH"
mv -f "$TMP_CLI_BIN" "$CLI_INSTALL_PATH"

echo "✅ Installation successful!"
echo "📄 Third-party notices: $NOTICE_PATH"
echo "📦 Installed versions:"
"$INSTALL_PATH" version
"$CLI_INSTALL_PATH" info
cat <<'PATH_HELP'

Add govfs to PATH using the instructions for your shell:

  Zsh, Bash, and POSIX sh — run in your current terminal:
    export PATH="$HOME/.govfs/bin:$PATH"

  To keep it for new terminals, add that line to:
    Zsh: ~/.zshrc
    Bash (interactive non-login): ~/.bashrc
    Bash (login): the first readable file among ~/.bash_profile,
                  ~/.bash_login, and ~/.profile (create ~/.bash_profile if needed)
    POSIX sh (login): ~/.profile

  Fish — run once to apply it now and keep it for new terminals:
    fish_add_path --move "$HOME/.govfs/bin"

Check versions with govfs version and govfs-cli info.
PATH_HELP
