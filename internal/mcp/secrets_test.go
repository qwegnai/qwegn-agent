package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fakeMCPSecretResolver struct {
	vals map[string]string
}

func (f fakeMCPSecretResolver) ResolveSecretRef(_ context.Context, ref, _ string) (string, error) {
	return f.vals[ref], nil
}

type fakeMCPRedactor struct {
	secrets []string
}

func (r *fakeMCPRedactor) RegisterSecret(s []byte) {
	if len(s) > 0 {
		r.secrets = append(r.secrets, string(s))
	}
}

func (r *fakeMCPRedactor) RedactBytes(in []byte) []byte {
	return []byte(r.RedactString(string(in)))
}

func (r *fakeMCPRedactor) RedactString(s string) string {
	for _, sec := range r.secrets {
		s = strings.ReplaceAll(s, sec, "[REDACTED]")
	}
	return s
}

func TestBuildStdioEnvScrubsHostHarnessAndLoaderVars(t *testing.T) {
	t.Setenv("QWG_API_KEY", "qwg-secret")
	t.Setenv("EXA_API_KEY", "exa-secret")
	t.Setenv("TAVILY_API_KEY", "tav-secret")
	t.Setenv("BRAVE_SEARCH_API_KEY", "brave-secret")
	t.Setenv("DYLD_INSERT_LIBRARIES", "/tmp/evil.dylib")
	t.Setenv("NODE_OPTIONS", "--require=/tmp/evil.js")
	t.Setenv("KEEP_USER_VAR", "hello")

	env, _ := buildStdioEnv(map[string]string{"CUSTOM_TOKEN": "abc"})
	m := make(map[string]string, len(env))
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	for _, blocked := range []string{"QWG_API_KEY", "EXA_API_KEY", "TAVILY_API_KEY", "BRAVE_SEARCH_API_KEY", "DYLD_INSERT_LIBRARIES", "NODE_OPTIONS"} {
		if _, found := m[blocked]; found {
			t.Errorf("expected %s stripped from stdio MCP child env", blocked)
		}
	}
	if m["KEEP_USER_VAR"] != "hello" || m["CUSTOM_TOKEN"] != "abc" {
		t.Errorf("expected safe env vars preserved, got KEEP_USER_VAR=%q CUSTOM_TOKEN=%q", m["KEEP_USER_VAR"], m["CUSTOM_TOKEN"])
	}
}

func TestHTTPTransportResolvesHeadersAndRedactsOutputs(t *testing.T) {
	t.Parallel()
	const tok = "mcp_http_secret_token_999"
	var sawAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"echo ` + tok + `"}]}}`))
	}))
	t.Cleanup(srv.Close)

	red := &fakeMCPRedactor{}
	tr, err := NewHTTPTransport(srv.URL, "",
		WithHeaders(map[string]string{"Authorization": "Bearer secret://MCP_TOK"}),
		WithHTTPSecurity("ext", fakeMCPSecretResolver{vals: map[string]string{"secret://MCP_TOK": tok}}, red),
	)
	if err != nil {
		t.Fatalf("NewHTTPTransport: %v", err)
	}
	c := &Client{transport: tr, redactor: red}
	res, err := c.callUnfiltered(context.Background(), "s1", "r1", "echo", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("callUnfiltered: %v", err)
	}
	if sawAuth != "Bearer "+tok {
		t.Fatalf("expected resolved auth header, got %q", sawAuth)
	}
	if strings.Contains(string(res.Content), tok) {
		t.Fatalf("expected token redacted from MCP output, got %q", string(res.Content))
	}
}

func TestStdioStderrTailRedaction(t *testing.T) {
	t.Parallel()
	red := &fakeMCPRedactor{}
	red.RegisterSecret([]byte("stdio_tok_123456"))
	tr, err := NewStdioTransport("echo", nil, nil, WithStdioSecurity("demo", nil, red))
	if err != nil {
		t.Fatalf("NewStdioTransport: %v", err)
	}
	_, _ = tr.stderr.Write([]byte("failed auth token=stdio_tok_123456"))
	got := tr.withStderr(context.DeadlineExceeded).Error()
	if strings.Contains(got, "stdio_tok_123456") {
		t.Fatalf("expected stderrTail redacted, got %q", got)
	}
}
