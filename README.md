<h1>
  <img src="internal/assets/driveway-64.png" alt="driveway" width="48" height="48" align="absmiddle">
  driveway
</h1>

> Sincronizador bidirecional de Google Drive para Linux, leve e escrito em Go puro, pensado para segurança de dados, múltiplas contas e fluxos nativos com OpenDocument.

O **driveway** mantém suas pastas do Google Drive sincronizadas localmente no Linux (como Debian, Ubuntu e KDE Plasma) sem depender de Electron, runtimes pesados ou bibliotecas C linkadas em tempo de compilação.

Repositório oficial: [https://github.com/ronoaldo/driveway](https://github.com/ronoaldo/driveway)

---

## Principais recursos

- **Sincronização bidirecional e multi-conta:** conecte uma ou mais contas Google em paralelo, com organização automática em `~/Driveway/<email>/Drive` e `~/Driveway/<email>/Shared`, tokens isolados e histórico próprio.
- **Sincronização seletiva granular e `.drivewayignore`:** sincronize todo o *Meu Drive* ou escolha exatamente quais pastas baixar, com controle por nível (apenas a pasta ou recursivo com subpastas), opção para arquivos soltos na raiz, suporte a pastas compartilhadas (*Compartilhados comigo*), remoção espelhada (se você mover uma pasta selecionada para a lixeira local ou no Drive, a seleção e a cópia correspondente são atualizadas com segurança) e regras de exclusão em `.drivewayignore`.
- **Varredura otimizada e sincronização completa sob demanda:** ciclos normais operam de forma incremental via *Changes API*; quando muitas pastas são selecionadas, a listagem agrupa consultas em lote com progresso em tempo real e oferece o botão **"Forçar Sincronização Completa"** na aba *Pastas*.
- **Proteção preventiva de espaço em disco:** antes de iniciar downloads, o `driveway` estima o tamanho necessário e verifica o espaço livre no diretório local; caso não caiba, pausa a conta preventivamente antes de encher o disco e exibe alerta na interface e na bandeja.
- **Suporte completo ao Google Workspace** (Docs, Sheets, Slides, Drawings, Forms e outros tipos proprietários):
  - Exportação para **ODF** (`.odt`, `.ods`, `.odp`), **OOXML** (`.docx`, `.xlsx`, `.pptx`) ou **PDF**;
  - Modos configuráveis por preferência: edição bidirecional, somente download, atalhos `.desktop`/web ou ignorar;
  - Arquivos proprietários não exportáveis (como Google Forms, Sites, Maps ou Scripts) e arquivos em modo atalho recebem automaticamente atalhos `.desktop` com **ícones personalizados do Driveway + badge do MIME type** (Docs, Sheets, Slides, Forms, Drawings ou link web) para fácil identificação no gerenciador de arquivos;
  - Fallback automático via `exportLinks` para documentos Workspace acima do limite padrão da API de exportação, com criação de atalho `.desktop` com badge de aviso (`driveway-error.svg`) em caso de falha permanente de exportação.
- **Segurança contra perda de dados e conflitos:** detecção automática de edições simultâneas preservando cópias de conflito, gravações atômicas (`.driveway.tmp.*`), exclusão segura para a lixeira FreeDesktop (Trash) e validação por hash MD5 e data de modificação.
- **Histórico de atividades e auditoria:** registro persistente dos eventos de sincronização, uploads, downloads, exportações, conflitos e erros, com filtros por conta, ação e busca na interface.
- **Ícone nativo na bandeja do sistema (System Tray):** implementado em Go puro sobre **D-Bus** (`StatusNotifierItem` e `DBusMenu`), com suporte nativo no KDE Plasma, GNOME (AppIndicator), XFCE, LXQt, MATE e Cinnamon. O ícone é tingido conforme o estado (cores originais quando sincronizado, azul ao sincronizar, cinza quando pausado, âmbar em alerta de espaço em disco e vermelho em erro/desconectado) para identificação imediata mesmo em painéis compactos.
- **Janela nativa Linux e Interface Web (`driveway ui`):** abre uma janela nativa leve em formato compacto (`900×800`, carregando GTK3 e WebKitGTK dinamicamente em runtime via `purego`) com instância única, ícone do projeto configurado para Wayland e X11, e redirecionamento de links externos e OAuth para o navegador do sistema. Quando em ambiente headless ou sem bibliotecas gráficas (ou com `driveway ui --browser`), faz fallback automático para o navegador padrão. A interface em modo app conta com cabeçalho compacto, barra de navegação inferior em 4 seções (*Visão Geral*, *Pastas*, *Atividade* e *Configurações*), onboarding guiado e tema claro/escuro automático ou manual.
- **Ícone personalizado na pasta local:** cria automaticamente o `.directory` na pasta raiz de sincronização utilizando o logotipo do projeto.
- **Daemon `systemd --user` e CLI completa:** gerencie contas, sincronização, pastas e configurações pelo terminal, bandeja ou interface gráfica através de um socket Unix local.
- **Privacidade total:** utiliza suas próprias credenciais `credentials.json` OAuth 2.0 diretamente contra a API oficial do Google Drive, sem servidores intermediários.

---

## Identidade Visual

O **driveway** adota uma identidade visual minimalista inspirada no **KDE Breeze** e no **Go**:

- **Logotipo:** hexágono arredondado geométrico com setas bidirecionais de sincronização (`internal/assets/driveway.svg`, com versões PNG em `32x32`, `64x64` e `128x128` no mesmo diretório e cópia de empacotamento em `packaging/linux/driveway.svg`).
- **Ícones de atalhos `.desktop` (padrão XDG):** variantes SVG do logotipo com badge por tipo MIME (`driveway-doc`, `driveway-sheet`, `driveway-slide`, `driveway-form`, `driveway-drawing`, `driveway-link`) e badge de erro de exportação (`driveway-error`) em `internal/assets/`, instalados no tema `hicolor` (`~/.local/share/icons/hicolor/scalable/apps/` e `/usr/share/icons/hicolor/scalable/apps/` no pacote `.deb`).
- **Paleta semântica oficial:**
  - Primária / Sincronizando: `#1D99F3` (acento secundário `#00ADD8`)
  - Sincronizado / Sucesso: `#27AE60`
  - Pausado / Inativo: `#7F8C8D`
  - Aviso / Conflito: `#F39C12`
  - Erro: `#E74C3C`

---

## Arquitetura

O `driveway` é distribuído como um **único binário estático em Go puro**, com dependências mínimas e vendored no repositório:

- **Binário estático e portátil:** compila para `linux/amd64` e `linux/arm64` sem CGO (`CGO_ENABLED=0` no build) e sem dependências C linkadas em tempo de compilação. Na interface gráfica (`driveway ui`), GTK3 e WebKitGTK são carregados dinamicamente em tempo de execução via `github.com/ebitengine/purego`, com fallback automático para o navegador padrão.
- **Estado persistente em SQLite puro Go:** utiliza `modernc.org/sqlite` para rastrear a árvore de arquivos, tokens de mudança (*Changes API*) e histórico de sincronização por conta.
- **Integração de desktop via D-Bus:** utiliza `github.com/godbus/dbus/v5` para o ícone na bandeja (`org.kde.StatusNotifierItem` / `com.canonical.dbusmenu`) e notificações desktop (`org.freedesktop.Notifications`).
- **Comunicação IPC via Unix Domain Socket:** o `daemon` roda em segundo plano (gerenciado por `systemd --user`), enquanto a CLI, o processo `tray` e a interface `ui` conversam com ele pelo socket `$XDG_RUNTIME_DIR/driveway.sock` com atualizações em tempo real via SSE.
- **Conformidade com XDG Base Directory:**

| Finalidade | Caminho padrão |
| :--- | :--- |
| Configurações (`config.json`) | `~/.config/driveway/config.json` |
| Credenciais OAuth (`credentials.json`) | `~/.config/driveway/credentials.json` |
| Tokens OAuth por conta | `~/.config/driveway/` *(ou legado `token.json`)* |
| Banco de estado SQLite (`state.db`) | `~/.local/share/driveway/state.db` |
| Log de auditoria e atividades | `~/.local/share/driveway/audit.db` |
| Socket IPC do daemon | `$XDG_RUNTIME_DIR/driveway.sock` |
| Regras de exclusão local | `~/Driveway/.drivewayignore` |
| Pasta local sincronizada | `~/Driveway` *(configurável)* |

---

## Instalação no Linux

### Opção 1: Pacote `.deb` (Recomendado no Debian / Ubuntu / KDE Neon)

Baixe o arquivo `.deb` correspondente à sua arquitetura (`amd64` ou `arm64`) na página de [Releases](https://github.com/ronoaldo/driveway/releases) e instale:

```bash
sudo apt install ./driveway_*_amd64.deb
```

O pacote `.deb` instala automaticamente:
- Binário em `/usr/bin/driveway`
- Lançador no menu de aplicativos (`/usr/share/applications/driveway.desktop`)
- Inicialização automática da bandeja (`/etc/xdg/autostart/driveway-tray.desktop`)
- Ícone SVG (`/usr/share/icons/hicolor/scalable/apps/driveway.svg`)
- Unidade de serviço do usuário (`/usr/lib/systemd/user/drivewayd.service`)
- Atualização automática dos caches de ícones e menu no pós-instalação (e detecção automática de binário atualizado pelo próprio app, oferecendo reinício seguro na bandeja e na interface web)

Em seguida, habilite e inicie o serviço do daemon para o seu usuário (sem `sudo`):

```bash
systemctl --user daemon-reload
systemctl --user enable --now drivewayd.service
```

Para abrir o ícone na bandeja imediatamente (sem precisar reiniciar a sessão):

```bash
nohup driveway tray >/dev/null 2>&1 &
```

### Opção 2: Binário standalone (sem `sudo`)

Ideal se você preferir instalar apenas no seu usuário:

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

Antes da primeira sincronização, crie suas credenciais OAuth 2.0 no Google Cloud Console seguindo o guia passo a passo (ou utilize o script auxiliar `scripts/setup.sh`):

**[Guia completo de configuração OAuth 2.0 (`docs/setup-oauth.md`)](docs/setup-oauth.md)**

Resumo rápido após baixar o `credentials.json`:

```bash
mkdir -p ~/.config/driveway
cp ~/Downloads/client_secret_*.json ~/.config/driveway/credentials.json
chmod 600 ~/.config/driveway/credentials.json

# Autenticar sua conta Google pelo terminal
driveway auth login

# Ou abrir a interface gráfica para conectar contas, escolher pastas e configurar preferências
driveway ui
```

---

## Comandos da CLI

| Comando | Descrição |
| :--- | :--- |
| `driveway daemon` | Executa o daemon de sincronização em segundo plano (usado pelo `systemd --user`). |
| `driveway tray` | Inicia o indicador nativo na bandeja do sistema (D-Bus StatusNotifierItem). |
| `driveway ui` | Abre a interface de gerenciamento em janela nativa Linux (com fallback automático para navegador, ou `--browser` para forçar o navegador). |
| `driveway status` | Exibe o estado atual do daemon, contas autenticadas, última sincronização e erros. |
| `driveway sync` | Dispara imediatamente um ciclo de sincronização no daemon. |
| `driveway pause` | Pausa temporariamente a sincronização automática. |
| `driveway resume` | Retoma a sincronização automática após uma pausa. |
| `driveway auth` | Gerencia autenticação OAuth 2.0 e contas (`login`, `logout`, `status`). |
| `driveway folders` | Lista e gerencia as pastas remotas selecionadas para sincronização seletiva. |
| `driveway import` | Importa arquivos binários locais já baixados (ex.: migração do Insync) sem re-download, movendo duplicados e artefatos Workspace para a Lixeira XDG. |
| `driveway config` | Visualiza ou altera opções de configuração (`local_root`, intervalo de polling, modo Workspace, formato de exportação). |
| `driveway autostart` | Gerencia a inicialização automática do usuário (`enable`, `disable`, `status`). |
| `driveway version` | Mostra a versão, commit e data de compilação do binário. |

Use `driveway <comando> --help` para ver todas as flags disponíveis de cada subcomando.

---

## Compilação, Testes e Empacotamento

Requisitos para desenvolvimento:
- Go 1.24+ (as dependências já estão em `vendor/`, dispensando acesso à internet no build)
- `make`
- `goreleaser` v2 (opcional, para gerar arquivos `.tar.gz` e pacotes `.deb` localmente)

### Compilar o binário

```bash
make build
```

O binário estático será gerado em `bin/driveway`.

### Executar análise estática e testes

```bash
# Verificação estática (go vet)
make vet

# Testes unitários e de integração dos pacotes internos (com detector de race)
make test

# Testes End-to-End (E2E)
make test-e2e

# Suíte completa de QA/integração contra o emulador local da Google Drive API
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

### Releases e GoReleaser

Para gerar os pacotes `.deb`, tarballs `.tar.gz` e `checksums.txt` localmente em `dist/`:

```bash
make release-snapshot
```

No GitHub Actions, o workflow de CI (`.github/workflows/ci.yml`) valida `vet`, testes, E2E e build snapshot em pushes e pull requests para `main`. O workflow de CD (`.github/workflows/release.yml`) publica automaticamente os releases oficiais pelo GoReleaser a cada push de tag `v*`.

---

## Licença

Distribuído sob a licença **MIT**.
