package loop

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/qwegnai/qwegn-agent/internal/sandbox"
)

// ErrProcessNotFound reports a session background process ID that does not exist.
var ErrProcessNotFound = errors.New("loop: background process not found")

// ListSessionProcesses returns all retained background processes scoped to sessionID.
func (m *Manager) ListSessionProcesses(sessionID string) []ProcessDTO {
	if m.processes == nil {
		return []ProcessDTO{}
	}
	raw := m.processes.List(sessionID)
	out := make([]ProcessDTO, 0, len(raw))
	for _, p := range raw {
		out = append(out, ToProcessDTO(p))
	}
	return out
}

// ReadSessionProcessOutput reads incremental output from a session-owned background process.
func (m *Manager) ReadSessionProcessOutput(sessionID, procID string, offset int64, maxBytes int) (ProcessOutputDTO, error) {
	if m.processes == nil {
		return ProcessOutputDTO{}, ErrProcessNotFound
	}
	res, err := m.processes.Read(sessionID, procID, offset, maxBytes)
	if err != nil {
		if errors.Is(err, sandbox.ErrProcessNotFound) {
			return ProcessOutputDTO{}, ErrProcessNotFound
		}
		return ProcessOutputDTO{}, err
	}
	return ToProcessOutputDTO(res), nil
}

// KillSessionProcess terminates a session-owned background process and publishes an SSE update.
func (m *Manager) KillSessionProcess(ctx context.Context, sessionID, procID string) (ProcessDTO, error) {
	if m.processes == nil {
		return ProcessDTO{}, ErrProcessNotFound
	}
	info, err := m.processes.Kill(ctx, sessionID, procID)
	if err != nil {
		if errors.Is(err, sandbox.ErrProcessNotFound) {
			return ProcessDTO{}, ErrProcessNotFound
		}
		return ProcessDTO{}, err
	}
	m.emitProcessesUpdated(sessionID)
	return ToProcessDTO(info), nil
}

func (m *Manager) emitProcessesUpdated(sessionID string) {
	payload, _ := json.Marshal(map[string]any{
		"processes": m.ListSessionProcesses(sessionID),
	})
	m.hub.Publish(sessionID, Event{
		Type:      "process.updated",
		Payload:   payload,
		Timestamp: m.nowFn().UTC(),
	})
}
