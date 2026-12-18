package loop

import (
	"context"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/policy"
)

// SandboxCapability aliases policy.SandboxCapability for L5 HTTP handlers without breaking the DAG.
type SandboxCapability = policy.SandboxCapability

// SandboxFallbackDiskLocked re-exports policy.SandboxFallbackDiskLocked for HTTP error mapping.
const SandboxFallbackDiskLocked = policy.SandboxFallbackDiskLocked

// EvaluateSandboxOverrideCapability evaluates whether Seatbelt may currently be disabled.
func EvaluateSandboxOverrideCapability(ctx context.Context, dsClient policy.DecisionStatusClient, settings config.Settings) SandboxCapability {
	return policy.EvaluateSandboxOverrideCapability(ctx, dsClient, settings)
}
