package config

import (
	"errors"
	"testing"
)

func TestClassifyVirtualPath(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		raw       string
		wantScope VirtualScope
		wantRel   string
		wantErr   bool
	}{
		{name: "workspace relative", raw: "internal/foo.go", wantScope: VirtualNone},
		{name: "absolute path", raw: "/tmp/foo.go", wantScope: VirtualNone},
		{name: "similar prefix ignored", raw: "@artifacts2/plan.md", wantScope: VirtualNone},
		{name: "bare artifacts", raw: "@artifacts", wantScope: VirtualArtifacts, wantRel: "."},
		{name: "artifacts slash", raw: "@artifacts/", wantScope: VirtualArtifacts, wantRel: "."},
		{name: "artifacts dot", raw: "@artifacts/.", wantScope: VirtualArtifacts, wantRel: "."},
		{name: "artifacts file", raw: "@artifacts/plan.md", wantScope: VirtualArtifacts, wantRel: "plan.md"},
		{name: "artifacts nested", raw: "@artifacts/reports/./summary.json", wantScope: VirtualArtifacts, wantRel: "reports/summary.json"},
		{name: "bare scratch", raw: "@scratch", wantScope: VirtualScratch, wantRel: "."},
		{name: "scratch file", raw: "@scratch/analyze.py", wantScope: VirtualScratch, wantRel: "analyze.py"},
		{name: "reject parent traversal", raw: "@artifacts/../state.db", wantErr: true},
		{name: "reject nested traversal", raw: "@scratch/a/../../b", wantErr: true},
		{name: "reject backslash", raw: "@artifacts\\plan.md", wantErr: true},
		{name: "reject double slash leading", raw: "@artifacts//etc/passwd", wantErr: true},
		{name: "reject nul byte", raw: "@artifacts/plan\x00.md", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			scope, rel, err := ClassifyVirtualPath(tc.raw)
			if tc.wantErr {
				if !errors.Is(err, ErrInvalidVirtualPath) {
					t.Fatalf("ClassifyVirtualPath(%q) err = %v, want ErrInvalidVirtualPath", tc.raw, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("ClassifyVirtualPath(%q) unexpected err = %v", tc.raw, err)
			}
			if scope != tc.wantScope || rel != tc.wantRel {
				t.Fatalf("ClassifyVirtualPath(%q) = (%v, %q), want (%v, %q)", tc.raw, scope, rel, tc.wantScope, tc.wantRel)
			}
		})
	}
}

func TestFormatVirtualDisplayPath(t *testing.T) {
	t.Parallel()

	if got := FormatVirtualDisplayPath(VirtualArtifacts, "plan.md"); got != "@artifacts/plan.md" {
		t.Fatalf("got %q", got)
	}
	if got := FormatVirtualDisplayPath(VirtualArtifacts, "."); got != "@artifacts" {
		t.Fatalf("got %q", got)
	}
	if got := FormatVirtualDisplayPath(VirtualScratch, "dir/helper.py"); got != "@scratch/dir/helper.py" {
		t.Fatalf("got %q", got)
	}
	if got := FormatVirtualDisplayPath(VirtualNone, "a/b.go"); got != "a/b.go" {
		t.Fatalf("got %q", got)
	}
}
