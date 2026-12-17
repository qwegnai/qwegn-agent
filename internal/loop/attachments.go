package loop

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/store"
)

const (
	MaxTurnAttachments      = 8
	MaxAttachmentBytes      = 16 * 1024 * 1024
	idempotencyMaxEntries   = 64
	idempotencyTTL          = 5 * time.Minute
	maxIdempotencyKeyLength = 64
)

// AttachmentInput carries one base64-encoded user media attachment submitted with a turn.
type AttachmentInput struct {
	MIME       string `json:"mime"`
	Name       string `json:"name"`
	DataBase64 string `json:"data_base64"`
}

// ValidateMediaBytes checks that declaredMIME is in the strict v1.0 allowlist and matches
// the decoded magic bytes (Spec 02 §1.4).
func ValidateMediaBytes(declaredMIME string, raw []byte) (string, error) {
	if len(raw) == 0 {
		return "", fmt.Errorf("%w: empty media payload", ErrInvalidTurnInput)
	}
	if len(raw) > MaxAttachmentBytes {
		return "", fmt.Errorf("%w: attachment exceeds %d bytes", ErrInvalidTurnInput, MaxAttachmentBytes)
	}
	mime := normalizeMIME(declaredMIME)
	if !isAllowedMediaMIME(mime) {
		return "", fmt.Errorf("%w: unsupported attachment mime %q", ErrInvalidTurnInput, declaredMIME)
	}
	detected := detectMediaMIME(raw)
	if detected != mime {
		return "", fmt.Errorf("%w: attachment magic bytes (%q) do not match declared mime %q", ErrInvalidTurnInput, detected, mime)
	}
	return mime, nil
}

func decodeAndStoreAttachments(
	ctx context.Context,
	st SessionStore,
	inputs []AttachmentInput,
) ([]store.MessagePart, error) {
	if len(inputs) > MaxTurnAttachments {
		return nil, fmt.Errorf("%w: at most %d attachments allowed per turn", ErrInvalidTurnInput, MaxTurnAttachments)
	}
	parts := make([]store.MessagePart, 0, len(inputs))
	for _, in := range inputs {
		raw, err := decodeBase64Attachment(in.DataBase64)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid base64 attachment %q: %w", ErrInvalidTurnInput, in.Name, err)
		}
		mime, err := ValidateMediaBytes(in.MIME, raw)
		if err != nil {
			return nil, err
		}
		blob, err := st.PutBlob(ctx, store.BlobPurposeMedia, mime, strings.TrimSpace(in.Name), raw)
		if err != nil {
			return nil, fmt.Errorf("loop: persist attachment blob: %w", err)
		}
		metaBytes, err := json.Marshal(map[string]any{
			"mime":  mime,
			"name":  strings.TrimSpace(in.Name),
			"bytes": blob.Bytes,
		})
		if err != nil {
			return nil, err
		}
		metaStr := string(metaBytes)
		blobID := blob.SHA256
		parts = append(parts, store.MessagePart{
			Kind:        store.PartBlob,
			PayloadJSON: &metaStr,
			BlobID:      &blobID,
		})
	}
	return parts, nil
}

func decodeBase64Attachment(raw string) ([]byte, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: empty data_base64", ErrInvalidTurnInput)
	}
	// Quick pre-check before allocation (4/3 expansion + tolerance for whitespace).
	if len(trimmed) > (MaxAttachmentBytes/3+2)*4+1024 {
		return nil, fmt.Errorf("%w: base64 attachment exceeds decoded limit", ErrInvalidTurnInput)
	}
	b, err := base64.StdEncoding.DecodeString(trimmed)
	if err != nil {
		b, err = base64.RawStdEncoding.DecodeString(trimmed)
		if err != nil {
			return nil, err
		}
	}
	return b, nil
}

func normalizeMIME(m string) string {
	base, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(m)), ";")
	return strings.TrimSpace(base)
}

func isAllowedMediaMIME(m string) bool {
	switch m {
	case "image/png", "image/jpeg", "image/webp", "image/gif", "video/mp4", "video/webm":
		return true
	default:
		return false
	}
}

func detectMediaMIME(raw []byte) string {
	// ISO-BMFF MP4 box: bytes [4:8] == "ftyp".
	if len(raw) >= 12 && bytes.Equal(raw[4:8], []byte("ftyp")) {
		return "video/mp4"
	}
	// WebM / Matroska EBML header: 0x1A 0x45 0xDF 0xA3.
	if len(raw) >= 4 && raw[0] == 0x1a && raw[1] == 0x45 && raw[2] == 0xdf && raw[3] == 0xa3 {
		return "video/webm"
	}
	detected := normalizeMIME(http.DetectContentType(raw))
	if isAllowedMediaMIME(detected) {
		return detected
	}
	return detected
}

func validateIdempotencyKey(key string) error {
	if key == "" {
		return nil
	}
	if len(key) > maxIdempotencyKeyLength {
		return fmt.Errorf("%w: idempotency_key exceeds %d chars", ErrInvalidTurnInput, maxIdempotencyKeyLength)
	}
	for i := range len(key) {
		if !isASCIIKeyChar(key[i]) {
			return fmt.Errorf("%w: idempotency_key contains invalid character", ErrInvalidTurnInput)
		}
	}
	return nil
}

func isASCIIKeyChar(c byte) bool {
	if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
		return true
	}
	return c == '.' || c == '_' || c == ':' || c == '-'
}

func hashTurnRequest(req TurnRequest) string {
	h := sha256.New()
	_, _ = h.Write([]byte(req.Content))
	_, _ = h.Write([]byte{0})
	for _, a := range req.Attachments {
		_, _ = h.Write([]byte(normalizeMIME(a.MIME)))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(a.Name))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(a.DataBase64))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

type idempotencyEntry struct {
	key         string
	payloadHash string
	info        TurnInfo
	expiresAt   time.Time
}

type sessionIdempotencyLRU struct {
	order *list.List
	items map[string]*list.Element
}

type idempotencyCache struct {
	mu       sync.Mutex
	sessions map[string]*sessionIdempotencyLRU
	nowFn    func() time.Time
}

func newIdempotencyCache(nowFn func() time.Time) *idempotencyCache {
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &idempotencyCache{
		sessions: make(map[string]*sessionIdempotencyLRU),
		nowFn:    nowFn,
	}
}

func (c *idempotencyCache) lookup(sessionID, key, payloadHash string) (TurnInfo, bool, error) {
	if key == "" {
		return TurnInfo{}, false, nil
	}
	now := c.nowFn().UTC()

	c.mu.Lock()
	defer c.mu.Unlock()

	lru, ok := c.sessions[sessionID]
	if !ok {
		return TurnInfo{}, false, nil
	}
	elem, exists := lru.items[key]
	if !exists {
		return TurnInfo{}, false, nil
	}
	entry, ok := elem.Value.(*idempotencyEntry)
	if !ok || now.After(entry.expiresAt) {
		lru.order.Remove(elem)
		delete(lru.items, key)
		return TurnInfo{}, false, nil
	}
	lru.order.MoveToFront(elem)
	if entry.payloadHash != payloadHash {
		return TurnInfo{}, false, ErrIdempotencyConflict
	}
	return entry.info, true, nil
}

func (c *idempotencyCache) put(sessionID, key, payloadHash string, info TurnInfo) {
	if key == "" {
		return
	}
	now := c.nowFn().UTC()

	c.mu.Lock()
	defer c.mu.Unlock()

	lru, ok := c.sessions[sessionID]
	if !ok {
		lru = &sessionIdempotencyLRU{
			order: list.New(),
			items: make(map[string]*list.Element, idempotencyMaxEntries),
		}
		c.sessions[sessionID] = lru
	}
	if elem, exists := lru.items[key]; exists {
		elem.Value = &idempotencyEntry{
			key:         key,
			payloadHash: payloadHash,
			info:        info,
			expiresAt:   now.Add(idempotencyTTL),
		}
		lru.order.MoveToFront(elem)
		return
	}
	elem := lru.order.PushFront(&idempotencyEntry{
		key:         key,
		payloadHash: payloadHash,
		info:        info,
		expiresAt:   now.Add(idempotencyTTL),
	})
	lru.items[key] = elem
	for lru.order.Len() > idempotencyMaxEntries {
		back := lru.order.Back()
		if back == nil {
			break
		}
		lru.order.Remove(back)
		if old, ok := back.Value.(*idempotencyEntry); ok {
			delete(lru.items, old.key)
		}
	}
}

func (c *idempotencyCache) dropSession(sessionID string) {
	c.mu.Lock()
	delete(c.sessions, sessionID)
	c.mu.Unlock()
}
