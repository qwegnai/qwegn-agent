package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

const expectedImportSource = "qwg.webui.chats.v1"

type importEnvelopeRequest struct {
	Source       string            `json:"source"`
	SkipExisting *bool             `json:"skip_existing"`
	Sessions     []json.RawMessage `json:"sessions"`
}

// legacyChatSession intentionally omits DisallowUnknownFields() so unknown browser UI keys
// (presetId, harnessEnabled, useMemoryPackHarness, isStreaming, etc.) are ignored cleanly.
type legacyChatSession struct {
	ID            string            `json:"id"`
	Title         string            `json:"title"`
	SystemPrompt  string            `json:"systemPrompt"`
	WorkspacePath string            `json:"workspacePath"`
	Params        *legacyChatParams `json:"params"`
	Messages      []legacyChatMsg   `json:"messages"`
	CreatedAt     int64             `json:"createdAt"`
	UpdatedAt     int64             `json:"updatedAt"`
}

type legacyChatParams struct {
	Temperature     *float64 `json:"temperature"`
	ReasoningEffort string   `json:"reasoningEffort"`
}

type legacyChatMsg struct {
	ID         string            `json:"id"`
	Role       string            `json:"role"`
	Content    string            `json:"content"`
	Reasoning  string            `json:"reasoning"`
	ToolCalls  []json.RawMessage `json:"toolCalls"`
	ToolCallID string            `json:"toolCallId"`
	ToolName   string            `json:"toolName"`
	Images     []legacyMediaItem `json:"images"`
	Videos     []legacyMediaItem `json:"videos"`
	CreatedAt  int64             `json:"createdAt"`
}

type legacyMediaItem struct {
	Name    string `json:"name"`
	DataURL string `json:"dataUrl"`
}

func (s *Server) handleImportSessions(w http.ResponseWriter, r *http.Request) {
	var env importEnvelopeRequest
	if !decodeStrictJSON(w, r, largeMaxBodyBytes, false, &env) {
		return
	}
	if env.Source != expectedImportSource {
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "IMPORT_INVALID", "Unsupported import source; expected qwg.webui.chats.v1.", nil)
		return
	}
	skipExisting := true
	if env.SkipExisting != nil {
		skipExisting = *env.SkipExisting
	}

	settings := s.settings.Get()
	defaultMode := settings.Ergonomic.DefaultApprovalMode
	if !defaultMode.IsUIAllowed() {
		defaultMode = config.ModeSandboxAuto
	}

	sessions := make([]store.Session, 0, len(env.Sessions))
	msgsBySession := make(map[string][]store.Message, len(env.Sessions))
	partsByMsg := make(map[string][]store.MessagePart)
	warnings := make([]store.ImportWarning, 0)

	for i, rawSess := range env.Sessions {
		var legacy legacyChatSession
		if err := json.Unmarshal(rawSess, &legacy); err != nil {
			writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "IMPORT_INVALID", fmt.Sprintf("Malformed legacy session at index %d.", i), nil)
			return
		}
		sess, msgs, msgParts, sessWarnings := s.convertLegacySession(r.Context(), legacy, defaultMode, settings.Locked.AllowedWorkspaceRoots)
		sessions = append(sessions, sess)
		msgsBySession[sess.ID] = msgs
		maps.Copy(partsByMsg, msgParts)
		warnings = append(warnings, sessWarnings...)
	}

	res, err := s.store.ImportChats(r.Context(), sessions, msgsBySession, partsByMsg, skipExisting)
	if err != nil {
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "STORE_ERROR", "Failed to import legacy chats.", nil)
		return
	}
	res.Warnings = append(warnings, res.Warnings...)

	type importedDTO struct {
		SourceID     string `json:"source_id"`
		SessionID    string `json:"session_id"`
		Title        string `json:"title"`
		MessageCount int    `json:"message_count"`
	}
	type skippedDTO struct {
		SourceID  string `json:"source_id"`
		SessionID string `json:"session_id"`
		Reason    string `json:"reason"`
	}
	type warningDTO struct {
		SourceID string `json:"source_id"`
		Message  string `json:"message"`
	}

	outImported := make([]importedDTO, 0, len(res.Imported))
	for _, item := range res.Imported {
		outImported = append(outImported, importedDTO{
			SourceID:     item.SourceID,
			SessionID:    item.SessionID,
			Title:        item.Title,
			MessageCount: item.MessageCount,
		})
	}
	outSkipped := make([]skippedDTO, 0, len(res.Skipped))
	for _, item := range res.Skipped {
		outSkipped = append(outSkipped, skippedDTO{
			SourceID:  item.SourceID,
			SessionID: item.SessionID,
			Reason:    item.Reason,
		})
	}
	outWarnings := make([]warningDTO, 0, len(res.Warnings))
	for _, item := range res.Warnings {
		outWarnings = append(outWarnings, warningDTO{
			SourceID: item.SourceID,
			Message:  item.Message,
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"imported": outImported,
		"skipped":  outSkipped,
		"warnings": outWarnings,
	})
}

func (s *Server) convertLegacySession(
	ctx context.Context,
	legacy legacyChatSession,
	defaultMode config.ApprovalMode,
	allowedRoots []string,
) (store.Session, []store.Message, map[string][]store.MessagePart, []store.ImportWarning) {
	var warnings []store.ImportWarning
	sourceID := strings.TrimSpace(legacy.ID)

	wsPath, wsWarn := resolveLegacyWorkspace(sourceID, legacy.WorkspacePath, allowedRoots)
	if wsWarn != nil {
		warnings = append(warnings, *wsWarn)
	}

	title := strings.TrimSpace(legacy.Title)
	if title == "" {
		title = "Imported Chat"
	}
	sysPrompt := legacy.SystemPrompt
	if len(sysPrompt) > config.MaxSystemPromptBytes {
		sysPrompt = sysPrompt[:config.MaxSystemPromptBytes]
	}

	sessID := store.NewID()
	var importSrcPtr *string
	if sourceID != "" {
		src := sourceID
		importSrcPtr = &src
	}
	createdAt, updatedAt := resolveLegacyTimestamps(s.nowFn().UTC(), legacy.CreatedAt, legacy.UpdatedAt)

	sess := store.Session{
		ID:             sessID,
		Title:          title,
		WorkspacePath:  wsPath,
		ApprovalMode:   defaultMode,
		SystemPrompt:   sysPrompt,
		ParamsJSON:     encodeLegacyParams(legacy.Params),
		ImportSourceID: importSrcPtr,
		Status:         store.SessionIdle,
		CreatedAt:      createdAt,
		UpdatedAt:      updatedAt,
	}

	msgs, partsByMsg, msgWarnings := s.buildLegacyMessages(ctx, sourceID, sessID, createdAt, legacy.Messages)
	warnings = append(warnings, msgWarnings...)
	return sess, msgs, partsByMsg, warnings
}

func resolveLegacyWorkspace(sourceID, rawWS string, allowedRoots []string) (string, *store.ImportWarning) {
	trimmed := strings.TrimSpace(rawWS)
	if trimmed == "" {
		return "", nil
	}
	canon, err := config.ValidateWorkspaceRoot(trimmed, allowedRoots)
	if err != nil {
		return "", &store.ImportWarning{
			SourceID: sourceID,
			Message:  "workspacePath denied; imported without workspace",
		}
	}
	return canon, nil
}

func resolveLegacyTimestamps(now time.Time, createdMS, updatedMS int64) (createdAt, updatedAt time.Time) {
	createdAt = now
	if createdMS > 0 {
		createdAt = time.UnixMilli(createdMS).UTC()
	}
	updatedAt = createdAt
	if updatedMS > 0 {
		updatedAt = time.UnixMilli(updatedMS).UTC()
	}
	return createdAt, updatedAt
}

func encodeLegacyParams(params *legacyChatParams) string {
	if params == nil {
		return "{}"
	}
	pMap := map[string]any{}
	if params.Temperature != nil && *params.Temperature >= 0 && *params.Temperature <= 2 {
		pMap["temperature"] = *params.Temperature
	}
	if effort := strings.TrimSpace(params.ReasoningEffort); effort != "" {
		pMap["reasoning_effort"] = effort
	}
	if raw, err := json.Marshal(pMap); err == nil {
		return string(raw)
	}
	return "{}"
}

func (s *Server) buildLegacyMessages(
	ctx context.Context,
	sourceID, sessID string,
	fallbackCreated time.Time,
	legacyMsgs []legacyChatMsg,
) ([]store.Message, map[string][]store.MessagePart, []store.ImportWarning) {
	msgs := make([]store.Message, 0, len(legacyMsgs))
	partsByMsg := make(map[string][]store.MessagePart, len(legacyMsgs))
	var warnings []store.ImportWarning

	for idx, lm := range legacyMsgs {
		role := normalizeLegacyRole(lm.Role)
		msgID := store.NewID()
		msgCreated := fallbackCreated
		if lm.CreatedAt > 0 {
			msgCreated = time.UnixMilli(lm.CreatedAt).UTC()
		}

		parts, mediaWarnings := s.convertLegacyParts(ctx, sourceID, msgID, role, lm)
		warnings = append(warnings, mediaWarnings...)
		if len(parts) == 0 {
			empty := ""
			parts = append(parts, store.MessagePart{
				ID:        store.NewID(),
				MessageID: msgID,
				Seq:       1,
				Kind:      store.PartText,
				TextBody:  &empty,
			})
		}

		msgs = append(msgs, store.Message{
			ID:              msgID,
			SessionID:       sessID,
			Seq:             idx + 1,
			Role:            role,
			CompactionState: store.CompactionActive,
			CreatedAt:       msgCreated,
		})
		partsByMsg[msgID] = parts
	}
	return msgs, partsByMsg, warnings
}

func (s *Server) convertLegacyParts(
	ctx context.Context,
	sourceID, msgID string,
	role store.MessageRole,
	lm legacyChatMsg,
) ([]store.MessagePart, []store.ImportWarning) {
	var (
		parts    []store.MessagePart
		warnings []store.ImportWarning
	)
	nextSeq := func() int { return len(parts) + 1 }

	if lm.Reasoning != "" {
		r := lm.Reasoning
		parts = append(parts, store.MessagePart{ID: store.NewID(), MessageID: msgID, Seq: nextSeq(), Kind: store.PartReasoning, TextBody: &r})
	}
	if role == store.RoleTool {
		c := lm.Content
		meta, _ := json.Marshal(map[string]any{"tool_call_id": lm.ToolCallID, "tool_name": lm.ToolName})
		metaStr := string(meta)
		parts = append(parts, store.MessagePart{ID: store.NewID(), MessageID: msgID, Seq: nextSeq(), Kind: store.PartToolResult, TextBody: &c, PayloadJSON: &metaStr})
	} else if lm.Content != "" {
		c := lm.Content
		parts = append(parts, store.MessagePart{ID: store.NewID(), MessageID: msgID, Seq: nextSeq(), Kind: store.PartText, TextBody: &c})
	}

	for _, rawTC := range lm.ToolCalls {
		if len(rawTC) == 0 {
			continue
		}
		tcStr := string(rawTC)
		parts = append(parts, store.MessagePart{ID: store.NewID(), MessageID: msgID, Seq: nextSeq(), Kind: store.PartToolCall, PayloadJSON: &tcStr})
	}

	allMedia := append(append([]legacyMediaItem(nil), lm.Images...), lm.Videos...)
	for _, media := range allMedia {
		part, warn := s.importLegacyDataURL(ctx, sourceID, msgID, nextSeq(), media)
		if warn != nil {
			warnings = append(warnings, *warn)
			continue
		}
		if part != nil {
			parts = append(parts, *part)
		}
	}
	return parts, warnings
}

func (s *Server) importLegacyDataURL(
	ctx context.Context,
	sourceID, msgID string,
	seq int,
	item legacyMediaItem,
) (*store.MessagePart, *store.ImportWarning) {
	mimeType, rawBytes, err := parseDataURL(item.DataURL)
	if err != nil {
		return nil, &store.ImportWarning{SourceID: sourceID, Message: "skipped invalid media dataUrl: " + err.Error()}
	}
	validMIME, err := loop.ValidateMediaBytes(mimeType, rawBytes)
	if err != nil {
		return nil, &store.ImportWarning{SourceID: sourceID, Message: "skipped unsupported or mismatched media attachment"}
	}
	blob, err := s.store.PutBlob(ctx, store.BlobPurposeMedia, validMIME, strings.TrimSpace(item.Name), rawBytes)
	if err != nil {
		return nil, &store.ImportWarning{SourceID: sourceID, Message: "failed to store imported media blob"}
	}
	meta, _ := json.Marshal(map[string]any{"mime": validMIME, "name": strings.TrimSpace(item.Name), "bytes": blob.Bytes})
	metaStr := string(meta)
	blobID := blob.SHA256
	return &store.MessagePart{
		ID:          store.NewID(),
		MessageID:   msgID,
		Seq:         seq,
		Kind:        store.PartBlob,
		PayloadJSON: &metaStr,
		BlobID:      &blobID,
	}, nil
}

func parseDataURL(raw string) (string, []byte, error) {
	trimmed := strings.TrimSpace(raw)
	rest, ok := strings.CutPrefix(trimmed, "data:")
	if !ok {
		return "", nil, fmt.Errorf("missing data: prefix")
	}
	header, encoded, ok := strings.Cut(rest, ",")
	if !ok {
		return "", nil, fmt.Errorf("missing data URL comma")
	}
	if !strings.HasSuffix(strings.ToLower(header), ";base64") {
		return "", nil, fmt.Errorf("data URL must be base64-encoded")
	}
	mimeType := strings.TrimSuffix(header, header[len(header)-len(";base64"):])
	if len(encoded) > (loop.MaxAttachmentBytes/3+2)*4+1024 {
		return "", nil, fmt.Errorf("media exceeds 16 MiB cap")
	}
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(encoded)
		if err != nil {
			return "", nil, err
		}
	}
	return mimeType, decoded, nil
}

func normalizeLegacyRole(role string) store.MessageRole {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "system":
		return store.RoleSystem
	case "assistant":
		return store.RoleAssistant
	case "tool":
		return store.RoleTool
	default:
		return store.RoleUser
	}
}
