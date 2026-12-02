#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${ROOT_DIR}"

EMULATOR_BIN="${ROOT_DIR}/bin/drive-emulator"
DRIVEWAY_BIN="${ROOT_DIR}/bin/driveway"
EMULATOR_DATA_DIR="${ROOT_DIR}/qa/data/emulator"
DRIVEWAY_DATA_DIR="${ROOT_DIR}/qa/data/driveway"
SYNC_DIR="${ROOT_DIR}/qa/sync"

EMULATOR_ADDR="${EMULATOR_ADDR:-127.0.0.1:8080}"
WEBUI_ADDR="${DRIVEWAY_WEBUI_ADDR:-127.0.0.1:8085}"
WEBUI_TOKEN="${DRIVEWAY_WEBUI_TOKEN:-qa-local-token}"
OAUTH_CALLBACK_ADDR="${DRIVEWAY_OAUTH_CALLBACK_ADDR:-127.0.0.1:8086}"

# Build binaries if missing or when go toolchain is available.
if [[ "${QA_NO_BUILD:-false}" != "true" ]] && command -v go >/dev/null 2>&1; then
  mkdir -p "${ROOT_DIR}/bin"
  CGO_ENABLED=0 go build -trimpath -o "${EMULATOR_BIN}" ./cmd/drive-emulator
  CGO_ENABLED=0 go build -trimpath -o "${DRIVEWAY_BIN}" ./cmd/driveway
else
  if [[ ! -x "${EMULATOR_BIN}" || ! -x "${DRIVEWAY_BIN}" ]]; then
    echo "Error: bin/drive-emulator and bin/driveway must exist when go is unavailable or QA_NO_BUILD=true" >&2
    exit 1
  fi
fi

mkdir -p \
  "${EMULATOR_DATA_DIR}" \
  "${DRIVEWAY_DATA_DIR}/config" \
  "${DRIVEWAY_DATA_DIR}/share" \
  "${DRIVEWAY_DATA_DIR}/run" \
  "${SYNC_DIR}"

EMULATOR_PID=""
DRIVEWAY_PID=""

cleanup() {
  local rc=$?
  trap - INT TERM EXIT
  if [[ -n "${DRIVEWAY_PID}" ]] && kill -0 "${DRIVEWAY_PID}" 2>/dev/null; then
    kill -TERM "${DRIVEWAY_PID}" 2>/dev/null || true
    wait "${DRIVEWAY_PID}" 2>/dev/null || true
  fi
  if [[ -n "${EMULATOR_PID}" ]] && kill -0 "${EMULATOR_PID}" 2>/dev/null; then
    kill -TERM "${EMULATOR_PID}" 2>/dev/null || true
    wait "${EMULATOR_PID}" 2>/dev/null || true
  fi
  exit "$rc"
}
trap cleanup INT TERM EXIT

"${EMULATOR_BIN}" \
  --addr "${EMULATOR_ADDR}" \
  --data-dir "${EMULATOR_DATA_DIR}" \
  --public-url "${EMULATOR_PUBLIC_URL:-http://${EMULATOR_ADDR}}" \
  --default-account "${EMULATOR_DEFAULT_ACCOUNT:-qa@example.com}" \
  --auto-approve-oauth="${EMULATOR_AUTO_APPROVE_OAUTH:-true}" &
EMULATOR_PID=$!

# Wait for emulator health before launching driveway bootstrap.
emu_ready=false
for _ in $(seq 1 30); do
  if ! kill -0 "${EMULATOR_PID}" 2>/dev/null; then
    echo "Error: drive-emulator exited unexpectedly" >&2
    exit 1
  fi
  if curl --noproxy '*' -sf "http://${EMULATOR_ADDR}/_admin/health" >/dev/null 2>&1; then
    emu_ready=true
    break
  fi
  sleep 0.5
done

if [[ "${emu_ready}" != "true" ]]; then
  echo "Error: drive-emulator did not become healthy" >&2
  exit 1
fi

DRIVEWAY_BIN="${DRIVEWAY_BIN}" \
EMULATOR_URL="http://${EMULATOR_ADDR}" \
EMULATOR_PUBLIC_URL="${EMULATOR_PUBLIC_URL:-http://${EMULATOR_ADDR}}" \
QA_ACCOUNTS="${QA_ACCOUNTS:-qa@example.com}" \
QA_PREAUTH="${QA_PREAUTH:-true}" \
QA_SYNC_DIR="${SYNC_DIR}" \
XDG_CONFIG_HOME="${DRIVEWAY_DATA_DIR}/config" \
XDG_DATA_HOME="${DRIVEWAY_DATA_DIR}/share" \
XDG_RUNTIME_DIR="${DRIVEWAY_DATA_DIR}/run" \
DRIVEWAY_DRIVE_BASE_URL="http://${EMULATOR_ADDR}/drive/v3" \
DRIVEWAY_DRIVE_UPLOAD_URL="http://${EMULATOR_ADDR}/upload/drive/v3" \
DRIVEWAY_WEBUI_ADDR="${WEBUI_ADDR}" \
DRIVEWAY_WEBUI_TOKEN="${WEBUI_TOKEN}" \
DRIVEWAY_OAUTH_CALLBACK_ADDR="${OAUTH_CALLBACK_ADDR}" \
DRIVEWAY_OAUTH_REDIRECT_HOST="${DRIVEWAY_OAUTH_REDIRECT_HOST:-127.0.0.1}" \
DRIVEWAY_DEBOUNCE_MS="${DRIVEWAY_DEBOUNCE_MS:-250}" \
  "${ROOT_DIR}/scripts/qa-bootstrap.sh" &
DRIVEWAY_PID=$!

# Wait briefly for Web UI readiness so the printed URL is immediately clickable.
for _ in $(seq 1 30); do
  if ! kill -0 "${DRIVEWAY_PID}" 2>/dev/null; then
    echo "Error: driveway exited unexpectedly" >&2
    exit 1
  fi
  if curl --noproxy '*' -sf "http://${WEBUI_ADDR}/auth?token=${WEBUI_TOKEN}" >/dev/null 2>&1; then
    break
  fi
  sleep 0.5
done

cat <<EOF

============================================================
driveway local QA stack is running:
  Web UI:      http://${WEBUI_ADDR}/auth?token=${WEBUI_TOKEN}
  Emulator:    http://${EMULATOR_ADDR}
  Sync folder: ./qa/sync (${SYNC_DIR})
Press Ctrl+C to stop both processes cleanly.
============================================================

EOF

wait -n "${DRIVEWAY_PID}" "${EMULATOR_PID}" 2>/dev/null || wait "${DRIVEWAY_PID}" 2>/dev/null || true
