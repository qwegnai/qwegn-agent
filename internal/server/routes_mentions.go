package server

import (
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

const (
	maxMentionFilesScan   = 4000
	maxMentionFilesReturn = 40
	maxMentionChatsReturn = 25
)

func isSkippedMentionDir(name string) bool {
	switch name {
	case ".git", ".build", "node_modules", ".venv", ".venv-oracle", "out", "dist", "vendor":
		return true
	default:
		return false
	}
}

func (s *Server) handleSessionFiles(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sess, err := s.store.GetSession(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, r, http.StatusNotFound, "not_found_error", "SESSION_NOT_FOUND", "Session not found.", nil)
			return
		}
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "STORE_ERROR", "Failed to load session.", nil)
		return
	}

	ws := strings.TrimSpace(sess.WorkspacePath)
	if ws == "" {
		writeJSON(w, http.StatusOK, map[string]any{"files": []string{}, "workspace_root": ""})
		return
	}

	query := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	files := listWorkspaceMentionFiles(ws, query)
	writeJSON(w, http.StatusOK, map[string]any{
		"files":          files,
		"workspace_root": ws,
	})
}

func listWorkspaceMentionFiles(wsRoot, query string) []string {
	root, err := os.OpenRoot(wsRoot)
	if err != nil {
		return []string{}
	}
	defer func() { _ = root.Close() }()

	var prefixMatches, subMatches []string
	scanned := 0

	_ = fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil //nolint:nilerr // best-effort walk skipping unreadable entries
		}
		name := d.Name()
		if d.IsDir() {
			if path != "." && isSkippedMentionDir(name) {
				return fs.SkipDir
			}
			return nil
		}
		scanned++
		if scanned > maxMentionFilesScan {
			return fs.SkipAll
		}
		return collectMentionCandidate(filepath.ToSlash(path), name, query, &prefixMatches, &subMatches)
	})

	slices.Sort(prefixMatches)
	slices.Sort(subMatches)
	out := slices.Concat(prefixMatches, subMatches)
	if len(out) > maxMentionFilesReturn {
		return out[:maxMentionFilesReturn]
	}
	return out
}

func collectMentionCandidate(clean, baseName, query string, prefixMatches, subMatches *[]string) error {
	if query == "" {
		*prefixMatches = append(*prefixMatches, clean)
		if len(*prefixMatches) >= maxMentionFilesReturn {
			return fs.SkipAll
		}
		return nil
	}
	lowPath := strings.ToLower(clean)
	lowBase := strings.ToLower(baseName)
	if strings.HasPrefix(lowBase, query) || strings.HasPrefix(lowPath, query) {
		*prefixMatches = append(*prefixMatches, clean)
	} else if fuzzySubseqMatch(lowPath, query) || strings.Contains(lowPath, query) {
		*subMatches = append(*subMatches, clean)
	}
	return nil
}

func fuzzySubseqMatch(haystack, needle string) bool {
	if needle == "" {
		return true
	}
	hi := 0
	for ni := range len(needle) {
		ch := needle[ni]
		for hi < len(haystack) && haystack[hi] != ch {
			hi++
		}
		if hi >= len(haystack) {
			return false
		}
		hi++
	}
	return true
}

func (s *Server) projectNameIndex(r *http.Request) map[string]string {
	projNames := map[string]string{}
	if s.projects == nil {
		return projNames
	}
	if ps, err := s.projects.ListProjects(r.Context()); err == nil {
		for _, p := range ps {
			projNames[p.ID] = p.Name
		}
	}
	return projNames
}

func (s *Server) handleMentionSessions(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	curr, err := s.store.GetSession(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, r, http.StatusNotFound, "not_found_error", "SESSION_NOT_FOUND", "Session not found.", nil)
			return
		}
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "STORE_ERROR", "Failed to load session.", nil)
		return
	}

	page, err := s.store.ListSessions(r.Context(), store.SessionListFilter{
		Limit: 80,
		Query: strings.TrimSpace(r.URL.Query().Get("q")),
	})
	if err != nil {
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "STORE_ERROR", "Failed to list sessions.", nil)
		return
	}

	projNames := s.projectNameIndex(r)
	sameProj, others := partitionMentionSessions(curr, page.Sessions, projNames)
	combined := slices.Concat(sameProj, others)
	if len(combined) > maxMentionChatsReturn {
		combined = combined[:maxMentionChatsReturn]
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sessions": combined,
	})
}

func partitionMentionSessions(curr store.Session, sessions []store.Session, projNames map[string]string) (sameProj, others []map[string]any) {
	for _, sess := range sessions {
		if sess.ID == curr.ID {
			continue
		}
		projName := "Quick Chats"
		if sess.ProjectID != nil {
			if n, ok := projNames[*sess.ProjectID]; ok {
				projName = n
			}
		}
		dto := map[string]any{
			"id":             sess.ID,
			"title":          sess.Title,
			"project_id":     sess.ProjectID,
			"project_name":   projName,
			"workspace_root": sess.WorkspacePath,
			"updated_at":     loop.FormatTime(sess.UpdatedAt),
		}
		if curr.ProjectID != nil && sess.ProjectID != nil && *curr.ProjectID == *sess.ProjectID {
			sameProj = append(sameProj, dto)
		} else {
			others = append(others, dto)
		}
	}
	return sameProj, others
}
