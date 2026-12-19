package tools

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/sandbox"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

type downloadFileArgs struct {
	URL            string `json:"url"`
	DestPath       string `json:"dest_path"`
	ExpectedSHA256 string `json:"expected_sha256"`
	MaxBytes       int64  `json:"max_bytes"`
	Overwrite      bool   `json:"overwrite"`
}

type downloadStreamResult struct {
	bytesWritten int64
	sha256Hex    string
	detectedMIME string
}

type validatedDownloadPlan struct {
	cleanDest   string
	targetURL   string
	targetHost  string
	expectedSHA string
	limit       int64
}

func executeDownloadFile(ctx context.Context, env ExecEnv, rt *webRuntime, rawArgs json.RawMessage) (Output, error) {
	if err := ctx.Err(); err != nil {
		return Output{}, err
	}
	if !env.WebToolsEnabled {
		return Output{}, ErrWebDisabled
	}
	if env.Jail == nil || env.Jail.WorkspaceRoot() == nil {
		return Output{}, ErrNoWorkspace
	}
	var args downloadFileArgs
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return Output{}, err
	}
	if strings.TrimSpace(args.DestPath) == "" {
		return Output{}, fmt.Errorf("%w: download_file requires dest_path", ErrInvalidArgs)
	}

	target, err := env.Jail.Resolve(args.DestPath, true)
	if err != nil {
		return Output{}, err
	}
	root := target.Root
	plan, err := buildDownloadPlan(root, env, args, target)
	if err != nil {
		return Output{}, err
	}
	return performDownload(ctx, root, env, rt, plan)
}

func buildDownloadPlan(root *os.Root, env ExecEnv, args downloadFileArgs, target sandbox.ResolvedTarget) (validatedDownloadPlan, error) {
	expectedSHA, err := normalizeExpectedSHA256(args.ExpectedSHA256)
	if err != nil {
		return validatedDownloadPlan{}, err
	}
	limit, err := resolveDownloadLimit(env.MaxDownloadBytes, args.MaxBytes)
	if err != nil {
		return validatedDownloadPlan{}, err
	}
	clean, err := prepareDownloadDestination(root, target.RelPath, args.Overwrite)
	if err != nil {
		return validatedDownloadPlan{}, err
	}
	targetURL, err := validatePublicURL(args.URL, env.WebDomainAllowlist, env.WebDomainDenylist)
	if err != nil {
		return validatedDownloadPlan{}, err
	}
	return validatedDownloadPlan{
		cleanDest:   clean,
		targetURL:   targetURL.String(),
		targetHost:  targetURL.Host,
		expectedSHA: expectedSHA,
		limit:       limit,
	}, nil
}

func performDownload(
	ctx context.Context,
	root *os.Root,
	env ExecEnv,
	rt *webRuntime,
	plan validatedDownloadPlan,
) (Output, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, plan.targetURL, nil)
	if err != nil {
		return Output{}, fmt.Errorf("%w: build download_file request: %w", ErrInvalidArgs, err)
	}
	req.Header.Set("User-Agent", defaultUserAgent)

	client := rt.client(env.ToolTimeout, env.WebDomainAllowlist, env.WebDomainDenylist)
	resp, err := doCheckedRequest(client, req)
	if err != nil {
		return Output{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		return Output{}, fmt.Errorf("download_file %s: HTTP %d %s", plan.targetHost, resp.StatusCode, resp.Status)
	}

	res, err := streamDownloadToRoot(root, plan.cleanDest, resp.Body, plan.limit, plan.expectedSHA)
	if err != nil {
		return Output{}, err
	}

	finalURL := plan.targetURL
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}
	summary, err := json.Marshal(map[string]any{
		"path":          plan.cleanDest,
		"final_url":     finalURL,
		"bytes":         res.bytesWritten,
		"sha256":        res.sha256Hex,
		"detected_mime": res.detectedMIME,
		"status_code":   resp.StatusCode,
	})
	if err != nil {
		return Output{}, err
	}
	return Output{Raw: append(summary, '\n')}, nil
}

func normalizeExpectedSHA256(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	norm := strings.ToLower(strings.TrimSpace(raw))
	if !store.ValidateSHA256(norm) {
		return "", fmt.Errorf("%w: invalid expected_sha256 %q", ErrInvalidArgs, raw)
	}
	return norm, nil
}

func resolveDownloadLimit(envMax, reqMax int64) (int64, error) {
	if reqMax < 0 {
		return 0, fmt.Errorf("%w: max_bytes must not be negative", ErrInvalidArgs)
	}
	ceiling := envMax
	if ceiling <= 0 || ceiling > hardMaxDownloadCap {
		ceiling = defaultDownloadCap
	}
	if reqMax > 0 && reqMax < ceiling {
		return reqMax, nil
	}
	return ceiling, nil
}

func prepareDownloadDestination(root *os.Root, destPath string, overwrite bool) (string, error) {
	clean, err := ensureParentDirsNoSymlinks(root, destPath)
	if err != nil {
		return "", err
	}
	if !overwrite {
		if _, statErr := root.Lstat(clean); statErr == nil {
			return "", fmt.Errorf("%w: destination %q already exists (set overwrite=true to replace)", ErrInvalidArgs, clean)
		} else if !errors.Is(statErr, fs.ErrNotExist) {
			return "", fmt.Errorf("download_file stat %q: %w", clean, statErr)
		}
	}
	return clean, nil
}

func streamDownloadToRoot(root *os.Root, clean string, body io.Reader, limit int64, expectedSHA string) (downloadStreamResult, error) {
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return downloadStreamResult{}, fmt.Errorf("download_file random temp name: %w", err)
	}
	dir := path.Dir(clean)
	base := path.Base(clean)
	tmpRel := fmt.Sprintf(".%s.qwg-dl.%s", base, hex.EncodeToString(rnd[:]))
	if dir != "." && dir != "" {
		tmpRel = path.Join(dir, tmpRel)
	}

	f, err := root.OpenFile(tmpRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return downloadStreamResult{}, fmt.Errorf("download_file open temp %q: %w", tmpRel, err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = root.Remove(tmpRel)
		}
	}()

	res, err := copyAndVerifyDownload(f, body, clean, limit, expectedSHA)
	if err != nil {
		_ = f.Close()
		return downloadStreamResult{}, err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return downloadStreamResult{}, fmt.Errorf("download_file sync %q: %w", tmpRel, err)
	}
	if err := f.Close(); err != nil {
		return downloadStreamResult{}, fmt.Errorf("download_file close %q: %w", tmpRel, err)
	}
	if err := root.Rename(tmpRel, clean); err != nil {
		return downloadStreamResult{}, fmt.Errorf("download_file rename %q -> %q: %w", tmpRel, clean, err)
	}
	cleanup = false
	return res, nil
}

func copyAndVerifyDownload(dst io.Writer, src io.Reader, clean string, limit int64, expectedSHA string) (downloadStreamResult, error) {
	hasher := sha256.New()
	var sniff [512]byte
	sniffLen := 0
	buf := make([]byte, 32*1024)

	limited := io.LimitReader(src, limit+1)
	var total int64
	for {
		n, readErr := limited.Read(buf)
		if n > 0 {
			total += int64(n)
			if total > limit {
				return downloadStreamResult{}, fmt.Errorf("%w: download exceeded %d-byte limit", ErrInvalidArgs, limit)
			}
			if sniffLen < len(sniff) {
				copied := copy(sniff[sniffLen:], buf[:n])
				sniffLen += copied
			}
			if _, wErr := dst.Write(buf[:n]); wErr != nil {
				return downloadStreamResult{}, fmt.Errorf("download_file write: %w", wErr)
			}
			_, _ = hasher.Write(buf[:n])
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return downloadStreamResult{}, fmt.Errorf("download_file read: %w", readErr)
		}
	}

	actualSHA := hex.EncodeToString(hasher.Sum(nil))
	if expectedSHA != "" && actualSHA != expectedSHA {
		return downloadStreamResult{}, &UndoDriftError{
			RelPath:        clean,
			ExpectedSHA256: expectedSHA,
			ActualSHA256:   actualSHA,
		}
	}
	return downloadStreamResult{
		bytesWritten: total,
		sha256Hex:    actualSHA,
		detectedMIME: http.DetectContentType(sniff[:sniffLen]),
	}, nil
}
