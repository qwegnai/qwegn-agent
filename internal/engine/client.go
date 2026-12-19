package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
)

const (
	defaultEngineTimeout = 30 * time.Second
	defaultGuardTimeout  = 5 * time.Second
	// defaultCompactTimeout bounds Decision Model compaction calls, which scale with
	// transcript size (measured ~0.28 s per 4 KiB turn prefill) and legitimately exceed
	// the generic 30 s non-streaming budget on long sessions.
	defaultCompactTimeout   = 180 * time.Second
	maxEngineResponseBytes  = 16 * 1024 * 1024
	defaultContextBudget    = 32768
	clientIdentityHeaderVal = "qwg-agent"
)

var (
	// ErrContextLengthExceeded reports HTTP 400 context_length_exceeded from /v1/chat/completions.
	ErrContextLengthExceeded = errors.New("engine: context length exceeded")
	// ErrEngineUnavailable reports connectivity failure or 5xx from qwg serve.
	ErrEngineUnavailable = errors.New("engine: qwegn server unavailable")
)

// APIError captures structured HTTP errors returned by qwg serve.
type APIError struct {
	StatusCode int
	Code       string
	Type       string
	Message    string
}

// Error implements error.
func (e *APIError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("engine http %d (%s): %s", e.StatusCode, e.Code, e.Message)
	}
	return fmt.Sprintf("engine http %d: %s", e.StatusCode, e.Message)
}

// Client communicates with a loopback qwg serve instance over HTTP/SSE.
type Client struct {
	baseURL               string
	apiKey                string
	httpClient            *http.Client
	streamClient          *http.Client
	compactClient         *http.Client // Dedicated long-budget client for Decision Model compaction; nil falls back to httpClient.
	guardBatchUnsupported atomic.Bool
}

// Option customizes Client construction.
type Option func(*Client) error

// WithHTTPClient injects a custom HTTP client for non-streaming requests (primarily for tests).
// The injected client also serves Decision Model compaction calls (compactClient reset to nil).
func WithHTTPClient(hc *http.Client) Option {
	return func(c *Client) error {
		if hc == nil {
			return errors.New("engine: http client must not be nil")
		}
		c.httpClient = hc
		c.compactClient = nil
		return nil
	}
}

// WithStreamClient injects a custom HTTP client for long-lived SSE chat completion streams.
func WithStreamClient(hc *http.Client) Option {
	return func(c *Client) error {
		if hc == nil {
			return errors.New("engine: stream client must not be nil")
		}
		c.streamClient = hc
		return nil
	}
}

// NewClient constructs a loopback-locked Qwegn engine HTTP client.
func NewClient(baseURL, apiKey string, opts ...Option) (*Client, error) {
	u, err := config.ValidateLoopbackURL(baseURL)
	if err != nil {
		return nil, fmt.Errorf("engine: %w", err)
	}
	normalized := strings.TrimRight(u.String(), "/")
	transport := cloneDefaultTransport()
	c := &Client{
		baseURL:      normalized,
		apiKey:       strings.TrimSpace(apiKey),
		httpClient:   &http.Client{Timeout: defaultEngineTimeout, Transport: transport},
		streamClient: &http.Client{Timeout: 0, Transport: transport}, // Context-driven cancellation for SSE streams.
		compactClient: &http.Client{
			Timeout:   defaultCompactTimeout,
			Transport: transport,
		},
	}
	for _, opt := range opts {
		if err := opt(c); err != nil {
			return nil, err
		}
	}
	return c, nil
}

func cloneDefaultTransport() *http.Transport {
	if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		return dt.Clone()
	}
	return &http.Transport{}
}

// Close releases idle HTTP keep-alive connections held by the engine client.
func (c *Client) Close() error {
	if c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
	if c.streamClient != nil {
		c.streamClient.CloseIdleConnections()
	}
	if c.compactClient != nil {
		c.compactClient.CloseIdleConnections()
	}
	return nil
}

// BaseURL returns the normalized loopback base URL of the engine.
func (c *Client) BaseURL() string {
	return c.baseURL
}

func (c *Client) newRequest(
	ctx context.Context,
	method, path, sessionID, requestID string,
	bodyBytes []byte,
) (*http.Request, error) {
	var body io.Reader
	if bodyBytes != nil {
		body = bytes.NewReader(bodyBytes)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return nil, fmt.Errorf("engine: build request %s %s: %w", method, path, err)
	}
	// Mandatory explicit Content-Length: live QWHttpIncrementalParser returns 501 on Transfer-Encoding.
	if bodyBytes != nil {
		req.ContentLength = int64(len(bodyBytes))
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-Qwegn-Client", clientIdentityHeaderVal)
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	if requestID != "" {
		req.Header.Set("X-Request-ID", requestID)
	}
	if sessionID != "" {
		req.Header.Set("X-Session-ID", sessionID)
	}
	return req, nil
}

func (c *Client) doJSON(
	ctx context.Context,
	method, path, sessionID, requestID string,
	payload, out any,
) error {
	return c.doJSONOn(c.httpClient, ctx, method, path, sessionID, requestID, payload, out)
}

// doJSONOn performs a JSON POST/GET on the given HTTP client. Callers pass a dedicated
// client (e.g. the long-budget compactClient) when the endpoint needs a different timeout.
func (c *Client) doJSONOn(
	client *http.Client,
	ctx context.Context,
	method, path, sessionID, requestID string,
	payload, out any,
) error {
	var rawBody []byte
	if payload != nil {
		var err error
		rawBody, err = json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("engine: marshal %s: %w", path, err)
		}
	}

	req, err := c.newRequest(ctx, method, path, sessionID, requestID, rawBody)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("engine: %s %s: %w", method, path, ctx.Err())
		}
		return fmt.Errorf("%w: %w", ErrEngineUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxEngineResponseBytes))
	if err != nil {
		return fmt.Errorf("engine: read %s response: %w", path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return parseAPIError(resp.StatusCode, respBytes)
	}
	if out != nil && len(respBytes) > 0 {
		if err := json.Unmarshal(respBytes, out); err != nil {
			return fmt.Errorf("engine: decode %s response: %w", path, err)
		}
	}
	return nil
}

func parseAPIError(status int, body []byte) error {
	var envelope struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Code    any    `json:"code"`
		} `json:"error"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &envelope)

	msg := strings.TrimSpace(envelope.Error.Message)
	if msg == "" {
		msg = strings.TrimSpace(envelope.Message)
	}
	if msg == "" {
		msg = strings.TrimSpace(string(body))
	}
	if msg == "" {
		msg = http.StatusText(status)
	}

	var codeStr string
	switch v := envelope.Error.Code.(type) {
	case string:
		codeStr = v
	case float64:
		codeStr = fmt.Sprintf("%.0f", v)
	}

	apiErr := &APIError{
		StatusCode: status,
		Code:       codeStr,
		Type:       envelope.Error.Type,
		Message:    msg,
	}
	if status == http.StatusBadRequest && codeStr == "context_length_exceeded" {
		return fmt.Errorf("%w: %w", ErrContextLengthExceeded, apiErr)
	}
	if status >= 500 {
		return fmt.Errorf("%w: %w", ErrEngineUnavailable, apiErr)
	}
	return apiErr
}
