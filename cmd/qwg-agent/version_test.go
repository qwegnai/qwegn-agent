package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestRunVersion(t *testing.T) {
	var out, errBuf bytes.Buffer
	code := run(t.Context(), []string{"version"}, strings.NewReader(""), &out, &errBuf)
	if code != exitOK {
		t.Fatalf("code = %d, want %d (stderr=%q)", code, exitOK, errBuf.String())
	}
	if !strings.Contains(out.String(), "qwg-agent") {
		t.Errorf("unexpected version text: %q", out.String())
	}

	out.Reset()
	errBuf.Reset()
	code = run(t.Context(), []string{"version", "--json"}, strings.NewReader(""), &out, &errBuf)
	if code != exitOK {
		t.Fatalf("json code = %d, want %d", code, exitOK)
	}
	var info versionInfo
	if err := json.Unmarshal(out.Bytes(), &info); err != nil {
		t.Fatalf("unmarshal version JSON: %v", err)
	}
	if info.OS == "" || info.Arch == "" || info.GoVersion == "" {
		t.Errorf("incomplete version JSON: %+v", info)
	}

	out.Reset()
	errBuf.Reset()
	if code := run(t.Context(), []string{"unknown"}, strings.NewReader(""), &out, &errBuf); code != exitUsage {
		t.Errorf("unknown subcommand code = %d, want %d", code, exitUsage)
	}
}
