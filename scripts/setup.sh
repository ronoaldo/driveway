#!/usr/bin/env bash
set -euo pipefail

PROJECT_ID="${PROJECT_ID:-driveway-sync}"
PROJECT_NAME="Driveway Sync"
CONFIG_DIR="${XDG_CONFIG_HOME:-$HOME/.config}/driveway"
CREDENTIALS_SRC=""
SKIP_GCP=false
OPEN_BROWSER=true

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

usage() {
  cat <<EOF
Uso: $(basename "$0") [opções]

Automatiza a configuração do projeto GCP (sem billing) e das credenciais OAuth 2.0
do driveway para testes locais.

Opções:
  --project <id>           ID do projeto GCP (padrão: ${PROJECT_ID})
  --project-name <nome>    Nome de exibição do projeto (padrão: "${PROJECT_NAME}")
  --credentials <arquivo>  Caminho de um credentials.json / client_secret_*.json já baixado
  --config-dir <dir>       Diretório de config do driveway (padrão: ${CONFIG_DIR})
  --skip-gcp               Pula criação de projeto e ativação de API via gcloud
  --no-browser             Não tenta abrir o navegador automaticamente
  -h, --help               Exibe esta ajuda
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --project)
      if [[ $# -lt 2 ]]; then
        echo "Erro: --project requer um argumento" >&2
        usage >&2
        exit 1
      fi
      PROJECT_ID="$2"
      shift 2
      ;;
    --project-name)
      if [[ $# -lt 2 ]]; then
        echo "Erro: --project-name requer um argumento" >&2
        usage >&2
        exit 1
      fi
      PROJECT_NAME="$2"
      shift 2
      ;;
    --credentials)
      if [[ $# -lt 2 ]]; then
        echo "Erro: --credentials requer um argumento" >&2
        usage >&2
        exit 1
      fi
      CREDENTIALS_SRC="$2"
      shift 2
      ;;
    --config-dir)
      if [[ $# -lt 2 ]]; then
        echo "Erro: --config-dir requer um argumento" >&2
        usage >&2
        exit 1
      fi
      CONFIG_DIR="$2"
      shift 2
      ;;
    --skip-gcp)
      SKIP_GCP=true
      shift
      ;;
    --no-browser)
      OPEN_BROWSER=false
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "Opção desconhecida: $1" >&2
      usage >&2
      exit 1
      ;;
  esac
done

info()  { printf '\033[1;34m==>\033[0m %s\n' "$*"; }
ok()    { printf '\033[1;32m[OK]\033[0m %s\n' "$*"; }
warn()  { printf '\033[1;33m[!]\033[0m %s\n' "$*"; }
err()   { printf '\033[1;31m[ERRO]\033[0m %s\n' "$*" >&2; }

if [[ ! "$PROJECT_ID" =~ ^[a-z][a-z0-9-]{4,28}[a-z0-9]$ ]]; then
  err "PROJECT_ID inválido '${PROJECT_ID}': deve ter 6-30 caracteres [a-z0-9-], começar com letra minúscula e terminar com letra ou dígito."
  exit 1
fi

validate_credentials_json() {
  local file="$1"
  if [[ ! -f "$file" ]]; then
    err "Arquivo não encontrado: $file"
    return 1
  fi
  python3 - "$file" <<'PY'
import json, sys
path = sys.argv[1]
try:
    with open(path, "r", encoding="utf-8") as f:
        data = json.load(f)
except Exception as e:
    print(f"JSON inválido ({path}): {e}", file=sys.stderr)
    sys.exit(1)

section = data.get("installed") or data.get("web")
if not isinstance(section, dict) or not section.get("client_id") or not section.get("client_secret"):
    print("Arquivo não parece um OAuth Desktop credentials.json válido (faltando installed.client_id / client_secret).", file=sys.stderr)
    sys.exit(1)
PY
}

# 1. Configuração no Google Cloud (sem billing)
if [[ "$SKIP_GCP" == "false" ]]; then
  if ! command -v gcloud >/dev/null 2>&1; then
    err "gcloud CLI não encontrado no PATH. Instale o Google Cloud SDK ou rode com --skip-gcp."
    exit 1
  fi

  ACTIVE_ACCOUNT="$(gcloud auth list --filter=status:ACTIVE --format='value(account)' 2>/dev/null | head -n 1 || true)"
  if [[ -z "$ACTIVE_ACCOUNT" ]]; then
    info "Nenhuma conta ativa no gcloud. Iniciando 'gcloud auth login'..."
    gcloud auth login
    ACTIVE_ACCOUNT="$(gcloud auth list --filter=status:ACTIVE --format='value(account)' 2>/dev/null | head -n 1 || true)"
  fi
  ok "Conta gcloud ativa: ${ACTIVE_ACCOUNT}"

  info "Verificando projeto GCP '${PROJECT_ID}' (sem billing)..."
  if gcloud projects describe "$PROJECT_ID" >/dev/null 2>&1; then
    ok "Projeto '${PROJECT_ID}' já existe — reutilizando."
  else
    info "Criando projeto '${PROJECT_ID}' (${PROJECT_NAME})..."
    gcloud projects create "$PROJECT_ID" --name="$PROJECT_NAME"
    ok "Projeto '${PROJECT_ID}' criado com sucesso (sem conta de faturamento)."
  fi

  info "Habilitando Google Drive API (drive.googleapis.com)..."
  gcloud services enable drive.googleapis.com --project="$PROJECT_ID"
  ok "Google Drive API habilitada em '${PROJECT_ID}'."
else
  info "Pulando etapa GCP (--skip-gcp)."
fi

# 2. Obter e validar credentials.json (OAuth Desktop Client ID)
mkdir -p -m 700 "$CONFIG_DIR"
chmod 700 "$CONFIG_DIR"
CREDENTIALS_DST="${CONFIG_DIR}/credentials.json"

if [[ -n "$CREDENTIALS_SRC" ]]; then
  validate_credentials_json "$CREDENTIALS_SRC"
  install -m 600 "$CREDENTIALS_SRC" "$CREDENTIALS_DST"
  ok "Credenciais instaladas em ${CREDENTIALS_DST} (permissão 0600)."
elif [[ -f "$CREDENTIALS_DST" ]]; then
  validate_credentials_json "$CREDENTIALS_DST"
  chmod 600 "$CREDENTIALS_DST"
  ok "Credenciais já existentes e válidas em ${CREDENTIALS_DST}."
else
  AUTH_OVERVIEW_URL="https://console.cloud.google.com/auth/overview?project=${PROJECT_ID}"
  AUTH_CLIENTS_URL="https://console.cloud.google.com/auth/clients/create?project=${PROJECT_ID}"

  echo
  warn "O Google Cloud não oferece CLI pública para criar OAuth 2.0 Desktop Client IDs em contas pessoais."
  echo "Faça esta única etapa rápida no navegador:"
  echo
  echo "  1) Tela de consentimento (Branding + Audience):"
  echo "     ${AUTH_OVERVIEW_URL}"
  echo "     - Clique em 'Primeiros passos' / configure Nome ('driveway'), e-mail de suporte e Público 'Externo'."
  echo "     - Em 'Público-alvo (Audience)': adicione seu(s) e-mail(s) em Test Users"
  echo "       OU clique em 'Publicar aplicativo' (In Production) para o refresh token não expirar em 7 dias."
  echo
  echo "  2) Criar OAuth Client ID (Desktop):"
  echo "     ${AUTH_CLIENTS_URL}"
  echo "     - Tipo de aplicativo: 'App para computador' (Desktop app)"
  echo "     - Nome: 'driveway-linux' -> Criar -> 'Fazer download do JSON'"
  echo

  if [[ "$OPEN_BROWSER" == "true" ]] && command -v xdg-open >/dev/null 2>&1; then
    xdg-open "$AUTH_OVERVIEW_URL" >/dev/null 2>&1 &
  fi

  echo "Após baixar o arquivo JSON em ~/Downloads, pressione ENTER para detectar automaticamente"
  read -r -p "(ou digite o caminho completo do arquivo JSON): " INPUT_PATH

  if [[ -z "$INPUT_PATH" ]]; then
    CANDIDATE="$(ls -t "$HOME/Downloads"/client_secret_*.json 2>/dev/null | head -n 1 || true)"
    if [[ -z "$CANDIDATE" ]]; then
      err "Nenhum ~/Downloads/client_secret_*.json encontrado. Rode novamente com:"
      echo "  $0 --skip-gcp --credentials /caminho/para/credentials.json" >&2
      exit 1
    fi
    info "Arquivo detectado: ${CANDIDATE}"
    INPUT_PATH="$CANDIDATE"
  fi

  validate_credentials_json "$INPUT_PATH"
  install -m 600 "$INPUT_PATH" "$CREDENTIALS_DST"
  ok "Credenciais instaladas em ${CREDENTIALS_DST} (permissão 0600)."
fi

# 3. Compilar binário local se necessário
BIN_PATH="${ROOT_DIR}/bin/driveway"
if [[ ! -x "$BIN_PATH" ]]; then
  info "Compilando binário estático (CGO_ENABLED=0)..."
  (cd "$ROOT_DIR" && GOTOOLCHAIN=local make build)
  ok "Binário compilado em ${BIN_PATH}"
else
  ok "Binário já disponível em ${BIN_PATH}"
fi

cat <<EOF

========================================================================
 Setup concluído! Como testar o driveway com segurança no seu PC:
========================================================================

1) Suba o daemon em um terminal (para acompanhar logs ao vivo):
   ${BIN_PATH} daemon

2) Em outro terminal, abra o painel Web UI (ou o ícone na bandeja KDE):
   ${BIN_PATH} ui
   ${BIN_PATH} tray

3) No painel Web UI (PT-BR):
   - Aba "Conta e Pasta Local":
     * Clique em "Entrar com Google" e conclua o login OAuth no navegador.
     * Escolha uma pasta local dedicada de teste (ex: ${HOME}/DrivewayTest).
   - Aba "Pastas (Sync Seletivo)":
     * Marque APENAS 1 pasta de teste do seu Drive (ex: crie "DrivewayTest" no Drive)
       para validar sync bidirecional, planilhas ODF e conflitos antes de sincronizar tudo!
   - Aba "Preferências":
     * Escolha o modo do Google Workspace (ex: "Converter para ODF — Bidirecional" ou "Somente Download").

Dica: para validar também o smoke test automatizado contra o Drive real:
   GDRIVE_TEST_CREDENTIALS="${CREDENTIALS_DST}" \\
   GDRIVE_TEST_TOKEN="${CONFIG_DIR}/token.json" \\
   GDRIVE_TEST_FOLDER_ID="<ID_DA_PASTA_DE_TESTE_NO_DRIVE>" \\
     go test -v -tags=realdrive ./e2e/...
EOF
