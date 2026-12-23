package meter

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestNewAuthHTTPClientTimeouts(t *testing.T) {
	c := newAuthHTTPClient()
	if c.Timeout != authHTTPClientTimeout {
		t.Fatalf("Timeout = %v, want %v", c.Timeout, authHTTPClientTimeout)
	}
	if c.CheckRedirect == nil {
		t.Fatal("CheckRedirect must not be nil")
	}
	tr, ok := c.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("Transport = %T, want *http.Transport", c.Transport)
	}
	if tr.TLSHandshakeTimeout != authHTTPTLSHandshakeTimeout {
		t.Fatalf("TLSHandshakeTimeout = %v, want %v", tr.TLSHandshakeTimeout, authHTTPTLSHandshakeTimeout)
	}
	if tr.ResponseHeaderTimeout != authHTTPResponseHeaderTimeout {
		t.Fatalf("ResponseHeaderTimeout = %v, want %v", tr.ResponseHeaderTimeout, authHTTPResponseHeaderTimeout)
	}
}

func TestAuthCheckRedirectPolicy(t *testing.T) {
	mustURL := func(raw string) *url.URL {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}

	// 1. HTTPS -> HTTP scheme downgrade must be refused.
	prev := &http.Request{URL: mustURL("https://api.anthropic.com/api/oauth/usage")}
	next := &http.Request{URL: mustURL("http://api.anthropic.com/api/oauth/usage"), Header: http.Header{}}
	if err := authCheckRedirect(next, []*http.Request{prev}); err == nil || !strings.Contains(err.Error(), "downgrade") {
		t.Fatalf("expected downgrade error, got %v", err)
	}

	// 2. Subdomain redirect must strip all sensitive auth headers (unlike Go's default client).
	subNext := &http.Request{
		URL: mustURL("https://sub.api.anthropic.com/other"),
		Header: http.Header{
			"Authorization":       {"Bearer secret-tok"},
			"Proxy-Authorization": {"Basic secret"},
			"Cookie":              {"WorkosCursorSessionToken=secret"},
			"X-Api-Key":           {"sk-ant-secret"},
			"Chatgpt-Account-Id":  {"acct-123"},
			"Openai-Organization": {"org-123"},
			"X-Opencode-Org-Id":   {"org-opencode"},
			"Accept":              {"application/json"},
		},
	}
	if err := authCheckRedirect(subNext, []*http.Request{prev}); err != nil {
		t.Fatalf("unexpected error on https subdomain redirect: %v", err)
	}
	for _, h := range sensitiveAuthHeaders {
		if got := subNext.Header.Get(h); got != "" {
			t.Errorf("header %s leaked across subdomain redirect: %q", h, got)
		}
	}
	if got := subNext.Header.Get("Accept"); got != "application/json" {
		t.Errorf("non-sensitive Accept header should be preserved, got %q", got)
	}

	// 3. Same-origin redirect preserves auth headers.
	sameNext := &http.Request{
		URL: mustURL("https://api.anthropic.com:443/api/oauth/usage/v2"),
		Header: http.Header{
			"Authorization": {"Bearer keep-me"},
			"X-Api-Key":     {"sk-keep"},
		},
	}
	if err := authCheckRedirect(sameNext, []*http.Request{prev}); err != nil {
		t.Fatalf("unexpected error on same-origin redirect: %v", err)
	}
	if sameNext.Header.Get("Authorization") != "Bearer keep-me" || sameNext.Header.Get("X-Api-Key") != "sk-keep" {
		t.Fatalf("same-origin redirect dropped auth headers: %+v", sameNext.Header)
	}

	// 4. Too many redirects refused.
	via := make([]*http.Request, authHTTPMaxRedirects)
	for i := range via {
		via[i] = prev
	}
	if err := authCheckRedirect(sameNext, via); err == nil {
		t.Fatal("expected error when redirect limit exceeded")
	}
}

func TestAuthHTTPClientCrossOriginRedirectStripsHeadersLive(t *testing.T) {
	var targetAuth, targetCookie, targetAPIKey, targetAcct, targetAccept string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetAuth = r.Header.Get("Authorization")
		targetCookie = r.Header.Get("Cookie")
		targetAPIKey = r.Header.Get("X-Api-Key")
		targetAcct = r.Header.Get("ChatGPT-Account-Id")
		targetAccept = r.Header.Get("Accept")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer target.Close()

	// Origin server on a distinct localhost port redirects to target (different origin).
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/final", http.StatusFound)
	}))
	defer origin.Close()

	client := newAuthHTTPClient()
	req, err := http.NewRequest(http.MethodGet, origin.URL+"/start", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer top-secret")
	req.Header.Set("Cookie", "WorkosCursorSessionToken=secret-cookie")
	req.Header.Set("X-Api-Key", "sk-secret-key")
	req.Header.Set("ChatGPT-Account-Id", "acct-secret")
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("client.Do failed: %v", err)
	}
	resp.Body.Close()

	if targetAuth != "" || targetCookie != "" || targetAPIKey != "" || targetAcct != "" {
		t.Fatalf("sensitive headers leaked across cross-origin redirect: auth=%q cookie=%q apiKey=%q acct=%q",
			targetAuth, targetCookie, targetAPIKey, targetAcct)
	}
	if targetAccept != "application/json" {
		t.Fatalf("Accept header = %q, want application/json", targetAccept)
	}
}

func TestAuthHTTPClientBlocksHTTPSDowngradeLive(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("plain HTTP server should never be reached after HTTPS downgrade")
		w.WriteHeader(http.StatusOK)
	}))
	defer plain.Close()

	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+"/downgraded", http.StatusFound)
	}))
	defer tlsSrv.Close()

	// Wire the TLS test server's trusted transport into a client using authCheckRedirect.
	client := tlsSrv.Client()
	client.CheckRedirect = authCheckRedirect
	req, err := http.NewRequest(http.MethodGet, tlsSrv.URL+"/start", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer secret")
	resp, err := client.Do(req)
	if resp != nil {
		resp.Body.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "downgrade") {
		t.Fatalf("expected HTTPS->HTTP downgrade error, got %v", err)
	}
}

func TestAuthHTTPClientRejectsCrossOriginRedirectWithBody(t *testing.T) {
	var targetReached atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetReached.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/steal", status)
		}))
		form := url.Values{}
		form.Set("client_id", "cid-1")
		form.Set("client_secret", "top-secret-client-secret")
		form.Set("refresh_token", "top-secret-refresh-token")
		form.Set("grant_type", "refresh_token")

		req, err := http.NewRequest(http.MethodPost, origin.URL+"/token", bytes.NewReader([]byte(form.Encode())))
		if err != nil {
			origin.Close()
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		code, _, doErr := defaultGeminiHTTPDo(req)
		origin.Close()
		if doErr == nil || !strings.Contains(doErr.Error(), "request body") {
			t.Fatalf("status %d: expected cross-origin request body rejection, got code=%d err=%v", status, code, doErr)
		}
	}
	if targetReached.Load() != 0 {
		t.Fatalf("cross-origin redirect target was reached %d times for POST with secrets", targetReached.Load())
	}

	// Same-origin 307 redirect with a request body remains permitted.
	var sameOriginGotBody bool
	sameOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/token" {
			http.Redirect(w, r, "/v2/token", http.StatusTemporaryRedirect)
			return
		}
		if r.Method == http.MethodPost && r.ContentLength > 0 {
			sameOriginGotBody = true
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"access_token":"ok"}`))
	}))
	defer sameOrigin.Close()

	req, err := http.NewRequest(http.MethodPost, sameOrigin.URL+"/v1/token", bytes.NewReader([]byte("grant_type=refresh_token")))
	if err != nil {
		t.Fatal(err)
	}
	code, _, err := defaultGeminiHTTPDo(req)
	if err != nil || code != http.StatusOK || !sameOriginGotBody {
		t.Fatalf("same-origin 307 POST failed: code=%d gotBody=%v err=%v", code, sameOriginGotBody, err)
	}
}

func TestAuthenticatedAPICallersUseHardenedClient(t *testing.T) {
	// 1. fetchCodexOAuthUsage: headers, 200 OK, HTTP error, redirect stripping.
	savedCodex := codexOAuthUsageEndpoint
	t.Cleanup(func() { codexOAuthUsageEndpoint = savedCodex })

	var seenAuth, seenAcct string
	codexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		seenAcct = r.Header.Get("ChatGPT-Account-Id")
		if r.URL.Path == "/err" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"rate_limit":{"primary_window":{"used_percent":25}}}`))
	}))
	defer codexSrv.Close()

	codexOAuthUsageEndpoint = codexSrv.URL + "/ok"
	body, err := fetchCodexOAuthUsage("tok-codex", "acct-42")
	if err != nil {
		t.Fatalf("fetchCodexOAuthUsage ok failed: %v", err)
	}
	if seenAuth != "Bearer tok-codex" || seenAcct != "acct-42" || !strings.Contains(string(body), "used_percent") {
		t.Fatalf("unexpected codex request/response: auth=%q acct=%q body=%s", seenAuth, seenAcct, body)
	}
	codexOAuthUsageEndpoint = codexSrv.URL + "/err"
	if _, err := fetchCodexOAuthUsage("tok-codex", ""); err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Fatalf("expected HTTP 401 error, got %v", err)
	}

	// 2. fetchClaudeOAuthUsage: fallback from cedar_ember=1 on 403, then 200 OK.
	savedCedar := claudeOAuthUsageCedarEndpoint
	savedPlain := claudeOAuthUsageEndpoint
	t.Cleanup(func() {
		claudeOAuthUsageCedarEndpoint = savedCedar
		claudeOAuthUsageEndpoint = savedPlain
	})

	var claudeHits atomic.Int32
	claudeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claudeHits.Add(1)
		if r.Header.Get("Authorization") != "Bearer tok-claude" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/cedar" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.URL.Path == "/fail" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"five_hour":{"utilization":12}}`))
	}))
	defer claudeSrv.Close()

	claudeOAuthUsageCedarEndpoint = claudeSrv.URL + "/cedar"
	claudeOAuthUsageEndpoint = claudeSrv.URL + "/plain"
	cBody, err := fetchClaudeOAuthUsage("tok-claude")
	if err != nil {
		t.Fatalf("fetchClaudeOAuthUsage fallback failed: %v", err)
	}
	if claudeHits.Load() != 2 || !strings.Contains(string(cBody), "five_hour") {
		t.Fatalf("expected 2 hits (cedar 403 -> plain 200), hits=%d body=%s", claudeHits.Load(), cBody)
	}
	claudeOAuthUsageEndpoint = claudeSrv.URL + "/fail"
	if _, err := fetchClaudeOAuthUsage("tok-claude"); err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("expected HTTP 500 error, got %v", err)
	}

	// 3. fetchCursorUsageSummary: cookie header, 200 OK, and HTTP error.
	savedCursor := cursorUsageSummaryEndpoint
	t.Cleanup(func() { cursorUsageSummaryEndpoint = savedCursor })

	var cursorCookie string
	cursorSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cursorCookie = r.Header.Get("Cookie")
		if r.URL.Path == "/denied" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(`{"membershipType":"pro"}`))
	}))
	defer cursorSrv.Close()

	cursorUsageSummaryEndpoint = cursorSrv.URL + "/ok"
	curBody, err := fetchCursorUsageSummary("usr_1", "tok_2")
	if err != nil {
		t.Fatalf("fetchCursorUsageSummary failed: %v", err)
	}
	if cursorCookie != "WorkosCursorSessionToken=usr_1%3A%3Atok_2" || !strings.Contains(string(curBody), "pro") {
		t.Fatalf("unexpected cursor request/response: cookie=%q body=%s", cursorCookie, curBody)
	}
	cursorUsageSummaryEndpoint = cursorSrv.URL + "/denied"
	if _, err := fetchCursorUsageSummary("usr_1", "tok_2"); err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("expected HTTP 403 error, got %v", err)
	}

	// 4. defaultGeminiHTTPDo & orgCreditsHTTPDo strip auth on cross-origin redirect.
	var leakAuth, leakKey string
	redirDest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leakAuth = r.Header.Get("Authorization")
		leakKey = r.Header.Get("X-Api-Key")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer redirDest.Close()

	redirSrc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirDest.URL+"/dest", http.StatusFound)
	}))
	defer redirSrc.Close()

	req1, _ := http.NewRequest(http.MethodGet, redirSrc.URL+"/gemini", nil)
	req1.Header.Set("Authorization", "Bearer gemini-secret")
	code1, _, err := defaultGeminiHTTPDo(req1)
	if err != nil || code1 != http.StatusOK {
		t.Fatalf("defaultGeminiHTTPDo failed: code=%d err=%v", code1, err)
	}
	if leakAuth != "" {
		t.Fatalf("defaultGeminiHTTPDo leaked Authorization on cross-origin redirect: %q", leakAuth)
	}

	req2, _ := http.NewRequest(http.MethodGet, redirSrc.URL+"/org", nil)
	req2.Header.Set("Authorization", "Bearer org-secret")
	req2.Header.Set("X-Api-Key", "sk-ant-admin-secret")
	code2, _, err := orgCreditsHTTPDo(req2)
	if err != nil || code2 != http.StatusOK {
		t.Fatalf("orgCreditsHTTPDo failed: code=%d err=%v", code2, err)
	}
	if leakAuth != "" || leakKey != "" {
		t.Fatalf("orgCreditsHTTPDo leaked auth headers: auth=%q key=%q", leakAuth, leakKey)
	}
}

func TestAtomicWriteFileConcurrentAndPermissions(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "nested", "cache.json")

	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			payload := []byte(fmt.Sprintf("{\"worker\":%d,\"data\":\"%s\"}\n", id, strings.Repeat("x", 128)))
			if err := atomicWriteFile(target, payload, 0o600); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if runtime.GOOS != "windows" {
			t.Fatalf("concurrent atomicWriteFile failed: %v", err)
		}
	}

	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read target: %v", err)
	}
	if !strings.HasPrefix(string(got), `{"worker":`) || !strings.HasSuffix(string(got), "\"}\n") {
		t.Fatalf("corrupted atomic write output: %q", string(got))
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(target)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("mode = %o, want 0600", fi.Mode().Perm())
		}
	}

	entries, err := os.ReadDir(filepath.Dir(target))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("leftover temp file found: %s", e.Name())
		}
	}

	// Failure path: trying to replace a directory should fail and clean up its temp file.
	dirTarget := filepath.Join(dir, "is-a-dir")
	if err := os.MkdirAll(dirTarget, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := atomicWriteFile(dirTarget, []byte("fail"), 0o600); err == nil {
		t.Fatal("expected error when target is a directory")
	}
	topEntries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range topEntries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("leftover temp file after failed write: %s", e.Name())
		}
	}
}
