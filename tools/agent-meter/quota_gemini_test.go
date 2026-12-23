package meter

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func makeTestJWT(email, hd string) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	claims, _ := json.Marshal(map[string]string{"email": email, "hd": hd})
	pay := base64.RawURLEncoding.EncodeToString(claims)
	return hdr + "." + pay + ".sig"
}

func TestGeminiQuotaSuccessRefreshAndFallback(t *testing.T) {
	savedHTTP := quotaGeminiHTTPDo
	savedCreds := quotaGeminiClientCreds
	t.Cleanup(func() {
		quotaGeminiHTTPDo = savedHTTP
		quotaGeminiClientCreds = savedCreds
	})

	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)
	gDir := filepath.Join(tmp, ".gemini")
	if err := os.MkdirAll(gDir, 0o700); err != nil {
		t.Fatal(err)
	}

	now := int64(1797222000)

	// 1. API key auth type returns descriptive error without HTTP calls.
	if err := os.WriteFile(filepath.Join(gDir, "settings.json"), []byte(`{"security":{"auth":{"selectedType":"gemini-api-key"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	q := fetchGeminiQuota("gemini", nil, now)
	if q.Status != "unavailable" || !strings.Contains(q.Error, "API key") {
		t.Fatalf("api-key auth = %+v", q)
	}

	// 2. Vertex AI auth type returns descriptive error.
	if err := os.WriteFile(filepath.Join(gDir, "settings.json"), []byte(`{"security":{"auth":{"selectedType":"vertex-ai"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	q = fetchGeminiQuota("gemini", nil, now)
	if q.Status != "unavailable" || !strings.Contains(q.Error, "Vertex AI") {
		t.Fatalf("vertex-ai auth = %+v", q)
	}

	// 3. OAuth auth type with missing oauth_creds.json falls back to google_accounts.json.
	if err := os.WriteFile(filepath.Join(gDir, "settings.json"), []byte(`{"security":{"auth":{"selectedType":"oauth-personal"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gDir, "google_accounts.json"), []byte(`{"active":"dev@example.com"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	q = fetchGeminiQuota("gemini", nil, now)
	if q.Account != "dev@example.com" || !strings.Contains(q.Error, "missing oauth_creds.json") {
		t.Fatalf("missing creds = %+v", q)
	}

	// 4. Expired token triggers refresh, loadCodeAssist + Cloud Resource Manager fallback + retrieveUserQuota.
	credsJSON, _ := json.Marshal(geminiOAuthCredsFile{
		AccessToken:  "expired-tok",
		IDToken:      makeTestJWT("old@corp.example", "corp.example"),
		RefreshToken: "ref-123",
		ExpiryDate:   float64((now - 60) * 1000),
	})
	if err := os.WriteFile(filepath.Join(gDir, "oauth_creds.json"), credsJSON, 0o600); err != nil {
		t.Fatal(err)
	}

	quotaGeminiClientCreds = func() (geminiOAuthClientCreds, bool) {
		return geminiOAuthClientCreds{ClientID: "cid-1", ClientSecret: "csec-1"}, true
	}
	var refreshCalls, projectsCalls atomic.Int32
	quotaGeminiHTTPDo = func(req *http.Request) (int, []byte, error) {
		switch req.URL.String() {
		case geminiTokenRefreshEndpoint:
			refreshCalls.Add(1)
			resp, _ := json.Marshal(map[string]string{
				"access_token": "fresh-tok",
				"id_token":     makeTestJWT("alice@corp.example", "corp.example"),
			})
			return http.StatusOK, resp, nil
		case geminiLoadCodeAssistEndpoint:
			if req.Header.Get("Authorization") != "Bearer fresh-tok" {
				return http.StatusUnauthorized, nil, nil
			}
			return http.StatusOK, []byte(`{"currentTier":{"id":"free-tier"}}`), nil
		case geminiProjectsEndpoint:
			projectsCalls.Add(1)
			return http.StatusOK, []byte(`{"projects":[{"projectId":"gen-lang-client-099","labels":{}}]}`), nil
		case geminiRetrieveQuotaEndpoint:
			return http.StatusOK, []byte(`{
				"buckets": [
					{"modelId":"gemini-2.5-pro","remainingFraction":0.72,"resetTime":"2026-12-15T00:00:00Z"},
					{"modelId":"gemini-2.5-pro-exp","remainingFraction":0.55,"resetTime":"2026-12-15T00:00:00Z"},
					{"modelId":"gemini-2.5-flash","remainingFraction":0.90,"resetTime":"2026-12-15T00:00:00Z"},
					{"modelId":"gemini-2.5-flash-lite","remainingFraction":1.0,"resetTime":"2026-12-15T00:00:00Z"}
				]
			}`), nil
		default:
			t.Errorf("unexpected endpoint: %s", req.URL.String())
			return http.StatusNotFound, nil, nil
		}
	}

	q = fetchGeminiQuota("gemini", nil, now)
	if q.Error != "" || q.Status != "ok" {
		t.Fatalf("expected ok gemini quota, got %+v", q)
	}
	if q.Account != "alice@corp.example" || q.Plan != "Workspace" {
		t.Fatalf("account=%q plan=%q, want alice@corp.example / Workspace", q.Account, q.Plan)
	}
	if refreshCalls.Load() != 1 || projectsCalls.Load() != 1 {
		t.Fatalf("refreshCalls=%d projectsCalls=%d, want 1/1", refreshCalls.Load(), projectsCalls.Load())
	}
	if len(q.Windows) != 3 || q.Windows[0].Group != "Pro" || q.Windows[0].Remaining != 55 || !strings.Contains(q.Windows[0].Detail, "gemini-2.5-pro-exp") {
		t.Fatalf("unexpected gemini windows: %+v", q.Windows)
	}
}

func TestGeminiQuotaConsumerDeprecationAndErrors(t *testing.T) {
	savedHTTP := quotaGeminiHTTPDo
	savedCreds := quotaGeminiClientCreds
	t.Cleanup(func() {
		quotaGeminiHTTPDo = savedHTTP
		quotaGeminiClientCreds = savedCreds
	})

	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)
	gDir := filepath.Join(tmp, ".gemini")
	if err := os.MkdirAll(gDir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := int64(1797222000)
	credsJSON, _ := json.Marshal(geminiOAuthCredsFile{
		AccessToken:  "valid-tok",
		IDToken:      makeTestJWT("consumer@gmail.com", ""),
		RefreshToken: "ref-1",
		ExpiryDate:   float64((now + 3600) * 1000),
	})
	if err := os.WriteFile(filepath.Join(gDir, "oauth_creds.json"), credsJSON, 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Consumer-tier deprecation on loadCodeAssist.
	quotaGeminiHTTPDo = func(req *http.Request) (int, []byte, error) {
		if req.URL.String() == geminiLoadCodeAssistEndpoint {
			return http.StatusOK, []byte(`{"ineligibleTiers":[{"reasonCode":"UNSUPPORTED_CLIENT","reasonMessage":"no longer supported for Gemini Code Assist"}]}`), nil
		}
		return http.StatusInternalServerError, nil, nil
	}
	q := fetchGeminiQuota("gemini", nil, now)
	if q.Error != geminiConsumerMigrationMsg {
		t.Fatalf("expected consumer migration msg, got %q", q.Error)
	}

	// 2. 401 on loadCodeAssist triggers refresh retry, then retrieveUserQuota 401 returns unauthorized error.
	quotaGeminiClientCreds = func() (geminiOAuthClientCreds, bool) {
		return geminiOAuthClientCreds{ClientID: "cid", ClientSecret: "csec"}, true
	}
	var caAttempt atomic.Int32
	quotaGeminiHTTPDo = func(req *http.Request) (int, []byte, error) {
		switch req.URL.String() {
		case geminiLoadCodeAssistEndpoint:
			if caAttempt.Add(1) == 1 {
				return http.StatusUnauthorized, nil, nil
			}
			return http.StatusOK, []byte(`{"cloudaicompanionProject":"proj-1","currentTier":{"id":"standard-tier"}}`), nil
		case geminiTokenRefreshEndpoint:
			return http.StatusOK, []byte(`{"access_token":"retried-tok"}`), nil
		case geminiRetrieveQuotaEndpoint:
			return http.StatusUnauthorized, nil, nil
		default:
			return http.StatusNotFound, nil, nil
		}
	}
	q = fetchGeminiQuota("gemini", nil, now)
	if caAttempt.Load() != 2 || !strings.Contains(q.Error, "unauthorized") {
		t.Fatalf("expected 401 retry + unauthorized error, attempts=%d err=%q", caAttempt.Load(), q.Error)
	}

	// 3. Empty buckets payload returns descriptive error.
	quotaGeminiHTTPDo = func(req *http.Request) (int, []byte, error) {
		if req.URL.String() == geminiLoadCodeAssistEndpoint {
			return http.StatusOK, []byte(`{"cloudaicompanionProject":{"projectId":"proj-2"},"paidTier":{"name":"Enterprise"}}`), nil
		}
		return http.StatusOK, []byte(`{"buckets":[]}`), nil
	}
	q = fetchGeminiQuota("gemini", nil, now)
	if q.Plan != "Enterprise" || !strings.Contains(q.Error, "no quota buckets") {
		t.Fatalf("expected Enterprise plan + no buckets error, got %+v", q)
	}
}

func TestGeminiOAuthClientDiscovery(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)

	// 1. Env var discovery.
	t.Setenv("GEMINI_OAUTH_CLIENT_ID", "env-client-id.apps.googleusercontent.com")
	t.Setenv("GEMINI_OAUTH_CLIENT_SECRET", "env-secret-123")
	creds, ok := discoverGeminiOAuthClientCreds()
	if !ok || creds.ClientID != "env-client-id.apps.googleusercontent.com" || creds.ClientSecret != "env-secret-123" {
		t.Fatalf("env discovery = %+v ok=%v", creds, ok)
	}

	// 2. GEMINI_OAUTH2_JS_PATH file discovery.
	t.Setenv("GEMINI_OAUTH_CLIENT_ID", "")
	t.Setenv("GEMINI_OAUTH_CLIENT_SECRET", "")
	jsPath := filepath.Join(tmp, "oauth2.js")
	if err := os.WriteFile(jsPath, []byte(`const OAUTH_CLIENT_ID = 'file-id.apps.googleusercontent.com'; const OAUTH_CLIENT_SECRET = 'file-sec-99';`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GEMINI_OAUTH2_JS_PATH", jsPath)
	creds, ok = discoverGeminiOAuthClientCreds()
	if !ok || creds.ClientID != "file-id.apps.googleusercontent.com" || creds.ClientSecret != "file-sec-99" {
		t.Fatalf("file discovery = %+v ok=%v", creds, ok)
	}

	// 3. Package bundle extraction.
	pkgRoot := filepath.Join(tmp, "pkg")
	if err := os.MkdirAll(filepath.Join(pkgRoot, "bundle"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgRoot, "bundle", "gemini.js"), []byte(`var OAUTH_CLIENT_ID="bundle-id"; var OAUTH_CLIENT_SECRET="bundle-sec";`), 0o600); err != nil {
		t.Fatal(err)
	}
	creds, ok = extractGeminiOAuthClientFromPackageRoot(pkgRoot)
	if !ok || creds.ClientID != "bundle-id" || creds.ClientSecret != "bundle-sec" {
		t.Fatalf("bundle discovery = %+v ok=%v", creds, ok)
	}
}
