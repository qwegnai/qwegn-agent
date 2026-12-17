// Package ui embeds the offline Modern Web Platform Agent UI assets served under /ui/agent/*.
package ui

import (
	"embed"
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"
)

//go:embed all:assets
var embeddedAssets embed.FS

const uiPrefix = "/ui/agent/"

// Assets returns a read-only filesystem rooted at the embedded assets directory.
func Assets() fs.FS {
	sub, err := fs.Sub(embeddedAssets, "assets")
	if err != nil {
		panic("ui: embedded assets subtree missing: " + err.Error())
	}
	return sub
}

// Handler serves embedded Agent UI assets under /ui/agent/* with hardened headers,
// explicit Content-Length, zero CORS headers, and no directory listings.
func Handler() http.Handler {
	files := loadEmbeddedAssets(Assets())
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setSecurityHeaders(w.Header())

		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			writePlainError(w, r, http.StatusMethodNotAllowed, "method not allowed")
			return
		}

		rel, ok := sanitizeAssetPath(r.URL.Path)
		if !ok {
			writePlainError(w, r, http.StatusNotFound, "not found")
			return
		}

		data, exists := files[rel]
		if !exists {
			writePlainError(w, r, http.StatusNotFound, "not found")
			return
		}

		w.Header().Set("Content-Type", contentTypeForAsset(rel))
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodHead {
			return
		}
		_, _ = w.Write(data)
	})
}

func loadEmbeddedAssets(root fs.FS) map[string][]byte {
	files := make(map[string][]byte)
	err := fs.WalkDir(root, ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		data, readErr := fs.ReadFile(root, p)
		if readErr != nil {
			return readErr
		}
		files[p] = data
		return nil
	})
	if err != nil {
		panic("ui: load embedded assets: " + err.Error())
	}
	return files
}

func setSecurityHeaders(h http.Header) {
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Vary", "Origin, Sec-Fetch-Site")
}

func writePlainError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	body := msg + "\n"
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write([]byte(body))
}

func sanitizeAssetPath(rawPath string) (string, bool) {
	if rawPath == "" || strings.ContainsAny(rawPath, "\x00\\") {
		return "", false
	}

	rel := strings.TrimPrefix(rawPath, "/")
	if after, ok := strings.CutPrefix(rawPath, uiPrefix); ok {
		rel = after
	}
	if !hasSafeSegments(rel) {
		return "", false
	}

	cleaned := path.Clean(rel)
	if !fs.ValidPath(cleaned) || cleaned == "." {
		return "", false
	}
	return cleaned, true
}

func hasSafeSegments(rel string) bool {
	if rel == "" || strings.HasSuffix(rel, "/") {
		return false
	}
	for seg := range strings.SplitSeq(rel, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func contentTypeForAsset(rel string) string {
	switch strings.ToLower(path.Ext(rel)) {
	case ".js", ".mjs":
		return "application/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".json":
		return "application/json; charset=utf-8"
	default:
		return "application/octet-stream"
	}
}
