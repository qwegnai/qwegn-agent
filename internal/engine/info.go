package engine

import (
	"context"
	"net/http"
)

// EngineInfo captures camelCase fields from GET /v1/engine/info.
type EngineInfo struct {
	Version       string
	ModelLoaded   bool
	ModelName     string
	ContextBudget int
	Capabilities  []string
}

// DecisionStatus captures snake_case fields from GET /v1/decisions/status.
type DecisionStatus struct {
	Loaded        bool    `json:"loaded"`
	Status        string  `json:"status"`
	ModelName     *string `json:"model_name"`
	BackendKind   string  `json:"backend_kind"`
	MeanLatencyMS float64 `json:"mean_latency_ms"`
	FailureDetail *string `json:"failure_detail"`
}

// EngineSettingsSnapshot captures workspace allowlist fields from GET /v1/settings.
type EngineSettingsSnapshot struct {
	AllowedWorkspaceRoots []string
}

type wireEngineInfo struct {
	Status     string `json:"status"`
	Version    string `json:"version"`
	Parameters struct {
		ModelName     string `json:"modelName"`
		ContextBudget int    `json:"contextBudget"`
		IsLoaded      bool   `json:"isLoaded"`
	} `json:"parameters"`
	Capabilities []string `json:"capabilities"`
}

type wireEngineSettings struct {
	AllowedWorkspaceRoots []string `json:"allowedWorkspaceRoots"`
}

// Info queries GET /v1/engine/info (camelCase live schema).
func (c *Client) Info(ctx context.Context) (EngineInfo, error) {
	var wire wireEngineInfo
	if err := c.doJSON(ctx, http.MethodGet, "/v1/engine/info", "", "", nil, &wire); err != nil {
		return EngineInfo{}, err
	}
	budget := wire.Parameters.ContextBudget
	if budget <= 0 {
		budget = defaultContextBudget
	}
	caps := make([]string, len(wire.Capabilities))
	copy(caps, wire.Capabilities)
	return EngineInfo{
		Version:       wire.Version,
		ModelLoaded:   wire.Parameters.IsLoaded,
		ModelName:     wire.Parameters.ModelName,
		ContextBudget: budget,
		Capabilities:  caps,
	}, nil
}

// DecisionStatus queries GET /v1/decisions/status (snake_case live schema).
func (c *Client) DecisionStatus(ctx context.Context) (DecisionStatus, error) {
	var out DecisionStatus
	if err := c.doJSON(ctx, http.MethodGet, "/v1/decisions/status", "", "", nil, &out); err != nil {
		return DecisionStatus{}, err
	}
	return out, nil
}

// EngineSettings queries GET /v1/settings to read live allowedWorkspaceRoots.
func (c *Client) EngineSettings(ctx context.Context) (EngineSettingsSnapshot, error) {
	var wire wireEngineSettings
	if err := c.doJSON(ctx, http.MethodGet, "/v1/settings", "", "", nil, &wire); err != nil {
		return EngineSettingsSnapshot{}, err
	}
	roots := make([]string, len(wire.AllowedWorkspaceRoots))
	copy(roots, wire.AllowedWorkspaceRoots)
	return EngineSettingsSnapshot{AllowedWorkspaceRoots: roots}, nil
}
