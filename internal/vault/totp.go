package vault

import (
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // G505: RFC 6238 TOTP requires SHA-1 default compatibility.
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"hash"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	minTOTPKeyBytes = 10
	maxTOTPKeyBytes = 128
)

type parsedTOTP struct {
	secret []byte
	alg    string
	digits int
	period int
}

// ValidateTOTPSeed verifies an otpauth://totp/... URI or plain RFC 4648 Base32 secret.
func ValidateTOTPSeed(raw string) error {
	p, err := parseTOTPSeed([]byte(raw))
	if err != nil {
		return err
	}
	clear(p.secret)
	return nil
}

// MintTOTPCode computes the current RFC 6238 TOTP code from a stored seed (URI or Base32).
func MintTOTPCode(seed []byte, now time.Time) (code string, period, remainingSec int, err error) {
	p, err := parseTOTPSeed(seed)
	if err != nil {
		return "", 0, 0, err
	}
	defer clear(p.secret)

	unixSec := now.UTC().Unix()
	counter := uint64(unixSec / int64(p.period)) //nolint:gosec // unixSec >= 0 for wall clock times
	remainingSec = p.period - int(unixSec%int64(p.period))

	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], counter)
	mac := hmac.New(totpHashFunc(p.alg), p.secret)
	mac.Write(msg[:])
	sum := mac.Sum(nil)
	defer clear(sum)

	offset := sum[len(sum)-1] & 0x0f
	truncated := (uint32(sum[offset]&0x7f) << 24) |
		(uint32(sum[offset+1]) << 16) |
		(uint32(sum[offset+2]) << 8) |
		uint32(sum[offset+3])

	mod := uint32(1000000)
	fmtStr := "%06d"
	if p.digits == 8 {
		mod = 100000000
		fmtStr = "%08d"
	}
	return fmt.Sprintf(fmtStr, truncated%mod), p.period, remainingSec, nil
}

func totpHashFunc(alg string) func() hash.Hash {
	switch alg {
	case "SHA256":
		return sha256.New
	case "SHA512":
		return sha512.New
	default:
		return sha1.New
	}
}

func parseTOTPSeed(raw []byte) (parsedTOTP, error) {
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return parsedTOTP{}, fmt.Errorf("%w: TOTP seed is required", ErrInvalidSecret)
	}
	out := parsedTOTP{alg: "SHA1", digits: 6, period: 30}
	secretStr := s

	if strings.HasPrefix(strings.ToLower(s), "otpauth://") {
		u, err := url.Parse(s)
		if err != nil || !strings.EqualFold(u.Scheme, "otpauth") || !strings.EqualFold(u.Host, "totp") {
			return parsedTOTP{}, fmt.Errorf("%w: invalid otpauth://totp/ URI", ErrInvalidSecret)
		}
		q := u.Query()
		secretStr = strings.TrimSpace(q.Get("secret"))
		if secretStr == "" {
			return parsedTOTP{}, fmt.Errorf("%w: otpauth URI missing secret parameter", ErrInvalidSecret)
		}
		if err := applyTOTPQueryParams(&out, q); err != nil {
			return parsedTOTP{}, err
		}
	}

	decoded, err := decodeBase32Secret(secretStr)
	if err != nil {
		return parsedTOTP{}, err
	}
	out.secret = decoded
	return out, nil
}

func applyTOTPQueryParams(out *parsedTOTP, q url.Values) error {
	if alg := strings.ToUpper(strings.TrimSpace(q.Get("algorithm"))); alg != "" {
		if alg != "SHA1" && alg != "SHA256" && alg != "SHA512" {
			return fmt.Errorf("%w: unsupported TOTP algorithm %q", ErrInvalidSecret, alg)
		}
		out.alg = alg
	}
	return applyTOTPDigitsAndPeriod(out, q)
}

func applyTOTPDigitsAndPeriod(out *parsedTOTP, q url.Values) error {
	if dRaw := strings.TrimSpace(q.Get("digits")); dRaw != "" {
		d, err := strconv.Atoi(dRaw)
		if err != nil || (d != 6 && d != 8) {
			return fmt.Errorf("%w: TOTP digits must be 6 or 8", ErrInvalidSecret)
		}
		out.digits = d
	}
	if pRaw := strings.TrimSpace(q.Get("period")); pRaw != "" {
		p, err := strconv.Atoi(pRaw)
		if err != nil || (p != 15 && p != 30 && p != 60) {
			return fmt.Errorf("%w: TOTP period must be 15, 30, or 60", ErrInvalidSecret)
		}
		out.period = p
	}
	return nil
}

func decodeBase32Secret(raw string) ([]byte, error) {
	clean := strings.ToUpper(strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(raw), " ", ""), "-", ""))
	clean = strings.TrimRight(clean, "=")
	if clean == "" {
		return nil, fmt.Errorf("%w: empty Base32 TOTP secret", ErrInvalidSecret)
	}
	decoded, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(clean)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid Base32 TOTP secret", ErrInvalidSecret)
	}
	if len(decoded) < minTOTPKeyBytes || len(decoded) > maxTOTPKeyBytes {
		clear(decoded)
		return nil, fmt.Errorf("%w: decoded TOTP key must be %d..%d bytes", ErrInvalidSecret, minTOTPKeyBytes, maxTOTPKeyBytes)
	}
	return decoded, nil
}
