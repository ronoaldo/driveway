# AGENTS.md — Guia para Agentes no Repositório `driveway`

Este documento orienta agentes de código que trabalham no repositório `github.com/ronoaldo/driveway`.

## Visão geral do projeto

`driveway` é um sincronizador bidirecional de Google Drive para Linux escrito em Go puro (`CGO_ENABLED=0`).

### Estrutura do repositório

- `cmd/driveway/` — CLI, daemon de sincronização e comando da bandeja do sistema.
- `cmd/drive-emulator/` — servidor HTTP standalone que emula o subconjunto da Google Drive API v3 e OAuth 2.0 usado pelo `driveway`, para desenvolvimento e QA.
- `internal/assets/` — logotipo SVG/PNG canônico e ícones SVG personalizados para atalhos `.desktop` por MIME type (`doc`, `sheet`, `slide`, `form`, `drawing`, `link`) e erro de exportação (`error`).
- `internal/audit/` — log persistente de atividades e auditoria em SQLite (`audit.db`).
- `internal/auth/` — fluxo OAuth 2.0 PKCE, refresh de tokens e persistência de credenciais.
- `internal/autostart/` — geração de arquivos `systemd --user`, `.desktop` de autostart e lançador no menu do usuário.
- `internal/config/` — resolução de caminhos XDG, carregamento/validação de `config.json` e `.drivewayignore`.
- `internal/daemon/` — coordenação multi-account, motores de sincronização, IPC e Web UI.
- `internal/desktopui/` — janela nativa Linux (GTK3 + WebKit2GTK carregados dinamicamente via `purego`, tamanho padrão `900x1060`, instância única via socket Unix e fallback automático para o navegador padrão).
- `internal/drive/` — cliente HTTP da Google Drive API v3 (REST, uploads multipart/resumable, export Workspace com fallback `exportLinks`, retry/backoff).
- `internal/fsutil/` — operações atômicas, lixeira XDG, watcher `inotify`, ícone de pasta (`.directory`) e instalação de ícones SVG de atalhos `.desktop`.
- `internal/ipc/` — servidor/cliente sobre Unix Domain Socket e stream SSE de eventos.
- `internal/model/` — tipos compartilhados de configuração e estado.
- `internal/store/` — persistência local de estado em SQLite (`modernc.org/sqlite`).
- `internal/syncer/` — motor de reconciliação bidirecional, sincronização seletiva e resolução de conflitos.
- `internal/testutil/fakedrive/` — núcleo do emulador Drive API v3 (memória ou SQLite + blobs), OAuth2 e endpoints `/_admin/*`.
- `internal/tray/` — ícone nativo D-Bus (`StatusNotifierItem` / `DBusMenu`) e notificações desktop.
- `internal/webui/` — painel web local (`static/index.html`, `static/styles.css`, ES Modules em `static/js/`) e proxy autenticado para a API IPC.
- `e2e/` — testes end-to-end (`e2e_test.go`) e suíte de QA com build tag `qa` (`qa_emulator_test.go`).
- `scripts/` — scripts auxiliares (`setup.sh`, `qa-bootstrap.sh`, `qa-local.sh`).
- `compose.yaml`, `Containerfile.emulator`, `Containerfile.driveway` — stack de QA para Podman/Docker Compose.

---

## Convenções de engenharia

- **Go puro e dependências mínimas:** manter `CGO_ENABLED=0`. Priorizar a biblioteca padrão do Go; não adicionar dependências externas sem alinhamento explícito.
- **Consulta de APIs Go:** preferir `go doc --all <pacote>` para consultar símbolos da stdlib ou dependências já presentes em `vendor/`.
- **Web UI (HTML/CSS/JS):** arquitetura em **ES Modules vanilla** (`internal/webui/static/js/`) servida diretamente via `//go:embed all:static` e `/js/{path...}`, sem Node, npm ou etapa de build. Layout em modo app com cabeçalho compacto, conteúdo centralizado e barra de navegação inferior de 4 seções (`Visão Geral`, `Pastas`, `Atividade`, `Configurações`), com tema claro/escuro automático e override manual. Manter regras de estilo em `internal/webui/static/styles.css`, com **zero estilos inline** (`style=`) no HTML/JS e sem `innerHTML`.
- **Janela nativa (`internal/desktopui`):** carrega GTK3 (`libgtk-3.so.0`, `libgobject-2.0.so.0`) e WebKit2GTK (`libwebkit2gtk-4.1.so.0`, com fallback para `libwebkit2gtk-4.0.so.37`) dinamicamente via `github.com/ebitengine/purego` mantendo `CGO_ENABLED=0`. Optou-se por `purego` em vez de Wails para preservar `CGO_ENABLED=0`, binário único estático e fallback gracioso em runtime sem linkagem rígida de `.so`. Abre por padrão em formato vertical compacto (`900x1060`, mínimo `480x600`), garante instância única via socket Unix (`$XDG_RUNTIME_DIR/driveway-ui.sock`, fallback `/tmp/driveway-ui-<uid>.sock`) trazendo a janela existente à frente (`gtk_window_present`), configura ícone/app_id para Wayland e X11, redireciona links externos e fluxos OAuth para o navegador do sistema (`xdg-open`) via `IsLocalWebUIURL`, e faz fallback automático para o navegador padrão quando headless, sem bibliotecas nativas ou quando `driveway ui --browser` é usado.
- **Atalhos `.desktop` e ícones personalizados (padrão XDG):** arquivos Google Workspace em modo atalho (`WorkspaceShortcut`) ou de tipos não sincronizáveis (como Google Forms, Sites, Maps e Apps Script) recebem atalhos `.desktop` com nomes temáticos XDG (`Icon=driveway-{doc,sheet,slide,form,drawing,link}`), cujos SVGs (`internal/assets/driveway-*.svg`) são instalados no tema `hicolor` em `$XDG_DATA_HOME/icons/hicolor/scalable/apps/` (via `fsutil.EnsureWorkspaceShortcutIcon`) e em `/usr/share/icons/hicolor/scalable/apps/` pelo pacote `.deb`. Falhas permanentes de exportação usam `Icon=driveway-error` (`fsutil.EnsureShortcutErrorIcon`).
- **Performance de varredura remota e sync incremental (`internal/syncer`, `internal/drive`):** a Google Drive API v3 não possui operador recursivo em `q` (`'id' in parents` lista apenas 1 nível). Por isso `buildRemoteTree` usa estratégia híbrida: BFS por níveis com `BatchFolderLister.ListMultiFolderChildren` (lotes `OR` de `batchParentChunkSize = 15` IDs em até `remoteWalkConcurrency = 8` workers) para árvores pequenas/médias, chaveando para `BulkLister.ListAllFiles` (`q=trashed = false`, estilo `rclone --fast-list`) apenas em `SyncAllMyDrive` ou quando um nível atinge `bulkListFolderThreshold = 1500` pastas (nunca na passagem incremental `buildIncrementalRemoteTree`). `walkRemoteFromBulkList` persiste `last_bulk_item_count` em `state_kv` para barra de progresso contínua e `enrichSelectedFolders` usa `cachedGetFileClient` com deduplicação *in-flight*. Ciclos normais e reinícios usam apenas `ListChanges` (`NewEngine` e `SetDriveClient` preservam `needsFullScan=false` quando `start_page_token` e `scope_signature` já existem; `syncScope.IsRoot` evita `fullScan` no nó raiz; overflow do `inotify` não dispara `fullScan` remoto). `FullScanIntervalMin` padrão é `360` minutos (6h), com opção manual na UI via `POST /v1/accounts/{id}/sync?full=true`.
- **Exclusão espelhada de pastas selecionadas e proteção de disco (`internal/syncer`, `internal/tray`):** `ensureScopeRoots` trata remoção local de `ScopeRoot` não-raiz movendo a pasta remota para a lixeira e removendo-a de `selected_folders`, bem como remoção/lixeira remota (`syncScope.RemotelyTrashed`) movendo a cópia local para a lixeira XDG quando não há edições locais pendentes. Antes de baixar arquivos em `reconcileFiles`, `estimateDownloadBytes` compara o download estimado com `syscall.Statfs(LocalRoot)` e pausa preventivamente (`InsufficientDiskSpaceError` + `DiskSpaceWarning`). O ícone do tray (`RenderVisualIcon` em `internal/tray/icons.go`) tinge o logotipo inteiro por estado (`idle` original, `syncing` azul `#1D99F3`, `paused` cinza `#7F8C8D`, `DiskSpaceWarning` âmbar `#F39C12`, `error`/`unauthenticated` vermelho `#E74C3C`).
- **Segurança padrão:** flags/variáveis de QA (como bind em `0.0.0.0` ou token fixo de sessão na Web UI) só devem ter efeito quando explicitamente configuradas; o padrão do `driveway` deve continuar restrito a `127.0.0.1` com token aleatório.
- **Git:** nunca executar `git commit` ou `git push` sem solicitação explícita do usuário.
- **Releases e Release Notes:** ao cortar um release (tag `v*`), validar antes com `make release-check`, acompanhar o workflow de build no GitHub Actions (`gh run list` / `gh release view`) até a conclusão e atualizar o release notes no GitHub (`gh release edit`). O texto deve seguir o formato de resumo em tópicos curtos por área/correção (ex.: `### Correções (vX.Y.Z)` com bullets em negrito + descrição objetiva), **preservando o histórico de commits gerado automaticamente** e apenas adicionando o resumo do que mudou entre as versões.
- **Verificação obrigatória:** toda alteração de código deve passar por `make ci` (`make fmt-check`, `make vet`, `make test-all`, `make qa-test` e `make build build-emulator`) antes de ser considerada concluída; antes de criar tags de release, executar também `make release-check` (que inclui `make release-snapshot`). Recomenda-se instalar o hook local com `make hooks`.
- **Validação E2E na Web UI via `/browser`:** sempre que houver alterações que afetem fluxos visíveis ao usuário (sincronização, pastas selecionadas, conflitos, atividade, configurações ou UI), executar o ambiente `make qa-local` (`drive-emulator` + `driveway`), reproduzir o cenário real via `/_admin/*` e `./qa/sync` e validar visualmente o resultado nas telas da Web UI (`Visão Geral`, `Pastas`, `Atividade`) usando o subagente `browser` (`Model: "flash"`) antes de concluir a tarefa.

---

## Comandos de build e testes

```bash
# Formatação Go (verificação e correção automática)
make fmt-check
make fmt

# Análise estática
make vet

# Testes unitários dos pacotes internos (com -race)
make test

# Testes E2E padrão
make test-e2e

# Todos os testes (internal + cmd + e2e, igual ao CI)
make test-all

# Suíte de QA/integração completa (tag qa, inclui persistência, duplicatas, conflitos, multi-account e falhas)
make qa-test

# Compilar binários (bin/driveway e bin/drive-emulator)
make build build-emulator

# Verificação completa de CI local (fmt-check, vet, test-all, qa-test, build)
make ci

# Verificação completa de Release (ci + goreleaser --snapshot)
make release-check

# Instalar hook pre-commit local (.git/hooks/pre-commit -> .githooks/pre-commit)
make hooks
```

---

## Ambiente de QA autônomo (Backend e Web UI)

### 1. Modo local nativo (recomendado para iteração de UI no navegador)

Suba o emulador e o daemon localmente sem containers:

```bash
make qa-local
# Se a porta 8080 já estiver ocupada no host:
EMULATOR_ADDR=127.0.0.1:18080 DRIVEWAY_WEBUI_ADDR=127.0.0.1:18085 DRIVEWAY_OAUTH_CALLBACK_ADDR=127.0.0.1:18086 ./scripts/qa-local.sh
```

- **Web UI pronta para browser:** `http://127.0.0.1:8085/auth?token=qa-local-token` (ou na porta definida em `DRIVEWAY_WEBUI_ADDR`).
- **Pasta sincronizada no host:** `./qa/sync` (permite criar, editar e remover arquivos diretamente para validar o comportamento na UI e no emulador).
- **Estado persistido:** `./qa/data/emulator` e `./qa/data/driveway` (ignorados no `.gitignore`).

### 2. Modo container (Podman / Docker Compose)

```bash
make qa-up     # sobe drive-emulator (:8080) + driveway (:8085 Web UI, :8086 callback OAuth)
make qa-down   # encerra os containers
make qa-reset  # encerra e limpa ./qa/data e ./qa/sync
```

### 3. Executar a suíte QA contra uma stack já em execução

Por padrão, `make qa-test` sobe emulador e daemon em diretórios temporários (ideal para CI). Para apontar os testes para uma stack `qa-local` ou `qa-up` já ativa:

```bash
QA_EMULATOR_URL=http://127.0.0.1:8080 \
QA_SYNC_DIR="$(pwd)/qa/sync" \
QA_WEBUI_URL=http://127.0.0.1:8085 \
QA_WEBUI_TOKEN=qa-local-token \
  go test -v -count=1 -tags=qa ./e2e/...
```

### 4. Referência rápida da API de controle do emulador (`/_admin`)

Os endpoints `/_admin/*` não exigem Bearer token OAuth e servem para preparar cenários e inspecionar o estado remoto:

- `GET /_admin/health` — verifica saúde e lista contas registradas.
- `GET /_admin/state?account=<email>` — retorna arquivos, versões, contagem de changes, `startPageToken` e regras de falha ativas.
- `POST /_admin/accounts` — registra conta e tokens de QA (`email`, `access_token`, `refresh_token`).
- `POST /_admin/reset` — reinicia o estado de uma conta (`{"account":"..."}`) ou de todas (`{"all":true}`).
- `POST /_admin/files` — cria arquivo, pasta, pasta compartilhada, atalho ou documento Workspace (aceita nomes duplicados no mesmo `parentId`).
- `PATCH /_admin/files/{id}?account=<email>` — simula edição remota de conteúdo/export, renomeação, movimentação ou lixeira (`trashed`).
- `DELETE /_admin/files/{id}?account=<email>` — remove permanentemente e grava evento `removed` em `changes`.
- `POST /_admin/seed` — carrega manifesto JSON ou importa diretório local.
- `POST /_admin/faults` / `DELETE /_admin/faults` — injeta ou limpa erros HTTP temporários (`429` com `Retry-After`, `5xx`) por `method` e `pathPrefix`.

### 5. Variáveis de ambiente de QA do `driveway daemon`

Flags correspondentes também existem em `driveway daemon --help` (flags têm precedência sobre env vars):

- `DRIVEWAY_DRIVE_BASE_URL` / `DRIVEWAY_DRIVE_UPLOAD_URL` — sobrescrevem os endpoints da Google Drive API.
- `DRIVEWAY_WEBUI_ADDR` / `DRIVEWAY_WEBUI_TOKEN` — definem endereço de escuta e token fixo da Web UI.
- `DRIVEWAY_OAUTH_CALLBACK_ADDR` / `DRIVEWAY_OAUTH_REDIRECT_HOST` — configuram o listener e o host do callback OAuth local.
- `DRIVEWAY_DEBOUNCE_MS` — ajusta o debounce do watcher de filesystem para ciclos rápidos de teste.
