#!/usr/bin/env bash
# Install or update whatsapp-mcp as a systemd service for a local agent.
#
# The service runs as its own user, so the agent can reach WhatsApp history
# only through the MCP tools and never reads the session keys or the database:
#
#   own user      whatsappmcp, no login shell, no sudo
#   own directory /var/lib/whatsapp-mcp, mode 700, owned by that user
#   own port      8787 by default, bound to 127.0.0.1 only
#   media cache   10GiB by default (--media-cache-max 0 disables eviction)
#   token         /etc/whatsapp-mcp/token, readable by root and the agent's
#                 user only, handed to the service with LoadCredential so it
#                 never appears in ps or in the unit file
#
# Run it again to update: it downloads the release, verifies it, replaces the
# binary and restarts the service, keeping the token, config, and data.
#
# Usage:  sudo bash install.sh [--client-user hermes] [--port 8787]
#                              [--transcribe off|local|groq] [--lang pt]
#                              [--model NAME] [--media-cache-max 10GiB]
#                              [--version latest|vX.Y.Z] [--binary PATH]

set -euo pipefail

REPO=victorgmbraga/whatsapp-mcp
USER_NAME=whatsappmcp
DATA_DIR=/var/lib/whatsapp-mcp
CONF_DIR=/etc/whatsapp-mcp
TOKEN_FILE=${CONF_DIR}/token
ENV_FILE=${CONF_DIR}/env
INSTALL_CONF=${CONF_DIR}/install.conf
BIN=/usr/local/bin/whatsapp-mcp
UNIT=/etc/systemd/system/whatsapp-mcp.service

PORT=8787
CLIENT_USER=hermes
TRANSCRIBE=off
LANG_HINT=""
MODEL=""
MEDIA_CACHE_MAX=10GiB
VERSION=latest
LOCAL_BINARY=""

TMP=""
CONF_TMP=""
cleanup() {
  if [[ -n $TMP ]]; then
    rm -rf "$TMP"
  fi
  if [[ -n $CONF_TMP ]]; then
    rm -f "$CONF_TMP"
  fi
}
trap cleanup EXIT

fail() { echo "error: $*" >&2; exit 1; }

# Safely load previously persisted options without evaluating arbitrary shell.
load_install_conf() {
  local conf_file=$1
  local line key val
  local dq_re='^"([^"]*)"$'
  local sq_re="^'([^']*)'$"

  [[ -f $conf_file ]] || return 0
  if [[ ! -r $conf_file ]]; then
    [[ $EUID -eq 0 ]] || fail "run with sudo"
    fail "cannot read ${conf_file}"
  fi

  while IFS= read -r line || [[ -n $line ]]; do
    line=${line%$'\r'}
    [[ -z ${line//[[:space:]]/} ]] && continue
    [[ $line =~ ^[[:space:]]*# ]] && continue
    [[ $line == *=* ]] || continue

    key=${line%%=*}
    val=${line#*=}
    key=${key#"${key%%[![:space:]]*}"}
    key=${key%"${key##*[![:space:]]}"}
    val=${val#"${val%%[![:space:]]*}"}
    val=${val%"${val##*[![:space:]]}"}

    if [[ $val =~ $dq_re || $val =~ $sq_re ]]; then
      val=${BASH_REMATCH[1]}
    fi

    case $key in
      PORT) PORT=$val ;;
      CLIENT_USER) CLIENT_USER=$val ;;
      TRANSCRIBE) TRANSCRIBE=$val ;;
      LANG_HINT) LANG_HINT=$val ;;
      MODEL) MODEL=$val ;;
      MEDIA_CACHE_MAX) MEDIA_CACHE_MAX=$val ;;
      *) ;;
    esac
  done < "$conf_file"
}

validate_options() {
  local port_re='^[1-9][0-9]{0,4}$'
  local user_re='^[a-zA-Z0-9._-]+$'
  local lang_re='^[a-zA-Z]{2,3}(-[a-zA-Z0-9]+)?$'
  local model_re='^[a-zA-Z0-9._:/-]+$'
  local cache_re='^[0-9]+([bB]|[KMGTkmgt][iI]?[bB]?)?$'
  local version_re='^[a-zA-Z0-9._+-]+$'

  if [[ ! $PORT =~ $port_re ]] || (( PORT < 1 || PORT > 65535 )); then
    fail "--port must be an integer between 1 and 65535"
  fi
  if [[ -z $CLIENT_USER || ! $CLIENT_USER =~ $user_re ]]; then
    fail "--client-user must be a valid username"
  fi
  case $TRANSCRIBE in
    off|local|groq) ;;
    *) fail "--transcribe must be off, local or groq" ;;
  esac
  if [[ -n $LANG_HINT && ! $LANG_HINT =~ $lang_re ]]; then
    fail "--lang must be empty or match ${lang_re}"
  fi
  if [[ -n $MODEL && ! $MODEL =~ $model_re ]]; then
    fail "--model must be empty or match ${model_re}"
  fi
  if [[ ! $MEDIA_CACHE_MAX =~ $cache_re ]]; then
    fail "--media-cache-max must be 0 or a size like 10GiB"
  fi
  if [[ -z $LOCAL_BINARY && ! $VERSION =~ $version_re ]]; then
    fail "--version must be 'latest' or a valid release tag"
  fi
}

write_install_conf() {
  CONF_TMP=$(mktemp "${CONF_DIR}/.install.conf.XXXXXX")
  (
    umask 077
    cat > "$CONF_TMP" <<CONF
# Saved by whatsapp-mcp install.sh; reused as defaults on update.
PORT="${PORT}"
CLIENT_USER="${CLIENT_USER}"
TRANSCRIBE="${TRANSCRIBE}"
LANG_HINT="${LANG_HINT}"
MODEL="${MODEL}"
MEDIA_CACHE_MAX="${MEDIA_CACHE_MAX}"
CONF
  ) || fail "failed to write ${INSTALL_CONF}"
  chown root:root "$CONF_TMP"
  chmod 0600 "$CONF_TMP"
  mv -f "$CONF_TMP" "$INSTALL_CONF"
  CONF_TMP=""
}

load_install_conf "$INSTALL_CONF"
PREV_TRANSCRIBE=$TRANSCRIBE
MODEL_SET=0
LANG_SET=0

while [[ $# -gt 0 ]]; do
  case $1 in
    --port|--client-user|--transcribe|--lang|--model|--media-cache-max|--version|--binary)
      [[ $# -ge 2 ]] || fail "missing argument for $1"
      case $1 in
        --port) PORT=$2 ;;
        --client-user) CLIENT_USER=$2 ;;
        --transcribe) TRANSCRIBE=$2 ;;
        --lang) LANG_HINT=$2; LANG_SET=1 ;;
        --model) MODEL=$2; MODEL_SET=1 ;;
        --media-cache-max) MEDIA_CACHE_MAX=$2 ;;
        --version) VERSION=$2 ;;
        --binary) LOCAL_BINARY=$2 ;;
      esac
      shift 2
      ;;
    *) fail "unknown argument: $1" ;;
  esac
done

# Switching transcription providers must not carry over an incompatible model
# name from the previous provider (for example, local "small" into groq).
if [[ $TRANSCRIBE != "$PREV_TRANSCRIBE" && $MODEL_SET -eq 0 ]]; then
  MODEL=""
fi
if [[ $TRANSCRIBE == off ]]; then
  if [[ $MODEL_SET -eq 0 ]]; then MODEL=""; fi
  if [[ $LANG_SET -eq 0 ]]; then LANG_HINT=""; fi
fi

validate_options

[[ $EUID -eq 0 ]] || fail "run with sudo"
id -u "$CLIENT_USER" >/dev/null 2>&1 || fail "user ${CLIENT_USER} does not exist. Pass the agent's user with --client-user"

# Refuse rather than fight for a port something else holds, unless it is this
# service holding it, which is the update case.
if ss -ltnp 2>/dev/null | grep -E "(:|])${PORT}[[:space:]]" | grep -vq whatsapp-mcp; then
  fail "port ${PORT} is already in use. Pick another with --port"
fi

# Local transcription runs the openai-whisper command inside the service, so
# it has to be installed system-wide: the service cannot see any home folder.
if [[ $TRANSCRIBE == local ]]; then
  command -v whisper >/dev/null || fail "--transcribe local needs the openai-whisper 'whisper' command on the system PATH, for example in /usr/local/bin"
  command -v ffmpeg >/dev/null || fail "--transcribe local needs ffmpeg: apt install ffmpeg"
fi

echo "==> installing the binary"
TMP=$(mktemp -d)
if [[ -n $LOCAL_BINARY ]]; then
  [[ -f $LOCAL_BINARY ]] || fail "no file at ${LOCAL_BINARY}"
  cp "$LOCAL_BINARY" "$TMP/whatsapp-mcp"
else
  [[ $(uname -m) == x86_64 ]] || fail "releases are built for linux_amd64 only. Build the binary and pass --binary"
  ASSET=whatsapp-mcp_linux_amd64.tar.gz
  if [[ $VERSION == latest ]]; then
    URL="https://github.com/${REPO}/releases/latest/download"
  else
    URL="https://github.com/${REPO}/releases/download/${VERSION}"
  fi
  curl -fsSL -o "$TMP/$ASSET" "$URL/$ASSET"
  curl -fsSL -o "$TMP/SHA256SUMS" "$URL/SHA256SUMS"
  # Nothing is installed unless the archive matches the published checksum.
  (cd "$TMP" && grep " ${ASSET}\$" SHA256SUMS | sha256sum -c --quiet -) || fail "checksum mismatch for ${ASSET}"
  tar -xzf "$TMP/$ASSET" -C "$TMP"
fi
install -m 0755 -o root -g root "$TMP/whatsapp-mcp" "$BIN"
echo "    $("$BIN" version)"

echo "==> service user and data directory"
id -u "$USER_NAME" >/dev/null 2>&1 || useradd --system --no-create-home --shell /usr/sbin/nologin "$USER_NAME"
install -d -m 0700 -o "$USER_NAME" -g "$USER_NAME" "$DATA_DIR"

echo "==> token and environment"
install -d -m 0755 -o root -g root "$CONF_DIR"
if [[ ! -s $TOKEN_FILE ]]; then
  ( umask 077; printf 'wamcp_%s\n' "$(openssl rand -hex 32)" > "$TOKEN_FILE" )
fi
# Root owns it and the agent's group may read it. The service itself gets a
# private copy through LoadCredential, so it needs no access to this file.
chown "root:${CLIENT_USER}" "$TOKEN_FILE"
chmod 0640 "$TOKEN_FILE"

if [[ ! -f $ENV_FILE ]]; then
  ( umask 077; cat > "$ENV_FILE" <<'ENV'
# Read by whatsapp-mcp.service. Root only.
# Needed only with --transcribe groq.
GROQ_API_KEY=
ENV
  )
fi
chown root:root "$ENV_FILE"
chmod 0600 "$ENV_FILE"

EXTRA_ARGS=""
EXTRA_ENV=""
EXTRA_HARDENING="MemoryDenyWriteExecute=true"
MEMORY_MAX=512M
case $TRANSCRIBE in
  groq)
    EXTRA_ARGS="--transcribe groq"
    if [[ -n $MODEL ]]; then EXTRA_ARGS="${EXTRA_ARGS} --transcribe-model ${MODEL}"; fi
    grep -Eq '^GROQ_API_KEY=.+' "$ENV_FILE" || echo "    note: set GROQ_API_KEY in ${ENV_FILE} before starting, or the service will refuse to start"
    ;;
  local)
    # openai-whisper defaults to turbo, too big for a CPU and this memory
    # cap. small is a fair trade of accuracy for speed on a server.
    EXTRA_ARGS="--transcribe local --transcribe-model ${MODEL:-small}"
    # whisper downloads its model into $XDG_CACHE_HOME/whisper on first use,
    # and the only writable place this service has is its data directory.
    EXTRA_ENV="Environment=HOME=${DATA_DIR} XDG_CACHE_HOME=${DATA_DIR}/cache"
    # Python/PyTorch ctypes and JIT paths may require writable+executable pages.
    EXTRA_HARDENING=""
    MEMORY_MAX=4G
    ;;
esac
if [[ $TRANSCRIBE != off && -n $LANG_HINT ]]; then
  EXTRA_ARGS="${EXTRA_ARGS:+${EXTRA_ARGS} }--transcribe-lang ${LANG_HINT}"
fi

echo "==> systemd unit"
cat > "$UNIT" <<UNIT
[Unit]
Description=WhatsApp MCP server (read-only) for ${CLIENT_USER}
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=${USER_NAME}
Group=${USER_NAME}
EnvironmentFile=${ENV_FILE}
${EXTRA_ENV}
LoadCredential=token:${TOKEN_FILE}
ExecStart=${BIN} --http 127.0.0.1:${PORT} --token-file %d/token --data-dir ${DATA_DIR} --media-cache-max "${MEDIA_CACHE_MAX}"${EXTRA_ARGS:+ ${EXTRA_ARGS}}
Restart=always
RestartSec=10

# Hardening. This process holds the WhatsApp session keys, so it gets no more
# of the system than it needs.
UMask=0077
NoNewPrivileges=true
CapabilityBoundingSet=
PrivateTmp=true
PrivateDevices=true
ProtectSystem=strict
ProtectHome=true
ProtectProc=invisible
ProcSubset=pid
ReadWritePaths=${DATA_DIR}
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectKernelLogs=true
ProtectControlGroups=true
ProtectClock=true
ProtectHostname=true
RestrictNamespaces=true
RestrictSUIDSGID=true
LockPersonality=true
RestrictRealtime=true
SystemCallArchitectures=native
SystemCallFilter=@system-service
SystemCallFilter=~@privileged @resources
${EXTRA_HARDENING}
RestrictAddressFamilies=AF_INET AF_INET6
MemoryMax=${MEMORY_MAX}
TimeoutStopSec=30

[Install]
WantedBy=multi-user.target
UNIT

write_install_conf

systemctl daemon-reload
systemctl enable whatsapp-mcp >/dev/null 2>&1 || true
systemctl try-restart whatsapp-mcp

cat <<DONE

Installed. If this is the first install, the service is not running yet,
because WhatsApp has to be linked with a QR code first.

  1. Link it, once:

       sudo -u ${USER_NAME} ${BIN} login --data-dir ${DATA_DIR}

     Scan the QR with WhatsApp: Settings, Linked Devices, Link a Device.

  2. Start it:

       sudo systemctl start whatsapp-mcp
       systemctl status whatsapp-mcp
       curl -s http://127.0.0.1:${PORT}/healthz

  3. Point ${CLIENT_USER}'s agent at it:

       URL     http://127.0.0.1:${PORT}/
       Header  Authorization: Bearer <contents of ${TOKEN_FILE}>

     ${CLIENT_USER} can read the token with: cat ${TOKEN_FILE}

It listens on 127.0.0.1:${PORT} only and cannot send WhatsApp messages.

DONE
