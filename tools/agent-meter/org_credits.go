package meter

// Organization / API spend and extra-credit tracking across coding-agent
// providers (GitHub Copilot Enterprise/Org AI Credits, Anthropic Console/Claude
// extra usage & grants, OpenAI Org API & ChatGPT/Codex prepaid credits, and
// Google Cloud / Gemini API credit grants).
//
// Strictly passive and local-auth only: uses credentials already configured on
// this machine (existing gh CLI, local Claude/Codex OAuth credentials, existing
// admin API key env vars, optional read-only gcloud, or [org.credits.*] entries
// in config.toml). Never prints, logs, caches, or returns API keys, OAuth
// tokens, cookies, keychain secrets, or grant redemption identifiers.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	DefaultOrgCreditsCacheTTL     = 300 // seconds (5 min)
	DefaultOrgCreditsDays         = 30
	CopilotUSDPerAIC              = 0.01 // 1 GitHub Copilot AI Credit (AIC) = $0.01 public API cost
	orgCreditsProbeTimeout        = 8 * time.Second
	orgCreditsGcloudTimeout       = 3 * time.Second
	orgCreditsMaxPages            = 10
	anthropicCostChunkDays        = 31
	anthropicCostChunkConcurrency = 4
)

// DefaultOrgCreditProviders lists the providers probed by default when not
// filtered out or overridden by [org.accounts.*] / [org.credits.*].
var DefaultOrgCreditProviders = []string{"copilot", "claude", "openai", "google"}

var (
	orgEnvVarNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	tomlLinePrefixRe     = regexp.MustCompile(`^line \d+:`)
)

// OrgCreditEntryConfig represents one [org.accounts.NAME] or [org.credits.NAME]
// table from config.toml. Never stores plaintext secrets; APIKeyEnv holds only
// the environment variable name.
type OrgCreditEntryConfig struct {
	Name          string  `json:"name"`
	Provider      string  `json:"provider"` // copilot, claude, openai, google
	Org           string  `json:"org,omitempty"`
	APIKeyEnv     string  `json:"api_key_env,omitempty"`
	GrantUSD      float64 `json:"grant_usd,omitempty"`
	CreditsLimit  float64 `json:"credits_limit,omitempty"`
	ExpiresAt     string  `json:"expires_at,omitempty"`
	ExpiresAtUnix int64   `json:"expires_at_unix,omitempty"`
	PeriodDays    int     `json:"period_days,omitempty"`
	GHHost        string  `json:"gh_host,omitempty"`
	ConfigDir     string  `json:"config_dir,omitempty"`
	CodexHome     string  `json:"codex_home,omitempty"`
	Note          string  `json:"note,omitempty"`
}

// OrgCreditConfig holds [org], [org.accounts.NAME], and [org.credits.NAME]
// entries parsed from ~/.config/agent-coord/config.toml.
type OrgCreditConfig struct {
	CacheTTL    float64                          // seconds; 0 -> DefaultOrgCreditsCacheTTL
	PeriodDays  int                              // lookback days; 0 -> DefaultOrgCreditsDays
	Accounts    map[string]*OrgCreditEntryConfig // [org.accounts.NAME]
	Credits     map[string]*OrgCreditEntryConfig // [org.credits.NAME]
	Errors      []string
	ParseFailed bool // true when config.toml failed TOML parsing
}

// OrgCreditAccount is the credit/spend snapshot for one organization, API
// billing account, or configured credit grant. Contains zero secrets.
type OrgCreditAccount struct {
	Name               string             `json:"name"`
	Provider           string             `json:"provider"`
	Org                string             `json:"org,omitempty"`
	Account            string             `json:"account,omitempty"`
	Plan               string             `json:"plan,omitempty"`
	Host               string             `json:"host,omitempty"`
	Status             string             `json:"status"` // ok, info, unavailable, error
	Source             string             `json:"source"` // live, oauth-api, admin-api, billing-api, local-log, config, cached
	FetchedAt          int64              `json:"fetched_at"`
	CreditsUnit        string             `json:"credits_unit,omitempty"` // "AIC", "USD", "Credits", etc.
	CreditsLimit       float64            `json:"credits_limit,omitempty"`
	CreditsUsed        float64            `json:"credits_used,omitempty"`
	CreditsRemaining   float64            `json:"credits_remaining,omitempty"`
	USDPerCredit       float64            `json:"usd_per_credit,omitempty"` // e.g. 0.01 for Copilot 1 AIC = $0.01
	GrantUSD           float64            `json:"grant_usd,omitempty"`
	UsedUSD            float64            `json:"used_usd,omitempty"`
	RemainingUSD       float64            `json:"remaining_usd,omitempty"`
	PeriodDays         int                `json:"period_days,omitempty"`
	PeriodLabel        string             `json:"period_label,omitempty"`
	PlanExpiresAt      int64              `json:"plan_expires_at,omitempty"`
	CreditExpiresAt    int64              `json:"credit_expires_at,omitempty"`
	ResetCreditsAvail  int                `json:"reset_credits_avail,omitempty"`
	ResetCreditsExpiry int64              `json:"reset_credits_expiry,omitempty"`
	OverageEnabled     bool               `json:"overage_enabled,omitempty"`
	OverageUsedUSD     float64            `json:"overage_used_usd,omitempty"`
	OverageLimitUSD    float64            `json:"overage_limit_usd,omitempty"`
	ByModel            map[string]float64 `json:"by_model,omitempty"`
	Note               string             `json:"note,omitempty"`
	Error              string             `json:"error,omitempty"`
}

// OrgCreditCache is persisted at <stateDir>/org_credits_cache.json (zero secrets).
type OrgCreditCache struct {
	Accounts map[string]*OrgCreditAccount `json:"accounts"`
}

// OrgCreditReport is returned by CollectOrgCredits and "agent-coord credits --json".
type OrgCreditReport struct {
	FetchedAt    int64              `json:"fetched_at"`
	Accounts     []OrgCreditAccount `json:"accounts"`
	TotalUsedUSD float64            `json:"total_used_usd,omitempty"`
	TotalRemUSD  float64            `json:"total_remaining_usd,omitempty"`
	Warnings     []string           `json:"warnings,omitempty"`
}

// OrgCreditOptions controls how CollectOrgCredits discovers, probes, and caches
// provider credit and org-spend data.
type OrgCreditOptions struct {
	ConfigPath         string                     // path to config.toml; defaults to orgCreditConfigPath() when Config == nil
	Config             *OrgCreditConfig           // optional preloaded config (takes precedence over ConfigPath)
	CachePath          string                     // defaults to orgCreditsCachePath()
	ProviderFilter     string                     // comma-separated provider or account names
	Refresh            bool                       // bypass cache and probe live
	CachedOnly         bool                       // read cache only (zero network/subprocess calls)
	PeriodDays         int                        // explicit override; 0 -> [org] period_days or DefaultOrgCreditsDays
	LocalSpendUSD      map[string]float64         // optional local usage USD spend for the base PeriodDays
	LocalSpendByPeriod map[int]map[string]float64 // optional local usage USD spend keyed by effective period days
}

// Injectable hooks for deterministic unit tests (never touch live endpoints or
// keychains when stubbed).
var (
	orgCreditsRunCmd = func(timeout time.Duration, env []string, name string, args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, name, args...)
		if len(env) > 0 {
			cmd.Env = env
		}
		out, err := cmd.Output()
		return string(out), err
	}
	orgCreditsHTTPDo = func(req *http.Request) (int, []byte, error) {
		resp, err := authHTTPClient.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
		return resp.StatusCode, body, err
	}
	orgCreditsCachePath = func() string {
		return filepath.Join(filepath.Dir(StateFile), "org_credits_cache.json")
	}
	orgCreditsClaudeToken = claudeOAuthToken
	orgCreditsCodexCreds  = codexOAuthCreds
	orgCreditsLocalSpend  = CollectLocalSpendUSD
)

func orgCreditConfigPath() string {
	if ConfigFile != "" && ConfigFile != defaultFleetConfigFile {
		return ConfigFile
	}
	return configFile()
}

func sanitizeTOMLParseError(err error) string {
	if err == nil {
		return ""
	}
	if prefix := tomlLinePrefixRe.FindString(err.Error()); prefix != "" {
		return fmt.Sprintf("invalid TOML syntax (%s)", strings.TrimSuffix(prefix, ":"))
	}
	return "invalid TOML syntax"
}

// ---------------------------------------------------------------- config loading

// loadOrgCreditConfig parses [org], [org.accounts.NAME], and [org.credits.NAME]
// sections from configPath using the lightweight TOML reader in elasticconfig.go.
// Never fails; invalid entries are reported in cfg.Errors.
func loadOrgCreditConfig(configPath string) *OrgCreditConfig {
	cfg := &OrgCreditConfig{
		Accounts: map[string]*OrgCreditEntryConfig{},
		Credits:  map[string]*OrgCreditEntryConfig{},
	}
	if strings.TrimSpace(configPath) == "" {
		return cfg
	}
	text, err := os.ReadFile(configPath)
	if err != nil {
		if !os.IsNotExist(err) {
			cfg.Errors = append(cfg.Errors, fmt.Sprintf("%s: %v", configPath, err))
		}
		return cfg
	}
	data, err := parseTOML(string(text))
	if err != nil {
		cfg.ParseFailed = true
		cfg.Errors = append(cfg.Errors, fmt.Sprintf("%s: %s", configPath, sanitizeTOMLParseError(err)))
		return cfg
	}
	rawOrg, ok := data["org"]
	if !ok {
		return cfg
	}
	orgTable, ok := rawOrg.(map[string]any)
	if !ok {
		cfg.Errors = append(cfg.Errors, fmt.Sprintf("%s: org must be a table ([org]); ignored", configPath))
		return cfg
	}
	for _, key := range sortedKeys(orgTable) {
		switch key {
		case "cache_ttl":
			v, ok := configNumber(orgTable[key], configSetting{low: 10, high: 86400})
			if !ok {
				cfg.Errors = append(cfg.Errors, fmt.Sprintf("%s: org.cache_ttl must be 10..86400 seconds; using %d", configPath, DefaultOrgCreditsCacheTTL))
				continue
			}
			cfg.CacheTTL = v
		case "period_days":
			v, ok := configNumber(orgTable[key], configSetting{low: 1, high: 365})
			if !ok || v != math.Trunc(v) {
				cfg.Errors = append(cfg.Errors, fmt.Sprintf("%s: org.period_days must be 1..365; using %d", configPath, DefaultOrgCreditsDays))
				continue
			}
			cfg.PeriodDays = int(v)
		case "accounts":
			loadOrgEntryMap(cfg, configPath, "org.accounts", orgTable[key], cfg.Accounts)
		case "credits":
			loadOrgEntryMap(cfg, configPath, "org.credits", orgTable[key], cfg.Credits)
		default:
			cfg.Errors = append(cfg.Errors, fmt.Sprintf("%s: unknown setting org.%s", configPath, key))
		}
	}
	return cfg
}

func loadOrgEntryMap(cfg *OrgCreditConfig, path, section string, raw any, dst map[string]*OrgCreditEntryConfig) {
	table, ok := raw.(map[string]any)
	if !ok {
		cfg.Errors = append(cfg.Errors, fmt.Sprintf("%s: %s must be a table ([%s.NAME]); ignored", path, section, section))
		return
	}
	for _, name := range sortedKeys(table) {
		entry, ok := table[name].(map[string]any)
		if !ok {
			cfg.Errors = append(cfg.Errors, fmt.Sprintf("%s: %s.%s must be a table; ignored", path, section, name))
			continue
		}
		e := &OrgCreditEntryConfig{Name: name}
		for _, k := range sortedKeys(entry) {
			val := entry[k]
			switch k {
			case "api_key", "token", "secret", "cookie", "access_token":
				// Never accept or echo plaintext secrets from config.toml.
				cfg.Errors = append(cfg.Errors, fmt.Sprintf("%s: %s.%s.%s is forbidden (plaintext secrets are not allowed; use api_key_env instead)", path, section, name, k))
			case "provider":
				sv, ok := val.(string)
				if !ok {
					cfg.Errors = append(cfg.Errors, fmt.Sprintf("%s: %s.%s.provider must be a string; ignored", path, section, name))
					continue
				}
				e.Provider = normalizeOrgProvider(sv)
			case "org":
				if sv, ok := val.(string); ok {
					e.Org = strings.TrimSpace(sv)
				} else {
					cfg.Errors = append(cfg.Errors, fmt.Sprintf("%s: %s.%s.org must be a string; ignored", path, section, name))
				}
			case "api_key_env":
				sv, ok := val.(string)
				if !ok {
					cfg.Errors = append(cfg.Errors, fmt.Sprintf("%s: %s.%s.api_key_env must be an environment variable name string; ignored", path, section, name))
					continue
				}
				sv = strings.TrimSpace(sv)
				if sv != "" && !orgEnvVarNamePattern.MatchString(sv) {
					// Never echo sv in case the user pasted a literal API key (e.g. sk-...).
					cfg.Errors = append(cfg.Errors, fmt.Sprintf("%s: %s.%s.api_key_env must be a valid env var name (not a plaintext key); ignored", path, section, name))
					continue
				}
				e.APIKeyEnv = sv
			case "grant_usd":
				v, ok := configNumber(val, configSetting{low: 0, high: 1e9})
				if !ok {
					cfg.Errors = append(cfg.Errors, fmt.Sprintf("%s: %s.%s.grant_usd must be a non-negative number; ignored", path, section, name))
					continue
				}
				e.GrantUSD = round(v, 2)
			case "credits_limit":
				v, ok := configNumber(val, configSetting{low: 0, high: 1e12})
				if !ok {
					cfg.Errors = append(cfg.Errors, fmt.Sprintf("%s: %s.%s.credits_limit must be a non-negative number; ignored", path, section, name))
					continue
				}
				e.CreditsLimit = v
			case "expires_at":
				sv, ok := val.(string)
				if !ok {
					cfg.Errors = append(cfg.Errors, fmt.Sprintf("%s: %s.%s.expires_at must be an RFC3339 or YYYY-MM-DD string; ignored", path, section, name))
					continue
				}
				sv = strings.TrimSpace(sv)
				if sv != "" {
					ts := parseOrgTimestamp(sv)
					if ts <= 0 {
						cfg.Errors = append(cfg.Errors, fmt.Sprintf("%s: %s.%s.expires_at %q is not RFC3339 or YYYY-MM-DD; ignored", path, section, name, sv))
						continue
					}
					e.ExpiresAt = sv
					e.ExpiresAtUnix = ts
				}
			case "period_days":
				v, ok := configNumber(val, configSetting{low: 1, high: 365})
				if !ok || v != math.Trunc(v) {
					cfg.Errors = append(cfg.Errors, fmt.Sprintf("%s: %s.%s.period_days must be 1..365; ignored", path, section, name))
					continue
				}
				e.PeriodDays = int(v)
			case "gh_host":
				if sv, ok := val.(string); ok {
					e.GHHost = strings.TrimSpace(sv)
				} else {
					cfg.Errors = append(cfg.Errors, fmt.Sprintf("%s: %s.%s.gh_host must be a string; ignored", path, section, name))
				}
			case "config_dir":
				if sv, ok := val.(string); ok {
					e.ConfigDir = expandUser(strings.TrimSpace(sv))
				} else {
					cfg.Errors = append(cfg.Errors, fmt.Sprintf("%s: %s.%s.config_dir must be a string; ignored", path, section, name))
				}
			case "codex_home":
				if sv, ok := val.(string); ok {
					e.CodexHome = expandUser(strings.TrimSpace(sv))
				} else {
					cfg.Errors = append(cfg.Errors, fmt.Sprintf("%s: %s.%s.codex_home must be a string; ignored", path, section, name))
				}
			case "note":
				if sv, ok := val.(string); ok {
					e.Note = strings.TrimSpace(sv)
				} else {
					cfg.Errors = append(cfg.Errors, fmt.Sprintf("%s: %s.%s.note must be a string; ignored", path, section, name))
				}
			default:
				cfg.Errors = append(cfg.Errors, fmt.Sprintf("%s: unknown setting %s.%s.%s", path, section, name, k))
			}
		}
		if !contains(DefaultOrgCreditProviders, e.Provider) {
			cfg.Errors = append(cfg.Errors, fmt.Sprintf("%s: %s.%s.provider must be one of %s; ignored",
				path, section, name, strings.Join(DefaultOrgCreditProviders, ", ")))
			continue
		}
		dst[name] = e
	}
}

func normalizeOrgProvider(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "copilot", "github", "github-copilot":
		return "copilot"
	case "claude", "anthropic":
		return "claude"
	case "openai", "codex", "chatgpt":
		return "openai"
	case "google", "gemini", "gcp", "vertex":
		return "google"
	default:
		return strings.ToLower(strings.TrimSpace(s))
	}
}

// parseOrgTimestamp parses RFC3339, RFC3339Nano, YYYY-MM-DD, or unix epoch
// timestamps into unix seconds.
func parseOrgTimestamp(v any) int64 {
	if v == nil {
		return 0
	}
	if ts := parseUsageTime(v); ts > 0 {
		return ts
	}
	if s, ok := v.(string); ok {
		s = strings.TrimSpace(s)
		if len(s) == 10 {
			if t, err := time.Parse("2006-01-02", s); err == nil {
				return t.UTC().Unix()
			}
		}
		for _, layout := range []string{
			"2006-01-02T15:04:05.999999999Z07:00",
			"2006-01-02 15:04:05Z07:00",
			"2006-01-02 15:04:05",
		} {
			if t, err := time.Parse(layout, s); err == nil {
				return t.UTC().Unix()
			}
		}
	}
	return 0
}

func orgParseFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, false
		}
		return x, true
	case int64:
		return float64(x), true
	case int:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	case string:
		s := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(x), "$"))
		if s == "" {
			return 0, false
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	}
	return 0, false
}

// ---------------------------------------------------------------- HTTP & cache helpers

func orgHTTPGetCtx(ctx context.Context, timeout time.Duration, rawURL string, headers map[string]string) (int, []byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return orgCreditsHTTPDo(req)
}

func orgHTTPGet(timeout time.Duration, rawURL string, headers map[string]string) (int, []byte, error) {
	return orgHTTPGetCtx(context.Background(), timeout, rawURL, headers)
}

func loadOrgCreditCache(path string) *OrgCreditCache {
	c := &OrgCreditCache{Accounts: map[string]*OrgCreditAccount{}}
	if path == "" {
		return c
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return c
	}
	var loaded OrgCreditCache
	if json.Unmarshal(data, &loaded) == nil && loaded.Accounts != nil {
		return &loaded
	}
	return c
}

func saveOrgCreditCache(path string, c *OrgCreditCache) {
	if path == "" || c == nil {
		return
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return
	}
	_ = atomicWriteFile(path, append(data, '\n'), 0o600)
}

func cloneOrgCreditAccount(src *OrgCreditAccount) OrgCreditAccount {
	if src == nil {
		return OrgCreditAccount{}
	}
	cp := *src
	if len(src.ByModel) > 0 {
		cp.ByModel = make(map[string]float64, len(src.ByModel))
		for k, v := range src.ByModel {
			cp.ByModel[k] = v
		}
	}
	return cp
}

func appendOrgNote(acc *OrgCreditAccount, msg string) {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return
	}
	if acc.Note == "" {
		acc.Note = msg
		return
	}
	if !strings.Contains(acc.Note, msg) {
		acc.Note = acc.Note + "; " + msg
	}
}

func addOrgModelSpend(acc *OrgCreditAccount, key string, usd float64) {
	if usd <= 0 {
		return
	}
	key = strings.TrimSpace(key)
	if key == "" {
		key = "other"
	}
	if acc.ByModel == nil {
		acc.ByModel = map[string]float64{}
	}
	acc.ByModel[key] = round(acc.ByModel[key]+usd, 4)
}

func roundOrgModelMap(m map[string]float64) {
	for k, v := range m {
		m[k] = round(v, 2)
	}
}

// ---------------------------------------------------------------- local usage helpers

// CopilotLocalAICRollup converts local copilot + vscode-copilot USD spend into
// GitHub Copilot AI Credits at the public rate of 1 AIC = $0.01.
func CopilotLocalAICRollup(localSpendUSD map[string]float64) (usd float64, aic float64) {
	if len(localSpendUSD) == 0 {
		return 0, 0
	}
	total := localSpendUSD["copilot"] + localSpendUSD["vscode-copilot"]
	if total <= 0 {
		return 0, 0
	}
	return round(total, 2), round(total/CopilotUSDPerAIC, 1)
}

func isDefaultOrgCreditsLocalSpend() bool {
	return reflect.ValueOf(orgCreditsLocalSpend).Pointer() == reflect.ValueOf(CollectLocalSpendUSD).Pointer()
}

func loadFreshLocalSpendRollup(now int64) (UsageRollup, bool) {
	rollupPath := defaultUsageRollupPath()
	stateDir := meterStateDir()
	usagePath := filepath.Join(stateDir, "usage.json")
	r, ok := LoadUsageRollup(rollupPath)
	if !ok || !isRollupFreshOnDisk(rollupPath, usagePath, r, now) {
		return UsageRollup{}, false
	}
	// Reject future-dated rollups or rollups from a different local calendar day
	// so daily and rolling-24h window boundaries match UsageTracker.Query.
	if r.GeneratedAt-now > 60 || !localDayStart(r.GeneratedAt, 0).Equal(localDayStart(now, 0)) {
		return UsageRollup{}, false
	}
	catalogPath := filepath.Join(stateDir, "prices_catalog.json")
	if r.PricesID != "" {
		if r.PricesID != currentPriceTableID("", catalogPath) {
			return UsageRollup{}, false
		}
	} else if rInfo, rErr := os.Stat(rollupPath); rErr == nil {
		// Legacy/synthetic rollups without PricesID: invalidate if prices.toml
		// or prices_catalog.json was updated after the rollup was written.
		pricesPath := filepath.Join(filepath.Dir(ConfigFile), "prices.toml")
		if pInfo, pErr := os.Stat(pricesPath); pErr == nil && pInfo.ModTime().After(rInfo.ModTime()) {
			return UsageRollup{}, false
		}
		if cInfo, cErr := os.Stat(catalogPath); cErr == nil && cInfo.ModTime().After(rInfo.ModTime()) {
			return UsageRollup{}, false
		}
	}
	return r, true
}

func rollupMatchesPeriodWindow(r UsageRollup, periodDays int, now int64) bool {
	// For periodDays == 1 (rolling 24h), UsageTracker.Query and BuildUsageRollup
	// slice 15-minute buckets by (now - 86400); crossing a 15-minute boundary
	// changes which edge bucket is included.
	if periodDays <= 1 {
		return r.GeneratedAt/usageBucketSec == now/usageBucketSec
	}
	return true
}

func localSpendFromReport(rep UsageReport) map[string]float64 {
	spend := make(map[string]float64, len(rep.Rows))
	for _, r := range rep.Rows {
		if r.Cost != nil && *r.Cost > 0 {
			spend[r.Key] = round(*r.Cost, 2)
		}
	}
	return spend
}

func localSpendFromRollup(r UsageRollup, periodDays int, now int64) map[string]float64 {
	rep := QueryRollup([]UsageRollup{r}, float64(periodDays)*86400, "agent", "", now)
	return localSpendFromReport(rep)
}

func localSpendFromTracker(tr *UsageTracker, periodDays int, now int64) map[string]float64 {
	rep := tr.Query(float64(periodDays)*86400, "agent", "", false, now)
	return localSpendFromReport(rep)
}

// CollectLocalSpendUSD queries local usage buckets (preferring a fresh
// usage-rollup.json when present and valid) for per-agent USD spend over
// the last periodDays without triggering a heavy scan.
func CollectLocalSpendUSD(periodDays int, now int64) map[string]float64 {
	if periodDays <= 0 {
		periodDays = DefaultOrgCreditsDays
	}
	if now <= 0 {
		now = int64(nowFn())
	}
	if periodDays <= usageRollupDays {
		if r, ok := loadFreshLocalSpendRollup(now); ok && rollupMatchesPeriodWindow(r, periodDays, now) {
			return localSpendFromRollup(r, periodDays, now)
		}
	}
	tr := newUsageTracker(UsageOptions{})
	return localSpendFromTracker(tr, periodDays, now)
}

// ---------------------------------------------------------------- Provider 1: GitHub Copilot

type copilotInternalUserDoc struct {
	Login                 string   `json:"login"`
	CopilotPlan           string   `json:"copilot_plan"`
	AccessTypeSKU         string   `json:"access_type_sku"`
	TokenBasedBilling     bool     `json:"token_based_billing"`
	QuotaResetDateUTC     string   `json:"quota_reset_date_utc"`
	QuotaResetDate        string   `json:"quota_reset_date"`
	OrganizationLoginList []string `json:"organization_login_list"`
	OrganizationList      []struct {
		Login string `json:"login"`
		Name  string `json:"name"`
	} `json:"organization_list"`
	QuotaSnapshots map[string]struct {
		PercentRemaining   float64 `json:"percent_remaining"`
		Unlimited          bool    `json:"unlimited"`
		Entitlement        int64   `json:"entitlement"`
		Remaining          int64   `json:"remaining"`
		OverageCount       int64   `json:"overage_count"`
		OverageEntitlement int64   `json:"overage_entitlement"`
		OveragePermitted   bool    `json:"overage_permitted"`
		CreditsUsed        int64   `json:"credits_used"`
		TokenBasedBilling  bool    `json:"token_based_billing"`
	} `json:"quota_snapshots"`
}

type ghBillingUsageDoc struct {
	UsageItems []struct {
		Date           string  `json:"date"`
		Product        string  `json:"product"`
		SKU            string  `json:"sku"`
		Quantity       float64 `json:"quantity"`
		UnitType       string  `json:"unitType"`
		PricePerUnit   float64 `json:"pricePerUnit"`
		GrossAmount    float64 `json:"grossAmount"`
		DiscountAmount float64 `json:"discountAmount"`
		NetAmount      float64 `json:"netAmount"`
		Organization   string  `json:"organizationName"`
	} `json:"usageItems"`
}

func isCopilotBillingItem(product, sku string) bool {
	p := strings.ToLower(strings.TrimSpace(product))
	s := strings.ToLower(strings.TrimSpace(sku))
	return strings.Contains(p, "copilot") ||
		strings.Contains(s, "copilot") ||
		strings.Contains(s, "premium request") ||
		strings.Contains(s, "ai credit")
}

func runGHAPI(ghHost, endpoint string) (string, error) {
	args := []string{"api"}
	if ghHost != "" {
		args = append(args, "--hostname", ghHost)
	}
	args = append(args, endpoint)
	return orgCreditsRunCmd(orgCreditsProbeTimeout, nil, "gh", args...)
}

func probeCopilotOrgCredits(name string, cfg *OrgCreditEntryConfig, localSpendUSD map[string]float64, periodDays int, now int64) OrgCreditAccount {
	acc := OrgCreditAccount{
		Name:         name,
		Provider:     "copilot",
		Status:       "unavailable",
		Source:       "live",
		FetchedAt:    now,
		CreditsUnit:  "AIC",
		USDPerCredit: CopilotUSDPerAIC,
		PeriodDays:   periodDays,
		PeriodLabel:  fmt.Sprintf("%dd", periodDays),
	}
	ghHost := ""
	targetOrg := ""
	if cfg != nil {
		ghHost = cfg.GHHost
		targetOrg = cfg.Org
		acc.Org = cfg.Org
		if cfg.GrantUSD > 0 {
			acc.GrantUSD = cfg.GrantUSD
		}
		if cfg.CreditsLimit > 0 {
			acc.CreditsLimit = cfg.CreditsLimit
		}
		if cfg.ExpiresAtUnix > 0 {
			acc.CreditExpiresAt = cfg.ExpiresAtUnix
		}
		if cfg.Note != "" {
			appendOrgNote(&acc, cfg.Note)
		}
	}

	gotLive := false
	gotMetered := false
	var discoveredOrgs []string

	// 1. /copilot_internal/user (quota_snapshots, credits_used, entitlement, org list)
	rawUser, userErr := runGHAPI(ghHost, "/copilot_internal/user")
	if userErr == nil {
		var doc copilotInternalUserDoc
		if json.Unmarshal([]byte(rawUser), &doc) == nil && (doc.Login != "" || doc.CopilotPlan != "" || len(doc.QuotaSnapshots) > 0) {
			gotLive = true
			acc.Account = doc.Login
			acc.Plan = doc.CopilotPlan
			if resetTS := parseOrgTimestamp(firstNonEmpty(doc.QuotaResetDateUTC, doc.QuotaResetDate)); resetTS > 0 && acc.CreditExpiresAt == 0 {
				acc.CreditExpiresAt = resetTS
			}
			for _, ol := range doc.OrganizationLoginList {
				ol = strings.TrimSpace(ol)
				if ol != "" && !contains(discoveredOrgs, ol) {
					discoveredOrgs = append(discoveredOrgs, ol)
				}
			}
			for _, o := range doc.OrganizationList {
				ol := strings.TrimSpace(o.Login)
				if ol != "" && !contains(discoveredOrgs, ol) {
					discoveredOrgs = append(discoveredOrgs, ol)
				}
			}
			if acc.Org == "" && len(discoveredOrgs) > 0 {
				acc.Org = strings.Join(discoveredOrgs, ", ")
			}

			// Inspect primary snapshot (premium_interactions, falling back to chat/completions).
			var totalCreditsUsed int64
			var totalOverageCount int64
			for _, k := range []string{"premium_interactions", "chat", "completions"} {
				snap, ok := doc.QuotaSnapshots[k]
				if !ok {
					continue
				}
				if snap.OveragePermitted {
					acc.OverageEnabled = true
				}
				totalCreditsUsed += snap.CreditsUsed
				totalOverageCount += snap.OverageCount
				if k == "premium_interactions" {
					if snap.Entitlement > 0 && acc.CreditsLimit == 0 {
						acc.CreditsLimit = float64(snap.Entitlement)
					}
					if snap.Entitlement > 0 {
						acc.CreditsRemaining = float64(snap.Remaining)
						acc.RemainingUSD = round(acc.CreditsRemaining*CopilotUSDPerAIC, 2)
						if acc.GrantUSD == 0 {
							acc.GrantUSD = round(float64(snap.Entitlement)*CopilotUSDPerAIC, 2)
						}
					}
					if snap.OverageEntitlement > 0 {
						acc.OverageLimitUSD = round(float64(snap.OverageEntitlement)*CopilotUSDPerAIC, 2)
					}
				}
			}
			if totalCreditsUsed > 0 {
				acc.CreditsUsed = float64(totalCreditsUsed)
				acc.UsedUSD = round(acc.CreditsUsed*CopilotUSDPerAIC, 2)
				gotMetered = true
			} else if snap, ok := doc.QuotaSnapshots["premium_interactions"]; ok && snap.Entitlement > 0 {
				used := float64(snap.Entitlement-snap.Remaining) + float64(snap.OverageCount)
				if used < 0 {
					used = 0
				}
				acc.CreditsUsed = used
				acc.UsedUSD = round(used*CopilotUSDPerAIC, 2)
				gotMetered = true
			}
			if totalOverageCount > 0 {
				acc.OverageUsedUSD = round(float64(totalOverageCount)*CopilotUSDPerAIC, 2)
			}
			if doc.TokenBasedBilling {
				acc.PeriodLabel = "cycle"
			}
		}
	}

	// If no orgs were in /copilot_internal/user and none configured, try /user/orgs.
	if targetOrg == "" && len(discoveredOrgs) == 0 && userErr == nil {
		if rawOrgs, err := runGHAPI(ghHost, "/user/orgs"); err == nil {
			var orgs []struct {
				Login string `json:"login"`
			}
			if json.Unmarshal([]byte(rawOrgs), &orgs) == nil {
				for _, o := range orgs {
					if o.Login != "" && len(discoveredOrgs) < 3 {
						discoveredOrgs = append(discoveredOrgs, o.Login)
					}
				}
			}
		}
	}

	// 2. GitHub enhanced billing usage API (user + org) & org Copilot seat summary.
	parseBilling := func(raw string, cutoffTS int64) (grossUSD, netUSD, qty float64, items int, bySKU map[string]float64) {
		var doc ghBillingUsageDoc
		if json.Unmarshal([]byte(raw), &doc) != nil {
			return 0, 0, 0, 0, nil
		}
		bySKU = map[string]float64{}
		for _, it := range doc.UsageItems {
			if !isCopilotBillingItem(it.Product, it.SKU) {
				continue
			}
			if cutoffTS > 0 {
				if ts := parseOrgTimestamp(it.Date); ts > 0 && ts < cutoffTS {
					continue
				}
			}
			items++
			grossUSD += it.GrossAmount
			netUSD += it.NetAmount
			qty += it.Quantity
			sku := firstNonEmpty(it.SKU, it.Product)
			if it.GrossAmount > 0 {
				bySKU[sku] += it.GrossAmount
			}
		}
		return round(grossUSD, 2), round(netUSD, 2), round(qty, 1), items, bySKU
	}

	cutoffTS := now - int64(periodDays)*86400
	gotBilling := false

	// Check configured org or up to 1st discovered org (or all configured).
	var orgsToProbe []string
	if targetOrg != "" {
		orgsToProbe = []string{targetOrg}
	} else if len(discoveredOrgs) > 0 {
		limit := len(discoveredOrgs)
		if limit > 2 {
			limit = 2
		}
		orgsToProbe = discoveredOrgs[:limit]
	}

	type copilotOrgProbeResult struct {
		billRaw  string
		billErr  error
		seatsRaw string
		seatsErr error
	}
	orgResults := make([]copilotOrgProbeResult, len(orgsToProbe))

	var copilotWG sync.WaitGroup
	for i, org := range orgsToProbe {
		escOrg := url.PathEscape(org)
		copilotWG.Add(2)
		go func(idx int, ep string) {
			defer restoreTerminalOnPanic()
			defer copilotWG.Done()
			orgResults[idx].billRaw, orgResults[idx].billErr = runGHAPI(ghHost, ep)
		}(i, "/orgs/"+escOrg+"/settings/billing/usage")
		go func(idx int, ep string) {
			defer restoreTerminalOnPanic()
			defer copilotWG.Done()
			orgResults[idx].seatsRaw, orgResults[idx].seatsErr = runGHAPI(ghHost, ep)
		}(i, "/orgs/"+escOrg+"/copilot/billing")
	}
	copilotWG.Wait()

	for i, org := range orgsToProbe {
		res := orgResults[i]
		if res.billErr == nil {
			gross, net, qty, items, bySKU := parseBilling(res.billRaw, cutoffTS)
			if items > 0 {
				gotBilling = true
				gotLive = true
				acc.Org = org
				acc.Source = "billing-api"
				if gross > 0 {
					acc.UsedUSD = gross
					acc.CreditsUsed = round(gross/CopilotUSDPerAIC, 1)
					gotMetered = true
				} else if qty > 0 && !gotMetered {
					acc.CreditsUsed = qty
					acc.UsedUSD = round(qty*CopilotUSDPerAIC, 2)
					gotMetered = true
				}
				if net > 0 {
					acc.OverageUsedUSD = net
				}
				for k, v := range bySKU {
					addOrgModelSpend(&acc, k, v)
				}
			}
		} else if targetOrg != "" {
			appendOrgNote(&acc, fmt.Sprintf("org %s billing API unavailable (requires admin:org/billing scope)", org))
		}

		if res.seatsErr == nil {
			var cb struct {
				PlanType              string `json:"plan_type"`
				SeatManagementSetting string `json:"seat_management_setting"`
				SeatBreakdown         *struct {
					Total             int `json:"total"`
					ActiveThisCycle   int `json:"active_this_cycle"`
					InactiveThisCycle int `json:"inactive_this_cycle"`
				} `json:"seat_breakdown"`
			}
			if json.Unmarshal([]byte(res.seatsRaw), &cb) == nil && (cb.PlanType != "" || cb.SeatBreakdown != nil) {
				gotLive = true
				acc.Org = org
				if acc.Plan == "" && cb.PlanType != "" {
					acc.Plan = cb.PlanType
				}
				if cb.SeatBreakdown != nil && cb.SeatBreakdown.Total > 0 {
					appendOrgNote(&acc, fmt.Sprintf("%s seats: %d/%d active", org, cb.SeatBreakdown.ActiveThisCycle, cb.SeatBreakdown.Total))
				}
			}
		}
		if gotBilling {
			break
		}
	}

	// Check personal user billing usage API lazily only when org billing did not succeed (graceful on 403/404).
	if !gotBilling && acc.Account != "" {
		if rawUserBill, err := runGHAPI(ghHost, "/users/"+url.PathEscape(acc.Account)+"/settings/billing/usage"); err == nil {
			gross, net, qty, items, bySKU := parseBilling(rawUserBill, cutoffTS)
			if items > 0 {
				gotBilling = true
				acc.Source = "billing-api"
				if gross > 0 && !gotMetered {
					acc.UsedUSD = gross
					acc.CreditsUsed = round(gross/CopilotUSDPerAIC, 1)
					gotMetered = true
				} else if qty > 0 && !gotMetered {
					acc.CreditsUsed = qty
					acc.UsedUSD = round(qty*CopilotUSDPerAIC, 2)
					gotMetered = true
				}
				if net > 0 {
					acc.OverageUsedUSD = net
				}
				for k, v := range bySKU {
					addOrgModelSpend(&acc, k, v)
				}
			}
		}
	}

	// 3. Local log-derived Copilot AIC rollup (copilot + vscode-copilot USD / $0.01).
	localUSD, localAIC := CopilotLocalAICRollup(localSpendUSD)
	if !gotMetered && localUSD > 0 {
		acc.UsedUSD = localUSD
		acc.CreditsUsed = localAIC
		if !gotLive {
			acc.Source = "local-log"
		}
		appendOrgNote(&acc, fmt.Sprintf("local %dd logs: $%.2f (~%.0f AIC at $0.01/AIC)", periodDays, localUSD, localAIC))
		gotMetered = true
	} else if gotMetered && localUSD > 0 {
		appendOrgNote(&acc, fmt.Sprintf("local %dd logs: $%.2f (~%.0f AIC)", periodDays, localUSD, localAIC))
	}

	// Reconcile configured allowance / grant if set.
	if acc.CreditsLimit > 0 && acc.GrantUSD == 0 {
		acc.GrantUSD = round(acc.CreditsLimit*CopilotUSDPerAIC, 2)
	}
	if acc.GrantUSD > 0 && acc.CreditsLimit == 0 {
		acc.CreditsLimit = round(acc.GrantUSD/CopilotUSDPerAIC, 1)
	}
	if acc.GrantUSD > 0 && acc.RemainingUSD == 0 && acc.CreditsRemaining == 0 {
		acc.RemainingUSD = round(math.Max(0, acc.GrantUSD-acc.UsedUSD), 2)
		acc.CreditsRemaining = round(acc.RemainingUSD/CopilotUSDPerAIC, 1)
	}

	roundOrgModelMap(acc.ByModel)
	switch {
	case gotLive || gotMetered:
		acc.Status = "ok"
	case acc.GrantUSD > 0:
		acc.Status = "info"
		acc.Source = "config"
	default:
		acc.Status = "unavailable"
		if userErr != nil {
			acc.Error = fmt.Sprintf("copilot credits unavailable: %v", userErr)
		} else {
			acc.Note = "no Copilot credit data found (authenticate with gh auth login)"
		}
	}
	return acc
}

// ---------------------------------------------------------------- Provider 2: Anthropic / Claude

func resolveAPIKeyFromEnv(cfg *OrgCreditEntryConfig, defaultEnv string) (key, envName string) {
	if cfg != nil && cfg.APIKeyEnv != "" {
		return strings.TrimSpace(os.Getenv(cfg.APIKeyEnv)), cfg.APIKeyEnv
	}
	return strings.TrimSpace(os.Getenv(defaultEnv)), defaultEnv
}

func fetchAnthropicAdminCosts(apiKey string, periodDays int, now int64) (usedUSD, last7dUSD float64, byModel map[string]float64, err error) {
	if periodDays <= 0 {
		periodDays = DefaultOrgCreditsDays
	}
	nowUTC := time.Unix(now, 0).UTC()
	todayStart := time.Date(nowUTC.Year(), nowUTC.Month(), nowUTC.Day(), 0, 0, 0, 0, time.UTC)
	start := todayStart.AddDate(0, 0, -(periodDays - 1))
	end := todayStart.AddDate(0, 0, 1)
	sevenDayCutoff := todayStart.AddDate(0, 0, -6).Unix()

	headers := map[string]string{
		"anthropic-version": "2023-06-01",
		"x-api-key":         apiKey,
		"Accept":            "application/json",
		"User-Agent":        "agent-coord",
	}

	type costChunk struct {
		start time.Time
		end   time.Time
	}
	var chunks []costChunk
	for cs := start; cs.Before(end); {
		ce := cs.AddDate(0, 0, anthropicCostChunkDays)
		if ce.After(end) {
			ce = end
		}
		chunks = append(chunks, costChunk{start: cs, end: ce})
		cs = ce
	}

	type chunkResult struct {
		usedUSD   float64
		last7dUSD float64
		byModel   map[string]float64
		err       error
	}

	fetchChunk := func(ctx context.Context, ch costChunk) chunkResult {
		res := chunkResult{byModel: map[string]float64{}}
		page := ""
		seenPages := map[string]bool{}
		for iter := 0; iter < orgCreditsMaxPages; iter++ {
			if ctx.Err() != nil {
				res.err = ctx.Err()
				return res
			}
			q := url.Values{}
			q.Set("starting_at", ch.start.Format(time.RFC3339))
			q.Set("ending_at", ch.end.Format(time.RFC3339))
			q.Set("bucket_width", "1d")
			q.Set("limit", "31")
			q.Add("group_by[]", "description")
			if page != "" {
				q.Set("page", page)
			}
			endpoint := "https://api.anthropic.com/v1/organizations/cost_report?" + q.Encode()
			code, body, reqErr := orgHTTPGetCtx(ctx, orgCreditsProbeTimeout, endpoint, headers)
			if reqErr != nil {
				res.err = reqErr
				return res
			}
			if code != http.StatusOK {
				res.err = fmt.Errorf("cost_report HTTP %d", code)
				return res
			}
			var resp struct {
				Data []struct {
					StartingAt string `json:"starting_at"`
					EndingAt   string `json:"ending_at"`
					Results    []struct {
						Currency    string `json:"currency"`
						Amount      any    `json:"amount"` // decimal string in cents (lowest USD unit)
						Description string `json:"description"`
						CostType    string `json:"cost_type"`
					} `json:"results"`
				} `json:"data"`
				HasMore  bool   `json:"has_more"`
				NextPage string `json:"next_page"`
			}
			if err := json.Unmarshal(body, &resp); err != nil {
				res.err = fmt.Errorf("cost_report decode: %w", err)
				return res
			}
			for _, bucket := range resp.Data {
				bStart := parseOrgTimestamp(bucket.StartingAt)
				for _, r := range bucket.Results {
					cents, ok := orgParseFloat(r.Amount)
					if !ok || cents <= 0 {
						continue
					}
					usd := cents / 100.0
					res.usedUSD += usd
					if bStart >= sevenDayCutoff {
						res.last7dUSD += usd
					}
					label := firstNonEmpty(strings.TrimSpace(r.Description), strings.TrimSpace(r.CostType))
					if label == "" {
						label = "Claude API"
					}
					res.byModel[label] += usd
				}
			}
			if !resp.HasMore || strings.TrimSpace(resp.NextPage) == "" {
				break
			}
			next := strings.TrimSpace(resp.NextPage)
			if seenPages[next] {
				break
			}
			seenPages[next] = true
			page = next
		}
		return res
	}

	results := make([]chunkResult, len(chunks))
	if len(chunks) == 1 {
		results[0] = fetchChunk(context.Background(), chunks[0])
	} else {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		workers := min(len(chunks), anthropicCostChunkConcurrency)
		jobs := make(chan int, len(chunks))
		for i := range chunks {
			jobs <- i
		}
		close(jobs)
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer restoreTerminalOnPanic()
				defer wg.Done()
				for idx := range jobs {
					if ctx.Err() != nil {
						return
					}
					r := fetchChunk(ctx, chunks[idx])
					results[idx] = r
					if r.err != nil {
						cancel()
						return
					}
				}
			}()
		}
		wg.Wait()
	}

	byModel = map[string]float64{}
	var firstCancelErr error
	for _, r := range results {
		if r.err != nil {
			if errors.Is(r.err, context.Canceled) {
				if firstCancelErr == nil {
					firstCancelErr = r.err
				}
				continue
			}
			return 0, 0, nil, r.err
		}
	}
	if firstCancelErr != nil {
		return 0, 0, nil, firstCancelErr
	}
	for _, r := range results {
		usedUSD += r.usedUSD
		last7dUSD += r.last7dUSD
		for k, v := range r.byModel {
			byModel[k] += v
		}
	}
	roundOrgModelMap(byModel)
	return round(usedUSD, 2), round(last7dUSD, 2), byModel, nil
}

func fetchAnthropicAdminMessagesSummary(apiKey string, periodDays int, now int64) (totalTokens int64, models []string, err error) {
	if periodDays <= 0 {
		periodDays = DefaultOrgCreditsDays
	}
	nowUTC := time.Unix(now, 0).UTC()
	todayStart := time.Date(nowUTC.Year(), nowUTC.Month(), nowUTC.Day(), 0, 0, 0, 0, time.UTC)
	start := todayStart.AddDate(0, 0, -(periodDays - 1))
	end := todayStart.AddDate(0, 0, 1)

	q := url.Values{}
	q.Set("starting_at", start.Format(time.RFC3339))
	q.Set("ending_at", end.Format(time.RFC3339))
	q.Set("bucket_width", "1d")
	q.Set("limit", "31")
	q.Add("group_by[]", "model")

	headers := map[string]string{
		"anthropic-version": "2023-06-01",
		"x-api-key":         apiKey,
		"Accept":            "application/json",
		"User-Agent":        "agent-coord",
	}
	code, body, reqErr := orgHTTPGet(orgCreditsProbeTimeout, "https://api.anthropic.com/v1/organizations/usage_report/messages?"+q.Encode(), headers)
	if reqErr != nil {
		return 0, nil, reqErr
	}
	if code != http.StatusOK {
		return 0, nil, fmt.Errorf("usage_report/messages HTTP %d", code)
	}
	var resp struct {
		Data []struct {
			Results []struct {
				Model                string `json:"model"`
				UncachedInputTokens  int64  `json:"uncached_input_tokens"`
				CacheReadInputTokens int64  `json:"cache_read_input_tokens"`
				OutputTokens         int64  `json:"output_tokens"`
				CacheCreation        *struct {
					Ephemeral1H int64 `json:"ephemeral_1h_input_tokens"`
					Ephemeral5M int64 `json:"ephemeral_5m_input_tokens"`
				} `json:"cache_creation"`
			} `json:"results"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return 0, nil, err
	}
	seen := map[string]bool{}
	for _, b := range resp.Data {
		for _, r := range b.Results {
			tok := r.UncachedInputTokens + r.CacheReadInputTokens + r.OutputTokens
			if r.CacheCreation != nil {
				tok += r.CacheCreation.Ephemeral1H + r.CacheCreation.Ephemeral5M
			}
			totalTokens += tok
			if m := strings.TrimSpace(r.Model); m != "" && !seen[m] {
				seen[m] = true
				models = append(models, m)
			}
		}
	}
	sort.Strings(models)
	return totalTokens, models, nil
}

func fetchOrgClaudeOAuthProfile(token string) ([]byte, error) {
	headers := map[string]string{
		"Authorization":  "Bearer " + token,
		"anthropic-beta": "oauth-2025-04-20",
		"Accept":         "application/json",
		"User-Agent":     "claude-code/2.1.0",
	}
	code, body, err := orgHTTPGet(orgCreditsProbeTimeout, "https://api.anthropic.com/api/oauth/profile", headers)
	if err != nil {
		return nil, err
	}
	if code != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", code)
	}
	return body, nil
}

func fetchOrgClaudeOAuthUsage(token string) ([]byte, error) {
	doReq := func(endpoint, ua string) (int, []byte, error) {
		return orgHTTPGet(orgCreditsProbeTimeout, endpoint, map[string]string{
			"Authorization":  "Bearer " + token,
			"anthropic-beta": "oauth-2025-04-20",
			"Accept":         "application/json",
			"User-Agent":     ua,
		})
	}
	code, body, err := doReq("https://api.anthropic.com/api/oauth/usage?cedar_ember=1", "claude-cli/2.1.0 (external, cli)")
	if err == nil && (code == http.StatusBadRequest || code == http.StatusForbidden) {
		code, body, err = doReq("https://api.anthropic.com/api/oauth/usage", "claude-code/2.1.0")
	}
	if err != nil {
		return nil, err
	}
	if code != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", code)
	}
	return body, nil
}

func parseClaudeOAuthProfileJSON(raw []byte, acc *OrgCreditAccount) bool {
	var doc struct {
		Email   string `json:"email"`
		Account *struct {
			Email        string `json:"email"`
			EmailAddress string `json:"email_address"`
		} `json:"account"`
		Organization *struct {
			Name                  string `json:"name"`
			OrganizationType      string `json:"organization_type"`
			RateLimitTier         string `json:"rate_limit_tier"`
			PlanDisplayName       string `json:"plan_display_name"`
			SubscriptionStatus    string `json:"subscription_status"`
			HasExtraUsageEnabled  bool   `json:"has_extra_usage_enabled"`
			PlanEndingAt          any    `json:"plan_ending_at"`
			PlanEndingBefore      any    `json:"plan_ending_before"`
			PlanExpiresAt         any    `json:"plan_expires_at"`
			SubscriptionExpiresAt any    `json:"subscription_expires_at"`
			CurrentPeriodEnd      any    `json:"current_period_end"`
			ClaudeCodeTrialEndsAt any    `json:"claude_code_trial_ends_at"`
		} `json:"organization"`
		PlanEndingAt          any `json:"plan_ending_at"`
		PlanEndingBefore      any `json:"plan_ending_before"`
		PlanExpiresAt         any `json:"plan_expires_at"`
		SubscriptionExpiresAt any `json:"subscription_expires_at"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return false
	}
	if acc.Account == "" {
		if doc.Account != nil {
			acc.Account = firstNonEmpty(doc.Account.Email, doc.Account.EmailAddress)
		}
		if acc.Account == "" {
			acc.Account = doc.Email
		}
	}
	if doc.Organization != nil {
		if acc.Org == "" && doc.Organization.Name != "" {
			acc.Org = doc.Organization.Name
		}
		if acc.Plan == "" {
			acc.Plan = firstNonEmpty(doc.Organization.PlanDisplayName, firstNonEmpty(doc.Organization.RateLimitTier, doc.Organization.OrganizationType))
		}
		if doc.Organization.HasExtraUsageEnabled {
			acc.OverageEnabled = true
		}
		for _, cand := range []any{
			doc.Organization.PlanExpiresAt,
			doc.Organization.PlanEndingAt,
			doc.Organization.PlanEndingBefore,
			doc.Organization.SubscriptionExpiresAt,
			doc.Organization.CurrentPeriodEnd,
			doc.Organization.ClaudeCodeTrialEndsAt,
		} {
			if ts := parseOrgTimestamp(cand); ts > 0 && acc.PlanExpiresAt == 0 {
				acc.PlanExpiresAt = ts
			}
		}
	}
	for _, cand := range []any{doc.PlanExpiresAt, doc.PlanEndingAt, doc.PlanEndingBefore, doc.SubscriptionExpiresAt} {
		if ts := parseOrgTimestamp(cand); ts > 0 && acc.PlanExpiresAt == 0 {
			acc.PlanExpiresAt = ts
		}
	}
	return acc.Account != "" || acc.Org != "" || acc.Plan != "" || acc.PlanExpiresAt > 0
}

func parseClaudeOAuthCreditsJSON(raw []byte, acc *OrgCreditAccount, now int64) bool {
	var doc struct {
		ExtraUsage *struct {
			IsEnabled         bool     `json:"is_enabled"`
			MonthlyLimit      *float64 `json:"monthly_limit"`
			UsedCredits       *float64 `json:"used_credits"`
			Currency          string   `json:"currency"`
			DecimalPlaces     *int     `json:"decimal_places"`
			SpendLimitReached bool     `json:"spend_limit_reached"`
		} `json:"extra_usage"`
		Spend *struct {
			Enabled bool `json:"enabled"`
			Used    *struct {
				AmountMinor float64 `json:"amount_minor"`
				Currency    string  `json:"currency"`
				Exponent    int     `json:"exponent"`
			} `json:"used"`
			Limit *struct {
				AmountMinor float64 `json:"amount_minor"`
				Exponent    int     `json:"exponent"`
			} `json:"limit"`
			Balance *struct {
				AmountMinor float64 `json:"amount_minor"`
				Exponent    int     `json:"exponent"`
			} `json:"balance"`
		} `json:"spend"`
		PromoCredits *struct {
			Remaining   *float64 `json:"remaining"`
			AmountMinor *float64 `json:"amount_minor"`
			Exponent    int      `json:"exponent"`
			ExpiresAt   any      `json:"expires_at"`
			EndsAt      any      `json:"ends_at"`
		} `json:"promo_credits"`
		// Cloud credits ("iguana_necktie") reported in USD dollars.
		CloudCredits *struct {
			LimitDollars     float64 `json:"limit_dollars"`
			UsedDollars      float64 `json:"used_dollars"`
			RemainingDollars float64 `json:"remaining_dollars"`
			ResetsAt         any     `json:"resets_at"`
			LockedReason     string  `json:"locked_reason"`
		} `json:"iguana_necktie"`
		// Limit Reset Credits ("cedar_ember"). Never decode grant redemption IDs!
		CedarEmber *struct {
			Eligible bool `json:"eligible"`
			Grants   []struct {
				ResetsLeft int `json:"resets_left"`
				StartsAt   any `json:"starts_at"`
				EndsAt     any `json:"ends_at"`
			} `json:"grants"`
		} `json:"cedar_ember"`
		PlanExpiresAt    any `json:"plan_expires_at"`
		PlanEndingAt     any `json:"plan_ending_at"`
		PlanEndingBefore any `json:"plan_ending_before"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return false
	}

	minorToMajor := func(minor float64, exp int) float64 {
		if exp <= 0 {
			exp = 2
		}
		return round(minor/math.Pow10(exp), 2)
	}

	found := false

	for _, cand := range []any{doc.PlanExpiresAt, doc.PlanEndingAt, doc.PlanEndingBefore} {
		if ts := parseOrgTimestamp(cand); ts > 0 && acc.PlanExpiresAt == 0 {
			acc.PlanExpiresAt = ts
			found = true
		}
	}

	if doc.ExtraUsage != nil {
		found = true
		if doc.ExtraUsage.IsEnabled {
			acc.OverageEnabled = true
		}
		exp := 2
		if doc.ExtraUsage.DecimalPlaces != nil && *doc.ExtraUsage.DecimalPlaces > 0 {
			exp = *doc.ExtraUsage.DecimalPlaces
		}
		if doc.ExtraUsage.UsedCredits != nil && *doc.ExtraUsage.UsedCredits > 0 {
			acc.OverageUsedUSD = minorToMajor(*doc.ExtraUsage.UsedCredits, exp)
		}
		if doc.ExtraUsage.MonthlyLimit != nil && *doc.ExtraUsage.MonthlyLimit > 0 {
			acc.OverageLimitUSD = minorToMajor(*doc.ExtraUsage.MonthlyLimit, exp)
		}
		if doc.ExtraUsage.Currency != "" && acc.CreditsUnit == "" {
			acc.CreditsUnit = doc.ExtraUsage.Currency
		}
		if doc.ExtraUsage.SpendLimitReached {
			appendOrgNote(acc, "extra usage spend limit reached")
		}
	}

	if doc.Spend != nil {
		found = true
		if doc.Spend.Enabled {
			acc.OverageEnabled = true
		}
		if doc.Spend.Used != nil && doc.Spend.Used.AmountMinor > 0 {
			acc.OverageUsedUSD = minorToMajor(doc.Spend.Used.AmountMinor, doc.Spend.Used.Exponent)
			if doc.Spend.Used.Currency != "" && acc.CreditsUnit == "" {
				acc.CreditsUnit = doc.Spend.Used.Currency
			}
		}
		if doc.Spend.Limit != nil && doc.Spend.Limit.AmountMinor > 0 {
			acc.OverageLimitUSD = minorToMajor(doc.Spend.Limit.AmountMinor, doc.Spend.Limit.Exponent)
		}
		if doc.Spend.Balance != nil && doc.Spend.Balance.AmountMinor > 0 {
			bal := minorToMajor(doc.Spend.Balance.AmountMinor, doc.Spend.Balance.Exponent)
			acc.RemainingUSD = bal
			acc.CreditsRemaining = bal
			if acc.CreditsUnit == "" {
				acc.CreditsUnit = "USD"
			}
		}
	}

	if doc.CloudCredits != nil && doc.CloudCredits.LimitDollars > 0 && strings.TrimSpace(doc.CloudCredits.LockedReason) == "" {
		found = true
		rem := doc.CloudCredits.RemainingDollars
		if rem == 0 && doc.CloudCredits.UsedDollars > 0 {
			rem = math.Max(0, doc.CloudCredits.LimitDollars-doc.CloudCredits.UsedDollars)
		}
		used := round(math.Max(0, doc.CloudCredits.LimitDollars-rem), 2)
		acc.GrantUSD = round(doc.CloudCredits.LimitDollars, 2)
		acc.UsedUSD = used
		acc.RemainingUSD = round(rem, 2)
		acc.CreditsUnit = "USD"
		if exp := parseOrgTimestamp(doc.CloudCredits.ResetsAt); exp > 0 && acc.CreditExpiresAt == 0 {
			acc.CreditExpiresAt = exp
		}
	}

	if doc.PromoCredits != nil {
		var bal float64
		if doc.PromoCredits.Remaining != nil && *doc.PromoCredits.Remaining > 0 {
			bal = round(*doc.PromoCredits.Remaining, 2)
		} else if doc.PromoCredits.AmountMinor != nil && *doc.PromoCredits.AmountMinor > 0 {
			bal = minorToMajor(*doc.PromoCredits.AmountMinor, doc.PromoCredits.Exponent)
		}
		if bal > 0 {
			found = true
			acc.RemainingUSD = round(acc.RemainingUSD+bal, 2)
			if acc.CreditsUnit == "" {
				acc.CreditsUnit = "USD"
			}
			if exp := parseOrgTimestamp(firstNonNil(doc.PromoCredits.ExpiresAt, doc.PromoCredits.EndsAt)); exp > 0 && acc.CreditExpiresAt == 0 {
				acc.CreditExpiresAt = exp
			}
		}
	}

	if doc.CedarEmber != nil && doc.CedarEmber.Eligible {
		avail := 0
		var nextExp int64
		for _, g := range doc.CedarEmber.Grants {
			if g.ResetsLeft <= 0 || g.ResetsLeft > 50 {
				continue
			}
			startsAt := parseOrgTimestamp(g.StartsAt)
			endsAt := parseOrgTimestamp(g.EndsAt)
			if startsAt > 0 && startsAt > now {
				continue
			}
			if endsAt > 0 && endsAt <= now {
				continue
			}
			avail += g.ResetsLeft
			if endsAt > 0 && (nextExp == 0 || endsAt < nextExp) {
				nextExp = endsAt
			}
		}
		if avail > 0 {
			found = true
			acc.ResetCreditsAvail = avail
			acc.ResetCreditsExpiry = nextExp
		}
	}

	if acc.OverageUsedUSD > 0 && acc.UsedUSD == 0 {
		acc.UsedUSD = acc.OverageUsedUSD
	}
	if acc.CreditsUnit == "" && (acc.GrantUSD > 0 || acc.UsedUSD > 0 || acc.RemainingUSD > 0 || acc.OverageLimitUSD > 0) {
		acc.CreditsUnit = "USD"
	}
	return found
}

func firstNonNil(a, b any) any {
	if a != nil {
		return a
	}
	return b
}

func probeClaudeOrgCredits(name string, cfg *OrgCreditEntryConfig, localSpendUSD map[string]float64, periodDays int, now int64) OrgCreditAccount {
	acc := OrgCreditAccount{
		Name:        name,
		Provider:    "claude",
		Status:      "unavailable",
		Source:      "live",
		FetchedAt:   now,
		CreditsUnit: "USD",
		PeriodDays:  periodDays,
		PeriodLabel: fmt.Sprintf("%dd", periodDays),
	}
	claudeDir := ""
	if cfg != nil {
		claudeDir = cfg.ConfigDir
		acc.Org = cfg.Org
		if cfg.GrantUSD > 0 {
			acc.GrantUSD = cfg.GrantUSD
		}
		if cfg.ExpiresAtUnix > 0 {
			acc.CreditExpiresAt = cfg.ExpiresAtUnix
		}
		if cfg.Note != "" {
			appendOrgNote(&acc, cfg.Note)
		}
	}

	// 1. Anthropic Admin API (cost_report + usage_report/messages) if admin key is in env.
	adminKey, keyEnv := resolveAPIKeyFromEnv(cfg, "ANTHROPIC_ADMIN_API_KEY")
	if adminKey != "" {
		usedUSD, last7dUSD, byModel, err := fetchAnthropicAdminCosts(adminKey, periodDays, now)
		if err != nil {
			acc.Status = "error"
			acc.Source = "admin-api"
			acc.Error = fmt.Sprintf("anthropic admin API (%s): %v", keyEnv, err)
			return acc
		}
		acc.Source = "admin-api"
		acc.Status = "ok"
		acc.UsedUSD = usedUSD
		acc.ByModel = byModel
		if periodDays >= 14 {
			appendOrgNote(&acc, fmt.Sprintf("7d spend: $%.2f", last7dUSD))
		}
		if totalTok, models, merr := fetchAnthropicAdminMessagesSummary(adminKey, periodDays, now); merr == nil && totalTok > 0 {
			appendOrgNote(&acc, fmt.Sprintf("%d models, %s tokens", len(models), humanTokens(totalTok)))
		}
		if acc.GrantUSD > 0 {
			acc.RemainingUSD = round(math.Max(0, acc.GrantUSD-acc.UsedUSD), 2)
		}
		return acc
	}

	// 2. Passive Claude auth status + OAuth profile & usage/extra-credits metadata.
	gotAuth := false
	if raw, err := orgCreditsRunCmd(orgCreditsProbeTimeout, envWithOverride("CLAUDE_CONFIG_DIR", claudeDir), "claude", "auth", "status"); err == nil {
		var auth struct {
			LoggedIn         bool   `json:"loggedIn"`
			Email            string `json:"email"`
			OrgName          string `json:"orgName"`
			SubscriptionType string `json:"subscriptionType"`
			PlanTier         string `json:"planTier"`
		}
		if json.Unmarshal([]byte(raw), &auth) == nil && auth.LoggedIn {
			gotAuth = true
			acc.Account = auth.Email
			if acc.Org == "" {
				acc.Org = auth.OrgName
			}
			acc.Plan = firstNonEmpty(auth.PlanTier, auth.SubscriptionType)
		}
	}

	gotOAuth := false
	if tok := orgCreditsClaudeToken(claudeDir); tok != "" {
		if profRaw, err := fetchOrgClaudeOAuthProfile(tok); err == nil {
			if parseClaudeOAuthProfileJSON(profRaw, &acc) {
				gotOAuth = true
			}
		}
		if usageRaw, err := fetchOrgClaudeOAuthUsage(tok); err == nil {
			if parseClaudeOAuthCreditsJSON(usageRaw, &acc, now) {
				gotOAuth = true
			}
		}
	}

	// 3. Configured [org.credits.*] grant tracking (subtract local Claude usage when no admin key).
	if cfg != nil && cfg.GrantUSD > 0 {
		localUSD := round(localSpendUSD["claude"], 2)
		if acc.UsedUSD == 0 && localUSD > 0 {
			acc.UsedUSD = localUSD
			appendOrgNote(&acc, fmt.Sprintf("deducted local %dd claude usage ($%.2f)", periodDays, localUSD))
		}
		acc.GrantUSD = cfg.GrantUSD
		acc.RemainingUSD = round(math.Max(0, acc.GrantUSD-acc.UsedUSD), 2)
		if cfg.ExpiresAtUnix > 0 {
			acc.CreditExpiresAt = cfg.ExpiresAtUnix
		}
		if gotOAuth {
			acc.Source = "oauth-api"
		} else if localUSD > 0 {
			acc.Source = "local-log"
		} else {
			acc.Source = "config"
		}
		acc.Status = "ok"
		return acc
	}

	switch {
	case gotOAuth:
		acc.Source = "oauth-api"
		acc.Status = "ok"
		if !acc.OverageEnabled && acc.GrantUSD == 0 && acc.RemainingUSD == 0 && acc.ResetCreditsAvail == 0 {
			appendOrgNote(&acc, "extra usage off; set ANTHROPIC_ADMIN_API_KEY for org API spend")
		}
	case gotAuth:
		acc.Source = "live"
		acc.Status = "info"
		appendOrgNote(&acc, "subscription active; set ANTHROPIC_ADMIN_API_KEY for org API spend")
	default:
		acc.Status = "unavailable"
		acc.Note = "set ANTHROPIC_ADMIN_API_KEY or configure [org.credits.<name>] for Claude org/credit tracking"
	}
	return acc
}

// ---------------------------------------------------------------- Provider 3: OpenAI / Codex

func fetchOpenAIAdminCosts(apiKey string, periodDays int, now int64) (usedUSD, last7dUSD float64, byModel map[string]float64, err error) {
	if periodDays <= 0 {
		periodDays = DefaultOrgCreditsDays
	}
	nowUTC := time.Unix(now, 0).UTC()
	todayStart := time.Date(nowUTC.Year(), nowUTC.Month(), nowUTC.Day(), 0, 0, 0, 0, time.UTC)
	startUnix := todayStart.AddDate(0, 0, -(periodDays - 1)).Unix()
	endUnix := todayStart.AddDate(0, 0, 1).Unix()
	sevenDayCutoff := todayStart.AddDate(0, 0, -6).Unix()

	headers := map[string]string{
		"Authorization": "Bearer " + apiKey,
		"Accept":        "application/json",
		"User-Agent":    "agent-coord",
	}
	if orgID := strings.TrimSpace(os.Getenv("OPENAI_ORGANIZATION_ID")); orgID != "" {
		headers["OpenAI-Organization"] = orgID
	}
	projectID := strings.TrimSpace(os.Getenv("OPENAI_PROJECT_ID"))

	type openaiCostChunk struct {
		start int64
		end   int64
		days  int
	}
	var chunks []openaiCostChunk
	// OpenAI costs API allows up to 31 daily buckets per query; chunk if periodDays > 31.
	for chunkStart := startUnix; chunkStart < endUnix; {
		chunkDays := int((endUnix - chunkStart) / 86400)
		if chunkDays > 31 {
			chunkDays = 31
		}
		if chunkDays < 1 {
			chunkDays = 1
		}
		chunkEnd := chunkStart + int64(chunkDays)*86400
		if chunkEnd > endUnix {
			chunkEnd = endUnix
		}
		chunks = append(chunks, openaiCostChunk{start: chunkStart, end: chunkEnd, days: chunkDays})
		chunkStart = chunkEnd
	}

	type openaiChunkResult struct {
		usedUSD   float64
		last7dUSD float64
		byModel   map[string]float64
		err       error
	}
	results := make([]openaiChunkResult, len(chunks))
	var failed atomic.Bool

	fetchChunk := func(ch openaiCostChunk) openaiChunkResult {
		var res openaiChunkResult
		res.byModel = map[string]float64{}
		page := ""
		seenPages := map[string]bool{}
		for iter := 0; iter < orgCreditsMaxPages; iter++ {
			if failed.Load() {
				return res
			}
			q := url.Values{}
			q.Set("start_time", strconv.FormatInt(ch.start, 10))
			q.Set("end_time", strconv.FormatInt(ch.end, 10))
			q.Set("bucket_width", "1d")
			q.Set("limit", strconv.Itoa(ch.days))
			q.Set("group_by", "line_item")
			if projectID != "" {
				q.Set("project_ids", projectID)
			}
			if page != "" {
				q.Set("page", page)
			}
			endpoint := "https://api.openai.com/v1/organization/costs?" + q.Encode()
			code, body, reqErr := orgHTTPGet(orgCreditsProbeTimeout, endpoint, headers)
			if reqErr != nil {
				res.err = reqErr
				failed.Store(true)
				return res
			}
			if code != http.StatusOK {
				res.err = fmt.Errorf("organization/costs HTTP %d", code)
				failed.Store(true)
				return res
			}
			var resp struct {
				Data []struct {
					StartTime int64 `json:"start_time"`
					EndTime   int64 `json:"end_time"`
					Results   []struct {
						LineItem string `json:"line_item"`
						Amount   *struct {
							Value    any    `json:"value"`
							Currency string `json:"currency"`
						} `json:"amount"`
					} `json:"results"`
				} `json:"data"`
				HasMore  bool   `json:"has_more"`
				NextPage string `json:"next_page"`
			}
			if err := json.Unmarshal(body, &resp); err != nil {
				res.err = fmt.Errorf("organization/costs decode: %w", err)
				failed.Store(true)
				return res
			}
			for _, b := range resp.Data {
				for _, r := range b.Results {
					if r.Amount == nil {
						continue
					}
					val, ok := orgParseFloat(r.Amount.Value)
					if !ok || val <= 0 {
						continue
					}
					res.usedUSD += val
					if b.StartTime >= sevenDayCutoff {
						res.last7dUSD += val
					}
					line := strings.TrimSpace(r.LineItem)
					if line == "" {
						line = "API"
					}
					res.byModel[line] += val
				}
			}
			if !resp.HasMore || strings.TrimSpace(resp.NextPage) == "" {
				break
			}
			next := strings.TrimSpace(resp.NextPage)
			if seenPages[next] {
				break
			}
			seenPages[next] = true
			page = next
		}
		return res
	}

	if len(chunks) <= 1 {
		for i, ch := range chunks {
			results[i] = fetchChunk(ch)
		}
	} else {
		const maxWorkers = 6
		workers := len(chunks)
		if workers > maxWorkers {
			workers = maxWorkers
		}
		jobs := make(chan int, len(chunks))
		for i := range chunks {
			jobs <- i
		}
		close(jobs)
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer restoreTerminalOnPanic()
				defer wg.Done()
				for idx := range jobs {
					if failed.Load() {
						return
					}
					results[idx] = fetchChunk(chunks[idx])
				}
			}()
		}
		wg.Wait()
	}

	byModel = map[string]float64{}
	for _, r := range results {
		if r.err != nil {
			return 0, 0, nil, r.err
		}
		usedUSD += r.usedUSD
		last7dUSD += r.last7dUSD
		for k, v := range r.byModel {
			byModel[k] += v
		}
	}
	roundOrgModelMap(byModel)
	return round(usedUSD, 2), round(last7dUSD, 2), byModel, nil
}

func fetchOrgCodexWhamUsage(token, accountID string) ([]byte, error) {
	headers := map[string]string{
		"Authorization": "Bearer " + token,
		"Accept":        "application/json",
		"User-Agent":    "agent-coord",
	}
	if accountID != "" {
		headers["ChatGPT-Account-Id"] = accountID
	}
	code, body, err := orgHTTPGet(orgCreditsProbeTimeout, "https://chatgpt.com/backend-api/wham/usage", headers)
	if err != nil {
		return nil, err
	}
	if code != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", code)
	}
	return body, nil
}

func parseCodexWhamCreditsJSON(raw []byte, acc *OrgCreditAccount) bool {
	type spendLimit struct {
		Limit    *float64 `json:"limit"`
		Used     *float64 `json:"used"`
		ResetsAt int64    `json:"resets_at"`
		ResetAt  int64    `json:"reset_at"`
	}
	var doc struct {
		AccountID string `json:"account_id"`
		Email     string `json:"email"`
		PlanType  string `json:"plan_type"`
		Credits   *struct {
			HasCredits          bool `json:"has_credits"`
			Unlimited           bool `json:"unlimited"`
			OverageLimitReached bool `json:"overage_limit_reached"`
			Balance             any  `json:"balance"`
		} `json:"credits"`
		RateLimit *struct {
			IndividualLimit *spendLimit `json:"individual_limit"`
		} `json:"rate_limit"`
		IndividualLimit *spendLimit `json:"individual_limit"`
		SpendControl    *struct {
			Reached         bool        `json:"reached"`
			IndividualLimit *spendLimit `json:"individual_limit"`
		} `json:"spend_control"`
		RateLimitResetCredits *struct {
			Available int `json:"available"`
			ExpiresAt any `json:"expires_at"`
		} `json:"rate_limit_reset_credits"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return false
	}
	if acc.Account == "" {
		acc.Account = firstNonEmpty(doc.Email, doc.AccountID)
	}
	if acc.Plan == "" {
		acc.Plan = doc.PlanType
	}
	ind := doc.IndividualLimit
	if ind == nil && doc.SpendControl != nil {
		ind = doc.SpendControl.IndividualLimit
	}
	if ind == nil && doc.RateLimit != nil {
		ind = doc.RateLimit.IndividualLimit
	}
	if ind != nil && ind.Limit != nil && *ind.Limit > 0 {
		acc.OverageEnabled = true
		acc.CreditsUnit = "credits"
		acc.CreditsLimit = round(*ind.Limit, 2)
		if ind.Used != nil && *ind.Used > 0 {
			acc.CreditsUsed = round(*ind.Used, 2)
		}
		if acc.CreditExpiresAt == 0 {
			if ind.ResetsAt > 0 {
				acc.CreditExpiresAt = ind.ResetsAt
			} else if ind.ResetAt > 0 {
				acc.CreditExpiresAt = ind.ResetAt
			}
		}
	}
	if doc.SpendControl != nil && doc.SpendControl.Reached {
		appendOrgNote(acc, "spend control limit reached")
	}
	if doc.Credits != nil && doc.Credits.HasCredits {
		acc.CreditsUnit = "credits"
		if doc.Credits.Unlimited {
			appendOrgNote(acc, "unlimited Codex credits")
		} else if bal, ok := orgParseFloat(doc.Credits.Balance); ok && bal >= 0 {
			acc.CreditsRemaining = round(bal, 2)
		}
		if doc.Credits.OverageLimitReached {
			appendOrgNote(acc, "overage limit reached")
		}
	}
	if doc.RateLimitResetCredits != nil && doc.RateLimitResetCredits.Available > 0 {
		acc.ResetCreditsAvail = doc.RateLimitResetCredits.Available
		acc.ResetCreditsExpiry = parseOrgTimestamp(doc.RateLimitResetCredits.ExpiresAt)
	}
	return acc.Account != "" || acc.Plan != "" || acc.CreditsRemaining > 0 || acc.CreditsLimit > 0 || acc.CreditsUsed > 0
}

func probeOpenAIOrgCredits(name string, cfg *OrgCreditEntryConfig, localSpendUSD map[string]float64, periodDays int, now int64) OrgCreditAccount {
	acc := OrgCreditAccount{
		Name:        name,
		Provider:    "openai",
		Status:      "unavailable",
		Source:      "live",
		FetchedAt:   now,
		CreditsUnit: "USD",
		PeriodDays:  periodDays,
		PeriodLabel: fmt.Sprintf("%dd", periodDays),
	}
	codexHome := ""
	if cfg != nil {
		codexHome = cfg.CodexHome
		acc.Org = cfg.Org
		if cfg.GrantUSD > 0 {
			acc.GrantUSD = cfg.GrantUSD
		}
		if cfg.ExpiresAtUnix > 0 {
			acc.CreditExpiresAt = cfg.ExpiresAtUnix
		}
		if cfg.Note != "" {
			appendOrgNote(&acc, cfg.Note)
		}
	}

	// 1. OpenAI Org Admin API if admin key is in env.
	adminKey, keyEnv := resolveAPIKeyFromEnv(cfg, "OPENAI_ADMIN_KEY")
	if adminKey != "" {
		usedUSD, last7dUSD, byModel, err := fetchOpenAIAdminCosts(adminKey, periodDays, now)
		if err != nil {
			acc.Status = "error"
			acc.Source = "admin-api"
			acc.Error = fmt.Sprintf("openai admin API (%s): %v", keyEnv, err)
			return acc
		}
		acc.Source = "admin-api"
		acc.Status = "ok"
		acc.UsedUSD = usedUSD
		acc.ByModel = byModel
		if periodDays >= 14 {
			appendOrgNote(&acc, fmt.Sprintf("7d spend: $%.2f", last7dUSD))
		}
		if acc.GrantUSD > 0 {
			acc.RemainingUSD = round(math.Max(0, acc.GrantUSD-acc.UsedUSD), 2)
		}
		return acc
	}

	// 2. ChatGPT/Codex prepaid credits & spend control from local OAuth creds.
	gotOAuth := false
	if tok, aid := orgCreditsCodexCreds(codexHome); tok != "" {
		if body, err := fetchOrgCodexWhamUsage(tok, aid); err == nil {
			if parseCodexWhamCreditsJSON(body, &acc) {
				gotOAuth = true
			}
		}
	}

	// 3. Configured [org.credits.*] grant tracking.
	if cfg != nil && cfg.GrantUSD > 0 {
		localUSD := round(localSpendUSD["codex"], 2)
		if acc.UsedUSD == 0 && localUSD > 0 {
			acc.UsedUSD = localUSD
			appendOrgNote(&acc, fmt.Sprintf("deducted local %dd codex usage ($%.2f)", periodDays, localUSD))
		}
		acc.GrantUSD = cfg.GrantUSD
		acc.RemainingUSD = round(math.Max(0, acc.GrantUSD-acc.UsedUSD), 2)
		if cfg.ExpiresAtUnix > 0 {
			acc.CreditExpiresAt = cfg.ExpiresAtUnix
		}
		if gotOAuth {
			acc.Source = "oauth-api"
		} else if localUSD > 0 {
			acc.Source = "local-log"
		} else {
			acc.Source = "config"
		}
		acc.Status = "ok"
		return acc
	}

	if gotOAuth {
		acc.Source = "oauth-api"
		if acc.CreditsRemaining > 0 || acc.CreditsLimit > 0 || acc.OverageEnabled || acc.ResetCreditsAvail > 0 {
			acc.Status = "ok"
		} else {
			acc.Status = "info"
			appendOrgNote(&acc, "no prepaid credits on ChatGPT account; set OPENAI_ADMIN_KEY for org API spend")
		}
		return acc
	}

	acc.Status = "unavailable"
	acc.Note = "set OPENAI_ADMIN_KEY or configure [org.credits.<name>] for OpenAI org/credit tracking"
	return acc
}

// ---------------------------------------------------------------- Provider 4: Google Cloud / Gemini

func probeGoogleOrgCredits(name string, cfg *OrgCreditEntryConfig, localSpendUSD map[string]float64, periodDays int, now int64) OrgCreditAccount {
	acc := OrgCreditAccount{
		Name:        name,
		Provider:    "google",
		Status:      "unavailable",
		Source:      "config",
		FetchedAt:   now,
		CreditsUnit: "USD",
		PeriodDays:  periodDays,
		PeriodLabel: fmt.Sprintf("%dd", periodDays),
	}
	if cfg != nil {
		acc.Org = cfg.Org
		if cfg.GrantUSD > 0 {
			acc.GrantUSD = cfg.GrantUSD
		}
		if cfg.ExpiresAtUnix > 0 {
			acc.CreditExpiresAt = cfg.ExpiresAtUnix
		}
		if cfg.Note != "" {
			appendOrgNote(&acc, cfg.Note)
		}
	}

	// Non-secret environment discovery.
	if acc.Org == "" {
		acc.Org = firstNonEmpty(
			strings.TrimSpace(os.Getenv("GOOGLE_CLOUD_PROJECT")),
			firstNonEmpty(
				strings.TrimSpace(os.Getenv("GCLOUD_PROJECT")),
				strings.TrimSpace(os.Getenv("GOOGLE_CLOUD_QUOTA_PROJECT")),
			),
		)
	}
	apiKey, keyEnv := resolveAPIKeyFromEnv(cfg, "GEMINI_API_KEY")
	hasAPIKey := apiKey != ""

	// Optional read-only gcloud billing account discovery (fast 3s timeout).
	gotGcloud := false
	if raw, err := orgCreditsRunCmd(orgCreditsGcloudTimeout, nil, "gcloud", "billing", "accounts", "list", "--format=json"); err == nil {
		var accounts []struct {
			DisplayName string `json:"displayName"`
			Open        bool   `json:"open"`
		}
		if json.Unmarshal([]byte(raw), &accounts) == nil && len(accounts) > 0 {
			var openNames []string
			for _, a := range accounts {
				if a.Open && strings.TrimSpace(a.DisplayName) != "" {
					openNames = append(openNames, strings.TrimSpace(a.DisplayName))
				}
			}
			if len(openNames) > 0 {
				gotGcloud = true
				acc.Plan = "GCP Billing"
				if acc.Org == "" {
					acc.Org = openNames[0]
				}
				appendOrgNote(&acc, fmt.Sprintf("open GCP billing: %s", strings.Join(openNames, ", ")))
			}
		}
	}

	// Local Gemini API usage deduction against configured grant (or informational).
	localGemini := round(localSpendUSD["gemini"], 2)
	if acc.GrantUSD > 0 {
		acc.UsedUSD = localGemini
		acc.RemainingUSD = round(math.Max(0, acc.GrantUSD-acc.UsedUSD), 2)
		if localGemini > 0 {
			acc.Source = "local-log"
			appendOrgNote(&acc, fmt.Sprintf("deducted local %dd gemini usage ($%.2f)", periodDays, localGemini))
		} else if gotGcloud {
			acc.Source = "live"
		} else {
			acc.Source = "config"
		}
		acc.Status = "ok"
		return acc
	}

	if gotGcloud {
		acc.Source = "live"
		acc.Status = "info"
		if localGemini > 0 {
			acc.UsedUSD = localGemini
		}
		return acc
	}

	if hasAPIKey || acc.Org != "" {
		acc.Source = "config"
		acc.Status = "info"
		if localGemini > 0 {
			acc.UsedUSD = localGemini
		}
		if hasAPIKey {
			appendOrgNote(&acc, fmt.Sprintf("%s configured; add [org.credits.<name>] with grant_usd to track promo credits", keyEnv))
		} else {
			appendOrgNote(&acc, "GCP project set; add [org.credits.<name>] with grant_usd to track promo credits")
		}
		return acc
	}

	acc.Status = "unavailable"
	acc.Note = "configure [org.credits.<name>] with provider = \"google\" and grant_usd, or authenticate gcloud"
	return acc
}

// ---------------------------------------------------------------- Orchestration

type orgCreditTarget struct {
	name     string
	provider string
	cfg      *OrgCreditEntryConfig
}

func resolveOrgCreditTargets(cfg *OrgCreditConfig, providerFilter string) []orgCreditTarget {
	filter := map[string]bool{}
	if strings.TrimSpace(providerFilter) != "" {
		for _, p := range strings.Split(providerFilter, ",") {
			p = strings.ToLower(strings.TrimSpace(p))
			if p != "" {
				filter[p] = true
				filter[normalizeOrgProvider(p)] = true
			}
		}
	}

	var targets []orgCreditTarget
	seenName := map[string]bool{}
	coveredProvider := map[string]bool{}

	addEntry := func(name string, entry *OrgCreditEntryConfig) {
		if entry == nil || seenName[name] {
			return
		}
		seenName[name] = true
		if len(filter) == 0 || filter[entry.Provider] || filter[strings.ToLower(name)] {
			targets = append(targets, orgCreditTarget{name: name, provider: entry.Provider, cfg: entry})
			coveredProvider[entry.Provider] = true
		}
	}

	if cfg != nil {
		for _, name := range sortedKeys(cfg.Accounts) {
			addEntry(name, cfg.Accounts[name])
		}
		for _, name := range sortedKeys(cfg.Credits) {
			addEntry(name, cfg.Credits[name])
		}
	}

	for _, p := range DefaultOrgCreditProviders {
		if coveredProvider[p] {
			continue
		}
		if len(filter) == 0 || filter[p] {
			targets = append(targets, orgCreditTarget{name: p, provider: p})
		}
	}
	return targets
}

func validOrgCreditTargetProviders(cfg *OrgCreditConfig) map[string]string {
	full := resolveOrgCreditTargets(cfg, "")
	valid := make(map[string]string, len(full))
	for _, t := range full {
		valid[t.name] = t.provider
	}
	return valid
}

func effectiveOrgCreditPeriodDays(tgt orgCreditTarget, baseDays int) int {
	if tgt.cfg != nil && tgt.cfg.PeriodDays > 0 {
		return tgt.cfg.PeriodDays
	}
	return baseDays
}

// CollectOrgCredits probes configured and default org/credit providers in
// parallel, caching non-secret results for 5 minutes in org_credits_cache.json.
func CollectOrgCredits(opts OrgCreditOptions, now int64) OrgCreditReport {
	if now <= 0 {
		now = int64(nowFn())
	}
	cfg := opts.Config
	if cfg == nil {
		cfgPath := opts.ConfigPath
		if cfgPath == "" {
			cfgPath = orgCreditConfigPath()
		}
		cfg = loadOrgCreditConfig(cfgPath)
	}
	ttl := int64(DefaultOrgCreditsCacheTTL)
	if cfg != nil && cfg.CacheTTL > 0 {
		ttl = int64(cfg.CacheTTL)
	}
	periodDays := opts.PeriodDays
	if periodDays <= 0 && cfg != nil && cfg.PeriodDays > 0 {
		periodDays = cfg.PeriodDays
	}
	if periodDays <= 0 {
		periodDays = DefaultOrgCreditsDays
	}
	cacheFile := opts.CachePath
	if cacheFile == "" {
		cacheFile = orgCreditsCachePath()
	}
	cache := loadOrgCreditCache(cacheFile)
	targets := resolveOrgCreditTargets(cfg, opts.ProviderFilter)

	results := make([]OrgCreditAccount, len(targets))
	var wg sync.WaitGroup
	var mu sync.Mutex
	cacheChanged := false

	// Prune obsolete cached entries using the full configured target set (never
	// the provider-filtered subset) when config parsed cleanly.
	if !opts.CachedOnly && (cfg == nil || !cfg.ParseFailed) {
		validTargets := validOrgCreditTargetProviders(cfg)
		mu.Lock()
		for name, acc := range cache.Accounts {
			wantProv, ok := validTargets[name]
			if !ok || acc == nil || acc.Provider != wantProv {
				delete(cache.Accounts, name)
				cacheChanged = true
			}
		}
		mu.Unlock()
	}

	type probeJob struct {
		idx  int
		tgt  orgCreditTarget
		days int
	}
	var toProbe []probeJob
	neededDays := map[int]bool{}

	for i, tgt := range targets {
		days := effectiveOrgCreditPeriodDays(tgt, periodDays)
		if !opts.Refresh {
			mu.Lock()
			prev := cache.Accounts[tgt.name]
			var cp OrgCreditAccount
			hit := prev != nil && prev.Provider == tgt.provider && prev.PeriodDays == days && (opts.CachedOnly || now-prev.FetchedAt < ttl)
			if hit {
				cp = cloneOrgCreditAccount(prev)
			}
			mu.Unlock()
			if hit {
				if cp.Source != "cached" && now-cp.FetchedAt > 5 {
					cp.Source = "cached"
				}
				results[i] = cp
				continue
			}
		}
		if opts.CachedOnly {
			results[i] = OrgCreditAccount{
				Name:        tgt.name,
				Provider:    tgt.provider,
				Status:      "unavailable",
				Source:      "cached",
				FetchedAt:   0,
				PeriodDays:  days,
				PeriodLabel: fmt.Sprintf("%dd", days),
				Note:        "not cached yet; run 'agent-coord credits --refresh'",
			}
			continue
		}
		toProbe = append(toProbe, probeJob{idx: i, tgt: tgt, days: days})
		neededDays[days] = true
	}

	// Collect local spend once per distinct effective period needed by probes.
	// When using the default local spend collector, load a fresh usage-rollup.json
	// (or fall back to usage.json) at most once lazily across all needed periods.
	localSpendByDays := make(map[int]map[string]float64, len(neededDays))
	useDefaultLocalSpend := isDefaultOrgCreditsLocalSpend()
	var (
		rollupOnce sync.Once
		rollupData UsageRollup
		rollupOK   bool
		trOnce     sync.Once
		sharedTR   *UsageTracker
	)
	for d := range neededDays {
		if opts.LocalSpendByPeriod != nil {
			if m, ok := opts.LocalSpendByPeriod[d]; ok {
				localSpendByDays[d] = m
				continue
			}
		}
		if opts.LocalSpendUSD != nil && d == periodDays {
			localSpendByDays[d] = opts.LocalSpendUSD
			continue
		}
		if !useDefaultLocalSpend {
			localSpendByDays[d] = orgCreditsLocalSpend(d, now)
			continue
		}
		effDays := d
		if effDays <= 0 {
			effDays = DefaultOrgCreditsDays
		}
		if effDays <= usageRollupDays {
			rollupOnce.Do(func() {
				rollupData, rollupOK = loadFreshLocalSpendRollup(now)
			})
			if rollupOK && rollupMatchesPeriodWindow(rollupData, effDays, now) {
				localSpendByDays[d] = localSpendFromRollup(rollupData, effDays, now)
				continue
			}
		}
		trOnce.Do(func() {
			sharedTR = newUsageTracker(UsageOptions{})
		})
		localSpendByDays[d] = localSpendFromTracker(sharedTR, effDays, now)
	}

	for _, job := range toProbe {
		wg.Add(1)
		go func(j probeJob) {
			defer restoreTerminalOnPanic()
			defer wg.Done()
			localSpend := localSpendByDays[j.days]
			var acc OrgCreditAccount
			switch j.tgt.provider {
			case "copilot":
				acc = probeCopilotOrgCredits(j.tgt.name, j.tgt.cfg, localSpend, j.days, now)
			case "claude":
				acc = probeClaudeOrgCredits(j.tgt.name, j.tgt.cfg, localSpend, j.days, now)
			case "openai":
				acc = probeOpenAIOrgCredits(j.tgt.name, j.tgt.cfg, localSpend, j.days, now)
			case "google":
				acc = probeGoogleOrgCredits(j.tgt.name, j.tgt.cfg, localSpend, j.days, now)
			default:
				acc = OrgCreditAccount{
					Name:        j.tgt.name,
					Provider:    j.tgt.provider,
					Status:      "unavailable",
					Source:      "config",
					FetchedAt:   now,
					PeriodDays:  j.days,
					PeriodLabel: fmt.Sprintf("%dd", j.days),
					Error:       "unsupported provider",
				}
			}
			results[j.idx] = acc
			mu.Lock()
			cp := cloneOrgCreditAccount(&acc)
			cache.Accounts[j.tgt.name] = &cp
			cacheChanged = true
			mu.Unlock()
		}(job)
	}
	wg.Wait()

	if cacheChanged {
		saveOrgCreditCache(cacheFile, cache)
	}

	var totalUsed, totalRem float64
	for _, a := range results {
		if a.Status == "ok" || a.Status == "info" {
			totalUsed += a.UsedUSD
			totalRem += a.RemainingUSD
		}
	}

	rep := OrgCreditReport{
		FetchedAt:    now,
		Accounts:     results,
		TotalUsedUSD: round(totalUsed, 2),
		TotalRemUSD:  round(totalRem, 2),
	}
	if cfg != nil && len(cfg.Errors) > 0 {
		rep.Warnings = append([]string(nil), cfg.Errors...)
	}
	return rep
}

// CachedOrgCreditsSummary loads cached org credit accounts matching the current
// configured targets without making any network or subprocess calls (returns
// nil when cache is empty or has no matching accounts).
func CachedOrgCreditsSummary(cachePath string) *OrgCreditReport {
	return CachedOrgCreditsSummaryWithConfig(cachePath, orgCreditConfigPath())
}

// CachedOrgCreditsSummaryWithConfig loads cached org credit accounts filtered
// against the full configured target set from configPath.
func CachedOrgCreditsSummaryWithConfig(cachePath, configPath string) *OrgCreditReport {
	if cachePath == "" {
		cachePath = orgCreditsCachePath()
	}
	cache := loadOrgCreditCache(cachePath)
	if len(cache.Accounts) == 0 {
		return nil
	}
	cfg := loadOrgCreditConfig(configPath)
	var validTargets map[string]string
	if cfg == nil || !cfg.ParseFailed {
		validTargets = validOrgCreditTargetProviders(cfg)
	}
	rep := &OrgCreditReport{}
	var used, rem float64
	for _, name := range sortedKeys(cache.Accounts) {
		acc := cache.Accounts[name]
		if acc == nil {
			continue
		}
		if validTargets != nil {
			wantProv, ok := validTargets[name]
			if !ok || acc.Provider != wantProv {
				continue
			}
		}
		cp := cloneOrgCreditAccount(acc)
		if cp.FetchedAt > rep.FetchedAt {
			rep.FetchedAt = cp.FetchedAt
		}
		if cp.Status == "ok" || cp.Status == "info" {
			used += cp.UsedUSD
			rem += cp.RemainingUSD
		}
		rep.Accounts = append(rep.Accounts, cp)
	}
	if len(rep.Accounts) == 0 {
		return nil
	}
	rep.TotalUsedUSD = round(used, 2)
	rep.TotalRemUSD = round(rem, 2)
	return rep
}

// ---------------------------------------------------------------- CLI & TUI formatting

func formatOrgDateOrCountdown(ts, now int64) string {
	if ts <= 0 {
		return "-"
	}
	dateStr := time.Unix(ts, 0).UTC().Format("2006-01-02")
	diff := ts - now
	if diff <= 0 {
		return dateStr + " (expired)"
	}
	days := diff / 86400
	if days <= 14 {
		return fmt.Sprintf("%s (%s)", dateStr, formatResetIn(ts, now))
	}
	return dateStr
}

func formatOrgExpiryWithCountdown(ts, now int64) string {
	if ts <= 0 {
		return "-"
	}
	dateStr := time.Unix(ts, 0).UTC().Format("2006-01-02")
	if now <= 0 {
		return dateStr
	}
	if ts <= now {
		return dateStr + " (expired)"
	}
	return fmt.Sprintf("%s (%s)", dateStr, formatResetIn(ts, now))
}

func formatOrgUSD(v float64) string {
	return fmt.Sprintf("$%.2f", v)
}

func formatOrgCommaFloat(v float64) string {
	rounded := math.Round(v)
	if math.Abs(v-rounded) < 0.05 {
		return formatOrgCommaInt(int64(rounded))
	}
	whole := int64(v)
	frac := fmt.Sprintf("%.1f", math.Abs(v-float64(whole)))
	if len(frac) > 1 {
		frac = frac[1:] // ".x"
	}
	return formatOrgCommaInt(whole) + frac
}

func formatOrgCommaInt(n int64) string {
	neg := n < 0
	if neg {
		n = -n
	}
	s := strconv.FormatInt(n, 10)
	if len(s) <= 3 {
		if neg {
			return "-" + s
		}
		return s
	}
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	rem := len(s) % 3
	if rem > 0 {
		b.WriteString(s[:rem])
		if len(s) > rem {
			b.WriteByte(',')
		}
	}
	for i := rem; i < len(s); i += 3 {
		if i > rem {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

func formatOrgUsedCell(a OrgCreditAccount) string {
	if a.CreditsUnit == "AIC" && a.CreditsUsed > 0 {
		return fmt.Sprintf("%s AIC (%s)", formatOrgCommaFloat(a.CreditsUsed), formatOrgUSD(a.UsedUSD))
	}
	if a.UsedUSD > 0 {
		return formatOrgUSD(a.UsedUSD)
	}
	if a.CreditsUsed > 0 {
		return fmt.Sprintf("%s %s", formatOrgCommaFloat(a.CreditsUsed), firstNonEmpty(a.CreditsUnit, "cr"))
	}
	return "-"
}

func formatOrgLimitCell(a OrgCreditAccount) string {
	if a.CreditsUnit == "AIC" && a.CreditsLimit > 0 {
		return fmt.Sprintf("%s AIC (%s)", formatOrgCommaFloat(a.CreditsLimit), formatOrgUSD(a.GrantUSD))
	}
	if a.GrantUSD > 0 {
		return formatOrgUSD(a.GrantUSD)
	}
	if a.CreditsLimit > 0 {
		return fmt.Sprintf("%s %s", formatOrgCommaFloat(a.CreditsLimit), firstNonEmpty(a.CreditsUnit, "cr"))
	}
	if a.OverageLimitUSD > 0 {
		return fmt.Sprintf("cap %s", formatOrgUSD(a.OverageLimitUSD))
	}
	return "-"
}

func formatOrgRemCell(a OrgCreditAccount) string {
	if a.CreditsUnit == "AIC" && a.CreditsRemaining > 0 {
		return fmt.Sprintf("%s AIC (%s)", formatOrgCommaFloat(a.CreditsRemaining), formatOrgUSD(a.RemainingUSD))
	}
	if a.RemainingUSD > 0 {
		return formatOrgUSD(a.RemainingUSD)
	}
	if a.CreditsRemaining > 0 {
		return fmt.Sprintf("%s %s", formatOrgCommaFloat(a.CreditsRemaining), firstNonEmpty(a.CreditsUnit, "cr"))
	}
	return "-"
}

func formatOrgTopModels(byModel map[string]float64, maxItems int) string {
	if len(byModel) == 0 {
		return ""
	}
	type kv struct {
		k string
		v float64
	}
	items := make([]kv, 0, len(byModel))
	for k, v := range byModel {
		if v > 0 {
			items = append(items, kv{k: k, v: v})
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].v != items[j].v {
			return items[i].v > items[j].v
		}
		return items[i].k < items[j].k
	})
	if maxItems > 0 && len(items) > maxItems {
		items = items[:maxItems]
	}
	parts := make([]string, 0, len(items))
	for _, it := range items {
		parts = append(parts, fmt.Sprintf("%s %s", it.k, formatOrgUSD(it.v)))
	}
	return strings.Join(parts, ", ")
}

// FormatOrgCreditsTable renders an aligned multi-line CLI table for
// "agent-coord credits".
func FormatOrgCreditsTable(rep OrgCreditReport, now int64) string {
	if now <= 0 {
		now = rep.FetchedAt
	}
	if now <= 0 {
		now = int64(nowFn())
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "%-14s %-8s %-18s %16s %26s %16s %-18s %-11s %s\n",
		"ACCOUNT", "PROVIDER", "ORG / PLAN", "GRANT / LIMIT", "USED", "REMAINING", "EXPIRES", "STATUS", "SOURCE")
	for _, a := range rep.Accounts {
		orgPlan := firstNonEmpty(a.Org, a.Plan)
		if a.Org != "" && a.Plan != "" && a.Org != a.Plan {
			orgPlan = a.Org + " (" + a.Plan + ")"
		}
		if orgPlan == "" {
			orgPlan = "-"
		}
		expTS := a.CreditExpiresAt
		if expTS == 0 {
			expTS = a.PlanExpiresAt
		}
		fmt.Fprintf(&sb, "%-14s %-8s %-18s %16s %26s %16s %-18s %-11s %s\n",
			truncateRunes(a.Name, 14),
			truncateRunes(a.Provider, 8),
			truncateRunes(orgPlan, 18),
			truncateRunes(formatOrgLimitCell(a), 16),
			truncateRunes(formatOrgUsedCell(a), 26),
			truncateRunes(formatOrgRemCell(a), 16),
			truncateRunes(formatOrgDateOrCountdown(expTS, now), 18),
			a.Status,
			a.Source,
		)
		if a.PlanExpiresAt > 0 && a.CreditExpiresAt > 0 && a.PlanExpiresAt != a.CreditExpiresAt {
			fmt.Fprintf(&sb, "  plan expires: %s\n", formatOrgDateOrCountdown(a.PlanExpiresAt, now))
		}
		if a.OverageEnabled || a.OverageUsedUSD > 0 || a.OverageLimitUSD > 0 {
			ov := "overage: enabled"
			if !a.OverageEnabled {
				ov = "overage: off"
			}
			if a.OverageLimitUSD > 0 {
				ov += fmt.Sprintf(" (%s / %s)", formatOrgUSD(a.OverageUsedUSD), formatOrgUSD(a.OverageLimitUSD))
			} else if a.OverageUsedUSD > 0 {
				ov += fmt.Sprintf(" (%s used)", formatOrgUSD(a.OverageUsedUSD))
			} else if a.CreditsLimit > 0 && a.CreditsUnit != "USD" && a.CreditsUnit != "AIC" {
				ov += fmt.Sprintf(" (%s / %s %s)", formatOrgCommaFloat(a.CreditsUsed), formatOrgCommaFloat(a.CreditsLimit), firstNonEmpty(a.CreditsUnit, "credits"))
			}
			fmt.Fprintf(&sb, "  %s\n", ov)
		}
		if a.ResetCreditsAvail > 0 {
			rc := fmt.Sprintf("reset credits: %d available", a.ResetCreditsAvail)
			if a.ResetCreditsExpiry > 0 {
				rc += " (expires " + formatOrgDateOrCountdown(a.ResetCreditsExpiry, now) + ")"
			}
			fmt.Fprintf(&sb, "  %s\n", rc)
		}
		if top := formatOrgTopModels(a.ByModel, 4); top != "" {
			fmt.Fprintf(&sb, "  by model: %s\n", top)
		}
		if a.Error != "" {
			fmt.Fprintf(&sb, "  error: %s\n", a.Error)
		}
		if a.Note != "" {
			fmt.Fprintf(&sb, "  note: %s\n", a.Note)
		}
	}
	if rep.TotalUsedUSD > 0 || rep.TotalRemUSD > 0 {
		fmt.Fprintf(&sb, "TOTAL: used %s  remaining %s\n", formatOrgUSD(rep.TotalUsedUSD), formatOrgUSD(rep.TotalRemUSD))
	}
	for _, w := range rep.Warnings {
		fmt.Fprintf(&sb, "warning: %s\n", w)
	}
	return sb.String()
}

// FormatOrgCreditSummaryLine produces a compact single-line summary for TUI
// Overview or status output.
func FormatOrgCreditSummaryLine(a OrgCreditAccount, now int64) string {
	var parts []string
	if a.CreditsUnit == "AIC" && a.CreditsUsed > 0 {
		parts = append(parts, fmt.Sprintf("%s AIC (%s)", formatOrgCommaFloat(a.CreditsUsed), formatOrgUSD(a.UsedUSD)))
	} else if a.GrantUSD > 0 {
		parts = append(parts, fmt.Sprintf("%s/%s left", formatOrgUSD(a.RemainingUSD), formatOrgUSD(a.GrantUSD)))
	} else if a.UsedUSD > 0 {
		parts = append(parts, fmt.Sprintf("%s used (%s)", formatOrgUSD(a.UsedUSD), firstNonEmpty(a.PeriodLabel, "30d")))
	} else if a.RemainingUSD > 0 {
		parts = append(parts, fmt.Sprintf("%s remaining", formatOrgUSD(a.RemainingUSD)))
	} else if a.CreditsRemaining > 0 {
		parts = append(parts, fmt.Sprintf("%s %s remaining", formatOrgCommaFloat(a.CreditsRemaining), firstNonEmpty(a.CreditsUnit, "credits")))
	} else if a.CreditsUsed > 0 {
		parts = append(parts, fmt.Sprintf("%s %s used", formatOrgCommaFloat(a.CreditsUsed), firstNonEmpty(a.CreditsUnit, "credits")))
	} else if a.Plan != "" {
		parts = append(parts, a.Plan)
	} else {
		parts = append(parts, a.Status)
	}
	if a.ResetCreditsAvail > 0 {
		parts = append(parts, fmt.Sprintf("%d reset cr", a.ResetCreditsAvail))
	}
	if a.PlanExpiresAt > 0 {
		parts = append(parts, "plan exp "+time.Unix(a.PlanExpiresAt, 0).UTC().Format("2006-01-02"))
	} else if a.CreditExpiresAt > 0 {
		parts = append(parts, "exp "+time.Unix(a.CreditExpiresAt, 0).UTC().Format("2006-01-02"))
	}
	return fmt.Sprintf("%s: %s", a.Name, strings.Join(parts, " · "))
}

// orgCreditsHeaderRows returns the number of table header lines rendered above
// account rows by BuildOrgCreditsTUILinesSelected at the given inner width.
func orgCreditsHeaderRows(innerW int) int {
	if innerW < 78 {
		return 0
	}
	return 1
}

// BuildOrgCreditsTUILines builds styled body lines for TUI Quotas/Overview
// boxes (compatible with tuiBox and tuiPalette in tui.go).
func BuildOrgCreditsTUILines(rep OrgCreditReport, innerW int, pal tuiPalette, now int64) []string {
	return BuildOrgCreditsTUILinesSelected(rep, innerW, pal, now, -1)
}

// BuildOrgCreditsTUILinesSelected builds styled body lines for TUI Quotas/Overview
// boxes and highlights row selectedIdx (0-based into rep.Accounts) using
// tuiSelectRow when selectedIdx >= 0.
func BuildOrgCreditsTUILinesSelected(rep OrgCreditReport, innerW int, pal tuiPalette, now int64, selectedIdx int) []string {
	return BuildOrgCreditsTUILinesWithHost(rep, innerW, pal, now, selectedIdx, false, "")
}

// BuildOrgCreditsTUILinesWithHost builds styled body lines for TUI Quotas/Overview
// boxes, optionally including a HOST column in Fleet mode.
func BuildOrgCreditsTUILinesWithHost(rep OrgCreditReport, innerW int, pal tuiPalette, now int64, selectedIdx int, showHost bool, defaultHost string) []string {
	if now <= 0 {
		now = rep.FetchedAt
	}
	if len(rep.Accounts) == 0 {
		return []string{" " + pal.dim + "No org credit accounts cached yet." + pal.reset}
	}
	defHost := shortFleetHost(defaultHost)
	if defHost == "" {
		defHost = "local"
	}
	hostOf := func(a OrgCreditAccount) string {
		if h := shortFleetHost(a.Host); h != "" {
			return h
		}
		return defHost
	}
	compact := innerW < 78
	var rows []string
	if compact {
		for i, a := range rep.Accounts {
			stColor := pal.dim
			switch a.Status {
			case "ok":
				stColor = pal.green
			case "info":
				stColor = pal.cyan
			case "error":
				stColor = pal.red
			}
			var line string
			if showHost {
				line = fmt.Sprintf(" %s%-6s%s %s%-7s%s %s",
					pal.cyan, truncateRunes(hostOf(a), 6), pal.reset,
					stColor, truncateRunes(a.Name, 7), pal.reset,
					truncateRunes(FormatOrgCreditSummaryLine(a, now), max(8, innerW-17)))
			} else {
				line = fmt.Sprintf(" %s%-8s%s %s",
					stColor, truncateRunes(a.Name, 8), pal.reset,
					truncateRunes(FormatOrgCreditSummaryLine(a, now), max(10, innerW-11)))
			}
			rows = append(rows, tuiSelectRow(line, i == selectedIdx, pal))
		}
		return rows
	}

	// Measure actual column widths so wide terminals never truncate AIC totals
	// (e.g. "848,520 AIC ($8485.20)") or org names when space is available.
	hostW := 0
	if showHost {
		hostW = 6
	}
	acctW, provW, orgNeed, usedNeed, remNeed, srcW := 7, 4, 8, 4, 9, 6
	expW := 10
	for _, a := range rep.Accounts {
		if showHost {
			if l := utf8.RuneCountInString(hostOf(a)); l > hostW {
				hostW = l
			}
		}
		if l := utf8.RuneCountInString(a.Name); l > acctW {
			acctW = l
		}
		if l := utf8.RuneCountInString(a.Provider); l > provW {
			provW = l
		}
		orgPlan := firstNonEmpty(a.Org, a.Plan)
		if l := utf8.RuneCountInString(orgPlan); l > orgNeed {
			orgNeed = l
		}
		if l := utf8.RuneCountInString(formatOrgUsedCell(a)); l > usedNeed {
			usedNeed = l
		}
		if l := utf8.RuneCountInString(formatOrgRemCell(a)); l > remNeed {
			remNeed = l
		}
		if l := utf8.RuneCountInString(a.Source); l > srcW {
			srcW = l
		}
	}
	if showHost {
		hostW = min(hostW, 14)
	}
	acctW = min(acctW, 14)
	provW = min(provW, 10)
	srcW = min(srcW, 14)
	usedW := min(max(12, usedNeed), 28)
	remW := min(max(9, remNeed), 20)
	fixed := 1 + acctW + 1 + provW + 1 + 1 + usedW + 1 + remW + 1 + expW + 1 + srcW
	if showHost {
		fixed += hostW + 1
	}
	orgW := min(max(12, orgNeed), max(10, innerW-fixed))
	noteW := innerW - (fixed + orgW + 2)
	showNote := noteW >= 18

	hostHdr := ""
	if showHost {
		hostHdr = fmt.Sprintf("%-*s ", hostW, "HOST")
	}
	if showNote {
		rows = append(rows, fmt.Sprintf(" %s%s%-*s %-*s %-*s %*s %*s %-*s %-*s  %s%s",
			pal.bold, hostHdr, acctW, "ACCOUNT", provW, "PROV", orgW, "ORG/PLAN",
			usedW, "USED", remW, "REMAINING", expW, "EXPIRES", srcW, "SOURCE", "NOTE", pal.reset))
	} else {
		rows = append(rows, fmt.Sprintf(" %s%s%-*s %-*s %-*s %*s %*s %-*s %s%s",
			pal.bold, hostHdr, acctW, "ACCOUNT", provW, "PROV", orgW, "ORG/PLAN",
			usedW, "USED", remW, "REMAINING", expW, "EXPIRES", "SOURCE", pal.reset))
	}
	for i, a := range rep.Accounts {
		stColor := pal.dim
		switch a.Status {
		case "ok":
			stColor = pal.green
		case "info":
			stColor = pal.cyan
		case "error":
			stColor = pal.red
		}
		orgPlan := firstNonEmpty(a.Org, a.Plan)
		if orgPlan == "" {
			orgPlan = "-"
		}
		expTS := a.CreditExpiresAt
		if expTS == 0 {
			expTS = a.PlanExpiresAt
		}
		expStr := "-"
		if expTS > 0 {
			expStr = time.Unix(expTS, 0).UTC().Format("2006-01-02")
		}
		hostCol := ""
		if showHost {
			hostCol = fmt.Sprintf("%s%-*s%s ", pal.cyan, hostW, truncateRunes(hostOf(a), hostW), pal.reset)
		}
		var line string
		if showNote {
			note := a.Error
			if note == "" {
				note = a.Note
			}
			line = fmt.Sprintf(" %s%s%-*s%s %-*s %-*s %*s %*s %-*s %s%-*s%s  %s%s%s",
				hostCol,
				stColor, acctW, truncateRunes(a.Name, acctW), pal.reset,
				provW, truncateRunes(a.Provider, provW),
				orgW, truncateRunes(orgPlan, orgW),
				usedW, truncateRunes(formatOrgUsedCell(a), usedW),
				remW, truncateRunes(formatOrgRemCell(a), remW),
				expW, expStr,
				pal.dim, srcW, truncateRunes(a.Source, srcW), pal.reset,
				pal.dim, truncateRunes(note, noteW), pal.reset,
			)
		} else {
			line = fmt.Sprintf(" %s%s%-*s%s %-*s %-*s %*s %*s %-*s %s%s%s",
				hostCol,
				stColor, acctW, truncateRunes(a.Name, acctW), pal.reset,
				provW, truncateRunes(a.Provider, provW),
				orgW, truncateRunes(orgPlan, orgW),
				usedW, truncateRunes(formatOrgUsedCell(a), usedW),
				remW, truncateRunes(formatOrgRemCell(a), remW),
				expW, expStr,
				pal.dim, truncateRunes(a.Source, srcW), pal.reset,
			)
		}
		rows = append(rows, tuiSelectRow(line, i == selectedIdx, pal))
	}
	return rows
}

// FormatOrgCreditsDetailLines returns human-readable key/value lines for the
// TUI detail drawer when an org credit account is selected.
func FormatOrgCreditsDetailLines(a OrgCreditAccount, now int64) []string {
	var lines []string
	lines = append(lines, fmt.Sprintf(" Account: %s  Provider: %s  Status: %s  Source: %s",
		a.Name, a.Provider, a.Status, a.Source))
	if a.Org != "" || a.Account != "" || a.Plan != "" {
		lines = append(lines, fmt.Sprintf(" Org: %s  Identity: %s  Plan: %s",
			firstNonEmpty(a.Org, "-"), firstNonEmpty(a.Account, "-"), firstNonEmpty(a.Plan, "-")))
	}
	if a.GrantUSD > 0 || a.UsedUSD > 0 || a.RemainingUSD > 0 || a.CreditsUsed > 0 || a.CreditsLimit > 0 || a.CreditsRemaining > 0 {
		lines = append(lines, fmt.Sprintf(" Grant/Limit: %s  Used: %s  Remaining: %s",
			formatOrgLimitCell(a), formatOrgUsedCell(a), formatOrgRemCell(a)))
	}
	if a.OverageEnabled || a.OverageUsedUSD > 0 || a.OverageLimitUSD > 0 {
		if a.OverageLimitUSD > 0 || a.OverageUsedUSD > 0 {
			lines = append(lines, fmt.Sprintf(" Overage: enabled=%v  used=%s  limit=%s",
				a.OverageEnabled, formatOrgUSD(a.OverageUsedUSD), formatOrgUSD(a.OverageLimitUSD)))
		} else if a.CreditsLimit > 0 {
			lines = append(lines, fmt.Sprintf(" Overage: enabled=%v  used=%s  limit=%s",
				a.OverageEnabled, formatOrgUsedCell(a), formatOrgLimitCell(a)))
		} else {
			lines = append(lines, fmt.Sprintf(" Overage: enabled=%v", a.OverageEnabled))
		}
	}
	if a.PlanExpiresAt > 0 || a.CreditExpiresAt > 0 {
		lines = append(lines, fmt.Sprintf(" Plan expires: %s  Credit expires: %s",
			formatOrgDateOrCountdown(a.PlanExpiresAt, now), formatOrgDateOrCountdown(a.CreditExpiresAt, now)))
	}
	if a.ResetCreditsAvail > 0 {
		lines = append(lines, fmt.Sprintf(" Reset credits: %d available (next expiry: %s)",
			a.ResetCreditsAvail, formatOrgDateOrCountdown(a.ResetCreditsExpiry, now)))
	}
	if top := formatOrgTopModels(a.ByModel, 6); top != "" {
		lines = append(lines, " By model: "+top)
	}
	if a.Error != "" {
		lines = append(lines, " Error: "+a.Error)
	}
	if a.Note != "" {
		lines = append(lines, " Note: "+a.Note)
	}
	return lines
}

// cmdCredits implements "agent-coord credits [--provider LIST] [--days N]
// [--refresh] [--cached] [--json]". Ready to be wired in cli.go.
func cmdCredits(a *Args) error {
	now := int64(nowFn())
	periodDays := 0
	if a.DaysSet {
		periodDays = int(a.Days)
		if periodDays <= 0 {
			periodDays = DefaultOrgCreditsDays
		}
	}
	rep := CollectOrgCredits(OrgCreditOptions{
		ConfigPath:     orgCreditConfigPath(),
		ProviderFilter: a.Provider,
		Refresh:        a.Refresh,
		CachedOnly:     a.Cached,
		PeriodDays:     periodDays,
	}, now)
	if a.JSON {
		out("%s", marshalIndent(rep))
		return nil
	}
	fmt.Fprint(stdout, FormatOrgCreditsTable(rep, now))
	return nil
}
