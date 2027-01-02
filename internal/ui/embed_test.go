package ui_test

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"go.uber.org/goleak"

	"github.com/qwegnai/qwegn-agent/internal/ui"
)

type uiManifest struct {
	Version int      `json:"version"`
	Entry   string   `json:"entry"`
	Styles  []string `json:"styles"`
}

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

func TestAssetsManifestAndOfflineInvariants(t *testing.T) {
	t.Parallel()

	fsys := ui.Assets()
	rawManifest, err := fs.ReadFile(fsys, "manifest.json")
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}

	var manifest uiManifest
	if err := json.Unmarshal(rawManifest, &manifest); err != nil {
		t.Fatalf("unmarshal manifest.json: %v", err)
	}
	if manifest.Version != 1 {
		t.Fatalf("manifest.version = %d, want 1", manifest.Version)
	}
	if !strings.HasPrefix(manifest.Entry, "/ui/agent/") || !strings.HasSuffix(manifest.Entry, ".js") {
		t.Fatalf("invalid manifest.entry: %q", manifest.Entry)
	}
	if len(manifest.Styles) == 0 {
		t.Fatal("manifest.styles must be non-empty")
	}

	expectedAssets := []string{
		"manifest.json",
		"agent.js",
		"agent.css",
		"css/agent-cards.css",
		"js/dom.js",
		"js/platform.js",
		"js/store.js",
		"js/api.js",
		"js/components/status-bar.js",
		"js/components/sidebar.js",
		"js/components/workspace-bar.js",
		"js/components/tool-card.js",
		"js/components/approval-card.js",
		"js/components/context-meter.js",
		"js/components/settings-drawer.js",
		"js/components/composer-drafts.js",
		"js/components/subagent-card.js",
		"js/components/subagent-dag.js",
		"js/components/transcript.js",
		"css/agent-artifacts.css",
		"js/api-artifacts.js",
		"js/store-artifacts.js",
		"js/components/artifacts/artifact-links.js",
		"js/components/artifacts/artifact-panel.js",
		"js/components/artifacts/artifact-promote-dialog.js",
		"js/components/artifacts/diff-view.js",
		"js/components/artifacts/viewer-code.js",
		"js/components/artifacts/viewer-media.js",
		"js/components/artifacts/viewer-json.js",
		"js/components/artifacts/viewer-xml.js",
		"js/components/artifacts/viewer-table.js",
	}
	for _, rel := range expectedAssets {
		if _, statErr := fs.Stat(fsys, rel); statErr != nil {
			t.Errorf("expected embedded asset %q missing: %v", rel, statErr)
		}
	}

	for _, styleURL := range manifest.Styles {
		if !strings.HasPrefix(styleURL, "/ui/agent/") || !strings.HasSuffix(styleURL, ".css") {
			t.Fatalf("invalid manifest style path: %q", styleURL)
		}
		rel := strings.TrimPrefix(styleURL, "/ui/agent/")
		if _, statErr := fs.Stat(fsys, rel); statErr != nil {
			t.Errorf("manifest style %q missing from embed.FS: %v", styleURL, statErr)
		}
	}

	urlRe := regexp.MustCompile(`(?i)https?://[^\s'"<>)]+`)
	inlineHandlerRe := regexp.MustCompile(`(?i)<[a-z][^>]*\bon[a-z]+\s*=`)
	cardPanelContainerRe := regexp.MustCompile(`(?s)\.card-panel\s*\{[^}]*container-type\s*:`)
	allowedNS := map[string]bool{
		"http://www.w3.org/2000/svg":   true,
		"http://www.w3.org/1999/xhtml": true,
	}

	err = fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		data, readErr := fs.ReadFile(fsys, p)
		if readErr != nil {
			return readErr
		}
		text := string(data)
		lines := strings.Count(text, "\n") + 1
		if lines > 500 {
			t.Errorf("asset %s has %d lines, exceeds 500-line target cap", p, lines)
		}
		for _, match := range urlRe.FindAllString(text, -1) {
			trimmed := strings.TrimRight(match, ".,;:")
			if !allowedNS[trimmed] {
				t.Errorf("asset %s contains forbidden external URL %q", p, trimmed)
			}
		}
		if inlineHandlerRe.MatchString(text) {
			t.Errorf("asset %s contains forbidden inline event handler attribute", p)
		}
		if strings.Contains(text, "innerHTML") || strings.Contains(text, "outerHTML") {
			t.Errorf("asset %s contains forbidden innerHTML/outerHTML reference", p)
		}
		if path.Ext(p) == ".css" && cardPanelContainerRe.MatchString(text) {
			t.Errorf("asset %s must not set container-type on .card-panel", p)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk embedded assets: %v", err)
	}
}

func TestHandlerServesHardenedAssets(t *testing.T) {
	t.Parallel()

	handler := ui.Handler()
	cases := []struct {
		name     string
		method   string
		path     string
		wantCode int
		wantType string
	}{
		{
			name:     "manifest GET",
			method:   http.MethodGet,
			path:     "/ui/agent/manifest.json",
			wantCode: http.StatusOK,
			wantType: "application/json; charset=utf-8",
		},
		{
			name:     "entry JS GET",
			method:   http.MethodGet,
			path:     "/ui/agent/agent.js",
			wantCode: http.StatusOK,
			wantType: "application/javascript; charset=utf-8",
		},
		{
			name:     "nested component JS GET",
			method:   http.MethodGet,
			path:     "/ui/agent/js/components/tool-card.js",
			wantCode: http.StatusOK,
			wantType: "application/javascript; charset=utf-8",
		},
		{
			name:     "composer drafts JS GET",
			method:   http.MethodGet,
			path:     "/ui/agent/js/components/composer-drafts.js",
			wantCode: http.StatusOK,
			wantType: "application/javascript; charset=utf-8",
		},
		{
			name:     "stylesheet CSS GET",
			method:   http.MethodGet,
			path:     "/ui/agent/css/agent-cards.css",
			wantCode: http.StatusOK,
			wantType: "text/css; charset=utf-8",
		},
		{
			name:     "HEAD returns empty body with Content-Length",
			method:   http.MethodHead,
			path:     "/ui/agent/agent.css",
			wantCode: http.StatusOK,
			wantType: "text/css; charset=utf-8",
		},
		{
			name:     "POST rejected 405",
			method:   http.MethodPost,
			path:     "/ui/agent/manifest.json",
			wantCode: http.StatusMethodNotAllowed,
		},
		{
			name:     "DELETE rejected 405",
			method:   http.MethodDelete,
			path:     "/ui/agent/agent.js",
			wantCode: http.StatusMethodNotAllowed,
		},
		{
			name:     "root directory rejected 404",
			method:   http.MethodGet,
			path:     "/ui/agent/",
			wantCode: http.StatusNotFound,
		},
		{
			name:     "subdirectory listing rejected 404",
			method:   http.MethodGet,
			path:     "/ui/agent/js",
			wantCode: http.StatusNotFound,
		},
		{
			name:     "subdirectory trailing slash rejected 404",
			method:   http.MethodGet,
			path:     "/ui/agent/js/",
			wantCode: http.StatusNotFound,
		},
		{
			name:     "dotdot traversal rejected 404",
			method:   http.MethodGet,
			path:     "/ui/agent/../embed.go",
			wantCode: http.StatusNotFound,
		},
		{
			name:     "backslash traversal rejected 404",
			method:   http.MethodGet,
			path:     `/ui/agent/js\api.js`,
			wantCode: http.StatusNotFound,
		},
		{
			name:     "missing asset rejected 404",
			method:   http.MethodGet,
			path:     "/ui/agent/does-not-exist.js",
			wantCode: http.StatusNotFound,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			req := httptest.NewRequestWithContext(context.Background(), tc.method, tc.path, http.NoBody)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			res := rec.Result()
			defer res.Body.Close()

			if res.StatusCode != tc.wantCode {
				t.Fatalf("status = %d, want %d", res.StatusCode, tc.wantCode)
			}

			// Hardened security headers required on every response.
			if got := res.Header.Get("Cache-Control"); got != "no-cache" {
				t.Errorf("Cache-Control = %q, want no-cache", got)
			}
			if got := res.Header.Get("X-Content-Type-Options"); got != "nosniff" {
				t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
			}
			if got := res.Header.Get("Cross-Origin-Resource-Policy"); got != "same-origin" {
				t.Errorf("Cross-Origin-Resource-Policy = %q, want same-origin", got)
			}
			if got := res.Header.Get("Referrer-Policy"); got != "no-referrer" {
				t.Errorf("Referrer-Policy = %q, want no-referrer", got)
			}
			if got := res.Header.Get("Vary"); got != "Origin, Sec-Fetch-Site" {
				t.Errorf("Vary = %q, want Origin, Sec-Fetch-Site", got)
			}
			for key := range res.Header {
				if strings.HasPrefix(strings.ToLower(key), "access-control-allow-") {
					t.Errorf("forbidden CORS header leaked: %s", key)
				}
			}

			// Explicit Content-Length required on every response.
			clHeader := res.Header.Get("Content-Length")
			clVal, err := strconv.Atoi(clHeader)
			if err != nil || clVal <= 0 {
				t.Fatalf("invalid explicit Content-Length %q", clHeader)
			}

			if tc.method == http.MethodHead {
				if rec.Body.Len() != 0 {
					t.Errorf("HEAD response body len = %d, want 0", rec.Body.Len())
				}
			} else if rec.Body.Len() != clVal {
				t.Errorf("body len = %d, Content-Length = %d", rec.Body.Len(), clVal)
			}

			if tc.wantType != "" {
				if got := res.Header.Get("Content-Type"); got != tc.wantType {
					t.Errorf("Content-Type = %q, want %q", got, tc.wantType)
				}
			}
			if tc.wantCode == http.StatusMethodNotAllowed {
				if got := res.Header.Get("Allow"); got != "GET, HEAD" {
					t.Errorf("Allow = %q, want GET, HEAD", got)
				}
			}
		})
	}
}

func TestInlineWarningsSupportClickDismiss(t *testing.T) {
	t.Parallel()

	fsys := ui.Assets()
	storeBytes, err := fs.ReadFile(fsys, "js/store.js")
	if err != nil {
		t.Fatalf("read js/store.js: %v", err)
	}
	storeText := string(storeBytes)
	if !strings.Contains(storeText, "dismissWarning(warning)") || !strings.Contains(storeText, `emit("warning")`) {
		t.Errorf("js/store.js must export dismissWarning(warning) and emit \"warning\"")
	}

	transcriptBytes, err := fs.ReadFile(fsys, "js/components/transcript.js")
	if err != nil {
		t.Fatalf("read js/components/transcript.js: %v", err)
	}
	if !strings.Contains(string(transcriptBytes), "store.dismissWarning(w)") {
		t.Errorf("js/components/transcript.js must pass store.dismissWarning(w) to renderInlineWarning")
	}

	warnBytes, err := fs.ReadFile(fsys, "js/components/warning-review.js")
	if err != nil {
		t.Fatalf("read js/components/warning-review.js: %v", err)
	}
	warnText := string(warnBytes)
	for _, want := range []string{"is-dismissible", "onDismiss?.(w)", "agent-warning-dismiss-btn"} {
		if !strings.Contains(warnText, want) {
			t.Errorf("js/components/warning-review.js missing %q", want)
		}
	}
}

func TestAssistantActionsGatedAndAligned(t *testing.T) {
	t.Parallel()

	fsys := ui.Assets()
	cssBytes, err := fs.ReadFile(fsys, "css/agent-compact.css")
	if err != nil {
		t.Fatalf("read css/agent-compact.css: %v", err)
	}
	if !strings.Contains(string(cssBytes), "&.is-assistant-actions { align-self: flex-start;") {
		t.Errorf("css/agent-compact.css must set align-self: flex-start on &.is-assistant-actions")
	}

	storeLiveBytes, err := fs.ReadFile(fsys, "js/store-live.js")
	if err != nil {
		t.Fatalf("read js/store-live.js: %v", err)
	}
	if !strings.Contains(string(storeLiveBytes), "export function findFinalAssistantMsgIds(") {
		t.Errorf("js/store-live.js must export findFinalAssistantMsgIds(")
	}

	transcriptBytes, err := fs.ReadFile(fsys, "js/components/transcript.js")
	if err != nil {
		t.Fatalf("read js/components/transcript.js: %v", err)
	}
	transcriptText := string(transcriptBytes)
	for _, want := range []string{"findFinalAssistantMsgIds(", "canCopy: isUser || isFinalAssistant"} {
		if !strings.Contains(transcriptText, want) {
			t.Errorf("js/components/transcript.js missing %q", want)
		}
	}

	renderBytes, err := fs.ReadFile(fsys, "js/components/transcript-render.js")
	if err != nil {
		t.Fatalf("read js/components/transcript-render.js: %v", err)
	}
	renderText := string(renderBytes)
	for _, want := range []string{"export { computeTurnDurationsByMsgId, findFinalAssistantMsgIds };", "canCopy = true", "const showCopy = Boolean(canCopy && msgText);"} {
		if !strings.Contains(renderText, want) {
			t.Errorf("js/components/transcript-render.js missing %q", want)
		}
	}
}

func TestArtifactsApiUsesVersionedPrefixAndMethodFirstRequestJson(t *testing.T) {
	t.Parallel()

	raw, err := fs.ReadFile(ui.Assets(), "js/api-artifacts.js")
	if err != nil {
		t.Fatalf("read js/api-artifacts.js: %v", err)
	}
	text := string(raw)

	for _, forbidden := range []string{"`/sessions/", "requestJson(`"} {
		if strings.Contains(text, forbidden) {
			t.Errorf("js/api-artifacts.js must not contain %q", forbidden)
		}
	}
	for _, want := range []string{
		`requestJson("GET", ` + "`/v1/agent/sessions/",
		`requestJson("DELETE", ` + "`/v1/agent/sessions/",
		`urlFor(` + "`/v1/agent/sessions/",
		`"POST",` + "\n      `/v1/agent/sessions/",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("js/api-artifacts.js missing %q", want)
		}
	}
}

func TestArtifactLinksPreprocessorAndRewriterContracts(t *testing.T) {
	t.Parallel()

	raw, err := fs.ReadFile(ui.Assets(), "js/components/artifacts/artifact-links.js")
	if err != nil {
		t.Fatalf("read artifact-links.js: %v", err)
	}
	text := string(raw)
	for _, want := range []string{
		"export function preprocessArtifactMarkdownLinks(",
		"export function buildKnownArtifactRefMap(",
		"export function rewriteArtifactLinksInDom(",
		"#qwg-artifact=",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("artifact-links.js missing %q", want)
		}
	}
}
