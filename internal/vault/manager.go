package vault

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/store"
)

// Store is the narrow store.Store contract consumed by Manager.
type Store interface {
	CreateVaultSecret(ctx context.Context, sec store.VaultSecret) (store.VaultSecret, error)
	GetVaultSecret(ctx context.Context, id string) (store.VaultSecret, error)
	GetVaultSecretByName(ctx context.Context, name string) (store.VaultSecret, error)
	ListVaultSecrets(ctx context.Context) ([]store.VaultSecret, error)
	CountVaultSecrets(ctx context.Context) (int, error)
	UpdateVaultSecret(ctx context.Context, sec store.VaultSecret, disableAutos bool, pauseReason string) (store.VaultSecret, []string, error)
	DeleteVaultSecret(ctx context.Context, id, pauseReason string) (store.VaultSecret, []string, error)
	TouchVaultSecretLastUsed(ctx context.Context, secID string) error
	AppendVaultAudit(ctx context.Context, e store.VaultAuditEntry) error
	ListVaultAudit(ctx context.Context, secretID string, limit int) ([]store.VaultAuditEntry, error)
}

// Manager coordinates the KEK provider, envelope encryption, CRUD, runtime resolution, and audit logging.
type Manager struct {
	mu     sync.RWMutex
	store  Store
	kp     *KeyProvider
	kek    []byte
	status VaultStatus
}

// NewManager opens the Vault using kp and checks existing row count to prevent silent key downgrades.
func NewManager(ctx context.Context, st Store, kp *KeyProvider) (*Manager, error) {
	if st == nil || kp == nil {
		return nil, errors.New("vault: store and key provider are required")
	}
	count, err := st.CountVaultSecrets(ctx)
	if err != nil {
		return nil, fmt.Errorf("vault: count existing secrets: %w", err)
	}
	m := &Manager{store: st, kp: kp}
	kek, status, loadErr := kp.LoadOrInit(ctx, count)
	m.status = status
	if loadErr != nil {
		return m, nil //nolint:nilerr // stay constructed in locked state so UI surfaces badge without boot-looping
	}
	m.kek = kek
	return m, nil
}

// Close zeros the cached master KEK in RAM.
func (m *Manager) Close() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	clear(m.kek)
	m.kek = nil
	m.status.Locked = true
	m.mu.Unlock()
	return nil
}

// Status returns the current KEK backend and lock state.
func (m *Manager) Status() VaultStatus {
	if m == nil {
		return VaultStatus{Backend: BackendFile, Locked: true, StatusReason: "DISABLED"}
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.status
}

func (m *Manager) unlockedKEK() ([]byte, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.status.Locked || len(m.kek) != 32 {
		return nil, ErrVaultLocked
	}
	cp := make([]byte, 32)
	copy(cp, m.kek)
	return cp, nil
}

// ListMetadata returns non-secret metadata for all secrets.
func (m *Manager) ListMetadata(ctx context.Context) ([]SecretMetadata, error) {
	rows, err := m.store.ListVaultSecrets(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]SecretMetadata, 0, len(rows))
	for _, r := range rows {
		out = append(out, toMetadata(r))
	}
	return out, nil
}

// GetMetadata returns non-secret metadata for one secret by ID.
func (m *Manager) GetMetadata(ctx context.Context, id string) (SecretMetadata, error) {
	row, err := m.store.GetVaultSecret(ctx, id)
	if err != nil {
		return SecretMetadata{}, err
	}
	return toMetadata(row), nil
}

// GetMetadataByName returns non-secret metadata for one secret by canonical name.
func (m *Manager) GetMetadataByName(ctx context.Context, name string) (SecretMetadata, error) {
	row, err := m.store.GetVaultSecretByName(ctx, name)
	if err != nil {
		return SecretMetadata{}, err
	}
	return toMetadata(row), nil
}

// Create seals and stores a new secret blindly, writing a sanitized audit record.
func (m *Manager) Create(ctx context.Context, in CreateInput, actorKind, actorID string) (SecretMetadata, error) {
	kek, err := m.unlockedKEK()
	if err != nil {
		return SecretMetadata{}, err
	}
	defer clear(kek)

	norm, err := normalizeCreateInput(in)
	if err != nil {
		return SecretMetadata{}, err
	}
	id := store.NewID()
	valBytes := []byte(in.Value)
	defer clear(valBytes)

	ct, nonce, err := SealSecret(kek, valBytes, id, norm.Name, 1, ExposureMode(norm.ExposureMode))
	if err != nil {
		return SecretMetadata{}, err
	}
	norm.ID = id
	norm.Ciphertext = ct
	norm.Nonce = nonce
	norm.KeyVersion = 1

	created, err := m.store.CreateVaultSecret(ctx, norm)
	if err != nil {
		return SecretMetadata{}, err
	}
	_ = m.store.AppendVaultAudit(ctx, store.VaultAuditEntry{
		SecretID:   &created.ID,
		SecretName: created.Name,
		ActorKind:  defaultActor(actorKind),
		ActorID:    actorID,
		Action:     "create",
		Target:     created.ExposureMode,
		Reason:     "OK",
	})
	return toMetadata(created), nil
}

// Rotate blindly replaces a secret value, incrementing key_version without returning an unchanged oracle.
func (m *Manager) Rotate(ctx context.Context, id, newValue, actorKind, actorID string) (SecretMetadata, error) {
	kek, err := m.unlockedKEK()
	if err != nil {
		return SecretMetadata{}, err
	}
	defer clear(kek)

	curr, err := m.store.GetVaultSecret(ctx, id)
	if err != nil {
		return SecretMetadata{}, err
	}
	valBytes := []byte(newValue)
	defer clear(valBytes)

	nextVer := curr.KeyVersion + 1
	ct, nonce, err := SealSecret(kek, valBytes, curr.ID, curr.Name, nextVer, ExposureMode(curr.ExposureMode))
	if err != nil {
		return SecretMetadata{}, err
	}
	curr.Ciphertext = ct
	curr.Nonce = nonce
	curr.KeyVersion = nextVer

	updated, _, err := m.store.UpdateVaultSecret(ctx, curr, false, "")
	if err != nil {
		return SecretMetadata{}, err
	}
	_ = m.store.AppendVaultAudit(ctx, store.VaultAuditEntry{
		SecretID:   &updated.ID,
		SecretName: updated.Name,
		ActorKind:  defaultActor(actorKind),
		ActorID:    actorID,
		Action:     "rotate",
		Target:     updated.ExposureMode,
		Reason:     "OK",
	})
	return toMetadata(updated), nil
}

// UpdateMeta edits metadata, re-sealing atomically when exposure_mode changes and auto-disabling
// referencing automations if exposure_mode, allowed_hosts, or allowed_bins widen.
func (m *Manager) UpdateMeta(ctx context.Context, id string, patch MetaPatch, actorKind, actorID string) (SecretMetadata, []string, error) {
	kek, err := m.unlockedKEK()
	if err != nil {
		return SecretMetadata{}, nil, err
	}
	defer clear(kek)

	curr, err := m.store.GetVaultSecret(ctx, id)
	if err != nil {
		return SecretMetadata{}, nil, err
	}
	prevMode := ExposureMode(curr.ExposureMode)
	prevHosts := slices.Clone(curr.AllowedHosts)
	prevBins := slices.Clone(curr.AllowedBins)

	if err := applyMetaPatch(&curr, patch); err != nil {
		return SecretMetadata{}, nil, err
	}
	widened := isWidened(prevMode, prevHosts, prevBins, ExposureMode(curr.ExposureMode), curr.AllowedHosts, curr.AllowedBins)

	if ExposureMode(curr.ExposureMode) != prevMode {
		plain, err := OpenSecret(kek, curr.Ciphertext, curr.Nonce, curr.ID, curr.Name, curr.KeyVersion, prevMode)
		if err != nil {
			return SecretMetadata{}, nil, err
		}
		defer clear(plain)
		nextVer := curr.KeyVersion + 1
		ct, nonce, err := SealSecret(kek, plain, curr.ID, curr.Name, nextVer, ExposureMode(curr.ExposureMode))
		if err != nil {
			return SecretMetadata{}, nil, err
		}
		curr.Ciphertext = ct
		curr.Nonce = nonce
		curr.KeyVersion = nextVer
	}

	updated, affected, err := m.store.UpdateVaultSecret(ctx, curr, widened, "Secret policy changed; review and re-enable")
	if err != nil {
		return SecretMetadata{}, nil, err
	}
	_ = m.store.AppendVaultAudit(ctx, store.VaultAuditEntry{
		SecretID:   &updated.ID,
		SecretName: updated.Name,
		ActorKind:  defaultActor(actorKind),
		ActorID:    actorID,
		Action:     "update_meta",
		Target:     updated.ExposureMode,
		Reason:     "OK",
	})
	return toMetadata(updated), affected, nil
}

// Delete removes a secret, revokes stale grants, and disables referencing automations.
func (m *Manager) Delete(ctx context.Context, id, actorKind, actorID string) ([]string, error) {
	deleted, affected, err := m.store.DeleteVaultSecret(ctx, id, "Referenced secret deleted; review and re-enable")
	if err != nil {
		return nil, err
	}
	_ = m.store.AppendVaultAudit(ctx, store.VaultAuditEntry{
		SecretID:   nil,
		SecretName: deleted.Name,
		ActorKind:  defaultActor(actorKind),
		ActorID:    actorID,
		Action:     "delete",
		Target:     deleted.ExposureMode,
		Reason:     "OK",
	})
	return affected, nil
}

// ListAudit returns up to 50 sanitized audit log entries for secretID.
func (m *Manager) ListAudit(ctx context.Context, secretID string, limit int) ([]AuditEntry, error) {
	rows, err := m.store.ListVaultAudit(ctx, secretID, limit)
	if err != nil {
		return nil, err
	}
	out := make([]AuditEntry, 0, len(rows))
	for _, r := range rows {
		out = append(out, AuditEntry{
			ID:         r.ID,
			SecretID:   r.SecretID,
			SecretName: r.SecretName,
			ActorKind:  r.ActorKind,
			ActorID:    r.ActorID,
			Action:     r.Action,
			Target:     r.Target,
			Reason:     r.Reason,
			CreatedAt:  r.CreatedAt,
		})
	}
	return out, nil
}

// ResolveForHTTP decrypts an http-mode secret after verifying targetHost against allowed_hosts.
// Caller must call clear() on the returned byte slice.
func (m *Manager) ResolveForHTTP(ctx context.Context, name, targetURL, actorKind, actorID string) ([]byte, SecretMetadata, error) {
	sec, err := m.store.GetVaultSecretByName(ctx, name)
	if err != nil {
		return nil, SecretMetadata{}, err
	}
	u, err := url.Parse(targetURL)
	if err != nil || !strings.EqualFold(u.Scheme, "https") {
		m.recordAudit(ctx, sec, actorKind, actorID, "denied", sanitizeAuditURL(targetURL), "SCHEME_DENIED")
		return nil, SecretMetadata{}, fmt.Errorf("%w: vault_http requires https URL", ErrHostDenied)
	}
	if sec.ExposureMode != string(ExposureHTTP) {
		m.recordAudit(ctx, sec, actorKind, actorID, "denied", sanitizeAuditURL(targetURL), "MODE_MISMATCH")
		return nil, SecretMetadata{}, fmt.Errorf("%w: secret %q is mode %q, not http", ErrInvalidSecret, name, sec.ExposureMode)
	}
	host := strings.ToLower(u.Hostname())
	allowed := false
	for _, pat := range sec.AllowedHosts {
		if MatchAllowedHost(pat, host) {
			allowed = true
			break
		}
	}
	if !allowed {
		m.recordAudit(ctx, sec, actorKind, actorID, "denied", sanitizeAuditURL(targetURL), "HOST_DENIED")
		return nil, SecretMetadata{}, fmt.Errorf("%w: %q is not allowed for secret %q", ErrHostDenied, host, name)
	}
	kek, err := m.unlockedKEK()
	if err != nil {
		return nil, SecretMetadata{}, err
	}
	defer clear(kek)
	plain, err := OpenSecret(kek, sec.Ciphertext, sec.Nonce, sec.ID, sec.Name, sec.KeyVersion, ExposureMode(sec.ExposureMode))
	if err != nil {
		return nil, SecretMetadata{}, err
	}
	_ = m.store.TouchVaultSecretLastUsed(ctx, sec.ID)
	m.recordAudit(ctx, sec, actorKind, actorID, "inject_http", sanitizeAuditURL(targetURL), "OK")
	return plain, toMetadata(sec), nil
}

// OpenPipeFD decrypts a pipe_fd secret and streams it over a deadline-bounded anonymous OS pipe.
// Returns the read end (caller transfers ownership to sandbox.ShellRequest.ExtraFiles) and the raw
// secret bytes for pre-injection redaction (caller must clear()).
func (m *Manager) OpenPipeFD(ctx context.Context, name, binary, actorKind, actorID string, writeTimeout time.Duration) (*os.File, []byte, SecretMetadata, error) {
	sec, err := m.store.GetVaultSecretByName(ctx, name)
	if err != nil {
		return nil, nil, SecretMetadata{}, err
	}
	if sec.ExposureMode != string(ExposurePipeFD) {
		m.recordAudit(ctx, sec, actorKind, actorID, "denied", binary, "MODE_MISMATCH")
		return nil, nil, SecretMetadata{}, fmt.Errorf("%w: secret %q is mode %q, not pipe_fd", ErrInvalidSecret, name, sec.ExposureMode)
	}
	if !isAllowedBinary(sec.AllowedBins, binary) {
		m.recordAudit(ctx, sec, actorKind, actorID, "denied", binary, "BIN_DENIED")
		return nil, nil, SecretMetadata{}, fmt.Errorf("%w: binary %q not allowed for %q", ErrBinaryDenied, binary, name)
	}
	kek, err := m.unlockedKEK()
	if err != nil {
		return nil, nil, SecretMetadata{}, err
	}
	defer clear(kek)
	plain, err := OpenSecret(kek, sec.Ciphertext, sec.Nonce, sec.ID, sec.Name, sec.KeyVersion, ExposureMode(sec.ExposureMode))
	if err != nil {
		return nil, nil, SecretMetadata{}, err
	}
	if len(plain) > MaxPipeFDPayloadBytes {
		clear(plain)
		return nil, nil, SecretMetadata{}, ErrPayloadTooLarge
	}
	r, w, err := os.Pipe()
	if err != nil {
		clear(plain)
		return nil, nil, SecretMetadata{}, fmt.Errorf("vault: create pipe_fd: %w", err)
	}
	pipeCopy := make([]byte, len(plain))
	copy(pipeCopy, plain)
	if writeTimeout <= 0 {
		writeTimeout = 10 * time.Second
	}
	go func() {
		defer func() {
			clear(pipeCopy)
			_ = w.Close()
		}()
		_ = w.SetWriteDeadline(time.Now().Add(writeTimeout))
		done := make(chan struct{})
		defer close(done)
		go func() {
			select {
			case <-ctx.Done():
				_ = w.SetWriteDeadline(time.Now())
			case <-done:
			}
		}()
		_, _ = w.Write(pipeCopy)
	}()
	_ = m.store.TouchVaultSecretLastUsed(ctx, sec.ID)
	m.recordAudit(ctx, sec, actorKind, actorID, "inject_pipe", binary, "OK")
	return r, plain, toMetadata(sec), nil
}

// ResolveForEnv decrypts an env-mode secret after checking allowed_bins (optional when empty for legacy MCP).
func (m *Manager) ResolveForEnv(ctx context.Context, name, binary, actorKind, actorID string, requireBin bool) ([]byte, SecretMetadata, error) {
	sec, err := m.store.GetVaultSecretByName(ctx, name)
	if err != nil {
		return nil, SecretMetadata{}, err
	}
	if sec.ExposureMode != string(ExposureEnv) {
		m.recordAudit(ctx, sec, actorKind, actorID, "denied", binary, "MODE_MISMATCH")
		return nil, SecretMetadata{}, fmt.Errorf("%w: secret %q is mode %q, not env", ErrInvalidSecret, name, sec.ExposureMode)
	}
	if requireBin || len(sec.AllowedBins) > 0 {
		if !isAllowedBinary(sec.AllowedBins, binary) {
			m.recordAudit(ctx, sec, actorKind, actorID, "denied", binary, "BIN_DENIED")
			return nil, SecretMetadata{}, fmt.Errorf("%w: binary %q not allowed for %q", ErrBinaryDenied, binary, name)
		}
	}
	kek, err := m.unlockedKEK()
	if err != nil {
		return nil, SecretMetadata{}, err
	}
	defer clear(kek)
	plain, err := OpenSecret(kek, sec.Ciphertext, sec.Nonce, sec.ID, sec.Name, sec.KeyVersion, ExposureMode(sec.ExposureMode))
	if err != nil {
		return nil, SecretMetadata{}, err
	}
	_ = m.store.TouchVaultSecretLastUsed(ctx, sec.ID)
	m.recordAudit(ctx, sec, actorKind, actorID, "inject_env", binary, "OK")
	return plain, toMetadata(sec), nil
}

// ResolveSecretRef resolves a secret://NAME reference for external MCP config (returns "" error if missing).
func (m *Manager) ResolveSecretRef(ctx context.Context, ref, serverName string) (string, error) {
	name, ok := strings.CutPrefix(strings.TrimSpace(ref), "secret://")
	if !ok {
		return ref, nil
	}
	if err := ValidateSecretName(name); err != nil {
		return "", err
	}
	sec, err := m.store.GetVaultSecretByName(ctx, name)
	if err != nil {
		return "", err
	}
	kek, err := m.unlockedKEK()
	if err != nil {
		return "", err
	}
	defer clear(kek)
	plain, err := OpenSecret(kek, sec.Ciphertext, sec.Nonce, sec.ID, sec.Name, sec.KeyVersion, ExposureMode(sec.ExposureMode))
	if err != nil {
		return "", err
	}
	defer clear(plain)
	_ = m.store.TouchVaultSecretLastUsed(ctx, sec.ID)
	m.recordAudit(ctx, sec, "mcp", serverName, "inject_env", serverName, "OK")
	return string(plain), nil
}

func (m *Manager) recordAudit(ctx context.Context, sec store.VaultSecret, actorKind, actorID, action, target, reason string) {
	_ = m.store.AppendVaultAudit(ctx, store.VaultAuditEntry{
		SecretID:   &sec.ID,
		SecretName: sec.Name,
		ActorKind:  defaultActor(actorKind),
		ActorID:    actorID,
		Action:     action,
		Target:     target,
		Reason:     reason,
	})
}

func sanitizeAuditURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host) + u.Path
}

func isAllowedBinary(allowlist []string, bin string) bool {
	if len(allowlist) == 0 || IsInterpreterBinary(bin) {
		return false
	}
	base := bin
	if idx := strings.LastIndex(base, "/"); idx >= 0 {
		base = base[idx+1:]
	}
	return slices.Contains(allowlist, base)
}

func normalizeCreateInput(in CreateInput) (store.VaultSecret, error) {
	name := strings.TrimSpace(in.Name)
	if err := ValidateSecretName(name); err != nil {
		return store.VaultSecret{}, err
	}
	mode := in.ExposureMode
	if mode == "" {
		mode = ExposureHTTP
	}
	if err := ValidateExposureMode(mode); err != nil {
		return store.VaultSecret{}, err
	}
	scope, wsPath, err := normalizeScope(in.Scope, in.WorkspacePath)
	if err != nil {
		return store.VaultSecret{}, err
	}
	hosts, bins, err := normalizeHostsAndBins(in.AllowedHosts, in.AllowedBins)
	if err != nil {
		return store.VaultSecret{}, err
	}
	headerName, headerFormat, err := normalizeHeaderConfig(in.HeaderName, in.HeaderFormat)
	if err != nil {
		return store.VaultSecret{}, err
	}
	return store.VaultSecret{
		Name: name, Description: strings.TrimSpace(in.Description), ExposureMode: string(mode),
		Scope: scope, WorkspacePath: wsPath, AllowedHosts: hosts, AllowedBins: bins,
		HeaderName: headerName, HeaderFormat: headerFormat,
	}, nil
}

func normalizeScope(rawScope, rawWS string) (scope, wsPath string, err error) {
	scope = strings.TrimSpace(rawScope)
	if scope == "" {
		scope = "global"
	}
	if scope != "global" && scope != "workspace" {
		return "", "", fmt.Errorf("%w: scope must be global or workspace", ErrInvalidSecret)
	}
	wsPath = strings.TrimSpace(rawWS)
	if scope == "workspace" && wsPath == "" {
		return "", "", fmt.Errorf("%w: workspace scope requires workspace_path", ErrInvalidSecret)
	}
	return scope, wsPath, nil
}

func normalizeHostsAndBins(rawHosts, rawBins []string) (hosts, bins []string, err error) {
	hosts, err = normalizeHosts(rawHosts)
	if err != nil {
		return nil, nil, err
	}
	bins, err = normalizeBins(rawBins)
	if err != nil {
		return nil, nil, err
	}
	return hosts, bins, nil
}

func normalizeHeaderConfig(rawName, rawFormat string) (headerName, headerFormat string, err error) {
	headerName = strings.TrimSpace(rawName)
	if headerName == "" {
		headerName = "Authorization"
	}
	if err := ValidateHeaderName(headerName); err != nil {
		return "", "", err
	}
	headerFormat = rawFormat
	if headerFormat == "" {
		headerFormat = "Bearer {secret}"
	}
	if err := ValidateHeaderFormat(headerFormat); err != nil {
		return "", "", err
	}
	return headerName, headerFormat, nil
}

func applyMetaPatch(curr *store.VaultSecret, p MetaPatch) error {
	if p.Description != nil {
		curr.Description = strings.TrimSpace(*p.Description)
	}
	if err := applyModeAndScopePatch(curr, p); err != nil {
		return err
	}
	if err := applyAllowlistPatch(curr, p); err != nil {
		return err
	}
	return applyHeaderPatch(curr, p)
}

func applyModeAndScopePatch(curr *store.VaultSecret, p MetaPatch) error {
	if p.ExposureMode != nil {
		if err := ValidateExposureMode(*p.ExposureMode); err != nil {
			return err
		}
		curr.ExposureMode = string(*p.ExposureMode)
	}
	rawScope := curr.Scope
	if p.Scope != nil {
		rawScope = *p.Scope
	}
	rawWS := curr.WorkspacePath
	if p.WorkspacePath != nil {
		rawWS = *p.WorkspacePath
	}
	scope, wsPath, err := normalizeScope(rawScope, rawWS)
	if err != nil {
		return err
	}
	curr.Scope = scope
	curr.WorkspacePath = wsPath
	return nil
}

func applyAllowlistPatch(curr *store.VaultSecret, p MetaPatch) error {
	if p.AllowedHosts != nil {
		hosts, err := normalizeHosts(*p.AllowedHosts)
		if err != nil {
			return err
		}
		curr.AllowedHosts = hosts
	}
	if p.AllowedBins != nil {
		bins, err := normalizeBins(*p.AllowedBins)
		if err != nil {
			return err
		}
		curr.AllowedBins = bins
	}
	return nil
}

func applyHeaderPatch(curr *store.VaultSecret, p MetaPatch) error {
	if p.HeaderName != nil {
		hn := strings.TrimSpace(*p.HeaderName)
		if err := ValidateHeaderName(hn); err != nil {
			return err
		}
		curr.HeaderName = hn
	}
	if p.HeaderFormat != nil {
		if err := ValidateHeaderFormat(*p.HeaderFormat); err != nil {
			return err
		}
		curr.HeaderFormat = *p.HeaderFormat
	}
	return nil
}

func normalizeHosts(raw []string) ([]string, error) {
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, r := range raw {
		h, err := ValidateAllowedHost(r)
		if err != nil {
			return nil, err
		}
		if _, ok := seen[h]; !ok {
			seen[h] = struct{}{}
			out = append(out, h)
		}
	}
	slices.Sort(out)
	return out, nil
}

func normalizeBins(raw []string) ([]string, error) {
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, r := range raw {
		b, err := ValidateAllowedBin(r)
		if err != nil {
			return nil, err
		}
		if _, ok := seen[b]; !ok {
			seen[b] = struct{}{}
			out = append(out, b)
		}
	}
	slices.Sort(out)
	return out, nil
}

func modeRank(m ExposureMode) int {
	switch m {
	case ExposureHTTP:
		return 1
	case ExposurePipeFD:
		return 2
	case ExposureEnv:
		return 3
	default:
		return 9
	}
}

func isWidened(prevMode ExposureMode, prevHosts, prevBins []string, nextMode ExposureMode, nextHosts, nextBins []string) bool {
	if modeRank(nextMode) > modeRank(prevMode) {
		return true
	}
	for _, h := range nextHosts {
		if !slices.Contains(prevHosts, h) {
			return true
		}
	}
	for _, b := range nextBins {
		if !slices.Contains(prevBins, b) {
			return true
		}
	}
	return false
}

func defaultActor(kind string) string {
	if kind == "" {
		return "user"
	}
	return kind
}

func toMetadata(s store.VaultSecret) SecretMetadata {
	hosts := s.AllowedHosts
	if hosts == nil {
		hosts = []string{}
	}
	bins := s.AllowedBins
	if bins == nil {
		bins = []string{}
	}
	return SecretMetadata{
		ID:            s.ID,
		Name:          s.Name,
		Description:   s.Description,
		ExposureMode:  ExposureMode(s.ExposureMode),
		Scope:         s.Scope,
		WorkspacePath: s.WorkspacePath,
		AllowedHosts:  hosts,
		AllowedBins:   bins,
		HeaderName:    s.HeaderName,
		HeaderFormat:  s.HeaderFormat,
		KeyVersion:    s.KeyVersion,
		CreatedAt:     s.CreatedAt,
		UpdatedAt:     s.UpdatedAt,
		LastUsedAt:    s.LastUsedAt,
	}
}
