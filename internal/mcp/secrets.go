package mcp

import (
	"context"
	"strings"
)

// SecretResolver resolves secret://NAME references at MCP spawn/request time (L1 consumer interface).
type SecretResolver interface {
	ResolveSecretRef(ctx context.Context, ref, serverName string) (string, error)
}

// OutputRedactor scrubs resolved secret values from MCP outputs, stderr tails, and RPC errors.
type OutputRedactor interface {
	RegisterSecret(secret []byte)
	RedactBytes(in []byte) []byte
	RedactString(s string) string
}

func resolveSecretTokensInValue(ctx context.Context, raw, serverName string, resolver SecretResolver, redactor OutputRedactor) (string, error) {
	if !strings.Contains(raw, "secret://") {
		return raw, nil
	}
	if resolver == nil {
		return "", ErrSecretResolverUnavailable
	}
	var out strings.Builder
	rest := raw
	for {
		idx := strings.Index(rest, "secret://")
		if idx < 0 {
			out.WriteString(rest)
			return out.String(), nil
		}
		out.WriteString(rest[:idx])
		token, tail := scanSecretToken(rest[idx:])
		resolved, err := resolveAndRegisterSecret(ctx, token, serverName, resolver, redactor)
		if err != nil {
			return "", err
		}
		out.WriteString(resolved)
		rest = tail
	}
}

func scanSecretToken(after string) (token, tail string) {
	end := len(after)
	for i := len("secret://"); i < len(after); i++ {
		if !isSecretTokenChar(after[i]) {
			end = i
			break
		}
	}
	return after[:end], after[end:]
}

func isSecretTokenChar(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_'
}

func resolveAndRegisterSecret(ctx context.Context, token, serverName string, resolver SecretResolver, redactor OutputRedactor) (string, error) {
	resolved, err := resolver.ResolveSecretRef(ctx, token, serverName)
	if err != nil {
		return "", err
	}
	if redactor != nil && resolved != "" {
		b := []byte(resolved)
		redactor.RegisterSecret(b)
		clear(b)
	}
	return resolved, nil
}

func redactStringIfSet(r OutputRedactor, s string) string {
	if r == nil || s == "" {
		return s
	}
	return r.RedactString(s)
}

func redactBytesIfSet(r OutputRedactor, b []byte) []byte {
	if r == nil || len(b) == 0 {
		return b
	}
	return r.RedactBytes(b)
}
