#!/bin/sh
set -e

SSH_KEY_SRC="/mnt/work_data/${ONEC_SSH_KEY_PATH}"
SSH_KEY="/tmp/id_ed25519"

run_mcp() {
    exec su-exec appuser:appgroup /app/mcp "$@"
}

# ++agent TASK-225 2026-10-19: отдельный writer не меняет readonly reader и DEV route.
PROD_MOUNT=/app/prod-techlog-config
PROD_RUNTIME=
PROD_MOUNTED=0
DEV_MOUNTED=0
DEV_KEY_COPIED=0
fail() { echo "[entrypoint] $1" >&2; exit 1; }
cleanup_failure() {
    code=$?
    trap - EXIT
    if [ "$PROD_MOUNTED" = 1 ]; then umount "$PROD_MOUNT" >/dev/null 2>&1 || true; fi
    if [ "$DEV_MOUNTED" = 1 ]; then umount /app/techlog-config >/dev/null 2>&1 || true; fi
    if [ "$DEV_KEY_COPIED" = 1 ]; then rm -f "$SSH_KEY"; fi
    if [ -n "$PROD_RUNTIME" ]; then rm -f "$PROD_RUNTIME/key"; rmdir "$PROD_RUNTIME" 2>/dev/null || true; fi
    exit "$code"
}
trap cleanup_failure EXIT
trap 'exit 1' HUP INT TERM

PROD_CONFIGURED=0
if [ -n "${ONEC_PROD_LOGCFG_HOST:-}${ONEC_PROD_LOGCFG_PORT:-}${ONEC_PROD_LOGCFG_KEY_FILE:-}${ONEC_PROD_LOGCFG_KNOWN_HOSTS_FILE:-}" ]; then
    PROD_CONFIGURED=1
    [ -n "${ONEC_PROD_LOGCFG_HOST:-}" ] || fail PROD_LOGCFG_HOST_REQUIRED
    case "$ONEC_PROD_LOGCFG_HOST" in -*|*[!a-zA-Z0-9._-]*) fail PROD_LOGCFG_HOST_INVALID;; esac
    PROD_PORT=${ONEC_PROD_LOGCFG_PORT:-22}
    case "$PROD_PORT" in ''|*[!0-9]*|??????*) fail PROD_LOGCFG_PORT_INVALID;; esac
    [ "$PROD_PORT" -ge 1 ] && [ "$PROD_PORT" -le 65535 ] || fail PROD_LOGCFG_PORT_INVALID
    for item in "${ONEC_PROD_LOGCFG_KEY_FILE:-}" "${ONEC_PROD_LOGCFG_KNOWN_HOSTS_FILE:-}"; do
        case "$item" in /*) ;; *) fail PROD_LOGCFG_ABSOLUTE_SECRET_PATH_REQUIRED;; esac
        [ -f "$item" ] && [ -r "$item" ] && [ -s "$item" ] || fail PROD_LOGCFG_SECRET_UNAVAILABLE
    done
    [ ! -L "$ONEC_PROD_LOGCFG_KEY_FILE" ] || fail PROD_LOGCFG_KEY_SYMLINK
    key_mode=$(stat -c %a "$ONEC_PROD_LOGCFG_KEY_FILE")
    case "$key_mode" in 400|600) ;; *) fail PROD_LOGCFG_KEY_MODE_INVALID;; esac
    mountpoint -q "$PROD_MOUNT" && fail PROD_LOGCFG_TARGET_OCCUPIED
    umask 077
    PROD_RUNTIME=$(mktemp -d /tmp/onec-mcp-prod-writer.XXXXXX)
    cp "$ONEC_PROD_LOGCFG_KEY_FILE" "$PROD_RUNTIME/key"
    chmod 600 "$PROD_RUNTIME/key"
fi
# --agent TASK-225 2026-10-19

if [ -z "$ONEC_VM_IP" ] || [ -z "$ONEC_VM_USER" ] || [ -z "$ONEC_TECHLOG_CONFIG_REMOTE" ]; then
    echo "[entrypoint] ONEC_VM_IP / ONEC_VM_USER / ONEC_TECHLOG_CONFIG_REMOTE not set - running MCP without sshfs"
else

cp "$SSH_KEY_SRC" "$SSH_KEY"
DEV_KEY_COPIED=1
chmod 600 "$SSH_KEY"

echo "[entrypoint] waiting for SSH on ${ONEC_VM_IP}..."
for i in $(seq 1 30); do
    if ssh -i "$SSH_KEY" -o StrictHostKeyChecking=no -o ConnectTimeout=2 \
           "${ONEC_VM_USER}@${ONEC_VM_IP}" "echo ok" >/dev/null 2>&1; then
        echo "[entrypoint] SSH is reachable"
        break
    fi
    if [ "$i" = "30" ]; then
        echo "[entrypoint] ERROR: cannot reach SSH on ${ONEC_VM_IP} after 60s"
        exit 1
    fi
    sleep 2
done

echo "[entrypoint] mounting techlog config: ${ONEC_VM_USER}@${ONEC_VM_IP}:${ONEC_TECHLOG_CONFIG_REMOTE} -> /app/techlog-config"
sshfs "${ONEC_VM_USER}@${ONEC_VM_IP}:${ONEC_TECHLOG_CONFIG_REMOTE}" "/app/techlog-config" \
    -o IdentityFile="$SSH_KEY" \
    -o StrictHostKeyChecking=no \
    -o UserKnownHostsFile=/dev/null \
    -o allow_other \
    -o uid=100 \
    -o gid=101 \
    -o umask=0022 \
    -o reconnect \
    -o ServerAliveInterval=15 \
    -o ServerAliveCountMax=3

DEV_MOUNTED=1
if ! mountpoint -q "/app/techlog-config"; then
    echo "[entrypoint] ERROR: techlog config mount failed"
    exit 1
fi

echo "[entrypoint] techlog config mounted OK"

fi

# ++agent TASK-225 2026-10-19: SFTP-only writer проверяется самим SSHFS, без remote shell.
if [ "$PROD_CONFIGURED" = 1 ]; then
    mkdir -p "$PROD_MOUNT"
    if ! sshfs "onec-logcfg-writer@$ONEC_PROD_LOGCFG_HOST:/config" "$PROD_MOUNT" -p "$PROD_PORT" \
        -o "IdentityFile=$PROD_RUNTIME/key" \
        -o "UserKnownHostsFile=$ONEC_PROD_LOGCFG_KNOWN_HOSTS_FILE" \
        -o StrictHostKeyChecking=yes -o BatchMode=yes -o IdentitiesOnly=yes \
        -o ConnectTimeout=5 -o ConnectionAttempts=1 \
        -o allow_other -o uid=100 -o gid=101 -o umask=0022 \
        -o reconnect -o ServerAliveInterval=15 -o ServerAliveCountMax=3; then
        fail PROD_LOGCFG_SFTP_MOUNT_FAILED
    fi
    PROD_MOUNTED=1
    mountpoint -q "$PROD_MOUNT" || fail PROD_LOGCFG_MOUNT_NOT_READY
    echo "[entrypoint] PROD logcfg writer mount ready"
fi
# Ключ остаётся 0600 для SSHFS reconnect; exec не запускает EXIT trap.
# --agent TASK-225 2026-10-19
run_mcp "$@"
