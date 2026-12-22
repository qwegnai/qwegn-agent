package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/vault"
)

const (
	maxVaultHTTPBodyBytes     = 1 * 1024 * 1024
	maxVaultHTTPResponseBytes = 2 * 1024 * 1024
	defaultVaultHTTPTimeout   = 30 * time.Second
	maxVaultHTTPTimeoutSecs   = 120
)

type vaultHTTPArgs struct {
	Secret         string            `json:"secret"`
	Method         string            `json:"method"`
	URL            string            `json:"url"`
	Headers        map[string]string `json:"headers"`
	Body           string            `json:"body"`
	TimeoutSeconds int               `json:"timeout_seconds"`
}

func vaultHTTPToolDef() engine.ToolDef {
	return engine.ToolDef{
		Type: "function",
		Function: engine.ToolFunction{
			Name:        "vault_http",
			Description: "Perform an authenticated HTTPS request (port 443 only) using an http-mode Vault secret without exposing its value to the model or any child process.",
			Parameters:  json.RawMessage(`{"type":"object","required":["secret","url"],"properties":{"secret":{"type":"string"},"method":{"type":"string","enum":["GET","HEAD","POST","PUT","PATCH","DELETE"]},"url":{"type":"string"},"headers":{"type":"object","additionalProperties":{"type":"string"}},"body":{"type":"string"},"timeout_seconds":{"type":"integer","minimum":1,"maximum":120}},"additionalProperties":false}`),
		},
	}
}

func executeVaultHTTP(ctx context.Context, sv SecretVault, customClient *http.Client, env ExecEnv, rawArgs json.RawMessage) (Output, error) {
	if sv == nil {
		return Output{ErrorCode: "VAULT_UNAVAILABLE", VaultDenied: true}, errors.New("vault_http: vault unavailable")
	}
	args, parsedURL, method, timeout, err := parseVaultHTTPArgs(rawArgs)
	if err != nil {
		return Output{ErrorCode: "INVALID_ARGS"}, err
	}
	targetHost := strings.ToLower(parsedURL.Hostname())
	actorKind, actorID := resolveActor(env)

	plain, meta, err := sv.ResolveForHTTP(ctx, args.Secret, parsedURL.String(), actorKind, actorID)
	if err != nil {
		return Output{ErrorCode: "VAULT_DENIED", VaultDenied: true}, fmt.Errorf("vault_http: %w", err)
	}
	defer clear(plain)

	if !matchesAnyAllowedHost(meta.AllowedHosts, targetHost) {
		return Output{ErrorCode: "HOST_DENIED", VaultDenied: true}, fmt.Errorf("vault_http: host %q denied for secret %q", targetHost, meta.Name)
	}

	redactor := env.Redactor
	if redactor == nil {
		redactor = vault.NewSessionRedactor()
		defer redactor.Clear()
	}
	redactor.RegisterSecret(plain)

	req, err := buildVaultHTTPRequest(ctx, method, parsedURL, targetHost, args.Headers, args.Body, meta, plain)
	if err != nil {
		return Output{ErrorCode: "INVALID_ARGS"}, err
	}
	client := makeVaultHTTPClient(customClient, targetHost, timeout)
	resp, err := client.Do(req)
	if err != nil {
		return Output{ErrorCode: "HTTP_ERROR"}, fmt.Errorf("vault_http: %s", redactor.RedactString(err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()

	if enc := strings.TrimSpace(strings.ToLower(resp.Header.Get("Content-Encoding"))); enc != "" && enc != "identity" {
		return Output{ErrorCode: "UNREADABLE_CONTENT_ENCODING", VaultDenied: true},
			fmt.Errorf("vault_http: refusing compressed response encoding %q", enc)
	}

	body, err := readRedactedHTTPBody(resp.Body, redactor)
	if err != nil {
		return Output{ErrorCode: "HTTP_ERROR"}, fmt.Errorf("vault_http: read body: %s", redactor.RedactString(err.Error()))
	}

	payload, err := json.Marshal(map[string]any{
		"status":  resp.StatusCode,
		"headers": sanitizeResponseHeaders(resp.Header, redactor),
		"body":    string(body),
	})
	if err != nil {
		return Output{}, err
	}
	return Output{Raw: payload, FromExternal: true}, nil
}

func parseVaultHTTPArgs(rawArgs json.RawMessage) (vaultHTTPArgs, *url.URL, string, time.Duration, error) {
	var args vaultHTTPArgs
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return vaultHTTPArgs{}, nil, "", 0, err
	}
	args.Secret = strings.TrimSpace(args.Secret)
	if args.Secret == "" {
		return vaultHTTPArgs{}, nil, "", 0, fmt.Errorf("%w: secret is required", ErrInvalidArgs)
	}
	method := strings.ToUpper(strings.TrimSpace(args.Method))
	if method == "" {
		method = http.MethodGet
	}
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return vaultHTTPArgs{}, nil, "", 0, fmt.Errorf("%w: unsupported method %q", ErrInvalidArgs, method)
	}
	if len(args.Body) > maxVaultHTTPBodyBytes {
		return vaultHTTPArgs{}, nil, "", 0, fmt.Errorf("%w: body exceeds %d bytes", ErrInvalidArgs, maxVaultHTTPBodyBytes)
	}
	u, err := url.Parse(strings.TrimSpace(args.URL))
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Hostname() == "" {
		return vaultHTTPArgs{}, nil, "", 0, fmt.Errorf("%w: vault_http requires a valid https:// URL", ErrInvalidArgs)
	}
	if u.User != nil {
		return vaultHTTPArgs{}, nil, "", 0, fmt.Errorf("%w: URL userinfo is forbidden", ErrWebBlocked)
	}
	if port := u.Port(); port != "" && port != "443" {
		return vaultHTTPArgs{}, nil, "", 0, fmt.Errorf("%w: vault_http allows port 443 only", ErrWebBlocked)
	}
	timeout := defaultVaultHTTPTimeout
	if args.TimeoutSeconds > 0 {
		secs := min(args.TimeoutSeconds, maxVaultHTTPTimeoutSecs)
		timeout = time.Duration(secs) * time.Second
	}
	return args, u, method, timeout, nil
}

func buildVaultHTTPRequest(
	ctx context.Context,
	method string,
	u *url.URL,
	targetHost string,
	callerHeaders map[string]string,
	body string,
	meta vault.SecretMetadata,
	plain []byte,
) (*http.Request, error) {
	var bodyReader io.Reader
	if body != "" {
		bodyReader = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bodyReader)
	if err != nil {
		return nil, err
	}
	req.Host = targetHost

	injectName := strings.TrimSpace(meta.HeaderName)
	if injectName == "" {
		injectName = "Authorization"
	}
	injectFormat := strings.TrimSpace(meta.HeaderFormat)
	if injectFormat == "" {
		injectFormat = "Bearer {{secret}}"
	}

	for k, v := range callerHeaders {
		if !isValidRFC9110HeaderName(k) || strings.ContainsAny(v, "\r\n\x00") {
			return nil, fmt.Errorf("%w: invalid header %q", ErrInvalidArgs, k)
		}
		if isStrippedVaultHeader(k, injectName) {
			continue
		}
		req.Header.Set(k, v)
	}
	// Ensure Go's Transport never adds Accept-Encoding: gzip.
	req.Header.Del("Accept-Encoding")
	req.Header.Set("User-Agent", defaultUserAgent)

	formatted := formatSecretHeaderValue(injectFormat, plain)
	defer clear(formatted)
	req.Header.Set(injectName, string(formatted))
	return req, nil
}

func formatSecretHeaderValue(tmpl string, plain []byte) []byte {
	before, after, ok := bytes.Cut([]byte(tmpl), []byte("{{secret}}"))
	if !ok {
		out := make([]byte, len(plain))
		copy(out, plain)
		return out
	}
	out := make([]byte, 0, len(before)+len(plain)+len(after))
	out = append(out, before...)
	out = append(out, plain...)
	out = append(out, after...)
	return out
}

func isStrippedVaultHeader(name, injectName string) bool {
	low := strings.ToLower(strings.TrimSpace(name))
	if low == strings.ToLower(injectName) {
		return true
	}
	switch low {
	case "host", "accept-encoding", "connection", "keep-alive", "content-length",
		"te", "trailer", "transfer-encoding", "upgrade":
		return true
	default:
		return strings.HasPrefix(low, "proxy-")
	}
}

func isValidRFC9110HeaderName(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			continue
		}
		switch c {
		case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
		default:
			return false
		}
	}
	return true
}

func makeVaultHTTPClient(customClient *http.Client, targetHost string, timeout time.Duration) *http.Client {
	transport := http.RoundTripper(newVaultHTTPTransport(targetHost))
	if customClient != nil && customClient.Transport != nil {
		if ht, ok := customClient.Transport.(*http.Transport); ok {
			cloned := ht.Clone()
			cloned.DisableCompression = true
			cloned.ForceAttemptHTTP2 = false
			transport = cloned
		} else {
			transport = customClient.Transport
		}
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func matchesAnyAllowedHost(allowed []string, host string) bool {
	for _, pat := range allowed {
		if vault.MatchAllowedHost(pat, host) {
			return true
		}
	}
	return false
}

func readRedactedHTTPBody(r io.Reader, redactor *vault.SessionRedactor) ([]byte, error) {
	sw := redactor.NewStreamWriter()
	limited := io.LimitReader(r, maxVaultHTTPResponseBytes)
	buf := make([]byte, 32*1024)
	var out bytes.Buffer
	for {
		n, err := limited.Read(buf)
		if n > 0 {
			out.Write(sw.Write(buf[:n]))
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	out.Write(sw.Flush())
	return out.Bytes(), nil
}

func sanitizeResponseHeaders(h http.Header, redactor *vault.SessionRedactor) map[string]string {
	out := make(map[string]string, len(h))
	for k, vals := range h {
		if strings.EqualFold(k, "Set-Cookie") || len(vals) == 0 {
			continue
		}
		out[k] = redactor.RedactString(strings.Join(vals, ", "))
	}
	return out
}
