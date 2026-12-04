#!/usr/bin/env bash
#
# tolato-agent installer
#
# Usage (typically via the command shown in the Web UI):
#   curl -fsSL http://<server>/install.sh | bash -s -- --token <token> --server <host:port>
#
# Optional flags:
#   --node-exporter.enabled  enable the embedded upstream node_exporter
#   --binary <path>          install from a local agent binary instead of downloading
#   --skip-download          reuse the agent already at $TOLATO_INSTALL_DIR/tolato-agent
#                            (only rewrite the service and restart it)
# Env overrides:
#   TOLATO_AGENT_VERSION   release tag to install (default: latest)
#   TOLATO_REPO            github repo slug       (default: momaek/tolato)
#   TOLATO_INSTALL_DIR     binary install dir     (default: /usr/local/bin)
#   TOLATO_DATA_DIR        agent data dir         (default: /var/lib/tolato)
#   TOLATO_DOWNLOAD_BASE   binary download base   (default: derived from --server,
#                                                  e.g. https://<server>/releases)

set -euo pipefail

REPO="${TOLATO_REPO:-momaek/tolato}"
BIN_NAME="tolato-agent"
INSTALL_DIR="${TOLATO_INSTALL_DIR:-/usr/local/bin}"
DATA_DIR="${TOLATO_DATA_DIR:-/var/lib/tolato}"
SERVICE_NAME="tolato-agent"
VERSION="${TOLATO_AGENT_VERSION:-latest}"

TOKEN=""
SERVER=""
NODE_EXPORTER_ARG=""
INTEGRATION_ARGS=""
LOCAL_BINARY=""
SKIP_DOWNLOAD=0

# ----- parse args -------------------------------------------------------------
while [[ $# -gt 0 ]]; do
  case "$1" in
    --token)    TOKEN="$2"; shift 2 ;;
    --token=*)  TOKEN="${1#*=}"; shift ;;
    --server)   SERVER="$2"; shift 2 ;;
    --server=*) SERVER="${1#*=}"; shift ;;
    --node-exporter.enabled) NODE_EXPORTER_ARG=" --node-exporter.enabled"; shift ;;
    --attestation.enabled) INTEGRATION_ARGS+=" --attestation.socket ${DATA_DIR}/attestation/agent.sock"; shift ;;
    --managed-services.enabled) INTEGRATION_ARGS+=" --managed-services.enabled"; shift ;;
    --binary)   LOCAL_BINARY="$2"; shift 2 ;;
    --binary=*) LOCAL_BINARY="${1#*=}"; shift ;;
    --skip-download) SKIP_DOWNLOAD=1; shift ;;
    -h|--help)
      sed -n '2,20p' "$0"; exit 0 ;;
    *) echo "unknown arg: $1" >&2; exit 1 ;;
  esac
done

[[ -z "$TOKEN"  ]] && { echo "error: --token is required"  >&2; exit 1; }
[[ -z "$SERVER" ]] && { echo "error: --server is required" >&2; exit 1; }
if [[ -n "$LOCAL_BINARY" && "$SKIP_DOWNLOAD" -eq 1 ]]; then
  echo "error: --binary and --skip-download are mutually exclusive" >&2; exit 1
fi

# ----- normalize server → ws URL ---------------------------------------------
case "$SERVER" in
  ws://*|wss://*) WS_URL="$SERVER" ;;
  http://*)       WS_URL="ws://${SERVER#http://}/ws/agent" ;;
  https://*)      WS_URL="wss://${SERVER#https://}/ws/agent" ;;
  *)              WS_URL="ws://${SERVER}/ws/agent" ;;
esac

# ----- detect os / arch -------------------------------------------------------
OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
case "$OS" in
  linux|darwin) ;;
  *) echo "error: unsupported OS: $OS" >&2; exit 1 ;;
esac

ARCH_RAW="$(uname -m)"
case "$ARCH_RAW" in
  x86_64|amd64)   ARCH="amd64" ;;
  aarch64|arm64)  ARCH="arm64" ;;
  *) echo "error: unsupported arch: $ARCH_RAW" >&2; exit 1 ;;
esac

# ----- require root or passwordless sudo --------------------------------------
# We refuse to continue without privilege instead of prompting: this script is
# usually piped from `curl | bash`, where stdin isn't a tty so a sudo password
# prompt would hang.
if [[ ${EUID:-$(id -u)} -eq 0 ]]; then
  SUDO=""
else
  if ! command -v sudo >/dev/null 2>&1; then
    echo "error: not running as root and 'sudo' is not installed." >&2
    echo "       re-run as root: su -c '<command>'" >&2
    exit 1
  fi
  if ! sudo -n true 2>/dev/null; then
    echo "error: sudo requires a password (or is not permitted for this user)." >&2
    echo "       re-run the install command prefixed with sudo, e.g.:" >&2
    echo "         curl -fsSL <url> | sudo bash -s -- --token ... --server ..." >&2
    exit 1
  fi
  SUDO="sudo"
fi

# ----- obtain binary ----------------------------------------------------------
TARGET="${INSTALL_DIR}/${BIN_NAME}"

# check_binary <path> [display name]: make sure the file is a tolato-agent that
# runs on this machine (right OS/arch) before we point systemd at it.
check_binary() {
  local ver
  if ! ver="$("$1" --version 2>/dev/null)"; then
    echo "error: ${2:-$1} does not run on this machine (wrong OS/arch, or not a tolato-agent binary?)" >&2
    exit 1
  fi
  echo ">>> agent version: ${ver}"
}

if [[ "$SKIP_DOWNLOAD" -eq 1 ]]; then
  if [[ ! -x "$TARGET" ]]; then
    echo "error: --skip-download given but ${TARGET} does not exist or is not executable" >&2
    exit 1
  fi
  echo ">>> reusing existing ${TARGET}"
  check_binary "$TARGET"
elif [[ -n "$LOCAL_BINARY" ]]; then
  if [[ ! -f "$LOCAL_BINARY" ]]; then
    echo "error: --binary ${LOCAL_BINARY}: no such file" >&2
    exit 1
  fi
  # Stage next to the target rather than in /tmp: the file may lack +x (e.g.
  # after scp) and /tmp is often mounted noexec, so verify the staged 0755
  # copy, then rename it into place atomically.
  STAGED="${TARGET}.new"
  trap "$SUDO rm -f '$STAGED'" EXIT
  $SUDO install -m 0755 "$LOCAL_BINARY" "$STAGED"
  check_binary "$STAGED" "$LOCAL_BINARY"
  $SUDO mv -f "$STAGED" "$TARGET"
  echo ">>> installed ${LOCAL_BINARY} to ${TARGET}"
else
  ASSET="${BIN_NAME}-${OS}-${ARCH}"

  # Pick a download base URL. Preference:
  #   1. TOLATO_DOWNLOAD_BASE env (manual override)
  #   2. derive from --server: use the tolato server itself as a mirror
  #      (it proxies GET /releases/* to github.com so agents in regions where
  #      github is blocked can still install).
  # We always also fall back to direct GitHub on failure, so older servers
  # without the /releases proxy still work.
  GH_BASE="https://github.com/${REPO}/releases"
  DOWNLOAD_BASE="${TOLATO_DOWNLOAD_BASE:-}"
  if [[ -z "$DOWNLOAD_BASE" ]]; then
    case "$SERVER" in
      http://*|https://*) DOWNLOAD_BASE="${SERVER%/}/releases" ;;
      ws://*)             DOWNLOAD_BASE="http://${SERVER#ws://}";  DOWNLOAD_BASE="${DOWNLOAD_BASE%/ws/agent}/releases" ;;
      wss://*)            DOWNLOAD_BASE="https://${SERVER#wss://}"; DOWNLOAD_BASE="${DOWNLOAD_BASE%/ws/agent}/releases" ;;
      *)                  DOWNLOAD_BASE="http://${SERVER%/}/releases" ;;
    esac
  fi

  if [[ "$VERSION" == "latest" ]]; then
    URL="${DOWNLOAD_BASE}/latest/download/${ASSET}"
    GH_URL="${GH_BASE}/latest/download/${ASSET}"
  else
    URL="${DOWNLOAD_BASE}/download/${VERSION}/${ASSET}"
    GH_URL="${GH_BASE}/download/${VERSION}/${ASSET}"
  fi

  TMP="$(mktemp -t tolato-agent.XXXXXX)"
  trap 'rm -f "$TMP"' EXIT

  download() {
    curl -fL --retry 3 --retry-delay 2 -o "$TMP" "$1"
  }

  echo ">>> downloading ${URL}"
  if ! download "$URL"; then
    if [[ "$URL" != "$GH_URL" ]]; then
      echo ">>> mirror failed, falling back to ${GH_URL}"
      if ! download "$GH_URL"; then
        echo "error: download failed from both mirror and github. Is a release published for ${OS}/${ARCH}?" >&2
        exit 1
      fi
    else
      echo "error: download failed. Is a release published for ${OS}/${ARCH}?" >&2
      exit 1
    fi
  fi

  $SUDO install -m 0755 "$TMP" "$TARGET"
  echo ">>> installed to ${TARGET}"
fi
$SUDO mkdir -p "$DATA_DIR"

# ----- systemd (linux) --------------------------------------------------------
if [[ "$OS" == "linux" ]] && command -v systemctl >/dev/null 2>&1; then
  UNIT_PATH="/etc/systemd/system/${SERVICE_NAME}.service"

  $SUDO tee "$UNIT_PATH" >/dev/null <<EOF
[Unit]
Description=Tolato Agent
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=root
ExecStart=${INSTALL_DIR}/${BIN_NAME} --server ${WS_URL} --token ${TOKEN} --data-dir ${DATA_DIR}${NODE_EXPORTER_ARG}${INTEGRATION_ARGS}
Restart=always
RestartSec=5
# Note: --token is only used on first run; subsequent restarts reuse the stored identity.

[Install]
WantedBy=multi-user.target
EOF

  $SUDO systemctl daemon-reload
  $SUDO systemctl enable "${SERVICE_NAME}"
  # restart, not just start: on a re-run the service is already up and would
  # otherwise keep the old binary and the old unit.
  $SUDO systemctl restart "${SERVICE_NAME}"
  echo ">>> service ${SERVICE_NAME} started"
  echo "    logs:   journalctl -u ${SERVICE_NAME} -f"
  echo "    status: systemctl status ${SERVICE_NAME}"
else
  cat <<EOF
>>> systemd not detected. Run manually:
    ${INSTALL_DIR}/${BIN_NAME} --server ${WS_URL} --token ${TOKEN} --data-dir ${DATA_DIR}${NODE_EXPORTER_ARG}${INTEGRATION_ARGS}
EOF
fi
