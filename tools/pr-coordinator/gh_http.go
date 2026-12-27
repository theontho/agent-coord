package prcoord

// Persistent Go HTTP/2 + conditional ETag (304 Not Modified) GitHub API client
// for eligible `gh api` invocations, with automatic transparent fallback to the
// `gh` CLI for unsupported flags, missing/expired tokens, or when disabled via
// PR_COORD_GH_HTTP=0.

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	ghHTTPUserAgent      = "pr-coordinator/gh-http2"
	ghHTTPAccept         = "application/vnd.github+json"
	ghHTTPAPIVersion     = "2022-11-28"
	ghHTTPErrorBodyLimit = 1 << 20 // 1 MiB cap for error response bodies
	ghHTTPMaxRedirects   = 10

	ghETagDefaultMaxEntries = 512
	ghETagDefaultMaxBytes   = 32 << 20 // 32 MiB total cached bodies
	ghETagDefaultMaxEntry   = 4 << 20  // 4 MiB max single cached body

	ghTokenPositiveTTL = 15 * time.Minute
	ghTokenNegativeTTL = 30 * time.Second
	ghTokenFetchLimit  = 10 * time.Second
)

// ghHTTPMaxPages bounds paginated REST walks; var so tests can override it.
var ghHTTPMaxPages = 1000

// Package-level shared persistent HTTP/2 client & caches.
var (
	ghHTTPClient = newGhHTTPClient()
	ghETagStore  = newGhETagCache(ghETagDefaultMaxEntries, ghETagDefaultMaxBytes, ghETagDefaultMaxEntry)
	ghTokens     = newGhTokenCache()

	// Test seams (empty/nil in production). When ghHTTPTestBaseURL is set,
	// eligible `gh api` calls route to ghHTTPTestBaseURL using ghHTTPTestClient
	// (if non-nil) even when a FakeRunner is installed so unit tests can verify
	// both the HTTP/2 fast path and fallback paths without spawning real gh.
	ghHTTPTestBaseURL string
	ghHTTPTestClient  *http.Client
)

func newGhHTTPClient() *http.Client {
	tr := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 90 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &http.Client{
		Transport:     tr,
		CheckRedirect: ghHTTPCheckRedirect,
	}
}

func ghHTTPCheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= ghHTTPMaxRedirects {
		return errors.New("stopped after 10 redirects")
	}
	if len(via) > 0 {
		orig := via[0].URL
		if !strings.EqualFold(req.URL.Scheme, orig.Scheme) || !strings.EqualFold(req.URL.Host, orig.Host) {
			req.Header.Del("Authorization")
		}
	}
	return nil
}

// ---- entry point called from runCmdOpts ----

// tryGhAPIHTTP attempts to satisfy an eligible `gh api ...` invocation via the
// shared HTTP/2 client. When handled is false, nothing has been written to
// stdout or stderr and the caller falls back transparently to executing `gh`.
func tryGhAPIHTTP(ctx context.Context, argv []string, stdout, stderr io.Writer) (code int, handled bool, err error) {
	if len(argv) < 3 || argv[0] != "gh" || argv[1] != "api" {
		return 0, false, nil
	}
	curApp := app
	if curApp == nil {
		return 0, false, nil
	}
	env := curApp.Environ
	if v, ok := lookupEnv(env, "PR_COORD_GH_HTTP"); ok && strings.TrimSpace(v) == "0" {
		return 0, false, nil
	}
	testBase := ghHTTPTestBaseURL
	if testBase == "" {
		// In production, only intercept when running on the real OS runner and
		// not inside the integration test harness's fake-program environment.
		if _, isExec := curApp.Runner.(ExecRunner); !isExec {
			return 0, false, nil
		}
		if fakeAddr, _ := lookupEnv(env, "PR_COORD_FAKE_ADDR"); fakeAddr != "" {
			return 0, false, nil
		}
	}

	reqSpec, ok := parseGhAPIArgs(argv, env)
	if !ok {
		return 0, false, nil
	}

	token, fromCache, ok := resolveGhToken(ctx, curApp, reqSpec.host)
	if !ok || token == "" {
		return 0, false, nil
	}

	client := ghHTTPClient
	if testBase != "" && ghHTTPTestClient != nil {
		client = ghHTTPTestClient
	}

	return execGhAPIHTTP(ctx, client, testBase, env, reqSpec, token, fromCache, stdout, stderr)
}

// ---- CLI argument parser ----

type ghAPIField struct {
	key   string
	value any // string, int64, bool, or nil
}

type ghAPIRequest struct {
	endpoint  string
	isGraphQL bool
	method    string // "GET" or "POST"
	host      string
	paginate  bool
	slurp     bool
	fields    []ghAPIField
}

// parseGhAPIArgs parses `gh api ...` arguments strictly. Any unsupported flag,
// placeholder, file-read field (`@file`), nested bracket field, non-empty
// `--jq`, or unsupported HTTP verb returns (nil, false) so the caller falls
// back transparently to the `gh` CLI.
func parseGhAPIArgs(argv []string, env []string) (*ghAPIRequest, bool) {
	if len(argv) < 3 || argv[0] != "gh" || argv[1] != "api" {
		return nil, false
	}
	args := argv[2:]
	req := &ghAPIRequest{}
	var explicitMethod string
	var endpoint string
	var afterDoubleDash bool

	nextVal := func(i int, eqVal string, hasEq bool) (string, int, bool) {
		if hasEq {
			return eqVal, i, true
		}
		if i+1 >= len(args) {
			return "", i, false
		}
		return args[i+1], i + 1, true
	}

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !afterDoubleDash && arg == "--" {
			afterDoubleDash = true
			continue
		}
		if !afterDoubleDash && strings.HasPrefix(arg, "-") && arg != "-" {
			name, eqVal, hasEq := strings.Cut(arg, "=")
			switch name {
			case "-X", "--method":
				val, ni, ok := nextVal(i, eqVal, hasEq)
				if !ok {
					return nil, false
				}
				i = ni
				m := strings.ToUpper(strings.TrimSpace(val))
				if m != http.MethodGet && m != http.MethodPost {
					return nil, false
				}
				explicitMethod = m
			case "--paginate":
				if hasEq {
					b, err := strconv.ParseBool(eqVal)
					if err != nil {
						return nil, false
					}
					req.paginate = b
				} else {
					req.paginate = true
				}
			case "--slurp":
				if hasEq {
					b, err := strconv.ParseBool(eqVal)
					if err != nil {
						return nil, false
					}
					req.slurp = b
				} else {
					req.slurp = true
				}
			case "--jq":
				val, ni, ok := nextVal(i, eqVal, hasEq)
				if !ok || val != "" {
					return nil, false
				}
				i = ni
			case "--hostname":
				val, ni, ok := nextVal(i, eqVal, hasEq)
				if !ok || !isValidGhHost(val) {
					return nil, false
				}
				i = ni
				req.host = strings.TrimSpace(val)
			case "-f":
				val, ni, ok := nextVal(i, eqVal, hasEq)
				if !ok {
					return nil, false
				}
				i = ni
				f, ok := parseGhField(val, false)
				if !ok {
					return nil, false
				}
				req.fields = append(req.fields, f)
			case "-F":
				val, ni, ok := nextVal(i, eqVal, hasEq)
				if !ok {
					return nil, false
				}
				i = ni
				f, ok := parseGhField(val, true)
				if !ok {
					return nil, false
				}
				req.fields = append(req.fields, f)
			default:
				// Any other flag (-H, --header, --include, --template, --input,
				// --raw-field, --field, -q, --cache, etc.) falls back to `gh`.
				return nil, false
			}
			continue
		}
		if endpoint != "" {
			return nil, false
		}
		endpoint = arg
	}

	if endpoint == "" || endpoint == "-" {
		return nil, false
	}
	if strings.Contains(endpoint, "://") || strings.ContainsAny(endpoint, "{}") {
		return nil, false
	}
	endpoint = strings.TrimPrefix(endpoint, "/")
	if endpoint == "" || endpoint == "-" {
		return nil, false
	}
	pathPart, _, _ := strings.Cut(endpoint, "?")
	for _, seg := range strings.Split(pathPart, "/") {
		if seg == ".." {
			return nil, false
		}
	}

	if req.slurp && !req.paginate {
		return nil, false
	}

	req.endpoint = endpoint
	req.isGraphQL = endpoint == "graphql"

	if req.isGraphQL {
		if req.paginate || req.slurp {
			return nil, false
		}
		if explicitMethod != "" && explicitMethod != http.MethodPost {
			return nil, false
		}
		req.method = http.MethodPost
		hasQuery := false
		for _, f := range req.fields {
			if f.key == "query" {
				if _, isStr := f.value.(string); !isStr {
					return nil, false
				}
				hasQuery = true
			}
		}
		if !hasQuery {
			return nil, false
		}
	} else {
		if explicitMethod != "" {
			req.method = explicitMethod
		} else if len(req.fields) > 0 {
			req.method = http.MethodPost
		} else {
			req.method = http.MethodGet
		}
		if req.method != http.MethodGet && (req.paginate || req.slurp) {
			return nil, false
		}
	}

	if req.host == "" {
		if h, ok := lookupEnv(env, "GH_HOST"); ok && strings.TrimSpace(h) != "" {
			if !isValidGhHost(h) {
				return nil, false
			}
			req.host = strings.TrimSpace(h)
		} else {
			req.host = "github.com"
		}
	}
	return req, true
}

func isValidGhHost(h string) bool {
	h = strings.TrimSpace(h)
	if h == "" || strings.Contains(h, "://") || strings.ContainsAny(h, "/\\ \t\r\n") {
		return false
	}
	lower := strings.ToLower(h)
	// Data-residency *.ghe.com and explicit api.github.com use distinct API host
	// layouts; let the gh CLI handle them directly.
	if lower == "api.github.com" || strings.HasSuffix(lower, ".ghe.com") {
		return false
	}
	return true
}

func parseGhField(raw string, typed bool) (ghAPIField, bool) {
	k, v, ok := strings.Cut(raw, "=")
	if !ok || k == "" || strings.ContainsAny(k, "[]") {
		return ghAPIField{}, false
	}
	if !typed {
		return ghAPIField{key: k, value: v}, true
	}
	// -F magic handling: fall back to gh for @file/@- reads or repo placeholders.
	if strings.HasPrefix(v, "@") ||
		strings.Contains(v, "{owner}") ||
		strings.Contains(v, "{repo}") ||
		strings.Contains(v, "{branch}") {
		return ghAPIField{}, false
	}
	switch v {
	case "true":
		return ghAPIField{key: k, value: true}, true
	case "false":
		return ghAPIField{key: k, value: false}, true
	case "null":
		return ghAPIField{key: k, value: nil}, true
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil && strconv.FormatInt(n, 10) == v {
		return ghAPIField{key: k, value: n}, true
	}
	return ghAPIField{key: k, value: v}, true
}

func formatFieldQueryValue(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case int64:
		return strconv.FormatInt(x, 10)
	default:
		return fmt.Sprint(x)
	}
}

// ---- HTTP execution ----

func buildGhAPIURLAndBody(testBase string, req *ghAPIRequest) (string, []byte, error) {
	var rawURL string
	if testBase != "" {
		base := strings.TrimRight(testBase, "/")
		if req.isGraphQL {
			rawURL = base + "/graphql"
		} else {
			rawURL = base + "/" + req.endpoint
		}
	} else if strings.EqualFold(req.host, "github.com") {
		if req.isGraphQL {
			rawURL = "https://api.github.com/graphql"
		} else {
			rawURL = "https://api.github.com/" + req.endpoint
		}
	} else {
		if req.isGraphQL {
			rawURL = "https://" + req.host + "/api/graphql"
		} else {
			rawURL = "https://" + req.host + "/api/v3/" + req.endpoint
		}
	}

	if req.isGraphQL {
		var query string
		var opName string
		vars := map[string]any{}
		for _, f := range req.fields {
			switch f.key {
			case "query":
				if s, ok := f.value.(string); ok {
					query = s
				}
			case "operationName":
				if s, ok := f.value.(string); ok {
					opName = s
				}
			default:
				vars[f.key] = f.value
			}
		}
		payload := map[string]any{"query": query}
		if opName != "" {
			payload["operationName"] = opName
		}
		if len(vars) > 0 {
			payload["variables"] = vars
		}
		body, err := json.Marshal(payload)
		return rawURL, body, err
	}

	if req.method == http.MethodGet {
		if len(req.fields) > 0 {
			u, err := url.Parse(rawURL)
			if err != nil {
				return "", nil, err
			}
			q := u.Query()
			for _, f := range req.fields {
				q.Set(f.key, formatFieldQueryValue(f.value))
			}
			u.RawQuery = q.Encode()
			rawURL = u.String()
		}
		return rawURL, nil, nil
	}

	// REST POST JSON body.
	payload := make(map[string]any, len(req.fields))
	for _, f := range req.fields {
		payload[f.key] = f.value
	}
	body, err := json.Marshal(payload)
	return rawURL, body, err
}

func execGhAPIHTTP(
	ctx context.Context,
	client *http.Client,
	testBase string,
	env []string,
	spec *ghAPIRequest,
	token string,
	tokenFromCache bool,
	stdout, stderr io.Writer,
) (int, bool, error) {
	initialURL, reqBody, err := buildGhAPIURLAndBody(testBase, spec)
	if err != nil {
		return 0, false, nil
	}

	if spec.paginate {
		return execGhAPIPaginated(ctx, client, spec, initialURL, token, tokenFromCache, stdout, stderr)
	}

	etagEnabled := spec.method == http.MethodGet && !spec.isGraphQL
	if etagEnabled {
		if v, ok := lookupEnv(env, "PR_COORD_GH_ETAG"); ok && strings.TrimSpace(v) == "0" {
			etagEnabled = false
		}
	}

	var cacheKey, cachedETag string
	var cachedBody []byte
	var hasCached bool
	if etagEnabled {
		cacheKey = ghETagKey(initialURL, token)
		cachedETag, cachedBody, hasCached = ghETagStore.get(cacheKey)
	}

	httpReq, err := newGhHTTPRequest(ctx, spec.method, initialURL, reqBody, token)
	if err != nil {
		return 0, false, nil
	}
	if hasCached {
		httpReq.Header.Set("If-None-Match", cachedETag)
	}

	resp, err := client.Do(httpReq)
	if err != nil {
		return handleGhTransportError(ctx, spec.host, token, err, stderr)
	}

	if resp.StatusCode == http.StatusUnauthorized {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		if tokenFromCache {
			ghTokens.invalidate(spec.host)
		}
		return 0, false, nil
	}

	if resp.StatusCode == http.StatusNotModified && hasCached {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		newETag := resp.Header.Get("ETag")
		if newETag == "" {
			newETag = cachedETag
		}
		ghETagStore.touch(cacheKey, cachedETag, newETag, cachedBody)
		if stdout != nil && len(cachedBody) > 0 {
			if _, err := stdout.Write(cachedBody); err != nil {
				return 1, true, err
			}
		}
		return 0, true, nil
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, ghHTTPErrorBodyLimit))
		_ = resp.Body.Close()
		writeGhHTTPError(resp.StatusCode, resp.Header, body, stdout, stderr)
		return 1, true, nil
	}

	body, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		return handleGhTransportError(ctx, spec.host, token, readErr, stderr)
	}

	if etagEnabled && resp.StatusCode == http.StatusOK {
		if etag := resp.Header.Get("ETag"); etag != "" {
			ghETagStore.put(cacheKey, etag, body)
		}
	}

	if stdout != nil && len(body) > 0 {
		if _, err := stdout.Write(body); err != nil {
			return 1, true, err
		}
	}
	if spec.isGraphQL {
		if msgs := extractGraphQLErrorMessages(body); len(msgs) > 0 {
			if stderr != nil {
				fmt.Fprintf(stderr, "gh: %s\n", strings.Join(msgs, "; "))
			}
			return 1, true, nil
		}
	}
	return 0, true, nil
}

func execGhAPIPaginated(
	ctx context.Context,
	client *http.Client,
	spec *ghAPIRequest,
	initialURL string,
	token string,
	tokenFromCache bool,
	stdout, stderr io.Writer,
) (int, bool, error) {
	origURL, err := url.Parse(initialURL)
	if err != nil {
		return 0, false, nil
	}
	nextURL := initialURL
	seen := make(map[string]struct{}, 8)
	var pages [][]byte

	for page := 0; ; page++ {
		seen[nextURL] = struct{}{}

		httpReq, err := newGhHTTPRequest(ctx, http.MethodGet, nextURL, nil, token)
		if err != nil {
			return 0, false, nil
		}
		resp, err := client.Do(httpReq)
		if err != nil {
			return handleGhTransportError(ctx, spec.host, token, err, stderr)
		}

		if resp.StatusCode == http.StatusUnauthorized {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			if tokenFromCache {
				ghTokens.invalidate(spec.host)
			}
			return 0, false, nil
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, ghHTTPErrorBodyLimit))
			_ = resp.Body.Close()
			writeGhHTTPError(resp.StatusCode, resp.Header, body, stdout, stderr)
			return 1, true, nil
		}

		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			return handleGhTransportError(ctx, spec.host, token, readErr, stderr)
		}

		if spec.slurp {
			trimmed := bytes.TrimSpace(body)
			if len(trimmed) > 0 {
				pages = append(pages, trimmed)
			}
		} else if len(body) > 0 {
			pages = append(pages, body)
		}

		nextRel := parseNextLinkHeader(resp.Header.Values("Link"))
		if nextRel == "" {
			break
		}
		resolved, err := resp.Request.URL.Parse(nextRel)
		if err != nil {
			if stderr != nil {
				fmt.Fprintf(stderr, "gh: invalid pagination Link header on %s: %v\n", spec.host, err)
			}
			return 1, true, nil
		}
		// Never forward credentials to a different scheme/host via Link header.
		if !strings.EqualFold(resolved.Scheme, origURL.Scheme) || !strings.EqualFold(resolved.Host, origURL.Host) {
			if stderr != nil {
				fmt.Fprintf(stderr, "gh: error connecting to %s: pagination Link header redirected to untrusted host\n", spec.host)
			}
			return 1, true, nil
		}
		nextURL = resolved.String()
		if _, dup := seen[nextURL]; dup {
			if stderr != nil {
				fmt.Fprintf(stderr, "gh: pagination loop detected on %s (repeated next URL)\n", spec.host)
			}
			return 1, true, nil
		}
		if page+1 >= ghHTTPMaxPages {
			if stderr != nil {
				fmt.Fprintf(stderr, "gh: pagination exceeded maximum of %d pages on %s\n", ghHTTPMaxPages, spec.host)
			}
			return 1, true, nil
		}
	}

	if stdout != nil {
		if err := writeGhPaginatedStdout(stdout, pages, spec.slurp); err != nil {
			return 1, true, err
		}
	}
	return 0, true, nil
}

func writeGhPaginatedStdout(w io.Writer, pages [][]byte, slurp bool) error {
	if slurp {
		if _, err := w.Write([]byte{'['}); err != nil {
			return err
		}
		for i, p := range pages {
			if i > 0 {
				if _, err := w.Write([]byte{','}); err != nil {
					return err
				}
			}
			if _, err := w.Write(p); err != nil {
				return err
			}
		}
		if _, err := w.Write([]byte{']'}); err != nil {
			return err
		}
		return nil
	}
	for _, p := range pages {
		if _, err := w.Write(p); err != nil {
			return err
		}
	}
	return nil
}

func newGhHTTPRequest(ctx context.Context, method, rawURL string, body []byte, token string) (*http.Request, error) {
	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", ghHTTPAccept)
	req.Header.Set("X-GitHub-Api-Version", ghHTTPAPIVersion)
	req.Header.Set("User-Agent", ghHTTPUserAgent)
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	return req, nil
}

func handleGhTransportError(ctx context.Context, host, token string, err error, stderr io.Writer) (int, bool, error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return -1, true, ctxErr
	}
	if stderr != nil {
		msg := scrubGhSecret(err.Error(), token)
		fmt.Fprintf(stderr, "gh: error connecting to %s: %s\n", host, msg)
	}
	return 1, true, nil
}

func scrubGhSecret(s, secret string) string {
	if secret == "" {
		return s
	}
	return strings.ReplaceAll(s, secret, "[REDACTED]")
}

func writeGhHTTPError(status int, hdr http.Header, body []byte, stdout, stderr io.Writer) {
	if stdout != nil && len(body) > 0 {
		_, _ = stdout.Write(body)
	}
	if stderr == nil {
		return
	}
	var parsed struct {
		Message string `json:"message"`
	}
	msg := ""
	if json.Unmarshal(body, &parsed) == nil {
		msg = strings.TrimSpace(parsed.Message)
	}
	retryAfter := strings.TrimSpace(hdr.Get("Retry-After"))
	rateLimitZero := strings.TrimSpace(hdr.Get("X-RateLimit-Remaining")) == "0"
	isRateLimit := status == http.StatusTooManyRequests ||
		(status == http.StatusForbidden && (rateLimitZero || retryAfter != ""))

	if msg == "" {
		switch {
		case isRateLimit:
			msg = "API rate limit exceeded"
		default:
			msg = http.StatusText(status)
			if msg == "" {
				msg = "request failed"
			}
		}
	} else if isRateLimit && !strings.Contains(strings.ToLower(msg), "rate limit") {
		msg = "API rate limit exceeded: " + msg
	}

	if retryAfter != "" {
		fmt.Fprintf(stderr, "gh: %s (HTTP %d, Retry-After: %s)\n", msg, status, retryAfter)
		return
	}
	fmt.Fprintf(stderr, "gh: %s (HTTP %d)\n", msg, status)
}

func extractGraphQLErrorMessages(body []byte) []string {
	var resp struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if json.Unmarshal(body, &resp) != nil || len(resp.Errors) == 0 {
		return nil
	}
	msgs := make([]string, 0, len(resp.Errors))
	for _, e := range resp.Errors {
		if m := strings.TrimSpace(e.Message); m != "" {
			msgs = append(msgs, m)
		}
	}
	if len(msgs) == 0 {
		return []string{"GraphQL request returned errors"}
	}
	return msgs
}

// parseNextLinkHeader extracts the URL for rel="next" from RFC 8288 Link headers.
func parseNextLinkHeader(values []string) string {
	for _, raw := range values {
		parts := splitLinkHeaderParts(raw)
		for _, part := range parts {
			part = strings.TrimSpace(part)
			if !strings.HasPrefix(part, "<") {
				continue
			}
			end := strings.IndexByte(part, '>')
			if end <= 1 {
				continue
			}
			linkURL := strings.TrimSpace(part[1:end])
			params := part[end+1:]
			for _, p := range strings.Split(params, ";") {
				k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
				if !ok || !strings.EqualFold(strings.TrimSpace(k), "rel") {
					continue
				}
				v = strings.Trim(strings.TrimSpace(v), `"`)
				for _, rel := range strings.Fields(v) {
					if strings.EqualFold(rel, "next") {
						return linkURL
					}
				}
			}
		}
	}
	return ""
}

// splitLinkHeaderParts splits a Link header on commas outside <...> and "...".
func splitLinkHeaderParts(s string) []string {
	var parts []string
	inAngle := false
	inQuote := false
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '<':
			if !inQuote {
				inAngle = true
			}
		case '>':
			if !inQuote {
				inAngle = false
			}
		case '"':
			if !inAngle {
				inQuote = !inQuote
			}
		case ',':
			if !inAngle && !inQuote {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, s[start:])
	return parts
}

// ---- token resolution & single-flight cache ----

type ghTokenEntry struct {
	token     string
	fetchedAt time.Time
	failedAt  time.Time
	inFlight  chan struct{}
}

type ghTokenCache struct {
	mu      sync.Mutex
	entries map[string]*ghTokenEntry
}

func newGhTokenCache() *ghTokenCache {
	return &ghTokenCache{entries: map[string]*ghTokenEntry{}}
}

func (c *ghTokenCache) invalidate(host string) {
	prefix := strings.ToLower(strings.TrimSpace(host))
	c.mu.Lock()
	for k := range c.entries {
		if k == prefix || strings.HasPrefix(k, prefix+"\x00") {
			delete(c.entries, k)
		}
	}
	c.mu.Unlock()
}

func ghTokenCacheKey(host string, env []string) string {
	h := strings.ToLower(strings.TrimSpace(host))
	cfgDir, _ := lookupEnv(env, "GH_CONFIG_DIR")
	xdgCfg, _ := lookupEnv(env, "XDG_CONFIG_HOME")
	home, _ := lookupEnv(env, "HOME")
	if cfgDir == "" && xdgCfg == "" && home == "" {
		return h
	}
	return h + "\x00" + cfgDir + "\x00" + xdgCfg + "\x00" + home
}

func (c *ghTokenCache) reset() {
	c.mu.Lock()
	c.entries = map[string]*ghTokenEntry{}
	c.mu.Unlock()
}

func resolveGhToken(ctx context.Context, curApp *App, host string) (token string, fromCache bool, ok bool) {
	env := curApp.Environ
	if strings.EqualFold(host, "github.com") {
		if t, found := lookupEnv(env, "GH_TOKEN"); found && strings.TrimSpace(t) != "" {
			return strings.TrimSpace(t), false, true
		}
		if t, found := lookupEnv(env, "GITHUB_TOKEN"); found && strings.TrimSpace(t) != "" {
			return strings.TrimSpace(t), false, true
		}
	} else {
		if t, found := lookupEnv(env, "GH_ENTERPRISE_TOKEN"); found && strings.TrimSpace(t) != "" {
			return strings.TrimSpace(t), false, true
		}
		if t, found := lookupEnv(env, "GITHUB_ENTERPRISE_TOKEN"); found && strings.TrimSpace(t) != "" {
			return strings.TrimSpace(t), false, true
		}
	}

	t, ok := ghTokens.getOrFetch(ctx, curApp, host)
	return t, ok, ok
}

func (c *ghTokenCache) getOrFetch(ctx context.Context, curApp *App, host string) (string, bool) {
	key := ghTokenCacheKey(host, curApp.Environ)
	for {
		now := time.Now()
		c.mu.Lock()
		ent := c.entries[key]
		if ent != nil {
			if ent.inFlight != nil {
				waitCh := ent.inFlight
				c.mu.Unlock()
				select {
				case <-waitCh:
					continue
				case <-ctx.Done():
					return "", false
				}
			}
			if ent.token != "" && now.Sub(ent.fetchedAt) < ghTokenPositiveTTL {
				tok := ent.token
				c.mu.Unlock()
				return tok, true
			}
			if ent.token == "" && now.Sub(ent.failedAt) < ghTokenNegativeTTL {
				c.mu.Unlock()
				return "", false
			}
		}

		inFlight := make(chan struct{})
		ent = &ghTokenEntry{inFlight: inFlight}
		c.entries[key] = ent
		c.mu.Unlock()

		tok, ok := fetchGhAuthToken(ctx, curApp, host)

		c.mu.Lock()
		// Only overwrite if our entry wasn't invalidated while in flight.
		if c.entries[key] == ent {
			if ok && tok != "" {
				ent.token = tok
				ent.fetchedAt = time.Now()
				ent.failedAt = time.Time{}
			} else if ctx.Err() != nil {
				// Caller cancellation should not negative-cache an auth failure.
				delete(c.entries, key)
			} else {
				ent.token = ""
				ent.fetchedAt = time.Time{}
				ent.failedAt = time.Now()
			}
			ent.inFlight = nil
		}
		close(inFlight)
		c.mu.Unlock()
		return tok, ok
	}
}

func fetchGhAuthToken(ctx context.Context, curApp *App, host string) (string, bool) {
	if curApp == nil || curApp.Runner == nil {
		return "", false
	}
	tctx, cancel := context.WithTimeout(ctx, ghTokenFetchLimit)
	defer cancel()
	var stdout, stderr bytes.Buffer
	code, err := RunCmd(tctx, curApp.Runner, &Cmd{
		Args:   []string{"gh", "auth", "token", "--hostname", host},
		Env:    curApp.Environ,
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if err != nil || code != 0 {
		return "", false
	}
	tok := strings.TrimSpace(stdout.String())
	if tok == "" {
		return "", false
	}
	return tok, true
}

// ---- bounded thread-safe LRU ETag cache ----

type ghETagItem struct {
	key  string
	etag string
	body []byte
}

type ghETagCache struct {
	mu            sync.Mutex
	maxEntries    int
	maxBytes      int64
	maxEntryBytes int64
	totalBytes    int64
	lru           *list.List
	items         map[string]*list.Element
}

func newGhETagCache(maxEntries int, maxBytes, maxEntryBytes int64) *ghETagCache {
	return &ghETagCache{
		maxEntries:    maxEntries,
		maxBytes:      maxBytes,
		maxEntryBytes: maxEntryBytes,
		lru:           list.New(),
		items:         make(map[string]*list.Element, min(maxEntries, 64)),
	}
}

func ghETagKey(rawURL, token string) string {
	sum := sha256.Sum256([]byte(token))
	return rawURL + "\x00" + hex.EncodeToString(sum[:16])
}

func (c *ghETagCache) get(key string) (etag string, body []byte, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, found := c.items[key]
	if !found {
		return "", nil, false
	}
	c.lru.MoveToFront(elem)
	it := elem.Value.(*ghETagItem)
	return it.etag, it.body, true
}

func (c *ghETagCache) put(key, etag string, body []byte) {
	if etag == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.putLocked(key, etag, body)
}

func (c *ghETagCache) putLocked(key, etag string, body []byte) {
	size := int64(len(body))
	if size > c.maxEntryBytes || size > c.maxBytes || c.maxEntries <= 0 {
		if elem, found := c.items[key]; found {
			c.removeElementLocked(elem)
		}
		return
	}
	// Store an immutable copy so callers cannot mutate cached bytes.
	copied := make([]byte, len(body))
	copy(copied, body)

	if elem, found := c.items[key]; found {
		it := elem.Value.(*ghETagItem)
		c.totalBytes -= int64(len(it.body))
		it.etag = etag
		it.body = copied
		c.totalBytes += size
		c.lru.MoveToFront(elem)
	} else {
		it := &ghETagItem{key: key, etag: etag, body: copied}
		elem := c.lru.PushFront(it)
		c.items[key] = elem
		c.totalBytes += size
	}
	for len(c.items) > c.maxEntries || c.totalBytes > c.maxBytes {
		back := c.lru.Back()
		if back == nil {
			break
		}
		c.removeElementLocked(back)
	}
}

func (c *ghETagCache) touch(key, validatedETag, newETag string, body []byte) {
	if newETag == "" {
		newETag = validatedETag
	}
	if newETag == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, found := c.items[key]; found {
		it := elem.Value.(*ghETagItem)
		// Only update the validator when the cached body still matches the
		// snapshot validated by this 304 response.
		if it.etag == validatedETag && bytes.Equal(it.body, body) {
			it.etag = newETag
			c.lru.MoveToFront(elem)
		}
		return
	}
	c.putLocked(key, newETag, body)
}

func (c *ghETagCache) removeElementLocked(elem *list.Element) {
	it := elem.Value.(*ghETagItem)
	c.totalBytes -= int64(len(it.body))
	delete(c.items, it.key)
	c.lru.Remove(elem)
}

func (c *ghETagCache) stats() (entries int, totalBytes int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.items), c.totalBytes
}

func (c *ghETagCache) reset() {
	c.mu.Lock()
	c.lru.Init()
	c.items = make(map[string]*list.Element, min(c.maxEntries, 64))
	c.totalBytes = 0
	c.mu.Unlock()
}
