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
}

func executeRunShell(ctx context.Context, runner sandbox.Runner, env ExecEnv, rawArgs json.RawMessage) (Output, error) {
	if err := ctx.Err(); err != nil {
		return Output{}, err
	}
	var args runShellArgs
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return Output{}, err
	}
	if args.Command == "" {
		return Output{}, fmt.Errorf("%w: run_shell requires non-empty command", ErrInvalidArgs)
	}
	if env.Jail == nil || env.Jail.WorkspaceRoot() == nil {
		return Output{}, ErrNoWorkspace
	}
	if runner == nil {
		return Output{}, errors.New("run_shell: sandbox runner unavailable")
	}

	timeout := env.ToolTimeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	if args.TimeoutSeconds > 0 {
		reqTimeout := time.Duration(args.TimeoutSeconds) * time.Second
		if reqTimeout < timeout {
			timeout = reqTimeout
		}
	}

	res, err := runner.RunShell(ctx, sandbox.ShellRequest{
		Command:               args.Command,
		WorkspaceRoot:         env.Jail.WorkspacePath(),
		ScratchEnvDir:         env.Jail.ScratchEnvDir(),
		AgentDataDir:          env.AgentDataDir,
		RealHomeDir:           env.RealHomeDir,
		EnvAllowlist:          env.EnvAllowlist,
		SandboxExtraReadPaths: env.SandboxExtraReadPaths,
		Timeout:               timeout,
		OnOutput:              env.OnOutput,
	})

	combined := combineShellOutput(res.Stdout, res.Stderr, res.ExitCode, res.ErrorCode)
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
