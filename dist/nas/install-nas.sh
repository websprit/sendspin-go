#!/usr/bin/env bash
# Install or upgrade sendspin-server on a Linux NAS (x86_64 or arm64).
# Supports --prefix for staging/dry-run verification without touching host /etc.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DIST_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"

BIN_PATH=""
PREFIX=""
DRY_RUN=0
ENABLE_SERVICE=1

usage() {
    cat <<EOF
Usage: $0 --bin /path/to/sendspin-server [options]

Options:
  --bin PATH          Path to compiled sendspin-server binary (required)
  --prefix DIR        Stage installation under DIR instead of / (for testing/packaging)
  --no-enable         Install files without running systemctl enable/restart
  --dry-run           Print actions without modifying the filesystem
  -h, --help          Show this help
EOF
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --bin) BIN_PATH="${2:-}"; shift 2 ;;
        --prefix) PREFIX="${2:-}"; shift 2 ;;
        --no-enable) ENABLE_SERVICE=0; shift ;;
        --dry-run) DRY_RUN=1; shift ;;
        -h|--help) usage; exit 0 ;;
        *) echo "Unknown option: $1" >&2; usage; exit 1 ;;
    esac
done

if [[ -z "${BIN_PATH}" || ! -f "${BIN_PATH}" ]]; then
    echo "Error: --bin must point to an existing sendspin-server binary" >&2
    exit 1
fi

run() {
    if [[ "${DRY_RUN}" -eq 1 ]]; then
        printf '[dry-run]'
        printf ' %q' "$@"
        printf '\n'
    else
        "$@"
    fi
}

BIN_DST="${PREFIX}/usr/local/bin/sendspin-server"
ETC_DIR="${PREFIX}/etc/sendspin"
DEFAULT_DIR="${PREFIX}/etc/default"
STATE_DIR="${PREFIX}/var/lib/sendspin"
UNIT_DIR="${PREFIX}/etc/systemd/system"

run install -d -m 0755 "$(dirname "${BIN_DST}")" "${ETC_DIR}" "${DEFAULT_DIR}" "${STATE_DIR}" "${UNIT_DIR}"
run install -m 0755 "${BIN_PATH}" "${BIN_DST}"

if [[ ! -f "${ETC_DIR}/server.yaml" ]]; then
    run install -m 0640 "${DIST_DIR}/config/server.nas-multiroom.yaml.example" "${ETC_DIR}/server.yaml"
    echo "Installed initial config: ${ETC_DIR}/server.yaml (remember to replace control_token!)"
else
    echo "Preserving existing config: ${ETC_DIR}/server.yaml"
fi

if [[ ! -f "${DEFAULT_DIR}/sendspin-server" ]]; then
    run install -m 0644 "${DIST_DIR}/systemd/sendspin-server.env" "${DEFAULT_DIR}/sendspin-server"
fi

run install -m 0644 "${DIST_DIR}/systemd/sendspin-server.service" "${UNIT_DIR}/sendspin-server.service"

if [[ -z "${PREFIX}" && "${ENABLE_SERVICE}" -eq 1 && -x "$(command -v systemctl || true)" ]]; then
    run systemctl daemon-reload
    run systemctl enable sendspin-server.service
    echo "Enabled sendspin-server.service. Update /etc/sendspin/server.yaml then run: systemctl restart sendspin-server"
else
    echo "Staged sendspin-server installation under '${PREFIX:-/}' (systemctl skipped)."
fi
