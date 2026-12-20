package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/sandbox"
)

type runShellArgs struct {
	Command        string `json:"command"`
	TimeoutSeconds int    `json:"timeout_seconds"`
	Background     bool   `json:"background"`
	Label          string `json:"label"`
}

func executeRunShell(ctx context.Context, runner sandbox.Runner, env ExecEnv, rawArgs json.RawMessage) (Output, error) {
	if err := ctx.Err(); err != nil {
		return Output{}, err
	}
	args, timeout, err := validateRunShellRequest(rawArgs, runner, env)
	if err != nil {
		return Output{}, err
	}
	if args.Background {
		return executeBackgroundShell(ctx, env, args)
	}

	res, err := runner.RunShell(ctx, sandbox.ShellRequest{
		Command:                args.Command,
		WorkspaceRoot:          env.Jail.WorkspacePath(),
		ScratchEnvDir:          env.Jail.ScratchEnvDir(),
		AgentDataDir:           env.AgentDataDir,
		RealHomeDir:            env.RealHomeDir,
		EnvAllowlist:           env.EnvAllowlist,
		EnvVars:                env.EnvVars,
		SandboxExtraReadPaths:  env.SandboxExtraReadPaths,
		SandboxExtraWritePaths: env.SandboxExtraWritePaths,
		HostExec:               env.AllowHostExec,
		FullAccessEnv:          env.AllowHostExec && env.FullAccessHostEnv,
		Timeout:                timeout,
		OnOutput:               env.OnOutput,
	})

	combined := combineShellOutput(res.Stdout, res.Stderr, res.ExitCode, res.ErrorCode)
	if (errors.Is(err, sandbox.ErrTimeout) || res.ErrorCode == "TIMEOUT") &&
		args.TimeoutSeconds > 0 && env.ToolTimeout > 0 && timeout < env.ToolTimeout {
		hint := fmt.Sprintf("[hint: command timed out at your timeout_seconds=%d cap; omit timeout_seconds to use the configured %ds tool timeout]\n",
			args.TimeoutSeconds, int(env.ToolTimeout.Seconds()))
		combined = append(combined, hint...)
	}
	exitCode := res.ExitCode
	out := Output{
		Raw:       combined,
		ExitCode:  &exitCode,
		ErrorCode: res.ErrorCode,
	}
	if err != nil {
		// Return structured output along with error so caller records exit code, stderr, and error_code.
		return out, err
	}
	return out, nil
}

func validateRunShellRequest(rawArgs json.RawMessage, runner sandbox.Runner, env ExecEnv) (runShellArgs, time.Duration, error) {
	var args runShellArgs
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return runShellArgs{}, 0, err
	}
	if args.Command == "" {
		return runShellArgs{}, 0, fmt.Errorf("%w: run_shell requires non-empty command", ErrInvalidArgs)
	}
	if env.Jail == nil || env.Jail.WorkspaceRoot() == nil {
		return runShellArgs{}, 0, ErrNoWorkspace
	}
	if runner == nil && !args.Background {
		return runShellArgs{}, 0, errors.New("run_shell: sandbox runner unavailable")
	}

	timeout := env.ToolTimeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	if args.TimeoutSeconds > 0 {
		if reqTimeout := time.Duration(args.TimeoutSeconds) * time.Second; reqTimeout < timeout {
			timeout = reqTimeout
		}
	}
	return args, timeout, nil
}

func combineShellOutput(stdout, stderr []byte, exitCode int, errorCode string) []byte {
	var buf bytes.Buffer
	if len(stdout) > 0 {
		buf.Write(stdout)
		if stdout[len(stdout)-1] != '\n' {
			buf.WriteByte('\n')
		}
	}
	if len(stderr) > 0 {
		if buf.Len() > 0 {
			buf.WriteString("[stderr]\n")
		}
		buf.Write(stderr)
		if stderr[len(stderr)-1] != '\n' {
			buf.WriteByte('\n')
		}
	}
	if errorCode != "" {
		fmt.Fprintf(&buf, "[%s exit_code=%d]\n", errorCode, exitCode)
	} else if buf.Len() == 0 {
		fmt.Fprintf(&buf, "[exit_code=%d]\n", exitCode)
	}
	return buf.Bytes()
}

func executeBackgroundShell(ctx context.Context, env ExecEnv, args runShellArgs) (Output, error) {
	if env.Processes == nil {
		return Output{}, errors.New("run_shell: background process controller unavailable")
	}
	var onChange func(string)
	if env.OnProcessesChanged != nil {
		cb := env.OnProcessesChanged
		onChange = func(string) { cb() }
	}
	info, err := env.Processes.Start(ctx, sandbox.BackgroundRequest{
		SessionID:              env.SessionID,
		Command:                args.Command,
		Label:                  args.Label,
		WorkspaceRoot:          env.Jail.WorkspacePath(),
		ScratchEnvDir:          env.Jail.ScratchEnvDir(),
		AgentDataDir:           env.AgentDataDir,
		RealHomeDir:            env.RealHomeDir,
		EnvAllowlist:           env.EnvAllowlist,
		EnvVars:                env.EnvVars,
		SandboxExtraReadPaths:  env.SandboxExtraReadPaths,
		SandboxExtraWritePaths: env.SandboxExtraWritePaths,
		AllowLoopback:          env.AllowBackgroundLoopback,
		HostExec:               env.AllowHostExec,
		FullAccessEnv:          env.AllowHostExec && env.FullAccessHostEnv,
		OnChange:               onChange,
	})
	if err != nil {
		return Output{}, err
	}
	if env.OnProcessesChanged != nil {
		env.OnProcessesChanged()
	}
	encoded, err := json.Marshal(map[string]any{
		"background": true,
		"process_id": info.ID,
		"pid":        info.PID,
		"label":      info.Label,
		"command":    info.Command,
		"running":    info.Running,
		"hint":       "Use manage_process(action='read'|'send_input'|'kill', process_id=...) to inspect or stop this process.",
	})
	if err != nil {
		return Output{}, err
	}
	return Output{Raw: encoded}, nil
}
