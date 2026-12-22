package server

import (
	"io"
	"log/slog"
	"regexp"
	"strings"
	"sync"
)

const redactedReplacement = "[REDACTED]"

type secretSanitizer struct {
	secrets       []string
	bearerPattern *regexp.Regexp
	keyValPattern *regexp.Regexp
}

func newSecretSanitizer(secrets []string) *secretSanitizer {
	cleaned := make([]string, 0, len(secrets))
	for _, s := range secrets {
		if trimmed := strings.TrimSpace(s); len(trimmed) >= 6 {
			cleaned = append(cleaned, trimmed)
		}
	}
	return &secretSanitizer{
		secrets:       cleaned,
		bearerPattern: regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._~+/=-]{8,}`),
		keyValPattern: regexp.MustCompile(`(?i)((?:agent_token|engine_api_key|x-api-key|authorization|data_base64)["']?\s*[:=]\s*["']?)([^"'\s,}]+)`),
	}
}

func (s *secretSanitizer) sanitize(input string) string {
	out := input
	for _, sec := range s.secrets {
		out = strings.ReplaceAll(out, sec, redactedReplacement)
	}
	out = s.bearerPattern.ReplaceAllString(out, "${1}"+redactedReplacement)
	out = s.keyValPattern.ReplaceAllString(out, "${1}"+redactedReplacement)
	return out
}

type singleLineRedactingWriter struct {
	mu        sync.Mutex
	w         io.Writer
	sanitizer *secretSanitizer
}

func (rw *singleLineRedactingWriter) Write(p []byte) (int, error) {
	text := rw.sanitizer.sanitize(string(p))
	trimmed := strings.TrimRight(text, "\r\n")
	singleLine := strings.ReplaceAll(strings.ReplaceAll(trimmed, "\r", " "), "\n", " ") + "\n"

	rw.mu.Lock()
	defer rw.mu.Unlock()
	if _, err := io.WriteString(rw.w, singleLine); err != nil {
		return 0, err
	}
	return len(p), nil
}

// NewRedactedLogger creates a single-line slog.Logger writing to w (typically os.Stderr)
// with automatic redaction of registered secrets, Bearer tokens, API keys, and data_base64 fields.
func NewRedactedLogger(w io.Writer, level slog.Level, secrets []string) *slog.Logger {
	if w == nil {
		return slog.New(slog.DiscardHandler)
	}
	san := newSecretSanitizer(secrets)
	redactedWriter := &singleLineRedactingWriter{w: w, sanitizer: san}

	handler := slog.NewTextHandler(redactedWriter, &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if isSensitiveAttrKey(a.Key) {
				return slog.String(a.Key, redactedReplacement)
			}
			if a.Value.Kind() == slog.KindString {
				return slog.String(a.Key, san.sanitize(a.Value.String()))
			}
			return a
		},
	})
	return slog.New(handler)
}

func isSensitiveAttrKey(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "authorization", "x-api-key", "agent_token", "engine_api_key", "api_key", "token", "data_base64",
		"secret", "password", "value", "totp_uri", "credential", "private_key", "header_value",
		"nonce", "ciphertext", "master_key", "external_ref":
		return true
	default:
		return false
	}
}
