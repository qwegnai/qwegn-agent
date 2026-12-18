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

var (
	reDDGLink    = regexp.MustCompile(`(?is)<a[^>]*class="[^"]*result__a[^"]*"[^>]*href="([^"]+)"[^>]*>(.*?)</a>`)
	reDDGSnippet = regexp.MustCompile(`(?is)<a[^>]*class="[^"]*result__snippet[^"]*"[^>]*>(.*?)</a>|<div[^>]*class="[^"]*result__snippet[^"]*"[^>]*>(.*?)</div>`)
	reHTMLTag    = regexp.MustCompile(`<[^>]+>`)
)

type webSearchArgs struct {
	Query     string `json:"query"`
	Limit     int    `json:"limit"`
	Domain    string `json:"domain"`
	Freshness string `json:"freshness"`
}

type webSearchQuery struct {
	provider  string
	query     string
	domain    string
	freshness string
	limit     int
	now       time.Time
}

type webSearchResult struct {
	Title   string
	URL     string
	Snippet string
}

func executeWebSearch(ctx context.Context, env ExecEnv, rt *webRuntime, rawArgs json.RawMessage) (Output, error) {
	if err := ctx.Err(); err != nil {
		return Output{}, err
	}
	if !env.WebToolsEnabled {
		return Output{}, ErrWebDisabled
	}

	req, err := parseAndResolveWebSearch(env, rawArgs)
	if err != nil {
		return Output{}, err
	}
	now := rt.now()
	cacheKey := buildSearchCacheKey(req, env.WebDomainAllowlist, env.WebDomainDenylist)
	if cached, hit := rt.searchCache.get(cacheKey, now); hit {
		return Output{Raw: []byte(cached), FromExternal: true}, nil
	}
	if allowed, retryAfter := rt.searchCache.allowSearch(env.SessionID, now); !allowed {
		return Output{}, fmt.Errorf("%w: web_search rate limit reached for this session; retry in %ds", ErrWebBlocked, max(1, int(retryAfter.Seconds())))
	}

	req.now = now
	results, err := dispatchWebSearch(ctx, env, rt, os.Getenv, req)
	if err != nil {
		return Output{}, err
	}

	filtered := filterSearchResults(results, env.WebDomainAllowlist, env.WebDomainDenylist, req.limit)
	formatted := formatSearchResults(req.provider, req.query, filtered)
	rt.searchCache.put(cacheKey, formatted, now)
	return Output{
		Raw:          []byte(formatted),
		FromExternal: true,
	}, nil
}

func parseAndResolveWebSearch(env ExecEnv, rawArgs json.RawMessage) (webSearchQuery, error) {
	var args webSearchArgs
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return webSearchQuery{}, err
	}
	query := strings.TrimSpace(args.Query)
	if query == "" {
		return webSearchQuery{}, fmt.Errorf("%w: web_search requires non-empty query", ErrInvalidArgs)
	}
	domain, err := validateDomainHint(args.Domain)
	if err != nil {
		return webSearchQuery{}, err
	}
	freshness, err := normalizeSearchFreshness(args.Freshness)
	if err != nil {
		return webSearchQuery{}, err
	}
	provider, err := resolveSearchProvider(env, os.Getenv)
	if err != nil {
		return webSearchQuery{}, err
	}
	return webSearchQuery{
		provider:  provider,
		query:     query,
		domain:    domain,
		freshness: freshness,
		limit:     clampSearchLimit(args.Limit),
	}, nil
}

func normalizeSearchFreshness(raw string) (string, error) {
	f := strings.ToLower(strings.TrimSpace(raw))
	switch f {
	case "", "day", "week", "month":
		return f, nil
	default:
		return "", fmt.Errorf("%w: web_search freshness must be 'day', 'week', or 'month'", ErrInvalidArgs)
	}
}

func buildSearchCacheKey(req webSearchQuery, allowlist, denylist []string) string {
	return strings.Join([]string{
		req.provider,
		req.domain,
		req.freshness,
		strconv.Itoa(req.limit),
		strings.ToLower(req.query),
		strings.Join(allowlist, ","),
		strings.Join(denylist, ","),
	}, "|")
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
	rt *webRuntime,
	getenv func(string) string,
	req webSearchQuery,
) ([]webSearchResult, error) {
	client := rt.client(env.ToolTimeout, nil, nil)
	switch req.provider {
	case "exa":
		return searchExa(ctx, client, getenv("EXA_API_KEY"), req)
	case "tavily":
		return searchTavily(ctx, client, getenv("TAVILY_API_KEY"), req)
	case "brave":
		return searchBrave(ctx, client, getenv("BRAVE_SEARCH_API_KEY"), req)
	case "searxng":
		return searchSearXNG(ctx, rt, env.ToolTimeout, resolveSearXNGEndpoint(env, getenv), req)
	case "ddg":
		return searchDDG(ctx, client, req)
	default:
		return nil, fmt.Errorf("%w: unsupported web_search provider %q", ErrInvalidArgs, req.provider)
	}
}

func freshnessDuration(freshness string) (time.Duration, bool) {
	switch freshness {
	case "day":
		return 24 * time.Hour, true
	case "week":
		return 7 * 24 * time.Hour, true
	case "month":
		return 30 * 24 * time.Hour, true
	default:
		return 0, false
	}
}

func searchExa(ctx context.Context, client *http.Client, apiKey string, sreq webSearchQuery) ([]webSearchResult, error) {
	payload := map[string]any{
		"query":      sreq.query,
		"numResults": sreq.limit,
		"contents":   map[string]any{"highlights": map[string]any{"numSentences": 2}},
	}
	if sreq.domain != "" {
		payload["includeDomains"] = []string{sreq.domain}
	}
	if d, ok := freshnessDuration(sreq.freshness); ok {
		payload["startPublishedDate"] = sreq.now.Add(-d).UTC().Format(time.RFC3339)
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

func searchTavily(ctx context.Context, client *http.Client, apiKey string, sreq webSearchQuery) ([]webSearchResult, error) {
	payload := map[string]any{
		"api_key":     strings.TrimSpace(apiKey),
		"query":       sreq.query,
		"max_results": sreq.limit,
	}
	if sreq.domain != "" {
		payload["include_domains"] = []string{sreq.domain}
	}
	if sreq.freshness != "" {
		payload["time_range"] = sreq.freshness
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

func searchBrave(ctx context.Context, client *http.Client, apiKey string, sreq webSearchQuery) ([]webSearchResult, error) {
	q := sreq.query
	if sreq.domain != "" {
		q = fmt.Sprintf("site:%s %s", sreq.domain, sreq.query)
	}
	u := "https://api.search.brave.com/res/v1/web/search?q=" + url.QueryEscape(q) + "&count=" + strconv.Itoa(sreq.limit)
	switch sreq.freshness {
	case "day":
		u += "&freshness=pd"
	case "week":
		u += "&freshness=pw"
	case "month":
		u += "&freshness=pm"
	}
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
	rt *webRuntime,
	timeout time.Duration,
	endpoint string,
	sreq webSearchQuery,
) ([]webSearchResult, error) {
	base, err := url.Parse(endpoint)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Hostname() == "" {
		return nil, fmt.Errorf("%w: invalid searxng endpoint %q", ErrInvalidArgs, endpoint)
	}
	q := sreq.query
	if sreq.domain != "" {
		q = fmt.Sprintf("site:%s %s", sreq.domain, sreq.query)
	}
	searchURL := strings.TrimRight(base.String(), "/") + "/search?format=json&q=" + url.QueryEscape(q)
	if sreq.freshness != "" {
		searchURL += "&time_range=" + url.QueryEscape(sreq.freshness)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, searchURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", defaultUserAgent)

	client := rt.searxngClient(timeout, base.Host)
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
	out := make([]webSearchResult, 0, min(sreq.limit, len(parsed.Results)))
	for _, r := range parsed.Results {
		out = append(out, webSearchResult{Title: r.Title, URL: r.URL, Snippet: r.Content})
		if len(out) >= sreq.limit {
			break
		}
	}
	return out, nil
}

func searchDDG(ctx context.Context, client *http.Client, sreq webSearchQuery) ([]webSearchResult, error) {
	q := sreq.query
	if sreq.domain != "" {
		q = fmt.Sprintf("site:%s %s", sreq.domain, sreq.query)
	}
	u := "https://html.duckduckgo.com/html/?q=" + url.QueryEscape(q)
	switch sreq.freshness {
	case "day":
		u += "&df=d"
	case "week":
		u += "&df=w"
	case "month":
		u += "&df=m"
	}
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
	results := parseDDGHTMLResults(body, sreq.limit)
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
	linkMatches := reDDGLink.FindAllStringSubmatchIndex(raw, limit*2)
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
		if sm := reDDGSnippet.FindStringSubmatch(raw[loc[1]:segEnd]); len(sm) >= 3 {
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
	clean := reHTMLTag.ReplaceAllString(s, " ")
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
