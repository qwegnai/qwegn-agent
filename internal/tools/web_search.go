package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	defaultSearchLimit = 5
	maxSearchLimit     = 10
)

type webSearchArgs struct {
	Query  string `json:"query"`
	Limit  int    `json:"limit"`
	Domain string `json:"domain"`
}

type webSearchResult struct {
	Title   string
	URL     string
	Snippet string
}

func executeWebSearch(ctx context.Context, env ExecEnv, clientOverride *http.Client, rawArgs json.RawMessage) (Output, error) {
	if err := ctx.Err(); err != nil {
		return Output{}, err
	}
	if !env.WebToolsEnabled {
		return Output{}, ErrWebDisabled
	}

	var args webSearchArgs
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return Output{}, err
	}
	query := strings.TrimSpace(args.Query)
	if query == "" {
		return Output{}, fmt.Errorf("%w: web_search requires non-empty query", ErrInvalidArgs)
	}
	domain, err := validateDomainHint(args.Domain)
	if err != nil {
		return Output{}, err
	}
	limit := clampSearchLimit(args.Limit)

	provider, err := resolveSearchProvider(env, os.Getenv)
	if err != nil {
		return Output{}, err
	}

	results, err := dispatchWebSearch(ctx, env, clientOverride, os.Getenv, provider, query, domain, limit)
	if err != nil {
		return Output{}, err
	}

	filtered := filterSearchResults(results, env.WebDomainAllowlist, env.WebDomainDenylist, limit)
	formatted := formatSearchResults(provider, query, filtered)
	return Output{
		Raw:          []byte(formatted),
		FromExternal: true,
	}, nil
}

func clampSearchLimit(n int) int {
	if n <= 0 {
		return defaultSearchLimit
	}
	if n > maxSearchLimit {
		return maxSearchLimit
	}
	return n
}

func resolveSearchProvider(env ExecEnv, getenv func(string) string) (string, error) {
	selected := strings.ToLower(strings.TrimSpace(env.WebSearchProvider))
	if selected == "" || selected == "auto" {
		return autoDetectSearchProvider(env, getenv), nil
	}
	switch selected {
	case "exa":
		if strings.TrimSpace(getenv("EXA_API_KEY")) == "" {
			return "", fmt.Errorf("%w: web_search provider 'exa' requires EXA_API_KEY", ErrWebDisabled)
		}
		return "exa", nil
	case "tavily":
		if strings.TrimSpace(getenv("TAVILY_API_KEY")) == "" {
			return "", fmt.Errorf("%w: web_search provider 'tavily' requires TAVILY_API_KEY", ErrWebDisabled)
		}
		return "tavily", nil
	case "brave":
		if strings.TrimSpace(getenv("BRAVE_SEARCH_API_KEY")) == "" {
			return "", fmt.Errorf("%w: web_search provider 'brave' requires BRAVE_SEARCH_API_KEY", ErrWebDisabled)
		}
		return "brave", nil
	case "searxng":
		if resolveSearXNGEndpoint(env, getenv) == "" {
			return "", fmt.Errorf("%w: web_search provider 'searxng' requires locked.web_search_endpoint or SEARXNG_URL", ErrWebDisabled)
		}
		return "searxng", nil
	case "ddg":
		return "ddg", nil
	default:
		return "", fmt.Errorf("%w: unsupported web_search_provider %q", ErrInvalidArgs, env.WebSearchProvider)
	}
}

func autoDetectSearchProvider(env ExecEnv, getenv func(string) string) string {
	switch {
	case strings.TrimSpace(getenv("EXA_API_KEY")) != "":
		return "exa"
	case strings.TrimSpace(getenv("TAVILY_API_KEY")) != "":
		return "tavily"
	case strings.TrimSpace(getenv("BRAVE_SEARCH_API_KEY")) != "":
		return "brave"
	case resolveSearXNGEndpoint(env, getenv) != "":
		return "searxng"
	default:
		return "ddg"
	}
}

func resolveSearXNGEndpoint(env ExecEnv, getenv func(string) string) string {
	if ep := strings.TrimSpace(env.WebSearchEndpoint); ep != "" {
		return strings.TrimRight(ep, "/")
	}
	return strings.TrimRight(strings.TrimSpace(getenv("SEARXNG_URL")), "/")
}

func dispatchWebSearch(
	ctx context.Context,
	env ExecEnv,
	clientOverride *http.Client,
	getenv func(string) string,
	provider, query, domain string,
	limit int,
) ([]webSearchResult, error) {
	client := resolveWebClient(clientOverride, env.ToolTimeout, nil, nil)
	switch provider {
	case "exa":
		return searchExa(ctx, client, getenv("EXA_API_KEY"), query, domain, limit)
	case "tavily":
		return searchTavily(ctx, client, getenv("TAVILY_API_KEY"), query, domain, limit)
	case "brave":
		return searchBrave(ctx, client, getenv("BRAVE_SEARCH_API_KEY"), query, domain, limit)
	case "searxng":
		return searchSearXNG(ctx, clientOverride, env.ToolTimeout, resolveSearXNGEndpoint(env, getenv), query, domain, limit)
	case "ddg":
		return searchDDG(ctx, client, query, domain, limit)
	default:
		return nil, fmt.Errorf("%w: unsupported web_search provider %q", ErrInvalidArgs, provider)
	}
}

func searchExa(ctx context.Context, client *http.Client, apiKey, query, domain string, limit int) ([]webSearchResult, error) {
	payload := map[string]any{
		"query":      query,
		"numResults": limit,
		"contents":   map[string]any{"highlights": map[string]any{"numSentences": 2}},
	}
	if domain != "" {
		payload["includeDomains"] = []string{domain}
	}
	rawBody, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.exa.ai/search", bytes.NewReader(rawBody))
	if err != nil {
		return nil, err
	}
	req.ContentLength = int64(len(rawBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", defaultUserAgent)
	req.Header.Set("x-api-key", strings.TrimSpace(apiKey))

	respBytes, err := readSearchHTTPResponse(client, req, "exa")
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Results []struct {
			Title      string   `json:"title"`
			URL        string   `json:"url"`
			Highlights []string `json:"highlights"`
			Text       string   `json:"text"`
		} `json:"results"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return nil, fmt.Errorf("web_search exa decode: %w", err)
	}
	out := make([]webSearchResult, 0, len(parsed.Results))
	for _, r := range parsed.Results {
		snippet := strings.Join(r.Highlights, " ")
		if snippet == "" {
			snippet = r.Text
		}
		out = append(out, webSearchResult{Title: r.Title, URL: r.URL, Snippet: snippet})
	}
	return out, nil
}

func searchTavily(ctx context.Context, client *http.Client, apiKey, query, domain string, limit int) ([]webSearchResult, error) {
	payload := map[string]any{
		"api_key":     strings.TrimSpace(apiKey),
		"query":       query,
		"max_results": limit,
	}
	if domain != "" {
		payload["include_domains"] = []string{domain}
	}
	rawBody, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.tavily.com/search", bytes.NewReader(rawBody))
	if err != nil {
		return nil, err
	}
	req.ContentLength = int64(len(rawBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", defaultUserAgent)

	respBytes, err := readSearchHTTPResponse(client, req, "tavily")
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return nil, fmt.Errorf("web_search tavily decode: %w", err)
	}
	out := make([]webSearchResult, 0, len(parsed.Results))
	for _, r := range parsed.Results {
		out = append(out, webSearchResult{Title: r.Title, URL: r.URL, Snippet: r.Content})
	}
	return out, nil
}

func searchBrave(ctx context.Context, client *http.Client, apiKey, query, domain string, limit int) ([]webSearchResult, error) {
	q := query
	if domain != "" {
		q = fmt.Sprintf("site:%s %s", domain, query)
	}
	u := "https://api.search.brave.com/res/v1/web/search?q=" + url.QueryEscape(q) + "&count=" + strconv.Itoa(limit)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", defaultUserAgent)
	req.Header.Set("X-Subscription-Token", strings.TrimSpace(apiKey))

	respBytes, err := readSearchHTTPResponse(client, req, "brave")
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Web struct {
			Results []struct {
				Title       string `json:"title"`
				URL         string `json:"url"`
				Description string `json:"description"`
			} `json:"results"`
		} `json:"web"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return nil, fmt.Errorf("web_search brave decode: %w", err)
	}
	out := make([]webSearchResult, 0, len(parsed.Web.Results))
	for _, r := range parsed.Web.Results {
		out = append(out, webSearchResult{Title: r.Title, URL: r.URL, Snippet: r.Description})
	}
	return out, nil
}

func searchSearXNG(
	ctx context.Context,
	clientOverride *http.Client,
	timeout time.Duration,
	endpoint, query, domain string,
	limit int,
) ([]webSearchResult, error) {
	base, err := url.Parse(endpoint)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Hostname() == "" {
		return nil, fmt.Errorf("%w: invalid searxng endpoint %q", ErrInvalidArgs, endpoint)
	}
	q := query
	if domain != "" {
		q = fmt.Sprintf("site:%s %s", domain, query)
	}
	searchURL := strings.TrimRight(base.String(), "/") + "/search?format=json&q=" + url.QueryEscape(q)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, searchURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", defaultUserAgent)

	client := newSearXNGHTTPClient(clientOverride, timeout, base.Host)
	respBytes, err := readSearchHTTPResponse(client, req, "searxng")
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return nil, fmt.Errorf("web_search searxng decode: %w", err)
	}
	out := make([]webSearchResult, 0, min(limit, len(parsed.Results)))
	for _, r := range parsed.Results {
		out = append(out, webSearchResult{Title: r.Title, URL: r.URL, Snippet: r.Content})
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func newSearXNGHTTPClient(override *http.Client, timeout time.Duration, allowedHost string) *http.Client {
	if override != nil {
		return override
	}
	if timeout <= 0 {
		timeout = defaultWebTimeout
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: &http.Transport{Proxy: nil, ResponseHeaderTimeout: 20 * time.Second},
		CheckRedirect: func(req *http.Request, _ []*http.Request) error {
			if !strings.EqualFold(req.URL.Host, allowedHost) {
				return fmt.Errorf("%w: searxng redirect off configured host %q blocked", ErrWebBlocked, allowedHost)
			}
			return nil
		},
	}
}

func searchDDG(ctx context.Context, client *http.Client, query, domain string, limit int) ([]webSearchResult, error) {
	q := query
	if domain != "" {
		q = fmt.Sprintf("site:%s %s", domain, query)
	}
	u := "https://html.duckduckgo.com/html/?q=" + url.QueryEscape(q)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", defaultUserAgent)
	req.Header.Set("Accept", "text/html")

	respBytes, err := readSearchHTTPResponse(client, req, "ddg")
	if err != nil {
		return nil, err
	}
	body := string(respBytes)
	results := parseDDGHTMLResults(body, limit)
	if len(results) == 0 && looksLikeBotChallenge(body) {
		return nil, fmt.Errorf("%w: DuckDuckGo returned an anti-bot challenge; configure EXA_API_KEY, TAVILY_API_KEY, BRAVE_SEARCH_API_KEY, or SearXNG", ErrWebBlocked)
	}
	return results, nil
}

func readSearchHTTPResponse(client *http.Client, req *http.Request, provider string) ([]byte, error) {
	resp, err := doCheckedRequest(client, req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxWebResponseCap))
	if readErr != nil {
		return nil, fmt.Errorf("web_search %s read: %w", provider, readErr)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("web_search %s HTTP %d: %s", provider, resp.StatusCode, strings.TrimSpace(clipRunesWithNotice(string(body), 300)))
	}
	return body, nil
}

func parseDDGHTMLResults(raw string, limit int) []webSearchResult {
	linkRe := regexp.MustCompile(`(?is)<a[^>]*class="[^"]*result__a[^"]*"[^>]*href="([^"]+)"[^>]*>(.*?)</a>`)
	snipRe := regexp.MustCompile(`(?is)<a[^>]*class="[^"]*result__snippet[^"]*"[^>]*>(.*?)</a>|<div[^>]*class="[^"]*result__snippet[^"]*"[^>]*>(.*?)</div>`)

	linkMatches := linkRe.FindAllStringSubmatchIndex(raw, limit*2)
	out := make([]webSearchResult, 0, min(limit, len(linkMatches)))
	for i, loc := range linkMatches {
		href := resolveDDGHref(html.UnescapeString(raw[loc[2]:loc[3]]))
		title := stripHTMLText(raw[loc[4]:loc[5]])
		if href == "" || title == "" {
			continue
		}
		segEnd := len(raw)
		if i+1 < len(linkMatches) {
			segEnd = linkMatches[i+1][0]
		}
		snippet := ""
		if sm := snipRe.FindStringSubmatch(raw[loc[1]:segEnd]); len(sm) >= 3 {
			snippet = stripHTMLText(sm[1] + sm[2])
		}
		out = append(out, webSearchResult{Title: title, URL: href, Snippet: snippet})
		if len(out) >= limit {
			break
		}
	}
	return out
}

func resolveDDGHref(rawHref string) string {
	trimmed := strings.TrimSpace(rawHref)
	if strings.HasPrefix(trimmed, "//") {
		trimmed = "https:" + trimmed
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	if strings.Contains(strings.ToLower(u.Host), "duckduckgo.com") && u.Path == "/l/" {
		if target := u.Query().Get("uddg"); target != "" {
			return target
		}
	}
	return trimmed
}

func stripHTMLText(s string) string {
	tagRe := regexp.MustCompile(`<[^>]+>`)
	clean := tagRe.ReplaceAllString(s, " ")
	return strings.TrimSpace(collapseInlineWhitespace(html.UnescapeString(clean)))
}

func looksLikeBotChallenge(body string) bool {
	low := strings.ToLower(body)
	return strings.Contains(low, "anomaly-modal") ||
		strings.Contains(low, "g-recaptcha") ||
		strings.Contains(low, "cf-turnstile") ||
		strings.Contains(low, "challenge-form")
}

func filterSearchResults(results []webSearchResult, allowlist, denylist []string, limit int) []webSearchResult {
	out := make([]webSearchResult, 0, min(limit, len(results)))
	for _, r := range results {
		if _, err := validatePublicURL(r.URL, allowlist, denylist); err != nil {
			continue
		}
		out = append(out, webSearchResult{
			Title:   strings.TrimSpace(r.Title),
			URL:     strings.TrimSpace(r.URL),
			Snippet: strings.TrimSpace(collapseInlineWhitespace(r.Snippet)),
		})
		if len(out) >= limit {
			break
		}
	}
	return out
}

func formatSearchResults(provider, query string, results []webSearchResult) string {
	if len(results) == 0 {
		return fmt.Sprintf("Provider: %s\nQuery: %s\n\nNo allowed search results found.\n", provider, query)
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Provider: %s\nQuery: %s\n\n", provider, query)
	for i, r := range results {
		title := r.Title
		if title == "" {
			title = r.URL
		}
		fmt.Fprintf(&sb, "%d. **%s**\n   URL: %s\n", i+1, title, r.URL)
		if r.Snippet != "" {
			fmt.Fprintf(&sb, "   %s\n", clipRunesWithNotice(r.Snippet, 400))
		}
	}
	return sb.String()
}
