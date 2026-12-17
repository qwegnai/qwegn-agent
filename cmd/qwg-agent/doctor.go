package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/mcp"
	"github.com/qwegnai/qwegn-agent/internal/sandbox"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

type doctorCheck struct {
	ID      string `json:"id"`
	Status  string `json:"status"` // "pass", "warn", "fail", "info"
	Summary string `json:"summary"`
}

type doctorReport struct {
	OK     bool          `json:"ok"`
	Checks []doctorCheck `json:"checks"`
}

func runDoctor(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	jsonOut := fs.Bool("json", false, "output JSON report")
	dataDir := fs.String("data-dir", defaultDataDir(), "agent data directory")
	engineURL := fs.String("engine-url", "", "Qwegn engine loopback URL override")
	apiKeyEnv := fs.String("engine-api-key-env", "QWG_API_KEY", "env var holding optional Qwegn engine API key")

	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintln(stderr, "doctor: unexpected positional arguments")
		return exitUsage
	}

	var checks []doctorCheck
	checks = append(checks, checkRuntime())
	checks = append(checks, checkSeatbelt(ctx))
	storageCheck, resolvedEngineURL := checkStorage(ctx, *dataDir)
	checks = append(checks, storageCheck)

	targetEngineURL := *engineURL
	if targetEngineURL == "" {
		targetEngineURL = resolvedEngineURL
	}
	if targetEngineURL == "" {
		targetEngineURL = config.DefaultEngineURL
	}
	apiKey := ""
	if *apiKeyEnv != "" {
		apiKey = os.Getenv(*apiKeyEnv)
	}

	engCheck, engineOnline := checkEngine(ctx, targetEngineURL, apiKey)
	checks = append(checks, engCheck)
	checks = append(checks, checkMCP(ctx, targetEngineURL, apiKey, engineOnline))
	checks = append(checks, checkLockState(*dataDir))

	ok := true
	for _, c := range checks {
		if c.Status == "fail" {
			ok = false
			break
		}
	}

	report := doctorReport{OK: ok, Checks: checks}
	if *jsonOut {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(report)
	} else {
		for _, c := range checks {
			_, _ = fmt.Fprintf(stdout, "[%-4s] %-10s %s\n", strings.ToUpper(c.Status), c.ID, c.Summary)
		}
	}
	if !ok {
		return exitError
	}
	return exitOK
}

func checkRuntime() doctorCheck {
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		return doctorCheck{ID: "runtime", Status: "fail", Summary: fmt.Sprintf("unsupported platform %s/%s (darwin/arm64 required)", runtime.GOOS, runtime.GOARCH)}
	}
	macOSVer, err := unix.Sysctl("kern.osproductversion")
	if err != nil {
		return doctorCheck{ID: "runtime", Status: "fail", Summary: fmt.Sprintf("failed to read macOS version: %v", err)}
	}
	majorStr, _, _ := strings.Cut(strings.TrimSpace(macOSVer), ".")
	major, parseErr := strconv.Atoi(majorStr)
	if parseErr != nil || major < 26 {
		return doctorCheck{ID: "runtime", Status: "fail", Summary: fmt.Sprintf("macOS %s unsupported (macOS 26+ required)", macOSVer)}
	}
	info, err := os.Stat("/usr/bin/sandbox-exec")
	if err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
		return doctorCheck{ID: "runtime", Status: "fail", Summary: "/usr/bin/sandbox-exec missing or not executable"}
	}
	return doctorCheck{ID: "runtime", Status: "pass", Summary: fmt.Sprintf("%s %s/%s (macOS %s), /usr/bin/sandbox-exec ready", runtime.Version(), runtime.GOOS, runtime.GOARCH, macOSVer)}
}

func checkSeatbelt(ctx context.Context) doctorCheck {
	runner, err := sandbox.NewSeatbeltRunner()
	if err != nil {
		return doctorCheck{ID: "seatbelt", Status: "fail", Summary: err.Error()}
	}
	probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := runner.SmokeTest(probeCtx, ""); err != nil {
		return doctorCheck{ID: "seatbelt", Status: "fail", Summary: err.Error()}
	}
	return doctorCheck{ID: "seatbelt", Status: "pass", Summary: "inline -p Seatbelt allow/deny probes passed"}
}

func checkStorage(ctx context.Context, dataDir string) (doctorCheck, string) {
	// Inspect existing permissions BEFORE config.NewManager / store.Open tighten them to 0o700/0o600.
	warn := inspectStoragePerms(dataDir, filepath.Join(dataDir, "settings.json"))

	mgr, err := config.NewManager(dataDir)
	if err != nil {
		return doctorCheck{ID: "storage", Status: "fail", Summary: fmt.Sprintf("settings.json invalid: %v", err)}, ""
	}
	settings := mgr.Get()

	st, err := store.Open(ctx, dataDir)
	if err != nil {
		if errors.Is(err, store.ErrSchemaNewerThanBinary) {
			return doctorCheck{ID: "storage", Status: "fail", Summary: err.Error()}, settings.Locked.EngineURL
		}
		return doctorCheck{ID: "storage", Status: "fail", Summary: fmt.Sprintf("state.db open failed: %v", err)}, settings.Locked.EngineURL
	}
	defer func() { _ = st.Close() }()

	schemaVer, err := st.QuickCheck(ctx)
	if err != nil {
		return doctorCheck{ID: "storage", Status: "fail", Summary: fmt.Sprintf("state.db quick_check failed: %v", err)}, settings.Locked.EngineURL
	}

	if warn == "" {
		warn = inspectStoragePerms(dataDir, mgr.Path())
	}
	if warn != "" {
		return doctorCheck{ID: "storage", Status: "warn", Summary: warn}, settings.Locked.EngineURL
	}
	return doctorCheck{ID: "storage", Status: "pass", Summary: fmt.Sprintf("dataDir=%s (0700), settings.json (0600), state.db schema v%d OK", dataDir, schemaVer)}, settings.Locked.EngineURL
}

func inspectStoragePerms(dataDir, settingsPath string) string {
	if info, statErr := os.Stat(dataDir); statErr == nil && info.Mode().Perm()&0o077 != 0 {
		return fmt.Sprintf("loose dir perms %o (expected 0700)", info.Mode().Perm())
	}
	if info, statErr := os.Stat(settingsPath); statErr == nil && info.Mode().Perm()&0o077 != 0 {
		return fmt.Sprintf("loose settings.json perms %o (expected 0600)", info.Mode().Perm())
	}
	return ""
}

func checkEngine(ctx context.Context, engineURL, apiKey string) (doctorCheck, bool) {
	client, err := engine.NewClient(engineURL, apiKey)
	if err != nil {
		return doctorCheck{ID: "engine", Status: "fail", Summary: fmt.Sprintf("invalid engine URL: %v", err)}, false
	}
	defer func() { _ = client.Close() }()

	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	info, err := client.Info(probeCtx)
	if err != nil {
		return doctorCheck{ID: "engine", Status: "warn", Summary: fmt.Sprintf("engine offline at %s (%v)", engineURL, err)}, false
	}

	sidecarSummary := "sidecar unavailable"
	sidecarLoaded := false
	if ds, dsErr := client.DecisionStatus(probeCtx); dsErr == nil {
		sidecarLoaded = ds.Loaded
		if ds.Loaded {
			model := "loaded"
			if ds.ModelName != nil && *ds.ModelName != "" {
				model = *ds.ModelName
			}
			sidecarSummary = fmt.Sprintf("sidecar ready (%s)", model)
		} else {
			sidecarSummary = "sidecar unloaded (sandbox-auto will fall back to ask)"
		}
	}

	status := "pass"
	if !sidecarLoaded {
		status = "warn"
	}
	return doctorCheck{
		ID:      "engine",
		Status:  status,
		Summary: fmt.Sprintf("engine v%s reachable (model=%q, contextBudget=%d, %s)", info.Version, info.ModelName, info.ContextBudget, sidecarSummary),
	}, true
}

func checkMCP(ctx context.Context, engineURL, apiKey string, engineOnline bool) doctorCheck {
	if !engineOnline {
		return doctorCheck{ID: "mcp", Status: "warn", Summary: "skipped because Qwegn engine is offline"}
	}
	tr, err := mcp.NewHTTPTransport(strings.TrimRight(engineURL, "/")+"/mcp", apiKey)
	if err != nil {
		return doctorCheck{ID: "mcp", Status: "fail", Summary: fmt.Sprintf("mcp transport error: %v", err)}
	}
	client, err := mcp.NewClient(tr, mcp.CuratedQwegnTools())
	if err != nil {
		return doctorCheck{ID: "mcp", Status: "fail", Summary: fmt.Sprintf("mcp client error: %v", err)}
	}
	defer func() { _ = client.Close() }()

	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	ready, tools := client.Health(probeCtx)
	if !ready {
		return doctorCheck{ID: "mcp", Status: "fail", Summary: fmt.Sprintf("missing curated Qwegn MCP tools (found %v, want %v)", tools, mcp.CuratedQwegnTools())}
	}
	return doctorCheck{ID: "mcp", Status: "pass", Summary: fmt.Sprintf("4/4 curated Qwegn MCP tools ready (%s)", strings.Join(tools, ", "))}
}

func checkLockState(dataDir string) doctorCheck {
	lockPath := filepath.Join(dataDir, "agent.lock")
	sockPath := filepath.Join(dataDir, "agent.sock")

	//nolint:gosec // G304: lockPath is fixed filepath.Join(dataDir, "agent.lock").
	f, err := os.OpenFile(lockPath, os.O_RDONLY, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return doctorCheck{ID: "lock", Status: "pass", Summary: "no active daemon lock"}
		}
		return doctorCheck{ID: "lock", Status: "warn", Summary: fmt.Sprintf("cannot inspect %s: %v", lockPath, err)}
	}
	defer func() { _ = f.Close() }()

	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return doctorCheck{ID: "lock", Status: "pass", Summary: fmt.Sprintf("live daemon holds %s (socket %s)", lockPath, sockPath)}
	}
	_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
	return doctorCheck{ID: "lock", Status: "pass", Summary: "agent.lock unlocked (no running daemon)"}
}
