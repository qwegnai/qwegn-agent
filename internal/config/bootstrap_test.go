package config

import (
	"errors"
	"io"
	"strings"
	"testing"
)

func TestDecodeBootstrap(t *testing.T) {
	t.Parallel()

	validToken := strings.Repeat("ab", 32)

	t.Run("valid handshake leaves trailing pipe bytes unread", func(t *testing.T) {
		t.Parallel()

		line := `{"protocol_version":1,"agent_token":"` + validToken + `","engine_url":"http://127.0.0.1:8080","engine_port":8080,"engine_api_key":"secret"}` + "\nNEXT"
		r := strings.NewReader(line)

		cfg, err := DecodeBootstrap(r)
		if err != nil {
			t.Fatalf("DecodeBootstrap: %v", err)
		}
		if cfg.AgentToken != validToken || cfg.EnginePort != 8080 || cfg.EngineAPIKey != "secret" {
			t.Fatalf("unexpected cfg: %+v", cfg)
		}
		rem, err := io.ReadAll(r)
		if err != nil {
			t.Fatalf("ReadAll remaining: %v", err)
		}
		if string(rem) != "NEXT" {
			t.Fatalf("over-read past newline: remaining = %q, want %q", string(rem), "NEXT")
		}
	})

	tests := []struct {
		name  string
		input string
	}{
		{name: "empty EOF", input: ""},
		{name: "wrong protocol version", input: `{"protocol_version":2,"agent_token":"` + validToken + `","engine_url":"http://127.0.0.1:8080","engine_port":8080}` + "\n"},
		{name: "short token", input: `{"protocol_version":1,"agent_token":"abcd","engine_url":"http://127.0.0.1:8080","engine_port":8080}` + "\n"},
		{name: "non-hex token", input: `{"protocol_version":1,"agent_token":"` + strings.Repeat("zz", 32) + `","engine_url":"http://127.0.0.1:8080","engine_port":8080}` + "\n"},
		{name: "port mismatch", input: `{"protocol_version":1,"agent_token":"` + validToken + `","engine_url":"http://127.0.0.1:8080","engine_port":8081}` + "\n"},
		{name: "non-loopback url", input: `{"protocol_version":1,"agent_token":"` + validToken + `","engine_url":"http://192.168.1.1:8080","engine_port":8080}` + "\n"},
		{name: "unknown field", input: `{"protocol_version":1,"agent_token":"` + validToken + `","engine_url":"http://127.0.0.1:8080","engine_port":8080,"extra":1}` + "\n"},
		{name: "exceeds 4 KiB", input: strings.Repeat("a", MaxBootstrapLineBytes+10) + "\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if _, err := DecodeBootstrap(strings.NewReader(tt.input)); !errors.Is(err, ErrInvalidBootstrap) {
				t.Errorf("DecodeBootstrap(%s) err = %v, want ErrInvalidBootstrap", tt.name, err)
			}
		})
	}
}
