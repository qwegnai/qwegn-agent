package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/engine"
)

type manageProcessArgs struct {
	Action    string `json:"action"`
	ProcessID string `json:"process_id"`
	Offset    int64  `json:"offset"`
	MaxBytes  int    `json:"max_bytes"`
	Input     string `json:"input"`
}

func manageProcessToolDef() engine.ToolDef {
	return engine.ToolDef{
		Type: "function",
		Function: engine.ToolFunction{
			Name:        "manage_process",
			Description: "List, read streaming stdout/stderr by byte offset, send stdin input to, or terminate background processes started in this session.",
			Parameters:  json.RawMessage(`{"type":"object","required":["action"],"properties":{"action":{"type":"string","enum":["list","read","send_input","kill"],"description":"Operation to perform on a session background process"},"process_id":{"type":"string","description":"Background process ID (required for read, send_input, kill)"},"offset":{"type":"integer","minimum":0,"description":"Starting byte offset for action='read'"},"max_bytes":{"type":"integer","minimum":1,"maximum":65536,"description":"Maximum bytes to return for action='read' (default 16384)"},"input":{"type":"string","description":"Text payload written to stdin for action='send_input'"}},"additionalProperties":false}`),
		},
	}
}

func newManageProcessTool() Tool {
	return &builtinTool{
		name:     "manage_process",
		mutating: false,
		def:      manageProcessToolDef(),
		fn:       executeManageProcess,
	}
}

func executeManageProcess(ctx context.Context, env ExecEnv, rawArgs json.RawMessage) (Output, error) {
	if err := ctx.Err(); err != nil {
		return Output{}, err
	}
	var args manageProcessArgs
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return Output{}, err
	}
	if env.Processes == nil {
		return Output{}, errors.New("manage_process: background process controller unavailable")
	}

	action := strings.ToLower(strings.TrimSpace(args.Action))
	procID := strings.TrimSpace(args.ProcessID)
	payload, err := dispatchProcessAction(ctx, env, action, procID, args)
	if err != nil {
		return Output{}, err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return Output{}, err
	}
	return Output{Raw: raw}, nil
}

func dispatchProcessAction(ctx context.Context, env ExecEnv, action, procID string, args manageProcessArgs) (any, error) {
	switch action {
	case "list":
		return map[string]any{"processes": env.Processes.List(env.SessionID)}, nil
	case "read":
		if procID == "" {
			return nil, fmt.Errorf("%w: manage_process action='read' requires process_id", ErrInvalidArgs)
		}
		return env.Processes.Read(env.SessionID, procID, args.Offset, args.MaxBytes)
	case "send_input":
		if procID == "" || args.Input == "" {
			return nil, fmt.Errorf("%w: manage_process action='send_input' requires process_id and non-empty input", ErrInvalidArgs)
		}
		return env.Processes.SendInput(env.SessionID, procID, args.Input)
	case "kill":
		if procID == "" {
			return nil, fmt.Errorf("%w: manage_process action='kill' requires process_id", ErrInvalidArgs)
		}
		info, err := env.Processes.Kill(ctx, env.SessionID, procID)
		if err != nil {
			return nil, err
		}
		if env.OnProcessesChanged != nil {
			env.OnProcessesChanged()
		}
		return info, nil
	default:
		return nil, fmt.Errorf("%w: unsupported manage_process action %q", ErrInvalidArgs, args.Action)
	}
}
