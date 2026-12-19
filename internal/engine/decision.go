package engine

import (
	"context"
	"net/http"
	"time"
)

const defaultDecisionTimeout = 5 * time.Second

// DecisionQuestion matches QWDecisionHTTPQuestion on POST /v1/decisions.
type DecisionQuestion struct {
	Name         string   `json:"name"`
	Kind         string   `json:"kind"`
	Instructions string   `json:"instructions,omitempty"`
	Options      []string `json:"options,omitempty"`
}

// DecisionRequest matches QWDecisionHTTPRequest on POST /v1/decisions.
type DecisionRequest struct {
	State     any                `json:"state"`
	Questions []DecisionQuestion `json:"questions"`
}

// DecisionAnswer matches QWDecisionAnswer in QWDecisionHTTPResponse.
type DecisionAnswer struct {
	Name       string  `json:"name"`
	Kind       string  `json:"kind"`
	Choice     *string `json:"choice,omitempty"`
	Noul       *bool   `json:"noul,omitempty"`
	Abstained  bool    `json:"abstained"`
	Confidence float64 `json:"confidence"`
}

// DecisionResponse matches QWDecisionHTTPResponse from POST /v1/decisions.
type DecisionResponse struct {
	Answers []DecisionAnswer `json:"answers"`
	Model   string           `json:"model"`
	Backend string           `json:"backend"`
}

// Decide posts POST /v1/decisions with explicit Content-Length and a bounded timeout.
func (c *Client) Decide(ctx context.Context, req DecisionRequest) (DecisionResponse, error) {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultDecisionTimeout)
		defer cancel()
	}
	var out DecisionResponse
	if err := c.doJSON(ctx, http.MethodPost, "/v1/decisions", "", "", req, &out); err != nil {
		return DecisionResponse{}, err
	}
	return out, nil
}
