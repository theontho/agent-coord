package meter

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	authHTTPDialTimeout           = 5 * time.Second
	authHTTPTLSHandshakeTimeout   = 5 * time.Second
	authHTTPResponseHeaderTimeout = 10 * time.Second
	authHTTPClientTimeout         = 15 * time.Second
	authHTTPMaxRedirects          = 10
)

// sensitiveAuthHeaders lists request headers carrying credentials or tenant
// identifiers that must never be forwarded across origins (including subdomains).
var sensitiveAuthHeaders = []string{
	"Authorization",
	"Proxy-Authorization",
	"Cookie",
	"X-Api-Key",
	"Chatgpt-Account-Id",
	"Openai-Organization",
	"X-Opencode-Org-Id",
}

// authHTTPClient is the shared hardened HTTP client for authenticated API calls
// (OAuth quota probes, org credits, Cursor usage summary).
var authHTTPClient = newAuthHTTPClient()

// newAuthHTTPClient builds an *http.Client with explicit dial, TLS, response
// header, and total timeouts, plus a CheckRedirect policy that refuses
// HTTPS->HTTP downgrades and strips sensitive authentication headers on any
// cross-origin redirect (including redirects to subdomains or different ports).
func newAuthHTTPClient() *http.Client {
	tr := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   authHTTPDialTimeout,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   authHTTPTLSHandshakeTimeout,
		ResponseHeaderTimeout: authHTTPResponseHeaderTimeout,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &http.Client{
		Transport:     tr,
		Timeout:       authHTTPClientTimeout,
		CheckRedirect: authCheckRedirect,
	}
}

func authCheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= authHTTPMaxRedirects {
		return errors.New("stopped after 10 redirects")
	}
	if len(via) == 0 {
		return nil
	}
	prev := via[len(via)-1]
	if prev.URL != nil && req.URL != nil {
		if strings.EqualFold(prev.URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
			return fmt.Errorf("refusing redirect scheme downgrade from %s to %s", prev.URL.Scheme, req.URL.Scheme)
		}
	}
	orig := via[0]
	if !sameHTTPOrigin(orig.URL, req.URL) || !sameHTTPOrigin(prev.URL, req.URL) {
		if hasRequestBody(req) {
			return fmt.Errorf("refusing cross-origin redirect with request body from %s to %s", prev.URL.Host, req.URL.Host)
		}
		for _, hdr := range sensitiveAuthHeaders {
			req.Header.Del(hdr)
		}
	}
	return nil
}

func hasRequestBody(req *http.Request) bool {
	if req == nil {
		return false
	}
	if req.ContentLength > 0 || req.GetBody != nil {
		return true
	}
	return req.Body != nil && req.Body != http.NoBody
}

func sameHTTPOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	if !strings.EqualFold(a.Scheme, b.Scheme) {
		return false
	}
	if !strings.EqualFold(a.Hostname(), b.Hostname()) {
		return false
	}
	return effectiveURLPort(a) == effectiveURLPort(b)
}

func effectiveURLPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	default:
		return ""
	}
}
