package vault

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

const (
	securityBinPath      = "/usr/bin/security"
	keychainReadTimeout  = 5 * time.Second
	keychainWriteTimeout = 10 * time.Second
)

// securityRunner executes /usr/bin/security -i with commands passed strictly via stdin.
type securityRunner func(ctx context.Context, stdinLine string) (stdout, stderr string, err error)

func defaultSecurityRunner(ctx context.Context, stdinLine string) (string, string, error) {
	cmd := exec.CommandContext(ctx, securityBinPath, "-i")
	cmd.Stdin = strings.NewReader(stdinLine + "\n")
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return outBuf.String(), errBuf.String(), err
}

// KeychainClient wraps macOS Login Keychain operations using stdin-only ASCII hex KEKs.
type KeychainClient struct {
	run securityRunner
}

// NewKeychainClient returns a KeychainClient using /usr/bin/security -i.
func NewKeychainClient() *KeychainClient {
	return &KeychainClient{run: defaultSecurityRunner}
}

func validateKeychainToken(label, val string) error {
	if !keychainTokenRE.MatchString(val) || len(val) > 128 {
		return fmt.Errorf("%w: invalid keychain %s", ErrInvalidSecret, label)
	}
	return nil
}

func isKeychainLockedErr(stderr string, err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	low := strings.ToLower(stderr)
	return strings.Contains(low, "interaction not allowed") ||
		strings.Contains(low, "-25308") ||
		strings.Contains(low, "errsecauthfailed") ||
		strings.Contains(low, "-25293") ||
		strings.Contains(low, "user interaction")
}

func isKeychainNotFound(stderr string) bool {
	low := strings.ToLower(stderr)
	return strings.Contains(low, "could not be found") ||
		strings.Contains(low, "secitemnotfound") ||
		strings.Contains(low, "-25300")
}

// ReadKEK fetches and hex-decodes a 32-byte KEK from macOS Keychain.
func (c *KeychainClient) ReadKEK(ctx context.Context, service, account string) ([]byte, error) {
	if err := validateKeychainToken("service", service); err != nil {
		return nil, err
	}
	if err := validateKeychainToken("account", account); err != nil {
		return nil, err
	}
	rctx, cancel := context.WithTimeout(ctx, keychainReadTimeout)
	defer cancel()

	cmdLine := fmt.Sprintf("find-generic-password -s %s -a %s -w", service, account)
	stdout, stderr, err := c.run(rctx, cmdLine)
	if isKeychainLockedErr(stderr, err) || isKeychainLockedErr(stderr, rctx.Err()) {
		return nil, ErrVaultLocked
	}
	if err != nil || (stderr != "" && isKeychainNotFound(stderr)) {
		if isKeychainNotFound(stderr) {
			return nil, fmt.Errorf("vault: keychain item not found")
		}
		return nil, fmt.Errorf("vault: keychain read failed")
	}
	trimmed := strings.TrimSpace(stdout)
	if len(trimmed) != 64 {
		return nil, errors.New("vault: keychain KEK has unexpected length")
	}
	kek, decErr := hex.DecodeString(trimmed)
	if decErr != nil || len(kek) != 32 {
		clear(kek)
		return nil, errors.New("vault: keychain KEK is malformed hex")
	}
	return kek, nil
}

// WriteKEK stores a 32-byte KEK as 64-char ASCII lowercase hex and verifies by immediate read-back.
func (c *KeychainClient) WriteKEK(ctx context.Context, service, account string, kek []byte) error {
	if len(kek) != 32 {
		return errors.New("vault: KEK must be 32 bytes")
	}
	if err := validateKeychainToken("service", service); err != nil {
		return err
	}
	if err := validateKeychainToken("account", account); err != nil {
		return err
	}
	hexKey := make([]byte, 64)
	hex.Encode(hexKey, kek)
	defer clear(hexKey)

	wctx, cancel := context.WithTimeout(ctx, keychainWriteTimeout)
	defer cancel()

	cmdLine := fmt.Sprintf("add-generic-password -s %s -a %s -w %s -U", service, account, string(hexKey))
	_, stderr, err := c.run(wctx, cmdLine)
	if isKeychainLockedErr(stderr, err) || isKeychainLockedErr(stderr, wctx.Err()) {
		return ErrVaultLocked
	}
	if err != nil || strings.Contains(strings.ToLower(stderr), "security:") {
		return errors.New("vault: keychain write failed")
	}

	readBack, readErr := c.ReadKEK(ctx, service, account)
	if readErr != nil {
		_ = c.DeleteKEK(ctx, service, account)
		return fmt.Errorf("vault: keychain write read-back failed: %w", readErr)
	}
	defer clear(readBack)
	if subtle.ConstantTimeCompare(readBack, kek) != 1 {
		_ = c.DeleteKEK(ctx, service, account)
		return errors.New("vault: keychain read-back mismatch")
	}
	return nil
}

// DeleteKEK removes a Keychain item and confirms absence via find-generic-password read-back
// (never trusting /usr/bin/security -i exit status 0 alone).
func (c *KeychainClient) DeleteKEK(ctx context.Context, service, account string) error {
	if err := validateKeychainToken("service", service); err != nil {
		return err
	}
	if err := validateKeychainToken("account", account); err != nil {
		return err
	}
	dctx, cancel := context.WithTimeout(ctx, keychainWriteTimeout)
	defer cancel()

	cmdLine := fmt.Sprintf("delete-generic-password -s %s -a %s", service, account)
	_, stderr, err := c.run(dctx, cmdLine)
	if isKeychainLockedErr(stderr, err) || isKeychainLockedErr(stderr, dctx.Err()) {
		return ErrVaultLocked
	}

	vctx, vcancel := context.WithTimeout(ctx, keychainReadTimeout)
	defer vcancel()
	_, verifyErrStr, verifyErr := c.run(vctx, fmt.Sprintf("find-generic-password -s %s -a %s -w", service, account))
	if verifyErr == nil && !isKeychainNotFound(verifyErrStr) {
		return errors.New("vault: keychain delete verification failed (item still present)")
	}
	return nil
}
