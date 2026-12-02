# driveway

> A lightweight, pure-Go bidirectional Google Drive sync daemon for Linux — built for data safety, selective folders, and native OpenDocument workflows.

Sincronizador bidirecional de Google Drive para Linux escrito em **Go puro** (`CGO_ENABLED=0`), leve, nativo para desktops como **Debian + KDE Plasma** e sem dependências de Electron ou CGO.

Repositório oficial: [https://github.com/ronoaldo/driveway](https://github.com/ronoaldo/driveway)

---

## Principais recursos

- **Sincronização bidirecional completa** entre uma pasta local (padrão `~/Driveway`) e o seu Google Drive.
- **Sincronização seletiva de pastas e `.drivewayignore`:** sincronize o *Meu Drive* inteiro ou apenas as pastas que escolher, com suporte a regras de exclusão no arquivo `.drivewayignore`.
- **Suporte inteligente ao Google Workspace** (Docs, Sheets, Slides):
  - Exportação para **ODF** (`.odt`, `.ods`, `.odp`), **OOXML** (`.docx`, `.xlsx`, `.pptx`) ou **PDF**;
  - Modo somente download, bidirecional, atalhos `.desktop`/web ou ignorar.
- **Proteção contra perda de dados e conflitos:** detecção automática de edições simultâneas preservando cópias de conflito, gravações atômicas (`.driveway.tmp.*`) e validação por hash MD5/modtime.
- **Ícone nativo na bandeja do sistema (System Tray):** implementado em Go puro sobre **D-Bus** (`StatusNotifierItem` + `DBusMenu`), com suporte nativo no KDE Plasma, GNOME (AppIndicator), XFCE, LXQt, MATE e Cinnamon.
- **Janela nativa Linux + Interface Web (`driveway ui`):** abre uma janela nativa leve (GTK3 + WebKitGTK carregados dinamicamente em runtime via `purego`, sem CGO) com instância única e redirecionamento de links externos/OAuth para o navegador do sistema. Conta com fallback automático para o navegador padrão quando headless ou sem bibliotecas gráficas (ou explicitamente com `driveway ui --browser`). A interface simplificada traz sidebar de 4 seções (*Visão Geral*, *Pastas*, *Atividade* e *Configurações*), onboarding guiado para novas contas e alternância entre tema claro e escuro.
- **Daemon `systemd --user` + CLI completa:** controle tudo pelo terminal, bandeja ou interface web através de um socket Unix local.
- **Privacidade total:** usa seu próprio `credentials.json` OAuth 2.0 diretamente contra a API oficial do Google Drive, sem servidores intermediários.

---

## Identidade Visual

O **driveway** adota uma identidade visual minimalista inspirada no **KDE Breeze** e no **Go**:

- **Logotipo:** hexágono arredondado geométrico com setas bidirecionais de sincronização (`packaging/linux/driveway.svg`).
- **Paleta semântica oficial:**
  - Primária / Sincronizando: `#1D99F3` (acento secundário `#00ADD8`)
  - Sincronizado / Sucesso: `#27AE60`
  - Pausado / Inativo: `#7F8C8D`
  - Aviso / Conflito: `#F39C12`
  - Erro: `#E74C3C`

---

## Arquitetura

O `driveway` é distribuído como um **único binário estático em Go puro (`CGO_ENABLED=0`)**, com dependências mínimas e vendored:

- **Zero CGO / Zero linkagem C estática:** compila de forma portátil para `linux/amd64` e `linux/arm64` sem bibliotecas C linkadas em tempo de compilação; na interface gráfica (`driveway ui`), GTK3/WebKitGTK são carregados dinamicamente via `github.com/ebitengine/purego` quando disponíveis no sistema, com fallback automático para o navegador padrão.
- **Estado persistente em SQLite puro Go:** utiliza `modernc.org/sqlite` (sem CGO) para rastrear árvore de arquivos, tokens de mudança (*Changes API*) e histórico de sincronização.
- **Integração de desktop via D-Bus puro Go:** utiliza `github.com/godbus/dbus/v5` para o ícone na bandeja (`org.kde.StatusNotifierItem` / `com.canonical.dbusmenu`) e notificações desktop (`org.freedesktop.Notifications`).
- **Comunicação IPC via Unix Domain Socket:** o `daemon` roda em segundo plano (gerenciado por `systemd --user`), enquanto os comandos da CLI, o processo `tray` e a interface `ui` conversam com ele pelo socket `$XDG_RUNTIME_DIR/driveway.sock`.
- **Conformidade com XDG Base Directory:**

| Finalidade | Caminho padrão |
| :--- | :--- |
| Configurações (`config.json`) | `~/.config/driveway/config.json` |
| Credenciais OAuth (`credentials.json`) | `~/.config/driveway/credentials.json` |
| Token OAuth (`token.json`) | `~/.config/driveway/token.json` |
| Banco de estado SQLite (`state.db`) | `~/.local/share/driveway/state.db` |
| Socket IPC do daemon | `$XDG_RUNTIME_DIR/driveway.sock` |
| Regras de exclusão local | `~/Driveway/.drivewayignore` |
| Pasta local sincronizada | `~/Driveway` *(configurável)* |

---

## Instalação no Debian / KDE Plasma (e Linux em geral)

### Opção 1: Pacote `.deb` (Recomendado no Debian / Ubuntu / KDE Neon)

Baixe o arquivo `.deb` correspondente à sua arquitetura (`amd64` ou `arm64`) na página de [Releases](https://github.com/ronoaldo/driveway/releases) ou gere localmente com GoReleaser, e instale:

```bash
sudo apt install ./driveway_*_amd64.deb
```

O pacote `.deb` instala automaticamente:
- Binário em `/usr/bin/driveway`
- Lançador no menu de aplicativos (`/usr/share/applications/driveway.desktop`)
- Inicialização automática da bandeja (`/etc/xdg/autostart/driveway-tray.desktop`)
- Ícone SVG (`/usr/share/icons/hicolor/scalable/apps/driveway.svg`)
- Unidade de serviço do usuário (`/usr/lib/systemd/user/drivewayd.service`)

Em seguida, habilite e inicie o serviço do daemon para o seu usuário (sem `sudo`):

```bash
systemctl --user daemon-reload
systemctl --user enable --now drivewayd.service
```

Para abrir o ícone na bandeja imediatamente (sem precisar reiniciar a sessão KDE):

```bash
nohup driveway tray >/dev/null 2>&1 &
```

### Opção 2: Binário standalone (sem `sudo`)

Ideal se você não quiser usar privilégios de administrador:

```bash
mkdir -p ~/.local/bin
# Extraia o binário do arquivo .tar.gz ou copie bin/driveway após compilar
install -m 0755 driveway ~/.local/bin/driveway
```

Garanta que `~/.local/bin` esteja no seu `PATH` e ative a inicialização automática no nível do usuário:

```bash
driveway autostart enable
systemctl --user start drivewayd.service
```

O comando `driveway autostart enable` cria automaticamente a unidade em `~/.config/systemd/user/drivewayd.service`, o autostart da bandeja em `~/.config/autostart/driveway-tray.desktop` e o atalho no menu de aplicativos em `~/.local/share/applications/driveway.desktop`.

---

## Configuração inicial (OAuth 2.0)

Antes da primeira sincronização, crie suas credenciais OAuth 2.0 no Google Cloud Console seguindo o guia passo a passo:

👉 **[Guia completo de configuração OAuth 2.0 (`docs/setup-oauth.md`)](docs/setup-oauth.md)**

Resumo rápido após baixar o `credentials.json`:

```bash
mkdir -p ~/.config/driveway
cp ~/Downloads/client_secret_*.json ~/.config/driveway/credentials.json
chmod 600 ~/.config/driveway/credentials.json

# Autenticar sua conta Google
driveway auth login

# Ou abrir a interface web para configurar pastas e preferências
driveway ui
```

---

## Comandos da CLI

| Comando | Descrição |
| :--- | :--- |
| `driveway daemon` | Executa o daemon de sincronização em segundo plano (usado pelo `systemd --user`). |
| `driveway tray` | Inicia o indicador nativo na bandeja do sistema (D-Bus StatusNotifierItem). |
| `driveway ui` | Abre a interface de gerenciamento em janela nativa Linux (com fallback automático para navegador, ou `--browser` para forçar o navegador). |
| `driveway status` | Exibe o estado atual do daemon, conta autenticada, última sincronização e erros. |
| `driveway sync` | Dispara imediatamente um ciclo de sincronização no daemon. |
| `driveway pause` | Pausa temporariamente a sincronização automática. |
| `driveway resume` | Retoma a sincronização automática após uma pausa. |
| `driveway auth` | Gerencia autenticação OAuth 2.0 (`login`, `logout`, `status`). |
| `driveway folders` | Lista e gerencia as pastas remotas selecionadas para sincronização seletiva. |
| `driveway config` | Visualiza ou altera opções de configuração (`local_root`, intervalo de polling, modo Workspace, formato de exportação). |
| `driveway autostart` | Gerencia a inicialização automática do usuário (`enable`, `disable`, `status`). |
| `driveway version` | Mostra a versão, commit e data de compilação do binário. |

Use `driveway <comando> --help` para ver todas as flags disponíveis de cada subcomando.

---

## Compilação, Testes e Empacotamento

Requisitos para desenvolvimento:
- Go 1.24+ (as dependências já estão em `vendor/`, dispensando acesso à internet no build)
- `make`
- `goreleaser` v2 (opcional, para gerar arquivos `.tar.gz` e pacotes `.deb`)

### Compilar o binário

```bash
make build
```

O binário estático (`CGO_ENABLED=0`, `-trimpath`) será gerado em `bin/driveway`.

### Executar análise estática e testes

```bash
# Verificação estática (go vet)
make vet

# Testes unitários e de integração dos pacotes internos (com detector de race)
make test

# Testes End-to-End (E2E)
make test-e2e

# Suíte de QA/integração contra o emulador local da Google Drive API
make qa-test
```

### Ambiente de QA local e via Podman/Docker Compose

Para desenvolvimento e testes sem usar uma conta real do Google Drive, o repositório inclui um emulador local da Google Drive API (`cmd/drive-emulator`) que pode ser executado diretamente no host ou em containers:

```bash
# Execução local nativa (emulador em :8080, Web UI em :8085 e pasta sincronizada em ./qa/sync)
make qa-local

# Execução em containers (Podman Compose / Docker Compose)
make qa-up
make qa-down

# Limpar dados de estado e arquivos sincronizados do ambiente de QA (./qa/data e ./qa/sync)
make qa-reset
```

Por padrão, o ambiente de QA sobe pré-autenticado e expõe a pasta sincronizada em `./qa/sync` e a interface web em `http://127.0.0.1:8085/auth?token=qa-local-token`. Se a porta `8080` já estiver ocupada no host, personalize via variáveis de ambiente (`EMULATOR_ADDR`, `DRIVEWAY_WEBUI_ADDR`, `DRIVEWAY_OAUTH_CALLBACK_ADDR`).

### Gerar pacote `.deb` e tarballs localmente (GoReleaser)

```bash
goreleaser release --snapshot --clean
```

Ou via Makefile:

```bash
make release-snapshot
```

Os artefatos (`.tar.gz`, `.deb` e `checksums.txt`) serão gerados no diretório `dist/`.

---

## Licença

Distribuído sob a licença **MIT**.
