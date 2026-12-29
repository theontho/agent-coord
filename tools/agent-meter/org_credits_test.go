package meter

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func setTestHome(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, ".config"))
	t.Setenv("AGENT_COORD_CONFIG", filepath.Join(dir, ".config", "agent-coord", "config.toml"))
	// Clear ambient API keys so tests are fully deterministic.
	for _, k := range []string{
		"ANTHROPIC_ADMIN_API_KEY",
		"OPENAI_ADMIN_KEY",
		"OPENAI_ORGANIZATION_ID",
		"OPENAI_PROJECT_ID",
		"GEMINI_API_KEY",
		"GOOGLE_CLOUD_PROJECT",
		"GCLOUD_PROJECT",
		"GOOGLE_CLOUD_QUOTA_PROJECT",
		"CLAUDE_CODE_OAUTH_TOKEN",
	} {
		t.Setenv(k, "")
	}
}

func TestOrgCreditConfigParsingAndSecretRejection(t *testing.T) {
	dir := t.TempDir()
	setTestHome(t, dir)

	// Missing config file yields clean empty config without errors.
	empty := loadOrgCreditConfig(filepath.Join(dir, "does-not-exist.toml"))
	assertEq(t, len(empty.Errors), 0)
	assertEq(t, len(empty.Accounts), 0)
	assertEq(t, len(empty.Credits), 0)

	cfgPath := filepath.Join(dir, "config.toml")
	secretLiteral := "sk-ant-api03-SUPERSECRET-NEVER-ECHO-99999"
	toml := `
[org]
cache_ttl = 600
period_days = 14

[org.accounts.work_gh]
provider = "copilot"
org = "acme-corp"
gh_host = "github.acme.internal"
credits_limit = 50000
note = "Enterprise pool"

[org.credits.claude_grant]
provider = "anthropic"
org = "Acme AI"
api_key_env = "ACME_ANTHROPIC_ADMIN_KEY"
grant_usd = 500
expires_at = "2027-03-31"
note = "Startup credits"

[org.credits.gcp_promo]
provider = "google"
org = "acme-gcp-prod"
grant_usd = 1000.50
expires_at = "2027-06-30T23:59:59Z"

[org.credits.bad_secret]
provider = "openai"
api_key = "` + secretLiteral + `"
api_key_env = "` + secretLiteral + `"
`
	if err := os.WriteFile(cfgPath, []byte(toml), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg := loadOrgCreditConfig(cfgPath)
	assertEq(t, cfg.CacheTTL, 600.0)
	assertEq(t, cfg.PeriodDays, 14)

	ghAcc := cfg.Accounts["work_gh"]
	if ghAcc == nil {
		t.Fatalf("expected work_gh account")
	}
	assertEq(t, ghAcc.Provider, "copilot")
	assertEq(t, ghAcc.Org, "acme-corp")
	assertEq(t, ghAcc.GHHost, "github.acme.internal")
	assertEq(t, ghAcc.CreditsLimit, 50000.0)
	assertEq(t, ghAcc.Note, "Enterprise pool")

	clGrant := cfg.Credits["claude_grant"]
	if clGrant == nil {
		t.Fatalf("expected claude_grant credit")
	}
	assertEq(t, clGrant.Provider, "claude")
	assertEq(t, clGrant.APIKeyEnv, "ACME_ANTHROPIC_ADMIN_KEY")
	assertEq(t, clGrant.GrantUSD, 500.0)
	assertEq(t, clGrant.ExpiresAtUnix, time.Date(2027, 3, 31, 0, 0, 0, 0, time.UTC).Unix())

	gcp := cfg.Credits["gcp_promo"]
	if gcp == nil {
		t.Fatalf("expected gcp_promo credit")
	}
	assertEq(t, gcp.Provider, "google")
	assertEq(t, gcp.GrantUSD, 1000.50)
	assertEq(t, gcp.ExpiresAtUnix, time.Date(2027, 6, 30, 23, 59, 59, 0, time.UTC).Unix())

	bad := cfg.Credits["bad_secret"]
	if bad == nil {
		t.Fatalf("expected bad_secret entry with rejected secret fields")
	}
	assertEq(t, bad.APIKeyEnv, "")
	if len(cfg.Errors) < 2 {
		t.Fatalf("expected at least 2 errors rejecting plaintext secrets, got %v", cfg.Errors)
	}
	joinedErr := strings.Join(cfg.Errors, "\n")
	if strings.Contains(joinedErr, secretLiteral) {
		t.Fatalf("config errors leaked plaintext secret: %s", joinedErr)
	}
}

func TestOrgCreditCopilotEnterpriseAndBillingAndLocalRollup(t *testing.T) {
	dir := t.TempDir()
	setTestHome(t, dir)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).Unix()

	// Case 1: Copilot Enterprise token-based seat (848,166 AIC = $8,481.66),
	// org billing 404 (graceful), user billing only has Actions/Sandbox (ignored),
	// plus local log comparison note.
	setConst(t, &orgCreditsRunCmd, func(timeout time.Duration, env []string, name string, args ...string) (string, error) {
		if name != "gh" {
			return "", errors.New("unexpected cmd: " + name)
		}
		ep := args[len(args)-1]
		switch ep {
		case "/copilot_internal/user":
			return `{"login":"theontho","copilot_plan":"enterprise","token_based_billing":true,"quota_reset_date_utc":"2027-01-01T00:00:00.000Z","organization_login_list":["github","microsoft"],"quota_snapshots":{"premium_interactions":{"credits_used":848166,"entitlement":0,"overage_permitted":true,"unlimited":true,"token_based_billing":true},"chat":{"credits_used":0,"unlimited":true}}}`, nil
		case "/users/theontho/settings/billing/usage":
			return `{"usageItems":[{"date":"2026-12-10T00:00:00Z","product":"actions","sku":"Actions Linux","quantity":100,"grossAmount":0.6,"netAmount":0}]}`, nil
		default:
			return "", errors.New("HTTP 404")
		}
	})

	acc := probeCopilotOrgCredits("copilot", nil, map[string]float64{"copilot": 12.34, "vscode-copilot": 7.66}, 30, now)
	assertEq(t, acc.Status, "ok")
	assertEq(t, acc.Account, "theontho")
	assertEq(t, acc.Plan, "enterprise")
	assertEq(t, acc.Org, "github, microsoft")
	assertEq(t, acc.CreditsUnit, "AIC")
	assertEq(t, acc.USDPerCredit, 0.01)
	assertEq(t, acc.CreditsUsed, 848166.0)
	assertEq(t, acc.UsedUSD, 8481.66)
	assertEq(t, acc.OverageEnabled, true)
	assertEq(t, acc.CreditExpiresAt, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC).Unix())
	if !strings.Contains(acc.Note, "$20.00 (~2000 AIC)") {
		t.Fatalf("expected local rollup comparison note, got %q", acc.Note)
	}

	// Case 2: Fixed-entitlement seat (300 entitlement, 120 remaining, 25 overage).
	setConst(t, &orgCreditsRunCmd, func(timeout time.Duration, env []string, name string, args ...string) (string, error) {
		ep := args[len(args)-1]
		if ep == "/copilot_internal/user" {
			return `{"login":"dev1","copilot_plan":"individual","quota_reset_date":"2027-01-01","quota_snapshots":{"premium_interactions":{"entitlement":300,"remaining":120,"overage_count":25,"overage_entitlement":500,"overage_permitted":true}}}`, nil
		}
		return "", errors.New("HTTP 403")
	})
	accFixed := probeCopilotOrgCredits("copilot", nil, nil, 30, now)
	assertEq(t, accFixed.Status, "ok")
	assertEq(t, accFixed.CreditsLimit, 300.0)
	assertEq(t, accFixed.CreditsUsed, 205.0)
	assertEq(t, accFixed.CreditsRemaining, 120.0)
	assertEq(t, accFixed.GrantUSD, 3.00)
	assertEq(t, accFixed.UsedUSD, 2.05)
	assertEq(t, accFixed.RemainingUSD, 1.20)
	assertEq(t, accFixed.OverageUsedUSD, 0.25)
	assertEq(t, accFixed.OverageLimitUSD, 5.00)

	// Case 3: Org billing API + org Copilot seat breakdown succeeds.
	setConst(t, &orgCreditsRunCmd, func(timeout time.Duration, env []string, name string, args ...string) (string, error) {
		ep := args[len(args)-1]
		switch ep {
		case "/copilot_internal/user":
			return `{"login":"admin1","copilot_plan":"enterprise","quota_snapshots":{}}`, nil
		case "/orgs/acme/settings/billing/usage":
			return `{"usageItems":[{"date":"2026-12-12T00:00:00Z","product":"copilot","sku":"Copilot Premium Request","quantity":1500,"grossAmount":60.0,"netAmount":15.0},{"date":"2026-12-13T00:00:00Z","product":"copilot","sku":"Copilot Spark AI Credits","quantity":500,"grossAmount":5.0,"netAmount":5.0},{"date":"2026-12-13T00:00:00Z","product":"actions","sku":"Actions Linux","quantity":1000,"grossAmount":8.0,"netAmount":8.0}]}`, nil
		case "/orgs/acme/copilot/billing":
			return `{"plan_type":"enterprise","seat_breakdown":{"total":25,"active_this_cycle":19,"inactive_this_cycle":6}}`, nil
		default:
			return "", errors.New("HTTP 404")
		}
	})
	accOrg := probeCopilotOrgCredits("acme_copilot", &OrgCreditEntryConfig{Provider: "copilot", Org: "acme"}, nil, 30, now)
	assertEq(t, accOrg.Status, "ok")
	assertEq(t, accOrg.Source, "billing-api")
	assertEq(t, accOrg.Org, "acme")
	assertEq(t, accOrg.UsedUSD, 65.0)
	assertEq(t, accOrg.CreditsUsed, 6500.0)
	assertEq(t, accOrg.OverageUsedUSD, 20.0)
	assertEq(t, accOrg.ByModel["Copilot Premium Request"], 60.0)
	assertEq(t, accOrg.ByModel["Copilot Spark AI Credits"], 5.0)
	if !strings.Contains(accOrg.Note, "19/25 active") {
		t.Fatalf("expected active seat breakdown in note, got %q", accOrg.Note)
	}

	// Case 4: gh unavailable -> local log-derived Copilot AIC rollup fallback.
	setConst(t, &orgCreditsRunCmd, func(timeout time.Duration, env []string, name string, args ...string) (string, error) {
		return "", errors.New("gh not logged in")
	})
	usd, aic := CopilotLocalAICRollup(map[string]float64{"copilot": 14.25, "vscode-copilot": 5.75, "claude": 99.0})
	assertEq(t, usd, 20.0)
	assertEq(t, aic, 2000.0)
	accLocal := probeCopilotOrgCredits("copilot", &OrgCreditEntryConfig{Provider: "copilot", GrantUSD: 100}, map[string]float64{"copilot": 14.25, "vscode-copilot": 5.75}, 30, now)
	assertEq(t, accLocal.Status, "ok")
	assertEq(t, accLocal.Source, "local-log")
	assertEq(t, accLocal.UsedUSD, 20.0)
	assertEq(t, accLocal.CreditsUsed, 2000.0)
	assertEq(t, accLocal.RemainingUSD, 80.0)
	assertEq(t, accLocal.CreditsRemaining, 8000.0)
}

func TestOrgCreditClaudeAdminAPIAndOAuthAndGrants(t *testing.T) {
	dir := t.TempDir()
	setTestHome(t, dir)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).Unix()

	// Case 1: Anthropic Admin API with pagination + messages summary + grant deduction.
	adminSecret := "sk-ant-admin-SECRET-DO-NOT-LEAK"
	t.Setenv("ANTHROPIC_ADMIN_API_KEY", adminSecret)
	var seenHeaders []string
	setConst(t, &orgCreditsHTTPDo, func(req *http.Request) (int, []byte, error) {
		if req.Header.Get("x-api-key") != adminSecret {
			t.Errorf("missing x-api-key header")
		}
		if req.Header.Get("anthropic-version") != "2023-06-01" {
			t.Errorf("wrong anthropic-version: %s", req.Header.Get("anthropic-version"))
		}
		seenHeaders = append(seenHeaders, req.URL.Path+"?"+req.URL.Query().Get("page"))
		switch req.URL.Path {
		case "/v1/organizations/cost_report":
			if req.URL.Query().Get("page") == "" {
				return 200, []byte(`{"data":[{"starting_at":"2026-12-01T00:00:00Z","ending_at":"2026-12-02T00:00:00Z","results":[{"currency":"USD","amount":"12500.60","description":"Claude Opus 4.6 Input Tokens"}]}],"has_more":true,"next_page":"page2"}`), nil
			}
			return 200, []byte(`{"data":[{"starting_at":"2026-12-12T00:00:00Z","ending_at":"2026-12-13T00:00:00Z","results":[{"currency":"USD","amount":"5025","description":"Claude Sonnet 4.6 Output Tokens"}]}],"has_more":false}`), nil
		case "/v1/organizations/usage_report/messages":
			return 200, []byte(`{"data":[{"results":[{"model":"claude-opus-4-6","uncached_input_tokens":100000,"output_tokens":20000,"cache_read_input_tokens":500000,"cache_creation":{"ephemeral_5m_input_tokens":5000}}]}]}`), nil
		default:
			return 404, nil, nil
		}
	})
	accAdmin := probeClaudeOrgCredits("claude_org", &OrgCreditEntryConfig{
		Provider:      "claude",
		Org:           "Acme Corp",
		GrantUSD:      500,
		ExpiresAtUnix: time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC).Unix(),
	}, nil, 30, now)
	assertEq(t, accAdmin.Status, "ok")
	assertEq(t, accAdmin.Source, "admin-api")
	assertEq(t, accAdmin.UsedUSD, 175.26)
	assertEq(t, accAdmin.RemainingUSD, 324.74)
	assertEq(t, accAdmin.ByModel["Claude Opus 4.6 Input Tokens"], 125.01)
	assertEq(t, accAdmin.ByModel["Claude Sonnet 4.6 Output Tokens"], 50.25)
	if !strings.Contains(accAdmin.Note, "7d spend: $50.25") {
		t.Fatalf("expected 7d spend note, got %q", accAdmin.Note)
	}
	assertEq(t, len(seenHeaders), 3)

	// Case 2: No admin key -> Claude OAuth profile + usage (plan expiry, extra usage,
	// cloud credits iguana_necktie, cedar_ember reset credits without decoding grant IDs).
	t.Setenv("ANTHROPIC_ADMIN_API_KEY", "")
	oauthSecret := "sk-ant-oat01-SECRET-OAUTH-TOKEN"
	grantSecretID := "grant_redemption_secret_UUID_987654321"
	setConst(t, &orgCreditsClaudeToken, func(string) string { return oauthSecret })
	setConst(t, &orgCreditsRunCmd, func(timeout time.Duration, env []string, name string, args ...string) (string, error) {
		return `{"loggedIn":true,"email":"user@example.com","orgName":"Personal Org","planTier":"max_20x"}`, nil
	})
	setConst(t, &orgCreditsHTTPDo, func(req *http.Request) (int, []byte, error) {
		switch req.URL.Path {
		case "/api/oauth/profile":
			return 200, []byte(`{"account":{"email":"user@example.com"},"organization":{"name":"Personal Org","plan_display_name":"Max 20x","plan_ending_at":"2026-12-16","has_extra_usage_enabled":true}}`), nil
		case "/api/oauth/usage":
			return 200, []byte(`{
				"extra_usage":{"is_enabled":true,"monthly_limit":20000,"used_credits":3450,"currency":"USD","spend_limit_reached":false},
				"iguana_necktie":{"limit_dollars":100,"used_dollars":22.5,"remaining_dollars":77.5,"resets_at":"2026-12-31T00:00:00Z"},
				"cedar_ember":{"eligible":true,"grants":[
					{"id":"` + grantSecretID + `","resets_left":2,"starts_at":"2026-12-01T00:00:00Z","ends_at":"2026-12-20T00:00:00Z"},
					{"id":"expired_grant","resets_left":3,"starts_at":"2026-11-01T00:00:00Z","ends_at":"2026-12-01T00:00:00Z"},
					{"id":"future_grant","resets_left":1,"starts_at":"2026-12-25T00:00:00Z","ends_at":"2027-01-01T00:00:00Z"}
				]}
			}`), nil
		default:
			return 404, nil, nil
		}
	})
	accOAuth := probeClaudeOrgCredits("claude", nil, nil, 30, now)
	assertEq(t, accOAuth.Status, "ok")
	assertEq(t, accOAuth.Source, "oauth-api")
	assertEq(t, accOAuth.PlanExpiresAt, time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC).Unix())
	assertEq(t, accOAuth.OverageEnabled, true)
	assertEq(t, accOAuth.OverageUsedUSD, 34.50)
	assertEq(t, accOAuth.OverageLimitUSD, 200.0)
	assertEq(t, accOAuth.GrantUSD, 100.0)
	assertEq(t, accOAuth.UsedUSD, 22.5)
	assertEq(t, accOAuth.RemainingUSD, 77.5)
	assertEq(t, accOAuth.CreditExpiresAt, time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC).Unix())
	assertEq(t, accOAuth.ResetCreditsAvail, 2)
	assertEq(t, accOAuth.ResetCreditsExpiry, time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC).Unix())
	marshaled, _ := json.Marshal(accOAuth)
	if strings.Contains(string(marshaled), grantSecretID) || strings.Contains(string(marshaled), oauthSecret) {
		t.Fatalf("OAuth account leaked secret or grant ID: %s", string(marshaled))
	}

	// Case 3: cedar_ember=1 returns 403 -> retries plain /api/oauth/usage.
	var usageURLs []string
	setConst(t, &orgCreditsHTTPDo, func(req *http.Request) (int, []byte, error) {
		if req.URL.Path == "/api/oauth/usage" {
			usageURLs = append(usageURLs, req.URL.String())
			if req.URL.RawQuery != "" {
				return 403, []byte(`{"error":"forbidden"}`), nil
			}
			return 200, []byte(`{"extra_usage":{"is_enabled":true,"monthly_limit":5000,"used_credits":1000,"currency":"USD"}}`), nil
		}
		return 404, nil, nil
	})
	accRetry := probeClaudeOrgCredits("claude", nil, nil, 30, now)
	assertEq(t, len(usageURLs), 2)
	assertEq(t, accRetry.OverageUsedUSD, 10.0)
	assertEq(t, accRetry.OverageLimitUSD, 50.0)

	// Case 4: Configured grant with local Claude usage deduction (no admin key, no OAuth).
	setConst(t, &orgCreditsClaudeToken, func(string) string { return "" })
	setConst(t, &orgCreditsRunCmd, func(timeout time.Duration, env []string, name string, args ...string) (string, error) {
		return "", errors.New("claude not installed")
	})
	accGrant := probeClaudeOrgCredits("claude_promo", &OrgCreditEntryConfig{
		Provider:      "claude",
		Org:           "Lab Credits",
		GrantUSD:      500,
		ExpiresAtUnix: time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC).Unix(),
	}, map[string]float64{"claude": 87.25}, 30, now)
	assertEq(t, accGrant.Status, "ok")
	assertEq(t, accGrant.Source, "local-log")
	assertEq(t, accGrant.GrantUSD, 500.0)
	assertEq(t, accGrant.UsedUSD, 87.25)
	assertEq(t, accGrant.RemainingUSD, 412.75)
}

func TestOrgCreditOpenAIAdminAPIAndCodexWhamAndGrants(t *testing.T) {
	dir := t.TempDir()
	setTestHome(t, dir)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).Unix()

	// Case 1: OpenAI Admin API with pagination, org header, project filter, and string+float amounts.
	adminSecret := "sk-admin-OPENAI-SECRET-12345"
	t.Setenv("OPENAI_ADMIN_KEY", adminSecret)
	t.Setenv("OPENAI_ORGANIZATION_ID", "org-acme")
	t.Setenv("OPENAI_PROJECT_ID", "proj-1")
	setConst(t, &orgCreditsHTTPDo, func(req *http.Request) (int, []byte, error) {
		if req.Header.Get("Authorization") != "Bearer "+adminSecret {
			t.Errorf("wrong Authorization header")
		}
		if req.Header.Get("OpenAI-Organization") != "org-acme" {
			t.Errorf("missing OpenAI-Organization header")
		}
		if req.URL.Query().Get("project_ids") != "proj-1" {
			t.Errorf("missing project_ids query param")
		}
		if req.URL.Query().Get("page") == "" {
			return 200, []byte(`{"data":[{"start_time":1796256000,"end_time":1796342400,"results":[{"line_item":"gpt-5.4","amount":{"value":42.5,"currency":"usd"}}]}],"has_more":true,"next_page":"p2"}`), nil
		}
		return 200, []byte(`{"data":[{"start_time":1797120000,"end_time":1797206400,"results":[{"line_item":"o3","amount":{"value":"17.75","currency":"usd"}}]}],"has_more":false}`), nil
	})
	accAdmin := probeOpenAIOrgCredits("openai_org", &OrgCreditEntryConfig{Provider: "openai", Org: "Acme", GrantUSD: 250}, nil, 30, now)
	assertEq(t, accAdmin.Status, "ok")
	assertEq(t, accAdmin.Source, "admin-api")
	assertEq(t, accAdmin.UsedUSD, 60.25)
	assertEq(t, accAdmin.RemainingUSD, 189.75)
	assertEq(t, accAdmin.ByModel["gpt-5.4"], 42.5)
	assertEq(t, accAdmin.ByModel["o3"], 17.75)
	if !strings.Contains(accAdmin.Note, "7d spend: $17.75") {
		t.Fatalf("expected 7d spend note, got %q", accAdmin.Note)
	}

	// Case 2: No admin key -> Codex WHAM prepaid credits + spend_control + reset credits.
	t.Setenv("OPENAI_ADMIN_KEY", "")
	setConst(t, &orgCreditsCodexCreds, func(string) (string, string) { return "codex-oauth-secret", "acct-xyz" })
	setConst(t, &orgCreditsHTTPDo, func(req *http.Request) (int, []byte, error) {
		if req.Header.Get("ChatGPT-Account-Id") != "acct-xyz" {
			t.Errorf("missing ChatGPT-Account-Id header")
		}
		return 200, []byte(`{
			"account_id":"acct-xyz",
			"email":"dev@example.com",
			"plan_type":"team",
			"credits":{"has_credits":true,"unlimited":false,"balance":"145.50"},
			"spend_control":{"reached":false,"individual_limit":{"limit":200,"used":54.5,"reset_at":1798761600}},
			"rate_limit_reset_credits":{"available":3,"expires_at":"2026-12-25T00:00:00Z"}
		}`), nil
	})
	accWham := probeOpenAIOrgCredits("openai", nil, nil, 30, now)
	assertEq(t, accWham.Status, "ok")
	assertEq(t, accWham.Source, "oauth-api")
	assertEq(t, accWham.Account, "dev@example.com")
	assertEq(t, accWham.Plan, "team")
	assertEq(t, accWham.CreditsUnit, "credits")
	assertEq(t, accWham.CreditsRemaining, 145.50)
	assertEq(t, accWham.CreditsLimit, 200.0)
	assertEq(t, accWham.CreditsUsed, 54.5)
	// WHAM values are Codex credits, never copied into USD totals without conversion.
	assertEq(t, accWham.RemainingUSD, 0.0)
	assertEq(t, accWham.UsedUSD, 0.0)
	assertEq(t, accWham.OverageEnabled, true)
	assertEq(t, accWham.OverageUsedUSD, 0.0)
	assertEq(t, accWham.OverageLimitUSD, 0.0)
	assertEq(t, accWham.ResetCreditsAvail, 3)

	whamTable := FormatOrgCreditsTable(OrgCreditReport{FetchedAt: now, Accounts: []OrgCreditAccount{accWham}}, now)
	for _, want := range []string{"200 credits", "54.5 credits", "145.5 credits"} {
		if !strings.Contains(whamTable, want) {
			t.Fatalf("WHAM table missing %q:\n%s", want, whamTable)
		}
	}
	for _, bad := range []string{"$145.50", "$200.00", "$54.50", "TOTAL:"} {
		if strings.Contains(whamTable, bad) {
			t.Fatalf("WHAM table falsely reported credits as USD (%q):\n%s", bad, whamTable)
		}
	}
	if sumLine := FormatOrgCreditSummaryLine(accWham, now); !strings.Contains(sumLine, "145.5 credits remaining") {
		t.Fatalf("unexpected WHAM summary line: %q", sumLine)
	}
	mWham := newTuiModel(&Args{}, &ElasticConfig{})
	mWham.snap.now = now
	whamDetails := strings.Join(mWham.buildOrgCreditDetailLines(accWham, 100, 96, false, tuiPalette{}), "\n")
	if !strings.Contains(whamDetails, "145.5 credits") || strings.Contains(whamDetails, "$200.00") {
		t.Fatalf("unexpected WHAM detail lines:\n%s", whamDetails)
	}

	// Case 3: Configured grant deducting local codex spend.
	setConst(t, &orgCreditsCodexCreds, func(string) (string, string) { return "", "" })
	accGrant := probeOpenAIOrgCredits("openai_grant", &OrgCreditEntryConfig{Provider: "openai", GrantUSD: 100}, map[string]float64{"codex": 23.40}, 30, now)
	assertEq(t, accGrant.Status, "ok")
	assertEq(t, accGrant.Source, "local-log")
	assertEq(t, accGrant.UsedUSD, 23.40)
	assertEq(t, accGrant.RemainingUSD, 76.60)
}

func TestOrgCreditGoogleGrantsAndGcloud(t *testing.T) {
	dir := t.TempDir()
	setTestHome(t, dir)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).Unix()

	// Case 1: Configured grant + local gemini deduction + open gcloud billing account.
	setConst(t, &orgCreditsRunCmd, func(timeout time.Duration, env []string, name string, args ...string) (string, error) {
		if name == "gcloud" {
			return `[{"displayName":"Startup Billing","open":true},{"displayName":"Old Closed","open":false}]`, nil
		}
		return "", errors.New("unexpected cmd")
	})
	acc := probeGoogleOrgCredits("gcp_promo", &OrgCreditEntryConfig{
		Provider:      "google",
		GrantUSD:      500,
		ExpiresAtUnix: time.Date(2027, 6, 30, 0, 0, 0, 0, time.UTC).Unix(),
	}, map[string]float64{"gemini": 42.50, "agy": 99.0}, 30, now)
	assertEq(t, acc.Status, "ok")
	assertEq(t, acc.Source, "local-log")
	assertEq(t, acc.Org, "Startup Billing")
	assertEq(t, acc.Plan, "GCP Billing")
	assertEq(t, acc.GrantUSD, 500.0)
	assertEq(t, acc.UsedUSD, 42.50) // must not conflate agy spend
	assertEq(t, acc.RemainingUSD, 457.50)

	// Case 2: gcloud unavailable, GEMINI_API_KEY set -> info without leaking key.
	geminiSecret := "AIzaSySUPERSECRETGEMINIKEY999"
	t.Setenv("GEMINI_API_KEY", geminiSecret)
	t.Setenv("GOOGLE_CLOUD_PROJECT", "my-ai-proj")
	setConst(t, &orgCreditsRunCmd, func(timeout time.Duration, env []string, name string, args ...string) (string, error) {
		return "", errors.New("exec: gcloud not found")
	})
	accKey := probeGoogleOrgCredits("google", nil, nil, 30, now)
	assertEq(t, accKey.Status, "info")
	assertEq(t, accKey.Org, "my-ai-proj")
	rawJSON, _ := json.Marshal(accKey)
	if strings.Contains(string(rawJSON), geminiSecret) {
		t.Fatalf("leaked GEMINI_API_KEY: %s", string(rawJSON))
	}

	// Case 3: Nothing configured -> unavailable.
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "")
	accNone := probeGoogleOrgCredits("google", nil, nil, 30, now)
	assertEq(t, accNone.Status, "unavailable")
}

func TestOrgCreditCollectParallelCacheNoSecretsAndFormatting(t *testing.T) {
	dir := t.TempDir()
	setTestHome(t, dir)
	cacheFile := filepath.Join(dir, "org_credits_cache.json")
	cfgFile := filepath.Join(dir, "config.toml")
	t.Setenv("AGENT_COORD_CONFIG", cfgFile)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).Unix()

	secrets := []string{
		"sk-ant-admin-SENTINEL-111",
		"sk-admin-openai-SENTINEL-222",
		"AIzaSy-gemini-SENTINEL-333",
		"grant-redemption-SENTINEL-444",
	}
	t.Setenv("ANTHROPIC_ADMIN_API_KEY", secrets[0])
	t.Setenv("OPENAI_ADMIN_KEY", secrets[1])
	t.Setenv("GEMINI_API_KEY", secrets[2])

	toml := `
[org]
cache_ttl = 300

[org.credits.google_promo]
provider = "google"
org = "my-gcp"
grant_usd = 300
expires_at = "2027-06-30"
`
	if err := os.WriteFile(cfgFile, []byte(toml), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	var callsMu sync.Mutex
	httpCalls := 0
	cmdCalls := 0
	setConst(t, &orgCreditsHTTPDo, func(req *http.Request) (int, []byte, error) {
		callsMu.Lock()
		httpCalls++
		callsMu.Unlock()
		switch req.URL.Path {
		case "/v1/organizations/cost_report":
			return 200, []byte(`{"data":[{"starting_at":"2026-12-13T00:00:00Z","ending_at":"2026-12-14T00:00:00Z","results":[{"amount":"2500","description":"Claude Sonnet"}]}],"has_more":false}`), nil
		case "/v1/organizations/usage_report/messages":
			return 200, []byte(`{"data":[]}`), nil
		case "/v1/organization/costs":
			return 200, []byte(`{"data":[{"start_time":1797206400,"end_time":1797292800,"results":[{"line_item":"gpt-5.4","amount":{"value":15.0,"currency":"usd"}}]}],"has_more":false}`), nil
		default:
			return 404, nil, nil
		}
	})
	setConst(t, &orgCreditsRunCmd, func(timeout time.Duration, env []string, name string, args ...string) (string, error) {
		callsMu.Lock()
		cmdCalls++
		callsMu.Unlock()
		if name == "gh" && args[len(args)-1] == "/copilot_internal/user" {
			return `{"login":"theontho","copilot_plan":"enterprise","token_based_billing":true,"quota_reset_date_utc":"2027-01-01T00:00:00Z","quota_snapshots":{"premium_interactions":{"credits_used":10000,"overage_permitted":true,"unlimited":true}}}`, nil
		}
		return "", errors.New("not available")
	})

	opts := OrgCreditOptions{
		ConfigPath:    cfgFile,
		CachePath:     cacheFile,
		Refresh:       true,
		PeriodDays:    30,
		LocalSpendUSD: map[string]float64{"gemini": 10.0, "copilot": 5.0},
	}
	rep := CollectOrgCredits(opts, now)
	assertEq(t, len(rep.Accounts), 4)
	// Copilot $100 + Claude $25 + OpenAI $15 + Google $10 = $150 used; Google $290 rem.
	assertEq(t, rep.TotalUsedUSD, 150.0)
	assertEq(t, rep.TotalRemUSD, 290.0)

	firstHTTP := httpCalls
	firstCmd := cmdCalls

	// Second call within TTL uses cache with zero extra calls.
	opts.Refresh = false
	repCached := CollectOrgCredits(opts, now+60)
	assertEq(t, httpCalls, firstHTTP)
	assertEq(t, cmdCalls, firstCmd)
	assertEq(t, len(repCached.Accounts), 4)
	for _, a := range repCached.Accounts {
		assertEq(t, a.Source, "cached")
	}

	// CachedOrgCreditsSummary loads from disk without probes.
	summary := CachedOrgCreditsSummary(cacheFile)
	if summary == nil {
		t.Fatalf("expected non-nil cached summary")
	}
	assertEq(t, len(summary.Accounts), 4)

	// CachedOnly returns cached accounts without probing.
	opts.CachedOnly = true
	repCachedOnly := CollectOrgCredits(opts, now+9999)
	assertEq(t, httpCalls, firstHTTP)
	assertEq(t, cmdCalls, firstCmd)
	assertEq(t, len(repCachedOnly.Accounts), 4)

	// CachedOnly on a fresh empty cache returns unavailable placeholders without probing.
	emptyCached := CollectOrgCredits(OrgCreditOptions{
		ConfigPath:     cfgFile,
		CachePath:      filepath.Join(dir, "empty_cache.json"),
		ProviderFilter: "copilot,claude",
		CachedOnly:     true,
	}, now)
	assertEq(t, len(emptyCached.Accounts), 2)
	assertEq(t, emptyCached.Accounts[0].Status, "unavailable")
	assertEq(t, emptyCached.Accounts[0].Source, "cached")
	assertEq(t, httpCalls, firstHTTP)
	assertEq(t, cmdCalls, firstCmd)

	// Formatting & TUI helpers.
	table := FormatOrgCreditsTable(rep, now)
	for _, want := range []string{"ACCOUNT", "PROVIDER", "10,000 AIC ($100.00)", "$25.00", "$15.00", "$290.00", "TOTAL: used $150.00"} {
		if !strings.Contains(table, want) {
			t.Fatalf("table missing %q:\n%s", want, table)
		}
	}
	pal := tuiPalette{}
	wideLines := BuildOrgCreditsTUILinesWithHost(rep, 110, pal, now, -1, false, "")
	compactLines := BuildOrgCreditsTUILinesWithHost(rep, 60, pal, now, -1, false, "")
	if len(wideLines) != 5 || len(compactLines) != 4 {
		t.Fatalf("unexpected TUI line counts: wide=%d compact=%d", len(wideLines), len(compactLines))
	}
	mDetail := newTuiModel(&Args{}, &ElasticConfig{})
	mDetail.snap.now = now
	detailLines := mDetail.buildOrgCreditDetailLines(rep.Accounts[0], 110, 106, false, pal)
	if len(detailLines) < 2 {
		t.Fatalf("expected detail lines, got %v", detailLines)
	}
	sumLine := FormatOrgCreditSummaryLine(rep.Accounts[0], now)
	if sumLine == "" {
		t.Fatalf("expected non-empty summary line")
	}

	// Secret leak audit across JSON report, cache file, CLI table, and TUI outputs.
	cacheBytes, err := os.ReadFile(cacheFile)
	if err != nil {
		t.Fatalf("read cache: %v", err)
	}
	repJSON, _ := json.Marshal(rep)
	auditSurface := string(cacheBytes) + "\n" + string(repJSON) + "\n" + table + "\n" +
		strings.Join(wideLines, "\n") + "\n" + strings.Join(detailLines, "\n")
	for _, sec := range secrets {
		if strings.Contains(auditSurface, sec) {
			t.Fatalf("SECRET LEAKED (%s) in output/cache!", sec)
		}
	}
}

func TestOrgCreditSanitizesTOMLParseErrors(t *testing.T) {
	dir := t.TempDir()
	setTestHome(t, dir)
	cfgFile := filepath.Join(dir, "config.toml")
	t.Setenv("AGENT_COORD_CONFIG", cfgFile)

	unquotedSecret := "sk-ant-UNQUOTED-SECRET-NEVER-LEAK-7777"
	badTOML := "[org.credits.oops]\nprovider = \"claude\"\napi_key = " + unquotedSecret + "\n"
	if err := os.WriteFile(cfgFile, []byte(badTOML), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg := loadOrgCreditConfig(cfgFile)
	if !cfg.ParseFailed {
		t.Fatalf("expected ParseFailed=true on syntax error")
	}
	if len(cfg.Errors) == 0 {
		t.Fatalf("expected parse error warning")
	}
	joined := strings.Join(cfg.Errors, "\n")
	if strings.Contains(joined, unquotedSecret) {
		t.Fatalf("sanitized parse error leaked secret: %s", joined)
	}
	if !strings.Contains(joined, "line 3") {
		t.Fatalf("expected line number in sanitized parse error, got: %s", joined)
	}

	// Ensure CollectOrgCredits JSON & table output never leak the offending secret.
	rep := CollectOrgCredits(OrgCreditOptions{
		ConfigPath: cfgFile,
		CachePath:  filepath.Join(dir, "cache.json"),
		CachedOnly: true,
	}, 1797222000)
	repJSON, _ := json.Marshal(rep)
	table := FormatOrgCreditsTable(rep, 1797222000)
	if strings.Contains(string(repJSON)+table, unquotedSecret) {
		t.Fatalf("report output leaked unquoted secret")
	}
}

func TestOrgCreditCachePeriodValidationPerEntryLocalSpendAndNoRace(t *testing.T) {
	dir := t.TempDir()
	setTestHome(t, dir)
	cacheFile := filepath.Join(dir, "org_credits_cache.json")
	cfgFile := filepath.Join(dir, "config.toml")
	t.Setenv("AGENT_COORD_CONFIG", cfgFile)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).Unix()

	toml := `
[org]
cache_ttl = 300
period_days = 30

[org.credits.google_weekly]
provider = "google"
grant_usd = 100
period_days = 7

[org.credits.claude_monthly]
provider = "claude"
grant_usd = 200
`
	if err := os.WriteFile(cfgFile, []byte(toml), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	setConst(t, &orgCreditsClaudeToken, func(string) string { return "" })
	setConst(t, &orgCreditsCodexCreds, func(string) (string, string) { return "", "" })
	setConst(t, &orgCreditsRunCmd, func(timeout time.Duration, env []string, name string, args ...string) (string, error) {
		return "", errors.New("unavailable")
	})

	var spendMu sync.Mutex
	spendCalls := map[int]int{}
	setConst(t, &orgCreditsLocalSpend, func(periodDays int, ts int64) map[string]float64 {
		spendMu.Lock()
		spendCalls[periodDays]++
		spendMu.Unlock()
		switch periodDays {
		case 7:
			return map[string]float64{"gemini": 12.0, "claude": 25.0}
		case 14:
			return map[string]float64{"gemini": 20.0, "claude": 40.0}
		default:
			return map[string]float64{"gemini": 60.0, "claude": 80.0}
		}
	})

	// First non-forced collection: exercises concurrent probes + per-period local spend.
	rep := CollectOrgCredits(OrgCreditOptions{
		ConfigPath: cfgFile,
		CachePath:  cacheFile,
	}, now)

	byName := map[string]OrgCreditAccount{}
	for _, a := range rep.Accounts {
		byName[a.Name] = a
	}
	// google_weekly has period_days = 7 -> must deduct 7d gemini spend ($12), NOT 30d ($60).
	assertEq(t, byName["google_weekly"].PeriodDays, 7)
	assertEq(t, byName["google_weekly"].UsedUSD, 12.0)
	assertEq(t, byName["google_weekly"].RemainingUSD, 88.0)
	// claude_monthly inherits [org] period_days = 30 -> deducts 30d claude spend ($80).
	assertEq(t, byName["claude_monthly"].PeriodDays, 30)
	assertEq(t, byName["claude_monthly"].UsedUSD, 80.0)
	assertEq(t, byName["claude_monthly"].RemainingUSD, 120.0)
	assertEq(t, spendCalls[7], 1)
	assertEq(t, spendCalls[30], 1)

	// Re-running with PeriodDays=14 within TTL must NOT reuse 30d claude_monthly cache,
	// while google_weekly (fixed period_days=7) hits cache without re-collecting 7d spend.
	rep14 := CollectOrgCredits(OrgCreditOptions{
		ConfigPath: cfgFile,
		CachePath:  cacheFile,
		PeriodDays: 14,
	}, now+30)
	byName14 := map[string]OrgCreditAccount{}
	for _, a := range rep14.Accounts {
		byName14[a.Name] = a
	}
	assertEq(t, byName14["claude_monthly"].PeriodDays, 14)
	assertEq(t, byName14["claude_monthly"].UsedUSD, 40.0)
	assertEq(t, byName14["claude_monthly"].RemainingUSD, 160.0)
	assertEq(t, byName14["google_weekly"].PeriodDays, 7)
	assertEq(t, byName14["google_weekly"].Source, "cached")
	assertEq(t, spendCalls[14], 1)
	assertEq(t, spendCalls[7], 1)
}

func TestOrgCreditPrunesAndFiltersObsoleteCachedAccounts(t *testing.T) {
	dir := t.TempDir()
	setTestHome(t, dir)
	cacheFile := filepath.Join(dir, "org_credits_cache.json")
	cfgFile := filepath.Join(dir, "config.toml")
	t.Setenv("AGENT_COORD_CONFIG", cfgFile)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).Unix()

	// Seed cache with default "claude" plus a newly-configured "claude_org",
	// plus valid "copilot", "openai", "google".
	seed := &OrgCreditCache{
		Accounts: map[string]*OrgCreditAccount{
			"claude":     {Name: "claude", Provider: "claude", Status: "ok", UsedUSD: 100, FetchedAt: now, PeriodDays: 30},
			"claude_org": {Name: "claude_org", Provider: "claude", Status: "ok", UsedUSD: 50, FetchedAt: now, PeriodDays: 30},
			"copilot":    {Name: "copilot", Provider: "copilot", Status: "ok", UsedUSD: 10, FetchedAt: now, PeriodDays: 30},
			"openai":     {Name: "openai", Provider: "openai", Status: "ok", UsedUSD: 20, FetchedAt: now, PeriodDays: 30},
			"google":     {Name: "google", Provider: "google", Status: "ok", UsedUSD: 5, FetchedAt: now, PeriodDays: 30},
		},
	}
	saveOrgCreditCache(cacheFile, seed)

	// Config replaces default "claude" with named "claude_org".
	toml := "[org.accounts.claude_org]\nprovider = \"claude\"\n"
	if err := os.WriteFile(cfgFile, []byte(toml), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	// CachedOrgCreditsSummary must filter out obsolete "claude" and not double-sum it.
	sum := CachedOrgCreditsSummary(cacheFile)
	if sum == nil {
		t.Fatalf("expected non-nil summary")
	}
	assertEq(t, len(sum.Accounts), 4)
	assertEq(t, sum.TotalUsedUSD, 85.0) // 50 + 10 + 20 + 5 (excludes obsolete 100)
	for _, a := range sum.Accounts {
		if a.Name == "claude" {
			t.Fatalf("obsolete cached account 'claude' leaked into summary")
		}
	}

	// Provider-filtered CollectOrgCredits("copilot") must prune obsolete "claude"
	// using the full target set, while keeping valid "claude_org", "openai", "google".
	setConst(t, &orgCreditsRunCmd, func(timeout time.Duration, env []string, name string, args ...string) (string, error) {
		return "", errors.New("unavailable")
	})
	setConst(t, &orgCreditsLocalSpend, func(int, int64) map[string]float64 { return nil })
	_ = CollectOrgCredits(OrgCreditOptions{
		ConfigPath:     cfgFile,
		CachePath:      cacheFile,
		ProviderFilter: "copilot",
	}, now+10)

	reloaded := loadOrgCreditCache(cacheFile)
	if _, exists := reloaded.Accounts["claude"]; exists {
		t.Fatalf("obsolete 'claude' should have been pruned from cache")
	}
	for _, keep := range []string{"claude_org", "copilot", "openai", "google"} {
		if _, exists := reloaded.Accounts[keep]; !exists {
			t.Fatalf("provider-filtered collection wrongly pruned valid target %q", keep)
		}
	}
}

func TestCmdCreditsRespectsConfigPeriodDaysWhenFlagOmitted(t *testing.T) {
	dir := t.TempDir()
	setTestHome(t, dir)
	cfgFile := filepath.Join(dir, "config.toml")
	cacheFile := filepath.Join(dir, "org_credits_cache.json")
	t.Setenv("AGENT_COORD_CONFIG", cfgFile)
	setConst(t, &orgCreditsCachePath, func() string { return cacheFile })
	setConst(t, &orgCreditsClaudeToken, func(string) string { return "" })
	setConst(t, &orgCreditsCodexCreds, func(string) (string, string) { return "", "" })
	setConst(t, &orgCreditsRunCmd, func(timeout time.Duration, env []string, name string, args ...string) (string, error) {
		return "", errors.New("unavailable")
	})

	toml := `
[org]
period_days = 14

[org.credits.google_grant]
provider = "google"
grant_usd = 100
`
	if err := os.WriteFile(cfgFile, []byte(toml), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	setConst(t, &orgCreditsLocalSpend, func(periodDays int, _ int64) map[string]float64 {
		return map[string]float64{"gemini": float64(periodDays)}
	})

	// Omitted --days must honor [org] period_days = 14.
	argsDefault, err := parseArgs([]string{"credits", "--provider", "google", "--json"})
	if err != nil {
		t.Fatalf("parseArgs: %v", err)
	}
	assertEq(t, argsDefault.DaysSet, false)
	var buf bytes.Buffer
	setConst(t, &stdout, io.Writer(&buf))
	if err := cmdCredits(argsDefault); err != nil {
		t.Fatalf("cmdCredits default: %v", err)
	}
	var repDefault OrgCreditReport
	if err := json.Unmarshal(buf.Bytes(), &repDefault); err != nil {
		t.Fatalf("unmarshal default: %v", err)
	}
	assertEq(t, len(repDefault.Accounts), 1)
	assertEq(t, repDefault.Accounts[0].PeriodDays, 14)
	assertEq(t, repDefault.Accounts[0].UsedUSD, 14.0)

	// Explicit --days 7 must override [org] period_days = 14.
	argsExplicit, err := parseArgs([]string{"credits", "--provider", "google", "--days", "7", "--json"})
	if err != nil {
		t.Fatalf("parseArgs explicit: %v", err)
	}
	assertEq(t, argsExplicit.DaysSet, true)
	buf.Reset()
	if err := cmdCredits(argsExplicit); err != nil {
		t.Fatalf("cmdCredits explicit: %v", err)
	}
	var repExplicit OrgCreditReport
	if err := json.Unmarshal(buf.Bytes(), &repExplicit); err != nil {
		t.Fatalf("unmarshal explicit: %v", err)
	}
	assertEq(t, len(repExplicit.Accounts), 1)
	assertEq(t, repExplicit.Accounts[0].PeriodDays, 7)
	assertEq(t, repExplicit.Accounts[0].UsedUSD, 7.0)
}

func TestSaveOrgCreditCacheConcurrentAtomic(t *testing.T) {
	dir := t.TempDir()
	cachePath := filepath.Join(dir, "org_credits_cache.json")

	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			saveOrgCreditCache(cachePath, &OrgCreditCache{
				Accounts: map[string]*OrgCreditAccount{
					"claude": {
						Name:       "claude",
						Provider:   "claude",
						Status:     "ok",
						PeriodDays: 30,
						UsedUSD:    float64(id),
						FetchedAt:  1797222000 + int64(id),
					},
				},
			})
		}(i)
	}
	wg.Wait()

	loaded := loadOrgCreditCache(cachePath)
	if loaded == nil || loaded.Accounts["claude"] == nil || loaded.Accounts["claude"].Status != "ok" {
		t.Fatalf("loaded cache after concurrent saves = %+v", loaded)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("leftover temp file in org credits dir: %s", e.Name())
		}
	}
}
