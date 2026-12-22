package vault

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

const (
	keyrefFileName       = "vault.keyref"
	fileMasterKeyName    = "vault_master.key"
	keychainServiceName  = "ai.qwegn.agent.vault"
	timeMachineXattrName = "com.apple.metadata:com_apple_backup_excludeItem"
)

// Minimal binary plist encoding `<true/>` for macOS Time Machine exclusion.
const timeMachineExcludePlist = "bplist00\x09\x08\x00\x00\x00\x00\x00\x00\x01\x01\x00\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x09"

// KeyRef mirrors <dataDir>/vault.keyref (0o600, O_NOFOLLOW).
type KeyRef struct {
	Version   int         `json:"version"`
	Backend   BackendKind `json:"backend"`
	Service   string      `json:"service,omitempty"`
	Account   string      `json:"account,omitempty"`
	DataDir   string      `json:"data_dir"`
	CreatedAt time.Time   `json:"created_at"`
}

// KeyStore is the narrow macOS Keychain backend interface used by KeyProvider.
type KeyStore interface {
	ReadKEK(ctx context.Context, service, account string) ([]byte, error)
	WriteKEK(ctx context.Context, service, account string, kek []byte) error
	DeleteKEK(ctx context.Context, service, account string) error
}

// KeyProvider resolves and caches the Vault's 32-byte master KEK using vault.keyref,
// enforcing no-prompt-loop, data_dir ownership checks, and silent-downgrade protection.
type KeyProvider struct {
	dataDir     string
	keychain    KeyStore
	useFileOnly bool
	nowFn       func() time.Time
}

// KeyProviderOption customizes a KeyProvider.
type KeyProviderOption func(*KeyProvider)

// WithKeyStore overrides the macOS Keychain client (for deterministic unit tests).
func WithKeyStore(ks KeyStore) KeyProviderOption {
	return func(p *KeyProvider) { p.keychain = ks }
}

// WithFileKeyOnly forces the local 0o600 file-key backend (for headless CI / hermetic tests).
func WithFileKeyOnly(enabled bool) KeyProviderOption {
	return func(p *KeyProvider) { p.useFileOnly = enabled }
}

// NewKeyProvider constructs a KeyProvider scoped to dataDir.
func NewKeyProvider(dataDir string, opts ...KeyProviderOption) *KeyProvider {
	p := &KeyProvider{
		dataDir:  filepath.Clean(dataDir),
		keychain: NewKeychainClient(),
		nowFn:    func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	return p
}

// LoadOrInit resolves the VaultStatus and master KEK. existingSecretsCount prevents
// silent keychain -> file downgrade when encrypted rows already exist.
func (p *KeyProvider) LoadOrInit(ctx context.Context, existingSecretsCount int) ([]byte, VaultStatus, error) {
	canonDir, err := verifySafeDataDir(p.dataDir)
	if err != nil {
		return nil, VaultStatus{Backend: BackendFile, Locked: true, StatusReason: "INVALID_DATA_DIR"}, err
	}
	keyrefPath := filepath.Join(canonDir, keyrefFileName)
	ref, exists, err := readVerifiedKeyRef(keyrefPath)
	if err != nil {
		return nil, VaultStatus{Backend: BackendFile, Locked: true, StatusReason: "KEYREF_INVALID"}, err
	}
	if exists {
		return p.loadExistingRef(ctx, canonDir, ref)
	}
	if p.useFileOnly || p.keychain == nil {
		return p.initFileBackend(canonDir, keyrefPath, existingSecretsCount)
	}
	return p.initKeychainOrFallback(ctx, canonDir, keyrefPath, existingSecretsCount)
}

func (p *KeyProvider) loadExistingRef(ctx context.Context, canonDir string, ref KeyRef) ([]byte, VaultStatus, error) {
	if filepath.Clean(ref.DataDir) != canonDir {
		return nil, VaultStatus{Backend: ref.Backend, Locked: true, StatusReason: "KEYREF_DATA_DIR_MISMATCH"}, ErrKeyrefMismatch
	}
	switch ref.Backend {
	case BackendFile:
		kek, err := p.openFileKey(canonDir)
		if err != nil {
			return nil, VaultStatus{Backend: BackendFile, Locked: true, StatusReason: "FILE_KEY_ERROR"}, err
		}
		return kek, VaultStatus{Backend: BackendFile, Locked: false}, nil
	case BackendKeychain:
		if p.keychain == nil {
			return nil, VaultStatus{Backend: BackendKeychain, Locked: true, StatusReason: "KEYCHAIN_UNAVAILABLE"}, ErrVaultLocked
		}
		kek, err := p.keychain.ReadKEK(ctx, ref.Service, ref.Account)
		if err != nil {
			reason := "KEYCHAIN_ERROR"
			if errors.Is(err, ErrVaultLocked) {
				reason = "KEYCHAIN_LOCKED"
			}
			return nil, VaultStatus{Backend: BackendKeychain, Locked: true, StatusReason: reason}, err
		}
		return kek, VaultStatus{Backend: BackendKeychain, Locked: false}, nil
	default:
		return nil, VaultStatus{Backend: ref.Backend, Locked: true, StatusReason: "UNKNOWN_BACKEND"}, errors.New("vault: unknown keyref backend")
	}
}

func (p *KeyProvider) initKeychainOrFallback(ctx context.Context, canonDir, keyrefPath string, existingSecretsCount int) ([]byte, VaultStatus, error) {
	kek := make([]byte, 32)
	if _, err := rand.Read(kek); err != nil {
		return nil, VaultStatus{Backend: BackendKeychain, Locked: true, StatusReason: "RNG_ERROR"}, err
	}
	account := "vault-" + store.NewID()
	if err := p.keychain.WriteKEK(ctx, keychainServiceName, account, kek); err != nil {
		clear(kek)
		if existingSecretsCount > 0 {
			return nil, VaultStatus{Backend: BackendKeychain, Locked: true, StatusReason: "KEY_DOWNGRADE_BLOCKED"}, ErrKeyDowngradeBlocked
		}
		// One-time fallback to file backend persisted in vault.keyref (no prompt loop on subsequent boots).
		return p.initFileBackend(canonDir, keyrefPath, 0)
	}
	ref := KeyRef{
		Version:   1,
		Backend:   BackendKeychain,
		Service:   keychainServiceName,
		Account:   account,
		DataDir:   canonDir,
		CreatedAt: p.nowFn().UTC(),
	}
	if err := writeKeyRefAtomic(keyrefPath, ref); err != nil {
		_ = p.keychain.DeleteKEK(ctx, keychainServiceName, account)
		clear(kek)
		return nil, VaultStatus{Backend: BackendKeychain, Locked: true, StatusReason: "KEYREF_WRITE_FAILED"}, err
	}
	return kek, VaultStatus{Backend: BackendKeychain, Locked: false}, nil
}

func (p *KeyProvider) initFileBackend(canonDir, keyrefPath string, existingSecretsCount int) ([]byte, VaultStatus, error) {
	keyPath := filepath.Join(canonDir, fileMasterKeyName)
	if existingSecretsCount > 0 {
		if _, err := os.Lstat(keyPath); errors.Is(err, os.ErrNotExist) {
			return nil, VaultStatus{Backend: BackendFile, Locked: true, StatusReason: "KEY_DOWNGRADE_BLOCKED"}, ErrKeyDowngradeBlocked
		}
	}
	kek, err := p.openFileKey(canonDir)
	if err != nil {
		return nil, VaultStatus{Backend: BackendFile, Locked: true, StatusReason: "FILE_KEY_ERROR"}, err
	}
	ref := KeyRef{
		Version:   1,
		Backend:   BackendFile,
		DataDir:   canonDir,
		CreatedAt: p.nowFn().UTC(),
	}
	if err := writeKeyRefAtomic(keyrefPath, ref); err != nil {
		clear(kek)
		return nil, VaultStatus{Backend: BackendFile, Locked: true, StatusReason: "KEYREF_WRITE_FAILED"}, err
	}
	return kek, VaultStatus{Backend: BackendFile, Locked: false}, nil
}

func (p *KeyProvider) openFileKey(canonDir string) ([]byte, error) {
	keyPath := filepath.Join(canonDir, fileMasterKeyName)
	kek, err := config.LoadOrCreateMasterKey(keyPath)
	if err != nil {
		return nil, err
	}
	// Best-effort macOS Time Machine exclusion for the local master key.
	_ = unix.Setxattr(keyPath, timeMachineXattrName, []byte(timeMachineExcludePlist), 0)
	return kek, nil
}

func verifySafeDataDir(dataDir string) (string, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return "", fmt.Errorf("vault: mkdir dataDir: %w", err)
	}
	abs, err := filepath.Abs(dataDir)
	if err != nil {
		return "", err
	}
	canon, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	canon = filepath.Clean(canon)
	info, err := os.Lstat(canon)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errors.New("vault: dataDir must be a directory")
	}
	if info.Mode().Perm()&0o022 != 0 {
		return "", fmt.Errorf("vault: dataDir permissions %#o must not be group/world writable", info.Mode().Perm())
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && int(stat.Uid) != os.Getuid() {
		return "", errors.New("vault: dataDir must be owned by current user")
	}
	return canon, nil
}

func readVerifiedKeyRef(path string) (KeyRef, bool, error) {
	//nolint:gosec // G304: daemon-owned vault.keyref opened with O_NOFOLLOW inside canonical dataDir.
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if errors.Is(err, os.ErrNotExist) {
		return KeyRef{}, false, nil
	}
	if err != nil {
		return KeyRef{}, false, fmt.Errorf("vault: open keyref: %w", err)
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return KeyRef{}, false, err
	}
	if !info.Mode().IsRegular() {
		return KeyRef{}, false, errors.New("vault: keyref is not a regular file")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return KeyRef{}, false, fmt.Errorf("vault: keyref permissions %#o too open (must be 0600)", info.Mode().Perm())
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && int(stat.Uid) != os.Getuid() {
		return KeyRef{}, false, errors.New("vault: keyref is not owned by current user")
	}
	buf := make([]byte, 4096)
	n, err := f.Read(buf)
	if err != nil {
		return KeyRef{}, false, err
	}
	var ref KeyRef
	if err := json.Unmarshal(buf[:n], &ref); err != nil {
		return KeyRef{}, false, fmt.Errorf("vault: malformed keyref: %w", err)
	}
	if ref.Version != 1 || strings.TrimSpace(ref.DataDir) == "" {
		return KeyRef{}, false, errors.New("vault: invalid keyref fields")
	}
	return ref, true, nil
}

func writeKeyRefAtomic(path string, ref KeyRef) error {
	raw, err := json.MarshalIndent(ref, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	//nolint:gosec // G304: daemon-owned vault.keyref created atomically 0600 with O_NOFOLLOW.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return fmt.Errorf("vault: create keyref: %w", err)
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return err
	}
	_ = unix.Setxattr(path, timeMachineXattrName, []byte(timeMachineExcludePlist), 0)
	return nil
}
