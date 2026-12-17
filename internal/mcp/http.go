package mcp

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
	defaultMCPTimeout      = 30 * time.Second
	maxMCPResponseBytes    = 16 * 1024 * 1024
	mcpClientIdentityValue = "qwg-agent"
)

// HTTPTransport implements a strictly stateless POST /mcp JSON-RPC 2.0 client (405-safe: never GET/DELETE).
type HTTPTransport struct {
	endpointURL string
	apiKey      string
	httpClient  *http.Client
	nextID      atomic.Int64
}

// Option customizes HTTPTransport creation.
type Option func(*HTTPTransport) error

// WithHTTPClient overrides the underlying HTTP client (primarily for tests).
func WithHTTPClient(hc *http.Client) Option {
	return func(t *HTTPTransport) error {
		if hc == nil {
			return errors.New("mcp: http client must not be nil")
		}
		t.httpClient = hc
		return nil
	}
}

// NewHTTPTransport creates a loopback-locked stateless POST /mcp transport.
func NewHTTPTransport(endpointURL, apiKey string, opts ...Option) (*HTTPTransport, error) {
	u, err := config.ValidateLoopbackURL(endpointURL)
	if err != nil {
		return nil, fmt.Errorf("mcp: %w", err)
	}
	var transport *http.Transport
	if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = dt.Clone()
	} else {
		transport = &http.Transport{}
	}
	t := &HTTPTransport{
		endpointURL: u.String(),
		apiKey:      strings.TrimSpace(apiKey),
		httpClient:  &http.Client{Timeout: defaultMCPTimeout, Transport: transport},
	}
	for _, opt := range opts {
		if err := opt(t); err != nil {
			return nil, err
		}
	}
	return t, nil
}

type jsonRPCRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      *int64 `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// Call sends one JSON-RPC 2.0 request or notification over HTTP POST with explicit Content-Length.
func (t *HTTPTransport) Call(ctx context.Context, sessionID, requestID, method string, params any) (json.RawMessage, error) {
	isNotification := strings.HasPrefix(method, "notifications/")
	httpReq, err := t.buildRPCRequest(ctx, sessionID, requestID, method, params, isNotification)
	if err != nil {
		return nil, err
	}

	resp, err := t.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("mcp: post %s: %w", method, err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxMCPResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("mcp: read %s response: %w", method, err)
	}
	return decodeRPCResponse(method, isNotification, resp.StatusCode, respBody)
}

func (t *HTTPTransport) buildRPCRequest(
	ctx context.Context,
	sessionID, requestID, method string,
	params any,
	isNotification bool,
) (*http.Request, error) {
	rpcReq := jsonRPCRequest{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	}
	if !isNotification {
		id := t.nextID.Add(1)
		rpcReq.ID = &id
	}

	rawBody, err := json.Marshal(rpcReq)
	if err != nil {
		return nil, fmt.Errorf("mcp: marshal %s: %w", method, err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, t.endpointURL, bytes.NewReader(rawBody))
	if err != nil {
		return nil, fmt.Errorf("mcp: build request %s: %w", method, err)
	}
	// Mandatory explicit Content-Length: QWHttpIncrementalParser returns 501 on Transfer-Encoding.
	httpReq.ContentLength = int64(len(rawBody))
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("X-Qwegn-Client", mcpClientIdentityValue)
	if t.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+t.apiKey)
	}
	if requestID != "" {
		httpReq.Header.Set("X-Request-ID", requestID)
	}
	if sessionID != "" {
		httpReq.Header.Set("X-Session-ID", sessionID)
	}
	return httpReq, nil
}

func decodeRPCResponse(method string, isNotification bool, statusCode int, respBody []byte) (json.RawMessage, error) {
	if isNotification && statusCode == http.StatusAccepted {
		return nil, nil
	}
	if statusCode < 200 || statusCode >= 300 {
		return nil, fmt.Errorf("mcp: http %d for %s: %s", statusCode, method, strings.TrimSpace(string(respBody)))
	}
	if len(bytes.TrimSpace(respBody)) == 0 {
		return nil, nil
	}

	var rpcResp jsonRPCResponse
	if err := json.Unmarshal(respBody, &rpcResp); err != nil {
		return nil, fmt.Errorf("mcp: decode json-rpc %s: %w", method, err)
	}
	if rpcResp.Error != nil {
		return nil, fmt.Errorf("mcp: json-rpc error %d (%s): %s", rpcResp.Error.Code, method, rpcResp.Error.Message)
	}
	return rpcResp.Result, nil
}

// Close implements Transport. Stateless HTTP transport holds no server session to DELETE (405-safe).
func (t *HTTPTransport) Close() error {
	if t.httpClient != nil {
		t.httpClient.CloseIdleConnections()
	}
	return nil
}
