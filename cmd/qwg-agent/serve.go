package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/automation"
	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/mcp"
	"github.com/qwegnai/qwegn-agent/internal/policy"
	"github.com/qwegnai/qwegn-agent/internal/sandbox"
	"github.com/qwegnai/qwegn-agent/internal/server"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/tools"
	"github.com/qwegnai/qwegn-agent/internal/ui"
	"github.com/qwegnai/qwegn-agent/internal/vault"
)

const (
	defaultStandaloneListen = "127.0.0.1:8081"
	handshakeReadTimeout    = 5 * time.Second
	shutdownGraceTimeout    = 10 * time.Second
	minSoftNofileLimit      = 4096
	gcInterval              = time.Hour
	blobGCGrace             = 60 * time.Second
)

// Compile-time interface assertions for all wired collaborators.
var (
	_ policy.SettingsProvider     = (*config.Manager)(nil)
	_ policy.GuardClient          = (*engine.Client)(nil)
	_ tools.BlobStore             = (*store.Store)(nil)
	_ tools.PlanStore             = (*store.Store)(nil)
	_ tools.MCPCaller             = (*mcp.Client)(nil)
	_ tools.MCPSearcher           = (*mcp.Registry)(nil)
	_ tools.ScreenClient          = (*engine.Client)(nil)
	_ loop.SessionStore           = (*store.Store)(nil)
	_ loop.EngineClient           = (*engine.Client)(nil)
	_ loop.PolicyEvaluator        = (*policy.Evaluator)(nil)
	_ loop.ToolExecutor           = (*tools.Registry)(nil)
	_ server.SessionStore         = (*store.Store)(nil)
	_ server.ProjectStore         = (*store.Store)(nil)
	_ server.LoopController       = (*loop.Manager)(nil)
	_ server.SettingsController   = (*config.Manager)(nil)
	_ server.EngineHealthClient   = (*engine.Client)(nil)
	_ server.MCPHealthProbe       = (*mcp.Registry)(nil)
	_ server.MCPCatalog           = (*mcp.Registry)(nil)
	_ server.AutomationController = (*automation.Manager)(nil)
	_ automation.ScreenerClient   = (*engine.Client)(nil)
)

type serveFlags struct {
	socket         string
	listen         string
	handshakeStdin bool
	parentPID      int
	dataDir        string
	engineURL      string
	workspace      string
	authTokenFile  string
	logLevel       string
}

type runtimeAuth struct {
	listenCfg    server.ListenConfig
	engineURL    string
	engineAPIKey string
}

func runServe(ctx context.Context, args []string, stdin io.Reader, _, stderr io.Writer) int {
	opts, code := parseServeFlags(args, stderr)
	if code != exitOK {
		return code
	}

	var bootstrap config.BootstrapConfig
	if opts.handshakeStdin {
		var err error
		bootstrap, err = readBootstrapWithTimeout(ctx, stdin, handshakeReadTimeout)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "qwg-agent serve: %v\n", err)
			return exitError
		}
	}

	lock, err := server.AcquireInstanceLock(filepath.Join(opts.dataDir, "agent.lock"))
	if err != nil {
		if errors.Is(err, server.ErrAlreadyRunning) {
			_, _ = fmt.Fprintf(stderr, "qwg-agent serve: %v\n", err)
			return exitLockBusy
		}
		_, _ = fmt.Fprintf(stderr, "qwg-agent serve: lock error: %v\n", err)
		return exitError
	}
	defer func() { _ = lock.Close() }()

	return executeServe(ctx, opts, bootstrap, stdin, stderr)
}

func parseServeFlags(args []string, stderr io.Writer) (serveFlags, int) {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var opts serveFlags
	fs.StringVar(&opts.socket, "socket", "", "Unix domain socket path for supervised mode (mutually exclusive with --listen)")
	fs.StringVar(&opts.listen, "listen", "", "Loopback TCP address for standalone mode (e.g. 127.0.0.1:8081)")
	fs.BoolVar(&opts.handshakeStdin, "handshake-stdin", false, "Read single-line JSON bootstrap handshake from stdin and watch for EOF")
	fs.IntVar(&opts.parentPID, "parent-pid", 0, "Parent PID to monitor for exit")
	fs.StringVar(&opts.dataDir, "data-dir", defaultDataDir(), "Agent data directory")
	fs.StringVar(&opts.engineURL, "engine-url", "", "Qwegn engine loopback URL override")
	fs.StringVar(&opts.workspace, "workspace", "", "Optional default workspace directory to validate at startup")
	fs.StringVar(&opts.authTokenFile, "auth-token-file", "", "File containing bearer token in standalone mode")
	fs.StringVar(&opts.logLevel, "log-level", "info", "Log level: debug|info|warn|error")

	if err := fs.Parse(args); err != nil {
		return serveFlags{}, exitUsage
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintln(stderr, "serve: unexpected positional arguments")
		return serveFlags{}, exitUsage
	}
	if opts.socket != "" && opts.listen != "" {
		_, _ = fmt.Fprintln(stderr, "serve: --socket and --listen are mutually exclusive")
		return serveFlags{}, exitUsage
	}
	if opts.socket == "" && opts.listen == "" {
		opts.listen = defaultStandaloneListen
	}
	if opts.listen != "" {
		if _, _, err := config.ValidateLoopbackListenAddr(opts.listen); err != nil {
			_, _ = fmt.Fprintf(stderr, "serve: %v\n", err)
			return serveFlags{}, exitUsage
		}
	}
	if opts.engineURL != "" {
		if _, err := config.ValidateLoopbackURL(opts.engineURL); err != nil {
			_, _ = fmt.Fprintf(stderr, "serve: %v\n", err)
			return serveFlags{}, exitUsage
		}
	}
	return opts, exitOK
}

func executeServe(ctx context.Context, opts serveFlags, bootstrap config.BootstrapConfig, stdin io.Reader, stderr io.Writer) int {
	cfgMgr, err := config.NewManager(opts.dataDir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "qwg-agent serve: config error: %v\n", err)
		return exitError
	}
	settings := cfgMgr.Get()
	if opts.workspace != "" {
		if _, err := config.ValidateWorkspaceRoot(opts.workspace, settings.Locked.AllowedWorkspaceRoots); err != nil {
			_, _ = fmt.Fprintf(stderr, "qwg-agent serve: invalid --workspace: %v\n", err)
			return exitUsage
		}
	}

	auth, err := resolveRuntimeAuth(opts, bootstrap, settings)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "qwg-agent serve: %v\n", err)
		return exitError
	}
	logger := server.NewRedactedLogger(stderr, parseLogLevel(opts.logLevel), []string{auth.listenCfg.AuthToken, auth.engineAPIKey})

	rt, err := wireRuntime(ctx, opts, cfgMgr, auth, logger)
	if err != nil {
		logger.Error("startup failed", "err", err)
		return exitError
	}
	defer rt.cleanup()

	serveCtx, cancelServe := context.WithCancel(ctx)
	defer cancelServe()

	var bgWG sync.WaitGroup
	startWatchers(serveCtx, cancelServe, &bgWG, opts, stdin, logger)
	startPeriodicGC(serveCtx, &bgWG, opts.dataDir, cfgMgr, rt.store, logger)

	logger.Info("qwg-agent listening", "version", version, "mode", listenModeLabel(auth.listenCfg.Mode), "addr", auth.listenCfg.Address)
	serveErr := rt.srv.ListenAndServe(serveCtx)

	cancelServe()
	shutCtx, shutCancel := context.WithTimeout(context.Background(), shutdownGraceTimeout)
	defer shutCancel()
	if rt.autoMgr != nil {
		if err := rt.autoMgr.Shutdown(shutCtx); err != nil {
			logger.Warn("automation shutdown warning", "err", err)
		}
	}
	if err := rt.loopMgr.Shutdown(shutCtx); err != nil {
		logger.Warn("loop shutdown warning", "err", err)
	}
	bgWG.Wait()

	if serveErr != nil {
		logger.Error("server exited with error", "err", serveErr)
		return exitError
	}
	return exitOK
}

type runtimeHandles struct {
	srv     *server.Server
	loopMgr *loop.Manager
	autoMgr *automation.Manager
	store   *store.Store
	cleanup func()
}

func wireRuntime(
	ctx context.Context,
	opts serveFlags,
	cfgMgr *config.Manager,
	auth runtimeAuth,
	logger *slog.Logger,
) (runtimeHandles, error) {
	softNofile := ensureMinNofileLimit(minSoftNofileLimit, logger)
	st, engClient, mcpClient, vaultMgr, cleanup, err := openCoreDeps(ctx, opts.dataDir, cfgMgr, auth, logger)
	if err != nil {
		return runtimeHandles{}, err
	}

	srv, loopMgr, autoMgr, err := buildLoopAndServer(ctx, opts, cfgMgr, auth, st, engClient, mcpClient, vaultMgr, softNofile, logger)
	if err != nil {
		cleanup()
		return runtimeHandles{}, err
	}
	return runtimeHandles{srv: srv, loopMgr: loopMgr, autoMgr: autoMgr, store: st, cleanup: cleanup}, nil
}

func openCoreDeps(
	ctx context.Context,
	dataDir string,
	cfgMgr *config.Manager,
	auth runtimeAuth,
	logger *slog.Logger,
) (*store.Store, *engine.Client, *mcp.Registry, *vault.Manager, func(), error) {
	st, err := store.Open(ctx, dataDir)
	if err != nil {
		return nil, nil, nil, nil, nil, fmt.Errorf("open store: %w", err)
	}
	report, err := st.RecoverOnBoot(ctx)
	if err != nil {
		_ = st.Close()
		return nil, nil, nil, nil, nil, fmt.Errorf("boot recovery: %w", err)
	}
	logBootRecovery(logger, report)
	_, _ = st.SweepUnreferencedBlobs(ctx, time.Now().UTC().Add(-blobGCGrace))
	sweepExpiredScratchDirs(ctx, dataDir, cfgMgr.Get().Ergonomic.ScratchTTLDays, st, logger)

	engClient, err := engine.NewClient(auth.engineURL, auth.engineAPIKey)
	if err != nil {
		_ = st.Close()
		return nil, nil, nil, nil, nil, fmt.Errorf("engine client: %w", err)
	}

	mcpTransport, err := mcp.NewHTTPTransport(strings.TrimRight(auth.engineURL, "/")+"/mcp", auth.engineAPIKey)
	if err != nil {
		_ = engClient.Close()
		_ = st.Close()
		return nil, nil, nil, nil, nil, fmt.Errorf("mcp transport: %w", err)
	}
	mcpClient, err := mcp.NewClient(mcpTransport, mcp.CuratedQwegnTools())
	if err != nil {
		_ = mcpTransport.Close()
		_ = engClient.Close()
		_ = st.Close()
		return nil, nil, nil, nil, nil, fmt.Errorf("mcp client: %w", err)
	}
	var kpOpts []vault.KeyProviderOption
	if os.Getenv("QWG_AGENT_VAULT_FILE_ONLY") == "1" {
		kpOpts = append(kpOpts, vault.WithFileKeyOnly(true))
	}
	vaultMgr, err := vault.NewManager(ctx, st, vault.NewKeyProvider(dataDir, kpOpts...))
	if err != nil {
		logger.Warn("secrets vault init warning", "err", err)
	}
	mcpRedactor := vault.NewSessionRedactor()

	qwgHome := resolveAgentDataDir(dataDir)
	extMCPs, mcpCfgErr := config.LoadExternalMCPConfig(qwgHome)
	if mcpCfgErr != nil {
		logger.Warn("failed loading agent-mcp.json", "err", mcpCfgErr)
	}
	mcpReg, err := mcp.NewRegistry(mcpClient, extMCPs)
	if err != nil {
		mcpRedactor.Clear()
		_ = vaultMgr.Close()
		_ = mcpClient.Close()
		_ = engClient.Close()
		_ = st.Close()
		return nil, nil, nil, nil, nil, fmt.Errorf("mcp registry: %w", err)
	}
	if vaultMgr != nil {
		mcpReg.SetSecretSecurity(vaultMgr, mcpRedactor)
	}
	mcpReg.WarmExternalServers()

	cleanup := func() {
		_ = mcpReg.Close()
		mcpRedactor.Clear()
		_ = vaultMgr.Close()
		_ = engClient.Close()
		_ = st.Close()
	}
	return st, engClient, mcpReg, vaultMgr, cleanup, nil
}

func buildLoopAndServer(
	ctx context.Context,
	opts serveFlags,
	cfgMgr *config.Manager,
	auth runtimeAuth,
	st *store.Store,
	engClient *engine.Client,
	mcpReg *mcp.Registry,
	vaultMgr *vault.Manager,
	softNofile int,
	logger *slog.Logger,
) (*server.Server, *loop.Manager, *automation.Manager, error) {
	runner, err := sandbox.NewSeatbeltRunner()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("seatbelt runner: %w", err)
	}
	eval, err := policy.NewEvaluator(cfgMgr, engClient, policy.WithDecisionStatus(engClient), policy.WithDecisionClient(engClient))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("policy evaluator: %w", err)
	}
	broker := policy.NewApprovalBroker(time.Duration(cfgMgr.Get().Locked.ApprovalTTLSeconds) * time.Second)
	skillCatalog := config.NewSkillCatalog(config.WithBuiltinSkills())
	reg, err := tools.NewRegistry(tools.RegistryDeps{
		Runner:    runner,
		Blobs:     st,
		Plans:     st,
		MCP:       mcpReg,
		MCPSearch: mcpReg,
		Screener:  engClient,
		Skills:    skillCatalog,
		Vault:     vaultMgr,
	})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("tools registry: %w", err)
	}

	realHome, _ := os.UserHomeDir()
	agentDataDir := resolveAgentDataDir(opts.dataDir)
	procMgr := sandbox.NewProcessManager(runner)
	hub := loop.NewEventHub(loop.DefaultEventRingCapacity)
	loopMgr, err := loop.NewManager(loop.Deps{
		Store:        st,
		Settings:     cfgMgr,
		Engine:       engClient,
		Policy:       eval,
		Broker:       broker,
		Processes:    procMgr,
		Tools:        reg,
		Vault:        vaultMgr,
		Skills:       skillCatalog,
		Hub:          hub,
		DataDir:      opts.dataDir,
		AgentDataDir: agentDataDir,
		RealHomeDir:  realHome,
		Logger:       logger,
	})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("loop manager: %w", err)
	}

	autoMgr, err := automation.NewManager(automation.Deps{
		Store:           st,
		Settings:        cfgMgr,
		Loop:            loopMgr,
		Hub:             hub,
		Runner:          runner,
		Screener:        engClient,
		Vault:           vaultMgr,
		DataDir:         opts.dataDir,
		AgentDataDir:    agentDataDir,
		RealHomeDir:     realHome,
		SoftNofileLimit: softNofile,
		Logger:          logger,
	})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("automation manager: %w", err)
	}
	loopMgr.SetAutomationHandler(autoMgr.HandleManageAutomation)
	if err := autoMgr.Start(ctx); err != nil {
		return nil, nil, nil, fmt.Errorf("automation start: %w", err)
	}

	srv, err := server.New(server.Deps{
		Listen:       auth.listenCfg,
		Loop:         loopMgr,
		Store:        st,
		Vault:        vaultMgr,
		Projects:     st,
		Settings:     cfgMgr,
		Engine:       engClient,
		MCPProbe:     mcpReg,
		MCPCatalog:   mcpReg,
		MCPConfigDir: agentDataDir,
		Skills:       skillCatalog,
		UI:           ui.Handler(),
		DataDir:      opts.dataDir,
		HomeDir:      realHome,
		Version:      version,
		Logger:       logger,
	}, server.WithAutomations(autoMgr))
	if err != nil {
		shutCtx, cancel := context.WithTimeout(context.Background(), shutdownGraceTimeout)
		defer cancel()
		_ = autoMgr.Shutdown(shutCtx)
		return nil, nil, nil, fmt.Errorf("http server: %w", err)
	}
	loopMgr.SetMCPServersHandler(srv.HandleManageMCPServersTool)
	return srv, loopMgr, autoMgr, nil
}

func resolveRuntimeAuth(opts serveFlags, bootstrap config.BootstrapConfig, settings config.Settings) (runtimeAuth, error) {
	if opts.handshakeStdin {
		mode := server.ListenUnixSocket
		addr := opts.socket
		if addr == "" {
			mode = server.ListenLoopbackTCP
			addr = opts.listen
		}
		return runtimeAuth{
			listenCfg: server.ListenConfig{
				Mode:      mode,
				Address:   addr,
				AuthToken: bootstrap.AgentToken,
			},
			engineURL:    bootstrap.EngineURL,
			engineAPIKey: bootstrap.EngineAPIKey,
		}, nil
	}

	token, err := resolveStandaloneToken(opts.dataDir, opts.authTokenFile)
	if err != nil {
		return runtimeAuth{}, err
	}
	engURL := opts.engineURL
	if engURL == "" {
		engURL = settings.Locked.EngineURL
	}
	if _, err := config.ValidateLoopbackURL(engURL); err != nil {
		return runtimeAuth{}, err
	}

	mode := server.ListenLoopbackTCP
	addr := opts.listen
	if opts.socket != "" {
		mode = server.ListenUnixSocket
		addr = opts.socket
	}
	return runtimeAuth{
		listenCfg: server.ListenConfig{
			Mode:      mode,
			Address:   addr,
			AuthToken: token,
		},
		engineURL:    engURL,
		engineAPIKey: os.Getenv("QWG_API_KEY"),
	}, nil
}

func resolveStandaloneToken(dataDir, tokenFile string) (string, error) {
	if tokenFile != "" {
		//nolint:gosec // G304: explicit user CLI --auth-token-file path.
		raw, err := os.ReadFile(tokenFile)
		if err != nil {
			return "", fmt.Errorf("read --auth-token-file: %w", err)
		}
		tok := strings.TrimSpace(string(raw))
		if tok == "" {
			return "", errors.New("--auth-token-file is empty")
		}
		return tok, nil
	}
	if envTok := strings.TrimSpace(os.Getenv("QWG_AGENT_TOKEN")); envTok != "" {
		return envTok, nil
	}

	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate standalone token: %w", err)
	}
	tok := hex.EncodeToString(raw[:])
	tokenPath := filepath.Join(dataDir, "standalone.token")
	if err := os.WriteFile(tokenPath, []byte(tok+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("write standalone.token: %w", err)
	}
	if err := os.Chmod(tokenPath, 0o600); err != nil {
		return "", fmt.Errorf("chmod standalone.token: %w", err)
	}
	return tok, nil
}

func readBootstrapWithTimeout(ctx context.Context, r io.Reader, timeout time.Duration) (config.BootstrapConfig, error) {
	type result struct {
		cfg config.BootstrapConfig
		err error
	}
	ch := make(chan result, 1)
	go func() {
		cfg, err := config.DecodeBootstrap(r)
		ch <- result{cfg: cfg, err: err}
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case res := <-ch:
		return res.cfg, res.err
	case <-timer.C:
		return config.BootstrapConfig{}, fmt.Errorf("timed out after %s waiting for stdin bootstrap", timeout)
	case <-ctx.Done():
		return config.BootstrapConfig{}, ctx.Err()
	}
}

func startWatchers(ctx context.Context, cancel context.CancelFunc, wg *sync.WaitGroup, opts serveFlags, stdin io.Reader, logger *slog.Logger) {
	var pipe io.Reader
	if opts.handshakeStdin {
		pipe = stdin
	}
	if pipe == nil && opts.parentPID <= 0 {
		return
	}
	wg.Go(func() {
		server.WatchParent(ctx, opts.parentPID, pipe, func() {
			logger.Info("parent exit detected; shutting down")
			cancel()
		})
	})
}

func startPeriodicGC(ctx context.Context, wg *sync.WaitGroup, dataDir string, cfgMgr *config.Manager, st *store.Store, logger *slog.Logger) {
	wg.Go(func() {
		ticker := time.NewTicker(gcInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if _, err := st.SweepUnreferencedBlobs(ctx, time.Now().UTC().Add(-blobGCGrace)); err != nil {
					logger.Warn("periodic blob GC failed", "err", err)
				}
				sweepExpiredScratchDirs(ctx, dataDir, cfgMgr.Get().Ergonomic.ScratchTTLDays, st, logger)
			}
		}
	})
}

func sweepExpiredScratchDirs(ctx context.Context, dataDir string, ttlDays int, st *store.Store, logger *slog.Logger) {
	if ttlDays <= 0 {
		ttlDays = config.DefaultScratchTTLDays
	}
	cutoff := time.Now().UTC().Add(-time.Duration(ttlDays) * 24 * time.Hour)
	scratchRoot := filepath.Join(dataDir, "scratch")
	if entries, err := os.ReadDir(scratchRoot); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() || entry.Name() == "projects" || !shouldSweepScratchEntry(ctx, entry, cutoff, st) {
				continue
			}
			target := filepath.Join(scratchRoot, entry.Name())
			if err := os.RemoveAll(target); err != nil {
				logger.Warn("scratch TTL cleanup failed", "path", target, "err", err)
			}
		}
	}
	sweepExpiredProjectScratchDirs(ctx, dataDir, cutoff, st, logger)
	sweepExpiredManagedWorkspaceDirs(ctx, dataDir, cutoff, st, logger)
}

func sweepExpiredProjectScratchDirs(ctx context.Context, dataDir string, cutoff time.Time, st *store.Store, logger *slog.Logger) {
	projRoot := filepath.Join(dataDir, "scratch", "projects")
	entries, err := os.ReadDir(projRoot)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() || !shouldSweepProjectEntry(ctx, entry, cutoff, st) {
			continue
		}
		target := filepath.Join(projRoot, entry.Name())
		if err := os.RemoveAll(target); err != nil {
			logger.Warn("project scratch TTL cleanup failed", "path", target, "err", err)
		}
	}
}

func sweepExpiredManagedWorkspaceDirs(ctx context.Context, dataDir string, cutoff time.Time, st *store.Store, logger *slog.Logger) {
	wsRoot := filepath.Join(dataDir, "workspaces")
	entries, err := os.ReadDir(wsRoot)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() || !shouldSweepManagedWorkspaceEntry(ctx, entry, cutoff, st) {
			continue
		}
		target := filepath.Join(wsRoot, entry.Name())
		if err := os.RemoveAll(target); err != nil {
			logger.Warn("managed workspace TTL cleanup failed", "path", target, "err", err)
		}
	}
}

func shouldSweepManagedWorkspaceEntry(ctx context.Context, entry os.DirEntry, cutoff time.Time, st *store.Store) bool {
	if st != nil {
		sweep, decided := checkManagedWorkspaceStore(ctx, entry.Name(), cutoff, st)
		if decided {
			return sweep
		}
	}
	info, err := entry.Info()
	if err != nil {
		return false
	}
	return info.ModTime().Before(cutoff)
}

func checkManagedWorkspaceStore(ctx context.Context, id string, cutoff time.Time, st *store.Store) (sweep, decided bool) {
	sess, err := st.GetSession(ctx, id)
	if err == nil {
		if sess.Status == store.SessionRunning || sess.Status == store.SessionAwaitingApproval {
			return false, true
		}
		return sess.UpdatedAt.Before(cutoff), true
	}
	if !errors.Is(err, store.ErrNotFound) {
		return false, true
	}

	proj, err := st.GetProject(ctx, id)
	if err == nil {
		if proj.WorkspacePath != "" {
			if active, aErr := st.HasActiveAutomationsForWorkspace(ctx, proj.WorkspacePath); aErr == nil && active {
				return false, true
			}
		}
		return proj.UpdatedAt.Before(cutoff), true
	}
	if !errors.Is(err, store.ErrNotFound) {
		return false, true
	}
	return false, false
}

func shouldSweepProjectEntry(ctx context.Context, entry os.DirEntry, cutoff time.Time, st *store.Store) bool {
	if st != nil {
		proj, err := st.GetProject(ctx, entry.Name())
		if err == nil {
			return proj.UpdatedAt.Before(cutoff)
		}
		if !errors.Is(err, store.ErrNotFound) {
			return false
		}
	}
	info, err := entry.Info()
	if err != nil {
		return false
	}
	return info.ModTime().Before(cutoff)
}

func shouldSweepScratchEntry(ctx context.Context, entry os.DirEntry, cutoff time.Time, st *store.Store) bool {
	if st != nil {
		if reuse, rErr := st.IsAutomationReuseSession(ctx, entry.Name()); rErr == nil && reuse {
			return false
		}
		sess, err := st.GetSession(ctx, entry.Name())
		if err == nil {
			if sess.Status == store.SessionRunning || sess.Status == store.SessionAwaitingApproval {
				return false
			}
			return sess.UpdatedAt.Before(cutoff)
		}
		if !errors.Is(err, store.ErrNotFound) {
			return false
		}
	}
	info, err := entry.Info()
	if err != nil {
		return false
	}
	return info.ModTime().Before(cutoff)
}

func ensureMinNofileLimit(minCur uint64, logger *slog.Logger) int {
	var rlim syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rlim); err != nil {
		logger.Warn("getrlimit RLIMIT_NOFILE failed", "err", err)
		return clampUint64ToInt(minCur)
	}
	if rlim.Cur < minCur {
		target := minCur
		if rlim.Max > 0 && target > rlim.Max {
			target = rlim.Max
		}
		updated := rlim
		updated.Cur = target
		if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &updated); err != nil {
			logger.Warn("setrlimit RLIMIT_NOFILE raise failed", "cur", rlim.Cur, "target", target, "err", err)
			return clampUint64ToInt(rlim.Cur)
		}
		return clampUint64ToInt(target)
	}
	return clampUint64ToInt(rlim.Cur)
}

func clampUint64ToInt(v uint64) int {
	if v > math.MaxInt {
		return math.MaxInt
	}
	return int(v)
}

func logBootRecovery(logger *slog.Logger, report store.RecoveryReport) {
	if report.ResetSessions == 0 && report.CancelledToolRuns == 0 && report.ExpiredApprovals == 0 &&
		report.ExpiredQuestions == 0 && report.CancelledAutomationRuns == 0 && report.FailedAutomationSteps == 0 {
		return
	}
	logger.Info("boot crash recovery complete",
		"sessions_reset", report.ResetSessions,
		"tool_runs_cancelled", report.CancelledToolRuns,
		"approvals_expired", report.ExpiredApprovals,
		"questions_expired", report.ExpiredQuestions,
		"automation_runs_cancelled", report.CancelledAutomationRuns,
		"automation_steps_failed", report.FailedAutomationSteps)
}

func resolveAgentDataDir(dataDir string) string {
	clean := filepath.Clean(dataDir)
	if filepath.Base(clean) == "agent" {
		return filepath.Dir(clean)
	}
	return clean
}

func parseLogLevel(raw string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func listenModeLabel(mode server.ListenMode) string {
	if mode == server.ListenUnixSocket {
		return "uds"
	}
	return "tcp"
}
