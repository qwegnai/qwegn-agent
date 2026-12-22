package vault

import (
	"errors"
	"fmt"
	"net"
	"regexp"
	"strings"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
)

// ExposureMode selects how a secret is delivered at runtime.
type ExposureMode string

const (
	ExposureHTTP      ExposureMode = "http"
	ExposureHTTPBasic ExposureMode = "http_basic"
	ExposureHTTPHMAC  ExposureMode = "http_hmac"
	ExposurePipeFD    ExposureMode = "pipe_fd"
	ExposureEnv       ExposureMode = "env"
	ExposureTOTP      ExposureMode = "totp"
)

// BackendKind identifies how the Vault master KEK is protected.
type BackendKind string

const (
	BackendKeychain BackendKind = "keychain"
	BackendFile     BackendKind = "file"
)

// MaxPipeFDPayloadBytes matches macOS guaranteed non-blocking PIPE_SIZE (16 KiB).
const MaxPipeFDPayloadBytes = 16 * 1024

// MaxSecretValueBytes caps stored secret plaintext at 16 KiB.
const MaxSecretValueBytes = 16 * 1024

var (
	secretNameRE     = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)
	keychainTokenRE  = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)
	validHostLabelRE = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

	// ErrVaultLocked reports that the Keychain-backed KEK is unavailable without interactive unlock.
	ErrVaultLocked = errors.New("vault: locked (Keychain unavailable)")
	// ErrKeyrefMismatch reports that vault.keyref belongs to a different data directory.
	ErrKeyrefMismatch = errors.New("vault: keyref data directory mismatch")
	// ErrKeyDowngradeBlocked reports refusing silent keychain -> file fallback when secrets exist.
	ErrKeyDowngradeBlocked = errors.New("vault: refusing silent fallback from keychain to file key")
	// ErrSecretKeyReserved reports an attempt to store a harness/loader/sandbox-reserved env key.
	ErrSecretKeyReserved = errors.New("vault: secret key is reserved or forbidden")
	// ErrInvalidSecret reports malformed secret metadata or value.
	ErrInvalidSecret = errors.New("vault: invalid secret")
	// ErrHostDenied reports a target host outside the secret's allowed_hosts.
	ErrHostDenied = errors.New("vault: host denied by secret allowlist")
	// ErrBinaryDenied reports a command binary outside allowed_bins or matching an interpreter.
	ErrBinaryDenied = errors.New("vault: binary denied by secret policy")
	// ErrPayloadTooLarge reports a pipe_fd secret exceeding MaxPipeFDPayloadBytes.
	ErrPayloadTooLarge = errors.New("vault: secret payload exceeds pipe_fd limit")
	// ErrSecretScopeDenied reports an attempt to access a session-scoped secret from another context.
	ErrSecretScopeDenied = errors.New("vault: secret is restricted to its owning session")
)

// SecretMetadata exposes non-secret metadata only (never plaintext, ciphertext, or byte lengths).
type SecretMetadata struct {
	ID            string       `json:"id"`
	Name          string       `json:"name"`
	Description   string       `json:"description"`
	ExposureMode  ExposureMode `json:"exposure_mode"`
	Scope         string       `json:"scope"`
	WorkspacePath string       `json:"workspace_path,omitempty"`
	SessionID     string       `json:"session_id,omitempty"`
	AllowedHosts  []string     `json:"allowed_hosts"`
	AllowedBins   []string     `json:"allowed_bins"`
	HeaderName    string       `json:"header_name"`
	HeaderFormat  string       `json:"header_format"`
	KeyVersion    int          `json:"key_version"`
	CreatedAt     time.Time    `json:"created_at"`
	UpdatedAt     time.Time    `json:"updated_at"`
	LastUsedAt    *time.Time   `json:"last_used_at,omitempty"`
}

// VaultStatus describes the active KEK backend and lock state for UI status badges.
type VaultStatus struct {
	Backend      BackendKind `json:"backend"`
	Locked       bool        `json:"locked"`
	StatusReason string      `json:"status_reason,omitempty"`
}

// AuditEntry mirrors a sanitized vault_audit_log row.
type AuditEntry struct {
	ID         string    `json:"id"`
	SecretID   *string   `json:"secret_id,omitempty"`
	SecretName string    `json:"secret_name"`
	ActorKind  string    `json:"actor_kind"`
	ActorID    string    `json:"actor_id"`
	Action     string    `json:"action"`
	Target     string    `json:"target"`
	Reason     string    `json:"reason"`
	CreatedAt  time.Time `json:"created_at"`
}

// CreateInput holds parameters for blind secret creation.
type CreateInput struct {
	Name          string       `json:"name"`
	Description   string       `json:"description"`
	Value         string       `json:"value"`
	ExposureMode  ExposureMode `json:"exposure_mode"`
	Scope         string       `json:"scope"`
	WorkspacePath string       `json:"workspace_path"`
	SessionID     string       `json:"session_id,omitempty"`
	AllowedHosts  []string     `json:"allowed_hosts"`
	AllowedBins   []string     `json:"allowed_bins"`
	HeaderName    string       `json:"header_name"`
	HeaderFormat  string       `json:"header_format"`
}

// MetaPatch holds non-secret metadata edits for PATCH /v1/agent/secrets/{id}.
type MetaPatch struct {
	Description   *string       `json:"description,omitempty"`
	ExposureMode  *ExposureMode `json:"exposure_mode,omitempty"`
	Scope         *string       `json:"scope,omitempty"`
	WorkspacePath *string       `json:"workspace_path,omitempty"`
	AllowedHosts  *[]string     `json:"allowed_hosts,omitempty"`
	AllowedBins   *[]string     `json:"allowed_bins,omitempty"`
	HeaderName    *string       `json:"header_name,omitempty"`
	HeaderFormat  *string       `json:"header_format,omitempty"`
}

// ValidateSecretName enforces POSIX uppercase identifiers and blocks reserved harness keys.
func ValidateSecretName(name string) error {
	if !secretNameRE.MatchString(name) {
		return fmt.Errorf("%w: name must match ^[A-Z][A-Z0-9_]{0,63}$", ErrInvalidSecret)
	}
	if config.IsForbiddenSecretEnvKey(name) {
		return fmt.Errorf("%w: %q cannot be stored in vault", ErrSecretKeyReserved, name)
	}
	return nil
}

// ValidateExposureMode checks that mode is one of the 6 supported Vault exposure modes.
func ValidateExposureMode(mode ExposureMode) error {
	switch mode {
	case ExposureHTTP, ExposureHTTPBasic, ExposureHTTPHMAC, ExposurePipeFD, ExposureEnv, ExposureTOTP:
		return nil
	default:
		return fmt.Errorf("%w: unsupported exposure_mode %q", ErrInvalidSecret, mode)
	}
}

// IsHTTPExposure reports whether mode uses the daemon-owned vault_http transport.
func IsHTTPExposure(mode ExposureMode) bool {
	return mode == ExposureHTTP || mode == ExposureHTTPBasic || mode == ExposureHTTPHMAC
}

// ValidateAllowedHost validates an ASCII lowercase DNS hostname or single-label *.domain wildcard.
func ValidateAllowedHost(raw string) (string, error) {
	h := strings.ToLower(strings.TrimSpace(raw))
	h = strings.TrimSuffix(h, ":443")
	if h == "" || len(h) > 253 {
		return "", fmt.Errorf("%w: invalid host %q", ErrInvalidSecret, raw)
	}
	if net.ParseIP(h) != nil {
		return "", fmt.Errorf("%w: IP addresses are not permitted in allowed_hosts (%q)", ErrInvalidSecret, raw)
	}
	if strings.ContainsAny(h, "/\\?#@ \t\r\n:") {
		return "", fmt.Errorf("%w: malformed host %q", ErrInvalidSecret, raw)
	}
	check := h
	if trimmed, ok := strings.CutPrefix(h, "*."); ok {
		check = trimmed
		if strings.Contains(check, "*") {
			return "", fmt.Errorf("%w: multiple wildcards disallowed in %q", ErrInvalidSecret, raw)
		}
		labels := strings.Split(check, ".")
		if len(labels) < 2 || isPublicSuffixWildcard(check) {
			return "", fmt.Errorf("%w: overly broad wildcard host %q", ErrInvalidSecret, raw)
		}
	} else if strings.Contains(h, "*") {
		return "", fmt.Errorf("%w: invalid wildcard syntax in %q", ErrInvalidSecret, raw)
	}
	for lbl := range strings.SplitSeq(check, ".") {
		if !validHostLabelRE.MatchString(lbl) {
			return "", fmt.Errorf("%w: invalid DNS label in %q", ErrInvalidSecret, raw)
		}
	}
	return h, nil
}

func isPublicSuffixWildcard(base string) bool {
	switch base {
	case "com", "net", "org", "io", "dev", "app", "co", "ai",
		"github.io", "gitlab.io", "githubusercontent.com",
		"amazonaws.com", "azurewebsites.net", "cloudfront.net",
		"googleapis.com", "appspot.com", "workers.dev", "pages.dev",
		"vercel.app", "netlify.app", "herokuapp.com", "fly.dev":
		return true
	default:
		return false
	}
}

// MatchAllowedHost matches targetHost strictly against pattern (single-label wildcard only).
func MatchAllowedHost(pattern, targetHost string) bool {
	p := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(pattern), ":443"))
	t := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(targetHost), ":443"))
	if p == "" || t == "" {
		return false
	}
	if !strings.HasPrefix(p, "*.") {
		return p == t
	}
	suffix := strings.TrimPrefix(p, "*") // ".example.com"
	if !strings.HasSuffix(t, suffix) {
		return false
	}
	prefix := strings.TrimSuffix(t, suffix)
	// Single-label subdomain only (reject apex and multi-level a.b.example.com).
	return prefix != "" && !strings.Contains(prefix, ".")
}

// IsInterpreterBinary reports whether bin is a shell, scripting interpreter, or wrapper tool.
func IsInterpreterBinary(bin string) bool {
	base := strings.ToLower(strings.TrimSpace(bin))
	if idx := strings.LastIndex(base, "/"); idx >= 0 {
		base = base[idx+1:]
	}
	switch base {
	case "sh", "bash", "zsh", "dash", "ksh", "csh", "tcsh", "fish",
		"osascript", "python", "python2", "python3",
		"node", "deno", "bun", "perl", "ruby", "awk", "gawk", "nawk",
		"php", "lua", "tclsh", "jq", "npx", "uvx", "cargo",
		"make", "go", "env", "xargs", "find":
		return true
	}
	return strings.HasPrefix(base, "python3.") || strings.HasPrefix(base, "python2.")
}

// ValidateAllowedBin checks that bin is a non-empty plain basename and not an interpreter.
func ValidateAllowedBin(raw string) (string, error) {
	b := strings.TrimSpace(raw)
	if b == "" || strings.ContainsAny(b, "/\\ \t\r\n*?") || b == "." || b == ".." {
		return "", fmt.Errorf("%w: allowed_bins entry %q must be a plain binary basename", ErrInvalidSecret, raw)
	}
	if IsInterpreterBinary(b) {
		return "", fmt.Errorf("%w: interpreter %q cannot be allowlisted for secret injection", ErrBinaryDenied, b)
	}
	return b, nil
}

// ValidateHeaderName enforces RFC 9110 header token syntax and blocks forbidden/hop-by-hop headers.
func ValidateHeaderName(name string) error {
	if name == "" || len(name) > 128 || !isHeaderToken(name) {
		return fmt.Errorf("%w: invalid header_name", ErrInvalidSecret)
	}
	if isForbiddenHeaderName(name) {
		return fmt.Errorf("%w: header %q cannot be overridden", ErrInvalidSecret, name)
	}
	return nil
}

func isHeaderToken(name string) bool {
	for i := range len(name) {
		c := name[i]
		isAlphaNum := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if !isAlphaNum && !strings.ContainsRune("!#$%&'*+-.^_`|~", rune(c)) {
			return false
		}
	}
	return true
}

func isForbiddenHeaderName(name string) bool {
	switch strings.ToLower(name) {
	case "host", "connection", "content-length", "transfer-encoding", "te", "upgrade":
		return true
	default:
		return strings.HasPrefix(strings.ToLower(name), "proxy-")
	}
}

// ValidateHeaderFormat checks placeholder presence ({{secret}}, {secret}, {{basic}}, or {{signature}}) and forbids CRLF/NUL injection.
func ValidateHeaderFormat(format string) error {
	hasPlaceholder := strings.Contains(format, "{{secret}}") ||
		strings.Contains(format, "{secret}") ||
		strings.Contains(format, "{{basic}}") ||
		strings.Contains(format, "{{signature}}")
	if format == "" || len(format) > 256 || !hasPlaceholder {
		return fmt.Errorf("%w: header_format must contain {{secret}}, {{basic}}, or {{signature}}", ErrInvalidSecret)
	}
	if strings.ContainsAny(format, "\r\n\x00") {
		return fmt.Errorf("%w: header_format contains forbidden control characters", ErrInvalidSecret)
	}
	return nil
}
