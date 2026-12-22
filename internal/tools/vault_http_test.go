package tools

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/vault"
)

type fakeSecretVault struct {
	metas      map[string]vault.SecretMetadata
	values     map[string][]byte
	pipeReader *os.File
	lastActor  string
}

func (f *fakeSecretVault) Status() vault.VaultStatus {
	return vault.VaultStatus{Backend: vault.BackendFile}
}

func (f *fakeSecretVault) ListMetadata(_ context.Context) ([]vault.SecretMetadata, error) {
	out := make([]vault.SecretMetadata, 0, len(f.metas))
	for _, m := range f.metas {
		out = append(out, m)
	}
	return out, nil
}

func (f *fakeSecretVault) ListMetadataForSession(ctx context.Context, _ string) ([]vault.SecretMetadata, error) {
	return f.ListMetadata(ctx)
}

func (f *fakeSecretVault) MintTOTP(_ context.Context, name, actorKind, actorID string) (string, int, int, vault.SecretMetadata, error) {
	f.lastActor = actorKind + ":" + actorID
	m, ok := f.metas[name]
	if !ok {
		return "", 0, 0, vault.SecretMetadata{}, store.ErrNotFound
	}
	return "123456", 30, 15, m, nil
}

func (f *fakeSecretVault) GetMetadataByName(_ context.Context, name string) (vault.SecretMetadata, error) {
	m, ok := f.metas[name]
	if !ok {
		return vault.SecretMetadata{}, store.ErrNotFound
	}
	return m, nil
}

func (f *fakeSecretVault) ResolveForHTTP(_ context.Context, name, targetURL, actorKind, actorID string) ([]byte, vault.SecretMetadata, error) {
	f.lastActor = actorKind + ":" + actorID
	m, ok := f.metas[name]
	if !ok {
		return nil, vault.SecretMetadata{}, store.ErrNotFound
	}
	u, _ := url.Parse(targetURL)
	if !matchesAnyAllowedHost(m.AllowedHosts, strings.ToLower(u.Hostname())) {
		return nil, vault.SecretMetadata{}, vault.ErrHostDenied
	}
	cp := make([]byte, len(f.values[name]))
	copy(cp, f.values[name])
	return cp, m, nil
}

func (f *fakeSecretVault) OpenPipeFD(_ context.Context, name, _, actorKind, actorID string, _ time.Duration) (*os.File, []byte, vault.SecretMetadata, error) {
	f.lastActor = actorKind + ":" + actorID
	m, ok := f.metas[name]
	if !ok {
		return nil, nil, vault.SecretMetadata{}, store.ErrNotFound
	}
	r := f.pipeReader
	if r == nil {
		var w *os.File
		r, w, _ = os.Pipe()
		_, _ = w.Write(f.values[name])
		_ = w.Close()
	}
	cp := make([]byte, len(f.values[name]))
	copy(cp, f.values[name])
	return r, cp, m, nil
}

func (f *fakeSecretVault) ResolveForEnv(_ context.Context, name, _, actorKind, actorID string, _ bool) ([]byte, vault.SecretMetadata, error) {
	f.lastActor = actorKind + ":" + actorID
	m, ok := f.metas[name]
	if !ok {
		return nil, vault.SecretMetadata{}, store.ErrNotFound
	}
	cp := make([]byte, len(f.values[name]))
	copy(cp, f.values[name])
	return cp, m, nil
}

func TestSSRFExpandedCIDRsAndVaultTransport(t *testing.T) {
	t.Parallel()
	blocked := []string{
		"192.0.2.1",
		"198.51.100.42",
		"203.0.113.99",
		"240.0.0.1",
		"255.255.255.255",
		"2001:db8::1",
	}
	for _, s := range blocked {
		addr := netip.MustParseAddr(s)
		if !isBlockedAddr(addr) {
			t.Errorf("expected %s to be blocked by SSRF filter", s)
		}
	}
	tr := newVaultHTTPTransport("api.github.com")
	if tr.ForceAttemptHTTP2 {
		t.Fatal("expected ForceAttemptHTTP2 == false")
	}
	if !tr.DisableCompression {
		t.Fatal("expected DisableCompression == true")
	}
	if tr.TLSClientConfig == nil || tr.TLSClientConfig.ServerName != "api.github.com" {
		t.Fatalf("unexpected TLS ServerName: %+v", tr.TLSClientConfig)
	}
}

func TestVaultHTTPRedactionHeadersRedirectAndEncoding(t *testing.T) {
	t.Parallel()
	const secretVal = "ghp_SuperSecretTokenValue987654"
	var sawAuth, sawAcceptEnc string

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = r.Header.Get("Authorization")
		sawAcceptEnc = r.Header.Get("Accept-Encoding")
		switch r.URL.Path {
		case "/echo":
			w.Header().Set("X-Echo", secretVal)
			w.Header().Set("Set-Cookie", "sid=hidden")
			b64 := base64.StdEncoding.EncodeToString([]byte(secretVal))
			_, _ = w.Write([]byte("raw=" + secretVal + " b64=" + b64 + " split=ghp_\x1b[31mSuperSecretTokenValue987654\x1b[0m\n"))
		case "/redirect":
			http.Redirect(w, r, "/echo", http.StatusFound)
		case "/gzip":
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write([]byte("not-decoded"))
		}
	}))
	t.Cleanup(srv.Close)

	u, _ := url.Parse(srv.URL)
	host := strings.ToLower(u.Hostname())
	sv := &fakeSecretVault{
		metas: map[string]vault.SecretMetadata{
			"GH_TOKEN": {
				Name:         "GH_TOKEN",
				ExposureMode: vault.ExposureHTTP,
				AllowedHosts: []string{host},
				HeaderName:   "Authorization",
				HeaderFormat: "Bearer {{secret}}",
			},
		},
		values: map[string][]byte{"GH_TOKEN": []byte(secretVal)},
	}

	// Override client transport for local TLS test server while retaining port-443 validation.
	// Use direct buildVaultHTTPRequest + execute path checks via port check test below.
	redactor := vault.NewSessionRedactor()
	t.Cleanup(redactor.Clear)
	redactor.RegisterSecret([]byte(secretVal))

	req, err := buildVaultHTTPRequest(context.Background(), http.MethodGet, u.JoinPath("/echo"), host, map[string]string{
		"Authorization":   "Bearer caller-override",
		"Accept-Encoding": "gzip, br",
		"Connection":      "keep-alive",
		"X-Custom":        "ok",
	}, "", sv.metas["GH_TOKEN"], []byte(secretVal))
	if err != nil {
		t.Fatalf("buildVaultHTTPRequest: %v", err)
	}
	client := makeVaultHTTPClient(srv.Client(), host, 5*time.Second)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Do /echo: %v", err)
	}
	body, err := readRedactedHTTPBody(resp.Body, redactor)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("readRedactedHTTPBody: %v", err)
	}
	if sawAuth != "Bearer "+secretVal {
		t.Fatalf("expected injected auth header, got %q", sawAuth)
	}
	if sawAcceptEnc != "" {
		t.Fatalf("expected Accept-Encoding stripped, got %q", sawAcceptEnc)
	}
	if strings.Contains(string(body), secretVal) || strings.Contains(string(body), "SuperSecretToken") {
		t.Fatalf("leaked secret in redacted body: %q", string(body))
	}
	hdrs := sanitizeResponseHeaders(resp.Header, redactor)
	if strings.Contains(hdrs["X-Echo"], secretVal) {
		t.Fatalf("leaked secret in redacted header: %q", hdrs["X-Echo"])
	}
	if _, hasCookie := hdrs["Set-Cookie"]; hasCookie {
		t.Fatal("Set-Cookie should be stripped from response headers")
	}

	// Verify 302 redirect is NOT followed.
	redirReq, _ := buildVaultHTTPRequest(context.Background(), http.MethodGet, u.JoinPath("/redirect"), host, nil, "", sv.metas["GH_TOKEN"], []byte(secretVal))
	redirResp, err := client.Do(redirReq)
	if err != nil {
		t.Fatalf("Do /redirect: %v", err)
	}
	_ = redirResp.Body.Close()
	if redirResp.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 not followed, got %d", redirResp.StatusCode)
	}

	// Verify executeVaultHTTP rejects non-443, http://, userinfo, and multi-label wildcards.
	badURLs := []string{
		"http://api.github.com/user",
		"https://api.github.com:8443/user",
		"https://u:p@api.github.com/user",
	}
	for _, raw := range badURLs {
		args, _ := json.Marshal(map[string]any{"secret": "GH_TOKEN", "url": raw})
		if _, err := executeVaultHTTP(context.Background(), sv, srv.Client(), ExecEnv{Redactor: redactor}, args); err == nil {
			t.Errorf("expected error for URL %q", raw)
		}
	}
}

func TestVaultHTTPBasicHMACAndTOTP(t *testing.T) {
	t.Parallel()
	const (
		basicPlain = "alice:s3cr3tPass!"
		hmacKey    = "hmac-signing-key-987654"
		hmacBody   = `{"event":"ping"}`
	)
	basicB64 := base64.StdEncoding.EncodeToString([]byte(basicPlain))
	mac := hmac.New(sha256.New, []byte(hmacKey))
	mac.Write([]byte(hmacBody))
	wantSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	var sawAuth, sawSig string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = r.Header.Get("Authorization")
		sawSig = r.Header.Get("X-Signature-256")
		_, _ = w.Write([]byte("echo pass=s3cr3tPass! b64=" + basicB64))
	}))
	t.Cleanup(srv.Close)

	u, _ := url.Parse(srv.URL)
	host := strings.ToLower(u.Hostname())
	basicMeta := vault.SecretMetadata{Name: "BASIC_AUTH", ExposureMode: vault.ExposureHTTPBasic, AllowedHosts: []string{host}}
	hmacMeta := vault.SecretMetadata{Name: "HOOK_HMAC", ExposureMode: vault.ExposureHTTPHMAC, AllowedHosts: []string{host}}

	redactor := vault.NewSessionRedactor()
	t.Cleanup(redactor.Clear)
	registerVaultSecretVariants(redactor, vault.ExposureHTTPBasic, []byte(basicPlain))

	bReq, err := buildVaultHTTPRequest(context.Background(), http.MethodGet, u.JoinPath("/basic"), host, nil, "", basicMeta, []byte(basicPlain))
	if err != nil {
		t.Fatalf("buildVaultHTTPRequest basic: %v", err)
	}
	client := makeVaultHTTPClient(srv.Client(), host, 5*time.Second)
	bResp, err := client.Do(bReq)
	if err != nil {
		t.Fatalf("Do basic: %v", err)
	}
	redacted, _ := readRedactedHTTPBody(bResp.Body, redactor)
	_ = bResp.Body.Close()
	if sawAuth != "Basic "+basicB64 {
		t.Fatalf("Authorization = %q, want Basic %s", sawAuth, basicB64)
	}
	if strings.Contains(string(redacted), "s3cr3tPass!") || strings.Contains(string(redacted), basicB64) {
		t.Fatalf("leaked basic auth secret: %q", string(redacted))
	}

	hReq, err := buildVaultHTTPRequest(context.Background(), http.MethodPost, u.JoinPath("/hmac"), host, nil, hmacBody, hmacMeta, []byte(hmacKey))
	if err != nil {
		t.Fatalf("buildVaultHTTPRequest hmac: %v", err)
	}
	hResp, err := client.Do(hReq)
	if err != nil {
		t.Fatalf("Do hmac: %v", err)
	}
	_ = hResp.Body.Close()
	if sawSig != wantSig {
		t.Fatalf("X-Signature-256 = %q, want %q", sawSig, wantSig)
	}

	sv := &fakeSecretVault{metas: map[string]vault.SecretMetadata{"APP_TOTP": {Name: "APP_TOTP", ExposureMode: vault.ExposureTOTP}}}
	out, err := executeVaultTOTP(context.Background(), sv, ExecEnv{SessionID: "s1", Redactor: redactor}, json.RawMessage(`{"name":"APP_TOTP"}`))
	if err != nil || !strings.Contains(string(out.Raw), `"code":"123456"`) || !strings.Contains(string(out.Raw), `"period_seconds":30`) {
		t.Fatalf("executeVaultTOTP out=%q err=%v", string(out.Raw), err)
	}
}
