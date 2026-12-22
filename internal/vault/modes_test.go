package vault

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/store"
)

func TestMintTOTPCodeRFC6238Vector(t *testing.T) {
	t.Parallel()
	// RFC 6238 Appendix B test seed for SHA-1: "12345678901234567890"
	const rfcURI = "otpauth://totp/Qwegn:alice?secret=GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ&algorithm=SHA1&digits=8&period=30"
	code, period, rem, err := MintTOTPCode([]byte(rfcURI), time.Unix(59, 0).UTC())
	if err != nil {
		t.Fatalf("MintTOTPCode: %v", err)
	}
	if code != "94287082" || period != 30 || rem != 1 {
		t.Fatalf("got code=%q period=%d rem=%d, want 94287082 / 30 / 1", code, period, rem)
	}
	if err := ValidateTOTPSeed("INVALID!@#"); !errors.Is(err, ErrInvalidSecret) {
		t.Fatalf("invalid seed err=%v, want ErrInvalidSecret", err)
	}
}

func TestVaultNewModesAndSessionIsolation(t *testing.T) {
	t.Parallel()
	dataDir := filepath.Join(t.TempDir(), "agent")
	st, err := store.Open(t.Context(), dataDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	s1, err := st.CreateSession(t.Context(), store.Session{Title: "A"})
	if err != nil {
		t.Fatalf("CreateSession s1: %v", err)
	}
	s2, err := st.CreateSession(t.Context(), store.Session{Title: "B"})
	if err != nil {
		t.Fatalf("CreateSession s2: %v", err)
	}

	kp := NewKeyProvider(dataDir, WithFileKeyOnly(true))
	mgr, err := NewManager(t.Context(), st, kp)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// http_basic requires user:pass.
	if _, err := mgr.Create(t.Context(), CreateInput{
		Name: "JIRA_BASIC", Value: "no-colon", ExposureMode: ExposureHTTPBasic,
		Scope: "global", AllowedHosts: []string{"api.example.com"},
	}, "user", "webui"); !errors.Is(err, ErrInvalidSecret) {
		t.Fatalf("http_basic missing colon err=%v", err)
	}
	if _, err := mgr.Create(t.Context(), CreateInput{
		Name: "JIRA_BASIC", Value: "alice:s3cr3t", ExposureMode: ExposureHTTPBasic,
		Scope: "global", AllowedHosts: []string{"api.example.com"},
	}, "user", "webui"); err != nil {
		t.Fatalf("create http_basic: %v", err)
	}
	plainBasic, metaBasic, err := mgr.ResolveForHTTP(t.Context(), "JIRA_BASIC", "https://api.example.com/rest", "session", s1.ID)
	if err != nil || string(plainBasic) != "alice:s3cr3t" || metaBasic.HeaderFormat != "Basic {{basic}}" {
		t.Fatalf("resolve http_basic: plain=%q meta=%+v err=%v", string(plainBasic), metaBasic, err)
	}
	clear(plainBasic)

	// http_hmac defaults to X-Signature-256 / sha256={{signature}}.
	if _, err := mgr.Create(t.Context(), CreateInput{
		Name: "HOOK_HMAC", Value: "signing-key-123456", ExposureMode: ExposureHTTPHMAC,
		Scope: "global", AllowedHosts: []string{"hooks.example.com"},
	}, "user", "webui"); err != nil {
		t.Fatalf("create http_hmac: %v", err)
	}
	plainHMAC, metaHMAC, err := mgr.ResolveForHTTP(t.Context(), "HOOK_HMAC", "https://hooks.example.com/in", "session", s1.ID)
	if err != nil || metaHMAC.HeaderName != "X-Signature-256" || metaHMAC.HeaderFormat != "sha256={{signature}}" {
		t.Fatalf("resolve http_hmac: meta=%+v err=%v", metaHMAC, err)
	}
	clear(plainHMAC)

	// Session-only TOTP secret is strictly invisible outside s1.
	if _, err := mgr.Create(t.Context(), CreateInput{
		Name: "APP_TOTP", Value: "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ", ExposureMode: ExposureTOTP,
		Scope: "session", SessionID: s1.ID,
	}, "user", "webui"); err != nil {
		t.Fatalf("create session totp: %v", err)
	}
	code, _, _, _, err := mgr.MintTOTP(t.Context(), "APP_TOTP", "session", s1.ID)
	if err != nil || len(code) != 6 {
		t.Fatalf("s1 MintTOTP: code=%q err=%v", code, err)
	}
	if _, _, _, _, err := mgr.MintTOTP(t.Context(), "APP_TOTP", "session", s2.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("s2 MintTOTP err=%v, want ErrNotFound", err)
	}
	if _, _, _, _, err := mgr.MintTOTP(t.Context(), "APP_TOTP", "automation", "auto1"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("automation MintTOTP err=%v, want ErrNotFound", err)
	}
}
