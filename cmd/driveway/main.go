package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/ronoaldo/driveway/internal/autostart"
	"github.com/ronoaldo/driveway/internal/config"
	"github.com/ronoaldo/driveway/internal/daemon"
	"github.com/ronoaldo/driveway/internal/desktopui"
	"github.com/ronoaldo/driveway/internal/fsutil"
	"github.com/ronoaldo/driveway/internal/ipc"
	"github.com/ronoaldo/driveway/internal/model"
	"github.com/ronoaldo/driveway/internal/tray"
)

var (
	version   = "dev"
	commit    = "none"
	buildDate = "unknown"
)

const (
	ipcRequestTimeout  = 15 * time.Second
	daemonStartTimeout = 5 * time.Second
	daemonPollInterval = 100 * time.Millisecond
	pingShortTimeout   = 500 * time.Millisecond
	maxCredsFileBytes  = 1 << 20 // 1 MiB
)

type cliApp struct {
	stdout        io.Writer
	stderr        io.Writer
	openURL       func(string) error
	openUI        func(context.Context, string, desktopui.Options) error
	spawnDaemon   func(socketPath string) error
	spawnTray     func(socketPath string) error
	isTrayRunning func() (bool, bool)
}

func defaultCLIApp() *cliApp {
	return &cliApp{
		stdout:        os.Stdout,
		stderr:        os.Stderr,
		openURL:       openWithXDG,
		openUI:        desktopui.Open,
		spawnDaemon:   spawnDetachedDaemon,
		spawnTray:     spawnDetachedTray,
		isTrayRunning: tray.IsRunning,
	}
}

func main() {
	app := defaultCLIApp()
	os.Exit(app.run(context.Background(), os.Args[1:]))
}

func (a *cliApp) run(ctx context.Context, args []string) int {
	if len(args) == 0 {
		if err := a.cmdUI(ctx, "", nil); err != nil {
			fmt.Fprintf(a.stderr, "Erro: %v\n", err)
			return 1
		}
		return 0
	}

	// Support optional global --socket flag before the subcommand.
	var globalSocket string
	for len(args) > 0 {
		switch {
		case args[0] == "-h" || args[0] == "--help" || args[0] == "help":
			a.printUsage()
			return 0
		case args[0] == "--socket":
			if len(args) < 2 || strings.TrimSpace(args[1]) == "" {
				fmt.Fprintln(a.stderr, "Erro: a flag --socket requer um valor")
				return 2
			}
			globalSocket = args[1]
			args = args[2:]
		case strings.HasPrefix(args[0], "--socket="):
			val := strings.TrimPrefix(args[0], "--socket=")
			if strings.TrimSpace(val) == "" {
				fmt.Fprintln(a.stderr, "Erro: a flag --socket requer um valor")
				return 2
			}
			globalSocket = val
			args = args[1:]
		default:
			goto dispatch
		}
	}

dispatch:
	if len(args) == 0 {
		if err := a.cmdUI(ctx, globalSocket, nil); err != nil {
			fmt.Fprintf(a.stderr, "Erro: %v\n", err)
			return 1
		}
		return 0
	}

	sub := args[0]
	rest := args[1:]

	var err error
	switch sub {
	case "daemon":
		err = a.cmdDaemon(ctx, globalSocket, rest)
	case "tray":
		err = a.cmdTray(ctx, globalSocket, rest)
	case "ui":
		err = a.cmdUI(ctx, globalSocket, rest)
	case "status":
		err = a.cmdStatus(ctx, globalSocket, rest)
	case "sync":
		err = a.cmdSync(ctx, globalSocket, rest)
	case "pause":
		err = a.cmdPause(ctx, globalSocket, rest)
	case "resume":
		err = a.cmdResume(ctx, globalSocket, rest)
	case "auth":
		err = a.cmdAuth(ctx, globalSocket, rest)
	case "folders":
		err = a.cmdFolders(ctx, globalSocket, rest)
	case "import":
		err = a.cmdImport(ctx, globalSocket, rest)
	case "config":
		err = a.cmdConfig(ctx, globalSocket, rest)
	case "autostart":
		err = a.cmdAutostart(ctx, globalSocket, rest)
	case "shutdown":
		err = a.cmdShutdown(ctx, globalSocket, rest)
	case "version", "--version", "-v":
		a.cmdVersion()
		return 0
	default:
		fmt.Fprintf(a.stderr, "Comando desconhecido: %q\n\n", sub)
		a.printUsage()
		return 2
	}

	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintf(a.stderr, "Erro: %v\n", err)
		return 1
	}
	return 0
}

func (a *cliApp) printUsage() {
	fmt.Fprintf(a.stdout, `driveway — Sincronizador bidirecional de Google Drive para Linux

Uso:
  driveway [comando] [opções]

Sem argumentos, abre a interface web local (equivalente a "driveway ui").

Comandos disponíveis:
  daemon        Executa o daemon de sincronização em segundo plano
  ui            Abre a interface web local e garante o ícone na bandeja (--minimized para só a bandeja)
  status        Exibe o estado atual do daemon e da sincronização
  sync          Dispara imediatamente um ciclo de sincronização
  pause         Pausa temporariamente a sincronização automática
  resume        Retoma a sincronização automática
  auth          Gerencia credenciais e autenticação OAuth 2.0 (credentials, login, logout, status)
  folders       Lista e consulta pastas remotas para sincronização seletiva (list, selected)
  import        Importa arquivos locais já baixados (ex.: migração do Insync) sem re-download
  config        Visualiza ou altera configurações (show, set)
  autostart     Gerencia inicialização automática do usuário (enable, disable, status)
  shutdown      Encerra o daemon em execução com segurança
  version       Exibe versão, commit e data de compilação

Use "driveway <comando> --help" para detalhes de cada comando.
`)
}

func (a *cliApp) newFlagSet(name string, usage func(io.Writer)) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(a.stderr)
	if usage != nil {
		fs.Usage = func() {
			usage(a.stderr)
		}
	}
	return fs
}

func resolveSocketPath(override string) (string, error) {
	if override != "" {
		return override, nil
	}
	paths, err := config.ResolvePaths()
	if err != nil {
		return "", fmt.Errorf("não foi possível resolver caminhos XDG: %w", err)
	}
	return paths.SocketFile, nil
}

func (a *cliApp) cmdDaemon(ctx context.Context, globalSocket string, args []string) error {
	opts, err := a.parseDaemonOptions(globalSocket, args, os.Getenv)
	if err != nil {
		return err
	}
	_ = os.Unsetenv("DRIVEWAY_WEBUI_TOKEN")

	d, err := daemon.New(opts)
	if err != nil {
		return err
	}

	sigCtx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	logger := log.New(a.stderr, "driveway: ", log.LstdFlags)
	go func() {
		select {
		case <-d.Ready():
			logger.Printf("daemon iniciado (socket: %s, interface web: %s)", d.SocketPath(), redactWebUIURL(d.WebUIURL()))
		case <-sigCtx.Done():
		}
	}()

	err = d.Start(sigCtx)
	if errors.Is(err, ipc.ErrAlreadyRunning) {
		return fmt.Errorf("o daemon já está em execução no socket %s", d.SocketPath())
	}
	if errors.Is(err, daemon.ErrRestartRequested) {
		logger.Printf("reiniciando daemon com o binário atualizado...")
		env := reexecDaemonEnv(os.Environ(), d.WebUIURL(), d.WebUIToken())
		return fsutil.ReexecSelf("", os.Args, env)
	}
	if err != nil {
		return err
	}
	logger.Printf("daemon encerrado com segurança")
	return nil
}

func (a *cliApp) parseDaemonOptions(globalSocket string, args []string, getenv func(string) string) (daemon.Options, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	envVal := func(key string) string {
		return strings.TrimSpace(getenv(key))
	}

	fs := a.newFlagSet("daemon", func(w io.Writer) {
		fmt.Fprintf(w, `Uso: driveway daemon [opções]

Executa o daemon de sincronização até receber SIGINT ou SIGTERM.

Opções:
  --config-dir <dir>              Diretório alternativo de configuração
  --socket <caminho>              Caminho do socket Unix IPC
  --drive-base-url <url>          URL base alternativa da API Google Drive (env: DRIVEWAY_DRIVE_BASE_URL)
  --drive-upload-url <url>        URL base alternativa de upload (env: DRIVEWAY_DRIVE_UPLOAD_URL)
  --webui-addr <host:porta>       Endereço TCP da interface web (env: DRIVEWAY_WEBUI_ADDR)
  --webui-token <token>           Token fixo de sessão da interface web (apenas QA/testes; env: DRIVEWAY_WEBUI_TOKEN)
  --oauth-callback-addr <addr>    Endereço TCP do callback OAuth (env: DRIVEWAY_OAUTH_CALLBACK_ADDR)
  --oauth-redirect-host <host>    Host anunciado na redirect_uri OAuth (env: DRIVEWAY_OAUTH_REDIRECT_HOST)
  --debounce-ms <ms>              Tempo de debounce em milissegundos (env: DRIVEWAY_DEBOUNCE_MS)
`)
	})

	configDir := fs.String("config-dir", "", "Diretório alternativo de configuração")
	socketPath := fs.String("socket", globalSocket, "Caminho do socket Unix IPC")
	driveBaseURL := fs.String("drive-base-url", envVal("DRIVEWAY_DRIVE_BASE_URL"), "URL base alternativa da API Google Drive")
	driveUploadURL := fs.String("drive-upload-url", envVal("DRIVEWAY_DRIVE_UPLOAD_URL"), "URL base alternativa de upload")
	webUIAddr := fs.String("webui-addr", envVal("DRIVEWAY_WEBUI_ADDR"), "Endereço TCP da interface web")
	webUIToken := fs.String("webui-token", envVal("DRIVEWAY_WEBUI_TOKEN"), "Token fixo de sessão da interface web (apenas QA/testes)")
	oauthCallbackAddr := fs.String("oauth-callback-addr", envVal("DRIVEWAY_OAUTH_CALLBACK_ADDR"), "Endereço TCP do callback OAuth")
	oauthRedirectHost := fs.String("oauth-redirect-host", envVal("DRIVEWAY_OAUTH_REDIRECT_HOST"), "Host anunciado na redirect_uri OAuth")

	defaultDebounceMS := 0
	var envDebounceErr error
	if rawDebounce := envVal("DRIVEWAY_DEBOUNCE_MS"); rawDebounce != "" {
		v, err := strconv.Atoi(rawDebounce)
		if err != nil {
			envDebounceErr = fmt.Errorf("valor inválido para DRIVEWAY_DEBOUNCE_MS (%q): %w", rawDebounce, err)
		} else {
			defaultDebounceMS = v
		}
	}
	debounceMS := fs.Int("debounce-ms", defaultDebounceMS, "Tempo de debounce em milissegundos")

	if err := fs.Parse(args); err != nil {
		return daemon.Options{}, err
	}

	visited := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		visited[f.Name] = true
	})
	if !visited["debounce-ms"] && envDebounceErr != nil {
		return daemon.Options{}, envDebounceErr
	}

	var customPaths config.Paths
	if *configDir != "" {
		absDir, err := filepath.Abs(*configDir)
		if err != nil {
			return daemon.Options{}, fmt.Errorf("diretório de configuração inválido: %w", err)
		}
		customPaths.ConfigDir = absDir
	}
	if *socketPath != "" {
		customPaths.SocketFile = *socketPath
	}

	var debounce time.Duration
	if *debounceMS > 0 {
		debounce = time.Duration(*debounceMS) * time.Millisecond
	}

	return daemon.Options{
		Paths:             customPaths,
		Version:           version,
		Commit:            commit,
		BuildDate:         buildDate,
		DriveBaseURL:      strings.TrimSpace(*driveBaseURL),
		DriveUploadURL:    strings.TrimSpace(*driveUploadURL),
		WebUIAddr:         strings.TrimSpace(*webUIAddr),
		WebUIToken:        strings.TrimSpace(*webUIToken),
		OAuthCallbackAddr: strings.TrimSpace(*oauthCallbackAddr),
		OAuthRedirectHost: strings.TrimSpace(*oauthRedirectHost),
		Debounce:          debounce,
	}, nil
}

func (a *cliApp) cmdTray(ctx context.Context, globalSocket string, args []string) error {
	fs := a.newFlagSet("tray", func(w io.Writer) {
		fmt.Fprintf(w, "Uso: driveway tray [--socket <caminho>]\n\nAlias legado para 'driveway ui --minimized'.\n")
	})
	socketPath := fs.String("socket", globalSocket, "Caminho do socket Unix IPC")
	if err := fs.Parse(args); err != nil {
		return err
	}

	sock, err := resolveSocketPath(*socketPath)
	if err != nil {
		return err
	}
	return a.runTray(ctx, sock)
}

func (a *cliApp) runTray(ctx context.Context, sock string) error {
	sigCtx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	runner := tray.New(tray.Options{
		SocketPath: sock,
		OpenURL:    newTrayUILauncher(sock, a.openURL),
	})
	err := runner.Run(sigCtx)
	if errors.Is(err, tray.ErrRestartRequested) {
		return fsutil.ReexecSelf("", os.Args, os.Environ())
	}
	if errors.Is(err, tray.ErrAlreadyRunning) {
		return nil
	}
	return err
}

func (a *cliApp) cmdUI(ctx context.Context, globalSocket string, args []string) error {
	fs := a.newFlagSet("ui", func(w io.Writer) {
		fmt.Fprintf(w, "Uso: driveway ui [--minimized] [--browser] [--socket <caminho>]\n\nInicia o daemon em segundo plano (se necessário), garante o ícone na bandeja e abre a interface web local.\n")
	})
	minimized := fs.Bool("minimized", false, "Executar apenas o ícone na bandeja do sistema (sem abrir a janela)")
	browser := fs.Bool("browser", false, "Abrir no navegador padrão em vez da janela nativa")
	socketPath := fs.String("socket", globalSocket, "Caminho do socket Unix IPC")
	if err := fs.Parse(args); err != nil {
		return err
	}

	sock, err := resolveSocketPath(*socketPath)
	if err != nil {
		return err
	}

	client := ipc.NewClient(sock)
	defer client.Close()

	pingCtx, pingCancel := context.WithTimeout(ctx, pingShortTimeout)
	pingErr := client.Ping(pingCtx)
	pingCancel()

	if pingErr != nil {
		fmt.Fprintf(a.stdout, "Daemon não está em execução; iniciando em segundo plano...\n")
		if err := a.spawnDaemon(*socketPath); err != nil {
			return fmt.Errorf("falha ao iniciar o daemon em segundo plano: %w", err)
		}
		if err := waitForDaemon(ctx, client, daemonStartTimeout); err != nil {
			return fmt.Errorf("daemon não respondeu após %s: %w", daemonStartTimeout, err)
		}
	}

	if *minimized {
		return a.runTray(ctx, sock)
	}

	if a.isTrayRunning != nil && a.spawnTray != nil {
		if running, dbusOK := a.isTrayRunning(); dbusOK && !running {
			if err := a.spawnTray(*socketPath); err != nil {
				fmt.Fprintf(a.stderr, "Aviso: não foi possível iniciar o ícone na bandeja (%v).\n", err)
			}
		}
	}

	reqCtx, cancel := context.WithTimeout(ctx, ipcRequestTimeout)
	defer cancel()

	snap, err := client.Status(reqCtx)
	if err != nil {
		return formatIPCError(err)
	}
	if snap.WebUIURL == "" {
		return errors.New("o daemon não informou o endereço da interface web")
	}

	fmt.Fprintf(a.stdout, "Interface web disponível em: %s\n", redactWebUIURL(snap.WebUIURL))
	handoffURL := exchangeForHandoff(ctx, snap.WebUIURL)
	if a.openUI != nil {
		err := a.openUI(ctx, handoffURL, desktopui.Options{
			Title:        "driveway",
			ForceBrowser: *browser,
			FallbackOpen: a.openURL,
		})
		if err != nil {
			fmt.Fprintf(a.stderr, "Aviso: não foi possível abrir a interface automaticamente (%v). Abra o link acima manualmente.\n", err)
		}
	} else if a.openURL != nil {
		if err := a.openURL(handoffURL); err != nil {
			fmt.Fprintf(a.stderr, "Aviso: não foi possível abrir o navegador automaticamente (%v). Abra o link acima manualmente.\n", err)
		}
	}
	return nil
}

func (a *cliApp) cmdStatus(ctx context.Context, globalSocket string, args []string) error {
	fs := a.newFlagSet("status", func(w io.Writer) {
		fmt.Fprintf(w, "Uso: driveway status [--json] [--socket <caminho>]\n\nExibe o estado atual da sincronização.\n")
	})
	asJSON := fs.Bool("json", false, "Exibir saída em formato JSON")
	socketPath := fs.String("socket", globalSocket, "Caminho do socket Unix IPC")
	if err := fs.Parse(args); err != nil {
		return err
	}

	client, err := dialClient(*socketPath)
	if err != nil {
		return err
	}
	defer client.Close()

	reqCtx, cancel := context.WithTimeout(ctx, ipcRequestTimeout)
	defer cancel()

	snap, err := client.Status(reqCtx)
	if err != nil {
		return formatIPCError(err)
	}
	snap.WebUIURL = redactWebUIURL(snap.WebUIURL)

	if *asJSON {
		return writeJSON(a.stdout, snap)
	}

	fmt.Fprintf(a.stdout, "Estado:            %s\n", formatSyncStatePTBR(snap.State))
	if len(snap.Accounts) > 0 {
		fmt.Fprintf(a.stdout, "Contas Google (%d):\n", len(snap.Accounts))
		for _, acct := range snap.Accounts {
			email := acct.Email
			if email == "" {
				email = acct.ID
			}
			stateText := formatSyncStatePTBR(acct.State)
			if acct.LastError != "" {
				stateText += " — " + acct.LastError
			}
			fmt.Fprintf(a.stdout, "  - %s [%s] (%s)\n", email, acct.ID, stateText)
		}
	} else if snap.AccountEmail != "" {
		fmt.Fprintf(a.stdout, "Conta Google:      %s\n", snap.AccountEmail)
	} else {
		fmt.Fprintf(a.stdout, "Conta Google:      (não conectada)\n")
	}
	fmt.Fprintf(a.stdout, "Pasta local:       %s\n", snap.LocalRoot)
	if snap.WebUIURL != "" {
		fmt.Fprintf(a.stdout, "Interface web:     %s\n", snap.WebUIURL)
	}
	fmt.Fprintf(a.stdout, "Início automático: %s\n", boolPTBR(snap.AutostartOn))
	if snap.CurrentFile != "" {
		fmt.Fprintf(a.stdout, "Arquivo atual:     %s\n", snap.CurrentFile)
	}
	if snap.ProgressTotal > 0 {
		fmt.Fprintf(a.stdout, "Progresso:         %d/%d\n", snap.ProgressDone, snap.ProgressTotal)
	}
	if snap.PendingCount > 0 {
		fmt.Fprintf(a.stdout, "Pendentes:         %d\n", snap.PendingCount)
	}
	if snap.LastSyncAt != nil {
		fmt.Fprintf(a.stdout, "Última sinc.:      %s\n", snap.LastSyncAt.Local().Format("2006-01-02 15:04:05"))
	} else {
		fmt.Fprintf(a.stdout, "Última sinc.:      nunca\n")
	}
	if snap.LastError != "" {
		fmt.Fprintf(a.stdout, "Último erro:       %s\n", snap.LastError)
	}
	if len(snap.RecentActivity) > 0 {
		fmt.Fprintf(a.stdout, "\nAtividades recentes:\n")
		limit := len(snap.RecentActivity)
		if limit > 10 {
			limit = 10
		}
		for _, act := range snap.RecentActivity[:limit] {
			ts := act.Timestamp.Local().Format("15:04:05")
			if act.Detail != "" {
				fmt.Fprintf(a.stdout, "  [%s] %-12s %s (%s)\n", ts, act.Action, act.Path, act.Detail)
			} else {
				fmt.Fprintf(a.stdout, "  [%s] %-12s %s\n", ts, act.Action, act.Path)
			}
		}
	}
	return nil
}

func (a *cliApp) cmdSync(ctx context.Context, globalSocket string, args []string) error {
	return a.runAccountAction(ctx, globalSocket, args, "sync",
		"Uso: driveway sync [--account <id>] [--socket <caminho>]\n\nDispara imediatamente uma sincronização.\n",
		"Sincronização solicitada com sucesso.\n",
		(*ipc.Client).SyncAccount,
	)
}

func (a *cliApp) cmdPause(ctx context.Context, globalSocket string, args []string) error {
	return a.runAccountAction(ctx, globalSocket, args, "pause",
		"Uso: driveway pause [--account <id>] [--socket <caminho>]\n\nPausa a sincronização automática.\n",
		"Sincronização pausada.\n",
		(*ipc.Client).PauseAccount,
	)
}

func (a *cliApp) cmdResume(ctx context.Context, globalSocket string, args []string) error {
	return a.runAccountAction(ctx, globalSocket, args, "resume",
		"Uso: driveway resume [--account <id>] [--socket <caminho>]\n\nRetoma a sincronização automática.\n",
		"Sincronização retomada.\n",
		(*ipc.Client).ResumeAccount,
	)
}

func (a *cliApp) runAccountAction(
	ctx context.Context,
	globalSocket string,
	args []string,
	name string,
	usageText string,
	successMsg string,
	fn func(*ipc.Client, context.Context, string) error,
) error {
	fs := a.newFlagSet(name, func(w io.Writer) {
		fmt.Fprint(w, usageText)
	})
	accountID := fs.String("account", "", "ID da conta Google (opcional)")
	socketPath := fs.String("socket", globalSocket, "Caminho do socket Unix IPC")
	if err := fs.Parse(args); err != nil {
		return err
	}

	client, err := dialClient(*socketPath)
	if err != nil {
		return err
	}
	defer client.Close()

	reqCtx, cancel := context.WithTimeout(ctx, ipcRequestTimeout)
	defer cancel()

	if err := fn(client, reqCtx, *accountID); err != nil {
		return formatIPCError(err)
	}
	fmt.Fprint(a.stdout, successMsg)
	return nil
}

func (a *cliApp) cmdAuth(ctx context.Context, globalSocket string, args []string) error {
	usage := func(w io.Writer) {
		fmt.Fprintf(w, `Uso:
  driveway auth credentials <caminho> [--socket <caminho>]
  driveway auth login [--socket <caminho>]
  driveway auth logout [--account <id>] [--socket <caminho>]
  driveway auth status [--socket <caminho>]
`)
	}
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		usage(a.stdout)
		return nil
	}

	sub := args[0]
	rest := args[1:]

	switch sub {
	case "credentials":
		fs := a.newFlagSet("auth credentials", usage)
		socketPath := fs.String("socket", globalSocket, "Caminho do socket Unix IPC")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if fs.NArg() != 1 {
			usage(a.stderr)
			return errors.New("informe o caminho do arquivo credentials.json")
		}
		credPath := fs.Arg(0)
		f, err := os.Open(credPath)
		if err != nil {
			return fmt.Errorf("falha ao ler credenciais em %s: %w", credPath, err)
		}
		raw, err := io.ReadAll(io.LimitReader(f, maxCredsFileBytes+1))
		_ = f.Close()
		if err != nil {
			return fmt.Errorf("falha ao ler credenciais em %s: %w", credPath, err)
		}
		if len(raw) > maxCredsFileBytes {
			return fmt.Errorf("arquivo de credenciais %s excede o limite de %d bytes", credPath, maxCredsFileBytes)
		}

		client, err := dialClient(*socketPath)
		if err != nil {
			return err
		}
		defer client.Close()

		reqCtx, cancel := context.WithTimeout(ctx, ipcRequestTimeout)
		defer cancel()

		if err := client.SaveCredentials(reqCtx, raw); err != nil {
			return formatIPCError(err)
		}
		fmt.Fprintf(a.stdout, "Credenciais OAuth salvas com sucesso.\n")
		return nil

	case "login":
		fs := a.newFlagSet("auth login", usage)
		socketPath := fs.String("socket", globalSocket, "Caminho do socket Unix IPC")
		if err := fs.Parse(rest); err != nil {
			return err
		}

		client, err := dialClient(*socketPath)
		if err != nil {
			return err
		}
		defer client.Close()

		reqCtx, cancel := context.WithTimeout(ctx, ipcRequestTimeout)
		defer cancel()

		authURL, err := client.StartAuth(reqCtx)
		if err != nil {
			return formatIPCError(err)
		}
		fmt.Fprintf(a.stdout, "Abra a URL abaixo no navegador para autorizar sua conta Google:\n%s\n", authURL)
		if a.openURL != nil {
			if err := a.openURL(authURL); err != nil {
				fmt.Fprintf(a.stderr, "Aviso: não foi possível abrir o navegador automaticamente (%v).\n", err)
			}
		}
		return nil

	case "logout":
		fs := a.newFlagSet("auth logout", usage)
		accountID := fs.String("account", "", "ID da conta Google a remover (opcional)")
		socketPath := fs.String("socket", globalSocket, "Caminho do socket Unix IPC")
		if err := fs.Parse(rest); err != nil {
			return err
		}

		client, err := dialClient(*socketPath)
		if err != nil {
			return err
		}
		defer client.Close()

		reqCtx, cancel := context.WithTimeout(ctx, ipcRequestTimeout)
		defer cancel()

		if *accountID != "" {
			if err := client.RemoveAccount(reqCtx, *accountID); err != nil {
				return formatIPCError(err)
			}
		} else {
			if err := client.Logout(reqCtx); err != nil {
				return formatIPCError(err)
			}
		}
		fmt.Fprintf(a.stdout, "Sessão encerrada com sucesso.\n")
		return nil

	case "status":
		fs := a.newFlagSet("auth status", usage)
		socketPath := fs.String("socket", globalSocket, "Caminho do socket Unix IPC")
		if err := fs.Parse(rest); err != nil {
			return err
		}

		client, err := dialClient(*socketPath)
		if err != nil {
			return err
		}
		defer client.Close()

		reqCtx, cancel := context.WithTimeout(ctx, ipcRequestTimeout)
		defer cancel()

		snap, err := client.Status(reqCtx)
		if err != nil {
			return formatIPCError(err)
		}
		if snap.State == model.StateUnauth && len(snap.Accounts) == 0 {
			fmt.Fprintf(a.stdout, "Não autenticado.\n")
		} else if len(snap.Accounts) > 1 {
			fmt.Fprintf(a.stdout, "Contas conectadas (%d):\n", len(snap.Accounts))
			for _, acct := range snap.Accounts {
				fmt.Fprintf(a.stdout, "  - %s [%s] (%s)\n", acct.Email, acct.ID, formatSyncStatePTBR(acct.State))
			}
		} else {
			fmt.Fprintf(a.stdout, "Autenticado como: %s\n", snap.AccountEmail)
		}
		return nil

	default:
		usage(a.stderr)
		return fmt.Errorf("subcomando auth desconhecido: %q", sub)
	}
}

func (a *cliApp) cmdFolders(ctx context.Context, globalSocket string, args []string) error {
	usage := func(w io.Writer) {
		fmt.Fprintf(w, `Uso:
  driveway folders list [--account <id>] [--parent <id>] [--shared] [--json] [--socket <caminho>]
  driveway folders selected [--account <id>] [--json] [--socket <caminho>]
`)
	}
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		usage(a.stdout)
		return nil
	}

	sub := args[0]
	rest := args[1:]

	switch sub {
	case "list":
		fs := a.newFlagSet("folders list", usage)
		accountID := fs.String("account", "", "ID da conta Google (opcional)")
		parentID := fs.String("parent", "", "ID da pasta pai no Google Drive")
		shared := fs.Bool("shared", false, "Listar pastas compartilhadas comigo")
		asJSON := fs.Bool("json", false, "Exibir saída em formato JSON")
		socketPath := fs.String("socket", globalSocket, "Caminho do socket Unix IPC")
		if err := fs.Parse(rest); err != nil {
			return err
		}

		client, err := dialClient(*socketPath)
		if err != nil {
			return err
		}
		defer client.Close()

		reqCtx, cancel := context.WithTimeout(ctx, ipcRequestTimeout)
		defer cancel()

		folders, err := client.ListAccountRemoteFolders(reqCtx, *accountID, *parentID, *shared)
		if err != nil {
			return formatIPCError(err)
		}
		if *asJSON {
			return writeJSON(a.stdout, folders)
		}
		if len(folders) == 0 {
			fmt.Fprintf(a.stdout, "Nenhuma pasta encontrada.\n")
			return nil
		}

		tw := tabwriter.NewWriter(a.stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintf(tw, "ID\tNOME\tCOMPARTILHADA\tSUBPASTAS\n")
		for _, f := range folders {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", f.DriveID, f.Name, boolPTBR(f.IsShared), boolPTBR(f.HasKids))
		}
		return tw.Flush()

	case "selected":
		fs := a.newFlagSet("folders selected", usage)
		accountID := fs.String("account", "", "ID da conta Google (opcional)")
		asJSON := fs.Bool("json", false, "Exibir saída em formato JSON")
		socketPath := fs.String("socket", globalSocket, "Caminho do socket Unix IPC")
		if err := fs.Parse(rest); err != nil {
			return err
		}

		client, err := dialClient(*socketPath)
		if err != nil {
			return err
		}
		defer client.Close()

		reqCtx, cancel := context.WithTimeout(ctx, ipcRequestTimeout)
		defer cancel()

		folders, err := client.GetAccountSelectedFolders(reqCtx, *accountID)
		if err != nil {
			return formatIPCError(err)
		}
		if *asJSON {
			return writeJSON(a.stdout, folders)
		}
		if len(folders) == 0 {
			fmt.Fprintf(a.stdout, "Nenhuma pasta específica selecionada.\n")
			return nil
		}

		tw := tabwriter.NewWriter(a.stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintf(tw, "ID\tNOME\tSUBPASTA LOCAL\tCOMPARTILHADA\n")
		for _, f := range folders {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", f.DriveID, f.Name, f.LocalSubdir, boolPTBR(f.IsShared))
		}
		return tw.Flush()

	default:
		usage(a.stderr)
		return fmt.Errorf("subcomando folders desconhecido: %q", sub)
	}
}

func (a *cliApp) cmdImport(ctx context.Context, globalSocket string, args []string) error {
	usage := func(w io.Writer) {
		fmt.Fprintf(w, `Uso:
  driveway import [opções] <pasta-local-origem>

Compara arquivos locais já existentes (ex.: diretório do Insync) contra o Google Drive
e vincula binários idênticos sem baixar novamente nem duplicar arquivos na nuvem.
Por padrão executa apenas uma simulação (dry-run); use --apply para aplicar.

Opções:
  --account <id|email>       Conta Google alvo (opcional se houver apenas uma)
  --target <caminho>         Pasta remota de destino (ex.: "/", "Projetos", "Shared/Equipe")
  --folder-id <id>           ID exato da pasta remota de destino (alternativo a --target)
  --shared                   Indica pasta em "Compartilhados comigo"
  --apply                    Aplica a importação (move binários idênticos e envia duplicados/exports para a Lixeira)
  --select                   Adiciona a pasta importada às pastas selecionadas ao concluir --apply (padrão: true)
  --clean-empty-dirs         Remove subpastas da origem que ficarem vazias após --apply (padrão: true)
  --json                     Exibe o relatório em formato JSON
  --socket <caminho>         Caminho do socket Unix IPC
`)
	}

	fs := a.newFlagSet("import", usage)
	accountID := fs.String("account", "", "ID ou e-mail da conta Google (opcional)")
	targetPath := fs.String("target", "", "Pasta remota de destino no Drive")
	folderID := fs.String("folder-id", "", "ID da pasta remota de destino no Drive")
	shared := fs.Bool("shared", false, "Pasta pertence a Compartilhados comigo")
	apply := fs.Bool("apply", false, "Aplica movimentações e envio para a Lixeira")
	selectFolder := fs.Bool("select", true, "Adiciona a pasta às pastas selecionadas após --apply")
	cleanEmptyDirs := fs.Bool("clean-empty-dirs", true, "Remove subpastas vazias restantes na origem após --apply")
	asJSON := fs.Bool("json", false, "Exibe relatório em JSON")
	socketPath := fs.String("socket", globalSocket, "Caminho do socket Unix IPC")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		usage(a.stderr)
		return errors.New("informe exatamente um diretório local de origem (coloque as opções antes do caminho)")
	}

	srcAbs, err := filepath.Abs(fs.Arg(0))
	if err != nil {
		return fmt.Errorf("não foi possível resolver caminho de origem %q: %w", fs.Arg(0), err)
	}

	client, err := dialClient(*socketPath)
	if err != nil {
		return err
	}
	defer client.Close()

	sigCtx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	req := model.ImportRequest{
		SourceDir:      srcAbs,
		TargetPath:     *targetPath,
		FolderID:       *folderID,
		Shared:         *shared,
		Apply:          *apply,
		SelectFolder:   *selectFolder,
		CleanEmptyDirs: *cleanEmptyDirs,
	}
	report, err := client.ImportAccountLocal(sigCtx, *accountID, req)
	if err != nil {
		return formatIPCError(err)
	}
	if *asJSON {
		return writeJSON(a.stdout, report)
	}
	printImportReport(a.stdout, report)
	return nil
}

func printImportReport(w io.Writer, r model.ImportReport) {
	mode := "SIMULAÇÃO (dry-run — nenhuma alteração feita)"
	if r.Applied {
		if r.Cancelled {
			mode = "APLICADO PARCIALMENTE (interrompido — execute novamente para continuar)"
		} else {
			mode = "APLICADO"
		}
	}
	fmt.Fprintf(w, "Modo:                 %s\n", mode)
	fmt.Fprintf(w, "Conta:                %s\n", r.AccountEmail)
	fmt.Fprintf(w, "Origem:               %s\n", r.SourceDir)
	fmt.Fprintf(w, "Destino remoto:       %s (ID: %s)\n", r.TargetFolderName, r.TargetFolderID)
	fmt.Fprintf(w, "Destino local:        %s\n", r.TargetLocalRel)
	fmt.Fprintf(w, "Download economizado: %s\n", formatBytesIEC(r.BytesSaved))
	fmt.Fprintf(w, "\nResumo:\n")
	fmt.Fprintf(w, "  Binários movidos para o Driveway:         %d\n", r.MovedCount)
	fmt.Fprintf(w, "  Duplicados idênticos enviados à Lixeira:  %d\n", r.TrashedDuplicateCount)
	if r.Applied {
		fmt.Fprintf(w, "  Artefatos Workspace enviados à Lixeira:   %d\n", r.TrashedWorkspaceCount)
	} else {
		fmt.Fprintf(w, "  Artefatos Workspace ignorados (p/ Lixeira): %d\n", r.WorkspaceIgnoredCount)
	}
	fmt.Fprintf(w, "  Mantidos na origem (MD5 divergente):      %d\n", r.ChecksumMismatchCount)
	fmt.Fprintf(w, "  Mantidos na origem (somente locais):      %d\n", r.LocalOnlyCount)
	fmt.Fprintf(w, "  Mantidos (já existem c/ outro MD5):       %d\n", r.ConflictExistingCount)
	fmt.Fprintf(w, "  Links simbólicos ignorados:               %d\n", r.SymlinkSkippedCount)
	if r.Applied && r.CleanedEmptyDirCount > 0 {
		fmt.Fprintf(w, "  Subpastas vazias removidas na origem:     %d\n", r.CleanedEmptyDirCount)
	}
	if r.Applied {
		fmt.Fprintf(w, "  Pasta adicionada à sincronização:         %s\n", boolPTBR(r.FolderSelected))
		fmt.Fprintf(w, "  Sincronização disparada:                  %s\n", boolPTBR(r.SyncTriggered))
	}

	printSampleSection(w, "Exemplos de binários a mover / movidos", r.SampleMoved, r.MovedCount)
	printSampleSection(w, "Duplicados idênticos (Lixeira)", r.SampleTrashedDuplicate, r.TrashedDuplicateCount)
	printSampleSection(w, "Artefatos Workspace ignorados", r.SampleWorkspaceIgnored, r.WorkspaceIgnoredCount)
	printSampleSection(w, "Conflitos com arquivo existente no destino", r.SampleConflictExisting, r.ConflictExistingCount)
	printSampleSection(w, "Arquivos com MD5 divergente (mantidos na origem)", r.SampleChecksumMismatch, r.ChecksumMismatchCount)
	printSampleSection(w, "Arquivos somente locais (mantidos na origem)", r.SampleLocalOnly, r.LocalOnlyCount)
	printSampleSection(w, "Links simbólicos ignorados", r.SampleSymlinkSkipped, r.SymlinkSkippedCount)

	if len(r.Warnings) > 0 {
		fmt.Fprintf(w, "\nAvisos:\n")
		for _, warn := range r.Warnings {
			fmt.Fprintf(w, "  - %s\n", warn)
		}
	}
	if !r.Applied {
		fmt.Fprintf(w, "\nPara aplicar esta importação, execute novamente o comando adicionando --apply.\n")
	}
}

func printSampleSection(w io.Writer, title string, items []string, total int) {
	if len(items) == 0 {
		return
	}
	fmt.Fprintf(w, "\n%s:\n", title)
	for _, item := range items {
		fmt.Fprintf(w, "  - %s\n", item)
	}
	if total > len(items) {
		fmt.Fprintf(w, "  ... e mais %d item(ns)\n", total-len(items))
	}
}

func formatBytesIEC(b int64) string {
	if b < 1024 {
		return fmt.Sprintf("%d B", b)
	}
	units := []string{"KiB", "MiB", "GiB", "TiB"}
	val := float64(b)
	for _, u := range units {
		val /= 1024
		if val < 1024 || u == units[len(units)-1] {
			return fmt.Sprintf("%.1f %s", val, u)
		}
	}
	return fmt.Sprintf("%d B", b)
}

func (a *cliApp) cmdConfig(ctx context.Context, globalSocket string, args []string) error {
	usage := func(w io.Writer) {
		fmt.Fprintf(w, `Uso:
  driveway config show [--json] [--socket <caminho>]
  driveway config set [opções]

Opções de "config set":
  --local-root <dir>              Diretório local de sincronização
  --workspace-mode <modo>         Modo Google Workspace (bidirectional, download_only, shortcut, ignore)
  --export-format <formato>       Formato de exportação Workspace (odf, ooxml, pdf)
  --poll-interval <segundos>      Intervalo de verificação incremental em segundos
  --full-scan-interval <minutos>  Intervalo de varredura completa em minutos
  --sync-all-my-drive <bool>      Sincronizar todo o Meu Drive (true/false)
  --desktop-notify <bool>         Habilitar notificações na área de trabalho (true/false)
  --socket <caminho>              Caminho do socket Unix IPC
`)
	}
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		usage(a.stdout)
		return nil
	}

	sub := args[0]
	rest := args[1:]

	switch sub {
	case "show":
		fs := a.newFlagSet("config show", usage)
		asJSON := fs.Bool("json", false, "Exibir saída em formato JSON")
		socketPath := fs.String("socket", globalSocket, "Caminho do socket Unix IPC")
		if err := fs.Parse(rest); err != nil {
			return err
		}

		client, err := dialClient(*socketPath)
		if err != nil {
			return err
		}
		defer client.Close()

		reqCtx, cancel := context.WithTimeout(ctx, ipcRequestTimeout)
		defer cancel()

		cfg, err := client.GetConfig(reqCtx)
		if err != nil {
			return formatIPCError(err)
		}
		if *asJSON {
			return writeJSON(a.stdout, cfg)
		}

		fmt.Fprintf(a.stdout, "Pasta local:          %s\n", cfg.LocalRoot)
		fmt.Fprintf(a.stdout, "Credenciais:          %s\n", cfg.CredentialsPath)
		fmt.Fprintf(a.stdout, "Intervalo polling:    %ds\n", cfg.PollIntervalSec)
		fmt.Fprintf(a.stdout, "Varredura completa:   %dmin\n", cfg.FullScanIntervalMin)
		fmt.Fprintf(a.stdout, "Modo Workspace:       %s\n", cfg.WorkspaceMode)
		fmt.Fprintf(a.stdout, "Formato exportação:   %s\n", cfg.ExportFormat)
		fmt.Fprintf(a.stdout, "Sinc. todo Meu Drive: %s\n", boolPTBR(cfg.SyncAllMyDrive))
		fmt.Fprintf(a.stdout, "Notificações desktop: %s\n", boolPTBR(cfg.DesktopNotify))
		return nil

	case "set":
		fs := a.newFlagSet("config set", usage)
		localRoot := fs.String("local-root", "", "Diretório local de sincronização")
		workspaceMode := fs.String("workspace-mode", "", "Modo Google Workspace (bidirectional, download_only, shortcut, ignore)")
		exportFormat := fs.String("export-format", "", "Formato de exportação (odf, ooxml, pdf)")
		pollInterval := fs.Int("poll-interval", 0, "Intervalo de polling em segundos")
		fullScanInterval := fs.Int("full-scan-interval", 0, "Intervalo de varredura completa em minutos")
		syncAllMyDrive := fs.Bool("sync-all-my-drive", false, "Sincronizar todo o Meu Drive")
		desktopNotify := fs.Bool("desktop-notify", false, "Notificações na área de trabalho")
		socketPath := fs.String("socket", globalSocket, "Caminho do socket Unix IPC")
		if err := fs.Parse(rest); err != nil {
			return err
		}

		visited := make(map[string]bool)
		fs.Visit(func(f *flag.Flag) {
			if f.Name != "socket" {
				visited[f.Name] = true
			}
		})
		if len(visited) == 0 {
			usage(a.stderr)
			return errors.New("informe ao menos uma opção de configuração para alterar")
		}

		client, err := dialClient(*socketPath)
		if err != nil {
			return err
		}
		defer client.Close()

		reqCtx, cancel := context.WithTimeout(ctx, ipcRequestTimeout)
		defer cancel()

		cfg, err := client.GetConfig(reqCtx)
		if err != nil {
			return formatIPCError(err)
		}

		if visited["local-root"] {
			cfg.LocalRoot = *localRoot
		}
		if visited["workspace-mode"] {
			cfg.WorkspaceMode = model.WorkspaceMode(*workspaceMode)
		}
		if visited["export-format"] {
			cfg.ExportFormat = model.ExportFormat(*exportFormat)
		}
		if visited["poll-interval"] {
			cfg.PollIntervalSec = *pollInterval
		}
		if visited["full-scan-interval"] {
			cfg.FullScanIntervalMin = *fullScanInterval
		}
		if visited["sync-all-my-drive"] {
			cfg.SyncAllMyDrive = *syncAllMyDrive
		}
		if visited["desktop-notify"] {
			cfg.DesktopNotify = *desktopNotify
		}

		updated, err := client.UpdateConfig(reqCtx, cfg)
		if err != nil {
			return formatIPCError(err)
		}
		fmt.Fprintf(a.stdout, "Configuração atualizada com sucesso.\n")
		return writeJSON(a.stdout, updated)

	default:
		usage(a.stderr)
		return fmt.Errorf("subcomando config desconhecido: %q", sub)
	}
}

func (a *cliApp) cmdAutostart(ctx context.Context, globalSocket string, args []string) error {
	usage := func(w io.Writer) {
		fmt.Fprintf(w, `Uso:
  driveway autostart enable [--socket <caminho>]
  driveway autostart disable [--socket <caminho>]
  driveway autostart status [--socket <caminho>]
`)
	}
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		usage(a.stdout)
		return nil
	}

	sub := args[0]
	rest := args[1:]

	fs := a.newFlagSet("autostart "+sub, usage)
	socketPath := fs.String("socket", globalSocket, "Caminho do socket Unix IPC")
	if err := fs.Parse(rest); err != nil {
		return err
	}

	// Prefer talking to the running daemon so Web UI and tray stay in sync;
	// fall back cleanly to local autostart.Manager when the daemon is offline.
	client, sockErr := dialClient(*socketPath)
	if sockErr == nil {
		defer client.Close()
		pingCtx, pingCancel := context.WithTimeout(ctx, pingShortTimeout)
		if client.Ping(pingCtx) == nil {
			pingCancel()
			reqCtx, cancel := context.WithTimeout(ctx, ipcRequestTimeout)
			defer cancel()

			switch sub {
			case "enable":
				if err := client.SetAutostart(reqCtx, true); err != nil {
					return formatIPCError(err)
				}
				fmt.Fprintf(a.stdout, "Inicialização automática ativada.\n")
				return nil
			case "disable":
				if err := client.SetAutostart(reqCtx, false); err != nil {
					return formatIPCError(err)
				}
				fmt.Fprintf(a.stdout, "Inicialização automática desativada.\n")
				return nil
			case "status":
				snap, err := client.Status(reqCtx)
				if err != nil {
					return formatIPCError(err)
				}
				if snap.AutostartOn {
					fmt.Fprintf(a.stdout, "Inicialização automática: ativada\n")
				} else {
					fmt.Fprintf(a.stdout, "Inicialização automática: desativada\n")
				}
				return nil
			default:
				usage(a.stderr)
				return fmt.Errorf("subcomando autostart desconhecido: %q", sub)
			}
		}
		pingCancel()
	}

	mgr, err := autostart.NewManager("")
	if err != nil {
		return err
	}
	switch sub {
	case "enable":
		if err := mgr.Enable(); err != nil {
			return err
		}
		fmt.Fprintf(a.stdout, "Inicialização automática ativada.\n")
		return nil
	case "disable":
		if err := mgr.Disable(); err != nil {
			return err
		}
		fmt.Fprintf(a.stdout, "Inicialização automática desativada.\n")
		return nil
	case "status":
		if mgr.IsEnabled() {
			fmt.Fprintf(a.stdout, "Inicialização automática: ativada\n")
		} else {
			fmt.Fprintf(a.stdout, "Inicialização automática: desativada\n")
		}
		return nil
	default:
		usage(a.stderr)
		return fmt.Errorf("subcomando autostart desconhecido: %q", sub)
	}
}

func (a *cliApp) cmdShutdown(ctx context.Context, globalSocket string, args []string) error {
	fs := a.newFlagSet("shutdown", func(w io.Writer) {
		fmt.Fprintf(w, "Uso: driveway shutdown [--socket <caminho>]\n\nSolicita o encerramento seguro do daemon.\n")
	})
	socketPath := fs.String("socket", globalSocket, "Caminho do socket Unix IPC")
	if err := fs.Parse(args); err != nil {
		return err
	}

	client, err := dialClient(*socketPath)
	if err != nil {
		return err
	}
	defer client.Close()

	reqCtx, cancel := context.WithTimeout(ctx, ipcRequestTimeout)
	defer cancel()

	if err := client.Shutdown(reqCtx); err != nil {
		return formatIPCError(err)
	}
	fmt.Fprintf(a.stdout, "Encerramento do daemon solicitado.\n")
	return nil
}

func (a *cliApp) cmdVersion() {
	fmt.Fprintf(a.stdout, "driveway %s (commit: %s, build: %s)\n", version, commit, buildDate)
}

func dialClient(socketOverride string) (*ipc.Client, error) {
	sock, err := resolveSocketPath(socketOverride)
	if err != nil {
		return nil, err
	}
	return ipc.NewClient(sock), nil
}

func waitForDaemon(ctx context.Context, client *ipc.Client, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		pingCtx, cancel := context.WithTimeout(ctx, pingShortTimeout)
		err := client.Ping(pingCtx)
		cancel()
		if err == nil {
			return nil
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(daemonPollInterval):
		}
	}
	if lastErr != nil {
		return lastErr
	}
	return errors.New("tempo limite esgotado aguardando o socket IPC")
}

func spawnDetachedDaemon(socketPath string) error {
	args := []string{"daemon"}
	if socketPath != "" {
		args = append(args, "--socket", socketPath)
	}
	return spawnDetachedSubcommand(args...)
}

func spawnDetachedTray(socketPath string) error {
	args := []string{"ui", "--minimized"}
	if socketPath != "" {
		args = append(args, "--socket", socketPath)
	}
	return spawnDetachedSubcommand(args...)
}

func spawnDetachedSubcommand(args ...string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, args...)
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

func openWithXDG(target string) error {
	u, err := url.Parse(strings.TrimSpace(target))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("URL inválida para abertura no navegador: %q", target)
	}
	cmd := exec.Command("xdg-open", u.String())
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		_ = cmd.Wait()
	}()
	return nil
}

func newTrayUILauncher(socketPath string, fallback func(string) error) func(string) error {
	return newTrayUILauncherWithExec(os.Executable, startDetachedUI, socketPath, fallback)
}

func newTrayUILauncherWithExec(
	execPathFn func() (string, error),
	startFn func(exe string, args []string) error,
	socketPath string,
	fallback func(string) error,
) func(string) error {
	if fallback == nil {
		fallback = openWithXDG
	}
	return func(targetURL string) error {
		if execPathFn != nil && startFn != nil {
			if exe, err := execPathFn(); err == nil && exe != "" {
				args := []string{"ui"}
				if socketPath != "" {
					args = append(args, "--socket", socketPath)
				}
				if err := startFn(exe, args); err == nil {
					return nil
				}
			}
		}
		return fallback(exchangeForHandoff(context.Background(), targetURL))
	}
}

func startDetachedUI(exe string, args []string) error {
	cmd := exec.Command(exe, args...)
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		_ = cmd.Wait()
	}()
	return nil
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func formatSyncStatePTBR(st model.SyncState) string {
	switch st {
	case model.StateIdle:
		return "Atualizado (idle)"
	case model.StateSyncing:
		return "Sincronizando"
	case model.StatePaused:
		return "Pausado"
	case model.StateOffline:
		return "Sem conexão (offline)"
	case model.StateError:
		return "Erro"
	case model.StateUnauth:
		return "Não autenticado"
	default:
		return string(st)
	}
}

func boolPTBR(v bool) string {
	if v {
		return "Sim"
	}
	return "Não"
}

func formatIPCError(err error) error {
	var apiErr *ipc.APIError
	if errors.As(err, &apiErr) {
		return errors.New(apiErr.Message)
	}
	if errors.Is(err, os.ErrNotExist) || strings.Contains(err.Error(), "no such file") || strings.Contains(err.Error(), "connection refused") {
		return fmt.Errorf("não foi possível conectar ao daemon (verifique se \"driveway daemon\" está em execução): %w", err)
	}
	return err
}

func redactWebUIURL(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		if idx := strings.IndexByte(raw, '?'); idx >= 0 {
			return raw[:idx]
		}
		return raw
	}
	u.RawQuery = ""
	u.Fragment = ""
	if u.Path == "/auth" {
		u.Path = ""
	}
	return u.String()
}

func exchangeForHandoff(ctx context.Context, raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return raw
	}
	token := u.Query().Get("token")
	if token == "" {
		return raw
	}

	handoffURL := fmt.Sprintf("%s://%s/auth/handoff?token=%s", u.Scheme, u.Host, url.QueryEscape(token))
	req, err := http.NewRequestWithContext(ctx, "POST", handoffURL, nil)
	if err != nil {
		return raw
	}
	client := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if req.URL == nil || !model.IsLoopbackHost(req.URL.Hostname()) {
				return errors.New("redirect to non-loopback host rejected")
			}
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			return nil
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return raw
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return raw
	}

	var res struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16*1024)).Decode(&res); err != nil || res.Code == "" {
		return raw
	}

	return fmt.Sprintf("%s://%s/auth/exchange?code=%s", u.Scheme, u.Host, url.QueryEscape(res.Code))
}

// reexecDaemonEnv preserves the active Web UI loopback address and session token
// across an in-place daemon re-exec so any open UI window reconnects seamlessly.
func reexecDaemonEnv(base []string, webUIURL, webUIToken string) []string {
	overrides := map[string]string{}
	if u, err := url.Parse(webUIURL); err == nil && u.Host != "" {
		overrides["DRIVEWAY_WEBUI_ADDR"] = u.Host
	}
	if strings.TrimSpace(webUIToken) != "" {
		overrides["DRIVEWAY_WEBUI_TOKEN"] = webUIToken
	}
	if len(overrides) == 0 {
		return base
	}

	out := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if ok {
			if _, replaced := overrides[k]; replaced {
				continue
			}
		}
		out = append(out, entry)
	}
	for k, v := range overrides {
		out = append(out, k+"="+v)
	}
	return out
}
