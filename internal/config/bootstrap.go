package config

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
)

const (
	// BootstrapProtocolVersion is the only accepted supervised stdin handshake version.
	BootstrapProtocolVersion = 1
	// MaxBootstrapLineBytes caps the supervised stdin JSON line at 4 KiB.
	MaxBootstrapLineBytes = 4096
	// AgentTokenHexLen requires a 256-bit (64-hex-char) CSPRNG bearer token.
	AgentTokenHexLen = 64
)

// BootstrapConfig decodes the single-line <= 4 KiB stdin handshake payload from QWAgentSupervisor.
type BootstrapConfig struct {
	ProtocolVersion int    `json:"protocol_version"`
	AgentToken      string `json:"agent_token"`
	EngineURL       string `json:"engine_url"`
	EnginePort      int    `json:"engine_port"`
	EngineAPIKey    string `json:"engine_api_key,omitempty"`
}

// DecodeBootstrap reads one newline-terminated <= 4 KiB JSON line using 1-byte reads (never bufio.Reader)
// so no bytes past '\n' are buffered before handing the underlying reader to server.WatchParent.
func DecodeBootstrap(r io.Reader) (BootstrapConfig, error) {
	buf := make([]byte, 0, 256)
	defer clear(buf)

	var one [1]byte
	for {
		n, err := r.Read(one[:])
		if n > 0 {
			if one[0] == '\n' {
				break
			}
			if len(buf) >= MaxBootstrapLineBytes {
				return BootstrapConfig{}, fmt.Errorf("%w: handshake line exceeds %d bytes", ErrInvalidBootstrap, MaxBootstrapLineBytes)
			}
			buf = append(buf, one[0])
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				if len(buf) == 0 {
					return BootstrapConfig{}, fmt.Errorf("%w: unexpected EOF before handshake", ErrInvalidBootstrap)
				}
				break
			}
			return BootstrapConfig{}, fmt.Errorf("%w: read handshake: %w", ErrInvalidBootstrap, err)
		}
	}

	trimmed := bytes.TrimSpace(buf)
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()

	var cfg BootstrapConfig
	if err := dec.Decode(&cfg); err != nil {
		return BootstrapConfig{}, fmt.Errorf("%w: %w", ErrInvalidBootstrap, err)
	}
	if err := ensureEOF(dec); err != nil {
		return BootstrapConfig{}, fmt.Errorf("%w: %w", ErrInvalidBootstrap, err)
	}
	if err := validateBootstrap(cfg); err != nil {
		return BootstrapConfig{}, err
	}
	return cfg, nil
}

func validateBootstrap(cfg BootstrapConfig) error {
	if cfg.ProtocolVersion != BootstrapProtocolVersion {
		return fmt.Errorf("%w: unsupported protocol_version %d", ErrInvalidBootstrap, cfg.ProtocolVersion)
	}
	if len(cfg.AgentToken) != AgentTokenHexLen {
		return fmt.Errorf("%w: agent_token must be %d hex characters", ErrInvalidBootstrap, AgentTokenHexLen)
	}
	if _, err := hex.DecodeString(cfg.AgentToken); err != nil {
		return fmt.Errorf("%w: agent_token must be valid hex", ErrInvalidBootstrap)
	}
	if cfg.EnginePort < 1 || cfg.EnginePort > 65535 {
		return fmt.Errorf("%w: engine_port %d out of range", ErrInvalidBootstrap, cfg.EnginePort)
	}
	u, err := ValidateLoopbackURL(cfg.EngineURL)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidBootstrap, err)
	}
	urlPort := 80
	if p := u.Port(); p != "" {
		parsed, err := strconv.Atoi(p)
		if err != nil {
			return fmt.Errorf("%w: invalid engine_url port", ErrInvalidBootstrap)
		}
		urlPort = parsed
	}
	if urlPort != cfg.EnginePort {
		return fmt.Errorf("%w: engine_url port %d does not match engine_port %d", ErrInvalidBootstrap, urlPort, cfg.EnginePort)
	}
	return nil
}
