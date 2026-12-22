package vault

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/qwegnai/qwegn-agent/internal/store"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

func TestCryptoSealOpenAndTamper(t *testing.T) {
	t.Parallel()
	kek := make([]byte, 32)
	_, _ = rand.Read(kek)
	secret := []byte("ghp_super_secret_token_12345")

	ct, nonce, err := SealSecret(kek, secret, "id-1", "GITHUB_TOKEN", 1, ExposureHTTP)
	if err != nil {
		t.Fatalf("SealSecret: %v", err)
	}
	// Bucket padded (64B plaintext + 16B GCM tag = 80B).
	if len(ct) != 64+16 {
		t.Fatalf("ciphertext len = %d, want 80", len(ct))
	}
	plain, err := OpenSecret(kek, ct, nonce, "id-1", "GITHUB_TOKEN", 1, ExposureHTTP)
	if err != nil {
		t.Fatalf("OpenSecret: %v", err)
	}
	if !bytes.Equal(plain, secret) {
		t.Fatalf("plain = %q, want %q", plain, secret)
	}
	clear(plain)

	// Row swap / AAD tamper must fail.
	if _, err := OpenSecret(kek, ct, nonce, "id-2", "GITHUB_TOKEN", 1, ExposureHTTP); !errors.Is(err, ErrDecryptFailed) {
		t.Fatalf("wrong id err = %v, want ErrDecryptFailed", err)
	}
	if _, err := OpenSecret(kek, ct, nonce, "id-1", "GITHUB_TOKEN", 1, ExposureEnv); !errors.Is(err, ErrDecryptFailed) {
		t.Fatalf("wrong mode err = %v, want ErrDecryptFailed", err)
	}
	ct[0] ^= 0xff
	if _, err := OpenSecret(kek, ct, nonce, "id-1", "GITHUB_TOKEN", 1, ExposureHTTP); !errors.Is(err, ErrDecryptFailed) {
		t.Fatalf("bitflip err = %v, want ErrDecryptFailed", err)
	}
}

func TestValidatorsAndHostMatching(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{"lower", "QWG_API_KEY", "qwg_foo", "DYLD_X", "BAD@NAME", "A:B", "1ABC"} {
		if err := ValidateSecretName(bad); err == nil {
			t.Errorf("ValidateSecretName(%q) = nil, want error", bad)
		}
	}
	if err := ValidateSecretName("GITHUB_TOKEN_WORK"); err != nil {
		t.Fatalf("ValidateSecretName(GITHUB_TOKEN_WORK): %v", err)
	}

	if !MatchAllowedHost("*.example.com", "api.example.com") {
		t.Fatal("expected single-label subdomain match")
	}
	if MatchAllowedHost("*.example.com", "example.com") {
		t.Fatal("apex must not match *.example.com")
	}
	if MatchAllowedHost("*.example.com", "a.b.example.com") {
		t.Fatal("multi-level subdomain must not match *.example.com")
	}
	if _, err := ValidateAllowedHost("*.github.io"); err == nil {
		t.Fatal("expected public suffix wildcard rejection")
	}
	if _, err := ValidateAllowedHost("127.0.0.1"); err == nil {
		t.Fatal("expected IP rejection")
	}
	if _, err := ValidateAllowedBin("python3"); err == nil {
		t.Fatal("expected interpreter rejection")
	}
	if _, err := ValidateAllowedBin("gh"); err != nil {
		t.Fatalf("expected gh allowed: %v", err)
	}
}

type fakeKeychain struct {
	items       map[string]string
	locked      bool
	failDelete  bool
	readBackBad bool
}

func (f *fakeKeychain) runner(_ context.Context, line string) (string, string, error) {
	if f.locked {
		return "", "security: User interaction is not allowed. (-25308)", errors.New("exit 36")
	}
	parts := strings.Fields(line)
	if len(parts) < 5 {
		return "", "bad cmd", errors.New("bad")
	}
	key := parts[2] + ":" + parts[4]
	switch parts[0] {
	case "add-generic-password":
		f.items[key] = parts[6]
		return "", "", nil
	case "find-generic-password":
		v, ok := f.items[key]
		if !ok {
			return "", "security: The specified item could not be found in the keychain. (-25300)", errors.New("exit 44")
		}
		if f.readBackBad {
			return strings.Repeat("0", 64), "", nil
		}
		return v + "\n", "", nil
	case "delete-generic-password":
		if f.failDelete {
			return "", "", nil // simulate exit-0 lie
		}
		delete(f.items, key)
		return "", "", nil
	default:
		return "", "unknown", errors.New("unknown")
	}
}

func TestKeychainClientAndProvider(t *testing.T) {
	t.Parallel()
	fk := &fakeKeychain{items: make(map[string]string)}
	kc := &KeychainClient{run: fk.runner}
	kek := make([]byte, 32)
	_, _ = rand.Read(kek)

	if err := kc.WriteKEK(t.Context(), "ai.qwegn.agent.vault", "vault-test1", kek); err != nil {
		t.Fatalf("WriteKEK: %v", err)
	}
	if len(fk.items["ai.qwegn.agent.vault:vault-test1"]) != 64 {
		t.Fatal("expected 64-char ASCII hex stored in Keychain")
	}
	got, err := kc.ReadKEK(t.Context(), "ai.qwegn.agent.vault", "vault-test1")
	if err != nil || hex.EncodeToString(got) != hex.EncodeToString(kek) {
		t.Fatalf("ReadKEK mismatch: err=%v", err)
	}

	// Simulate exit-0 lie on delete -> must fail verification.
	fk.failDelete = true
	if err := kc.DeleteKEK(t.Context(), "ai.qwegn.agent.vault", "vault-test1"); err == nil {
		t.Fatal("expected DeleteKEK verification failure when item still present")
	}

	// Locked keychain maps to ErrVaultLocked.
	fk.locked = true
	if _, err := kc.ReadKEK(t.Context(), "ai.qwegn.agent.vault", "vault-test1"); !errors.Is(err, ErrVaultLocked) {
		t.Fatalf("locked err = %v, want ErrVaultLocked", err)
	}

	// KeyProvider copy-mismatch check.
	dirA := t.TempDir()
	dirB := t.TempDir()
	fk2 := &fakeKeychain{items: make(map[string]string)}
	kpA := NewKeyProvider(dirA, WithKeyStore(&KeychainClient{run: fk2.runner}))
	_, stA, err := kpA.LoadOrInit(t.Context(), 0)
	if err != nil || stA.Backend != BackendKeychain || stA.Locked {
		t.Fatalf("kpA LoadOrInit: %+v err=%v", stA, err)
	}
	rawRef, err := os.ReadFile(filepath.Join(dirA, keyrefFileName))
	if err != nil {
		t.Fatalf("read keyref: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dirB, keyrefFileName), rawRef, 0o600); err != nil {
		t.Fatalf("copy keyref: %v", err)
	}
	kpB := NewKeyProvider(dirB, WithKeyStore(&KeychainClient{run: fk2.runner}))
	if _, stB, err := kpB.LoadOrInit(t.Context(), 0); !errors.Is(err, ErrKeyrefMismatch) || !stB.Locked {
		t.Fatalf("expected ErrKeyrefMismatch on copied dataDir, got %+v err=%v", stB, err)
	}

	// Refuse silent keychain -> file downgrade when encrypted rows exist.
	dirC := t.TempDir()
	fkLocked := &fakeKeychain{items: make(map[string]string), locked: true}
	kpC := NewKeyProvider(dirC, WithKeyStore(&KeychainClient{run: fkLocked.runner}))
	if _, _, err := kpC.LoadOrInit(t.Context(), 2); !errors.Is(err, ErrKeyDowngradeBlocked) {
		t.Fatalf("expected ErrKeyDowngradeBlocked, got %v", err)
	}
}

func TestSessionRedactorAndSanitizer(t *testing.T) {
	t.Parallel()
	secret := []byte("sk-live-ABCDEFGH1234567890")
	r := NewSessionRedactor()
	r.RegisterSecret(secret)

	// Short secrets (<6B) ignored to avoid output corruption.
	r.RegisterSecret([]byte("test"))
	if got := r.RedactString("unit test passed"); got != "unit test passed" {
		t.Fatalf("short secret corrupted output: %q", got)
	}

	// Raw + base64(s+"\n") + hex + url + ANSI split + Unicode Tag split.
	b64NL := base64.StdEncoding.EncodeToString(append(append([]byte(nil), secret...), '\n'))
	hx := strings.ToUpper(hex.EncodeToString(secret))
	ansiSplit := "sk-live-\x1b[32mABCDEFGH\x1b[0m1234567890\n"
	tagSplit := "sk-live-\U000E0001ABCDEFGH\u200b1234567890\n"

	sample := "raw=" + string(secret) + "\nb64=" + b64NL + "\nhex=" + hx + "\n" + ansiSplit + tagSplit
	sw := r.NewStreamWriter()
	var out bytes.Buffer
	// Feed tiny 5-byte chunks to stress streaming overlap.
	for i := 0; i < len(sample); i += 5 {
		end := min(i+5, len(sample))
		out.Write(sw.Write([]byte(sample[i:end])))
	}
	out.Write(sw.Flush())
	got := out.String()
	for _, needle := range []string{string(secret), b64NL, hx, "ABCDEFGH"} {
		if strings.Contains(got, needle) {
			t.Errorf("redacted output leaked %q:\n%s", needle, got)
		}
	}

	// Unterminated OSC must terminate quickly without panic/hang.
	osc := "\x1b]" + strings.Repeat("A", 10000)
	_ = r.RedactString(osc)

	// Anti-oracle isolation: fresh redactor must NOT scrub session A's secret.
	r2 := NewSessionRedactor()
	if got2 := r2.RedactString("val=" + string(secret)); !strings.Contains(got2, string(secret)) {
		t.Fatalf("isolated redactor leaked cross-session scrub: %q", got2)
	}

	// Approval display sanitizer.
	evil := "ls\n\n\n\nfake" + strings.Repeat(" ", 25) + "--rm\u202e\U000E0001\t\t\t"
	san := SanitizeApprovalDisplay(evil)
	for _, want := range []string{"⟨+4 newlines⟩", "⟨+25 spaces⟩", "⟨U+202E⟩", "⟨U+E0001⟩", "⟨+24 spaces⟩"} {
		if !strings.Contains(san, want) {
			t.Errorf("SanitizeApprovalDisplay missing %q in %q", want, san)
		}
	}
}

func TestManagerEndToEndAndPipeFD(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st, err := store.Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	mgr, err := NewManager(t.Context(), st, NewKeyProvider(dir, WithFileKeyOnly(true)))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	if st := mgr.Status(); st.Locked || st.Backend != BackendFile {
		t.Fatalf("unexpected status: %+v", st)
	}

	meta, err := mgr.Create(t.Context(), CreateInput{
		Name:         "GH_PIPE_TOKEN",
		Value:        "ghp_secret_pipe_value_9999",
		ExposureMode: ExposurePipeFD,
		AllowedBins:  []string{"gh"},
	}, "user", "u1")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	// Resolve pipe_fd and verify read + zero goroutine leak.
	r, plain, _, err := mgr.OpenPipeFD(t.Context(), "GH_PIPE_TOKEN", "gh", "session", "s1", 2*time.Second)
	if err != nil {
		t.Fatalf("OpenPipeFD: %v", err)
	}
	clear(plain)
	got, _ := io.ReadAll(r)
	_ = r.Close()
	if string(got) != "ghp_secret_pipe_value_9999" {
		t.Fatalf("pipe content = %q", string(got))
	}

	// Rotate bumps key_version.
	rot, err := mgr.Rotate(t.Context(), meta.ID, "ghp_rotated_value_8888", "user", "u1")
	if err != nil || rot.KeyVersion != 2 {
		t.Fatalf("Rotate: %+v err=%v", rot, err)
	}

	// Audit log query.
	audit, err := mgr.ListAudit(t.Context(), meta.ID, 10)
	if err != nil || len(audit) < 3 {
		t.Fatalf("ListAudit: %+v err=%v", audit, err)
	}
}
