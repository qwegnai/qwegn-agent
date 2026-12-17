package engine

import (
	"context"
	"net/http"
	"time"
	"unicode/utf8"
)

const (
	defaultSuperviseTimeout = 4 * time.Second
	maxSuperviseTailBytes   = 4096
)

// SuperviseRequest matches live QWSuperviseInput on POST /v1/cognitive/supervise.
type SuperviseRequest struct {
	TaskID             string  `json:"task_id"`
	ExitCode           *int    `json:"exit_code,omitempty"`
	SecondsSinceOutput float64 `json:"seconds_since_output"`
	TailOutput         string  `json:"tail_output"`
	ConsecutiveAlerts  int     `json:"consecutive_alerts"`
}

// SuperviseResponse matches live QWSuperviseResult from POST /v1/cognitive/supervise.
type SuperviseResponse struct {
	Verdict               string  `json:"verdict"`
	Confidence            float64 `json:"confidence"`
	Reason                string  `json:"reason"`
	NextConsecutiveAlerts int     `json:"next_consecutive_alerts"`
	FactOverride          bool    `json:"fact_override"`
	LatencyMS             float64 `json:"latency_ms"`
	IsLooping             *bool   `json:"is_looping,omitempty"`
	GoalDrift             *bool   `json:"goal_drift,omitempty"`
}

// Supervise posts POST /v1/cognitive/supervise to check autonomous execution progress via the Decision Sidecar.
func (c *Client) Supervise(ctx context.Context, req SuperviseRequest) (SuperviseResponse, error) {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultSuperviseTimeout)
		defer cancel()
	}
	req.TailOutput = clampTailUTF8(req.TailOutput, maxSuperviseTailBytes)
	var out SuperviseResponse
	if err := c.doJSON(ctx, http.MethodPost, "/v1/cognitive/supervise", "", "", req, &out); err != nil {
		return SuperviseResponse{}, err
	}
	return out, nil
}

func clampTailUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}
