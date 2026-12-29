package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/server"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

type stubArtifactServerLoop struct {
	fakeLoop
	listRes  loop.ArtifactListResult
	scFiles  []loop.ScratchFileDTO
	filePath string
	mime     string
	sha      string
	diffDTO  loop.ArtifactDiffDTO
	promote  func(dest string, overwrite bool) (loop.PromoteResult, error)
	deleted  bool
}

func (s *stubArtifactServerLoop) ListArtifacts(_ context.Context, _ string) (loop.ArtifactListResult, error) {
	return s.listRes, nil
}

func (s *stubArtifactServerLoop) ListScratchFiles(_ context.Context, _ string) ([]loop.ScratchFileDTO, bool, error) {
	return s.scFiles, false, nil
}

func (s *stubArtifactServerLoop) OpenArtifactContent(_ context.Context, _, _ string) (*loop.ArtifactContentHandle, error) {
	return s.openFile()
}

func (s *stubArtifactServerLoop) OpenScratchContent(_ context.Context, _, _ string) (*loop.ArtifactContentHandle, error) {
	return s.openFile()
}

func (s *stubArtifactServerLoop) openFile() (*loop.ArtifactContentHandle, error) {
	f, err := os.Open(s.filePath)
	if err != nil {
		return nil, err
	}
	info, _ := f.Stat()
	return &loop.ArtifactContentHandle{
		File:      f,
		Filename:  filepath.Base(s.filePath),
		MIME:      s.mime,
		Kind:      "markdown",
		SizeBytes: info.Size(),
		SHA256:    s.sha,
		ModTime:   info.ModTime().UTC(),
	}, nil
}

func (s *stubArtifactServerLoop) RedactArtifactText(_, text string) (string, bool) {
	if strings.Contains(text, "SECRET_VAL") {
		return strings.ReplaceAll(text, "SECRET_VAL", "[REDACTED]"), true
	}
	return text, false
}

func (s *stubArtifactServerLoop) DiffArtifact(_ context.Context, _, _, _ string) (loop.ArtifactDiffDTO, error) {
	return s.diffDTO, nil
}

func (s *stubArtifactServerLoop) PromoteArtifact(_ context.Context, _, _, dest string, overwrite bool) (loop.PromoteResult, error) {
	return s.promote(dest, overwrite)
}

func (s *stubArtifactServerLoop) DeleteArtifact(_ context.Context, _, _ string) error {
	s.deleted = true
	return nil
}

func (s *stubArtifactServerLoop) DeleteScratchFile(_ context.Context, _, _ string) error {
	s.deleted = true
	return nil
}

func TestArtifactHTTPRoutes(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	fp := filepath.Join(tmp, "plan.md")
	body := "# Hello\nSECRET_VAL\n0123456789\n"
	if err := os.WriteFile(fp, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(context.Background(), tmp)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfgMgr, err := config.NewManager(tmp)
	if err != nil {
		t.Fatal(err)
	}
	stub := &stubArtifactServerLoop{
		filePath: fp,
		mime:     "text/markdown; charset=utf-8",
		sha:      strings.Repeat("a", 64),
		listRes:  loop.ArtifactListResult{Artifacts: []loop.ArtifactDTO{{ID: "a1", RelPath: "plan.md", Title: "Hello"}}},
		scFiles:  []loop.ScratchFileDTO{{RelPath: "helper.py", Ref: "@scratch/helper.py", Title: "helper.py"}},
		diffDTO:  loop.ArtifactDiffDTO{BaseLabel: "v1", TargetLabel: "@artifacts/plan.md", UnifiedDiff: "+added", Added: 1},
		promote: func(dest string, overwrite bool) (loop.PromoteResult, error) {
			if dest == ".env" {
				return loop.PromoteResult{}, loop.ErrArtifactSensitive
			}
			if !overwrite {
				return loop.PromoteResult{}, loop.ErrArtifactConflict
			}
			return loop.PromoteResult{PromotedPath: dest, Bytes: int64(len(body))}, nil
		},
	}
	token := strings.Repeat("b", 64)
	srv, err := server.New(server.Deps{
		Listen:   server.ListenConfig{Mode: server.ListenLoopbackTCP, Address: "127.0.0.1:0", AuthToken: token},
		Settings: cfgMgr,
		Store:    st,
		Loop:     stub,
		Engine:   &fakeEngineHealth{},
		DataDir:  tmp,
		HomeDir:  filepath.Join(tmp, "home"),
	})
	if err != nil {
		t.Fatal(err)
	}
	doReq := func(method, target string, bodyBytes []byte, hdrs map[string]string) *httptest.ResponseRecorder {
		var r io.Reader
		if bodyBytes != nil {
			r = bytes.NewReader(bodyBytes)
		}
		req := httptest.NewRequestWithContext(t.Context(), method, target, r)
		req.RemoteAddr = "127.0.0.1:12345"
		req.Host = "127.0.0.1:12345"
		req.Header.Set("Authorization", "Bearer "+token)
		if bodyBytes != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range hdrs {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	// List artifacts and scratch.
	if rec := doReq("GET", "/v1/agent/sessions/s1/artifacts", nil, nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "plan.md") {
		t.Fatalf("GET /artifacts = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq("GET", "/v1/agent/sessions/s1/scratch", nil, nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "helper.py") {
		t.Fatalf("GET /scratch = %d %s", rec.Code, rec.Body.String())
	}

	// Text slice redaction + security headers.
	rec := doReq("GET", "/v1/agent/sessions/s1/artifacts/a1/content?offset=0&limit=100", nil, nil)
	if rec.Code != http.StatusOK || rec.Header().Get("X-Qwg-Redacted") != "1" || !strings.Contains(rec.Body.String(), "[REDACTED]") {
		t.Fatalf("text slice = %d headers=%v body=%q", rec.Code, rec.Header(), rec.Body.String())
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(rec.Header().Get("Content-Security-Policy"), "sandbox;") {
		t.Fatalf("missing security headers: %v", rec.Header())
	}

	// Raw ETag 304 and Range 206.
	if rec304 := doReq("GET", "/v1/agent/sessions/s1/artifacts/a1/content?raw=1", nil, map[string]string{"If-None-Match": `"` + stub.sha + `"`}); rec304.Code != http.StatusNotModified {
		t.Fatalf("expected 304, got %d", rec304.Code)
	}
	rec206 := doReq("GET", "/v1/agent/sessions/s1/artifacts/a1/content?raw=1", nil, map[string]string{"Range": "bytes=0-6"})
	if rec206.Code != http.StatusPartialContent || rec206.Body.String() != "# Hello" {
		t.Fatalf("expected 206 '# Hello', got %d %q", rec206.Code, rec206.Body.String())
	}
	recDL := doReq("GET", "/v1/agent/sessions/s1/artifacts/a1/content?download=1", nil, nil)
	if recDL.Code != http.StatusOK || !strings.Contains(recDL.Header().Get("Content-Disposition"), "attachment;") {
		t.Fatalf("expected attachment download, got %d %v", recDL.Code, recDL.Header())
	}

	// Diff & promote status matrix.
	if recDiff := doReq("GET", "/v1/agent/sessions/s1/artifacts/a1/diff", nil, nil); recDiff.Code != http.StatusOK || !strings.Contains(recDiff.Body.String(), "+added") {
		t.Fatalf("diff = %d %s", recDiff.Code, recDiff.Body.String())
	}
	pBad, _ := json.Marshal(map[string]any{"dest_path": ".env", "overwrite": true})
	if r := doReq("POST", "/v1/agent/sessions/s1/artifacts/a1/promote", pBad, nil); r.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for sensitive promote, got %d", r.Code)
	}
	pConflict, _ := json.Marshal(map[string]any{"dest_path": "docs/plan.md", "overwrite": false})
	if r := doReq("POST", "/v1/agent/sessions/s1/artifacts/a1/promote", pConflict, nil); r.Code != http.StatusConflict {
		t.Fatalf("expected 409 for promote conflict, got %d", r.Code)
	}
	pOK, _ := json.Marshal(map[string]any{"dest_path": "docs/plan.md", "overwrite": true})
	if r := doReq("POST", "/v1/agent/sessions/s1/artifacts/a1/promote", pOK, nil); r.Code != http.StatusOK {
		t.Fatalf("expected 200 for promote overwrite, got %d %s", r.Code, r.Body.String())
	}
	if r := doReq("DELETE", "/v1/agent/sessions/s1/artifacts/a1", nil, nil); r.Code != http.StatusOK || !stub.deleted {
		t.Fatalf("expected 200 delete, got %d", r.Code)
	}
}
