package meter

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func writeOpenRouterTestFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestOpenRouterQuotaParseAndFetch(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("OPENROUTER_API_KEY", "sk-or-test-secret")

	now := int64(1797511428)
	savedKey, savedCredits, savedDo := openRouterKeyEndpoint, openRouterCreditsURL, quotaOpenRouterHTTPDo
	t.Cleanup(func() {
		openRouterKeyEndpoint, openRouterCreditsURL, quotaOpenRouterHTTPDo = savedKey, savedCredits, savedDo
	})
	openRouterKeyEndpoint = "https://openrouter.example/api/v1/key"
	openRouterCreditsURL = "https://openrouter.example/api/v1/credits"
	var mu sync.Mutex
	seen := map[string]string{}
	quotaOpenRouterHTTPDo = func(req *http.Request) (int, []byte, error) {
		mu.Lock()
		seen[req.URL.String()] = req.Header.Get("Authorization")
		mu.Unlock()
		switch req.URL.Path {
		case "/api/v1/key":
			return http.StatusOK, []byte(`{"data":{
				"label":"work key",
				"limit":100,
				"limit_remaining":74.5,
				"limit_reset":"monthly",
				"usage":25.5,
				"usage_daily":1.25,
				"usage_weekly":5.5,
				"usage_monthly":12.5,
				"is_free_tier":false
			}}`), nil
		case "/api/v1/credits":
			return http.StatusOK, []byte(`{"data":{"total_credits":100.5,"total_usage":25.75}}`), nil
		default:
			return http.StatusNotFound, nil, nil
		}
	}

	q := fetchOpenRouterQuota("openrouter", nil, now)
	assertEq(t, q.Status, "ok")
	assertEq(t, q.Error, "")
	assertEq(t, q.Account, "work key")
	assertEq(t, seen[openRouterKeyEndpoint], "Bearer sk-or-test-secret")
	assertEq(t, seen[openRouterCreditsURL], "Bearer sk-or-test-secret")
	if len(q.Windows) != 2 {
		t.Fatalf("windows = %+v, want monthly key limit and credits", q.Windows)
	}
	keyWin, creditsWin := q.Windows[0], q.Windows[1]
	assertEq(t, keyWin.Name, "monthly")
	assertEq(t, keyWin.Remaining, 74.5)
	assertEq(t, keyWin.Used, 25.5)
	assertEq(t, keyWin.WindowSec, int64(30*86400))
	if keyWin.ResetsAt <= now {
		t.Fatalf("monthly reset = %d, want after %d", keyWin.ResetsAt, now)
	}
	if keyWin.RemainingUSD == nil || *keyWin.RemainingUSD != 74.5 || keyWin.LimitUSD == nil || *keyWin.LimitUSD != 100 {
		t.Fatalf("key limit dollar fields = %+v", keyWin)
	}
	assertEq(t, creditsWin.Name, "credits")
	assertEq(t, creditsWin.Remaining, 74.4)
	assertEq(t, creditsWin.Used, 25.6)
	if creditsWin.RemainingUSD == nil || *creditsWin.RemainingUSD != 74.75 || creditsWin.LimitUSD == nil || *creditsWin.LimitUSD != 100.5 || creditsWin.UsedUSD == nil || *creditsWin.UsedUSD != 25.75 {
		t.Fatalf("credits dollar fields = %+v", creditsWin)
	}
	if q.Payable == nil || !q.Payable.Enabled || q.Payable.LimitUSD == nil || *q.Payable.LimitUSD != 100.5 ||
		q.Payable.ReserveUSD == nil || *q.Payable.ReserveUSD != 74.75 || q.Payable.UsedUSD != 25.75 {
		t.Fatalf("unexpected payable: %+v", q.Payable)
	}
	if !strings.Contains(q.Payable.Summary, "$25.75 used / $100.50 credits ($74.75 left)") ||
		!strings.Contains(q.Payable.Summary, "key limit") {
		t.Fatalf("unexpected payable summary: %q", q.Payable.Summary)
	}
	if !strings.Contains(q.Note, "today $1.25") || !strings.Contains(q.Note, "7d $5.50") || !strings.Contains(q.Note, "30d $12.50") {
		t.Fatalf("unexpected note: %q", q.Note)
	}
	raw, _ := json.Marshal(q)
	if strings.Contains(string(raw), "sk-or-test-secret") {
		t.Fatalf("secret token leaked into quota JSON: %s", raw)
	}

	// Credits-only shape (no key limit) still reports wallet remaining and usage.
	q2 := AccountQuota{Name: "openrouter", Provider: "openrouter", FetchedAt: now}
	ok := parseOpenRouterQuotaJSON(
		[]byte(`{"data":{"usage_daily":2.5,"usage_weekly":7.5,"usage_monthly":20.0}}`),
		[]byte(`{"data":{"total_credits":200,"total_usage":50}}`),
		&q2, now,
	)
	if !ok || len(q2.Windows) != 1 || q2.Windows[0].Name != "credits" || q2.Windows[0].Remaining != 75.0 {
		t.Fatalf("credits-only parse: ok=%v q=%+v", ok, q2)
	}
	assertEq(t, q2.Status, "")
	classifyQuota(&q2)
	assertEq(t, q2.Status, "ok")
}

func TestOpenRouterQuotaCredentialDiscovery(t *testing.T) {
	savedKey, savedCredits, savedDo := openRouterKeyEndpoint, openRouterCreditsURL, quotaOpenRouterHTTPDo
	t.Cleanup(func() {
		openRouterKeyEndpoint, openRouterCreditsURL, quotaOpenRouterHTTPDo = savedKey, savedCredits, savedDo
	})
	openRouterKeyEndpoint = "https://openrouter.example/api/v1/key"
	openRouterCreditsURL = "https://openrouter.example/api/v1/credits"

	runWithAuth := func(t *testing.T, wantAuth string) {
		t.Helper()
		var mu sync.Mutex
		var seenAuth string
		quotaOpenRouterHTTPDo = func(req *http.Request) (int, []byte, error) {
			mu.Lock()
			seenAuth = req.Header.Get("Authorization")
			mu.Unlock()
			switch req.URL.Path {
			case "/api/v1/key":
				return http.StatusOK, []byte(`{"data":{"usage_daily":0.5}}`), nil
			case "/api/v1/credits":
				return http.StatusOK, []byte(`{"data":{"total_credits":10,"total_usage":2}}`), nil
			}
			return http.StatusNotFound, nil, nil
		}
		q := fetchOpenRouterQuota("openrouter", nil, 1797511428)
		assertEq(t, q.Error, "")
		assertEq(t, seenAuth, wantAuth)
	}

	t.Run("environment wins over local files", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		t.Setenv("XDG_DATA_HOME", "")
		t.Setenv("OPENROUTER_API_KEY", "sk-or-env")
		writeOpenRouterTestFile(t, filepath.Join(home, ".pi", "agent", "auth.json"),
			`{"openrouter":{"type":"api_key","key":"sk-or-pi"}}`)
		runWithAuth(t, "Bearer sk-or-env")
	})

	t.Run("pi auth json", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		t.Setenv("XDG_DATA_HOME", "")
		t.Setenv("OPENROUTER_API_KEY", "")
		writeOpenRouterTestFile(t, filepath.Join(home, ".pi", "agent", "auth.json"),
			`{"openrouter":{"type":"api_key","key":"sk-or-pi"}}`)
		runWithAuth(t, "Bearer sk-or-pi")
	})

	t.Run("opencode auth json", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		t.Setenv("XDG_DATA_HOME", "")
		t.Setenv("OPENROUTER_API_KEY", "")
		writeOpenRouterTestFile(t, filepath.Join(home, ".local", "share", "opencode", "auth.json"),
			`{"openrouter":{"type":"api_key","key":"sk-or-opencode"}}`)
		runWithAuth(t, "Bearer sk-or-opencode")
	})

	t.Run("opencode credential db", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		t.Setenv("XDG_DATA_HOME", "")
		t.Setenv("OPENROUTER_API_KEY", "")
		dbPath := filepath.Join(home, ".local", "share", "opencode", "opencode.db")
		writeOpenRouterTestFile(t, dbPath, "fake-db")
		savedSQL := sqlite3RunFn
		t.Cleanup(func() { sqlite3RunFn = savedSQL })
		sqlite3RunFn = func(gotDB, sql string) ([]byte, error) {
			if gotDB != dbPath || !strings.Contains(sql, "credential") || !strings.Contains(sql, "'openrouter'") {
				return nil, os.ErrNotExist
			}
			return []byte(`{"type":"api_key","key":"sk-or-db"}` + "\x1e"), nil
		}
		runWithAuth(t, "Bearer sk-or-db")
	})

	t.Run("config dir override and missing credential", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		t.Setenv("XDG_DATA_HOME", "")
		t.Setenv("OPENROUTER_API_KEY", "")
		// A key under HOME is ignored when config_dir selects another account.
		writeOpenRouterTestFile(t, filepath.Join(home, ".pi", "agent", "auth.json"),
			`{"openrouter":{"type":"api_key","key":"sk-or-home"}}`)
		cfgDir := t.TempDir()
		writeOpenRouterTestFile(t, filepath.Join(cfgDir, "auth.json"),
			`{"openrouter":{"type":"api_key","key":"sk-or-custom"}}`)
		var seenMu sync.Mutex
		var seenAuth string
		quotaOpenRouterHTTPDo = func(req *http.Request) (int, []byte, error) {
			seenMu.Lock()
			seenAuth = req.Header.Get("Authorization")
			seenMu.Unlock()
			switch req.URL.Path {
			case "/api/v1/key":
				return http.StatusOK, []byte(`{"data":{"usage_daily":0.5}}`), nil
			case "/api/v1/credits":
				return http.StatusOK, []byte(`{"data":{"total_credits":10,"total_usage":2}}`), nil
			}
			return http.StatusNotFound, nil, nil
		}
		q := fetchOpenRouterQuota("openrouter", &QuotaAccountConfig{ConfigDir: cfgDir}, 1797511428)
		assertEq(t, q.Error, "")
		assertEq(t, seenAuth, "Bearer sk-or-custom")

		emptyHome := t.TempDir()
		t.Setenv("HOME", emptyHome)
		t.Setenv("USERPROFILE", emptyHome)
		q2 := fetchOpenRouterQuota("openrouter", nil, 1797511428)
		if !strings.Contains(q2.Error, "not signed in to OpenRouter") {
			t.Fatalf("expected missing credential error, got %q", q2.Error)
		}
		assertEq(t, q2.Status, "unavailable")
	})
}

func TestOpenRouterQuotaHTTPErrors(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("OPENROUTER_API_KEY", "sk-or-test")

	savedKey, savedCredits, savedDo := openRouterKeyEndpoint, openRouterCreditsURL, quotaOpenRouterHTTPDo
	t.Cleanup(func() {
		openRouterKeyEndpoint, openRouterCreditsURL, quotaOpenRouterHTTPDo = savedKey, savedCredits, savedDo
	})
	openRouterKeyEndpoint = "https://openrouter.example/api/v1/key"
	openRouterCreditsURL = "https://openrouter.example/api/v1/credits"

	t.Run("key rejected even if credits succeeds", func(t *testing.T) {
		quotaOpenRouterHTTPDo = func(req *http.Request) (int, []byte, error) {
			if req.URL.Path == "/api/v1/key" {
				return http.StatusUnauthorized, []byte(`{"error":{"message":"rejected"}}`), nil
			}
			return http.StatusOK, []byte(`{"data":{"total_credits":10,"total_usage":2}}`), nil
		}
		q := fetchOpenRouterQuota("openrouter", nil, 1797511428)
		assertEq(t, q.Status, "unavailable")
		if !strings.Contains(q.Error, "rejected") && !strings.Contains(q.Error, "401") {
			t.Fatalf("unexpected error: %q", q.Error)
		}
	})

	t.Run("credits forbidden but key limit still usable", func(t *testing.T) {
		quotaOpenRouterHTTPDo = func(req *http.Request) (int, []byte, error) {
			if req.URL.Path == "/api/v1/key" {
				return http.StatusOK, []byte(`{"data":{"limit":50,"limit_remaining":25,"limit_reset":"daily","usage":25}}`), nil
			}
			return http.StatusForbidden, []byte(`{"error":{"message":"management key required"}}`), nil
		}
		q := fetchOpenRouterQuota("openrouter", nil, 1797511428)
		assertEq(t, q.Error, "")
		if len(q.Windows) != 1 || q.Windows[0].Name != "daily" || q.Windows[0].Remaining != 50.0 {
			t.Fatalf("windows = %+v, want daily 50%% remaining", q.Windows)
		}
		if q.Payable == nil || q.Payable.Summary == "" || !strings.Contains(q.Payable.Summary, "$25.00 used / $50.00 key limit") {
			t.Fatalf("unexpected payable: %+v", q.Payable)
		}
	})

	t.Run("both endpoints fail", func(t *testing.T) {
		quotaOpenRouterHTTPDo = func(req *http.Request) (int, []byte, error) {
			return http.StatusInternalServerError, nil, nil
		}
		q := fetchOpenRouterQuota("openrouter", nil, 1797511428)
		assertEq(t, q.Status, "unavailable")
		if !strings.Contains(q.Error, "openrouter usage failed") {
			t.Fatalf("unexpected error: %q", q.Error)
		}
	})
}

func TestOpenRouterAccountIdentityAndFleetMerge(t *testing.T) {
	t.Parallel()
	if got := openRouterAccountIdentity("work key", "sk-or-secret"); got != "work key" {
		t.Fatalf("human label identity = %q", got)
	}
	a := openRouterAccountIdentity("sk-or-v1-400...e61", "sk-or-secret-key")
	b := openRouterAccountIdentity("sk-or-v1-400...e61", "sk-or-secret-key")
	c := openRouterAccountIdentity("sk-or-v1-999...f22", "sk-or-other-key")
	if a == "" || a != b || a == c || strings.Contains(a, "secret") {
		t.Fatalf("unexpected key fingerprints: %q %q %q", a, b, c)
	}

	now := int64(1797511428)
	rem1, lim1, rem2, lim2 := 92.0, 100.0, 91.5, 100.0
	mk := func(fetched int64, rem *float64, lim *float64, src string) AccountQuota {
		return AccountQuota{
			Name: "openrouter", Provider: "openrouter", Account: a, Status: "ok", Source: src, FetchedAt: fetched,
			Windows: []QuotaWindow{
				{Name: "key limit", Remaining: 92.0, Used: 8.0, RemainingUSD: rem, LimitUSD: lim, UsedUSD: &rem1},
				{Name: "credits", Remaining: 69.0, Used: 31.0, RemainingUSD: &rem2, LimitUSD: &lim2},
			},
		}
	}
	merged := MergeFleetQuotas([]fleetHostQuotas{
		{host: "macbook", local: true, quotas: []AccountQuota{mk(now-10, &rem1, &lim1, "live")}},
		{host: "lin-omarchy", quotas: []AccountQuota{mk(now-5, &rem2, &lim2, "live")}},
		{host: "lin-big-omarchy", quotas: []AccountQuota{mk(now, &rem1, &lim1, "live")}},
	})
	if len(merged) != 1 {
		t.Fatalf("same OpenRouter account across hosts merged to %d rows: %+v", len(merged), merged)
	}
	if merged[0].Account != a || merged[0].FetchedAt != now {
		t.Fatalf("merged winner = %+v", merged[0])
	}
	// A different key/account stays separate.
	other := mk(now, &rem1, &lim1, "live")
	other.Account = c
	two := MergeFleetQuotas([]fleetHostQuotas{
		{host: "macbook", local: true, quotas: []AccountQuota{mk(now, &rem1, &lim1, "live")}},
		{host: "peer", quotas: []AccountQuota{other}},
	})
	if len(two) != 2 {
		t.Fatalf("distinct OpenRouter keys should remain 2 rows, got %+v", two)
	}
}

func TestOpenRouterQuotaKeyFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("OPENROUTER_API_KEY", "")
	keyPath := filepath.Join(dir, ".config", "agent-coord", "openrouter.key")
	writeOpenRouterTestFile(t, keyPath, "OPENROUTER_API_KEY='sk-or-from-file'\n")
	savedKey, savedCredits, savedDo := openRouterKeyEndpoint, openRouterCreditsURL, quotaOpenRouterHTTPDo
	t.Cleanup(func() {
		openRouterKeyEndpoint, openRouterCreditsURL, quotaOpenRouterHTTPDo = savedKey, savedCredits, savedDo
	})
	openRouterKeyEndpoint = "https://openrouter.example/api/v1/key"
	openRouterCreditsURL = "https://openrouter.example/api/v1/credits"
	var seenMu sync.Mutex
	var seenAuth string
	quotaOpenRouterHTTPDo = func(req *http.Request) (int, []byte, error) {
		seenMu.Lock()
		seenAuth = req.Header.Get("Authorization")
		seenMu.Unlock()
		if req.URL.Path == "/api/v1/key" {
			return http.StatusOK, []byte(`{"data":{"usage_daily":1.0}}`), nil
		}
		return http.StatusOK, []byte(`{"data":{"total_credits":20,"total_usage":5}}`), nil
	}
	q := fetchOpenRouterQuota("openrouter", &QuotaAccountConfig{KeyFile: keyPath}, 1797511428)
	assertEq(t, q.Error, "")
	seenMu.Lock()
	gotAuth := seenAuth
	seenMu.Unlock()
	assertEq(t, gotAuth, "Bearer sk-or-from-file")
	if len(q.Windows) != 1 || q.Windows[0].Name != "credits" {
		t.Fatalf("windows = %+v, want credits window", q.Windows)
	}
	// A configured but missing key_file fails clearly instead of falling back silently.
	missing := fetchOpenRouterQuota("openrouter", &QuotaAccountConfig{KeyFile: filepath.Join(dir, "missing.key")}, 1797511428)
	if !strings.Contains(missing.Error, "key_file") {
		t.Fatalf("missing key_file error = %q", missing.Error)
	}
	cfgPath := filepath.Join(dir, "config.toml")
	writeOpenRouterTestFile(t, cfgPath, "[quota.accounts.openrouter]\nprovider = \"openrouter\"\nkey_file = "+strconv.Quote(keyPath)+"\n")
	cfg := loadConfig(cfgPath)
	if len(cfg.Errors) > 0 || cfg.Quota.Accounts["openrouter"] == nil || cfg.Quota.Accounts["openrouter"].KeyFile != keyPath {
		t.Fatalf("key_file config not loaded: errors=%v accounts=%+v", cfg.Errors, cfg.Quota.Accounts)
	}
}

func TestOpenRouterQuotaConfigValidation(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	path := filepath.Join(dir, "config.toml")
	writeOpenRouterTestFile(t, path, `
[quota.accounts.openrouter-work]
provider = "openrouter"
`)
	cfg := loadConfig(path)
	if len(cfg.Errors) > 0 {
		t.Fatalf("unexpected config errors: %v", cfg.Errors)
	}
	if cfg.Quota.Accounts["openrouter-work"] == nil || cfg.Quota.Accounts["openrouter-work"].Provider != "openrouter" {
		t.Fatalf("openrouter account not loaded: %+v", cfg.Quota.Accounts)
	}
	targets := resolveQuotaTargets(cfg, "openrouter")
	if len(targets) != 1 || targets[0].provider != "openrouter" {
		t.Fatalf("openrouter filter targets = %+v, want configured openrouter account", targets)
	}
}

func TestOpenRouterIdentityCreditsFallbackPrecedenceAndMerge(t *testing.T) {
	// Empty label still yields a deterministic key-<12hex> fingerprint.
	fp1 := openRouterAccountIdentity("", "sk-or-secret")
	fp2 := openRouterAccountIdentity("   ", "sk-or-secret")
	if !strings.HasPrefix(fp1, "key-") || len(fp1) != len("key-")+12 || fp1 != fp2 || strings.Contains(fp1, "secret") {
		t.Fatalf("empty-label identity = %q / %q", fp1, fp2)
	}

	savedKey, savedCredits, savedDo := openRouterKeyEndpoint, openRouterCreditsURL, quotaOpenRouterHTTPDo
	t.Cleanup(func() {
		openRouterKeyEndpoint, openRouterCreditsURL, quotaOpenRouterHTTPDo = savedKey, savedCredits, savedDo
	})
	openRouterKeyEndpoint = "https://openrouter.example/api/v1/key"
	openRouterCreditsURL = "https://openrouter.example/api/v1/credits"

	now := int64(1797511428)

	// /key returns 500 while /credits succeeds: credits window + deterministic Account.
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("OPENROUTER_API_KEY", "sk-or-secret")
	quotaOpenRouterHTTPDo = func(req *http.Request) (int, []byte, error) {
		if req.URL.Path == "/api/v1/key" {
			return http.StatusInternalServerError, nil, nil
		}
		return http.StatusOK, []byte(`{"data":{"total_credits":40,"total_usage":10}}`), nil
	}
	q := fetchOpenRouterQuota("openrouter", nil, now)
	assertEq(t, q.Error, "")
	assertEq(t, q.Account, fp1)
	if len(q.Windows) != 1 || q.Windows[0].Name != "credits" || q.Windows[0].Remaining != 75.0 {
		t.Fatalf("credits-only fallback windows = %+v", q.Windows)
	}

	// /key omits label: still produces key-<12hex>.
	quotaOpenRouterHTTPDo = func(req *http.Request) (int, []byte, error) {
		if req.URL.Path == "/api/v1/key" {
			return http.StatusOK, []byte(`{"data":{"usage_daily":1.5}}`), nil
		}
		return http.StatusOK, []byte(`{"data":{"total_credits":40,"total_usage":10}}`), nil
	}
	qNoLabel := fetchOpenRouterQuota("openrouter", nil, now)
	assertEq(t, qNoLabel.Account, fp1)

	// Explicit key_file and config_dir override ambient OPENROUTER_API_KEY.
	keyPath := filepath.Join(dir, "custom.key")
	writeOpenRouterTestFile(t, keyPath, "sk-or-from-keyfile\n")
	cfgDir := filepath.Join(dir, "custom-cfg")
	writeOpenRouterTestFile(t, filepath.Join(cfgDir, "auth.json"), `{"openrouter":{"type":"api_key","key":"sk-or-from-cfgdir"}}`)
	var seenMu sync.Mutex
	var seenAuth string
	quotaOpenRouterHTTPDo = func(req *http.Request) (int, []byte, error) {
		seenMu.Lock()
		seenAuth = req.Header.Get("Authorization")
		seenMu.Unlock()
		if req.URL.Path == "/api/v1/key" {
			return http.StatusOK, []byte(`{"data":{"usage_daily":0.1}}`), nil
		}
		return http.StatusOK, []byte(`{"data":{"total_credits":10,"total_usage":1}}`), nil
	}
	_ = fetchOpenRouterQuota("openrouter-file", &QuotaAccountConfig{Provider: "openrouter", KeyFile: keyPath}, now)
	seenMu.Lock()
	gotAuth1 := seenAuth
	seenMu.Unlock()
	assertEq(t, gotAuth1, "Bearer sk-or-from-keyfile")
	_ = fetchOpenRouterQuota("openrouter-dir", &QuotaAccountConfig{Provider: "openrouter", ConfigDir: cfgDir}, now)
	seenMu.Lock()
	gotAuth2 := seenAuth
	seenMu.Unlock()
	assertEq(t, gotAuth2, "Bearer sk-or-from-cfgdir")

	// localQuotaIdentity for openrouter returns key-<12hex>, and preserves cached human labels.
	tgt := quotaTarget{name: "openrouter-file", provider: "openrouter", cfg: &QuotaAccountConfig{Provider: "openrouter", KeyFile: keyPath}}
	acct, _ := localQuotaIdentity(tgt, nil, nil)
	assertEq(t, acct, openRouterAccountIdentity("", "sk-or-from-keyfile"))
	cachedHuman := &AccountQuota{Name: "openrouter-file", Provider: "openrouter", Account: "work key", Source: "live"}
	acct2, _ := localQuotaIdentity(tgt, cachedHuman, nil)
	assertEq(t, acct2, "work key")

	// MergeFleetQuotas deduplicates unnamed/legacy OpenRouter snapshot against named snapshot
	// when LimitUSD / Payable.LimitUSD match, while keeping distinct-limit accounts separate.
	lim100, rem90 := 100.0, 90.0
	lim200, rem150 := 200.0, 150.0
	named := AccountQuota{
		Name: "openrouter", Provider: "openrouter", Account: fp1, Status: "ok", Source: "live", FetchedAt: now,
		Windows: []QuotaWindow{{Name: "credits", Remaining: 90, Used: 10, RemainingUSD: &rem90, LimitUSD: &lim100}},
		Payable: &QuotaPayable{Enabled: true, Currency: "USD", Mode: "credits", LimitUSD: &lim100, ReserveUSD: &rem90},
	}
	unnamedSame := AccountQuota{
		Name: "openrouter", Provider: "openrouter", Account: "", Status: "ok", Source: "live", FetchedAt: now - 30,
		Windows: []QuotaWindow{{Name: "credits", Remaining: 90, Used: 10, RemainingUSD: &rem90, LimitUSD: &lim100}},
		Payable: &QuotaPayable{Enabled: true, Currency: "USD", Mode: "credits", LimitUSD: &lim100, ReserveUSD: &rem90},
	}
	unnamedDiff := AccountQuota{
		Name: "openrouter", Provider: "openrouter", Account: "", Status: "ok", Source: "live", FetchedAt: now - 10,
		Windows: []QuotaWindow{{Name: "credits", Remaining: 75, Used: 25, RemainingUSD: &rem150, LimitUSD: &lim200}},
		Payable: &QuotaPayable{Enabled: true, Currency: "USD", Mode: "credits", LimitUSD: &lim200, ReserveUSD: &rem150},
	}
	merged := MergeFleetQuotas([]fleetHostQuotas{
		{host: "macbook", local: true, quotas: []AccountQuota{named}},
		{host: "lin-omarchy", quotas: []AccountQuota{unnamedSame}},
	})
	if len(merged) != 1 || merged[0].Account != fp1 {
		t.Fatalf("unnamed matching-limit OpenRouter should merge with named winner, got %+v", merged)
	}
	keptSeparate := MergeFleetQuotas([]fleetHostQuotas{
		{host: "macbook", local: true, quotas: []AccountQuota{named}},
		{host: "lin-omarchy", quotas: []AccountQuota{unnamedDiff}},
	})
	if len(keptSeparate) != 2 {
		t.Fatalf("distinct-limit OpenRouter accounts should stay separate, got %+v", keptSeparate)
	}
}

func TestOpenRouterDSHEnvDiscovery(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("OPENROUTER_API_KEY", "")
	t.Setenv("DSH_HOME", "")

	// When Pi/OpenCode credentials are absent, falls back to ~/.dsh/.env.
	writeOpenRouterTestFile(t, filepath.Join(home, ".dsh", ".env"),
		"# comment\nUNRELATED_TOKEN=secret-other\nOPENROUTER_API_KEY=\"sk-or-dsh-home\"\n")
	creds, err := discoverOpenRouterCredentials(nil)
	if err != nil {
		t.Fatalf("discoverOpenRouterCredentials failed: %v", err)
	}
	if len(creds) != 1 || creds[0].Token != "sk-or-dsh-home" || creds[0].Origin != "dsh-env" {
		t.Fatalf("unexpected credentials from ~/.dsh/.env: %+v", creds)
	}

	// Custom DSH_HOME/.env is picked up too.
	customDSH := filepath.Join(home, "custom-dsh")
	t.Setenv("DSH_HOME", customDSH)
	writeOpenRouterTestFile(t, filepath.Join(customDSH, ".env"),
		"export OPENROUTER_API_KEY='sk-or-dsh-custom'\n")
	creds2, err := discoverOpenRouterCredentials(nil)
	if err != nil {
		t.Fatalf("discoverOpenRouterCredentials with DSH_HOME failed: %v", err)
	}
	if len(creds2) < 1 || creds2[0].Token != "sk-or-dsh-custom" {
		t.Fatalf("expected DSH_HOME/.env first, got %+v", creds2)
	}
}

func TestOpenRouterKeyTransportErrorAndCredAccountFallback(t *testing.T) {
	savedKey, savedCredits, savedDo := openRouterKeyEndpoint, openRouterCreditsURL, quotaOpenRouterHTTPDo
	t.Cleanup(func() {
		openRouterKeyEndpoint, openRouterCreditsURL, quotaOpenRouterHTTPDo = savedKey, savedCredits, savedDo
	})
	openRouterKeyEndpoint = "https://openrouter.example/api/v1/key"
	openRouterCreditsURL = "https://openrouter.example/api/v1/credits"

	// 1. /key transport error while /credits succeeds must not log "HTTP 0",
	// and must fall back to cred.Account when /key provided no label.
	quotaOpenRouterHTTPDo = func(req *http.Request) (int, []byte, error) {
		if req.URL.Path == "/api/v1/key" {
			return 0, nil, errors.New("dial tcp timeout")
		}
		return http.StatusOK, []byte(`{"data":{"total_credits":50,"total_usage":10}}`), nil
	}
	cred := openRouterCredential{Token: "sk-or-secret-token", Account: "alice@example.com"}
	q, retryNext := fetchOpenRouterCredential(cred, "openrouter", 1797511428)
	assertEq(t, retryNext, false)
	assertEq(t, q.Error, "")
	assertEq(t, q.Account, "alice@example.com")
	if strings.Contains(q.Note, "HTTP 0") || !strings.Contains(q.Note, "dial tcp timeout") {
		t.Fatalf("unexpected note for /key transport error: %q", q.Note)
	}

	// 2. Masked sk-or- label from /key must still fall back to cred.Account.
	quotaOpenRouterHTTPDo = func(req *http.Request) (int, []byte, error) {
		if req.URL.Path == "/api/v1/key" {
			return http.StatusOK, []byte(`{"data":{"label":"sk-or-v1-abcd...1234","usage_daily":1.2}}`), nil
		}
		return http.StatusOK, []byte(`{"data":{"total_credits":50,"total_usage":10}}`), nil
	}
	qMasked, retryNextMasked := fetchOpenRouterCredential(cred, "openrouter", 1797511428)
	assertEq(t, retryNextMasked, false)
	assertEq(t, qMasked.Account, "alice@example.com")
}
