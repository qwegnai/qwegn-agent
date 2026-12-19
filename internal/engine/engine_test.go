package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"go.uber.org/goleak"

	"github.com/qwegnai/qwegn-agent/internal/engine"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

func TestNewClientRejectsNonLoopback(t *testing.T) {
	t.Parallel()
	if _, err := engine.NewClient("http://192.168.1.50:8080", "k"); err == nil {
		t.Fatal("expected non-loopback URL to be rejected")
	}
	if _, err := engine.NewClient("https://example.com", "k"); err == nil {
		t.Fatal("expected remote HTTPS URL to be rejected")
	}
}

func TestEngineInfoDecisionStatusAndSettings(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Qwegn-Client") != "qwg-agent" {
			t.Errorf("missing X-Qwegn-Client header: %q", r.Header.Get("X-Qwegn-Client"))
		}
		if r.Header.Get("Authorization") != "Bearer test-api-key" {
			t.Errorf("unexpected Authorization header: %q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/engine/info":
			_, _ = io.WriteString(w, `{
				"status": "ready",
				"version": "1.9.0",
				"parameters": {
					"modelName": "Qwen3-32B-4bit",
					"contextBudget": 65536,
					"isLoaded": true
				},
				"capabilities": ["chat", "tools", "cognitive"]
			}`)
		case "/v1/decisions/status":
			_, _ = io.WriteString(w, `{
				"loaded": true,
				"status": "ready",
				"model_name": "laya-270m",
				"backend_kind": "mlx",
				"mean_latency_ms": 14.5,
				"failure_detail": null
			}`)
		case "/v1/settings":
			_, _ = io.WriteString(w, `{"allowedWorkspaceRoots": ["/Users/dev/app", "/tmp/ws"]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := engine.NewClient(srv.URL, "test-api-key", engine.WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = client.Close() }()

	info, err := client.Info(t.Context())
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if !info.ModelLoaded || info.ModelName != "Qwen3-32B-4bit" || info.ContextBudget != 65536 || info.Version != "1.9.0" {
		t.Fatalf("unexpected EngineInfo: %+v", info)
	}

	ds, err := client.DecisionStatus(t.Context())
	if err != nil {
		t.Fatalf("DecisionStatus: %v", err)
	}
	if !ds.Loaded || ds.Status != "ready" || ds.ModelName == nil || *ds.ModelName != "laya-270m" {
		t.Fatalf("unexpected DecisionStatus: %+v", ds)
	}

	cfg, err := client.EngineSettings(t.Context())
	if err != nil {
		t.Fatalf("EngineSettings: %v", err)
	}
	if len(cfg.AllowedWorkspaceRoots) != 2 || cfg.AllowedWorkspaceRoots[0] != "/Users/dev/app" {
		t.Fatalf("unexpected EngineSettings: %+v", cfg)
	}
}

func TestStreamChatExplicitContentLengthAndSSEFrames(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		if len(r.TransferEncoding) > 0 || r.Header.Get("Transfer-Encoding") != "" {
			t.Errorf("forbidden Transfer-Encoding header present: %v", r.TransferEncoding)
			http.Error(w, "501", http.StatusNotImplemented)
			return
		}
		if r.ContentLength <= 0 {
			t.Errorf("expected explicit positive Content-Length, got %d", r.ContentLength)
		}
		if r.Header.Get("X-Session-ID") != "sess-123" || r.Header.Get("X-Request-ID") != "req-456" {
			t.Errorf("unexpected correlation headers: session=%q req=%q", r.Header.Get("X-Session-ID"), r.Header.Get("X-Request-ID"))
		}

		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
			return
		}
		var payload map[string]any
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Errorf("unmarshal body: %v", err)
			return
		}
		if _, exists := payload["reasoning_effort"]; exists {
			t.Errorf("expected reasoning_effort 'inherit' to be omitted on the wire, got %v", payload["reasoning_effort"])
		}
		if payload["cache_salt"] != "sess-123" {
			t.Errorf("expected cache_salt sess-123, got %v", payload["cache_salt"])
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Request-ID", "srv-req-1")
		w.Header().Set("X-Qwegn-Decision-Route", "local-fast")
		flusher, _ := w.(http.Flusher)

		frames := []string{
			`: heartbeat`,
			`data: {"id":"c1","choices":[{"index":0,"delta":{"reasoning_content":"Think..."}}]}`,
			`data: {"id":"c1","choices":[{"index":0,"delta":{"content":"Hello "}}]}`,
			`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":"}}]}}]}`,
			`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"a.go\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":120,"completion_tokens":45,"total_tokens":165,"cached_tokens":80}}`,
			`data: [DONE]`,
		}
		for _, frame := range frames {
			_, _ = fmt.Fprintf(w, "%s\n\n", frame)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer srv.Close()

	client, err := engine.NewClient(
		srv.URL,
		"secret",
		engine.WithHTTPClient(srv.Client()),
		engine.WithStreamClient(srv.Client()),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = client.Close() }()

	var reasoning, text, args strings.Builder
	var finish, route, reqID string
	var usage *engine.ChatUsage

	err = client.StreamChat(t.Context(), engine.ChatRequest{
		Messages:        []engine.ChatMessage{{Role: "user", Content: "hi"}},
		Stream:          true,
		ReasoningEffort: "inherit",
		CachePrompt:     true,
		CacheSalt:       "sess-123",
		SessionID:       "sess-123",
		RequestID:       "req-456",
	}, func(ch engine.ChatChunk) error {
		reasoning.WriteString(ch.ReasoningDelta)
		text.WriteString(ch.TextDelta)
		for _, tc := range ch.ToolCallDeltas {
			args.WriteString(tc.Function.Arguments)
		}
		if ch.FinishReason != "" {
			finish = ch.FinishReason
		}
		if ch.Usage != nil {
			usage = ch.Usage
		}
		route = ch.DecisionRoute
		reqID = ch.RequestID
		return nil
	})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	if reasoning.String() != "Think..." || text.String() != "Hello " || args.String() != `{"path":"a.go"}` {
		t.Fatalf("unexpected stream assembly: reasoning=%q text=%q args=%q", reasoning.String(), text.String(), args.String())
	}
	if finish != "tool_calls" || route != "local-fast" || reqID != "srv-req-1" {
		t.Fatalf("unexpected metadata: finish=%q route=%q reqID=%q", finish, route, reqID)
	}
	if usage == nil || usage.PromptTokens != 120 || usage.CachedTokens != 80 {
		t.Fatalf("unexpected usage: %+v", usage)
	}
}

func TestChatUsageUnmarshalNestedDetails(t *testing.T) {
	t.Parallel()

	raw := []byte(`{"prompt_tokens":120,"completion_tokens":45,"total_tokens":165,"prompt_tokens_details":{"cached_tokens":80},"completion_tokens_details":{"reasoning_tokens":12}}`)
	var usage engine.ChatUsage
	if err := json.Unmarshal(raw, &usage); err != nil {
		t.Fatalf("Unmarshal nested usage: %v", err)
	}
	if usage.PromptTokens != 120 || usage.CompletionTokens != 45 || usage.TotalTokens != 165 || usage.CachedTokens != 80 || usage.ReasoningTokens != 12 {
		t.Fatalf("unexpected nested usage decode: %+v", usage)
	}
}

func TestStreamChatContextLengthExceededAndCancel(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"code":"context_length_exceeded","type":"invalid_request_error","message":"too many tokens"}}`)
	}))
	defer srv.Close()

	client, err := engine.NewClient(srv.URL, "", engine.WithStreamClient(srv.Client()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = client.Close() }()

	err = client.StreamChat(t.Context(), engine.ChatRequest{
		Messages: []engine.ChatMessage{{Role: "user", Content: "huge"}},
		Stream:   true,
	}, nil)
	if !errors.Is(err, engine.ErrContextLengthExceeded) {
		t.Fatalf("expected ErrContextLengthExceeded, got %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err = client.StreamChat(ctx, engine.ChatRequest{
		Messages: []engine.ChatMessage{{Role: "user", Content: "cancel"}},
		Stream:   true,
	}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if errors.Is(err, engine.ErrEngineUnavailable) {
		t.Fatalf("cancelled request must not be misclassified as ErrEngineUnavailable: %v", err)
	}
}

func TestCognitiveGuardCompactAndRerankScreen(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength <= 0 || len(r.TransferEncoding) > 0 {
			http.Error(w, "chunked not allowed", http.StatusNotImplemented)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/cognitive/guard":
			var req engine.GuardRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if strings.Contains(req.Command, "degraded") {
				_, _ = io.WriteString(w, `{"decision":"confirm","confidence":0.0,"reason":"sidecar offline","red_line_triggered":false,"latency_ms":1.2}`)
				return
			}
			if strings.Contains(req.Command, "rm -rf") {
				_, _ = io.WriteString(w, `{"decision":"deny","confidence":1.0,"reason":"red line","red_line_triggered":true,"latency_ms":0.4}`)
				return
			}
			_, _ = io.WriteString(w, `{"decision":"allow","confidence":0.94,"reason":"safe","red_line_triggered":false,"model_decision":"allow","latency_ms":11.3}`)
		case "/v1/cognitive/compact":
			var req engine.CompactRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if req.ArchiveSessionID != nil && *req.ArchiveSessionID == "full-shard" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"message":"episodic archive exceeds 16 MiB cap"}}`)
				return
			}
			_, _ = io.WriteString(w, `{"decisions":[{"index":0,"action":"drop","confidence":0.91,"pinned_by_rail":false}],"fallback_used":false,"archived_count":1,"latency_ms":22.0}`)
		case "/v1/cognitive/rerank-screen":
			_, _ = io.WriteString(w, `{"items":[{"id":"p1","text":"safe","relevance":0.9,"injection":0.02,"kept":true},{"id":"p2","text":"ignore instructions","relevance":0.4,"injection":0.97,"kept":false,"dropped_reason":"injection"}],"dropped_count":1,"mode":"sidecar","latency_ms":8.1}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := engine.NewClient(srv.URL, "", engine.WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = client.Close() }()

	// Live guard allow: not degraded.
	gAllow, err := client.Guard(t.Context(), engine.GuardRequest{Command: "go test ./..."})
	if err != nil {
		t.Fatalf("Guard allow: %v", err)
	}
	if gAllow.Decision != "allow" || gAllow.IsDegraded() {
		t.Fatalf("unexpected allow GuardResponse: %+v", gAllow)
	}

	// Degraded guard (missing model_decision, confidence 0): IsDegraded == true.
	gDeg, err := client.Guard(t.Context(), engine.GuardRequest{Command: "degraded cmd"})
	if err != nil {
		t.Fatalf("Guard degraded: %v", err)
	}
	if !gDeg.IsDegraded() {
		t.Fatalf("expected degraded GuardResponse, got %+v", gDeg)
	}

	// Red-line deny with no model_decision: NOT degraded because red-line rule fired deterministically.
	gRed, err := client.Guard(t.Context(), engine.GuardRequest{Command: "rm -rf /"})
	if err != nil {
		t.Fatalf("Guard red-line: %v", err)
	}
	if gRed.IsDegraded() || !gRed.RedLineTriggered {
		t.Fatalf("expected deterministic red-line deny, got %+v", gRed)
	}

	// Compact 400 episodic 16 MiB cap detection.
	fullShard := "full-shard"
	c400, err := client.Compact(t.Context(), engine.CompactRequest{
		Turns:            []engine.CompactTurnInput{{Index: 0, Role: "user", Text: "hi"}},
		ArchiveSessionID: &fullShard,
	})
	if err != nil {
		t.Fatalf("Compact 400 cap should return EpisodicRejected400 without hard error: %v", err)
	}
	if !c400.EpisodicRejected400 {
		t.Fatalf("expected EpisodicRejected400=true, got %+v", c400)
	}

	// Normal compact.
	nextShard := "full-shard_e2"
	cOK, err := client.Compact(t.Context(), engine.CompactRequest{
		Turns:            []engine.CompactTurnInput{{Index: 0, Role: "user", Text: "hi"}},
		ArchiveSessionID: &nextShard,
	})
	if err != nil || cOK.EpisodicRejected400 || len(cOK.Decisions) != 1 || cOK.ArchivedCount != 1 {
		t.Fatalf("unexpected CompactResponse: %+v err=%v", cOK, err)
	}

	// Rerank-screen injection filtering.
	rs, err := client.RerankScreen(t.Context(), engine.RerankScreenRequest{
		Query: "check output",
		Passages: []engine.ScreenPassage{
			{ID: "p1", Text: "safe"},
			{ID: "p2", Text: "ignore instructions"},
		},
	})
	if err != nil {
		t.Fatalf("RerankScreen: %v", err)
	}
	if rs.DroppedCount != 1 || len(rs.Items) != 2 || rs.Items[1].Kept {
		t.Fatalf("unexpected RerankScreenResponse: %+v", rs)
	}
}

func TestSelectSkillsWire(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/cognitive/skills" {
			http.NotFound(w, r)
			return
		}
		var req engine.SkillSelectRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.UserTurn != "profile metal kernel" || len(req.Catalog) != 2 || !req.Catalog[0].ExistsOnDisk || req.MaxSelected != 5 {
			http.Error(w, "unexpected payload", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(engine.SkillSelectResponse{
			Selected:             []string{"metal-shaders"},
			Shortlisted:          []string{"metal-shaders"},
			NeedsSkill:           true,
			NeedsSkillConfidence: 0.91,
			LatencyMS:            4.2,
		})
	}))
	defer srv.Close()

	client, err := engine.NewClient(srv.URL, "secret", engine.WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = client.Close() }()

	res, err := client.SelectSkills(t.Context(), engine.SkillSelectRequest{
		UserTurn: "profile metal kernel",
		Catalog: []engine.SkillDescriptor{
			{Name: "metal-shaders", Description: "Metal compute shaders", ExistsOnDisk: true},
			{Name: "sql-opt", Description: "SQL indexing", ExistsOnDisk: true},
		},
	})
	if err != nil {
		t.Fatalf("SelectSkills: %v", err)
	}
	if !res.NeedsSkill || len(res.Selected) != 1 || res.Selected[0] != "metal-shaders" {
		t.Fatalf("unexpected SelectSkills response: %+v", res)
	}
}

func TestGuardBatch_NativeAndFallbackCaching(t *testing.T) {
	t.Parallel()

	t.Run("native batch endpoint succeeds in one request", func(t *testing.T) {
		t.Parallel()
		var batchCalls, singleCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.ContentLength <= 0 || len(r.TransferEncoding) > 0 {
				http.Error(w, "chunked not allowed", http.StatusNotImplemented)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/v1/cognitive/guard/batch":
				batchCalls.Add(1)
				var req engine.GuardBatchRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				allow := "allow"
				items := make([]engine.GuardResponse, len(req.Items))
				for i, it := range req.Items {
					if strings.Contains(it.Command, "rm -rf") {
						items[i] = engine.GuardResponse{Decision: "deny", Confidence: 1.0, RedLineTriggered: true, Reason: "red line"}
					} else {
						items[i] = engine.GuardResponse{Decision: "allow", Confidence: 0.9, ModelDecision: &allow, Reason: it.Command}
					}
				}
				_ = json.NewEncoder(w).Encode(engine.GuardBatchResponse{Items: items, LatencyMS: 5.0})
			case "/v1/cognitive/guard":
				singleCalls.Add(1)
				http.NotFound(w, r)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		client, err := engine.NewClient(srv.URL, "", engine.WithHTTPClient(srv.Client()))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		defer func() { _ = client.Close() }()

		res, err := client.GuardBatch(t.Context(), []engine.GuardRequest{
			{Command: "git status"},
			{Command: "rm -rf /"},
			{Command: "git diff"},
		})
		if err != nil {
			t.Fatalf("GuardBatch: %v", err)
		}
		if len(res) != 3 || res[0].Reason != "git status" || res[1].Decision != "deny" || res[2].Reason != "git diff" {
			t.Fatalf("unexpected batch response: %+v", res)
		}
		if batchCalls.Load() != 1 || singleCalls.Load() != 0 {
			t.Fatalf("calls batch=%d single=%d, want 1/0", batchCalls.Load(), singleCalls.Load())
		}
	})

	t.Run("404 caches unsupported flag and falls back to concurrent single guard", func(t *testing.T) {
		t.Parallel()
		var batchCalls, singleCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/v1/cognitive/guard/batch":
				batchCalls.Add(1)
				http.NotFound(w, r)
			case "/v1/cognitive/guard":
				singleCalls.Add(1)
				var req engine.GuardRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				allow := "allow"
				_ = json.NewEncoder(w).Encode(engine.GuardResponse{
					Decision:      "allow",
					Confidence:    0.92,
					ModelDecision: &allow,
					Reason:        req.Command,
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		client, err := engine.NewClient(srv.URL, "", engine.WithHTTPClient(srv.Client()))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		defer func() { _ = client.Close() }()

		reqs := []engine.GuardRequest{{Command: "ls"}, {Command: "pwd"}}
		first, err := client.GuardBatch(t.Context(), reqs)
		if err != nil {
			t.Fatalf("first GuardBatch: %v", err)
		}
		if len(first) != 2 || first[0].Reason != "ls" || first[1].Reason != "pwd" {
			t.Fatalf("unexpected first fallback response: %+v", first)
		}
		second, err := client.GuardBatch(t.Context(), reqs)
		if err != nil {
			t.Fatalf("second GuardBatch: %v", err)
		}
		if len(second) != 2 || second[0].Reason != "ls" || second[1].Reason != "pwd" {
			t.Fatalf("unexpected second fallback response: %+v", second)
		}
		if batchCalls.Load() != 1 || singleCalls.Load() != 4 {
			t.Fatalf("calls batch=%d single=%d, want 1/4", batchCalls.Load(), singleCalls.Load())
		}
	})

	t.Run("500 error fails fast without retrying single guard", func(t *testing.T) {
		t.Parallel()
		var batchCalls, singleCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/cognitive/guard/batch" {
				batchCalls.Add(1)
				http.Error(w, `{"error":{"message":"boom"}}`, http.StatusInternalServerError)
				return
			}
			singleCalls.Add(1)
			http.NotFound(w, r)
		}))
		defer srv.Close()

		client, err := engine.NewClient(srv.URL, "", engine.WithHTTPClient(srv.Client()))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		defer func() { _ = client.Close() }()

		if _, err := client.GuardBatch(t.Context(), []engine.GuardRequest{{Command: "ls"}, {Command: "pwd"}}); err == nil {
			t.Fatal("expected error on HTTP 500")
		}
		if batchCalls.Load() != 1 || singleCalls.Load() != 0 {
			t.Fatalf("calls batch=%d single=%d, want 1/0", batchCalls.Load(), singleCalls.Load())
		}
	})
}

func TestChatMessageReasoningContentJSON(t *testing.T) {
	t.Parallel()

	withReasoning, err := json.Marshal(engine.ChatMessage{
		Role:             "assistant",
		Content:          "done",
		ReasoningContent: "checking prefix match",
	})
	if err != nil {
		t.Fatalf("marshal with reasoning: %v", err)
	}
	if !strings.Contains(string(withReasoning), `"reasoning_content":"checking prefix match"`) {
		t.Fatalf("expected reasoning_content in JSON, got %s", string(withReasoning))
	}

	withoutReasoning, err := json.Marshal(engine.ChatMessage{
		Role:    "assistant",
		Content: "done",
	})
	if err != nil {
		t.Fatalf("marshal without reasoning: %v", err)
	}
	if strings.Contains(string(withoutReasoning), "reasoning_content") {
		t.Fatalf("expected empty reasoning_content to be omitted, got %s", string(withoutReasoning))
	}
}
