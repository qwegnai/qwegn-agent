package automation

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	webhookMasterKeyFile    = "webhook_master.key"
	webhookTimestampSkewSec = 300
	webhookReplayTTL        = 10 * time.Minute
	webhookReplayMaxEntries = 4096
	webhookRateLimitPerMin  = 10
)

type tokenBucket struct {
	tokens float64
	last   time.Time
}

// webhookAuth manages the daemon master key, derived per-automation secrets,
// constant-time HMAC verification, replay cache, and post-HMAC rate limiting.
type webhookAuth struct {
	masterKey []byte
	nowFn     func() time.Time

	mu      sync.Mutex
	replay  map[string]time.Time
	buckets map[string]*tokenBucket
}

func newWebhookAuth(dataDir string, nowFn func() time.Time) (*webhookAuth, error) {
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	key, err := loadOrCreateMasterKey(filepath.Join(dataDir, webhookMasterKeyFile))
	if err != nil {
		return nil, err
	}
	return &webhookAuth{
		masterKey: key,
		nowFn:     nowFn,
		replay:    make(map[string]time.Time),
		buckets:   make(map[string]*tokenBucket),
	}, nil
}

func loadOrCreateMasterKey(keyPath string) ([]byte, error) {
	if err := os.MkdirAll(filepath.Dir(keyPath), 0o700); err != nil {
		return nil, fmt.Errorf("automation: mkdir key dir: %w", err)
	}
	//nolint:gosec // G304: daemon-owned webhook_master.key inside canonical dataDir.
	if raw, err := os.ReadFile(keyPath); err == nil {
		decoded, decErr := base64.RawURLEncoding.DecodeString(strings.TrimSpace(string(raw)))
		if decErr == nil && len(decoded) == 32 {
			return decoded, nil
		}
		return nil, errors.New("automation: existing webhook_master.key is malformed")
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("automation: read webhook_master.key: %w", err)
	}

	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("automation: generate webhook master key: %w", err)
	}
	encoded := []byte(base64.RawURLEncoding.EncodeToString(key) + "\n")
	//nolint:gosec // G304: daemon-owned webhook_master.key created atomically 0600 inside dataDir.
	f, err := os.OpenFile(keyPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return loadOrCreateMasterKey(keyPath)
		}
		return nil, fmt.Errorf("automation: create webhook_master.key: %w", err)
	}
	if _, err := f.Write(encoded); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("automation: write webhook_master.key: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("automation: close webhook_master.key: %w", err)
	}
	return key, nil
}

// deriveSecret deterministically derives whsec_<base64url> for (automationID, secretGen).
func (w *webhookAuth) deriveSecret(automationID string, secretGen int) string {
	mac := hmac.New(sha256.New, w.masterKey)
	mac.Write([]byte(automationID))
	mac.Write([]byte(":"))
	mac.Write([]byte(strconv.Itoa(secretGen)))
	return "whsec_" + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// verifyAndCharge checks timestamp skew, HMAC-SHA256 in constant time, and ONLY AFTER HMAC
// succeeds enforces replay deduplication and the per-slug 10 req/min token bucket.
func (w *webhookAuth) verifyAndCharge(slug, automationID string, secretGen int, tsHeader, sigHeader string, body []byte) error {
	now := w.nowFn().UTC()
	tsRaw := strings.TrimSpace(tsHeader)
	tsSec, err := strconv.ParseInt(tsRaw, 10, 64)
	if err != nil {
		return fmt.Errorf("%w: invalid X-Qwegn-Timestamp", ErrWebhookAuth)
	}
	delta := now.Unix() - tsSec
	if delta < 0 {
		delta = -delta
	}
	if delta > webhookTimestampSkewSec {
		return fmt.Errorf("%w: timestamp outside ±300s skew window", ErrWebhookAuth)
	}

	sigHex := strings.TrimPrefix(strings.TrimSpace(sigHeader), "sha256=")
	provided, err := hex.DecodeString(sigHex)
	if err != nil || len(provided) != sha256.Size {
		return fmt.Errorf("%w: malformed X-Qwegn-Signature-256", ErrWebhookAuth)
	}

	secret := w.deriveSecret(automationID, secretGen)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(tsRaw))
	mac.Write([]byte("."))
	mac.Write(body)
	expected := mac.Sum(nil)
	if !hmac.Equal(provided, expected) {
		return fmt.Errorf("%w: signature mismatch", ErrWebhookAuth)
	}

	return w.chargeReplayAndRate(slug, sigHex, now)
}

func (w *webhookAuth) chargeReplayAndRate(slug, sigHex string, now time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	for k, exp := range w.replay {
		if now.After(exp) {
			delete(w.replay, k)
		}
	}
	if _, seen := w.replay[sigHex]; seen {
		return fmt.Errorf("%w: replayed signature", ErrWebhookAuth)
	}
	if !w.takeTokenLocked(slug, now) {
		return ErrWebhookRateLimited
	}
	if len(w.replay) >= webhookReplayMaxEntries {
		for k := range w.replay {
			delete(w.replay, k)
			break
		}
	}
	w.replay[sigHex] = now.Add(webhookReplayTTL)
	return nil
}

func (w *webhookAuth) takeTokenLocked(slug string, now time.Time) bool {
	b, ok := w.buckets[slug]
	if !ok {
		w.buckets[slug] = &tokenBucket{tokens: webhookRateLimitPerMin - 1, last: now}
		return true
	}
	elapsedMin := now.Sub(b.last).Minutes()
	if elapsedMin > 0 {
		b.tokens = min(float64(webhookRateLimitPerMin), b.tokens+elapsedMin*webhookRateLimitPerMin)
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}
