package meter

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenCodeGoQuotaParsingAndRateLimited(t *testing.T) {
	t.Parallel()
	now := int64(1797511428)
	raw := []byte(`{
		"usage": {
			"rolling": {"status": "ok", "percent": 15, "resetsAt": "2026-12-17T17:07:50.000Z"},
			"weekly": {"status": "ok", "percent": 6, "resetsAt": "2026-12-21T00:00:00.000Z"},
			"monthly": {"status": "ok", "percent": 3, "resetsAt": "2027-01-17T11:51:22.000Z"}
		}
	}`)
	q := AccountQuota{Name: "opencode-go", Provider: "opencode-go", Source: "live", FetchedAt: now}
	if !parseOpenCodeGoUsageJSON(raw, &q, now) {
		t.Fatal("parseOpenCodeGoUsageJSON returned false")
	}
	classifyQuota(&q)
	assertEq(t, len(q.Windows), 3)
	assertEq(t, q.Windows[0].Name, "5h")
	assertEq(t, q.Windows[0].Remaining, 85.0)
	assertEq(t, q.Windows[0].Used, 15.0)
	assertEq(t, q.Windows[0].WindowSec, int64(5*3600))
	assertEq(t, q.Windows[0].ResetsAt, int64(1797527270))
	assertEq(t, q.Windows[1].Name, "weekly")
	assertEq(t, q.Windows[1].Remaining, 94.0)
	assertEq(t, q.Windows[1].WindowSec, int64(7*86400))
	assertEq(t, q.Windows[2].Name, "monthly")
	assertEq(t, q.Windows[2].Remaining, 97.0)
	// The monthly billing period can be longer than 30 days; enrichQuotaMetrics
	// extends WindowSec to the actual time remaining until reset.
	if q.Windows[2].WindowSec < int64(30*86400) {
		t.Fatalf("monthly WindowSec = %d, want at least 30d", q.Windows[2].WindowSec)
	}
	assertEq(t, q.Status, "ok")

	// A rate-limited meter is exhausted even if the reported percentage is lower.
	limited := []byte(`{"usage":{
		"rolling":{"status":"ok","percent":30,"resetsAt":"2026-12-17T17:00:00Z"},
		"weekly":{"status":"rate-limited","percent":40,"resetsAt":"2026-12-21T00:00:00Z"},
		"monthly":{"status":"ok","percent":10,"resetsAt":"2027-01-17T11:51:22Z"}
	}}`)
	q2 := AccountQuota{Name: "opencode-go", Provider: "opencode-go", FetchedAt: now}
	if !parseOpenCodeGoUsageJSON(limited, &q2, now) {
		t.Fatal("parseOpenCodeGoUsageJSON limited returned false")
	}
	classifyQuota(&q2)
	assertEq(t, q2.Windows[1].Used, 100.0)
	assertEq(t, q2.Windows[1].Remaining, 0.0)
	assertEq(t, q2.Status, "critical")

	// Early flat shape with usagePercent + resetInSec and plan.
	flat := []byte(`{"plan":"Go","rollingUsage":{"status":"ok","usagePercent":20,"resetInSec":3600},"weeklyUsage":{"status":"ok","usagePercent":50,"resetInSec":7200},"monthlyUsage":{"status":"ok","usagePercent":10,"resetInSec":1000}}`)
	q3 := AccountQuota{Name: "opencode-go", Provider: "opencode-go", FetchedAt: now}
	if !parseOpenCodeGoUsageJSON(flat, &q3, now) {
		t.Fatal("parseOpenCodeGoUsageJSON flat returned false")
	}
	assertEq(t, q3.Plan, "Go")
	assertEq(t, q3.Windows[0].Remaining, 80.0)
	assertEq(t, q3.Windows[0].ResetsAt, now+3600)
}

func TestOpenCodeGoCredentialDiscoveryAndFetch(t *testing.T) {
	savedKeyEP, savedOAuthEP, savedDo := openCodeGoKeyEndpoint, openCodeGoOAuthEndpoint, quotaOpenCodeGoHTTPDo
	t.Cleanup(func() {
		openCodeGoKeyEndpoint, openCodeGoOAuthEndpoint, quotaOpenCodeGoHTTPDo = savedKeyEP, savedOAuthEP, savedDo
	})
	now := int64(1797511428)
	okBody := []byte(`{
		"usage": {
			"rolling": {"status": "ok", "percent": 10, "resetsAt": "2026-12-17T17:07:50.000Z"},
			"weekly": {"status": "ok", "percent": 20, "resetsAt": "2026-12-21T00:00:00.000Z"},
			"monthly": {"status": "ok", "percent": 30, "resetsAt": "2027-01-17T11:51:22.000Z"}
		}
	}`)
	openCodeGoKeyEndpoint = "https://opencode.example/inference/go/v1/usage"
	openCodeGoOAuthEndpoint = "https://opencode.example/zen/go/v1/usage"

	t.Run("environment key takes precedence", func(t *testing.T) {
		root := t.TempDir()
		t.Setenv("HOME", root)
		t.Setenv("USERPROFILE", root)
		t.Setenv("XDG_DATA_HOME", "")
		t.Setenv("OPENCODE_DB", "")
		t.Setenv("OPENCODE_GO_API_KEY", "secret-env-go-key")
		t.Setenv("OPENCODE_API_KEY", "secret-env-api-key")
		var seenURL, seenAuth, seenOrg string
		quotaOpenCodeGoHTTPDo = func(req *http.Request) (int, []byte, error) {
			seenURL = req.URL.String()
			seenAuth = req.Header.Get("Authorization")
			seenOrg = req.Header.Get("x-opencode-org-id")
			return http.StatusOK, okBody, nil
		}
		q := fetchOpenCodeGoQuota("opencode-go", nil, now)
		assertEq(t, q.Status, "ok")
		assertEq(t, q.Source, "live")
		assertEq(t, len(q.Windows), 3)
		assertEq(t, seenURL, openCodeGoKeyEndpoint)
		assertEq(t, seenAuth, "Bearer secret-env-go-key")
		assertEq(t, seenOrg, "")
		encoded, _ := json.Marshal(q)
		if strings.Contains(string(encoded), "secret-env-go-key") {
			t.Fatalf("secret key leaked into quota JSON: %s", encoded)
		}
	})

	t.Run("v2 sqlite credential table key", func(t *testing.T) {
		root := t.TempDir()
		t.Setenv("HOME", root)
		t.Setenv("USERPROFILE", root)
		t.Setenv("XDG_DATA_HOME", "")
		t.Setenv("OPENCODE_DB", "")
		t.Setenv("OPENCODE_GO_API_KEY", "")
		t.Setenv("OPENCODE_API_KEY", "")
		dataDir := filepath.Join(root, ".local", "share", "opencode")
		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			t.Fatal(err)
		}
		dbPath := filepath.Join(dataDir, "opencode.db")
		if err := os.WriteFile(dbPath, []byte("db"), 0o600); err != nil {
			t.Fatal(err)
		}
		var queries []string
		setConst(t, &sqlite3RunFn, func(gotDB, sql string) ([]byte, error) {
			if gotDB != dbPath {
				t.Errorf("sqlite db = %q, want %q", gotDB, dbPath)
			}
			queries = append(queries, sql)
			if strings.Contains(sql, "'opencode-go'") {
				return []byte("{\"type\":\"key\",\"key\":\"secret-db-key\"}\x1e"), nil
			}
			return nil, nil
		})
		var seenAuth string
		quotaOpenCodeGoHTTPDo = func(req *http.Request) (int, []byte, error) {
			seenAuth = req.Header.Get("Authorization")
			return http.StatusOK, okBody, nil
		}
		q := fetchOpenCodeGoQuota("opencode-go", nil, now)
		assertEq(t, q.Status, "ok")
		assertEq(t, q.Source, "live")
		assertEq(t, seenAuth, "Bearer secret-db-key")
		if len(queries) < 1 || !strings.Contains(queries[0], "FROM credential") {
			t.Fatalf("expected credential table query, got %v", queries)
		}
		encoded, _ := json.Marshal(q)
		if strings.Contains(string(encoded), "secret-db-key") {
			t.Fatalf("secret db key leaked into quota JSON: %s", encoded)
		}
	})

	t.Run("legacy oauth auth.json and headers", func(t *testing.T) {
		root := t.TempDir()
		t.Setenv("HOME", root)
		t.Setenv("USERPROFILE", root)
		t.Setenv("XDG_DATA_HOME", "")
		t.Setenv("OPENCODE_DB", "")
		t.Setenv("OPENCODE_GO_API_KEY", "")
		t.Setenv("OPENCODE_API_KEY", "")
		dataDir := filepath.Join(root, "custom-opencode-data")
		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			t.Fatal(err)
		}
		expires := (now + 3600) * 1000
		authJSON := `{"opencode-go":{"type":"oauth","access":"secret-oauth-access","refresh":"secret-refresh","expires":` + itoa64(expires) + `,"metadata":{"orgID":"org_abc","email":"dev@example.com"}}}`
		if err := os.WriteFile(filepath.Join(dataDir, "auth.json"), []byte(authJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		var seenURL, seenAuth, seenOrg string
		quotaOpenCodeGoHTTPDo = func(req *http.Request) (int, []byte, error) {
			seenURL = req.URL.String()
			seenAuth = req.Header.Get("Authorization")
			seenOrg = req.Header.Get("x-opencode-org-id")
			return http.StatusOK, okBody, nil
		}
		q := fetchOpenCodeGoQuota("opencode-go", &QuotaAccountConfig{ConfigDir: dataDir}, now)
		assertEq(t, q.Status, "ok")
		assertEq(t, q.Source, "oauth-api")
		assertEq(t, q.Account, "dev@example.com")
		assertEq(t, seenURL, openCodeGoOAuthEndpoint)
		assertEq(t, seenAuth, "Bearer secret-oauth-access")
		assertEq(t, seenOrg, "org_abc")
		encoded, _ := json.Marshal(q)
		for _, secret := range []string{"secret-oauth-access", "secret-refresh"} {
			if strings.Contains(string(encoded), secret) {
				t.Fatalf("secret %q leaked into quota JSON: %s", secret, encoded)
			}
		}
	})

	t.Run("fallback to active opencode integration oauth", func(t *testing.T) {
		root := t.TempDir()
		t.Setenv("HOME", root)
		t.Setenv("USERPROFILE", root)
		t.Setenv("XDG_DATA_HOME", "")
		t.Setenv("OPENCODE_DB", "")
		t.Setenv("OPENCODE_GO_API_KEY", "")
		t.Setenv("OPENCODE_API_KEY", "")
		dataDir := filepath.Join(root, ".local", "share", "opencode")
		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			t.Fatal(err)
		}
		dbPath := filepath.Join(dataDir, "opencode.db")
		if err := os.WriteFile(dbPath, []byte("db"), 0o600); err != nil {
			t.Fatal(err)
		}
		expires := (now + 3600) * 1000
		val := `{"type":"oauth","access":"secret-fallback-access","expires":` + itoa64(expires) + `,"metadata":{"orgID":"org_fallback","email":"fallback@example.com"}}`
		setConst(t, &sqlite3RunFn, func(_ string, sql string) ([]byte, error) {
			if strings.Contains(sql, "'opencode-go'") {
				return nil, nil
			}
			if strings.Contains(sql, "'opencode'") {
				return []byte(val + "\x1e"), nil
			}
			return nil, nil
		})
		var seenAuth, seenOrg string
		quotaOpenCodeGoHTTPDo = func(req *http.Request) (int, []byte, error) {
			seenAuth = req.Header.Get("Authorization")
			seenOrg = req.Header.Get("x-opencode-org-id")
			return http.StatusOK, okBody, nil
		}
		q := fetchOpenCodeGoQuota("opencode-go", nil, now)
		assertEq(t, q.Status, "ok")
		assertEq(t, q.Source, "oauth-api")
		assertEq(t, q.Account, "fallback@example.com")
		assertEq(t, seenAuth, "Bearer secret-fallback-access")
		assertEq(t, seenOrg, "org_fallback")
	})

	t.Run("expired oauth token does not call api", func(t *testing.T) {
		root := t.TempDir()
		t.Setenv("HOME", root)
		t.Setenv("USERPROFILE", root)
		t.Setenv("XDG_DATA_HOME", "")
		t.Setenv("OPENCODE_DB", "")
		t.Setenv("OPENCODE_GO_API_KEY", "")
		t.Setenv("OPENCODE_API_KEY", "")
		dataDir := filepath.Join(root, "opencode-data")
		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			t.Fatal(err)
		}
		authJSON := `{"opencode-go":{"type":"oauth","access":"expired-access","expires":` + itoa64((now-60)*1000) + `,"metadata":{"orgID":"org_x"}}}`
		if err := os.WriteFile(filepath.Join(dataDir, "auth.json"), []byte(authJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		called := false
		quotaOpenCodeGoHTTPDo = func(req *http.Request) (int, []byte, error) {
			called = true
			return http.StatusOK, okBody, nil
		}
		q := fetchOpenCodeGoQuota("opencode-go", &QuotaAccountConfig{ConfigDir: dataDir}, now)
		if called {
			t.Fatal("HTTP API must not be called for an expired OAuth token")
		}
		assertEq(t, q.Status, "unavailable")
		if !strings.Contains(q.Error, "expired") {
			t.Fatalf("expected expired error, got %q", q.Error)
		}
	})

	t.Run("missing credentials", func(t *testing.T) {
		root := t.TempDir()
		t.Setenv("HOME", root)
		t.Setenv("USERPROFILE", root)
		t.Setenv("XDG_DATA_HOME", "")
		t.Setenv("OPENCODE_DB", "")
		t.Setenv("OPENCODE_GO_API_KEY", "")
		t.Setenv("OPENCODE_API_KEY", "")
		q := fetchOpenCodeGoQuota("opencode-go", nil, now)
		assertEq(t, q.Status, "unavailable")
		if !strings.Contains(q.Error, "not signed in to OpenCode Go") {
			t.Fatalf("unexpected missing-credential error: %q", q.Error)
		}
	})
}

func TestOpenCodeGoQuotaHTTPErrorsAndEndpoints(t *testing.T) {
	savedKeyEP, savedOAuthEP, savedDo := openCodeGoKeyEndpoint, openCodeGoOAuthEndpoint, quotaOpenCodeGoHTTPDo
	t.Cleanup(func() {
		openCodeGoKeyEndpoint, openCodeGoOAuthEndpoint, quotaOpenCodeGoHTTPDo = savedKeyEP, savedOAuthEP, savedDo
	})
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("OPENCODE_DB", "")
	t.Setenv("OPENCODE_GO_API_KEY", "test-key")
	now := int64(1797511428)

	cases := []struct {
		name   string
		code   int
		body   string
		want   string
		status string
	}{
		{"unauthorized", http.StatusUnauthorized, `{"error":"bad key"}`, "HTTP 401", "unavailable"},
		{"entitlement", http.StatusForbidden, `{"error":{"type":"EntitlementError","message":"no plan"}}`, "no active OpenCode Go subscription", "unavailable"},
		{"forbidden-other", http.StatusForbidden, `{"error":"forbidden"}`, "HTTP 403", "unavailable"},
		{"server-error", http.StatusInternalServerError, `oops`, "HTTP 500", "unavailable"},
		{"bad-json", http.StatusOK, `not json`, "could not parse", "unavailable"},
		{"empty-usage", http.StatusOK, `{"usage":{}}`, "could not parse", "unavailable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			quotaOpenCodeGoHTTPDo = func(req *http.Request) (int, []byte, error) {
				return tc.code, []byte(tc.body), nil
			}
			q := fetchOpenCodeGoQuota("opencode-go", nil, now)
			assertEq(t, q.Status, tc.status)
			if !strings.Contains(q.Error, tc.want) {
				t.Fatalf("error = %q, want substring %q", q.Error, tc.want)
			}
			encoded, _ := json.Marshal(q)
			if strings.Contains(string(encoded), "test-key") {
				t.Fatalf("api key leaked into quota JSON: %s", encoded)
			}
		})
	}

	t.Run("default HTTP client sends headers and parses response", func(t *testing.T) {
		var gotAuth, gotAccept, gotOrg string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuth = r.Header.Get("Authorization")
			gotAccept = r.Header.Get("Accept")
			gotOrg = r.Header.Get("x-opencode-org-id")
			_, _ = w.Write([]byte(`{"usage":{"rolling":{"status":"ok","percent":12,"resetsAt":"2026-12-17T17:00:00Z"},"weekly":{"status":"ok","percent":5,"resetsAt":"2026-12-21T00:00:00Z"},"monthly":{"status":"ok","percent":2,"resetsAt":"2027-01-17T11:51:22Z"}}}`))
		}))
		defer srv.Close()
		openCodeGoKeyEndpoint = srv.URL + "/inference/go/v1/usage"
		quotaOpenCodeGoHTTPDo = defaultOpenCodeGoHTTPDo
		q := fetchOpenCodeGoQuota("opencode-go", nil, now)
		assertEq(t, q.Status, "ok")
		assertEq(t, gotAuth, "Bearer test-key")
		assertEq(t, gotAccept, "application/json")
		assertEq(t, gotOrg, "")
		assertEq(t, len(q.Windows), 3)
	})

	t.Run("transport error", func(t *testing.T) {
		quotaOpenCodeGoHTTPDo = func(req *http.Request) (int, []byte, error) {
			return 0, nil, errors.New("dial failed")
		}
		q := fetchOpenCodeGoQuota("opencode-go", nil, now)
		assertEq(t, q.Status, "unavailable")
		if !strings.Contains(q.Error, "dial failed") {
			t.Fatalf("unexpected transport error: %q", q.Error)
		}
	})
}

func TestOpenCodeGoPathsAndLocalIdentity(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("OPENCODE_DB", "")
	t.Setenv("OPENCODE_GO_API_KEY", "")
	t.Setenv("OPENCODE_API_KEY", "")

	defaultDir := filepath.Join(root, ".local", "share", "opencode")
	assertEq(t, openCodeGoDataDir(nil), defaultDir)

	// config_dir accepts an XDG data root containing opencode/, or a home
	// directory containing .local/share/opencode/.
	xdgRoot := filepath.Join(root, "xdg")
	if err := os.MkdirAll(filepath.Join(xdgRoot, "opencode"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(xdgRoot, "opencode", "auth.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	assertEq(t, openCodeGoDataDir(&QuotaAccountConfig{ConfigDir: xdgRoot}), filepath.Join(xdgRoot, "opencode"))

	homeRoot := filepath.Join(root, "home-root")
	homeData := filepath.Join(homeRoot, ".local", "share", "opencode")
	if err := os.MkdirAll(homeData, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeData, "opencode.db"), []byte("db"), 0o600); err != nil {
		t.Fatal(err)
	}
	assertEq(t, openCodeGoDataDir(&QuotaAccountConfig{ConfigDir: homeRoot}), homeData)

	// $OPENCODE_DB overrides the DB path; relative values resolve in the data dir.
	customDB := filepath.Join(root, "custom", "state.db")
	t.Setenv("OPENCODE_DB", customDB)
	assertEq(t, len(openCodeGoDBPaths(defaultDir)), 1)
	assertEq(t, openCodeGoDBPaths(defaultDir)[0], customDB)
	t.Setenv("OPENCODE_DB", "relative.db")
	assertEq(t, openCodeGoDBPaths(defaultDir)[0], filepath.Join(defaultDir, "relative.db"))
	t.Setenv("OPENCODE_DB", "")

	// localQuotaIdentity reads non-secret account metadata from auth.json and
	// falls back to the active "opencode" integration just like discovery.
	expires := int64(1797600000000)
	auth := `{"opencode":{"type":"oauth","access":"secret-access","refresh":"secret-refresh","expires":` + itoa64(expires) + `,"metadata":{"email":"oc@example.com"}}}`
	if err := os.MkdirAll(defaultDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(defaultDir, "auth.json"), []byte(auth), 0o600); err != nil {
		t.Fatal(err)
	}
	account, plan := localQuotaIdentity(quotaTarget{name: "opencode-go", provider: "opencode-go"}, nil, nil)
	assertEq(t, account, "oc@example.com")
	assertEq(t, plan, "")
	if strings.Contains(account, "secret") {
		t.Fatalf("identity leaked a token: %q", account)
	}
}

func TestOpenCodeGoQuotaFilterConfigAndAnalyticsMapping(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("OPENCODE_DB", "")
	t.Setenv("OPENCODE_GO_API_KEY", "config-test-key")
	savedDo := quotaOpenCodeGoHTTPDo
	t.Cleanup(func() { quotaOpenCodeGoHTTPDo = savedDo })

	if !contains(SupportedQuotaProviders, "opencode-go") {
		t.Fatalf("SupportedQuotaProviders missing opencode-go: %v", SupportedQuotaProviders)
	}
	if !contains(DefaultQuotaProviders, "opencode-go") {
		t.Fatalf("DefaultQuotaProviders missing opencode-go: %v", DefaultQuotaProviders)
	}
	foundDefault := false
	for _, tgt := range resolveQuotaTargets(nil, "") {
		if tgt.provider == "opencode-go" {
			foundDefault = true
		}
	}
	if !foundDefault {
		t.Fatal("opencode-go should be probed by default")
	}
	targets := resolveQuotaTargets(nil, "opencode-go")
	assertEq(t, len(targets), 1)
	assertEq(t, targets[0].name, "opencode-go")
	assertEq(t, targets[0].provider, "opencode-go")

	cfgPath := filepath.Join(dir, "config.toml")
	cfgBody := `
[quota.accounts.ocgo]
provider = "opencode-go"
config_dir = "` + filepath.ToSlash(filepath.Join(dir, "oc-data")) + `"
`
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := loadConfig(cfgPath)
	if len(cfg.Errors) != 0 {
		t.Fatalf("unexpected config errors: %v", cfg.Errors)
	}
	if cfg.Quota.Accounts["ocgo"] == nil || cfg.Quota.Accounts["ocgo"].Provider != "opencode-go" {
		t.Fatalf("expected ocgo opencode-go account, got %+v", cfg.Quota.Accounts)
	}
	setConst(t, &quotaCachePath, func() string { return filepath.Join(dir, "quota-cache.json") })
	quotaOpenCodeGoHTTPDo = func(req *http.Request) (int, []byte, error) {
		return http.StatusOK, []byte(`{"usage":{"rolling":{"status":"ok","percent":20,"resetsAt":"2026-12-17T17:00:00Z"},"weekly":{"status":"ok","percent":10,"resetsAt":"2026-12-21T00:00:00Z"},"monthly":{"status":"ok","percent":5,"resetsAt":"2027-01-17T11:51:22Z"}}}`), nil
	}
	now := int64(1797511428)
	rep := collectQuotas(cfg, "opencode-go", true, false, nil, now)
	assertEq(t, len(rep.Accounts), 1)
	assertEq(t, rep.Accounts[0].Name, "ocgo")
	assertEq(t, rep.Accounts[0].Provider, "opencode-go")
	assertEq(t, rep.Accounts[0].Status, "ok")
	assertEq(t, len(rep.Accounts[0].Windows), 3)

	kinds := ProviderAgentKinds("opencode-go")
	assertEq(t, len(kinds), 1)
	assertEq(t, kinds[0], "opencode")
	if !matchProviderKind("opencode-go", "opencode") {
		t.Fatal("matchProviderKind should map opencode-go quota to opencode usage")
	}
}
