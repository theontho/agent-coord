package prcoord

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ---- local HTTP/2 test harness ----

type ghTestServer struct {
	srv           *httptest.Server
	client        *http.Client
	certPEMPath   string
	conns         atomic.Int64
	requests      atomic.Int64
	h2Requests    atomic.Int64
	rateLimitBurn atomic.Int64
	bytesSent     atomic.Int64
	notModified   atomic.Int64
}

// handshakeDelayListener wraps accepted TCP connections so the first Read on
// each fresh connection sleeps handshakeDelay, faithfully modeling the 2-RTT
// TCP + TLS 1.3 handshake cost of fresh connections without serializing Accept.
type handshakeDelayListener struct {
	net.Listener
	handshakeDelay time.Duration
}

func (l *handshakeDelayListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &handshakeDelayConn{Conn: c, delay: l.handshakeDelay}, nil
}

type handshakeDelayConn struct {
	net.Conn
	delay time.Duration
	once  sync.Once
}

func (c *handshakeDelayConn) Read(b []byte) (int, error) {
	c.once.Do(func() {
		if c.delay > 0 {
			time.Sleep(c.delay)
		}
	})
	return c.Conn.Read(b)
}

func newGhH2TestServer(t testing.TB, handler http.Handler) *ghTestServer {
	return newGhH2TestServerWithHandshake(t, 0, handler)
}

func newGhH2TestServerWithHandshake(t testing.TB, handshakeDelay time.Duration, handler http.Handler) *ghTestServer {
	t.Helper()
	ts := &ghTestServer{}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ts.requests.Add(1)
		if r.ProtoMajor == 2 {
			ts.h2Requests.Add(1)
		}
		handler.ServeHTTP(w, r)
	}))
	if handshakeDelay > 0 {
		srv.Listener = &handshakeDelayListener{Listener: srv.Listener, handshakeDelay: handshakeDelay}
	}
	srv.EnableHTTP2 = true
	srv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			ts.conns.Add(1)
		}
	}
	srv.StartTLS()
	ts.srv = srv

	// Build a persistent HTTP/2 client matching production transport parameters
	// plus the test server's TLS root CA.
	baseClient := srv.Client()
	tr := baseClient.Transport.(*http.Transport).Clone()
	tr.ForceAttemptHTTP2 = true
	tr.MaxIdleConns = 64
	tr.MaxIdleConnsPerHost = 16
	tr.IdleConnTimeout = 90 * time.Second
	tr.TLSHandshakeTimeout = 10 * time.Second
	tr.ResponseHeaderTimeout = 30 * time.Second
	ts.client = &http.Client{
		Transport:     tr,
		CheckRedirect: ghHTTPCheckRedirect,
	}

	// Write server certificate PEM so subprocess baseline clients can verify TLS.
	certPath := filepath.Join(t.TempDir(), "test-ca.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		srv.Close()
		t.Fatal(err)
	}
	ts.certPEMPath = certPath

	t.Cleanup(func() {
		ts.client.CloseIdleConnections()
		srv.Close()
	})
	return ts
}

func (ts *ghTestServer) install(t testing.TB, env []string, fallback Runner) {
	t.Helper()
	savedApp := app
	savedBase := ghHTTPTestBaseURL
	savedClient := ghHTTPTestClient
	ghETagStore.reset()
	ghTokens.reset()

	if fallback == nil {
		fallback = NewFakeRunner()
	}
	app = &App{
		Stdin:      bytes.NewReader(nil),
		Stdout:     io.Discard,
		Stderr:     io.Discard,
		Environ:    env,
		Runner:     fallback,
		Clock:      SystemClock{},
		Executable: "pr-coord",
	}
	ghHTTPTestBaseURL = ts.srv.URL
	ghHTTPTestClient = ts.client

	t.Cleanup(func() {
		app = savedApp
		ghHTTPTestBaseURL = savedBase
		ghHTTPTestClient = savedClient
		ghETagStore.reset()
		ghTokens.reset()
	})
}

// buildSubprocessBaselineStub compiles a minimal Go binary into b.TempDir()
// that executes a single fresh-TLS HTTPS call per invocation, mirroring
// `gh api` subprocess startup + fresh TLS handshake overhead without external
// network dependency.
func getGhSubprocessStub(b *testing.B) string {
	b.Helper()
	dir := b.TempDir()
	src := `package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net/http"
	"os"
)

func main() {
	if len(os.Args) < 5 {
		os.Exit(2)
	}
	method, rawURL, certPath, token := os.Args[1], os.Args[2], os.Args[3], os.Args[4]
	var body []byte
	if len(os.Args) >= 6 {
		body = []byte(os.Args[5])
	}
	pemBytes, err := os.ReadFile(certPath)
	if err != nil {
		os.Exit(3)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(pemBytes)
	tr := &http.Transport{
		TLSClientConfig:   &tls.Config{RootCAs: pool},
		ForceAttemptHTTP2: true,
		DisableKeepAlives: true,
	}
	client := &http.Client{Transport: tr}
	var r io.Reader
	if len(body) > 0 {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, rawURL, r)
	if err != nil {
		os.Exit(4)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		os.Exit(5)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(os.Stdout, resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		os.Exit(1)
	}
}
`
	srcPath := filepath.Join(dir, "main.go")
	if err := os.WriteFile(srcPath, []byte(src), 0o600); err != nil {
		b.Fatal(err)
	}
	binName := "gh-stub"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	binPath := filepath.Join(dir, binName)
	out, err := exec.Command("go", "build", "-o", binPath, srcPath).CombinedOutput()
	if err != nil {
		b.Fatalf("build gh stub: %v\n%s", err, out)
	}
	return binPath
}

func makeRealisticPayload(n int) []byte {
	type item struct {
		ID      int    `json:"id"`
		SHA     string `json:"sha"`
		State   string `json:"state"`
		Context string `json:"context"`
		URL     string `json:"target_url"`
	}
	items := make([]item, n)
	for i := range n {
		items[i] = item{
			ID:      1000 + i,
			SHA:     fmt.Sprintf("%040x", i+1),
			State:   "success",
			Context: fmt.Sprintf("ci/job-%02d", i),
			URL:     fmt.Sprintf("https://github.com/example/gadgets/actions/runs/%d", 5000+i),
		}
	}
	b, _ := json.Marshal(items)
	return b
}

// ---- unit & bad-condition tests ----

func Test10WHW2_HTTP2NegotiationAndConnectionReuse(t *testing.T) {
	var seenQuery atomic.Value
	var seenGraphQL atomic.Value

	ts := newGhH2TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-test-123" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/repos/example/gadgets/commits/abc/statuses":
			seenQuery.Store(r.URL.RawQuery)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"state":"success","context":"ci/unit"}]`))
		case "/graphql":
			body, _ := io.ReadAll(r.Body)
			seenGraphQL.Store(string(body))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"viewer":{"login":"octocat"}}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	fake := NewFakeRunner()
	ts.install(t, []string{"GH_TOKEN=tok-test-123", "PR_COORD_GH_ETAG=0"}, fake)

	ctx := context.Background()
	for i := range 20 {
		r, err := runCapture(ctx, []string{"gh", "api", "-X", "GET", "repos/example/gadgets/commits/abc/statuses", "-f", "per_page=100"}, 5*time.Second)
		if err != nil || r.Code != 0 {
			t.Fatalf("call %d: err=%v proc=%+v", i, err, r)
		}
		if !strings.Contains(r.Stdout, `"ci/unit"`) {
			t.Fatalf("unexpected stdout: %q", r.Stdout)
		}
	}
	if q, _ := seenQuery.Load().(string); q != "per_page=100" {
		t.Fatalf("query=%q want per_page=100", q)
	}

	// GraphQL POST with -f string and -F typed int/bool/null variables.
	r, err := runCapture(ctx, []string{
		"gh", "api", "graphql",
		"-f", "query=query($n:Int!,$ok:Boolean!,$empty:String,$tag:String){viewer{login}}",
		"-F", "n=42",
		"-F", "ok=true",
		"-F", "empty=null",
		"-f", "tag=42",
	}, 5*time.Second)
	if err != nil || r.Code != 0 {
		t.Fatalf("graphql: err=%v proc=%+v", err, r)
	}
	var gqlReq struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	rawGQL, _ := seenGraphQL.Load().(string)
	if err := json.Unmarshal([]byte(rawGQL), &gqlReq); err != nil {
		t.Fatalf("unmarshal graphql request %q: %v", rawGQL, err)
	}
	if gqlReq.Variables["n"] != float64(42) {
		t.Fatalf("typed int variable n=%#v", gqlReq.Variables["n"])
	}
	if gqlReq.Variables["ok"] != true {
		t.Fatalf("typed bool variable ok=%#v", gqlReq.Variables["ok"])
	}
	if v, present := gqlReq.Variables["empty"]; !present || v != nil {
		t.Fatalf("typed null variable empty present=%v val=%#v", present, v)
	}
	if gqlReq.Variables["tag"] != "42" {
		t.Fatalf("raw -f string variable tag=%#v", gqlReq.Variables["tag"])
	}

	// Verify HTTP/2 was negotiated and connections were reused (1 TCP/TLS conn
	// for all 21 serial requests), with 0 fallback invocations to FakeRunner.
	if ts.h2Requests.Load() != 21 {
		t.Fatalf("h2 requests=%d want 21", ts.h2Requests.Load())
	}
	if ts.conns.Load() != 1 {
		t.Fatalf("TCP/TLS connections=%d want 1 (persistent HTTP/2 reuse)", ts.conns.Load())
	}
	if len(fake.Calls()) != 0 {
		t.Fatalf("expected 0 fallback calls, got %v", fake.Calls())
	}
}

func Test10WHW2_ETag304ZeroBandwidthAndZeroRateLimit(t *testing.T) {
	var mu sync.Mutex
	currentETag := `W/"v1-abc"`
	currentBody := makeRealisticPayload(25)

	var ts *ghTestServer
	ts = newGhH2TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		etag := currentETag
		body := currentBody
		mu.Unlock()

		if r.Header.Get("If-None-Match") == etag {
			ts.notModified.Add(1)
			w.Header().Set("ETag", etag)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		ts.rateLimitBurn.Add(1)
		ts.bytesSent.Add(int64(len(body)))
		w.Header().Set("ETag", etag)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))

	ts.install(t, []string{"GH_TOKEN=tok-etag-1"}, NewFakeRunner())
	ctx := context.Background()

	// 1st GET: cache miss -> 200 OK (rate-limit burn = 1).
	r1, err := runCapture(ctx, []string{"gh", "api", "repos/example/gadgets/commits/sha1/statuses"}, 5*time.Second)
	if err != nil || r1.Code != 0 {
		t.Fatalf("first GET: err=%v proc=%+v", err, r1)
	}
	if ts.rateLimitBurn.Load() != 1 || ts.notModified.Load() != 0 {
		t.Fatalf("after 1st GET: burn=%d 304=%d", ts.rateLimitBurn.Load(), ts.notModified.Load())
	}
	bytesAfterFirst := ts.bytesSent.Load()

	// Next 9 GETs: conditional If-None-Match -> 304 Not Modified (0 bytes, 0 rate limit!).
	for i := range 9 {
		ri, err := runCapture(ctx, []string{"gh", "api", "repos/example/gadgets/commits/sha1/statuses"}, 5*time.Second)
		if err != nil || ri.Code != 0 {
			t.Fatalf("cached GET %d: err=%v proc=%+v", i, err, ri)
		}
		if ri.Stdout != r1.Stdout {
			t.Fatalf("cached GET %d body mismatch", i)
		}
	}
	if ts.rateLimitBurn.Load() != 1 {
		t.Fatalf("rate-limit burn=%d want 1 (0 burn on 304)", ts.rateLimitBurn.Load())
	}
	if ts.notModified.Load() != 9 {
		t.Fatalf("304 hits=%d want 9", ts.notModified.Load())
	}
	if ts.bytesSent.Load() != bytesAfterFirst {
		t.Fatalf("bytesSent=%d want %d (0 bytes transferred on 304)", ts.bytesSent.Load(), bytesAfterFirst)
	}

	// Mutate server resource -> ETag changes -> 200 OK with updated body, then 304 again.
	mu.Lock()
	currentETag = `W/"v2-def"`
	currentBody = []byte(`[{"id":9999,"state":"failure"}]`)
	mu.Unlock()

	rUpdated, err := runCapture(ctx, []string{"gh", "api", "repos/example/gadgets/commits/sha1/statuses"}, 5*time.Second)
	if err != nil || rUpdated.Code != 0 || rUpdated.Stdout != `[{"id":9999,"state":"failure"}]` {
		t.Fatalf("updated GET: err=%v proc=%+v", err, rUpdated)
	}
	if ts.rateLimitBurn.Load() != 2 {
		t.Fatalf("burn=%d want 2 after mutation", ts.rateLimitBurn.Load())
	}
	rUpdated2, err := runCapture(ctx, []string{"gh", "api", "repos/example/gadgets/commits/sha1/statuses"}, 5*time.Second)
	if err != nil || rUpdated2.Code != 0 || rUpdated2.Stdout != rUpdated.Stdout {
		t.Fatalf("re-cached GET: err=%v proc=%+v", err, rUpdated2)
	}
	if ts.rateLimitBurn.Load() != 2 || ts.notModified.Load() != 10 {
		t.Fatalf("after re-cached GET: burn=%d 304=%d", ts.rateLimitBurn.Load(), ts.notModified.Load())
	}

	// Different token MUST NOT reuse previous token's ETag cache entry.
	app.Environ = []string{"GH_TOKEN=tok-etag-other-user"}
	rOther, err := runCapture(ctx, []string{"gh", "api", "repos/example/gadgets/commits/sha1/statuses"}, 5*time.Second)
	if err != nil || rOther.Code != 0 {
		t.Fatalf("other token GET: err=%v proc=%+v", err, rOther)
	}
	if ts.rateLimitBurn.Load() != 3 {
		t.Fatalf("expected cache miss for different token, burn=%d want 3", ts.rateLimitBurn.Load())
	}

	// PR_COORD_GH_ETAG=0 bypasses ETag cache cleanly.
	app.Environ = []string{"GH_TOKEN=tok-etag-1", "PR_COORD_GH_ETAG=0"}
	rBypass, err := runCapture(ctx, []string{"gh", "api", "repos/example/gadgets/commits/sha1/statuses"}, 5*time.Second)
	if err != nil || rBypass.Code != 0 {
		t.Fatalf("bypass GET: err=%v proc=%+v", err, rBypass)
	}
	if ts.rateLimitBurn.Load() != 4 {
		t.Fatalf("expected bypass with PR_COORD_GH_ETAG=0, burn=%d want 4", ts.rateLimitBurn.Load())
	}
}

func Test10WHW2_PaginateAndSlurp5Pages(t *testing.T) {
	var ts *ghTestServer
	ts = newGhH2TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/example/gadgets/pulls/7/reviews":
			page := 1
			if p := r.URL.Query().Get("page"); p != "" {
				page, _ = strconv.Atoi(p)
			}
			if page < 5 {
				// Mix absolute and relative Link headers with comma in query param.
				if page == 3 {
					w.Header().Add("Link", fmt.Sprintf(`</repos/example/gadgets/pulls/7/reviews?labels=a,b&page=%d>; rel="next"`, page+1))
				} else {
					w.Header().Add("Link", fmt.Sprintf(`<%s/repos/example/gadgets/pulls/7/reviews?page=%d>; rel="next", <%s/repos/example/gadgets/pulls/7/reviews?page=5>; rel="last"`, ts.srv.URL, page+1, ts.srv.URL))
				}
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `[{"id":%d,"page":%d}]`, page*10, page)
		case "/repos/example/gadgets/evil-link":
			w.Header().Add("Link", `<https://evil.example.invalid/steal?page=2>; rel="next"`)
			_, _ = w.Write([]byte(`[{"id":1}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	ts.install(t, []string{"GH_TOKEN=tok-page"}, NewFakeRunner())
	ctx := context.Background()

	// --paginate --slurp across 5 pages.
	r, err := runCapture(ctx, []string{"gh", "api", "repos/example/gadgets/pulls/7/reviews", "--paginate", "--slurp"}, 5*time.Second)
	if err != nil || r.Code != 0 {
		t.Fatalf("paginate slurp: err=%v proc=%+v", err, r)
	}
	var pages [][]struct {
		ID   int `json:"id"`
		Page int `json:"page"`
	}
	if err := json.Unmarshal([]byte(r.Stdout), &pages); err != nil {
		t.Fatalf("unmarshal slurped pages %q: %v", r.Stdout, err)
	}
	if len(pages) != 5 {
		t.Fatalf("got %d pages, want 5: %s", len(pages), r.Stdout)
	}
	for i, pg := range pages {
		if len(pg) != 1 || pg[0].Page != i+1 || pg[0].ID != (i+1)*10 {
			t.Fatalf("page %d mismatch: %+v", i+1, pg)
		}
	}

	// --paginate without --slurp concatenates pages.
	rNoSlurp, err := runCapture(ctx, []string{"gh", "api", "repos/example/gadgets/pulls/7/reviews", "--paginate"}, 5*time.Second)
	if err != nil || rNoSlurp.Code != 0 {
		t.Fatalf("paginate no-slurp: err=%v proc=%+v", err, rNoSlurp)
	}
	wantConcat := `[{"id":10,"page":1}][{"id":20,"page":2}][{"id":30,"page":3}][{"id":40,"page":4}][{"id":50,"page":5}]`
	if rNoSlurp.Stdout != wantConcat {
		t.Fatalf("no-slurp stdout=%q want %q", rNoSlurp.Stdout, wantConcat)
	}

	// Untrusted cross-host Link header is rejected safely.
	rEvil, err := runCapture(ctx, []string{"gh", "api", "repos/example/gadgets/evil-link", "--paginate", "--slurp"}, 5*time.Second)
	if err != nil || rEvil.Code != 1 || !strings.Contains(rEvil.Stderr, "untrusted host") {
		t.Fatalf("evil link: err=%v proc=%+v", err, rEvil)
	}
}

func Test10WHW2_BadCondition_DroppedConnectionAndEOFMidBody(t *testing.T) {
	// Raw HTTP/1.1 TLS server that hijacks and drops the connection mid-body.
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("hijack unsupported")
			return
		}
		conn, buf, err := hj.Hijack()
		if err != nil {
			return
		}
		_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 4096\r\n\r\n{\"partial\":")
		_ = buf.Flush()
		_ = conn.Close()
	}))
	t.Cleanup(srv.Close)

	savedApp := app
	savedBase := ghHTTPTestBaseURL
	savedClient := ghHTTPTestClient
	secret := "ghp_superSecretTokenNeverLeak12345"
	app = &App{
		Stdin:   bytes.NewReader(nil),
		Stdout:  io.Discard,
		Stderr:  io.Discard,
		Environ: []string{"GH_TOKEN=" + secret},
		Runner:  NewFakeRunner(),
		Clock:   SystemClock{},
	}
	ghHTTPTestBaseURL = srv.URL
	ghHTTPTestClient = srv.Client()
	t.Cleanup(func() {
		app = savedApp
		ghHTTPTestBaseURL = savedBase
		ghHTTPTestClient = savedClient
	})

	r, err := runCapture(context.Background(), []string{"gh", "api", "repos/example/gadgets/pulls"}, 5*time.Second)
	if err != nil {
		t.Fatalf("unexpected runCapture error: %v", err)
	}
	if r.Code != 1 {
		t.Fatalf("code=%d want 1, proc=%+v", r.Code, r)
	}
	if !outageRe.MatchString(r.Stderr) {
		t.Fatalf("dropped TCP EOF stderr %q did not match outageRe", r.Stderr)
	}
	if strings.Contains(r.Stderr, secret) || strings.Contains(r.Stdout, secret) {
		t.Fatalf("secret leaked in output")
	}

	// Also verify connection-refused on closed listener matches outageRe.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := ln.Addr().String()
	_ = ln.Close()
	ghHTTPTestBaseURL = "https://" + closedAddr
	rRefused, err := runCapture(context.Background(), []string{"gh", "api", "repos/example/gadgets/pulls"}, 5*time.Second)
	if err != nil || rRefused.Code != 1 || !outageRe.MatchString(rRefused.Stderr) {
		t.Fatalf("connection refused: err=%v proc=%+v", err, rRefused)
	}
}

func Test10WHW2_BadCondition_RateLimitOutagesAndErrors(t *testing.T) {
	ts := newGhH2TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rate-429":
			w.Header().Set("Retry-After", "45")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"message":"You have exceeded a secondary rate limit."}`))
		case "/rate-429-empty":
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
		case "/rate-403-hdr":
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"quota exhausted"}`))
		case "/perm-403":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"Resource not accessible by integration"}`))
		case "/outage-502":
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`<html>502 Bad Gateway</html>`))
		case "/outage-503":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`<html>503 Service Unavailable</html>`))
		case "/missing-404":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
		case "/graphql":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":null,"errors":[{"message":"Something went wrong while executing your query"}]}`))
		case "/slow":
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}
	}))

	ts.install(t, []string{"GH_TOKEN=tok-err"}, NewFakeRunner())
	ctx := context.Background()

	cases := []struct {
		name       string
		argv       []string
		wantSubstr []string
		wantOutage bool
		wantRate   bool
	}{
		{
			name:       "http 429 with retry-after",
			argv:       []string{"gh", "api", "rate-429"},
			wantSubstr: []string{"HTTP 429", "Retry-After: 45", "rate limit"},
			wantOutage: true,
			wantRate:   true,
		},
		{
			name:       "http 429 empty body",
			argv:       []string{"gh", "api", "rate-429-empty"},
			wantSubstr: []string{"HTTP 429", "Retry-After: 30", "rate limit"},
			wantOutage: true,
			wantRate:   true,
		},
		{
			name:       "http 403 x-ratelimit-remaining 0",
			argv:       []string{"gh", "api", "rate-403-hdr"},
			wantSubstr: []string{"HTTP 403", "Retry-After: 60", "rate limit"},
			wantOutage: true,
			wantRate:   true,
		},
		{
			name:       "http 403 permission error not outage",
			argv:       []string{"gh", "api", "perm-403"},
			wantSubstr: []string{"HTTP 403", "Resource not accessible"},
			wantOutage: false,
			wantRate:   false,
		},
		{
			name:       "http 502 bad gateway",
			argv:       []string{"gh", "api", "outage-502"},
			wantSubstr: []string{"HTTP 502", "Bad Gateway"},
			wantOutage: true,
		},
		{
			name:       "http 503 service unavailable",
			argv:       []string{"gh", "api", "outage-503"},
			wantSubstr: []string{"HTTP 503", "Service Unavailable"},
			wantOutage: true,
		},
		{
			name:       "http 404 not found",
			argv:       []string{"gh", "api", "missing-404"},
			wantSubstr: []string{"HTTP 404", "Not Found"},
			wantOutage: false,
		},
		{
			name:       "graphql errors array",
			argv:       []string{"gh", "api", "graphql", "-f", "query={viewer{login}}"},
			wantSubstr: []string{"Something went wrong while executing your query"},
			wantOutage: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, err := runCapture(ctx, tc.argv, 5*time.Second)
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if r.Code != 1 {
				t.Fatalf("code=%d want 1, proc=%+v", r.Code, r)
			}
			for _, sub := range tc.wantSubstr {
				if !strings.Contains(r.Stderr, sub) {
					t.Errorf("stderr %q missing %q", r.Stderr, sub)
				}
			}
			if got := outageRe.MatchString(r.Stderr); got != tc.wantOutage {
				t.Errorf("outageRe.MatchString(%q)=%v want %v", r.Stderr, got, tc.wantOutage)
			}
			if got := strings.Contains(strings.ToLower(r.Stderr), "rate limit"); got != tc.wantRate {
				t.Errorf("rate limit detection on %q=%v want %v", r.Stderr, got, tc.wantRate)
			}
		})
	}

	// Context timeout maps to *TimeoutError (matching context.DeadlineExceeded).
	_, err := runCapture(ctx, []string{"gh", "api", "slow"}, 60*time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected TimeoutError matching DeadlineExceeded, got %v", err)
	}

	// Verify githubLimited() pause file activation on HTTP 429 and non-activation on 403 permission error.
	dataDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dataDir, "locks"), 0o700); err != nil {
		t.Fatal(err)
	}
	savedP := P
	P = &Project{Data: dataDir}
	t.Cleanup(func() { P = savedP })

	if _, err := runCapture(ctx, []string{"gh", "api", "perm-403"}, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if githubPause() != 0 {
		t.Fatalf("permission 403 should not trigger githubPause, got %s", githubPause())
	}
	if _, err := runCapture(ctx, []string{"gh", "api", "rate-429"}, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if pause := githubPause(); pause <= 0 {
		t.Fatalf("HTTP 429 should trigger githubPause via githubLimited(), got %s", pause)
	}
}

func Test10WHW2_BadCondition_HTTP401TokenInvalidationAndFallback(t *testing.T) {
	var validToken atomic.Value
	validToken.Store("tok-v1")

	ts := newGhH2TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want := "Bearer " + validToken.Load().(string)
		if r.Header.Get("Authorization") != want {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"via":"http2"}`))
	}))

	var authTokenCalls atomic.Int64
	var apiFallbackCalls atomic.Int64
	var currentCLIToken atomic.Value
	currentCLIToken.Store("tok-v1")

	fake := NewFakeRunner()
	fake.Handle("gh", func(inv *Invocation) int {
		if inv.Prefix("auth", "token") {
			authTokenCalls.Add(1)
			time.Sleep(15 * time.Millisecond) // exercise single-flight across concurrent callers
			_, _ = io.WriteString(inv.Stdout, currentCLIToken.Load().(string)+"\n")
			return 0
		}
		if inv.Prefix("api") {
			apiFallbackCalls.Add(1)
			_, _ = io.WriteString(inv.Stdout, `{"ok":true,"via":"gh-cli-fallback"}`)
			return 0
		}
		return 1
	})

	// No GH_TOKEN in env -> triggers cached `gh auth token --hostname github.com`.
	ts.install(t, []string{"PR_COORD_GH_ETAG=0"}, fake)
	ctx := context.Background()

	// Launch 8 concurrent calls -> single-flight must invoke `gh auth token` ONLY ONCE!
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := runCapture(ctx, []string{"gh", "api", "user"}, 5*time.Second)
			if err != nil || r.Code != 0 || !strings.Contains(r.Stdout, `"via":"http2"`) {
				errs <- fmt.Errorf("err=%v proc=%+v", err, r)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if authTokenCalls.Load() != 1 {
		t.Fatalf("gh auth token calls=%d want 1 (single-flight + cache)", authTokenCalls.Load())
	}

	// Rotate token on server so cached tok-v1 gets HTTP 401 -> must invalidate
	// cached token and fall back transparently to `gh` CLI!
	validToken.Store("tok-v2")
	currentCLIToken.Store("tok-v2")

	r401, err := runCapture(ctx, []string{"gh", "api", "user"}, 5*time.Second)
	if err != nil || r401.Code != 0 {
		t.Fatalf("401 fallback: err=%v proc=%+v", err, r401)
	}
	if r401.Stdout != `{"ok":true,"via":"gh-cli-fallback"}` {
		t.Fatalf("expected clean fallback stdout, got %q", r401.Stdout)
	}
	if apiFallbackCalls.Load() != 1 {
		t.Fatalf("fallback calls=%d want 1", apiFallbackCalls.Load())
	}

	// Subsequent call re-fetches `gh auth token` (gets tok-v2) and succeeds via HTTP/2 again!
	rRecovered, err := runCapture(ctx, []string{"gh", "api", "user"}, 5*time.Second)
	if err != nil || rRecovered.Code != 0 || !strings.Contains(rRecovered.Stdout, `"via":"http2"`) {
		t.Fatalf("recovered HTTP/2 call: err=%v proc=%+v", err, rRecovered)
	}
	if authTokenCalls.Load() != 2 {
		t.Fatalf("gh auth token calls=%d want 2 after 401 invalidation", authTokenCalls.Load())
	}
}

func Test10WHW2_FallbackRulesKillSwitchAndRedirectAuthStrip(t *testing.T) {
	// Secondary host to verify cross-host redirect strips Authorization header.
	var redirectAuth atomic.Value
	targetSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectAuth.Store(r.Header.Get("Authorization"))
		_, _ = w.Write([]byte("zip-bytes"))
	}))
	t.Cleanup(targetSrv.Close)

	ts := newGhH2TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/artifact-redirect" {
			http.Redirect(w, r, targetSrv.URL+"/signed-blob", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte(`{"via":"http2"}`))
	}))

	// Trust both test server certs on the test client for the redirect check.
	pool := x509.NewCertPool()
	pool.AddCert(ts.srv.Certificate())
	pool.AddCert(targetSrv.Certificate())
	ts.client.Transport.(*http.Transport).TLSClientConfig.RootCAs = pool

	fake := NewFakeRunner()
	fake.Handle("gh", Reply(`{"via":"fallback"}`, 0))
	ts.install(t, []string{"GH_TOKEN=tok-secret-redirect"}, fake)
	ctx := context.Background()

	// Cross-host redirect must NOT forward Authorization header.
	rRedir, err := runCapture(ctx, []string{"gh", "api", "artifact-redirect"}, 5*time.Second)
	if err != nil || rRedir.Code != 0 || rRedir.Stdout != "zip-bytes" {
		t.Fatalf("redirect: err=%v proc=%+v", err, rRedir)
	}
	if got, _ := redirectAuth.Load().(string); got != "" {
		t.Fatalf("Authorization header leaked across redirect: %q", got)
	}

	// Empty --jq "" IS eligible (goes via HTTP/2).
	rEmptyJQ, err := runCapture(ctx, []string{"gh", "api", "user", "--jq", ""}, 5*time.Second)
	if err != nil || rEmptyJQ.Code != 0 || rEmptyJQ.Stdout != `{"via":"http2"}` {
		t.Fatalf("empty jq: err=%v proc=%+v", err, rEmptyJQ)
	}

	reqBefore := ts.requests.Load()
	ineligibleCases := [][]string{
		{"gh", "api", "user", "--jq", ".login"},
		{"gh", "api", "user", "--jq=.login"},
		{"gh", "api", "user", "-q", ".login"},
		{"gh", "api", "user", "--template", "{{.login}}"},
		{"gh", "api", "user", "--input", "body.json"},
		{"gh", "api", "user", "-H", "Accept: application/vnd.github.raw"},
		{"gh", "api", "user", "--include"},
		{"gh", "api", "user", "--raw-field", "a=b"},
		{"gh", "api", "repos/o/r/issues", "-X", "PATCH", "-f", "state=closed"},
		{"gh", "api", "repos/o/r/issues/1", "-X", "DELETE"},
		{"gh", "api", "repos/{owner}/{repo}/pulls"},
		{"gh", "api", "repos/o/r/issues", "-F", "body=@file.txt"},
		{"gh", "api", "repos/o/r/issues", "-f", "nested[k]=v"},
		{"gh", "api", "graphql", "--paginate", "-f", "query={viewer{login}}"},
		{"gh", "api", "repos/o/r/pulls", "--slurp"},
	}
	for _, argv := range ineligibleCases {
		r, err := runCapture(ctx, argv, 5*time.Second)
		if err != nil || r.Code != 0 || r.Stdout != `{"via":"fallback"}` {
			t.Fatalf("argv %v: expected fallback, got err=%v proc=%+v", argv, err, r)
		}
	}
	if ts.requests.Load() != reqBefore {
		t.Fatalf("ineligible commands hit HTTP server (%d -> %d)", reqBefore, ts.requests.Load())
	}

	// PR_COORD_GH_HTTP=0 kill switch routes eligible command to fallback.
	app.Environ = []string{"GH_TOKEN=tok-secret-redirect", "PR_COORD_GH_HTTP=0"}
	rKilled, err := runCapture(ctx, []string{"gh", "api", "user"}, 5*time.Second)
	if err != nil || rKilled.Code != 0 || rKilled.Stdout != `{"via":"fallback"}` {
		t.Fatalf("kill switch: err=%v proc=%+v", err, rKilled)
	}
	if ts.requests.Load() != reqBefore {
		t.Fatalf("kill switch hit HTTP server")
	}
}

func Test10WHW2_ETagCacheEvictionAndCaps(t *testing.T) {
	// Entry count cap + LRU ordering.
	c := newGhETagCache(3, 1024, 512)
	c.put("k1", "e1", []byte("1111"))
	c.put("k2", "e2", []byte("2222"))
	c.put("k3", "e3", []byte("3333"))
	// Touch k1 so k2 becomes LRU.
	if _, _, ok := c.get("k1"); !ok {
		t.Fatal("k1 missing")
	}
	c.put("k4", "e4", []byte("4444"))
	if _, _, ok := c.get("k2"); ok {
		t.Fatal("expected k2 to be evicted as LRU")
	}
	if _, _, ok := c.get("k1"); !ok {
		t.Fatal("expected touched k1 to survive eviction")
	}
	if n, _ := c.stats(); n != 3 {
		t.Fatalf("entries=%d want 3", n)
	}

	// Byte cap eviction.
	cb := newGhETagCache(100, 100, 60)
	cb.put("a", "ea", bytes.Repeat([]byte("a"), 45))
	cb.put("b", "eb", bytes.Repeat([]byte("b"), 45))
	cb.put("c", "ec", bytes.Repeat([]byte("c"), 45))
	n, total := cb.stats()
	if total > 100 || n != 2 {
		t.Fatalf("byte cap violated: entries=%d total=%d", n, total)
	}
	if _, _, ok := cb.get("a"); ok {
		t.Fatal("expected oldest entry a evicted by byte cap")
	}

	// Oversized single entry (> maxEntryBytes) is skipped without wiping cache.
	cb.put("huge", "eh", bytes.Repeat([]byte("x"), 61))
	if _, _, ok := cb.get("huge"); ok {
		t.Fatal("oversized entry should not be cached")
	}
	if n2, _ := cb.stats(); n2 != 2 {
		t.Fatalf("oversized entry wiped existing entries: n=%d", n2)
	}
}

type failAfterNBytesWriter struct {
	limit   int
	written int
	err     error
}

func (w *failAfterNBytesWriter) Write(p []byte) (int, error) {
	if w.written >= w.limit {
		return 0, w.err
	}
	remain := w.limit - w.written
	if len(p) <= remain {
		w.written += len(p)
		return len(p), nil
	}
	w.written += remain
	return remain, w.err
}

func Test10WHW2_PaginationLimitsAndLoopErrors(t *testing.T) {
	savedMax := ghHTTPMaxPages
	ghHTTPMaxPages = 3
	t.Cleanup(func() { ghHTTPMaxPages = savedMax })

	var ts *ghTestServer
	ts = newGhH2TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/example/gadgets/loop":
			p := r.URL.Query().Get("page")
			if p == "" || p == "1" {
				w.Header().Add("Link", fmt.Sprintf(`<%s/repos/example/gadgets/loop?page=2>; rel="next"`, ts.srv.URL))
				_, _ = w.Write([]byte(`[{"p":1}]`))
				return
			}
			// Page 2 points back to page 1 -> pagination loop.
			w.Header().Add("Link", fmt.Sprintf(`<%s/repos/example/gadgets/loop?page=1>; rel="next"`, ts.srv.URL))
			_, _ = w.Write([]byte(`[{"p":2}]`))
		case "/repos/example/gadgets/exact3":
			p := r.URL.Query().Get("page")
			switch p {
			case "", "1":
				w.Header().Add("Link", fmt.Sprintf(`<%s/repos/example/gadgets/exact3?page=2>; rel="next"`, ts.srv.URL))
				_, _ = w.Write([]byte(`[{"p":1}]`))
			case "2":
				w.Header().Add("Link", fmt.Sprintf(`<%s/repos/example/gadgets/exact3?page=3>; rel="next"`, ts.srv.URL))
				_, _ = w.Write([]byte(`[{"p":2}]`))
			default:
				_, _ = w.Write([]byte(`[{"p":3}]`))
			}
		case "/repos/example/gadgets/over3":
			p := 1
			if raw := r.URL.Query().Get("page"); raw != "" {
				p, _ = strconv.Atoi(raw)
			}
			w.Header().Add("Link", fmt.Sprintf(`<%s/repos/example/gadgets/over3?page=%d>; rel="next"`, ts.srv.URL, p+1))
			fmt.Fprintf(w, `[{"p":%d}]`, p)
		case "/repos/example/gadgets/badlink":
			w.Header().Add("Link", `<http://[::1>; rel="next"`)
			_, _ = w.Write([]byte(`[{"p":1}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	ts.install(t, []string{"GH_TOKEN=tok-page-err"}, NewFakeRunner())
	ctx := context.Background()

	// Exact max pages without further next Link succeeds.
	rExact, err := runCapture(ctx, []string{"gh", "api", "repos/example/gadgets/exact3", "--paginate", "--slurp"}, 5*time.Second)
	if err != nil || rExact.Code != 0 || rExact.Stdout != `[[{"p":1}],[{"p":2}],[{"p":3}]]` {
		t.Fatalf("exact3: err=%v proc=%+v", err, rExact)
	}

	// Exceeding max pages while next Link remains fails instead of returning incomplete data.
	rOver, err := runCapture(ctx, []string{"gh", "api", "repos/example/gadgets/over3", "--paginate", "--slurp"}, 5*time.Second)
	if err != nil || rOver.Code != 1 || rOver.Stdout != "" || !strings.Contains(rOver.Stderr, "exceeded maximum") {
		t.Fatalf("over3: err=%v proc=%+v", err, rOver)
	}

	// Repeated next URL fails instead of returning incomplete data.
	rLoop, err := runCapture(ctx, []string{"gh", "api", "repos/example/gadgets/loop", "--paginate", "--slurp"}, 5*time.Second)
	if err != nil || rLoop.Code != 1 || rLoop.Stdout != "" || !strings.Contains(rLoop.Stderr, "pagination loop") {
		t.Fatalf("loop: err=%v proc=%+v", err, rLoop)
	}

	// Invalid Link URL fails instead of returning incomplete data.
	rBad, err := runCapture(ctx, []string{"gh", "api", "repos/example/gadgets/badlink", "--paginate", "--slurp"}, 5*time.Second)
	if err != nil || rBad.Code != 1 || rBad.Stdout != "" || !strings.Contains(rBad.Stderr, "invalid pagination Link") {
		t.Fatalf("badlink: err=%v proc=%+v", err, rBad)
	}
}

func Test10WHW2_StdoutWriteErrorPropagation(t *testing.T) {
	var ts *ghTestServer
	ts = newGhH2TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/example/gadgets/item":
			const etag = `W/"item-v1"`
			if r.Header.Get("If-None-Match") == etag {
				w.Header().Set("ETag", etag)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", etag)
			_, _ = w.Write([]byte(`{"ok":true,"payload":"0123456789"}`))
		case "/repos/example/gadgets/pages":
			p := r.URL.Query().Get("page")
			if p == "" || p == "1" {
				w.Header().Add("Link", fmt.Sprintf(`<%s/repos/example/gadgets/pages?page=2>; rel="next"`, ts.srv.URL))
				_, _ = w.Write([]byte(`[{"p":1}]`))
				return
			}
			_, _ = w.Write([]byte(`[{"p":2}]`))
		}
	}))

	fake := NewFakeRunner()
	fake.Handle("gh", Reply(`{"unexpected":"fallback"}`, 0))
	ts.install(t, []string{"GH_TOKEN=tok-write-err"}, fake)
	ctx := context.Background()
	writeErr := errors.New("broken pipe")

	// 1. Single 200 response write error -> handled=true, err propagated, no CLI fallback.
	var stderr bytes.Buffer
	code, handled, err := tryGhAPIHTTP(ctx, []string{"gh", "api", "repos/example/gadgets/item"}, &failAfterNBytesWriter{limit: 4, err: writeErr}, &stderr)
	if !handled || code != 1 || !errors.Is(err, writeErr) {
		t.Fatalf("single 200 write error: code=%d handled=%v err=%v", code, handled, err)
	}

	// 2. Cached 304 response write error (cache was populated on 200 above) -> handled=true, err propagated.
	code, handled, err = tryGhAPIHTTP(ctx, []string{"gh", "api", "repos/example/gadgets/item"}, &failAfterNBytesWriter{limit: 0, err: writeErr}, &stderr)
	if !handled || code != 1 || !errors.Is(err, writeErr) {
		t.Fatalf("cached 304 write error: code=%d handled=%v err=%v", code, handled, err)
	}

	// 3. Paginated --slurp write errors at opening bracket, page, comma, and closing bracket.
	// Full slurp is `[[{"p":1}],[{"p":2}]]` (21 bytes).
	for _, limit := range []int{0, 1, 10, 11, 20} {
		code, handled, err = tryGhAPIHTTP(ctx, []string{"gh", "api", "repos/example/gadgets/pages", "--paginate", "--slurp"}, &failAfterNBytesWriter{limit: limit, err: writeErr}, &stderr)
		if !handled || code != 1 || !errors.Is(err, writeErr) {
			t.Fatalf("paginated slurp write error (limit=%d): code=%d handled=%v err=%v", limit, code, handled, err)
		}
	}

	// 4. Paginated non-slurp write error.
	code, handled, err = tryGhAPIHTTP(ctx, []string{"gh", "api", "repos/example/gadgets/pages", "--paginate"}, &failAfterNBytesWriter{limit: 10, err: writeErr}, &stderr)
	if !handled || code != 1 || !errors.Is(err, writeErr) {
		t.Fatalf("paginated non-slurp write error: code=%d handled=%v err=%v", code, handled, err)
	}

	if len(fake.Calls()) != 0 {
		t.Fatalf("expected 0 CLI fallback calls after write failures, got %v", fake.Calls())
	}
}

func Test10WHW2_Delayed304DoesNotOverwriteNewerETag(t *testing.T) {
	// Unit test on ghETagCache.touch: delayed 304 for (e1, body1) must not
	// overwrite newer (e2, body2).
	c := newGhETagCache(16, 4096, 1024)
	body1 := []byte(`{"v":1}`)
	body2 := []byte(`{"v":2}`)
	c.put("k", `"e1"`, body1)
	snapETag, snapBody, ok := c.get("k")
	if !ok || snapETag != `"e1"` {
		t.Fatalf("unexpected initial cache get: ok=%v etag=%q", ok, snapETag)
	}
	c.put("k", `"e2"`, body2)
	c.touch("k", snapETag, `"e1"`, snapBody)

	gotETag, gotBody, ok := c.get("k")
	if !ok || gotETag != `"e2"` || string(gotBody) != string(body2) {
		t.Fatalf("delayed touch corrupted cache: ok=%v etag=%q body=%q", ok, gotETag, gotBody)
	}

	// End-to-end concurrent HTTP/2 test: slow conditional GET with e1 receives 304
	// AFTER a faster concurrent GET already stored (e2, body2).
	e1Entered := make(chan struct{})
	releaseDelayed304 := make(chan struct{})
	var reqCount atomic.Int64
	ts := newGhH2TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := reqCount.Add(1)
		inm := r.Header.Get("If-None-Match")
		switch {
		case n == 1:
			w.Header().Set("ETag", `"e1"`)
			_, _ = w.Write(body1)
		case inm == `"e1"` && n == 2:
			close(e1Entered)
			<-releaseDelayed304
			w.Header().Set("ETag", `"e1"`)
			w.WriteHeader(http.StatusNotModified)
		case inm == `"e2"`:
			w.Header().Set("ETag", `"e2"`)
			w.WriteHeader(http.StatusNotModified)
		default:
			w.Header().Set("ETag", `"e2"`)
			_, _ = w.Write(body2)
		}
	}))
	ts.install(t, []string{"GH_TOKEN=tok-race-304"}, NewFakeRunner())
	ctx := context.Background()

	// Seed (e1, body1).
	r1, err := runCapture(ctx, []string{"gh", "api", "repos/example/gadgets/state"}, 5*time.Second)
	if err != nil || r1.Code != 0 || r1.Stdout != string(body1) {
		t.Fatalf("seed: err=%v proc=%+v", err, r1)
	}

	// Start delayed 304 request using e1.
	doneDelayed := make(chan *Proc, 1)
	go func() {
		r, _ := runCapture(ctx, []string{"gh", "api", "repos/example/gadgets/state"}, 5*time.Second)
		doneDelayed <- r
	}()
	<-e1Entered

	// Concurrent request receives 200 (e2, body2) and updates cache.
	r2, err := runCapture(ctx, []string{"gh", "api", "repos/example/gadgets/state"}, 5*time.Second)
	if err != nil || r2.Code != 0 || r2.Stdout != string(body2) {
		t.Fatalf("concurrent 200: err=%v proc=%+v", err, r2)
	}

	// Let delayed 304 complete.
	close(releaseDelayed304)
	rDelayed := <-doneDelayed
	if rDelayed == nil || rDelayed.Code != 0 || rDelayed.Stdout != string(body1) {
		t.Fatalf("delayed 304: proc=%+v", rDelayed)
	}

	// Next request MUST send If-None-Match: "e2" and serve body2 (not body1 or "e1").
	r3, err := runCapture(ctx, []string{"gh", "api", "repos/example/gadgets/state"}, 5*time.Second)
	if err != nil || r3.Code != 0 || r3.Stdout != string(body2) {
		t.Fatalf("post-race GET: err=%v proc=%+v", err, r3)
	}
}

func Test10WHW2_GHEHostsAuthAndRateLimitAudit(t *testing.T) {
	// GHE URL construction vs data-residency fallback.
	specGHE, ok := parseGhAPIArgs([]string{"gh", "api", "--hostname", "ghe.example.com", "user"}, nil)
	if !ok || specGHE.host != "ghe.example.com" {
		t.Fatalf("expected ghe.example.com eligible, got ok=%v spec=%+v", ok, specGHE)
	}
	uRest, _, err := buildGhAPIURLAndBody("", specGHE)
	if err != nil || uRest != "https://ghe.example.com/api/v3/user" {
		t.Fatalf("GHE REST URL=%q err=%v", uRest, err)
	}
	specGHEGQL, ok := parseGhAPIArgs([]string{"gh", "api", "graphql", "-f", "query={viewer{login}}"}, []string{"GH_HOST=ghe.example.com"})
	if !ok {
		t.Fatal("expected GHE graphql eligible")
	}
	uGQL, _, err := buildGhAPIURLAndBody("", specGHEGQL)
	if err != nil || uGQL != "https://ghe.example.com/api/graphql" {
		t.Fatalf("GHE GraphQL URL=%q err=%v", uGQL, err)
	}
	for _, host := range []string{"tenant.ghe.com", "api.github.com"} {
		if _, ok := parseGhAPIArgs([]string{"gh", "api", "--hostname", host, "user"}, nil); ok {
			t.Fatalf("expected host %q to fall back to gh CLI", host)
		}
	}

	// Enterprise token resolution and GH_CONFIG_DIR cache isolation.
	if tok, fromCache, ok := resolveGhToken(context.Background(), &App{Environ: []string{"GH_ENTERPRISE_TOKEN=ent-tok", "GH_TOKEN=dotcom-tok"}}, "ghe.example.com"); !ok || fromCache || tok != "ent-tok" {
		t.Fatalf("enterprise token=%q fromCache=%v ok=%v", tok, fromCache, ok)
	}

	var authCalls atomic.Int64
	fake := NewFakeRunner()
	fake.Handle("gh", func(inv *Invocation) int {
		if inv.Prefix("auth", "token") {
			authCalls.Add(1)
			if inv.Getenv("GH_CONFIG_DIR") == "/cfg/a" {
				_, _ = io.WriteString(inv.Stdout, "tok-a\n")
				return 0
			}
			_, _ = io.WriteString(inv.Stdout, "tok-b\n")
			return 0
		}
		return 1
	})
	ghTokens.reset()
	t.Cleanup(ghTokens.reset)
	tokA, _, okA := resolveGhToken(context.Background(), &App{Runner: fake, Environ: []string{"GH_CONFIG_DIR=/cfg/a"}}, "github.com")
	tokB, _, okB := resolveGhToken(context.Background(), &App{Runner: fake, Environ: []string{"GH_CONFIG_DIR=/cfg/b"}}, "github.com")
	if !okA || !okB || tokA != "tok-a" || tokB != "tok-b" || authCalls.Load() != 2 {
		t.Fatalf("GH_CONFIG_DIR isolation failed: tokA=%q tokB=%q calls=%d", tokA, tokB, authCalls.Load())
	}

	// Cancelled caller context must NOT negative-cache token fetch failures.
	ghTokens.reset()
	cancelCalls := 0
	fake2 := NewFakeRunner()
	fake2.Handle("gh", func(inv *Invocation) int {
		cancelCalls++
		if cancelCalls == 1 {
			return 1
		}
		_, _ = io.WriteString(inv.Stdout, "tok-recovered\n")
		return 0
	})
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, ok := resolveGhToken(canceledCtx, &App{Runner: fake2}, "github.com"); ok {
		t.Fatal("expected canceled token fetch to fail")
	}
	if tok, _, ok := resolveGhToken(context.Background(), &App{Runner: fake2}, "github.com"); !ok || tok != "tok-recovered" {
		t.Fatalf("canceled context poisoned token cache: ok=%v tok=%q", ok, tok)
	}

	// HTTP 403 with Retry-After (and without X-RateLimit-Remaining: 0) triggers githubPause().
	ts := newGhH2TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"You have exceeded an abuse detection mechanism"}`))
	}))
	ts.install(t, []string{"GH_TOKEN=tok-abuse"}, NewFakeRunner())
	dataDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dataDir, "locks"), 0o700); err != nil {
		t.Fatal(err)
	}
	savedP := P
	P = &Project{Data: dataDir}
	t.Cleanup(func() { P = savedP })

	rAbuse, err := runCapture(context.Background(), []string{"gh", "api", "repos/o/r/issues"}, 5*time.Second)
	if err != nil || rAbuse.Code != 1 || !strings.Contains(strings.ToLower(rAbuse.Stderr), "rate limit") || !outageRe.MatchString(rAbuse.Stderr) {
		t.Fatalf("403 Retry-After: err=%v proc=%+v", err, rAbuse)
	}
	if pause := githubPause(); pause <= 0 {
		t.Fatalf("403 Retry-After should trigger githubPause, got %s", pause)
	}
}

func Test10WHW2_ConcurrentRaceStress32Goroutines(t *testing.T) {
	var version atomic.Int64
	version.Store(1)

	var ts *ghTestServer
	ts = newGhH2TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/repos/example/gadgets/items/"):
			v := version.Load()
			etag := fmt.Sprintf(`W/"v%d-%s"`, v, r.URL.Path)
			if r.Header.Get("If-None-Match") == etag {
				w.Header().Set("ETag", etag)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", etag)
			fmt.Fprintf(w, `{"path":%q,"v":%d}`, r.URL.Path, v)
		case r.URL.Path == "/repos/example/gadgets/pages":
			p := 1
			if raw := r.URL.Query().Get("page"); raw != "" {
				p, _ = strconv.Atoi(raw)
			}
			if p < 3 {
				w.Header().Add("Link", fmt.Sprintf(`<%s/repos/example/gadgets/pages?page=%d>; rel="next"`, ts.srv.URL, p+1))
			}
			fmt.Fprintf(w, `[{"p":%d}]`, p)
		case r.URL.Path == "/graphql":
			_, _ = w.Write([]byte(`{"data":{"ok":true}}`))
		case r.URL.Path == "/flaky":
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"message":"rate limit"}`))
		}
	}))

	ts.install(t, []string{"GH_TOKEN=tok-race"}, NewFakeRunner())
	ctx := context.Background()

	var wg sync.WaitGroup
	errCh := make(chan error, 32)
	for g := range 32 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 25 {
				if id == 0 && i%5 == 0 {
					version.Add(1)
				}
				switch (id + i) % 4 {
				case 0:
					path := fmt.Sprintf("repos/example/gadgets/items/%d", (id+i)%6)
					r, err := runCapture(ctx, []string{"gh", "api", path}, 5*time.Second)
					if err != nil || r.Code != 0 || !strings.Contains(r.Stdout, `"path"`) {
						errCh <- fmt.Errorf("item GET: err=%v proc=%+v", err, r)
						return
					}
				case 1:
					r, err := runCapture(ctx, []string{"gh", "api", "repos/example/gadgets/pages", "--paginate", "--slurp"}, 5*time.Second)
					if err != nil || r.Code != 0 || !strings.Contains(r.Stdout, `[{"p":3}]`) {
						errCh <- fmt.Errorf("paginate: err=%v proc=%+v", err, r)
						return
					}
				case 2:
					r, err := runCapture(ctx, []string{"gh", "api", "graphql", "-f", "query={ok}", "-F", fmt.Sprintf("id=%d", id)}, 5*time.Second)
					if err != nil || r.Code != 0 || !strings.Contains(r.Stdout, `"ok":true`) {
						errCh <- fmt.Errorf("graphql: err=%v proc=%+v", err, r)
						return
					}
				case 3:
					r, err := runCapture(ctx, []string{"gh", "api", "flaky"}, 5*time.Second)
					if err != nil || r.Code != 1 || !strings.Contains(r.Stderr, "HTTP 429") {
						errCh <- fmt.Errorf("flaky: err=%v proc=%+v", err, r)
						return
					}
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

// ---- reproducible BEFORE vs AFTER benchmarks ----

func newLatencyBenchServer(b *testing.B, rtt time.Duration, payload []byte) *ghTestServer {
	b.Helper()
	etag := `W/"bench-etag-v1"`
	var ts *ghTestServer
	// Model 2-RTT TCP + TLS 1.3 handshake on every fresh connection, plus 1-RTT
	// HTTP request/response latency per request.
	ts = newGhH2TestServerWithHandshake(b, 2*rtt, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rtt > 0 {
			time.Sleep(rtt)
		}
		if r.URL.Path == "/graphql" {
			_, _ = io.Copy(io.Discard, r.Body)
			ts.rateLimitBurn.Add(1)
			ts.bytesSent.Add(int64(len(payload)))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(payload)
			return
		}
		if r.Header.Get("If-None-Match") == etag {
			ts.notModified.Add(1)
			w.Header().Set("ETag", etag)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		ts.rateLimitBurn.Add(1)
		ts.bytesSent.Add(int64(len(payload)))
		w.Header().Set("ETag", etag)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(payload)
	}))
	return ts
}

func runConcurrentBatch(b *testing.B, total, workers int, fn func(i int) error) {
	b.Helper()
	jobs := make(chan int, total)
	for i := range total {
		jobs <- i
	}
	close(jobs)
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if err := fn(idx); err != nil {
					errCh <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		b.Fatal(err)
	}
}

// Benchmark10WHW2_ZeroLatency_PerCall compares pure per-call overhead
// (subprocess+fresh-TLS vs fresh-TLS vs persistent HTTP/2 vs HTTP/2+ETag 304).
func Benchmark10WHW2_ZeroLatency_PerCall(b *testing.B) {
	payload := makeRealisticPayload(40) // ~5.5 KiB JSON
	stub := getGhSubprocessStub(b)
	ctx := context.Background()

	b.Run("before_subprocess_freshTLS", func(b *testing.B) {
		ts := newLatencyBenchServer(b, 0, payload)
		url := ts.srv.URL + "/repos/example/gadgets/commits/sha/statuses"
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			cmd := exec.CommandContext(ctx, stub, "GET", url, ts.certPEMPath, "tok-bench")
			out, err := cmd.Output()
			if err != nil || len(out) == 0 {
				b.Fatalf("stub failed: err=%v len=%d", err, len(out))
			}
		}
		b.ReportMetric(float64(ts.bytesSent.Load())/float64(b.N), "wire-B/op")
		b.ReportMetric(float64(ts.rateLimitBurn.Load())/float64(b.N), "rl-burn/op")
	})

	b.Run("after_http2_nocache", func(b *testing.B) {
		ts := newLatencyBenchServer(b, 0, payload)
		ts.install(b, []string{"GH_TOKEN=tok-bench", "PR_COORD_GH_ETAG=0"}, NewFakeRunner())
		// Warm up the persistent HTTP/2 connection once (matching real long-lived pr-coord).
		if r, err := runCapture(ctx, []string{"gh", "api", "repos/example/gadgets/commits/sha/statuses"}, 5*time.Second); err != nil || r.Code != 0 {
			b.Fatalf("warmup: err=%v proc=%+v", err, r)
		}
		ts.bytesSent.Store(0)
		ts.rateLimitBurn.Store(0)
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			r, err := runCapture(ctx, []string{"gh", "api", "repos/example/gadgets/commits/sha/statuses"}, 5*time.Second)
			if err != nil || r.Code != 0 {
				b.Fatalf("err=%v proc=%+v", err, r)
			}
		}
		b.ReportMetric(float64(ts.bytesSent.Load())/float64(b.N), "wire-B/op")
		b.ReportMetric(float64(ts.rateLimitBurn.Load())/float64(b.N), "rl-burn/op")
	})

	b.Run("after_http2_etag304", func(b *testing.B) {
		ts := newLatencyBenchServer(b, 0, payload)
		ts.install(b, []string{"GH_TOKEN=tok-bench"}, NewFakeRunner())
		// Prime ETag cache with 1 request.
		if r, err := runCapture(ctx, []string{"gh", "api", "repos/example/gadgets/commits/sha/statuses"}, 5*time.Second); err != nil || r.Code != 0 {
			b.Fatalf("prime: err=%v proc=%+v", err, r)
		}
		ts.bytesSent.Store(0)
		ts.rateLimitBurn.Store(0)
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			r, err := runCapture(ctx, []string{"gh", "api", "repos/example/gadgets/commits/sha/statuses"}, 5*time.Second)
			if err != nil || r.Code != 0 {
				b.Fatalf("err=%v proc=%+v", err, r)
			}
		}
		b.ReportMetric(float64(ts.bytesSent.Load())/float64(b.N), "wire-B/op")
		b.ReportMetric(float64(ts.rateLimitBurn.Load())/float64(b.N), "rl-burn/op")
	})
}

// Benchmark10WHW2_Batch50_REST_GET measures 50 REST GETs (serial and 8-way
// concurrent) under normal 20ms RTT and slow 120ms WAN RTT.
func Benchmark10WHW2_Batch50_REST_GET(b *testing.B) {
	payload := makeRealisticPayload(40)
	stub := getGhSubprocessStub(b)
	ctx := context.Background()

	runMode := func(b *testing.B, name string, rtt time.Duration, calls, workers int, mode string) {
		b.Run(name, func(b *testing.B) {
			ts := newLatencyBenchServer(b, rtt, payload)
			rawURL := ts.srv.URL + "/repos/example/gadgets/commits/sha/statuses"
			if mode == "http2_nocache" {
				ts.install(b, []string{"GH_TOKEN=tok-bench", "PR_COORD_GH_ETAG=0"}, NewFakeRunner())
				_, _ = runCapture(ctx, []string{"gh", "api", "repos/example/gadgets/commits/sha/statuses"}, 5*time.Second)
			} else if mode == "http2_etag304" {
				ts.install(b, []string{"GH_TOKEN=tok-bench"}, NewFakeRunner())
				_, _ = runCapture(ctx, []string{"gh", "api", "repos/example/gadgets/commits/sha/statuses"}, 5*time.Second)
			}
			ts.bytesSent.Store(0)
			ts.rateLimitBurn.Store(0)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				runConcurrentBatch(b, calls, workers, func(_ int) error {
					if mode == "subprocess" {
						out, err := exec.CommandContext(ctx, stub, "GET", rawURL, ts.certPEMPath, "tok-bench").Output()
						if err != nil || len(out) == 0 {
							return fmt.Errorf("stub: %v", err)
						}
						return nil
					}
					r, err := runCapture(ctx, []string{"gh", "api", "repos/example/gadgets/commits/sha/statuses"}, 10*time.Second)
					if err != nil || r.Code != 0 {
						return fmt.Errorf("http2: err=%v code=%d", err, r.Code)
					}
					return nil
				})
			}
			b.ReportMetric(float64(ts.bytesSent.Load())/float64(b.N), "wire-B/op")
			b.ReportMetric(float64(ts.rateLimitBurn.Load())/float64(b.N), "rl-burn/op")
		})
	}

	// Normal 20ms RTT: 50 serial calls.
	runMode(b, "serial50_20ms_before_subprocess", 20*time.Millisecond, 50, 1, "subprocess")
	runMode(b, "serial50_20ms_after_http2_nocache", 20*time.Millisecond, 50, 1, "http2_nocache")
	runMode(b, "serial50_20ms_after_http2_etag304", 20*time.Millisecond, 50, 1, "http2_etag304")

	// Normal 20ms RTT: 50 calls across 8 HTTP/2 streams.
	runMode(b, "conc8x50_20ms_before_subprocess", 20*time.Millisecond, 50, 8, "subprocess")
	runMode(b, "conc8x50_20ms_after_http2_nocache", 20*time.Millisecond, 50, 8, "http2_nocache")
	runMode(b, "conc8x50_20ms_after_http2_etag304", 20*time.Millisecond, 50, 8, "http2_etag304")

	// Slow WAN 120ms RTT: 16 calls across 8 streams.
	runMode(b, "conc8x16_120ms_before_subprocess", 120*time.Millisecond, 16, 8, "subprocess")
	runMode(b, "conc8x16_120ms_after_http2_nocache", 120*time.Millisecond, 16, 8, "http2_nocache")
	runMode(b, "conc8x16_120ms_after_http2_etag304", 120*time.Millisecond, 16, 8, "http2_etag304")
}

// Benchmark10WHW2_GraphQL_POST measures 16 concurrent GraphQL POSTs across 8
// workers under normal 20ms RTT and slow 120ms WAN RTT.
func Benchmark10WHW2_GraphQL_POST(b *testing.B) {
	payload := []byte(`{"data":{"repository":{"pullRequest":{"number":42,"mergeable":"MERGEABLE"}}}}`)
	stub := getGhSubprocessStub(b)
	ctx := context.Background()
	gqlBody := `{"query":"query($n:Int!){repository{pullRequest(number:$n){number mergeable}}}","variables":{"n":42}}`

	for _, tc := range []struct {
		name string
		rtt  time.Duration
	}{
		{"20ms", 20 * time.Millisecond},
		{"120ms", 120 * time.Millisecond},
	} {
		b.Run("conc8x16_"+tc.name+"_before_subprocess", func(b *testing.B) {
			ts := newLatencyBenchServer(b, tc.rtt, payload)
			rawURL := ts.srv.URL + "/graphql"
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				runConcurrentBatch(b, 16, 8, func(_ int) error {
					out, err := exec.CommandContext(ctx, stub, "POST", rawURL, ts.certPEMPath, "tok-bench", gqlBody).Output()
					if err != nil || len(out) == 0 {
						return fmt.Errorf("stub: %v", err)
					}
					return nil
				})
			}
		})

		b.Run("conc8x16_"+tc.name+"_after_http2", func(b *testing.B) {
			ts := newLatencyBenchServer(b, tc.rtt, payload)
			ts.install(b, []string{"GH_TOKEN=tok-bench"}, NewFakeRunner())
			_, _ = runCapture(ctx, []string{"gh", "api", "graphql", "-f", "query={viewer{login}}"}, 5*time.Second)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				runConcurrentBatch(b, 16, 8, func(_ int) error {
					r, err := runCapture(ctx, []string{
						"gh", "api", "graphql",
						"-f", "query=query($n:Int!){repository{pullRequest(number:$n){number mergeable}}}",
						"-F", "n=42",
					}, 10*time.Second)
					if err != nil || r.Code != 0 {
						return fmt.Errorf("http2: err=%v code=%d", err, r.Code)
					}
					return nil
				})
			}
		})
	}
}
