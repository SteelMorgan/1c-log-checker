#!/bin/sh
set -eu

fail() { echo "[entrypoint] $*" >&2; exit 1; }

# Файл данных не исполняется как shell: секреты задаются только путями к файлам.
validate_source() {
    [ -n "$id" ] && [ -n "$host" ] && [ -n "$user" ] || fail "source: missing id/host/user"
    case "$id" in *[!a-zA-Z0-9_-]*) fail "invalid source id";; esac
    case "$host" in -*|*[!a-zA-Z0-9._-]*) fail "$id: invalid hostname (IPv6 literals unsupported)";; esac
    case "$user" in -*|*[!a-zA-Z0-9_-]*) fail "$id: invalid SSH user";; esac
    case "$port" in ''|*[!0-9]*|??????*) fail "$id: invalid port";; esac
    [ "$port" -ge 1 ] && [ "$port" -le 65535 ] || fail "$id: invalid port"
    [ -z "$extra" ] || fail "$id: too many fields"
    case "$key" in /*) ;; *) fail "$id: key path must be absolute";; esac
    for path in "$known" "$root" "$srv" "$tech"; do
        [ -n "$path" ] || continue
        case "$path" in /*) ;; *) fail "$id: paths must be absolute";; esac
        case "$path" in *[[:space:],\;\|]*|*//*|*/../*|*/..|*/./*|*/.) fail "$id: invalid path";; esac
    done
    case "$root" in /mnt|/mnt/*) ;; *) fail "$id: root must be /mnt or below /mnt";; esac
    case "$root" in *[!a-zA-Z0-9_./-]*) fail "$id: invalid mount root";; esac
    case "$root" in */) fail "$id: root must not end with slash";; esac
    [ -n "$srv$tech" ] || fail "$id: no remote directories"
    [ -f "$key" ] && [ -r "$key" ] || fail "$id: SSH key missing/unreadable"
    [ -s "$known" ] && [ -r "$known" ] || fail "$id: known_hosts missing/empty/unreadable"
}

mount_source() {
    # Копия с 0600 нужна также для старых Docker Desktop mounts с широкими mode.
    cp "$key" "$runtime/$id.key"
    chmod 600 "$runtime/$id.key"
    for kind in srvinfo techlog; do
        case "$kind" in srvinfo) remote=$srv;; techlog) remote=$tech;; esac
        [ -n "$remote" ] || continue
        target="$root/$kind"
        mkdir -p "$target"
        mountpoint -q "$target" && fail "$id: mount target already occupied: $target"
        echo "[entrypoint] mounting source=$id kind=$kind"
        # sshfs сам использует SFTP; shell/echo не нужны SFTP-only пользователю.
        sshfs "$user@$host:$remote" "$target" -p "$port" \
            -o "IdentityFile=$runtime/$id.key" \
            -o "UserKnownHostsFile=$known" \
            -o StrictHostKeyChecking=yes -o BatchMode=yes -o IdentitiesOnly=yes \
            -o ConnectTimeout=10 -o ConnectionAttempts=3 \
            -o allow_other -o ro -o uid=0 -o gid=0 -o umask=0022 \
            -o reconnect -o ServerAliveInterval=15 -o ServerAliveCountMax=3 \
            || fail "$id: SSHFS connection failed"
        mountpoint -q "$target" || fail "$id: mount verification failed"
        case "$kind" in
            srvinfo) event_dirs="${event_dirs:+$event_dirs;}$target";;
            techlog) tech_dirs="${tech_dirs:+$tech_dirs;}$target";;
        esac
    done
}

main() {
    if [ -z "${ONEC_SOURCES_FILE:-}" ] && { [ -z "${ONEC_VM_IP:-}" ] || [ -z "${ONEC_VM_USER:-}" ]; }; then
        exec /app/parser "$@"
    fi
    umask 077
    runtime=$(mktemp -d "${TMPDIR:-/tmp}/onec-parser-ssh.XXXXXX")
    # При exec ключи нужны для reconnect; каталог размещается на tmpfs /tmp.
    trap 'rm -f "$runtime"/*.key "$runtime/sources"; rmdir "$runtime"' EXIT
    if [ -n "${ONEC_SOURCES_FILE:-}" ]; then
        [ -r "$ONEC_SOURCES_FILE" ] || fail "sources file unreadable"
        cp "$ONEC_SOURCES_FILE" "$runtime/sources"
    else
        key=${ONEC_SSH_KEY_FILE:-/mnt/work_data/${ONEC_SSH_KEY_PATH:-}}
        printf '%s|%s|%s|%s|%s|%s|%s|%s|%s\n' \
            legacy "$ONEC_VM_IP" "${ONEC_SSH_PORT:-22}" "$ONEC_VM_USER" \
            "$key" "${ONEC_KNOWN_HOSTS_FILE:-/root/.ssh/known_hosts}" \
            "${ONEC_SRVINFO_REMOTE:-}" "${ONEC_TECHLOG_REMOTE:-}" /mnt > "$runtime/sources"
    fi

    # Не принимаем лишние пустые колонки и переносы внутри полей.
    awk -F '|' '/^#/ || /^$/ {next} NF != 9 {exit 1}' "$runtime/sources" \
        || fail "sources: expected exactly nine fields per line"
    # Проверяем весь список до первого подключения.
    ids='|'; targets=''; count=0
    while IFS='|' read -r id host port user key known srv tech root extra || [ -n "$id$host$port$user$key$known$srv$tech$root$extra" ]; do
        case "$id" in \#*) continue;; esac
        if [ -z "$id$host$port$user$key$known$srv$tech$root$extra" ]; then continue; fi
        validate_source
        case "$ids" in *"|$id|"*) fail "$id: duplicate source id";; esac
        ids="$ids$id|"; count=$((count + 1))
        for kind in srvinfo techlog; do
            case "$kind" in srvinfo) remote=$srv;; techlog) remote=$tech;; esac
            [ -n "$remote" ] || continue
            target="$root/$kind"
            for previous in $targets; do
                case "$target/" in "$previous/"*) fail "$id: overlapping mount roots";; esac
                case "$previous/" in "$target/"*) fail "$id: overlapping mount roots";; esac
            done
            targets="$targets $target"
        done
    done < "$runtime/sources"
    [ "$count" -gt 0 ] || fail "sources file has no sources"

    event_dirs=''; tech_dirs=''
    while IFS='|' read -r id host port user key known srv tech root extra || [ -n "$id$host$port$user$key$known$srv$tech$root$extra" ]; do
        case "$id" in ''|\#*) continue;; esac
        mount_source
    done < "$runtime/sources"
    if [ -n "${ONEC_SOURCES_FILE:-}" ]; then
        # Manifest заменяет списки, чтобы не читать один mount дважды.
        LOG_DIRS=$event_dirs; TECHLOG_DIRS=$tech_dirs
        export LOG_DIRS TECHLOG_DIRS
    fi
    exec /app/parser "$@"
}

main "$@"
