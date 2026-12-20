package engine

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const maxSSELineBytes = 4 * 1024 * 1024

// ToolDef matches OpenAI function tool schema sent in /v1/chat/completions.
type ToolDef struct {
	Type     string       `json:"type"`
	Function ToolFunction `json:"function"`
}

// ToolFunction describes one callable tool in ToolDef.
type ToolFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

// ToolCall represents an assistant-requested tool invocation.
type ToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function ToolCallFunction `json:"function"`
}

// ToolCallFunction carries the tool name and JSON arguments string.
type ToolCallFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ToolCallDelta captures streaming tool_call fragments or single-chunk full calls.
type ToolCallDelta struct {
	Index    int              `json:"index"`
	ID       string           `json:"id,omitempty"`
	Type     string           `json:"type,omitempty"`
	Function ToolCallFunction `json:"function"`
}

// ChatMessage represents a message in /v1/chat/completions (text or multimodal content).
type ChatMessage struct {
	Role             string     `json:"role"`
	Content          any        `json:"content,omitempty"`
	ReasoningContent string     `json:"reasoning_content,omitempty"`
	ToolCalls        []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string     `json:"tool_call_id,omitempty"`
	Name             string     `json:"name,omitempty"`
}

// ChatUsage captures token accounting returned in the final completion chunk.
type ChatUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
	CachedTokens     int `json:"cached_tokens,omitempty"`
	ReasoningTokens  int `json:"reasoning_tokens,omitempty"`
}

// UnmarshalJSON decodes both flat cached_tokens/reasoning_tokens and OpenAI nested *_tokens_details.
func (u *ChatUsage) UnmarshalJSON(data []byte) error {
	type alias ChatUsage
	var aux struct {
		alias
		PromptTokensDetails *struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
		CompletionTokensDetails *struct {
			ReasoningTokens int `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	*u = ChatUsage(aux.alias)
	if u.CachedTokens == 0 && aux.PromptTokensDetails != nil {
		u.CachedTokens = aux.PromptTokensDetails.CachedTokens
	}
	if u.ReasoningTokens == 0 && aux.CompletionTokensDetails != nil {
		u.ReasoningTokens = aux.CompletionTokensDetails.ReasoningTokens
	}
	return nil
}

// ChatRequest matches live QWServerSchema ChatCompletionRequest.
type ChatRequest struct {
	Model             string        `json:"model,omitempty"`
	Messages          []ChatMessage `json:"messages"`
	Tools             []ToolDef     `json:"tools,omitempty"`
	Stream            bool          `json:"stream"`
	MaxTokens         *int          `json:"max_tokens,omitempty"`
	Temperature       *float64      `json:"temperature,omitempty"`
	TopP              *float64      `json:"top_p,omitempty"`
	TopK              *int          `json:"top_k,omitempty"`
	RepetitionPenalty *float64      `json:"repetition_penalty,omitempty"`
	ReasoningEffort   string        `json:"reasoning_effort,omitempty"`
	CachePrompt       bool          `json:"cache_prompt"`
	CacheSalt         string        `json:"cache_salt,omitempty"`
	SessionID         string        `json:"session_id,omitempty"`
	ParallelToolCalls bool          `json:"parallel_tool_calls"`
	RequestID         string        `json:"-"`
}

// ChatChunk represents one decoded SSE delta or terminal usage/finish frame.
type ChatChunk struct {
	TextDelta      string
	ReasoningDelta string
	ToolCallDeltas []ToolCallDelta
	FinishReason   string
	Usage          *ChatUsage
	RequestID      string
	DecisionRoute  string
}

type wireStreamChunk struct {
	ID      string `json:"id"`
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Role             string          `json:"role"`
			Content          string          `json:"content"`
			ReasoningContent string          `json:"reasoning_content"`
			ToolCalls        []ToolCallDelta `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *ChatUsage `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    any    `json:"code"`
	} `json:"error"`
}

type wireNonStreamResponse struct {
	ID      string `json:"id"`
	Choices []struct {
		Message struct {
			Content          string     `json:"content"`
			ReasoningContent string     `json:"reasoning_content"`
			ToolCalls        []ToolCall `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *ChatUsage `json:"usage"`
}

// StreamChat posts /v1/chat/completions (explicit Content-Length) and invokes onChunk for each SSE frame.
func (c *Client) StreamChat(ctx context.Context, req ChatRequest, onChunk func(ChatChunk) error) error {
	wireReq := req
	// Omit "inherit" reasoning_effort on the wire per live chat-presets.js:672 and Spec 02 §4.1.
	if strings.EqualFold(strings.TrimSpace(wireReq.ReasoningEffort), "inherit") {
		wireReq.ReasoningEffort = ""
	}

	rawBody, err := json.Marshal(wireReq)
	if err != nil {
		return fmt.Errorf("engine: marshal chat request: %w", err)
	}
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/v1/chat/completions", wireReq.SessionID, wireReq.RequestID, rawBody)
	if err != nil {
		return err
	}
	if wireReq.Stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	}

	resp, err := c.streamClient.Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("engine: stream chat: %w", ctx.Err())
		}
		return fmt.Errorf("%w: %w", ErrEngineUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxEngineResponseBytes))
		return parseAPIError(resp.StatusCode, errBody)
	}

	reqID := resp.Header.Get("x-request-id")
	route := resp.Header.Get("x-qwegn-decision-route")
	if !wireReq.Stream {
		return decodeNonStreamChat(resp.Body, reqID, route, onChunk)
	}
	return readChatSSE(resp.Body, reqID, route, onChunk)
}

func decodeNonStreamChat(r io.Reader, reqID, route string, onChunk func(ChatChunk) error) error {
	data, err := io.ReadAll(io.LimitReader(r, maxEngineResponseBytes))
	if err != nil {
		return fmt.Errorf("engine: read chat response: %w", err)
	}
	var resp wireNonStreamResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return fmt.Errorf("engine: decode chat response: %w", err)
	}
	chunk := ChatChunk{
		Usage:         resp.Usage,
		RequestID:     reqID,
		DecisionRoute: route,
	}
	if len(resp.Choices) > 0 {
		ch := resp.Choices[0]
		chunk.TextDelta = ch.Message.Content
		chunk.ReasoningDelta = ch.Message.ReasoningContent
		chunk.FinishReason = ch.FinishReason
		for i, tc := range ch.Message.ToolCalls {
			chunk.ToolCallDeltas = append(chunk.ToolCallDeltas, ToolCallDelta{
				Index:    i,
				ID:       tc.ID,
				Type:     tc.Type,
				Function: tc.Function,
			})
		}
	}
	if onChunk != nil {
		return onChunk(chunk)
	}
	return nil
}

func readChatSSE(r io.Reader, reqID, route string, onChunk func(ChatChunk) error) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), maxSSELineBytes)

	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		data, ok := strings.CutPrefix(line, "data:")
		if !ok {
			continue
		}
		payload := strings.TrimSpace(data)
		if payload == "" {
			continue
		}
		if payload == "[DONE]" {
			return nil
		}
		if err := handleSSEPayload(payload, reqID, route, onChunk); err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("engine: read chat sse: %w", err)
	}
	return nil
}

func handleSSEPayload(payload, reqID, route string, onChunk func(ChatChunk) error) error {
	var wire wireStreamChunk
	if err := json.Unmarshal([]byte(payload), &wire); err != nil {
		return fmt.Errorf("engine: decode sse chunk: %w", err)
	}
	if wire.Error != nil {
		return parseAPIError(http.StatusInternalServerError, []byte(payload))
	}
	chunk := ChatChunk{
		Usage:         wire.Usage,
		RequestID:     reqID,
		DecisionRoute: route,
	}
	if len(wire.Choices) > 0 {
		c0 := wire.Choices[0]
		chunk.TextDelta = c0.Delta.Content
		chunk.ReasoningDelta = c0.Delta.ReasoningContent
		chunk.ToolCallDeltas = c0.Delta.ToolCalls
		if c0.FinishReason != nil {
			chunk.FinishReason = *c0.FinishReason
		}
	}
	if onChunk != nil {
		return onChunk(chunk)
	}
	return nil
}
