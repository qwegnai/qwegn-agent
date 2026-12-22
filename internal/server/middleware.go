package server

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/store"
)

const (
	controlMaxBodyBytes = 1 * 1024 * 1024
	largeMaxBodyBytes   = 32 * 1024 * 1024
	maxRequestIDLen     = 48
)

type requestIDCtxKey struct{}

type apiErrorBody struct {
	Code      string         `json:"code"`
	Type      string         `json:"type"`
	Message   string         `json:"message"`
	RequestID string         `json:"request_id"`
	Details   map[string]any `json:"details,omitempty"`
}

type apiErrorEnvelope struct {
	Error apiErrorBody `json:"error"`
}

func requestIDFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(requestIDCtxKey{}).(string); ok && v != "" {
		return v
	}
	return "req_" + store.NewID()
}

func sanitizeRequestID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > maxRequestIDLen || !isSafeCorrelationToken(trimmed) {
		return "req_" + store.NewID()
	}
	return trimmed
}

func isSafeCorrelationToken(s string) bool {
	for i := range len(s) {
		c := s[i]
		isAlphaNum := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '.' && c != '_' && c != ':' && c != '-' {
			return false
		}
	}
	return true
}

func (s *Server) wrapMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqID := sanitizeRequestID(r.Header.Get("X-Request-ID"))
		ctx := context.WithValue(r.Context(), requestIDCtxKey{}, reqID)
		r = r.WithContext(ctx)

		// Mandatory base headers: zero CORS, strict Vary and nosniff.
		w.Header().Set("X-Request-ID", reqID)
		w.Header().Set("Vary", "Origin, Sec-Fetch-Site")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if isNoStoreSecretRoute(r.URL.Path) {
			w.Header().Set("Cache-Control", "no-store")
		}
		if sid := strings.TrimSpace(r.Header.Get("X-Session-ID")); sid != "" && len(sid) <= 128 && isSafeCorrelationToken(sid) {
			w.Header().Set("X-Session-ID", sid)
		}

		defer func() {
			if rec := recover(); rec != nil {
				s.logger.Error("http handler panic recovered", "request_id", reqID, "panic_type", fmt.Sprintf("%T", rec))
				writeAPIError(w, r, http.StatusInternalServerError, "server_error", "INTERNAL_ERROR", "Internal server error.", nil)
			}
		}()

		if !s.checkLoopbackPeer(w, r) {
			return
		}
		webhook := isWebhookRoute(r)
		if webhook {
			if !s.checkWebhookHostAndContentType(w, r) {
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		if !s.checkOriginAndFetchSite(w, r) {
			return
		}
		if !s.checkAuth(w, r) {
			return
		}
		if !checkMutationContentType(w, r) {
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isNoStoreSecretRoute(p string) bool {
	return strings.HasPrefix(p, "/v1/agent/secrets") || strings.Contains(p, "/secret-requests/")
}

func (s *Server) checkLoopbackPeer(w http.ResponseWriter, r *http.Request) bool {
	if s.listen.Mode != ListenLoopbackTCP {
		return true
	}
	if r.RemoteAddr == "" {
		return true
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if host == "" || host == "pipe" {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		writeAPIError(w, r, http.StatusForbidden, "permission_error", "REMOTE_FORBIDDEN", "Agent API accepts loopback connections only.", nil)
		return false
	}
	return true
}

func (s *Server) checkOriginAndFetchSite(w http.ResponseWriter, r *http.Request) bool {
	if s.listen.Mode == ListenLoopbackTCP && r.Host != "" && !isLoopbackHostHeader(r.Host) {
		writeAPIError(w, r, http.StatusForbidden, "permission_error", "ORIGIN_FORBIDDEN", "Host header must target a loopback interface.", nil)
		return false
	}

	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin != "" && origin != "http://"+r.Host {
		writeAPIError(w, r, http.StatusForbidden, "permission_error", "ORIGIN_FORBIDDEN", "Cross-origin requests are not permitted.", nil)
		return false
	}

	if fetchSite := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); fetchSite != "" {
		return checkSecFetchSiteHeader(w, r, fetchSite, origin)
	}
	return checkRefererOriginHeader(w, r)
}

func checkSecFetchSiteHeader(w http.ResponseWriter, r *http.Request, fetchSite, origin string) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if fetchSite != "same-origin" && fetchSite != "none" {
			writeAPIError(w, r, http.StatusForbidden, "permission_error", "ORIGIN_FORBIDDEN", "Cross-site fetch rejected.", nil)
			return false
		}
	default:
		if fetchSite != "same-origin" || origin == "" {
			writeAPIError(w, r, http.StatusForbidden, "permission_error", "ORIGIN_FORBIDDEN", "Browser mutations require same-origin Origin header.", nil)
			return false
		}
	}
	return true
}

func checkRefererOriginHeader(w http.ResponseWriter, r *http.Request) bool {
	rawRef := strings.TrimSpace(r.Header.Get("Referer"))
	if rawRef == "" {
		return true
	}
	refURL, err := url.Parse(rawRef)
	if err != nil || strings.ToLower(refURL.Scheme) != "http" || refURL.Host != r.Host {
		writeAPIError(w, r, http.StatusForbidden, "permission_error", "ORIGIN_FORBIDDEN", "Cross-origin Referer header rejected.", nil)
		return false
	}
	return true
}

func isLoopbackHostHeader(hostHeader string) bool {
	host := strings.TrimSpace(hostHeader)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(strings.ToLower(host), "[]")
	if host == "localhost" || host == "::1" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (s *Server) checkAuth(w http.ResponseWriter, r *http.Request) bool {
	isAPI := r.URL.Path == "/v1/agent" || strings.HasPrefix(r.URL.Path, "/v1/agent/")
	// Supervised UDS mode requires bearer auth on every route (including /ui/agent/*).
	// Standalone TCP mode requires bearer auth on all /v1/agent/* routes while allowing browser asset loads under /ui/agent/*.
	if !isAPI && s.listen.Mode != ListenUnixSocket {
		return true
	}

	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	token, ok := strings.CutPrefix(auth, "Bearer ")
	if !ok {
		token, ok = strings.CutPrefix(auth, "bearer ")
	}
	if !ok || !constantTimeEqualString(token, s.listen.AuthToken) {
		writeAPIError(w, r, http.StatusUnauthorized, "authentication_error", "UNAUTHORIZED", "Missing or invalid bearer token.", nil)
		return false
	}
	return true
}

func checkMutationContentType(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost && r.Method != http.MethodPatch {
		return true
	}
	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	if ct == "" {
		if isBodyOptionalRoute(r.URL.Path) && r.ContentLength == 0 {
			return true
		}
		if r.ContentLength == 0 && r.Body == http.NoBody {
			return true
		}
		writeAPIError(w, r, http.StatusUnsupportedMediaType, "invalid_request_error", "UNSUPPORTED_MEDIA_TYPE", "Content-Type must be application/json.", nil)
		return false
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil || strings.ToLower(mediaType) != "application/json" {
		writeAPIError(w, r, http.StatusUnsupportedMediaType, "invalid_request_error", "UNSUPPORTED_MEDIA_TYPE", "Content-Type must be application/json.", nil)
		return false
	}
	return true
}

func isWebhookRoute(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	p := r.URL.Path
	if p != path.Clean(p) {
		return false
	}
	slug, ok := strings.CutPrefix(p, "/v1/agent/webhooks/")
	return ok && slug != "" && !strings.Contains(slug, "/")
}

func (s *Server) checkWebhookHostAndContentType(w http.ResponseWriter, r *http.Request) bool {
	if s.listen.Mode == ListenLoopbackTCP && r.Host != "" && !isLoopbackHostHeader(r.Host) {
		writeAPIError(w, r, http.StatusForbidden, "permission_error", "ORIGIN_FORBIDDEN", "Host header must target a loopback interface.", nil)
		return false
	}
	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	if ct == "" {
		if r.ContentLength == 0 {
			return true
		}
		writeAPIError(w, r, http.StatusUnsupportedMediaType, "invalid_request_error", "UNSUPPORTED_MEDIA_TYPE", "Unsupported webhook Content-Type.", nil)
		return false
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil {
		writeAPIError(w, r, http.StatusUnsupportedMediaType, "invalid_request_error", "UNSUPPORTED_MEDIA_TYPE", "Invalid webhook Content-Type.", nil)
		return false
	}
	mt := strings.ToLower(mediaType)
	if mt == "application/json" ||
		(strings.HasPrefix(mt, "application/") && strings.HasSuffix(mt, "+json")) ||
		mt == "text/plain" ||
		mt == "application/x-www-form-urlencoded" {
		return true
	}
	writeAPIError(w, r, http.StatusUnsupportedMediaType, "invalid_request_error", "UNSUPPORTED_MEDIA_TYPE", "Unsupported webhook Content-Type.", nil)
	return false
}

func isBodyOptionalRoute(p string) bool {
	return strings.HasSuffix(p, "/stop") ||
		strings.HasSuffix(p, "/continue") ||
		strings.HasSuffix(p, "/compact") ||
		strings.HasSuffix(p, "/undo") ||
		strings.HasSuffix(p, "/system/wake") ||
		strings.HasSuffix(p, "/enable") ||
		strings.HasSuffix(p, "/disable") ||
		strings.HasSuffix(p, "/dry-run") ||
		strings.HasSuffix(p, "/run-now") ||
		strings.HasSuffix(p, "/cancel") ||
		strings.HasSuffix(p, "/rotate-secret")
}

func constantTimeEqualString(a, b string) bool {
	if len(a) != len(b) || len(b) == 0 {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// writeJSON marshals v to bytes and writes an explicit Content-Length JSON response (Spec 02 §1.1).
func writeJSON(w http.ResponseWriter, status int, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		raw = []byte(`{"error":{"code":"INTERNAL_ERROR","type":"server_error","message":"failed to encode response"}}`)
		status = http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func writeAPIError(w http.ResponseWriter, r *http.Request, status int, errType, code, msg string, details map[string]any) {
	writeJSON(w, status, apiErrorEnvelope{
		Error: apiErrorBody{
			Code:      code,
			Type:      errType,
			Message:   msg,
			RequestID: requestIDFromContext(r.Context()),
			Details:   details,
		},
	})
}

func readBoundedBody(w http.ResponseWriter, r *http.Request, maxBytes int64) ([]byte, bool) {
	limited := http.MaxBytesReader(w, r.Body, maxBytes)
	raw, err := io.ReadAll(limited)
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			writeAPIError(w, r, http.StatusRequestEntityTooLarge, "invalid_request_error", "PAYLOAD_TOO_LARGE", "Request body exceeds route size limit.", nil)
			return nil, false
		}
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", "Failed to read request body.", nil)
		return nil, false
	}
	return raw, true
}

func decodeStrictJSON(w http.ResponseWriter, r *http.Request, maxBytes int64, allowEmpty bool, dst any) bool {
	raw, ok := readBoundedBody(w, r, maxBytes)
	if !ok {
		return false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		if allowEmpty {
			return true
		}
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", "Request body must not be empty.", nil)
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", "Invalid JSON payload: "+err.Error(), nil)
		return false
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", "Unexpected trailing JSON content.", nil)
		return false
	}
	return true
}
