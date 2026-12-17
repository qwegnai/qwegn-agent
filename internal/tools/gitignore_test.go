package tools

import (
	"os"
	"path/filepath"
	"testing"
)

func TestGitignoreMatcher(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	gi := `
# Comment
*.log
!important.log
build/
/rootonly.txt
docs/**/*.tmp
`
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(gi), 0o600); err != nil {
		t.Fatalf("write .gitignore: %v", err)
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer func() { _ = root.Close() }()

	m := LoadGitignore(root)

	tests := []struct {
		path  string
		isDir bool
		want  bool
	}{
		{path: ".git/config", isDir: false, want: true},
		{path: "app.log", isDir: false, want: true},
		{path: "sub/app.log", isDir: false, want: true},
		{path: "important.log", isDir: false, want: false},
		{path: "build", isDir: true, want: true},
		{path: "build/output.bin", isDir: false, want: true},
		{path: "rootonly.txt", isDir: false, want: true},
		{path: "nested/rootonly.txt", isDir: false, want: false},
		{path: "docs/a/b/c.tmp", isDir: false, want: true},
		{path: "main.go", isDir: false, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			t.Parallel()
			if got := m.Match(tt.path, tt.isDir); got != tt.want {
				t.Errorf("Match(%q, %v) = %v, want %v", tt.path, tt.isDir, got, tt.want)
			}
		})
	}
}
