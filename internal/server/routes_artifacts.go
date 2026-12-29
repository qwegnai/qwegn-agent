package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

type artifactController interface {
	ListArtifacts(ctx context.Context, sessionID string) (loop.ArtifactListResult, error)
	ListScratchFiles(ctx context.Context, sessionID string) ([]loop.ScratchFileDTO, bool, error)
	OpenArtifactContent(ctx context.Context, sessionID, artifactID string) (*loop.ArtifactContentHandle, error)
	OpenScratchContent(ctx context.Context, sessionID, relPath string) (*loop.ArtifactContentHandle, error)
	RedactArtifactText(sessionID, text string) (string, bool)
	DiffArtifact(ctx context.Context, sessionID, artifactID, againstWorkspace string) (loop.ArtifactDiffDTO, error)
	PromoteArtifact(ctx context.Context, sessionID, artifactID, destPath string, overwrite bool) (loop.PromoteResult, error)
	DeleteArtifact(ctx context.Context, sessionID, artifactID string) error
	DeleteScratchFile(ctx context.Context, sessionID, relPath string) error
}

func (s *Server) artifactsCtrl(w http.ResponseWriter, r *http.Request) (artifactController, bool) {
	ac, ok := s.loop.(artifactController)
	if !ok {
		writeAPIError(w, r, http.StatusNotImplemented, "server_error", "ARTIFACTS_UNAVAILABLE", "Artifacts controller is not available.", nil)
		return nil, false
	}
	return ac, true
}

const (
	artifactInlineRawCap = 16 * 1024 * 1024
	artifactCSPHeader    = "sandbox; default-src 'none'; img-src data:; media-src 'self'; style-src 'unsafe-inline'"
)

func (s *Server) registerArtifactRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/agent/sessions/{id}/artifacts", s.handleListArtifacts)
	mux.HandleFunc("GET /v1/agent/sessions/{id}/artifacts/{artifactId}/content", s.handleGetArtifactContent)
	mux.HandleFunc("GET /v1/agent/sessions/{id}/artifacts/{artifactId}/diff", s.handleGetArtifactDiff)
	mux.HandleFunc("POST /v1/agent/sessions/{id}/artifacts/{artifactId}/promote", s.handlePromoteArtifact)
	mux.HandleFunc("DELETE /v1/agent/sessions/{id}/artifacts/{artifactId}", s.handleDeleteArtifact)
	mux.HandleFunc("GET /v1/agent/sessions/{id}/scratch", s.handleListScratch)
	mux.HandleFunc("GET /v1/agent/sessions/{id}/scratch/content", s.handleGetScratchContent)
	mux.HandleFunc("DELETE /v1/agent/sessions/{id}/scratch", s.handleDeleteScratch)
}

func (s *Server) handleListArtifacts(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.artifactsCtrl(w, r)
	if !ok {
		return
	}
	res, err := ac.ListArtifacts(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeArtifactError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleListScratch(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.artifactsCtrl(w, r)
	if !ok {
		return
	}
	files, truncated, err := ac.ListScratchFiles(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeArtifactError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"files":     files,
		"truncated": truncated,
	})
}

func (s *Server) handleGetArtifactContent(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.artifactsCtrl(w, r)
	if !ok {
		return
	}
	sessionID := r.PathValue("id")
	handle, err := ac.OpenArtifactContent(r.Context(), sessionID, r.PathValue("artifactId"))
	if err != nil {
		s.writeArtifactError(w, r, err)
		return
	}
	defer handle.Close()
	s.serveArtifactHandle(w, r, ac, sessionID, handle)
}

func (s *Server) handleGetScratchContent(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.artifactsCtrl(w, r)
	if !ok {
		return
	}
	sessionID := r.PathValue("id")
	relPath := strings.TrimSpace(r.URL.Query().Get("path"))
	if relPath == "" {
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", "Query parameter 'path' is required.", nil)
		return
	}
	handle, err := ac.OpenScratchContent(r.Context(), sessionID, relPath)
	if err != nil {
		s.writeArtifactError(w, r, err)
		return
	}
	defer handle.Close()
	s.serveArtifactHandle(w, r, ac, sessionID, handle)
}

func (s *Server) serveArtifactHandle(w http.ResponseWriter, r *http.Request, ac artifactController, sessionID string, handle *loop.ArtifactContentHandle) {
	setArtifactSecurityHeaders(w, handle.SHA256)
	q := r.URL.Query()
	download := q.Get("download") == "1"
	raw := q.Get("raw") == "1"

	if isArtifactNotModified(r, handle.SHA256, download) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if download || raw {
		serveRawOrDownloadArtifact(w, r, handle, download)
		return
	}
	serveArtifactTextSlice(w, r, ac, sessionID, handle)
}

func isArtifactNotModified(r *http.Request, sha256Hex string, download bool) bool {
	if sha256Hex == "" || download {
		return false
	}
	return strings.TrimSpace(r.Header.Get("If-None-Match")) == `"`+sha256Hex+`"`
}

func serveRawOrDownloadArtifact(w http.ResponseWriter, r *http.Request, handle *loop.ArtifactContentHandle, download bool) {
	if !download && r.Header.Get("Range") == "" && handle.SizeBytes > artifactInlineRawCap {
		writeAPIError(w, r, http.StatusRequestEntityTooLarge, "invalid_request_error", "PAYLOAD_TOO_LARGE", "Artifact exceeds 16 MiB inline preview limit; use download=1.", nil)
		return
	}
	name := handle.Filename
	safeName := sanitizeDownloadFilename(&name, "artifact")
	disposition := "inline"
	if download {
		disposition = "attachment"
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf(`%s; filename="%s"`, disposition, safeName))
	w.Header().Set("Content-Type", handle.MIME)
	w.Header().Set("Accept-Ranges", "bytes")
	http.ServeContent(w, r, safeName, handle.ModTime, handle.File)
}

func serveArtifactTextSlice(w http.ResponseWriter, r *http.Request, ac artifactController, sessionID string, handle *loop.ArtifactContentHandle) {
	offset, limit, err := parseBlobRangeParams(r.URL.Query(), false)
	if err != nil {
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", err.Error(), nil)
		return
	}
	if offset > handle.SizeBytes {
		offset = handle.SizeBytes
	}
	if _, err := handle.File.Seek(offset, io.SeekStart); err != nil {
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "IO_ERROR", "Failed to seek artifact.", nil)
		return
	}
	buf, err := io.ReadAll(io.LimitReader(handle.File, limit))
	if err != nil {
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "IO_ERROR", "Failed to read artifact.", nil)
		return
	}
	hasMore := offset+int64(len(buf)) < handle.SizeBytes
	if hasMore {
		buf = trimTrailingIncompleteUTF8(buf)
	}
	text, redacted := ac.RedactArtifactText(sessionID, string(buf))
	out := []byte(text)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(out)))
	w.Header().Set("X-Blob-Total-Bytes", strconv.FormatInt(handle.SizeBytes, 10))
	w.Header().Set("X-Blob-Has-More", strconv.FormatBool(hasMore))
	w.Header().Set("X-Blob-Next-Offset", strconv.FormatInt(offset+int64(len(buf)), 10))
	if redacted {
		w.Header().Set("X-Qwg-Redacted", "1")
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out) //nolint:gosec // G705: Content-Type is text/plain; charset=utf-8 with nosniff and sandbox CSP.
}

func setArtifactSecurityHeaders(w http.ResponseWriter, sha256Hex string) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", artifactCSPHeader)
	w.Header().Set("Cache-Control", "private, max-age=3600")
	if sha256Hex != "" {
		w.Header().Set("ETag", `"`+sha256Hex+`"`)
	}
}

func trimTrailingIncompleteUTF8(b []byte) []byte {
	for i := 1; i <= 3 && i <= len(b); i++ {
		if utf8.RuneStart(b[len(b)-i]) {
			if !utf8.Valid(b[len(b)-i:]) {
				return b[:len(b)-i]
			}
			break
		}
	}
	return b
}

func (s *Server) handleGetArtifactDiff(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.artifactsCtrl(w, r)
	if !ok {
		return
	}
	against := r.URL.Query().Get("against_workspace")
	dto, err := ac.DiffArtifact(r.Context(), r.PathValue("id"), r.PathValue("artifactId"), against)
	if err != nil {
		s.writeArtifactError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, dto)
}

func (s *Server) handlePromoteArtifact(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.artifactsCtrl(w, r)
	if !ok {
		return
	}
	var req struct {
		DestPath  string `json:"dest_path"`
		Overwrite bool   `json:"overwrite"`
	}
	if !decodeStrictJSON(w, r, controlMaxBodyBytes, false, &req) {
		return
	}
	res, err := ac.PromoteArtifact(r.Context(), r.PathValue("id"), r.PathValue("artifactId"), req.DestPath, req.Overwrite)
	if err != nil {
		s.writeArtifactError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleDeleteArtifact(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.artifactsCtrl(w, r)
	if !ok {
		return
	}
	id := r.PathValue("artifactId")
	if err := ac.DeleteArtifact(r.Context(), r.PathValue("id"), id); err != nil {
		s.writeArtifactError(w, r, err)
		return
	}
	s.triggerAsyncBlobGC()
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

func (s *Server) handleDeleteScratch(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.artifactsCtrl(w, r)
	if !ok {
		return
	}
	relPath := strings.TrimSpace(r.URL.Query().Get("path"))
	if relPath == "" {
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", "Query parameter 'path' is required.", nil)
		return
	}
	if err := ac.DeleteScratchFile(r.Context(), r.PathValue("id"), relPath); err != nil {
		s.writeArtifactError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "path": relPath})
}

func (s *Server) writeArtifactError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeAPIError(w, r, http.StatusNotFound, "not_found_error", "NOT_FOUND", "Session or artifact not found.", nil)
	case errors.Is(err, loop.ErrArtifactNoWorkspace):
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "NO_WORKSPACE", err.Error(), nil)
	case errors.Is(err, loop.ErrArtifactBinary):
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "BINARY_FILE", err.Error(), nil)
	case errors.Is(err, loop.ErrArtifactBadPath):
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_PATH", err.Error(), nil)
	case errors.Is(err, loop.ErrArtifactSensitive):
		writeAPIError(w, r, http.StatusForbidden, "permission_error", "SENSITIVE_PATH", err.Error(), nil)
	case errors.Is(err, loop.ErrArtifactConflict):
		writeAPIError(w, r, http.StatusConflict, "conflict_error", "CONFLICT", err.Error(), nil)
	case errors.Is(err, loop.ErrArtifactTooLarge):
		writeAPIError(w, r, http.StatusRequestEntityTooLarge, "invalid_request_error", "PAYLOAD_TOO_LARGE", err.Error(), nil)
	default:
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "ARTIFACT_ERROR", "Artifact operation failed.", nil)
	}
}
