package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/qwegnai/qwegn-agent/internal/store"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

func TestRunServe_FlagValidation(t *testing.T) {
	var out, errBuf bytes.Buffer

	// Mutually exclusive --socket and --listen must fail with exitUsage (2).
	if code := run(t.Context(), []string{"serve", "--socket", "/tmp/a.sock", "--listen", "127.0.0.1:8081"}, strings.NewReader(""), &out, &errBuf); code != exitUsage {
		t.Errorf("both socket+listen code = %d, want %d", code, exitUsage)
	}

	// Non-loopback --listen must fail with exitUsage (2).
	errBuf.Reset()
	if code := run(t.Context(), []string{"serve", "--listen", "0.0.0.0:8081"}, strings.NewReader(""), &out, &errBuf); code != exitUsage {
		t.Errorf("non-loopback listen code = %d, want %d", code, exitUsage)
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestRunServe_SupervisedUDSHandshakeHealthAndEOFShutdown(t *testing.T) {
	// Keep test hermetic: avoid spawning /usr/bin/security -i against the host Login Keychain.
	t.Setenv("QWG_AGENT_VAULT_FILE_ONLY", "1")

	tmpDir := t.TempDir()
	dataDir := filepath.Join(tmpDir, "agent")
	// Keep UDS path well under macOS sockaddr_un.sun_path 104-byte limit.
	//nolint:usetesting // t.TempDir() exceeds macOS 104-byte Unix socket sun_path limit.
	sockDir, err := os.MkdirTemp("/tmp", "qwg-uds-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "agent.sock")
	token := strings.Repeat("a1", 32)

	pipeR, pipeW, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer func() { _ = pipeR.Close() }()

	handshake := fmt.Sprintf(`{"protocol_version":1,"agent_token":%q,"engine_url":"http://127.0.0.1:8080","engine_port":8080,"engine_api_key":""}`+"\n", token)
	if _, err := pipeW.WriteString(handshake); err != nil {
		t.Fatalf("write handshake: %v", err)
	}

	var outBuf, errBuf syncBuffer
	exitCh := make(chan int, 1)
	go func() {
		exitCh <- run(t.Context(), []string{
			"serve",
			"--socket", sockPath,
			"--handshake-stdin",
			"--data-dir", dataDir,
		}, pipeR, &outBuf, &errBuf)
	}()

	// Wait until UDS socket accepts connections.
	client := &http.Client{
		Timeout: 2 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
			},
		},
	}
	defer client.CloseIdleConnections()

	var healthResp *http.Response
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case code := <-exitCh:
			t.Fatalf("daemon exited early with code %d (stderr=%s)", code, errBuf.String())
		default:
		}
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://unix/v1/agent/health", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, dialErr := client.Do(req)
		if dialErr == nil {
			healthResp = resp
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if healthResp == nil {
		_ = pipeW.Close()
		select {
		case <-exitCh:
		case <-time.After(5 * time.Second):
		}
		t.Fatalf("UDS server did not become ready (stderr=%s)", errBuf.String())
	}
	defer func() { _ = healthResp.Body.Close() }()
	if healthResp.StatusCode != http.StatusOK {
		t.Fatalf("health status = %d, want 200", healthResp.StatusCode)
	}
	var health map[string]any
	if err := json.NewDecoder(healthResp.Body).Decode(&health); err != nil {
		t.Fatalf("decode health JSON: %v", err)
	}
	if health["status"] != "ok" || health["transport"] != "uds" {
		t.Errorf("unexpected health payload: %+v", health)
	}

	// Verify /ui/agent/manifest.json serves embedded UI over UDS with bearer token.
	uiReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://unix/ui/agent/manifest.json", nil)
	uiReq.Header.Set("Authorization", "Bearer "+token)
	uiResp, err := client.Do(uiReq)
	if err != nil {
		t.Fatalf("GET /ui/agent/manifest.json: %v", err)
	}
	_ = uiResp.Body.Close()
	if uiResp.StatusCode != http.StatusOK {
		t.Errorf("manifest status = %d, want 200", uiResp.StatusCode)
	}

	// Verify missing token fails with 401.
	noAuthReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://unix/v1/agent/health", nil)
	noAuthResp, err := client.Do(noAuthReq)
	if err != nil {
		t.Fatalf("unauth GET: %v", err)
	}
	_ = noAuthResp.Body.Close()
	if noAuthResp.StatusCode != http.StatusUnauthorized {
		t.Errorf("unauth status = %d, want 401", noAuthResp.StatusCode)
	}

	// Verify single-instance flock exits with code 3 while first daemon runs.
	var dupOut, dupErr bytes.Buffer
	dupCode := run(t.Context(), []string{"serve", "--listen", "127.0.0.1:0", "--data-dir", dataDir}, strings.NewReader(""), &dupOut, &dupErr)
	if dupCode != exitLockBusy {
		t.Errorf("duplicate instance code = %d, want %d (stderr=%s)", dupCode, exitLockBusy, dupErr.String())
	}

	// Close parent pipe write-end -> WatchParent must trigger graceful shutdown and unlink socket.
	_ = pipeW.Close()
	select {
	case code := <-exitCh:
		if code != exitOK {
			t.Fatalf("daemon exit code = %d, want 0 (stderr=%s)", code, errBuf.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("daemon did not exit on parent stdin pipe EOF")
	}

	if _, err := os.Stat(sockPath); !os.IsNotExist(err) {
		t.Errorf("expected agent.sock removed on clean shutdown, stat err = %v", err)
	}
}

func TestSweepExpiredScratchDirs(t *testing.T) {
	dataDir := t.TempDir()
	st, err := store.Open(t.Context(), dataDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Active running session must never be swept even with an old directory mtime.
	activeSess, err := st.CreateSession(t.Context(), store.Session{Title: "active"})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := st.UpdateSessionStatus(t.Context(), activeSess.ID, store.SessionRunning, store.PauseReasonNone, nil); err != nil {
		t.Fatalf("UpdateSessionStatus: %v", err)
	}

	orphanOld := filepath.Join(dataDir, "scratch", store.NewID())
	orphanFresh := filepath.Join(dataDir, "scratch", store.NewID())
	activeDir := filepath.Join(dataDir, "scratch", activeSess.ID)
	proj, err := st.CreateProject(t.Context(), store.Project{Name: "active-proj"})
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	activeProjScratch := filepath.Join(dataDir, "scratch", "projects", proj.ID)
	orphanProjScratch := filepath.Join(dataDir, "scratch", "projects", store.NewID())
	for _, d := range []string{orphanOld, orphanFresh, activeDir, activeProjScratch, orphanProjScratch} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("MkdirAll %s: %v", d, err)
		}
	}

	oldTime := time.Now().Add(-10 * 24 * time.Hour)
	for _, d := range []string{orphanOld, activeDir, orphanProjScratch} {
		if err := os.Chtimes(d, oldTime, oldTime); err != nil {
			t.Fatalf("Chtimes %s: %v", d, err)
		}
	}

	sweepExpiredScratchDirs(t.Context(), dataDir, 7, st, slog.New(slog.DiscardHandler))

	if _, err := os.Stat(orphanOld); !os.IsNotExist(err) {
		t.Errorf("expected old orphan scratch dir swept, stat err = %v", err)
	}
	if _, err := os.Stat(orphanFresh); err != nil {
		t.Errorf("expected fresh orphan scratch dir kept, stat err = %v", err)
	}
	if _, err := os.Stat(activeDir); err != nil {
		t.Errorf("expected active session scratch dir kept, stat err = %v", err)
	}
	if _, err := os.Stat(orphanProjScratch); !os.IsNotExist(err) {
		t.Errorf("expected old orphan project scratch dir swept, stat err = %v", err)
	}
	if _, err := os.Stat(activeProjScratch); err != nil {
		t.Errorf("expected active project scratch dir kept, stat err = %v", err)
	}
}

func TestResolveStandaloneToken_Creates0600File(t *testing.T) {
	t.Setenv("QWG_AGENT_TOKEN", "")
	dataDir := t.TempDir()
	tok, err := resolveStandaloneToken(dataDir, "")
	if err != nil {
		t.Fatalf("resolveStandaloneToken: %v", err)
	}
	if len(tok) != 64 {
		t.Fatalf("token length = %d, want 64", len(tok))
	}
	info, err := os.Stat(filepath.Join(dataDir, "standalone.token"))
	if err != nil {
		t.Fatalf("stat standalone.token: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("standalone.token perms = %o, want 600", info.Mode().Perm())
	}
}
