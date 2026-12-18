package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"mime"
	"net/http"
	"strings"
)

type webFetchArgs struct {
	URL      string `json:"url"`
	MaxChars int    `json:"max_chars"`
	Raw      bool   `json:"raw"`
}

func executeWebFetch(ctx context.Context, env ExecEnv, rt *webRuntime, rawArgs json.RawMessage) (Output, error) {
	if err := ctx.Err(); err != nil {
		return Output{}, err
	}
	if !env.WebToolsEnabled {
		return Output{}, ErrWebDisabled
	}

	var args webFetchArgs
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return Output{}, err
	}
	target, err := validatePublicURL(args.URL, env.WebDomainAllowlist, env.WebDomainDenylist)
	if err != nil {
		return Output{}, err
	}

	body, mediaType, finalURL, err := fetchWebTextBody(ctx, env, rt, target.String())
	if err != nil {
		return Output{}, err
	}
	return formatWebFetchOutput(finalURL, mediaType, body, clampFetchChars(args.MaxChars), args.Raw), nil
}

func fetchWebTextBody(ctx context.Context, env ExecEnv, rt *webRuntime, targetURL string) ([]byte, string, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, "", "", fmt.Errorf("%w: build web_fetch request: %w", ErrInvalidArgs, err)
	}
	req.Header.Set("User-Agent", defaultUserAgent)
	req.Header.Set("Accept", "text/markdown, text/html;q=0.9, text/plain;q=0.8, application/json;q=0.7")

	client := rt.client(env.ToolTimeout, env.WebDomainAllowlist, env.WebDomainDenylist)
	resp, err := doCheckedRequest(client, req)
	if err != nil {
		return nil, "", "", err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		return nil, "", "", fmt.Errorf("web_fetch %s: HTTP %d %s", req.URL.Host, resp.StatusCode, resp.Status)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxWebResponseCap+1))
	if err != nil {
		return nil, "", "", fmt.Errorf("web_fetch read body: %w", err)
	}
	if len(body) > maxWebResponseCap {
		body = body[:maxWebResponseCap]
	}

	mediaType := detectResponseMediaType(resp.Header.Get("Content-Type"), body)
	if !isTextMediaType(mediaType) || looksBinary(body) {
		return nil, "", "", fmt.Errorf("%w: web_fetch received non-text content (%s); use download_file instead", ErrBinaryFile, mediaType)
	}

	finalURL := targetURL
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}
	return body, mediaType, finalURL, nil
}

func formatWebFetchOutput(finalURL, mediaType string, body []byte, maxChars int, rawMode bool) Output {
	rawHTML := string(body)
	text := rawHTML
	spaHint := ""
	if !rawMode && (mediaType == "text/html" || mediaType == "application/xhtml+xml") {
		text = htmlToMarkdown(rawHTML)
		if looksLikeJSSPAShell(rawHTML, text) {
			spaHint = "\n\n[Note: This page appears to require client-side JavaScript rendering. Configure the local Playwright or Chrome DevTools MCP preset (see docs/browser-mcp.md) to render it without sending URLs to third-party proxies.]"
		}
	}
	text = clipRunesWithNotice(text, maxChars)
	formatted := fmt.Sprintf("URL: %s\nContent-Type: %s\n\n%s%s\n", finalURL, mediaType, strings.TrimSpace(text), spaHint)
	return Output{
		Raw:          []byte(formatted),
		FromExternal: true,
	}
}

func looksLikeJSSPAShell(rawHTML, extractedMD string) bool {
	if len(rawHTML) < 1024 || len([]rune(strings.TrimSpace(extractedMD))) >= 120 {
		return false
	}
	low := strings.ToLower(rawHTML)
	return strings.Contains(low, `id="__next"`) ||
		strings.Contains(low, `id="root"`) ||
		strings.Contains(low, `id="app"`) ||
		strings.Contains(low, "data-reactroot") ||
		strings.Contains(low, "enable javascript")
}

func clampFetchChars(n int) int {
	if n <= 0 {
		return defaultFetchChars
	}
	if n < minFetchChars {
		return minFetchChars
	}
	if n > maxFetchChars {
		return maxFetchChars
	}
	return n
}

func detectResponseMediaType(header string, body []byte) string {
	if header != "" {
		if mt, _, err := mime.ParseMediaType(header); err == nil && mt != "" {
			return strings.ToLower(strings.TrimSpace(mt))
		}
	}
	mt, _, err := mime.ParseMediaType(http.DetectContentType(body))
	if err != nil || mt == "" {
		return "application/octet-stream"
	}
	return strings.ToLower(strings.TrimSpace(mt))
}

func isTextMediaType(mt string) bool {
	if strings.HasPrefix(mt, "text/") {
		return true
	}
	switch mt {
	case "application/json", "application/xml", "application/xhtml+xml", "application/javascript":
		return true
	default:
		return strings.HasSuffix(mt, "+json") || strings.HasSuffix(mt, "+xml")
	}
}

func clipRunesWithNotice(s string, maxChars int) string {
	runes := []rune(s)
	if len(runes) <= maxChars {
		return s
	}
	return strings.TrimSpace(string(runes[:maxChars])) + "\n\n... [truncated]"
}

type htmlMDBuilder struct {
	out        strings.Builder
	skipTag    string
	inPre      bool
	inLink     bool
	linkHref   string
	linkText   strings.Builder
	afterSpace bool
}

func htmlToMarkdown(raw string) string {
	b := &htmlMDBuilder{}
	i := 0
	for i < len(raw) {
		lt := strings.IndexByte(raw[i:], '<')
		if lt < 0 {
			b.writeText(raw[i:])
			break
		}
		if lt > 0 {
			b.writeText(raw[i : i+lt])
		}
		tagStart := i + lt
		gt := strings.IndexByte(raw[tagStart:], '>')
		if gt < 0 {
			b.writeText(raw[tagStart:])
			break
		}
		tagBody := raw[tagStart+1 : tagStart+gt]
		b.handleTag(tagBody)
		i = tagStart + gt + 1
	}
	return normalizeMarkdownWhitespace(b.out.String())
}

func (b *htmlMDBuilder) writeText(chunk string) {
	if b.skipTag != "" {
		return
	}
	decoded := html.UnescapeString(chunk)
	if b.inLink {
		b.linkText.WriteString(decoded)
		return
	}
	if b.inPre {
		b.out.WriteString(decoded)
		b.afterSpace = false
		return
	}
	collapsed := collapseInlineWhitespace(decoded)
	if collapsed == "" {
		return
	}
	if collapsed == " " && b.afterSpace {
		return
	}
	b.out.WriteString(collapsed)
	b.afterSpace = strings.HasSuffix(collapsed, " ") || strings.HasSuffix(collapsed, "\n")
}

func (b *htmlMDBuilder) handleTag(tagBody string) {
	trimmed := strings.TrimSpace(tagBody)
	if trimmed == "" || strings.HasPrefix(trimmed, "!") || strings.HasPrefix(trimmed, "?") {
		return
	}
	closing := strings.HasPrefix(trimmed, "/")
	if closing {
		trimmed = strings.TrimSpace(trimmed[1:])
	}
	name, attrs := splitTagNameAndAttrs(trimmed)
	if b.skipTag != "" {
		if closing && name == b.skipTag {
			b.skipTag = ""
		}
		return
	}
	if !closing && isSkippedHTMLBlock(name) && !strings.HasSuffix(trimmed, "/") {
		b.skipTag = name
		return
	}
	b.emitMarkdownTag(name, attrs, closing)
}

func (b *htmlMDBuilder) emitMarkdownTag(name, attrs string, closing bool) {
	if handleAnchorTag(b, name, attrs, closing) {
		return
	}
	if handlePreCodeTag(b, name, closing) {
		return
	}
	if emitHeadingOrListTag(b, name, closing) {
		return
	}
	switch name {
	case "br", "hr", "p", "div", "section", "article", "header", "main", "blockquote", "tr", "ul", "ol", "table":
		b.newline()
	}
}

func handleAnchorTag(b *htmlMDBuilder, name, attrs string, closing bool) bool {
	if name != "a" {
		return false
	}
	if !closing {
		b.inLink = true
		b.linkHref = extractHrefAttr(attrs)
		b.linkText.Reset()
		return true
	}
	if b.inLink {
		label := strings.TrimSpace(collapseInlineWhitespace(b.linkText.String()))
		href := strings.TrimSpace(b.linkHref)
		b.inLink = false
		b.linkHref = ""
		b.linkText.Reset()
		if label != "" && href != "" && !strings.HasPrefix(strings.ToLower(href), "javascript:") {
			fmt.Fprintf(&b.out, "[%s](%s)", label, href)
			b.afterSpace = false
		} else if label != "" {
			b.out.WriteString(label)
			b.afterSpace = false
		}
	}
	return true
}

func handlePreCodeTag(b *htmlMDBuilder, name string, closing bool) bool {
	switch name {
	case "pre":
		if !closing {
			b.newline()
			b.out.WriteString("```\n")
			b.inPre = true
		} else if b.inPre {
			if !strings.HasSuffix(b.out.String(), "\n") {
				b.out.WriteByte('\n')
			}
			b.out.WriteString("```\n")
			b.inPre = false
			b.afterSpace = true
		}
		return true
	case "code":
		if !b.inPre && !b.inLink {
			b.out.WriteByte('`')
			b.afterSpace = false
		}
		return true
	default:
		return false
	}
}

func emitHeadingOrListTag(b *htmlMDBuilder, name string, closing bool) bool {
	if len(name) == 2 && name[0] == 'h' && name[1] >= '1' && name[1] <= '6' {
		if closing {
			b.newline()
			return true
		}
		b.newline()
		level := int(name[1] - '0')
		b.out.WriteString(strings.Repeat("#", level))
		b.out.WriteByte(' ')
		b.afterSpace = true
		return true
	}
	if name == "li" {
		if closing {
			b.newline()
		} else {
			b.newline()
			b.out.WriteString("- ")
			b.afterSpace = true
		}
		return true
	}
	return false
}

func (b *htmlMDBuilder) newline() {
	s := b.out.String()
	if s != "" && !strings.HasSuffix(s, "\n") {
		b.out.WriteByte('\n')
	}
	b.afterSpace = true
}

func splitTagNameAndAttrs(trimmed string) (string, string) {
	trimmed = strings.TrimSuffix(trimmed, "/")
	idx := strings.IndexAny(trimmed, " \t\r\n")
	if idx < 0 {
		return strings.ToLower(trimmed), ""
	}
	return strings.ToLower(trimmed[:idx]), trimmed[idx+1:]
}

func isSkippedHTMLBlock(name string) bool {
	switch name {
	case "script", "style", "noscript", "svg", "nav", "footer":
		return true
	default:
		return false
	}
}

func extractHrefAttr(attrs string) string {
	lower := strings.ToLower(attrs)
	idx := strings.Index(lower, "href")
	if idx < 0 {
		return ""
	}
	rest := strings.TrimSpace(attrs[idx+4:])
	if !strings.HasPrefix(rest, "=") {
		return ""
	}
	rest = strings.TrimSpace(rest[1:])
	if rest == "" {
		return ""
	}
	if rest[0] == '"' || rest[0] == '\'' {
		quote := rest[0]
		if end := strings.IndexByte(rest[1:], quote); end >= 0 {
			return html.UnescapeString(rest[1 : 1+end])
		}
		return ""
	}
	if end := strings.IndexAny(rest, " \t\r\n>"); end >= 0 {
		return html.UnescapeString(rest[:end])
	}
	return html.UnescapeString(rest)
}

func collapseInlineWhitespace(s string) string {
	var sb strings.Builder
	prevSpace := false
	for _, r := range s {
		if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
			if !prevSpace {
				sb.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		sb.WriteRune(r)
		prevSpace = false
	}
	return sb.String()
}

func normalizeMarkdownWhitespace(s string) string {
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	blanks := 0
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			blanks++
			if blanks <= 1 && len(out) > 0 {
				out = append(out, "")
			}
			continue
		}
		blanks = 0
		out = append(out, strings.TrimRight(line, " \t"))
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}
