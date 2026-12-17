package engine

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"
)

const defaultSkillSelectTimeout = 3 * time.Second

// GuardRequest matches live QWHttpServer+Cognitive.swift POST /v1/cognitive/guard.
type GuardRequest struct {
	Command       string   `json:"command"`
	ActingRail    float64  `json:"acting_rail,omitempty"`
	ExtraRedLines []string `json:"extra_red_lines,omitempty"`
}

// GuardResponse mirrors live QWGuardResult wire JSON (no fallback_used key today; tolerated if added).
type GuardResponse struct {
	Decision         string  `json:"decision"`
	Confidence       float64 `json:"confidence"`
	Reason           string  `json:"reason"`
	RedLineTriggered bool    `json:"red_line_triggered"`
	ModelDecision    *string `json:"model_decision,omitempty"`
	FallbackUsed     *bool   `json:"fallback_used,omitempty"`
	LatencyMS        float64 `json:"latency_ms"`
}

// IsDegraded reports whether the guard response ran without a live decision sidecar.
func (r GuardResponse) IsDegraded() bool {
	if r.FallbackUsed != nil && *r.FallbackUsed {
		return true
	}
	return !r.RedLineTriggered && (r.ModelDecision == nil || r.Confidence == 0.0)
}

// CompactTurnInput matches live QWCompactionTurnInput.
type CompactTurnInput struct {
	Index  int    `json:"index"`
	Role   string `json:"role"`
	Text   string `json:"text"`
	Pinned bool   `json:"pinned"`
}

// CompactRequest matches live QWCognitiveCompactHTTPRequest.
type CompactRequest struct {
	Turns              []CompactTurnInput `json:"turns"`
	KeepTailCount      int                `json:"keep_tail_count"`
	DropConfidenceRail float64            `json:"drop_confidence_rail"`
	ArchiveSessionID   *string            `json:"archive_session_id,omitempty"`
}

// CompactDecision matches live QWCompactionDecision.
type CompactDecision struct {
	Index        int     `json:"index"`
	Action       string  `json:"action"`
	Confidence   float64 `json:"confidence"`
	PinnedByRail bool    `json:"pinned_by_rail"`
}

// CompactResponse matches live QWCognitiveCompactHTTPResponse.
type CompactResponse struct {
	Decisions           []CompactDecision `json:"decisions"`
	FallbackUsed        bool              `json:"fallback_used"`
	ArchivedCount       int               `json:"archived_count"`
	LatencyMS           float64           `json:"latency_ms"`
	EpisodicRejected400 bool              `json:"-"`
}

// ScreenPassage matches live QWRerankPassageInput.
type ScreenPassage struct {
	ID       string            `json:"id"`
	Text     string            `json:"text"`
	Metadata map[string]string `json:"metadata,omitempty"`
}

// RerankScreenRequest matches live QWCognitiveRerankScreenHTTPRequest.
type RerankScreenRequest struct {
	Query              string          `json:"query"`
	Passages           []ScreenPassage `json:"passages"`
	RelevanceThreshold float64         `json:"relevance_threshold"`
	InjectionThreshold float64         `json:"injection_threshold"`
	TopK               int             `json:"top_k"`
}

// RerankScreenItem matches live QWRerankScreenItem.
type RerankScreenItem struct {
	ID            string  `json:"id"`
	Text          string  `json:"text"`
	Relevance     float64 `json:"relevance"`
	Injection     float64 `json:"injection"`
	Kept          bool    `json:"kept"`
	DroppedReason *string `json:"dropped_reason,omitempty"`
}

// RerankScreenResponse matches live QWRerankScreenResult.
type RerankScreenResponse struct {
	Items        []RerankScreenItem `json:"items"`
	DroppedCount int                `json:"dropped_count"`
	Mode         string             `json:"mode"`
	LatencyMS    float64            `json:"latency_ms"`
}

// Guard posts POST /v1/cognitive/guard with a bounded 5s timeout if ctx has no tighter deadline.
func (c *Client) Guard(ctx context.Context, req GuardRequest) (GuardResponse, error) {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultGuardTimeout)
		defer cancel()
	}
	if req.ActingRail <= 0 {
		req.ActingRail = 0.70
	}
	var out GuardResponse
	if err := c.doJSON(ctx, http.MethodPost, "/v1/cognitive/guard", "", "", req, &out); err != nil {
		return GuardResponse{}, err
	}
	return out, nil
}

// Compact posts POST /v1/cognitive/compact and detects HTTP 400 episodic 16 MiB cap rejections.
func (c *Client) Compact(ctx context.Context, req CompactRequest) (CompactResponse, error) {
	var out CompactResponse
	err := c.doJSON(ctx, http.MethodPost, "/v1/cognitive/compact", "", "", req, &out)
	if err != nil {
		if apiErr, ok := errors.AsType[*APIError](err); ok &&
			apiErr.StatusCode == http.StatusBadRequest &&
			strings.Contains(strings.ToLower(apiErr.Message), "episodic archive exceeds") {
			return CompactResponse{EpisodicRejected400: true}, nil
		}
		return CompactResponse{}, err
	}
	return out, nil
}

// RerankScreen posts POST /v1/cognitive/rerank-screen for prompt-injection filtering.
func (c *Client) RerankScreen(ctx context.Context, req RerankScreenRequest) (RerankScreenResponse, error) {
	if req.InjectionThreshold <= 0 {
		req.InjectionThreshold = 0.50
	}
	if req.TopK <= 0 {
		req.TopK = len(req.Passages)
	}
	if req.TopK <= 0 {
		req.TopK = 8
	}
	var out RerankScreenResponse
	if err := c.doJSON(ctx, http.MethodPost, "/v1/cognitive/rerank-screen", "", "", req, &out); err != nil {
		return RerankScreenResponse{}, err
	}
	return out, nil
}

// SkillDescriptor matches live QWSkillDescriptor in QWHttpServer+Cognitive.swift.
type SkillDescriptor struct {
	Name         string `json:"name"`
	Description  string `json:"description"`
	Path         string `json:"path,omitempty"`
	ExistsOnDisk bool   `json:"exists_on_disk"`
}

// SkillSelectRequest matches live QWCognitiveSkillsHTTPRequest on POST /v1/cognitive/skills.
type SkillSelectRequest struct {
	UserTurn           string            `json:"user_turn"`
	Catalog            []SkillDescriptor `json:"catalog"`
	ShortlistThreshold float64           `json:"shortlist_threshold,omitempty"`
	VerifyThreshold    float64           `json:"verify_threshold,omitempty"`
	MaxSelected        int               `json:"max_selected,omitempty"`
}

// SkillSelectResponse matches live QWSkillSelectionResult from POST /v1/cognitive/skills.
type SkillSelectResponse struct {
	Selected             []string `json:"selected"`
	Shortlisted          []string `json:"shortlisted"`
	NeedsSkill           bool     `json:"needs_skill"`
	NeedsSkillConfidence float64  `json:"needs_skill_confidence"`
	LatencyMS            float64  `json:"latency_ms"`
}

// SelectSkills posts POST /v1/cognitive/skills to shortlist relevant skills via the Qwegn Decision Sidecar.
func (c *Client) SelectSkills(ctx context.Context, req SkillSelectRequest) (SkillSelectResponse, error) {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultSkillSelectTimeout)
		defer cancel()
	}
	if req.MaxSelected <= 0 {
		req.MaxSelected = 5
	}
	var out SkillSelectResponse
	if err := c.doJSON(ctx, http.MethodPost, "/v1/cognitive/skills", "", "", req, &out); err != nil {
		return SkillSelectResponse{}, err
	}
	return out, nil
}
