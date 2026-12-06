#!/usr/bin/env bash
set -euo pipefail
umask 077

EMULATOR_URL="${EMULATOR_URL:-http://drive-emulator:8080}"
EMULATOR_PUBLIC_URL="${EMULATOR_PUBLIC_URL:-http://127.0.0.1:8080}"
QA_ACCOUNTS="${QA_ACCOUNTS:-qa@example.com}"
QA_PREAUTH="${QA_PREAUTH:-true}"
QA_SYNC_DIR="${QA_SYNC_DIR:-/sync}"
export XDG_CONFIG_HOME="${XDG_CONFIG_HOME:-/data/config}"
export XDG_DATA_HOME="${XDG_DATA_HOME:-/data/share}"
export XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-/data/run}"
DRIVEWAY_BIN="${DRIVEWAY_BIN:-driveway}"

EMULATOR_URL="${EMULATOR_URL%/}"
EMULATOR_PUBLIC_URL="${EMULATOR_PUBLIC_URL%/}"

CONFIG_DIR="${XDG_CONFIG_HOME}/driveway"
DATA_DIR="${XDG_DATA_HOME}/driveway"
CREDS_FILE="${CONFIG_DIR}/credentials.json"
CONFIG_FILE="${CONFIG_DIR}/config.json"

log() {
  printf '[qa-bootstrap] %s\n' "$*" >&2
}

json_escape() {
  local s="$1"
  s="${s//\\/\\\\}"
  s="${s//\"/\\\"}"
  s="${s//$'\n'/\\n}"
  s="${s//$'\r'/\\r}"
  s="${s//$'\t'/\\t}"
  printf '%s' "$s"
}

slugify_email() {
  local s
  s="$(printf '%s' "$1" \
    | tr '[:upper:]' '[:lower:]' \
    | sed -E 's/^[[:space:]]+|[[:space:]]+$//g; s/[^a-z0-9_]+/-/g; s/^[-_]+|[-_]+$//g')"
  if [[ -z "$s" || "$s" == "." || "$s" == ".." ]]; then
    s="default"
  fi
  printf '%s' "$s"
}

trim() {
  printf '%s' "$1" | sed -E 's/^[[:space:]]+|[[:space:]]+$//g'
}

# 1. Wait for drive-emulator health endpoint (up to 30s).
log "Waiting for emulator at ${EMULATOR_URL}/_admin/health..."
healthy=false
for _ in $(seq 1 30); do
  if curl --noproxy '*' -sf "${EMULATOR_URL}/_admin/health" >/dev/null 2>&1; then
    healthy=true
    break
  fi
  sleep 1
done

if [[ "$healthy" != "true" ]]; then
  log "ERROR: drive-emulator did not become healthy within 30s at ${EMULATOR_URL}/_admin/health"
  exit 1
fi

# 2. Prepare sync, config, data, and runtime directories.
mkdir -p "${QA_SYNC_DIR}" "${CONFIG_DIR}" "${DATA_DIR}" "${XDG_RUNTIME_DIR}"
chmod 700 "${CONFIG_DIR}" "${DATA_DIR}" "${XDG_RUNTIME_DIR}"

# Parse comma-separated QA_ACCOUNTS.
ACCOUNTS=()
IFS=',' read -ra RAW_ACCOUNTS <<< "${QA_ACCOUNTS}"
for raw in "${RAW_ACCOUNTS[@]}"; do
  email="$(trim "$raw")"
  if [[ -n "$email" ]]; then
    ACCOUNTS+=("$email")
  fi
done

# 3. Register each QA account in the emulator with deterministic tokens.
for email in "${ACCOUNTS[@]}"; do
  slug="$(slugify_email "$email")"
  access_tok="qa-access-${slug}"
  refresh_tok="qa-refresh-${slug}"
  payload="$(printf '{"email":"%s","access_token":"%s","refresh_token":"%s"}' \
    "$(json_escape "$email")" \
    "$(json_escape "$access_tok")" \
    "$(json_escape "$refresh_tok")")"
  curl --noproxy '*' -sf -X POST -H 'Content-Type: application/json' \
    -d "$payload" \
    "${EMULATOR_URL}/_admin/accounts" >/dev/null
  log "Registered emulator account ${email} (id=${slug})"
done

# 4. Write credentials.json if missing.
if [[ ! -f "${CREDS_FILE}" ]]; then
  cat > "${CREDS_FILE}" <<EOF
{
  "installed": {
    "client_id": "qa-client-id",
    "client_secret": "qa-client-secret",
    "auth_uri": "$(json_escape "${EMULATOR_PUBLIC_URL}/oauth/authorize")",
    "token_uri": "$(json_escape "${EMULATOR_URL}/oauth/token")"
  }
}
EOF
  chmod 600 "${CREDS_FILE}"
  log "Wrote ${CREDS_FILE}"
fi

# 5. Pre-authenticate accounts and write config.json on first boot when QA_PREAUTH=true.
if [[ "${QA_PREAUTH}" == "true" && ! -f "${CONFIG_FILE}" ]]; then
  accounts_json=""
  for email in "${ACCOUNTS[@]}"; do
    slug="$(slugify_email "$email")"
    acct_dir="${CONFIG_DIR}/accounts/${slug}"
    token_file="${acct_dir}/token.json"
    mkdir -p "${acct_dir}"
    chmod 700 "${acct_dir}"

    cat > "${token_file}" <<EOF
{
  "access_token": "$(json_escape "qa-access-${slug}")",
  "refresh_token": "$(json_escape "qa-refresh-${slug}")",
  "token_type": "Bearer",
  "expiry": "2099-01-01T00:00:00Z"
}
EOF
    chmod 600 "${token_file}"

    entry="$(printf '    {"id": "%s", "email": "%s", "sync_all_my_drive": true, "sync_root_files": true}' \
      "$(json_escape "$slug")" \
      "$(json_escape "$email")")"
    if [[ -n "$accounts_json" ]]; then
      accounts_json="${accounts_json},
${entry}"
    else
      accounts_json="${entry}"
    fi
  done

  if [[ -n "$accounts_json" ]]; then
    accounts_block="[
${accounts_json}
  ]"
  else
    accounts_block="[]"
  fi

  cat > "${CONFIG_FILE}" <<EOF
{
  "local_root": "$(json_escape "${QA_SYNC_DIR}")",
  "credentials_path": "$(json_escape "${CREDS_FILE}")",
  "poll_interval_sec": 5,
  "full_scan_interval_min": 1,
  "workspace_mode": "download_only",
  "export_format": "odf",
  "sync_all_my_drive": true,
  "sync_root_files": true,
  "desktop_notify": false,
  "accounts": ${accounts_block}
}
EOF
  chmod 600 "${CONFIG_FILE}"
  log "Wrote pre-authenticated ${CONFIG_FILE}"
fi

# 6. Exec driveway daemon.
log "Starting ${DRIVEWAY_BIN} daemon..."
exec "${DRIVEWAY_BIN}" daemon
