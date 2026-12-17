package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

const (
	exitOK       = 0
	exitError    = 1
	exitUsage    = 2
	exitLockBusy = 3
)

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return exitUsage
	}

	switch args[0] {
	case "serve":
		return runServe(ctx, args[1:], stdin, stdout, stderr)
	case "doctor":
		return runDoctor(ctx, args[1:], stdout, stderr)
	case "version":
		return runVersion(args[1:], stdout, stderr)
	case "-h", "--help", "help":
		printUsage(stdout)
		return exitOK
	default:
		_, _ = fmt.Fprintf(stderr, "qwg-agent: unknown subcommand %q\n\n", args[0])
		printUsage(stderr)
		return exitUsage
	}
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, "Usage: qwg-agent <subcommand> [flags]")
	_, _ = fmt.Fprintln(w, "")
	_, _ = fmt.Fprintln(w, "Subcommands:")
	_, _ = fmt.Fprintln(w, "  serve    Run the local Qwegn Agent daemon (UDS or loopback TCP)")
	_, _ = fmt.Fprintln(w, "  doctor   Verify Seatbelt, storage permissions, engine, and MCP readiness")
	_, _ = fmt.Fprintln(w, "  version  Print version and build metadata")
}

func defaultDataDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ".qwg/agent"
	}
	return filepath.Join(home, ".qwg", "agent")
}
