package config

import (
	"errors"
	"path"
	"strings"
)

// ErrInvalidVirtualPath reports a malformed or escaping @artifacts/@scratch virtual path.
var ErrInvalidVirtualPath = errors.New("config: invalid virtual path")

// VirtualScope identifies the conversation-local storage scope referenced by a virtual path prefix.
type VirtualScope uint8

const (
	// VirtualNone means the path targets the regular workspace, extra root, or host path.
	VirtualNone VirtualScope = iota
	// VirtualArtifacts maps to the persistent per-conversation artifacts directory (@artifacts/...).
	VirtualArtifacts
	// VirtualScratch maps to the ephemeral per-session scratch work directory (@scratch/...).
	VirtualScratch
)

// String returns the canonical lowercase scope name ("", "artifacts", "scratch").
func (s VirtualScope) String() string {
	switch s {
	case VirtualArtifacts:
		return "artifacts"
	case VirtualScratch:
		return "scratch"
	default:
		return ""
	}
}

// Prefix returns the virtual path prefix ("", "@artifacts", "@scratch").
func (s VirtualScope) Prefix() string {
	switch s {
	case VirtualArtifacts:
		return "@artifacts"
	case VirtualScratch:
		return "@scratch"
	default:
		return ""
	}
}

// ClassifyVirtualPath parses @artifacts[/rel] and @scratch[/rel] virtual prefixes without touching the filesystem.
// Returns (VirtualNone, "", nil) when raw does not start with a recognized virtual prefix.
// Bare prefixes (@artifacts, @artifacts/, @artifacts/.) return (scope, ".", nil).
func ClassifyVirtualPath(raw string) (VirtualScope, string, error) {
	trimmed := strings.TrimSpace(raw)
	if strings.ContainsRune(trimmed, '\x00') {
		return VirtualNone, "", ErrInvalidVirtualPath
	}
	scope, rest, ok := splitVirtualPrefix(trimmed)
	if !ok {
		return VirtualNone, "", nil
	}
	if strings.ContainsRune(rest, '\\') {
		return VirtualNone, "", ErrInvalidVirtualPath
	}
	if rest == "" || rest == "." {
		return scope, ".", nil
	}
	if strings.HasPrefix(rest, "/") {
		return VirtualNone, "", ErrInvalidVirtualPath
	}
	for seg := range strings.SplitSeq(rest, "/") {
		if seg == ".." {
			return VirtualNone, "", ErrInvalidVirtualPath
		}
	}
	cleaned := path.Clean(rest)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return VirtualNone, "", ErrInvalidVirtualPath
	}
	if cleaned == "." {
		return scope, ".", nil
	}
	return scope, cleaned, nil
}

func splitVirtualPrefix(trimmed string) (VirtualScope, string, bool) {
	switch {
	case trimmed == "@artifacts":
		return VirtualArtifacts, "", true
	case strings.HasPrefix(trimmed, "@artifacts/"), strings.HasPrefix(trimmed, "@artifacts\\"):
		return VirtualArtifacts, strings.TrimPrefix(trimmed, "@artifacts/"), true
	case trimmed == "@scratch":
		return VirtualScratch, "", true
	case strings.HasPrefix(trimmed, "@scratch/"), strings.HasPrefix(trimmed, "@scratch\\"):
		return VirtualScratch, strings.TrimPrefix(trimmed, "@scratch/"), true
	default:
		return VirtualNone, "", false
	}
}

// FormatVirtualDisplayPath formats a virtual target scope and root-relative path for display and persistence.
func FormatVirtualDisplayPath(scope VirtualScope, rel string) string {
	pfx := scope.Prefix()
	if pfx == "" {
		return rel
	}
	clean := strings.TrimPrefix(path.Clean(strings.ReplaceAll(rel, "\\", "/")), "/")
	if clean == "" || clean == "." {
		return pfx
	}
	return pfx + "/" + clean
}
