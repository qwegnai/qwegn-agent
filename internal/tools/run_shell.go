package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/sandbox"
)

type runShellArgs struct {
	Command        string `json:"command"`
	Cwd            string `json:"cwd"`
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
		Cwd:                    args.Cwd,
		WorkspaceRoot:          env.Jail.WorkspacePath(),
		ScratchEnvDir:          env.Jail.ScratchEnvDir(),
		ScratchWorkDir:         env.Jail.ScratchWorkPath(),
		ArtifactsDir:           env.Jail.ArtifactsPath(),
		AgentDataDir:           env.AgentDataDir,
		RealHomeDir:            env.RealHomeDir,
		EnvAllowlist:           env.EnvAllowlist,
		EnvVars:                env.EnvVars,
		SandboxExtraReadPaths:  env.SandboxExtraReadPaths,
		SandboxExtraWritePaths: env.SandboxExtraWritePaths,
		ReadOnlyWorkspace:      env.ReadOnlyWorkspace,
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
	if !hasAnyShellRoot(env.Jail) {
		return runShellArgs{}, 0, ErrNoWorkspace
	}
	if cwd := strings.TrimSpace(args.Cwd); cwd != "" {
		resolved, err := resolveShellCwd(cwd, env.Jail.WorkspacePath(), env.Jail.ArtifactsPath(), env.Jail.ScratchWorkPath())
		if err != nil {
			return runShellArgs{}, 0, err
		}
		args.Cwd = resolved
	}
	if runner == nil && !args.Background {
		return runShellArgs{}, 0, errors.New("run_shell: sandbox runner unavailable")
	}
	return args, resolveShellTimeout(env.ToolTimeout, args.TimeoutSeconds), nil
}

func hasAnyShellRoot(jail *sandbox.WorkspaceJail) bool {
	if jail == nil {
		return false
	}
	return jail.WorkspaceRoot() != nil || jail.ScratchWorkPath() != "" || jail.ArtifactsPath() != ""
}

func resolveShellTimeout(base time.Duration, requestedSeconds int) time.Duration {
	if base <= 0 {
		base = 60 * time.Second
	}
	if requestedSeconds > 0 {
		if req := time.Duration(requestedSeconds) * time.Second; req < base {
			return req
		}
	}
	return base
}

// resolveShellCwd resolves a run_shell cwd argument against the workspace root,
// @artifacts/, or @scratch/, verifying symlink containment inside the matched root.
func resolveShellCwd(cwd, workspaceRoot, artifactsDir, scratchWorkDir string) (string, error) {
	vScope, vRel, vErr := config.ClassifyVirtualPath(cwd)
	if vErr != nil {
		return "", fmt.Errorf("%w: run_shell cwd %q: %w", ErrInvalidArgs, cwd, vErr)
	}
	if vScope != config.VirtualNone {
		base := artifactsDir
		if vScope == config.VirtualScratch {
			base = scratchWorkDir
		}
		if base == "" {
			return "", fmt.Errorf("%w: run_shell cwd %q requires an available %s directory", ErrInvalidArgs, cwd, vScope.String())
		}
		candidate := base
		if vRel != "." {
			candidate = filepath.Join(base, filepath.FromSlash(vRel))
		}
		return verifyToolCwdContained(candidate, base, cwd)
	}
	if filepath.IsAbs(cwd) {
		clean := filepath.Clean(cwd)
		for _, base := range []string{workspaceRoot, artifactsDir, scratchWorkDir} {
			if base == "" {
				continue
			}
			if clean == base || config.IsPathContained(clean, base) {
				return verifyToolCwdContained(clean, base, cwd)
			}
		}
		return "", fmt.Errorf("%w: run_shell cwd %q must stay inside the workspace, artifacts, or scratch root", ErrInvalidArgs, cwd)
	}
	if workspaceRoot == "" {
		return "", fmt.Errorf("%w: run_shell relative cwd %q requires an attached workspace", ErrInvalidArgs, cwd)
	}
	return verifyToolCwdContained(filepath.Join(workspaceRoot, cwd), workspaceRoot, cwd)
}

func verifyToolCwdContained(candidate, rootDir, rawCwd string) (string, error) {
	rootCanon := resolveCwdAncestor(rootDir)
	candCanon := resolveCwdAncestor(candidate)
	rel, err := filepath.Rel(rootCanon, candCanon)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: run_shell cwd %q must stay inside the workspace", ErrInvalidArgs, rawCwd)
	}
	return candCanon, nil
}

func resolveCwdAncestor(raw string) string {
	cur := filepath.Clean(raw)
	var tail []string
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for _, part := range slices.Backward(tail) {
				resolved = filepath.Join(resolved, part)
			}
			return filepath.Clean(resolved)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(raw)
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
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
		Cwd:                    args.Cwd,
		Label:                  args.Label,
		WorkspaceRoot:          env.Jail.WorkspacePath(),
		ScratchEnvDir:          env.Jail.ScratchEnvDir(),
		ScratchWorkDir:         env.Jail.ScratchWorkPath(),
		ArtifactsDir:           env.Jail.ArtifactsPath(),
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
