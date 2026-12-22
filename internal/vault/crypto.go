package vault

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	vaultCryptoTag = "qwg-vault-v1"
	bucketSize     = 64
	gcmNonceSize   = 12
)

// ErrDecryptFailed reports authentication, AAD, or padding verification failure.
var ErrDecryptFailed = errors.New("vault: decryption or integrity check failed")

func deriveSecretDEK(kek []byte, id, name string, keyVersion int) ([]byte, error) {
	if len(kek) != 32 {
		return nil, errors.New("vault: master KEK must be 32 bytes")
	}
	info := make([]byte, 0, len(vaultCryptoTag)+len(id)+len(name)+12)
	info = appendLPString(info, vaultCryptoTag)
	info = appendLPString(info, id)
	info = appendLPString(info, name)
	var ver [4]byte
	binary.BigEndian.PutUint32(ver[:], uint32(keyVersion)) //nolint:gosec // keyVersion >= 1 validated by caller and CHECK
	info = append(info, ver[:]...)
	return hkdf.Key(sha256.New, kek, []byte(id), string(info), 32)
}

func buildSecretAAD(id, name string, keyVersion int, mode ExposureMode) []byte {
	aad := make([]byte, 0, len(id)+len(name)+len(mode)+12)
	aad = appendLPString(aad, id)
	aad = appendLPString(aad, name)
	var ver [4]byte
	binary.BigEndian.PutUint32(ver[:], uint32(keyVersion)) //nolint:gosec // keyVersion >= 1
	aad = append(aad, ver[:]...)
	aad = appendLPString(aad, string(mode))
	return aad
}

func appendLPString(dst []byte, s string) []byte {
	var lenBuf [2]byte
	binary.BigEndian.PutUint16(lenBuf[:], uint16(len(s))) //nolint:gosec // metadata strings strictly <= 512 bytes
	dst = append(dst, lenBuf[:]...)
	return append(dst, s...)
}

func padBucket64(plaintext []byte) ([]byte, error) {
	if len(plaintext) == 0 || len(plaintext) > MaxSecretValueBytes {
		return nil, fmt.Errorf("%w: secret value must be 1..%d bytes", ErrInvalidSecret, MaxSecretValueBytes)
	}
	total := 4 + len(plaintext)
	paddedLen := max(((total+bucketSize-1)/bucketSize)*bucketSize, bucketSize)
	buf := make([]byte, paddedLen)
	binary.BigEndian.PutUint32(buf[:4], uint32(len(plaintext))) //nolint:gosec // bounded by MaxSecretValueBytes
	copy(buf[4:], plaintext)
	return buf, nil
}

func unpadBucket64(padded []byte) ([]byte, error) {
	if len(padded) < bucketSize || len(padded)%bucketSize != 0 {
		return nil, ErrDecryptFailed
	}
	n := int(binary.BigEndian.Uint32(padded[:4]))
	if n <= 0 || n > MaxSecretValueBytes || 4+n > len(padded) {
		return nil, ErrDecryptFailed
	}
	for _, b := range padded[4+n:] {
		if b != 0 {
			return nil, ErrDecryptFailed
		}
	}
	out := make([]byte, n)
	copy(out, padded[4:4+n])
	return out, nil
}

// SealSecret encrypts plaintext using HKDF-derived AES-256-GCM with 64-byte bucket padding and AAD.
func SealSecret(kek, plaintext []byte, id, name string, keyVersion int, mode ExposureMode) (ciphertext, nonce []byte, err error) {
	dek, err := deriveSecretDEK(kek, id, name, keyVersion)
	if err != nil {
		return nil, nil, err
	}
	defer clear(dek)

	padded, err := padBucket64(plaintext)
	if err != nil {
		return nil, nil, err
	}
	defer clear(padded)

	block, err := aes.NewCipher(dek)
	if err != nil {
		return nil, nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, nil, err
	}
	nonce = make([]byte, gcmNonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, nil, fmt.Errorf("vault: generate nonce: %w", err)
	}
	aad := buildSecretAAD(id, name, keyVersion, mode)
	//nolint:gosec // G407: nonce is freshly populated via crypto/rand.Read above.
	ciphertext = aead.Seal(nil, nonce, padded, aad)
	return ciphertext, nonce, nil
}

// OpenSecret decrypts ciphertext and verifies AAD and zero-padding integrity.
// Caller must call clear() on the returned byte slice when done.
func OpenSecret(kek, ciphertext, nonce []byte, id, name string, keyVersion int, mode ExposureMode) ([]byte, error) {
	if len(nonce) != gcmNonceSize {
		return nil, ErrDecryptFailed
	}
	dek, err := deriveSecretDEK(kek, id, name, keyVersion)
	if err != nil {
		return nil, err
	}
	defer clear(dek)

	block, err := aes.NewCipher(dek)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	aad := buildSecretAAD(id, name, keyVersion, mode)
	padded, err := aead.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return nil, ErrDecryptFailed
	}
	defer clear(padded)
	return unpadBucket64(padded)
}
