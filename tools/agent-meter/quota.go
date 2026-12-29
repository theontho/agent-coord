package meter

// Multi-account quota tracking for coding-agent providers:
//   - agy:     "agy usage --json"
//   - grok:    "grok usage --json"
//   - codex:   "codex app-server --stdio" (account/rateLimits/read RPC), with
//              fallback to latest local ~/.codex/sessions rate_limits
//   - copilot: "gh api /copilot_internal/user", with fallback to latest local
//              ~/.copilot/session-state quotaSnapshots
//   - claude:  "claude auth status" plus live 5h/7d rate limits from optional
//              "agent-coord quota --ingest-claude" statusLine snapshots or
//              GET https://api.anthropic.com/api/oauth/usage when a local OAuth
//              token is present ($CLAUDE_CODE_OAUTH_TOKEN or .credentials.json)
//   - opencode-go: OpenCode's Go usage API using an API key or local OAuth
//              credential (see quota_opencode_go.go)
//   - openrouter: OpenRouter's key/credits APIs using a local API key
//              (see quota_openrouter.go)
//
// Results are cached in <stateDir>/quota-cache.json (default TTL 5 min) so
// status and frequent checks stay instant and respect provider rate limits.

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	DefaultQuotaCacheTTL = 300 // seconds (5 min)
	quotaProbeTimeout    = 8 * time.Second
)

// DefaultQuotaProviders are probed when no custom [quota.accounts.*] are set.
var DefaultQuotaProviders = []string{"agy", "claude", "codex", "grok", "copilot", "opencode-go"}

func authHTTPDoLimit(req *http.Request, maxBytes int64) (int, []byte, error) {
	resp, err := authHTTPClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes))
	return resp.StatusCode, body, err
}

func authHTTPDo256K(req *http.Request) (int, []byte, error) {
	return authHTTPDoLimit(req, 256*1024)
}

func minorToMajor(minor float64, exp int) float64 {
	if exp <= 0 {
		exp = 2
	}
	return round(minor/math.Pow10(exp), 2)
}

func queryOpenCodeCredentialDB(dbPath, integrationID string, parse func([]byte) bool) bool {
	sql := "SELECT value FROM credential WHERE integration_id = '" + integrationID +
		"' AND COALESCE(active, 1) != 0 ORDER BY COALESCE(active, 1) DESC, time_updated DESC LIMIT 1;"
	raw, err := runCursorSQLite(dbPath, sql)
	if err != nil {
		return false
	}
	for _, row := range splitSQLiteASCII(raw) {
		if len(row) < 1 {
			continue
		}
		if val := strings.TrimSpace(row[0]); val != "" && parse([]byte(val)) {
			return true
		}
	}
	return false
}

func readOpenCodeAuthJSONEntry(path, integrationID string, foldCase bool) (json.RawMessage, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var entries map[string]json.RawMessage
	if json.Unmarshal(data, &entries) != nil {
		return nil, false
	}
	if raw, ok := entries[integrationID]; ok {
		return raw, true
	}
	for k, v := range entries {
		trimmed := strings.TrimRight(k, "/")
		if trimmed == integrationID || (foldCase && strings.EqualFold(trimmed, integrationID)) {
			return v, true
		}
	}
	return nil, false
}

// SupportedQuotaProviders are all providers accepted by [quota.accounts.*]
// config validation and explicit --provider filters (including optional probes
// kept out of DefaultQuotaProviders).
var SupportedQuotaProviders = []string{"agy", "claude", "codex", "grok", "copilot", "gemini", "cursor", "opencode-go", "openrouter"}

// QuotaConfig holds [quota] and [quota.accounts.NAME] settings from config.toml.
type QuotaConfig struct {
	CacheTTL        float64                        // seconds; 0 -> DefaultQuotaCacheTTL
	Accounts        map[string]*QuotaAccountConfig // name -> account definition
	HideFree        bool                           // hide free-tier accounts from quota views
	HideCanceled    bool                           // hide accounts whose subscription is canceled
	HideUnavailable bool                           // hide unavailable/errored accounts from quota views
	HideProviders   []string                       // provider or account names to hide from quota views
}

// QuotaAccountConfig defines one account to track under [quota.accounts.NAME].
type QuotaAccountConfig struct {
	Provider  string // agy, claude, codex, grok, copilot, gemini, cursor, opencode-go, openrouter
	ConfigDir string // optional CLAUDE_CONFIG_DIR / Gemini home / Cursor home / OpenCode data dir
	CodexHome string // optional CODEX_HOME
	GrokHome  string // optional GROK_HOME
	GHHost    string // optional GitHub hostname for gh api
	KeyFile   string // optional credential file (OpenRouter API key)
}

// QuotaPayable summarizes pay-as-you-go, overage, or reserve credit capacity
// alongside an account's included subscription windows.
type QuotaPayable struct {
	Enabled           bool     `json:"enabled"`
	Mode              string   `json:"mode,omitempty"` // unlimited, capped, off, overage, reserve
	Currency          string   `json:"currency,omitempty"`
	UsedUSD           float64  `json:"used_usd,omitempty"`
	LimitUSD          *float64 `json:"limit_usd,omitempty"`
	ReserveUSD        *float64 `json:"reserve_usd,omitempty"`
	CreditsUsed       int64    `json:"credits_used,omitempty"`
	OverageCount      int64    `json:"overage_count,omitempty"`
	OveragePermitted  bool     `json:"overage_permitted,omitempty"`
	SpendLimitReached bool     `json:"spend_limit_reached,omitempty"`
	Summary           string   `json:"summary,omitempty"`
}

// QuotaBreakdown is one surface or model share contributing to a quota window
// (e.g. Claude's seven_day_breakdown: Claude Code, Chats, Cowork, Other).
type QuotaBreakdown struct {
	Name           string  `json:"name"`
	Percent        float64 `json:"percent"`
	PercentOfLimit float64 `json:"percent_of_limit,omitempty"`
}

// QuotaWindow is one rate-limit or credit window for an account.
type QuotaWindow struct {
	Name           string   `json:"name"`
	Group          string   `json:"group,omitempty"`
	Remaining      float64  `json:"remaining_percent"`
	Used           float64  `json:"used_percent"`
	RemainingUSD   *float64 `json:"remaining_usd,omitempty"`
	LimitUSD       *float64 `json:"limit_usd,omitempty"`
	UsedUSD        *float64 `json:"used_usd,omitempty"`
	Unlimited      bool     `json:"unlimited,omitempty"`
	WindowSec      int64    `json:"window_sec,omitempty"`
	ResetsAt       int64    `json:"resets_at,omitempty"`
	ResetText      string   `json:"reset_text,omitempty"`
	ElapsedPct     float64  `json:"elapsed_percent,omitempty"`
	PaceRatio      float64  `json:"pace_ratio,omitempty"`
	RunwaySec      int64    `json:"runway_sec,omitempty"`
	ProjectedSpare float64  `json:"projected_spare_percent,omitempty"`
	PaceText       string   `json:"pace_text,omitempty"`
	Models         string   `json:"models,omitempty"`
	Detail         string   `json:"detail,omitempty"`
}

// QuotaResetCredits summarizes unused usage-limit reset coupons ("Reset for
// free" in Claude's cedar_ember response). Grant identifiers are never decoded
// or stored — only the count and soonest expiry.
type QuotaResetCredits struct {
	Available     int    `json:"available"`
	NextExpiresAt int64  `json:"next_expires_at,omitempty"`
	Summary       string `json:"summary,omitempty"`
}

// AccountQuota is the current quota snapshot for one provider account.
type AccountQuota struct {
	Name               string             `json:"name"`
	Provider           string             `json:"provider"`
	Account            string             `json:"account,omitempty"`
	Plan               string             `json:"plan,omitempty"`
	SubscriptionStatus string             `json:"subscription_status,omitempty"` // active, canceled, free, ...
	Host               string             `json:"host,omitempty"`
	Status             string             `json:"status"` // ok, low, critical, unlimited, info, unavailable
	Source             string             `json:"source"` // live, local-log, statusline, oauth-api, cached
	FetchedAt          int64              `json:"fetched_at"`
	Windows            []QuotaWindow      `json:"windows,omitempty"`
	Payable            *QuotaPayable      `json:"payable,omitempty"`
	ResetCredits       *QuotaResetCredits `json:"reset_credits,omitempty"`
	Breakdown          []QuotaBreakdown   `json:"breakdown,omitempty"`
	Note               string             `json:"note,omitempty"`
	Error              string             `json:"error,omitempty"`
}

// QuotaCache is persisted at <stateDir>/quota-cache.json.
type QuotaCache struct {
	Accounts      map[string]*AccountQuota `json:"accounts"`
	PeerCheckedAt map[string]int64         `json:"peer_checked_at,omitempty"`
}

// QuotaReport is returned by "agent-coord quota --json".
type QuotaReport struct {
	FetchedAt      int64                     `json:"fetched_at"`
	Accounts       []AccountQuota            `json:"accounts"`
	ProviderStatus map[string]ProviderStatus `json:"provider_status,omitempty"`
}

// IsCanceled reports whether the account's subscription is canceled or
// expired (and so is no longer an active paid plan).
func (q AccountQuota) IsCanceled() bool {
	status := strings.ToLower(strings.TrimSpace(q.SubscriptionStatus))
	if status == "" {
		return false
	}
	for _, marker := range []string{"cancel", "expired", "past_due", "unpaid", "inactive", "deactivated"} {
		if strings.Contains(status, marker) {
			return true
		}
	}
	return false
}

// IsFree reports whether the account is on a free tier.
func (q AccountQuota) IsFree() bool {
	if strings.EqualFold(strings.TrimSpace(q.SubscriptionStatus), "free") {
		return true
	}
	plan := strings.ToLower(strings.TrimSpace(q.Plan))
	return plan == "free" || strings.HasPrefix(plan, "free ") || strings.HasPrefix(plan, "free(") || strings.HasPrefix(plan, "free-")
}

// IsUnavailable reports whether the account has no usable quota snapshot.
func (q AccountQuota) IsUnavailable() bool {
	return q.Status == "unavailable" || (q.Error != "" && len(q.Windows) == 0)
}

func (c QuotaConfig) hidesQuota(q AccountQuota) bool {
	for _, hidden := range c.HideProviders {
		name := strings.TrimSpace(hidden)
		if name != "" && (strings.EqualFold(name, q.Provider) || strings.EqualFold(name, q.Name)) {
			return true
		}
	}
	if c.HideFree && q.IsFree() {
		return true
	}
	if c.HideCanceled && q.IsCanceled() {
		return true
	}
	if c.HideUnavailable && q.IsUnavailable() {
		return true
	}
	return false
}

// Filter hides accounts matching the configured quota visibility rules.
func (c QuotaConfig) Filter(accounts []AccountQuota) []AccountQuota {
	if !c.HideFree && !c.HideCanceled && !c.HideUnavailable && len(c.HideProviders) == 0 {
		return accounts
	}
	out := make([]AccountQuota, 0, len(accounts))
	for _, q := range accounts {
		if !c.hidesQuota(q) {
			out = append(out, q)
		}
	}
	return out
}

func quotaCmdErrDetail(err error) string {
	if err == nil {
		return ""
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		for _, line := range strings.Split(string(ee.Stderr), "\n") {
			line = strings.TrimSpace(line)
			if line != "" {
				return strings.TrimPrefix(line, "Error: ")
			}
		}
	}
	return err.Error()
}

// Hooks replaceable in tests.
var (
	quotaRunCmd = func(timeout time.Duration, env []string, name string, args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, name, args...)
		if len(env) > 0 {
			cmd.Env = env
		}
		out, err := cmd.Output()
		return string(out), err
	}
	quotaCodexRPC                        = fetchCodexRateLimitsRPC
	quotaCodexOAuthAPI                   = fetchCodexOAuthUsage
	quotaClaudeAPI                       = fetchClaudeOAuthUsage
	quotaClaudeProfileAPI                = fetchClaudeOAuthProfile
	claudeOAuthProfileEndpoint           = "https://api.anthropic.com/api/oauth/profile"
	quotaCachePath                       = func() string { return filepath.Join(filepath.Dir(StateFile), "quota-cache.json") }
	quotaStdin                 io.Reader = os.Stdin
	quotaLoadLocalLimits                 = func() map[string]LocalLimit {
		tr := newUsageTracker(UsageOptions{})
		return tr.LocalLimits()
	}
)

// ---------------------------------------------------------------- config loading

func loadQuotaConfig(config *ElasticConfig, path string, raw any) {
	table, ok := raw.(map[string]any)
	if !ok {
		config.Errors = append(config.Errors, fmt.Sprintf("%s: quota must be a table ([quota]); ignored", path))
		return
	}
	qc := QuotaConfig{Accounts: map[string]*QuotaAccountConfig{}}
	for _, key := range sortedKeys(table) {
		switch key {
		case "cache_ttl":
			v, ok := configNumber(table[key], configSetting{low: 10, high: 86400})
			if !ok {
				config.Errors = append(config.Errors, fmt.Sprintf("%s: quota.cache_ttl must be 10..86400 seconds; using %d", path, DefaultQuotaCacheTTL))
				continue
			}
			qc.CacheTTL = v
		case "hide_free":
			b, ok := table[key].(bool)
			if !ok {
				config.Errors = append(config.Errors, fmt.Sprintf("%s: quota.hide_free must be true or false; ignored", path))
				continue
			}
			qc.HideFree = b
		case "hide_canceled", "hide_cancelled":
			b, ok := table[key].(bool)
			if !ok {
				config.Errors = append(config.Errors, fmt.Sprintf("%s: quota.%s must be true or false; ignored", path, key))
				continue
			}
			qc.HideCanceled = b
		case "hide_unavailable":
			b, ok := table[key].(bool)
			if !ok {
				config.Errors = append(config.Errors, fmt.Sprintf("%s: quota.hide_unavailable must be true or false; ignored", path))
				continue
			}
			qc.HideUnavailable = b
		case "hide_providers":
			list, ok := stringList(table[key])
			if !ok {
				config.Errors = append(config.Errors, fmt.Sprintf("%s: quota.hide_providers must be a list of provider or account names; ignored", path))
				continue
			}
			for i := range list {
				list[i] = strings.TrimSpace(list[i])
			}
			qc.HideProviders = list
		case "accounts":
			accts, ok := table[key].(map[string]any)
			if !ok {
				config.Errors = append(config.Errors, fmt.Sprintf("%s: quota.accounts must be a table ([quota.accounts.NAME]); ignored", path))
				continue
			}
			for _, name := range sortedKeys(accts) {
				entry, ok := accts[name].(map[string]any)
				if !ok {
					config.Errors = append(config.Errors, fmt.Sprintf("%s: quota.accounts.%s must be a table; ignored", path, name))
					continue
				}
				acc := &QuotaAccountConfig{}
				for _, ak := range sortedKeys(entry) {
					sv, isStr := entry[ak].(string)
					if !isStr {
						config.Errors = append(config.Errors, fmt.Sprintf("%s: quota.accounts.%s.%s must be a string; ignored", path, name, ak))
						continue
					}
					switch ak {
					case "provider":
						acc.Provider = strings.ToLower(strings.TrimSpace(sv))
					case "config_dir":
						acc.ConfigDir = expandUser(strings.TrimSpace(sv))
					case "codex_home":
						acc.CodexHome = expandUser(strings.TrimSpace(sv))
					case "grok_home":
						acc.GrokHome = expandUser(strings.TrimSpace(sv))
					case "gh_host":
						acc.GHHost = strings.TrimSpace(sv)
					case "key_file":
						acc.KeyFile = expandUser(strings.TrimSpace(sv))
					default:
						config.Errors = append(config.Errors, fmt.Sprintf("%s: unknown setting quota.accounts.%s.%s", path, name, ak))
					}
				}
				if !contains(SupportedQuotaProviders, acc.Provider) {
					config.Errors = append(config.Errors, fmt.Sprintf("%s: quota.accounts.%s.provider must be one of %s; ignored",
						path, name, strings.Join(SupportedQuotaProviders, ", ")))
					continue
				}
				qc.Accounts[name] = acc
			}
		default:
			config.Errors = append(config.Errors, fmt.Sprintf("%s: unknown setting quota.%s", path, key))
		}
	}
	config.Quota = qc
}

// ---------------------------------------------------------------- cache

func loadQuotaCache(path string) *QuotaCache {
	c := &QuotaCache{
		Accounts:      map[string]*AccountQuota{},
		PeerCheckedAt: map[string]int64{},
	}
	if path == "" {
		return c
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return c
	}
	var loaded QuotaCache
	if json.Unmarshal(data, &loaded) == nil && loaded.Accounts != nil {
		if loaded.PeerCheckedAt == nil {
			loaded.PeerCheckedAt = map[string]int64{}
		}
		return &loaded
	}
	return c
}

func saveQuotaCache(path string, c *QuotaCache) {
	saveQuotaCacheWithRecord(path, c, true)
}

func saveQuotaCacheWithRecord(path string, c *QuotaCache, recordHistory bool) {
	if path == "" || c == nil {
		return
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return
	}
	_ = atomicWriteFile(path, append(data, '\n'), 0o600)
	if recordHistory && len(c.Accounts) > 0 {
		accts := make([]AccountQuota, 0, len(c.Accounts))
		for _, q := range c.Accounts {
			if q != nil && len(q.Windows) > 0 {
				accts = append(accts, *q)
			}
		}
		if len(accts) > 0 {
			_, _ = RecordQuotaHistory(filepath.Dir(path), accts, LocalHostLabel(), int64(nowFn()))
		}
	}
}

// isQuotaTransportErr reports whether err is a network/transport/timeout error
// (as opposed to an HTTP auth/application error). Used to avoid multiplying
// serial probe timeouts across fallback credentials or sibling endpoints on
// dropped networks.
func isQuotaTransportErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}

func classifyQuota(q *AccountQuota) {
	if q.Error != "" && len(q.Windows) == 0 {
		q.Status = "unavailable"
		return
	}
	if len(q.Windows) == 0 {
		q.Status = "info"
		return
	}
	allUnlim := true
	minRem := 100.0
	for i := range q.Windows {
		w := &q.Windows[i]
		if w.ResetsAt > 0 && w.ResetText == "" {
			w.ResetText = time.Unix(w.ResetsAt, 0).UTC().Format(time.RFC3339)
		}
		if !w.Unlimited {
			allUnlim = false
			if w.Remaining < minRem {
				minRem = w.Remaining
			}
		}
	}
	switch {
	case allUnlim:
		q.Status = "unlimited"
	case minRem < 5:
		q.Status = "critical"
	case minRem < 20:
		q.Status = "low"
	default:
		q.Status = "ok"
	}
	enrichQuotaMetrics(q, q.FetchedAt)
}

func inferQuotaWindowSec(name string) int64 {
	s := strings.ToLower(strings.TrimSpace(name))
	if i := strings.IndexByte(s, ' '); i > 0 {
		s = s[:i]
	}
	switch {
	case s == "5h" || strings.HasSuffix(s, "/5h"):
		return 5 * 3600
	case s == "daily" || s == "day" || s == "24h" || strings.HasSuffix(s, "/daily"):
		return 86400
	case s == "weekly" || s == "week" || strings.HasPrefix(s, "weekly-") || strings.HasSuffix(s, "/weekly"):
		return 7 * 86400
	case s == "monthly" || s == "month" || s == "premium_interactions" || s == "chat" || s == "completions":
		return 30 * 86400
	case strings.HasSuffix(s, "d"):
		if n, err := strconv.ParseInt(strings.TrimSuffix(s, "d"), 10, 64); err == nil && n > 0 {
			return n * 86400
		}
	case strings.HasSuffix(s, "h"):
		if n, err := strconv.ParseInt(strings.TrimSuffix(s, "h"), 10, 64); err == nil && n > 0 {
			return n * 3600
		}
	case strings.HasSuffix(s, "m"):
		if n, err := strconv.ParseInt(strings.TrimSuffix(s, "m"), 10, 64); err == nil && n > 0 {
			return n * 60
		}
	}
	return 0
}

func formatCompactDuration(sec int64) string {
	if sec <= 0 {
		return "now"
	}
	if sec < 3600 {
		return fmt.Sprintf("%dm", max(int64(1), (sec+59)/60))
	}
	if sec < 86400 {
		return fmt.Sprintf("%dh%02dm", sec/3600, (sec%3600)/60)
	}
	return fmt.Sprintf("%dd%dh", sec/86400, (sec%86400)/3600)
}

// enrichQuotaMetrics computes elapsed %, burn pace ratio, projected runway or
// spare capacity at reset for each quota window.
func enrichQuotaMetrics(q *AccountQuota, now int64) {
	if q == nil {
		return
	}
	if now <= 0 {
		now = time.Now().Unix()
	}
	for i := range q.Windows {
		w := &q.Windows[i]
		if w.Unlimited {
			w.PaceText = "unlimited"
			continue
		}
		if w.WindowSec <= 0 {
			w.WindowSec = inferQuotaWindowSec(w.Name)
		}
		if w.Remaining <= 0 {
			w.PaceText = "exhausted"
			if w.ResetsAt > now {
				w.PaceText = "exhausted (resets " + formatResetIn(w.ResetsAt, now) + ")"
			}
		}
		if w.WindowSec <= 0 || w.ResetsAt <= now {
			continue
		}
		remSec := w.ResetsAt - now
		if remSec > w.WindowSec {
			// Window reset is further out than nominal duration (e.g. 31-day month).
			w.WindowSec = remSec
		}
		elapsedSec := w.WindowSec - remSec
		elapsedPct := clamp(100.0*float64(elapsedSec)/float64(w.WindowSec), 0, 100)
		w.ElapsedPct = round(elapsedPct, 1)
		if w.Remaining <= 0 {
			continue
		}
		if w.Used <= 0 {
			w.PaceRatio = 0
			w.ProjectedSpare = 100
			w.PaceText = "idle (100% spare)"
			continue
		}
		if elapsedPct < 2.0 {
			w.PaceText = fmt.Sprintf("%.0f%% used (early)", w.Used)
			continue
		}
		pace := w.Used / elapsedPct
		w.PaceRatio = round(pace, 2)
		if pace > 1.05 {
			burnPerSec := w.Used / float64(elapsedSec)
			if burnPerSec > 0 {
				w.RunwaySec = int64(w.Remaining / burnPerSec)
				w.PaceText = fmt.Sprintf("%.1fx fast (~%s left)", pace, formatCompactDuration(w.RunwaySec))
			}
		} else {
			spare := clamp(100.0-pace*100.0, 0, 100)
			w.ProjectedSpare = round(spare, 1)
			w.PaceText = fmt.Sprintf("%.1fx on track (~%.0f%% spare)", pace, spare)
		}
	}
}

// ---------------------------------------------------------------- provider fetchers

func envWithOverride(key, val string) []string {
	if val == "" {
		return nil
	}
	return setEnv(os.Environ(), key, val)
}

func firstNonEmptyTrimmed(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

// fetchAgyQuota parses "agy usage --json".
func fetchAgyQuota(name string, now int64) AccountQuota {
	q := AccountQuota{Name: name, Provider: "agy", Source: "live", FetchedAt: now}
	raw, err := quotaRunCmd(quotaProbeTimeout, nil, "agy", "usage", "--json")
	if err != nil {
		detail := quotaCmdErrDetail(err)
		if strings.Contains(strings.ToLower(detail), "sign in") {
			q.Note = detail
			q.Error = "not signed in (run agy to sign in)"
		} else {
			q.Error = fmt.Sprintf("agy usage failed: %s", detail)
		}
		classifyQuota(&q)
		return q
	}
	var doc struct {
		Status  string `json:"status"`
		Account string `json:"account"`
		Email   string `json:"email"`
		UserID  string `json:"user_id"`
		Command struct {
			Data struct {
				Account string `json:"account"`
				Email   string `json:"email"`
				UserID  string `json:"user_id"`
				Groups  []struct {
					Name        string `json:"name"`
					Description string `json:"description"`
					Buckets     []struct {
						ID                string  `json:"id"`
						Name              string  `json:"name"`
						Window            string  `json:"window"`
						RemainingFraction float64 `json:"remaining_fraction"`
						ResetTime         string  `json:"reset_time"`
					} `json:"buckets"`
				} `json:"groups"`
			} `json:"data"`
		} `json:"command"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		q.Error = fmt.Sprintf("could not parse agy usage JSON: %v", err)
		classifyQuota(&q)
		return q
	}
	q.Account = firstNonEmptyTrimmed(
		doc.Command.Data.Email, doc.Command.Data.Account, doc.Command.Data.UserID,
		doc.Email, doc.Account, doc.UserID,
	)
	for _, g := range doc.Command.Data.Groups {
		models := strings.TrimSpace(strings.TrimPrefix(g.Description, "Models within this group:"))
		for _, b := range g.Buckets {
			rem := clamp(b.RemainingFraction*100, 0, 100)
			win := b.Window
			if win == "" {
				win = b.ID
			}
			q.Windows = append(q.Windows, QuotaWindow{
				Group:     g.Name,
				Name:      win,
				Remaining: round(rem, 1),
				Used:      round(100-rem, 1),
				WindowSec: inferQuotaWindowSec(win),
				ResetsAt:  parseUsageTime(b.ResetTime),
				ResetText: b.ResetTime,
				Models:    models,
			})
		}
	}
	classifyQuota(&q)
	return q
}

// grokAuthAccount reads a non-secret account identifier (email or user_id)
// from <grokHome>/auth.json. Secrets/tokens (key, refresh_token, etc.) are
// never decoded, logged, or returned.
func grokAuthAccount(grokHome string) string {
	if grokHome == "" {
		if v := strings.TrimSpace(os.Getenv("GROK_HOME")); v != "" {
			grokHome = expandUser(v)
		} else {
			grokHome = filepath.Join(homeDir(), ".grok")
		}
	}
	data, err := os.ReadFile(filepath.Join(grokHome, "auth.json"))
	if err != nil {
		return ""
	}
	type grokIdentity struct {
		Email    string `json:"email"`
		Account  string `json:"account"`
		Username string `json:"username"`
		UserID   string `json:"user_id"`
		UserIDCC string `json:"userId"`
	}
	var top grokIdentity
	if json.Unmarshal(data, &top) == nil {
		if id := firstNonEmptyTrimmed(top.Email, top.Account, top.Username, top.UserID, top.UserIDCC); id != "" {
			return id
		}
	}
	var raw map[string]json.RawMessage
	if json.Unmarshal(data, &raw) != nil {
		return ""
	}
	var fallbackUserID string
	for _, k := range sortedKeys(raw) {
		var sub grokIdentity
		if json.Unmarshal(raw[k], &sub) != nil {
			continue
		}
		if em := firstNonEmptyTrimmed(sub.Email, sub.Account, sub.Username); em != "" {
			return em
		}
		if fallbackUserID == "" {
			fallbackUserID = firstNonEmptyTrimmed(sub.UserID, sub.UserIDCC)
		}
	}
	return fallbackUserID
}

// fetchGrokQuota parses "grok usage --json".
func fetchGrokQuota(name string, cfg *QuotaAccountConfig, now int64) AccountQuota {
	q := AccountQuota{Name: name, Provider: "grok", Source: "live", FetchedAt: now}
	grokHome := ""
	var env []string
	if cfg != nil && cfg.GrokHome != "" {
		grokHome = cfg.GrokHome
		env = envWithOverride("GROK_HOME", cfg.GrokHome)
	}
	raw, err := quotaRunCmd(quotaProbeTimeout, env, "grok", "usage", "--json")
	if err != nil {
		q.Account = grokAuthAccount(grokHome)
		detail := quotaCmdErrDetail(err)
		low := strings.ToLower(detail)
		if strings.Contains(low, "can't show your plan") || strings.Contains(low, "run /usage inside grok") {
			// Grok CLI on Linux currently reports this for some plans; show as dim info instead of an error.
			q.Note = "plan usage unavailable via CLI (run /usage in grok)"
			q.Status = "info"
			return q
		}
		q.Error = fmt.Sprintf("grok usage failed: %s", detail)
		classifyQuota(&q)
		return q
	}
	var doc struct {
		Status      string  `json:"status"`
		Account     string  `json:"account"`
		Email       string  `json:"email"`
		UserID      string  `json:"user_id"`
		UserIDCC    string  `json:"userId"`
		Plan        string  `json:"plan"`
		Period      string  `json:"period"`
		UsedPercent float64 `json:"usedPercent"`
		ResetsAt    string  `json:"resetsAt"`
		PayAsYouGo  *struct {
			Mode       string   `json:"mode"`
			UsedCents  float64  `json:"usedCents"`
			LimitCents *float64 `json:"limitCents"`
		} `json:"payAsYouGo"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		q.Account = grokAuthAccount(grokHome)
		q.Error = fmt.Sprintf("could not parse grok usage JSON: %v", err)
		classifyQuota(&q)
		return q
	}
	q.Account = firstNonEmptyTrimmed(doc.Email, doc.Account, doc.UserID, doc.UserIDCC)
	if q.Account == "" {
		q.Account = grokAuthAccount(grokHome)
	}
	q.Plan = doc.Plan
	used := clamp(doc.UsedPercent, 0, 100)
	period := doc.Period
	if period == "" {
		period = "weekly"
	}
	detail := ""
	if doc.PayAsYouGo != nil && doc.PayAsYouGo.Mode != "" {
		usedUSD := doc.PayAsYouGo.UsedCents / 100
		p := &QuotaPayable{
			Enabled:  doc.PayAsYouGo.Mode != "off" && doc.PayAsYouGo.Mode != "disabled",
			Mode:     doc.PayAsYouGo.Mode,
			Currency: "USD",
			UsedUSD:  round(usedUSD, 2),
		}
		if doc.PayAsYouGo.LimitCents != nil && *doc.PayAsYouGo.LimitCents > 0 {
			lim := round(*doc.PayAsYouGo.LimitCents/100, 2)
			p.LimitUSD = &lim
			p.Summary = fmt.Sprintf("PAYG %s ($%.2f / $%.2f)", p.Mode, usedUSD, lim)
		} else {
			p.Summary = fmt.Sprintf("PAYG %s ($%.2f used)", p.Mode, usedUSD)
		}
		q.Payable = p
		detail = fmt.Sprintf("pay-as-you-go: %s ($%.2f)", doc.PayAsYouGo.Mode, usedUSD)
	}
	q.Windows = append(q.Windows, QuotaWindow{
		Name:      period,
		Remaining: round(100-used, 1),
		Used:      round(used, 1),
		WindowSec: inferQuotaWindowSec(period),
		ResetsAt:  parseUsageTime(doc.ResetsAt),
		ResetText: doc.ResetsAt,
		Detail:    detail,
	})
	classifyQuota(&q)
	return q
}

// fetchCodexRateLimitsRPC queries "codex app-server --stdio" via JSON-RPC
// (initialize -> initialized -> account/rateLimits/read).
func fetchCodexRateLimitsRPC(codexHome string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), quotaProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "codex", "app-server", "--stdio")
	if codexHome != "" {
		cmd.Env = envWithOverride("CODEX_HOME", codexHome)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	defer func() {
		_ = stdin.Close()
		cancel()
		_ = cmd.Wait()
	}()
	req := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"agent-coord","version":"1.0"}}}` + "\n" +
		`{"jsonrpc":"2.0","method":"initialized","params":{}}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"account/rateLimits/read","params":{}}` + "\n"
	if _, err := io.WriteString(stdin, req); err != nil {
		return nil, err
	}
	scanner := bufio.NewScanner(stdoutPipe)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		var probe struct {
			ID json.RawMessage `json:"id"`
		}
		if json.Unmarshal(line, &probe) == nil && strings.TrimSpace(string(probe.ID)) == "2" {
			return append([]byte(nil), line...), nil
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("codex app-server closed before returning rateLimits")
}

// codexOAuthCreds reads an OAuth access token and optional account_id from
// <codexHome>/auth.json (never printed, logged, or cached).
func codexOAuthCreds(codexHome string) (token, accountID string) {
	if codexHome == "" {
		if v := strings.TrimSpace(os.Getenv("CODEX_HOME")); v != "" {
			codexHome = expandUser(v)
		} else {
			codexHome = filepath.Join(homeDir(), ".codex")
		}
	}
	data, err := os.ReadFile(filepath.Join(codexHome, "auth.json"))
	if err != nil {
		return "", ""
	}
	var doc struct {
		AccessToken string `json:"access_token"`
		AccountID   string `json:"account_id"`
		Tokens      struct {
			AccessToken string `json:"access_token"`
			AccountID   string `json:"account_id"`
		} `json:"tokens"`
	}
	if json.Unmarshal(data, &doc) != nil {
		return "", ""
	}
	tok := strings.TrimSpace(doc.Tokens.AccessToken)
	if tok == "" {
		tok = strings.TrimSpace(doc.AccessToken)
	}
	aid := strings.TrimSpace(doc.Tokens.AccountID)
	if aid == "" {
		aid = strings.TrimSpace(doc.AccountID)
	}
	return tok, aid
}

var codexOAuthUsageEndpoint = "https://chatgpt.com/backend-api/wham/usage"

func fetchCodexOAuthUsage(token, accountID string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), quotaProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, codexOAuthUsageEndpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "agent-coord")
	if accountID != "" {
		req.Header.Set("ChatGPT-Account-Id", accountID)
	}
	resp, err := authHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return body, nil
}

// parseCodexWhamUsageJSON decodes ChatGPT's /backend-api/wham/usage response
// (primary/secondary windows, model-specific additional_rate_limits, reserve
// credits, and Team/Business individual_limit / spend_control caps).
func parseCodexWhamUsageJSON(raw []byte, q *AccountQuota) bool {
	type winSnap struct {
		UsedPercent        float64 `json:"used_percent"`
		ResetAt            int64   `json:"reset_at"`
		LimitWindowSeconds int64   `json:"limit_window_seconds"`
	}
	type spendLimit struct {
		Limit    *float64 `json:"limit"`
		Used     *float64 `json:"used"`
		ResetsAt int64    `json:"resets_at"`
		ResetAt  int64    `json:"reset_at"`
	}
	type rlDetails struct {
		PrimaryWindow   *winSnap    `json:"primary_window"`
		SecondaryWindow *winSnap    `json:"secondary_window"`
		IndividualLimit *spendLimit `json:"individual_limit"`
	}
	var doc struct {
		AccountID            string     `json:"account_id"`
		PlanType             string     `json:"plan_type"`
		RateLimit            *rlDetails `json:"rate_limit"`
		AdditionalRateLimits []struct {
			LimitName      string     `json:"limit_name"`
			MeteredFeature string     `json:"metered_feature"`
			RateLimit      *rlDetails `json:"rate_limit"`
		} `json:"additional_rate_limits"`
		Credits *struct {
			HasCredits bool `json:"has_credits"`
			Unlimited  bool `json:"unlimited"`
			Balance    any  `json:"balance"`
		} `json:"credits"`
		IndividualLimit *spendLimit `json:"individual_limit"`
		SpendControl    *struct {
			IndividualLimit *spendLimit `json:"individual_limit"`
		} `json:"spend_control"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return false
	}
	if doc.AccountID != "" {
		q.Account = doc.AccountID
	}
	if doc.PlanType != "" {
		q.Plan = doc.PlanType
	}
	addRL := func(group string, rl *rlDetails) {
		if rl == nil {
			return
		}
		for _, w := range []*winSnap{rl.PrimaryWindow, rl.SecondaryWindow} {
			if w == nil {
				continue
			}
			wname := windowName(w.LimitWindowSeconds / 60)
			if wname == "" {
				wname = "window"
			}
			used := clamp(w.UsedPercent, 0, 100)
			q.Windows = append(q.Windows, QuotaWindow{
				Group:     group,
				Name:      wname,
				Remaining: round(100-used, 1),
				Used:      round(used, 1),
				WindowSec: w.LimitWindowSeconds,
				ResetsAt:  w.ResetAt,
			})
		}
	}
	addRL("", doc.RateLimit)
	for _, extra := range doc.AdditionalRateLimits {
		grp := firstNonEmpty(extra.LimitName, extra.MeteredFeature)
		addRL(grp, extra.RateLimit)
	}

	// Credits (reserve balance) & Team/Business spend control caps.
	ind := doc.IndividualLimit
	if ind == nil && doc.RateLimit != nil {
		ind = doc.RateLimit.IndividualLimit
	}
	if ind == nil && doc.SpendControl != nil {
		ind = doc.SpendControl.IndividualLimit
	}
	if (doc.Credits != nil && doc.Credits.HasCredits) || (ind != nil && ind.Limit != nil && *ind.Limit > 0) {
		p := &QuotaPayable{Enabled: true, Currency: "Credits", Mode: "reserve"}
		var parts []string
		if ind != nil && ind.Limit != nil && *ind.Limit > 0 {
			lim := round(*ind.Limit, 2)
			p.LimitUSD = &lim
			p.Mode = "capped"
			if ind.Used != nil {
				p.UsedUSD = round(*ind.Used, 2)
			}
			parts = append(parts, fmt.Sprintf("cap %.0f / %.0f credits", p.UsedUSD, lim))
		}
		if doc.Credits != nil && doc.Credits.HasCredits {
			if doc.Credits.Unlimited {
				p.Mode = "unlimited"
				parts = append(parts, "credits unlimited")
			} else if doc.Credits.Balance != nil {
				var bal float64
				var ok bool
				switch v := doc.Credits.Balance.(type) {
				case float64:
					bal, ok = v, true
				case string:
					f, err := strconv.ParseFloat(strings.TrimPrefix(strings.TrimSpace(v), "$"), 64)
					if err == nil {
						bal, ok = f, true
					}
				}
				if ok {
					b := round(bal, 2)
					p.ReserveUSD = &b
					parts = append(parts, fmt.Sprintf("reserve %.2f credits", b))
				}
			}
		}
		p.Summary = strings.Join(parts, " · ")
		q.Payable = p
	}
	return len(q.Windows) > 0 || q.Plan != "" || q.Account != ""
}

func staticLocalLimits(limits map[string]LocalLimit) func() map[string]LocalLimit {
	if limits == nil {
		return nil
	}
	return func() map[string]LocalLimit { return limits }
}

func resolveLocalLimits(fn func() map[string]LocalLimit) map[string]LocalLimit {
	if fn == nil {
		return nil
	}
	return fn()
}

// fetchCodexQuota queries Codex live rate limits via app-server RPC (and direct
// ChatGPT wham/usage OAuth API when available for extra model pools and reserve
// credits), falling back to the latest local ~/.codex/sessions rate_limits.
func fetchCodexQuota(name string, cfg *QuotaAccountConfig, localLimits map[string]LocalLimit, now int64) AccountQuota {
	return fetchCodexQuotaWithLimits(name, cfg, staticLocalLimits(localLimits), now)
}

func fetchCodexQuotaWithLimits(name string, cfg *QuotaAccountConfig, getLocalLimits func() map[string]LocalLimit, now int64) AccountQuota {
	q := AccountQuota{Name: name, Provider: "codex", Source: "live", FetchedAt: now}
	codexHome := ""
	if cfg != nil {
		codexHome = cfg.CodexHome
	}
	tok, aid := codexOAuthCreds(codexHome)
	if tok != "" && quotaCodexOAuthAPI != nil {
		if body, oerr := quotaCodexOAuthAPI(tok, aid); oerr == nil {
			if parseCodexWhamUsageJSON(body, &q) {
				if q.Account == "" && aid != "" {
					q.Account = aid
				}
				q.Source = "oauth-api"
				classifyQuota(&q)
				return q
			}
		}
	}
	raw, err := quotaCodexRPC(codexHome)
	if err == nil {
		if parseCodexRPCResponse(raw, &q) {
			if q.Account == "" && aid != "" {
				q.Account = aid
			}
			classifyQuota(&q)
			return q
		}
	}
	// Fallback to local log limits parsed from ~/.codex/sessions.
	var fallback []LocalLimit
	for _, lim := range resolveLocalLimits(getLocalLimits) {
		if lim.Provider == "codex" {
			fallback = append(fallback, lim)
		}
	}
	if len(fallback) > 0 {
		sort.Slice(fallback, func(i, j int) bool { return fallback[i].Name < fallback[j].Name })
		q.Source = "local-log"
		q.Plan = fallback[0].Plan
		if q.Account == "" && aid != "" {
			q.Account = aid
		}
		for _, lim := range fallback {
			q.Windows = append(q.Windows, QuotaWindow{
				Name:      lim.Name,
				Remaining: round(clamp(lim.RemPct, 0, 100), 1),
				Used:      round(clamp(lim.UsedPct, 0, 100), 1),
				ResetsAt:  lim.ResetsAt,
			})
		}
		if err != nil {
			q.Note = fmt.Sprintf("from local session log (live RPC unavailable: %v)", err)
		}
		classifyQuota(&q)
		return q
	}
	if q.Account == "" && aid != "" {
		q.Account = aid
	}
	q.Error = fmt.Sprintf("codex rateLimits unavailable: %v", err)
	classifyQuota(&q)
	return q
}

func parseCodexRPCResponse(raw []byte, q *AccountQuota) bool {
	type rlWin struct {
		UsedPercent        float64 `json:"usedPercent"`
		WindowDurationMins int64   `json:"windowDurationMins"`
		ResetsAt           int64   `json:"resetsAt"`
	}
	type rlEntry struct {
		LimitID   string `json:"limitId"`
		LimitName string `json:"limitName"`
		PlanType  string `json:"planType"`
		Primary   *rlWin `json:"primary"`
		Secondary *rlWin `json:"secondary"`
		Credits   *struct {
			HasCredits bool    `json:"hasCredits"`
			Unlimited  bool    `json:"unlimited"`
			Balance    *string `json:"balance"`
		} `json:"credits"`
	}
	var resp struct {
		Result *struct {
			AccountID           string              `json:"accountId"`
			RateLimits          *rlEntry            `json:"rateLimits"`
			RateLimitsByLimitID map[string]*rlEntry `json:"rateLimitsByLimitId"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil || resp.Result == nil {
		return false
	}
	q.Account = resp.Result.AccountID
	addEntry := func(group string, e *rlEntry) {
		if e == nil {
			return
		}
		if q.Plan == "" && e.PlanType != "" {
			q.Plan = e.PlanType
		}
		detail := ""
		if e.Credits != nil && e.Credits.HasCredits {
			p := &QuotaPayable{Enabled: true, Currency: "USD", Mode: "reserve"}
			if e.Credits.Unlimited {
				p.Mode = "unlimited"
				p.Summary = "credits unlimited"
				detail = "credits: unlimited"
			} else if e.Credits.Balance != nil {
				if bal, err := strconv.ParseFloat(strings.TrimPrefix(strings.TrimSpace(*e.Credits.Balance), "$"), 64); err == nil {
					b := round(bal, 2)
					p.ReserveUSD = &b
				}
				p.Summary = "reserve credits: " + *e.Credits.Balance
				detail = "credits: " + *e.Credits.Balance
			}
			if q.Payable == nil {
				q.Payable = p
			}
		}
		for _, w := range []*rlWin{e.Primary, e.Secondary} {
			if w == nil {
				continue
			}
			wname := windowName(w.WindowDurationMins)
			if wname == "" {
				wname = "window"
			}
			used := clamp(w.UsedPercent, 0, 100)
			q.Windows = append(q.Windows, QuotaWindow{
				Group:     group,
				Name:      wname,
				Remaining: round(100-used, 1),
				Used:      round(used, 1),
				WindowSec: w.WindowDurationMins * 60,
				ResetsAt:  w.ResetsAt,
				Detail:    detail,
			})
		}
	}
	if len(resp.Result.RateLimitsByLimitID) > 0 {
		keys := sortedKeys(resp.Result.RateLimitsByLimitID)
		for _, k := range keys {
			e := resp.Result.RateLimitsByLimitID[k]
			group := ""
			if len(keys) > 1 {
				group = e.LimitName
				if group == "" {
					group = k
				}
			}
			addEntry(group, e)
		}
	} else {
		addEntry("", resp.Result.RateLimits)
	}
	return len(q.Windows) > 0 || q.Plan != "" || q.Account != ""
}

// fetchCopilotQuota queries "gh api /copilot_internal/user", falling back to
// latest local quotaSnapshots from Copilot CLI session logs.
func fetchCopilotQuota(name string, cfg *QuotaAccountConfig, getLocalLimits func() map[string]LocalLimit, now int64) AccountQuota {
	q := AccountQuota{Name: name, Provider: "copilot", Source: "live", FetchedAt: now}
	args := []string{"api", "/copilot_internal/user"}
	if cfg != nil && cfg.GHHost != "" {
		args = append([]string{"api", "--hostname", cfg.GHHost}, "/copilot_internal/user")
	}
	raw, err := quotaRunCmd(quotaProbeTimeout, nil, "gh", args...)
	if err == nil {
		if parseCopilotUserJSON([]byte(raw), &q) {
			classifyQuota(&q)
			return q
		}
	}
	var fallback []LocalLimit
	for _, lim := range resolveLocalLimits(getLocalLimits) {
		if lim.Provider == "copilot" {
			fallback = append(fallback, lim)
		}
	}
	if len(fallback) > 0 {
		sort.Slice(fallback, func(i, j int) bool { return fallback[i].Name < fallback[j].Name })
		q.Source = "local-log"
		for _, lim := range fallback {
			q.Windows = append(q.Windows, QuotaWindow{
				Name:      lim.Name,
				Remaining: round(clamp(lim.RemPct, 0, 100), 1),
				Used:      round(clamp(lim.UsedPct, 0, 100), 1),
				Unlimited: lim.Unlimited,
				ResetsAt:  lim.ResetsAt,
			})
		}
		if err != nil {
			q.Note = fmt.Sprintf("from local session log (gh api unavailable: %v)", err)
		}
		classifyQuota(&q)
		return q
	}
	q.Error = fmt.Sprintf("copilot quota unavailable: %v", err)
	classifyQuota(&q)
	return q
}

func parseCopilotUserJSON(raw []byte, q *AccountQuota) bool {
	type snap struct {
		PercentRemaining float64 `json:"percent_remaining"`
		Unlimited        bool    `json:"unlimited"`
		Entitlement      int64   `json:"entitlement"`
		Remaining        int64   `json:"remaining"`
		OverageCount     int64   `json:"overage_count"`
		OveragePermitted bool    `json:"overage_permitted"`
		CreditsUsed      int64   `json:"credits_used"`
	}
	var doc struct {
		Login             string          `json:"login"`
		CopilotPlan       string          `json:"copilot_plan"`
		QuotaResetDateUTC string          `json:"quota_reset_date_utc"`
		QuotaResetDate    string          `json:"quota_reset_date"`
		QuotaSnapshots    map[string]snap `json:"quota_snapshots"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return false
	}
	q.Account = doc.Login
	q.Plan = doc.CopilotPlan
	resetText := doc.QuotaResetDateUTC
	if resetText == "" {
		resetText = doc.QuotaResetDate
	}
	resetsAt := parseUsageTime(resetText)
	if resetsAt == 0 && len(resetText) == 10 {
		if t, err := time.Parse("2006-01-02", resetText); err == nil {
			resetsAt = t.Unix()
		}
	}
	// Prefer canonical ordering: premium_interactions, chat, completions, then any others.
	order := []string{"premium_interactions", "chat", "completions"}
	seen := map[string]bool{}
	var keys []string
	for _, k := range order {
		if _, ok := doc.QuotaSnapshots[k]; ok {
			keys = append(keys, k)
			seen[k] = true
		}
	}
	for _, k := range sortedKeys(doc.QuotaSnapshots) {
		if !seen[k] {
			keys = append(keys, k)
		}
	}
	for _, k := range keys {
		s := doc.QuotaSnapshots[k]
		rem := clamp(s.PercentRemaining, 0, 100)
		var details []string
		if s.Entitlement > 0 {
			details = append(details, fmt.Sprintf("%d/%d left", s.Remaining, s.Entitlement))
		}
		if s.CreditsUsed > 0 {
			details = append(details, fmt.Sprintf("credits_used=%d", s.CreditsUsed))
		}
		if s.OverageCount > 0 {
			details = append(details, fmt.Sprintf("overage=%d", s.OverageCount))
		}
		if k == "premium_interactions" || s.OveragePermitted || s.CreditsUsed > 0 || s.OverageCount > 0 {
			if q.Payable == nil {
				q.Payable = &QuotaPayable{Mode: "overage"}
			}
			if s.OveragePermitted {
				q.Payable.Enabled = true
				q.Payable.OveragePermitted = true
			}
			q.Payable.CreditsUsed += s.CreditsUsed
			q.Payable.OverageCount += s.OverageCount
		}
		q.Windows = append(q.Windows, QuotaWindow{
			Name:      k,
			Remaining: round(rem, 1),
			Used:      round(100-rem, 1),
			Unlimited: s.Unlimited,
			WindowSec: 30 * 86400,
			ResetsAt:  resetsAt,
			ResetText: resetText,
			Detail:    strings.Join(details, ", "),
		})
	}
	if q.Payable != nil {
		var parts []string
		if q.Payable.OveragePermitted {
			parts = append(parts, "overage permitted")
		} else {
			parts = append(parts, "overage off")
		}
		if q.Payable.OverageCount > 0 {
			parts = append(parts, fmt.Sprintf("%d overage", q.Payable.OverageCount))
		}
		if q.Payable.CreditsUsed > 0 {
			parts = append(parts, fmt.Sprintf("%d credits used", q.Payable.CreditsUsed))
		}
		q.Payable.Summary = strings.Join(parts, " · ")
	}
	return len(q.Windows) > 0 || q.Account != "" || q.Plan != ""
}

// claudeStatusLinePath stores the latest rate-limit snapshot ingested via
// "agent-coord quota --ingest-claude".
func claudeStatusLinePath(name string) string {
	safe := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, name)
	return filepath.Join(filepath.Dir(quotaCachePath()), "claude-quota-"+safe+".json")
}

// parseClaudeCredentialsToken extracts an OAuth accessToken from Claude Code's
// credentials JSON payload (never printed or logged).
func parseClaudeCredentialsToken(data []byte) string {
	var creds struct {
		AccessToken   string `json:"accessToken"`
		ClaudeAiOauth struct {
			AccessToken string `json:"accessToken"`
		} `json:"claudeAiOauth"`
	}
	if json.Unmarshal(data, &creds) != nil {
		return ""
	}
	if tok := strings.TrimSpace(creds.ClaudeAiOauth.AccessToken); tok != "" {
		return tok
	}
	return strings.TrimSpace(creds.AccessToken)
}

// claudeOAuthToken returns a local Claude OAuth access token if present in
// CLAUDE_CODE_OAUTH_TOKEN, <claudeDir>/.credentials.json, or (on macOS) the
// Claude Code-credentials Keychain entry. Tokens are only held in memory and
// never printed, logged, or cached.
func claudeOAuthToken(claudeDir string) string {
	if tok := strings.TrimSpace(os.Getenv("CLAUDE_CODE_OAUTH_TOKEN")); tok != "" {
		return tok
	}
	defaultDir := filepath.Join(homeDir(), ".claude")
	explicitDir := claudeDir != ""
	if claudeDir == "" {
		if v := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); v != "" {
			claudeDir = expandUser(v)
			explicitDir = true
		} else {
			claudeDir = defaultDir
		}
	}
	if data, err := os.ReadFile(filepath.Join(claudeDir, ".credentials.json")); err == nil {
		if tok := parseClaudeCredentialsToken(data); tok != "" {
			return tok
		}
	}
	if goos == "darwin" {
		var services []string
		cleanDir := filepath.Clean(claudeDir)
		if explicitDir && cleanDir != filepath.Clean(defaultDir) {
			sum := sha256.Sum256([]byte(cleanDir))
			services = append(services, "Claude Code-credentials-"+hex.EncodeToString(sum[:])[:8])
		} else {
			services = append(services, "Claude Code-credentials")
		}
		for _, svc := range services {
			raw, err := quotaRunCmd(2*time.Second, nil, "security", "find-generic-password", "-s", svc, "-w")
			if err != nil {
				continue
			}
			if tok := parseClaudeCredentialsToken([]byte(raw)); tok != "" {
				return tok
			}
		}
	}
	return ""
}

var (
	claudeOAuthUsageCedarEndpoint = "https://api.anthropic.com/api/oauth/usage?cedar_ember=1"
	claudeOAuthUsageEndpoint      = "https://api.anthropic.com/api/oauth/usage"
)

func fetchClaudeOAuthUsage(token string) ([]byte, error) {
	return fetchClaudeOAuthUsageCtx(context.Background(), token)
}

func fetchClaudeOAuthUsageCtx(parentCtx context.Context, token string) ([]byte, error) {
	doReq := func(endpoint, ua string) (int, []byte, error) {
		ctx, cancel := context.WithTimeout(parentCtx, quotaProbeTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("anthropic-beta", "oauth-2025-04-20")
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", ua)
		resp, err := authHTTPClient.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
		return resp.StatusCode, body, err
	}
	// Request ?cedar_ember=1 first (includes free limit-reset credits inventory);
	// fall back to the plain endpoint on 400/403 just like CodexBar.
	code, body, err := doReq(claudeOAuthUsageCedarEndpoint, "claude-cli/2.1.0 (external, cli)")
	if err == nil && (code == http.StatusBadRequest || code == http.StatusForbidden) {
		code, body, err = doReq(claudeOAuthUsageEndpoint, "claude-code/2.1.0")
	}
	if err != nil {
		return nil, err
	}
	if code != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", code)
	}
	return body, nil
}

func parseClaudeUsageWindows(raw []byte) []QuotaWindow {
	type win struct {
		Utilization        float64  `json:"utilization"`
		UtilizationPrecise *float64 `json:"utilization_precise"`
		UsedPct            float64  `json:"used_percentage"`
		ResetsAt           any      `json:"resets_at"`
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(raw, &doc) != nil {
		return nil
	}
	// Support both OAuth API top-level keys (five_hour, seven_day, ...) and
	// statusLine nested {"rate_limits": {"five_hour": ..., "seven_day": ...}}.
	origDoc := doc
	if rlRaw, ok := doc["rate_limits"]; ok {
		var inner map[string]json.RawMessage
		if json.Unmarshal(rlRaw, &inner) == nil {
			doc = inner
		}
	}
	labels := [][2]string{
		{"five_hour", "5h"},
		{"seven_day", "weekly"},
		{"seven_day_sonnet", "weekly-sonnet"},
		{"seven_day_opus", "weekly-opus"},
	}
	var windows []QuotaWindow
	seenNames := map[string]bool{}
	for _, pair := range labels {
		r, ok := doc[pair[0]]
		if !ok || string(r) == "null" {
			continue
		}
		var w win
		if json.Unmarshal(r, &w) != nil {
			continue
		}
		used := w.Utilization
		if w.UtilizationPrecise != nil {
			used = *w.UtilizationPrecise
		} else if used == 0 && w.UsedPct > 0 {
			used = w.UsedPct
		}
		used = clamp(used, 0, 100)
		seenNames[pair[1]] = true
		windows = append(windows, QuotaWindow{
			Name:      pair[1],
			Remaining: round(100-used, 1),
			Used:      round(used, 1),
			ResetsAt:  parseUsageTime(w.ResetsAt),
		})
	}
	// Also parse scoped model limits from the newer OAuth API `limits` array
	// (e.g. weekly_scoped for Fable) without duplicating five_hour/seven_day.
	if limRaw, ok := origDoc["limits"]; ok && string(limRaw) != "null" {
		var limits []struct {
			Kind           string   `json:"kind"`
			Group          string   `json:"group"`
			Percent        float64  `json:"percent"`
			PercentPrecise *float64 `json:"percent_precise"`
			ResetsAt       any      `json:"resets_at"`
			Scope          *struct {
				Model *struct {
					DisplayName string `json:"display_name"`
				} `json:"model"`
			} `json:"scope"`
		}
		if json.Unmarshal(limRaw, &limits) == nil {
			for _, l := range limits {
				name := l.Group
				if name == "" {
					name = l.Kind
				}
				if l.Scope != nil && l.Scope.Model != nil && l.Scope.Model.DisplayName != "" {
					name = name + " (" + l.Scope.Model.DisplayName + ")"
				}
				if name == "" || seenNames[name] {
					continue
				}
				used := l.Percent
				if l.PercentPrecise != nil {
					used = *l.PercentPrecise
				}
				used = clamp(used, 0, 100)
				seenNames[name] = true
				windows = append(windows, QuotaWindow{
					Name:      name,
					Remaining: round(100-used, 1),
					Used:      round(used, 1),
					ResetsAt:  parseUsageTime(l.ResetsAt),
				})
			}
		}
	}
	return windows
}

// parseClaudeOAuthExtras extracts payable/overage credits (`extra_usage`,
// `spend`, `promo_credits`) and surface shares (`seven_day_breakdown`) from
// Claude's /api/oauth/usage response.
func parseClaudeOAuthExtras(raw []byte, q *AccountQuota) {
	var doc struct {
		ExtraUsage *struct {
			IsEnabled         bool     `json:"is_enabled"`
			MonthlyLimit      *float64 `json:"monthly_limit"`
			UsedCredits       *float64 `json:"used_credits"`
			Currency          string   `json:"currency"`
			SpendLimitReached bool     `json:"spend_limit_reached"`
			DisabledReason    string   `json:"disabled_reason"`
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
		} `json:"promo_credits"`
		SevenDayBreakdown *struct {
			Rows []struct {
				Key            string  `json:"key"`
				DisplayName    string  `json:"display_name"`
				Percent        float64 `json:"percent"`
				PercentOfLimit float64 `json:"percent_of_limit"`
			} `json:"rows"`
		} `json:"seven_day_breakdown"`
		CedarEmber *struct {
			Eligible bool `json:"eligible"`
			Grants   []struct {
				ResetsLeft int `json:"resets_left"`
				StartsAt   any `json:"starts_at"`
				EndsAt     any `json:"ends_at"`
			} `json:"grants"`
		} `json:"cedar_ember"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return
	}
	if doc.ExtraUsage != nil || doc.Spend != nil || doc.PromoCredits != nil {
		p := &QuotaPayable{Currency: "USD", Mode: "off"}
		if doc.ExtraUsage != nil {
			p.Enabled = doc.ExtraUsage.IsEnabled
			p.SpendLimitReached = doc.ExtraUsage.SpendLimitReached
			if doc.ExtraUsage.Currency != "" {
				p.Currency = doc.ExtraUsage.Currency
			}
			if doc.ExtraUsage.UsedCredits != nil {
				p.UsedUSD = round(*doc.ExtraUsage.UsedCredits/100, 2)
			}
			if doc.ExtraUsage.MonthlyLimit != nil && *doc.ExtraUsage.MonthlyLimit > 0 {
				lim := round(*doc.ExtraUsage.MonthlyLimit/100, 2)
				p.LimitUSD = &lim
			}
		}
		if doc.Spend != nil {
			if doc.Spend.Enabled {
				p.Enabled = true
			}
			if doc.Spend.Used != nil {
				if doc.Spend.Used.Currency != "" {
					p.Currency = doc.Spend.Used.Currency
				}
				u := minorToMajor(doc.Spend.Used.AmountMinor, doc.Spend.Used.Exponent)
				if u > 0 {
					p.UsedUSD = u
				}
			}
			if doc.Spend.Limit != nil && doc.Spend.Limit.AmountMinor > 0 {
				lim := minorToMajor(doc.Spend.Limit.AmountMinor, doc.Spend.Limit.Exponent)
				p.LimitUSD = &lim
			}
			if doc.Spend.Balance != nil && doc.Spend.Balance.AmountMinor > 0 {
				bal := minorToMajor(doc.Spend.Balance.AmountMinor, doc.Spend.Balance.Exponent)
				p.ReserveUSD = &bal
			}
		}
		if doc.PromoCredits != nil {
			if doc.PromoCredits.Remaining != nil && *doc.PromoCredits.Remaining > 0 {
				bal := round(*doc.PromoCredits.Remaining, 2)
				p.ReserveUSD = &bal
			} else if doc.PromoCredits.AmountMinor != nil && *doc.PromoCredits.AmountMinor > 0 {
				bal := minorToMajor(*doc.PromoCredits.AmountMinor, doc.PromoCredits.Exponent)
				p.ReserveUSD = &bal
			}
		}
		var parts []string
		if p.Enabled {
			if p.LimitUSD != nil {
				p.Mode = "capped"
				parts = append(parts, fmt.Sprintf("extra usage $%.2f / $%.2f", p.UsedUSD, *p.LimitUSD))
			} else {
				p.Mode = "unlimited"
				parts = append(parts, fmt.Sprintf("extra usage $%.2f used", p.UsedUSD))
			}
			if p.SpendLimitReached {
				parts = append(parts, "limit reached")
			}
		} else {
			p.Mode = "off"
			parts = append(parts, "extra usage off")
		}
		if p.ReserveUSD != nil && *p.ReserveUSD > 0 {
			parts = append(parts, fmt.Sprintf("reserve $%.2f", *p.ReserveUSD))
		}
		p.Summary = strings.Join(parts, " · ")
		q.Payable = p
	}
	if doc.SevenDayBreakdown != nil {
		for _, r := range doc.SevenDayBreakdown.Rows {
			name := firstNonEmpty(r.DisplayName, r.Key)
			if name == "" {
				continue
			}
			q.Breakdown = append(q.Breakdown, QuotaBreakdown{
				Name:           name,
				Percent:        round(r.Percent, 1),
				PercentOfLimit: round(r.PercentOfLimit, 1),
			})
		}
	}
	// Display-safe Limit Reset Credits (never decodes grant redemption IDs).
	if doc.CedarEmber != nil && doc.CedarEmber.Eligible {
		now := q.FetchedAt
		if now <= 0 {
			now = time.Now().Unix()
		}
		avail := 0
		var nextExp int64
		for _, g := range doc.CedarEmber.Grants {
			if g.ResetsLeft <= 0 || g.ResetsLeft > 50 {
				continue
			}
			startsAt := parseUsageTime(g.StartsAt)
			endsAt := parseUsageTime(g.EndsAt)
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
			sum := fmt.Sprintf("%d available", avail)
			if nextExp > 0 {
				sum += " (expires " + formatResetIn(nextExp, now) + ")"
			}
			q.ResetCredits = &QuotaResetCredits{
				Available:     avail,
				NextExpiresAt: nextExp,
				Summary:       sum,
			}
		}
	}
}

func fetchClaudeOAuthProfile(token string) ([]byte, error) {
	return fetchClaudeOAuthProfileCtx(context.Background(), token)
}

func fetchClaudeOAuthProfileCtx(parentCtx context.Context, token string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(parentCtx, quotaProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, claudeOAuthProfileEndpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "claude-code/2.1.0")
	resp, err := authHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return body, nil
}

// applyClaudeSubscriptionProfile reads the OAuth profile's live subscription
// state. Claude Code's local auth status caches the old plan after a
// cancellation/free downgrade, so the profile is authoritative. It returns
// inactive=true when the account has no active paid subscription (canceled or
// free tier), and the caller should not show stale paid windows.
func applyClaudeSubscriptionProfile(raw []byte, q *AccountQuota) (ok, inactive bool) {
	var doc struct {
		Account struct {
			HasClaudeMax bool `json:"has_claude_max"`
			HasClaudePro bool `json:"has_claude_pro"`
		} `json:"account"`
		Organization struct {
			OrganizationType   string `json:"organization_type"`
			SubscriptionStatus string `json:"subscription_status"`
			RateLimitTier      string `json:"rate_limit_tier"`
			PlanDisplayName    string `json:"plan_display_name"`
		} `json:"organization"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return false, false
	}
	status := strings.ToLower(strings.TrimSpace(doc.Organization.SubscriptionStatus))
	orgType := strings.ToLower(strings.TrimSpace(doc.Organization.OrganizationType))
	hasPaid := doc.Account.HasClaudeMax || doc.Account.HasClaudePro
	canceled := status == "canceled" || status == "cancelled" || strings.Contains(status, "cancel")
	freeTier := orgType == "claude_free" || strings.Contains(orgType, "free") || status == "free"
	if status == "" && freeTier {
		status = "free"
	}
	if status != "" {
		q.SubscriptionStatus = status
	} else if orgType != "" {
		q.SubscriptionStatus = orgType
	}
	if freeTier || (canceled && !hasPaid) {
		q.Plan = "free"
		if canceled {
			q.SubscriptionStatus = "canceled"
			q.Note = "Claude subscription canceled; account is on the free tier"
		} else {
			if q.SubscriptionStatus == "" {
				q.SubscriptionStatus = "free"
			}
			if q.Note == "" {
				q.Note = "Claude free tier"
			}
		}
		return true, true
	}
	if canceled {
		q.Note = "Claude subscription canceled"
	}
	if q.Plan == "" {
		q.Plan = firstNonEmpty(firstNonEmpty(doc.Organization.PlanDisplayName, doc.Organization.RateLimitTier), orgType)
	}
	return true, false
}

func fetchClaudeQuota(name string, cfg *QuotaAccountConfig, now int64) AccountQuota {
	q := AccountQuota{Name: name, Provider: "claude", Source: "live", FetchedAt: now}
	claudeDir := ""
	if cfg != nil {
		claudeDir = cfg.ConfigDir
	}

	// Read local token and optional fresh statusLine snapshot up front (local disk/env)
	// so we can overlap `claude auth status` with OAuth /profile + /usage.
	tok := claudeOAuthToken(claudeDir)
	type claudeStatusLineSnap struct {
		FetchedAt int64         `json:"fetched_at"`
		Windows   []QuotaWindow `json:"windows"`
	}
	var statusSnap claudeStatusLineSnap
	hasStatusSnap := false
	if data, err := os.ReadFile(claudeStatusLinePath(name)); err == nil {
		if json.Unmarshal(data, &statusSnap) == nil && len(statusSnap.Windows) > 0 && now-statusSnap.FetchedAt < 86400 {
			hasStatusSnap = true
		}
	}

	type claudeAuthParsed struct {
		LoggedIn         bool   `json:"loggedIn"`
		Email            string `json:"email"`
		OrgName          string `json:"orgName"`
		SubscriptionType string `json:"subscriptionType"`
		PlanTier         string `json:"planTier"`
	}
	type claudeAuthRes struct {
		raw    string
		err    error
		auth   claudeAuthParsed
		parsed bool
	}
	type claudeOAuthRes struct {
		profRaw   []byte
		profErr   error
		usageBody []byte
		usageErr  error
	}

	runCmdFn := quotaRunCmd
	profFn := quotaClaudeProfileAPI
	usageFn := quotaClaudeAPI
	isDefaultProfFn := reflect.ValueOf(profFn).Pointer() == reflect.ValueOf(fetchClaudeOAuthProfile).Pointer()
	isDefaultUsageFn := reflect.ValueOf(usageFn).Pointer() == reflect.ValueOf(fetchClaudeOAuthUsage).Pointer()

	runAuth := func() claudeAuthRes {
		raw, err := runCmdFn(quotaProbeTimeout, envWithOverride("CLAUDE_CONFIG_DIR", claudeDir), "claude", "auth", "status")
		res := claudeAuthRes{raw: raw, err: err}
		if err == nil && json.Unmarshal([]byte(raw), &res.auth) == nil {
			res.parsed = true
		}
		return res
	}

	var authRes claudeAuthRes
	var oauthRes claudeOAuthRes

	if tok != "" {
		// Run `claude auth status` concurrently with OAuth /profile (and /usage
		// when eligible), canceling/skipping outstanding network probes immediately
		// if auth status definitively reports loggedIn:false.
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		authCh := make(chan claudeAuthRes, 1)
		oauthCh := make(chan claudeOAuthRes, 1)

		go func() {
			defer restoreTerminalOnPanic()
			res := runAuth()
			if res.parsed && !res.auth.LoggedIn {
				cancel()
			}
			authCh <- res
		}()

		go func() {
			defer restoreTerminalOnPanic()
			var res claudeOAuthRes
			if isDefaultProfFn {
				res.profRaw, res.profErr = fetchClaudeOAuthProfileCtx(ctx, tok)
			} else {
				res.profRaw, res.profErr = profFn(tok)
			}
			skipUsage := hasStatusSnap || ctx.Err() != nil
			if !skipUsage {
				if res.profErr == nil {
					var probeQ AccountQuota
					if ok, inactive := applyClaudeSubscriptionProfile(res.profRaw, &probeQ); ok && inactive {
						skipUsage = true
					}
				} else if strings.Contains(res.profErr.Error(), "HTTP 401") || strings.Contains(res.profErr.Error(), "HTTP 403") {
					skipUsage = true
				} else if isQuotaTransportErr(res.profErr) {
					// Avoid doubling the probe timeout on a dropped network.
					skipUsage = true
					res.usageErr = res.profErr
				}
			}
			if !skipUsage {
				if isDefaultUsageFn {
					res.usageBody, res.usageErr = fetchClaudeOAuthUsageCtx(ctx, tok)
				} else {
					res.usageBody, res.usageErr = usageFn(tok)
				}
			}
			oauthCh <- res
		}()

		authRes = <-authCh
		if authRes.parsed && !authRes.auth.LoggedIn {
			cancel()
			q.Account = authRes.auth.Email
			q.Plan = firstNonEmpty(authRes.auth.PlanTier, authRes.auth.SubscriptionType)
			q.Error = "claude not logged in"
			classifyQuota(&q)
			return q
		}
		oauthRes = <-oauthCh
	} else {
		authRes = runAuth()
	}

	if authRes.err == nil {
		if authRes.parsed {
			q.Account = authRes.auth.Email
			q.Plan = firstNonEmpty(authRes.auth.PlanTier, authRes.auth.SubscriptionType)
			if !authRes.auth.LoggedIn {
				q.Error = "claude not logged in"
				classifyQuota(&q)
				return q
			}
		}
	} else {
		q.Error = fmt.Sprintf("claude auth status failed: %v", authRes.err)
	}

	profRaw, profErr := oauthRes.profRaw, oauthRes.profErr
	usageBody, usageErr := oauthRes.usageBody, oauthRes.usageErr

	if tok != "" {
		if profErr == nil {
			if ok, inactive := applyClaudeSubscriptionProfile(profRaw, &q); ok && inactive {
				// A canceled/free account must not show the stale cached plan
				// (max_20x) or a noisy usage-endpoint 429 error.
				q.Error = ""
				q.Windows = nil
				q.Payable = nil
				q.ResetCredits = nil
				classifyQuota(&q)
				return q
			}
		} else if strings.Contains(profErr.Error(), "HTTP 401") || strings.Contains(profErr.Error(), "HTTP 403") {
			// The cached claude auth status can still claim loggedIn/max after
			// the OAuth grant expired or was revoked. Do not keep presenting
			// that stale paid plan as active.
			q.Error = ""
			q.Plan = ""
			q.SubscriptionStatus = "expired"
			q.Windows = nil
			q.Payable = nil
			q.ResetCredits = nil
			q.Note = "Claude login expired or was rejected (" + profErr.Error() + "); run claude auth login"
			classifyQuota(&q)
			return q
		}
	}

	// 1. Check statusLine-ingested snapshot (zero API calls, never rate-limited).
	if hasStatusSnap {
		q.Windows = statusSnap.Windows
		q.Source = "statusline"
		q.FetchedAt = statusSnap.FetchedAt
		q.Error = ""
		classifyQuota(&q)
		return q
	}

	// 2. If a local OAuth token is present (env or .credentials.json), apply live usage.
	if tok != "" {
		if usageErr == nil {
			if wins := parseClaudeUsageWindows(usageBody); len(wins) > 0 {
				q.Windows = wins
				parseClaudeOAuthExtras(usageBody, &q)
				q.Source = "oauth-api"
				q.Error = ""
				classifyQuota(&q)
				return q
			}
		} else if q.Error == "" {
			q.Note = fmt.Sprintf("OAuth failed (%v); run claude or --ingest-claude", usageErr)
		}
	} else if q.Error == "" {
		q.Note = "account verified via claude auth status; add 'agent-quota --ingest-claude' as a Claude statusLine hook (or set CLAUDE_CODE_OAUTH_TOKEN) for live 5h/7d percentages"
	}
	classifyQuota(&q)
	return q
}

// ingestClaudeQuota reads Claude Code's documented statusLine JSON payload from
// stdin, extracts rate_limits (five_hour, seven_day, ...), and saves a snapshot
// for "agent-coord quota". Never prints secrets.
func ingestClaudeQuota(name string) error {
	if name == "" {
		name = "claude"
	}
	data, err := io.ReadAll(io.LimitReader(quotaStdin, 1024*1024))
	if err != nil {
		return err
	}
	windows := parseClaudeUsageWindows(data)
	if len(windows) == 0 {
		return nil // statusLine payload before first response may omit rate_limits
	}
	path := claudeStatusLinePath(name)
	now := int64(nowFn())
	snap := map[string]any{
		"fetched_at": now,
		"windows":    windows,
	}
	encoded, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	if err := atomicWriteFile(path, append(encoded, '\n'), 0o600); err != nil {
		return err
	}
	q := AccountQuota{
		Name:      name,
		Provider:  "claude",
		Source:    "statusline",
		FetchedAt: now,
		Windows:   windows,
	}
	classifyQuota(&q)
	_, _ = RecordQuotaHistory(filepath.Dir(quotaCachePath()), []AccountQuota{q}, LocalHostLabel(), now)
	return nil
}

// ---------------------------------------------------------------- orchestration & CLI

type quotaTarget struct {
	name     string
	provider string
	cfg      *QuotaAccountConfig
}

func resolveQuotaTargets(cfg *ElasticConfig, providerFilter string) []quotaTarget {
	filter := map[string]bool{}
	if strings.TrimSpace(providerFilter) != "" {
		for _, p := range strings.Split(providerFilter, ",") {
			p = strings.ToLower(strings.TrimSpace(p))
			if p != "" {
				filter[p] = true
			}
		}
	}
	var targets []quotaTarget
	covered := map[string]bool{}
	if cfg != nil && len(cfg.Quota.Accounts) > 0 {
		for _, name := range sortedKeys(cfg.Quota.Accounts) {
			acc := cfg.Quota.Accounts[name]
			if len(filter) == 0 || filter[acc.Provider] || filter[strings.ToLower(name)] {
				targets = append(targets, quotaTarget{name: name, provider: acc.Provider, cfg: acc})
				covered[acc.Provider] = true
			}
		}
	}
	candidates := DefaultQuotaProviders
	if len(filter) > 0 {
		candidates = SupportedQuotaProviders
	}
	for _, p := range candidates {
		if covered[p] {
			continue
		}
		if len(filter) == 0 || filter[p] {
			targets = append(targets, quotaTarget{name: p, provider: p})
		}
	}
	return targets
}

// claudeAuthAccount reads a non-secret email identifier from Claude Code's
// local .claude.json metadata without touching credentials or tokens.
func claudeAuthAccount(claudeDir string) string {
	defaultDir := filepath.Join(homeDir(), ".claude")
	explicitDir := claudeDir != ""
	if claudeDir == "" {
		if v := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); v != "" {
			claudeDir = expandUser(v)
			explicitDir = true
		} else {
			claudeDir = defaultDir
		}
	}
	candidates := []string{filepath.Join(claudeDir, ".claude.json")}
	if !explicitDir || filepath.Clean(claudeDir) == filepath.Clean(defaultDir) {
		candidates = append(candidates, filepath.Join(homeDir(), ".claude.json"))
	}
	for _, p := range candidates {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var doc struct {
			Email        string `json:"email"`
			OAuthAccount *struct {
				EmailAddress string `json:"emailAddress"`
			} `json:"oauthAccount"`
		}
		if json.Unmarshal(data, &doc) != nil {
			continue
		}
		if doc.OAuthAccount != nil && strings.TrimSpace(doc.OAuthAccount.EmailAddress) != "" {
			return strings.TrimSpace(doc.OAuthAccount.EmailAddress)
		}
		if strings.TrimSpace(doc.Email) != "" {
			return strings.TrimSpace(doc.Email)
		}
	}
	return ""
}

// ghHostUser reads the non-secret GitHub login ("user:") for ghHost from
// gh CLI's hosts.yml without ever reading oauth_token.
func ghHostUser(ghHost string) string {
	target := strings.ToLower(strings.TrimSpace(ghHost))
	if target == "" {
		target = "github.com"
	}
	var cfgDir string
	if v := strings.TrimSpace(os.Getenv("GH_CONFIG_DIR")); v != "" {
		cfgDir = expandUser(v)
	} else if v := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); v != "" {
		cfgDir = filepath.Join(expandUser(v), "gh")
	} else {
		cfgDir = filepath.Join(homeDir(), ".config", "gh")
	}
	data, err := os.ReadFile(filepath.Join(cfgDir, "hosts.yml"))
	if err != nil {
		return ""
	}
	inHost := false
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimRight(rawLine, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if line[0] != ' ' && line[0] != '\t' {
			key := strings.TrimSuffix(trimmed, ":")
			key = strings.Trim(key, `"'`)
			inHost = strings.EqualFold(key, target)
			continue
		}
		if !inHost {
			continue
		}
		k, v, ok := strings.Cut(trimmed, ":")
		if !ok {
			continue
		}
		if strings.TrimSpace(k) == "user" {
			u := strings.Trim(strings.TrimSpace(v), `"'`)
			if u != "" {
				return u
			}
		}
	}
	return ""
}

// localQuotaIdentity inspects cheap local metadata (auth files, non-peer-adopted
// previous cache, and local session log limits — zero network or subprocess calls)
// to determine this host's local account/plan identity for peer-cache matching.
func localQuotaIdentity(tgt quotaTarget, prev *AccountQuota, localLimits map[string]LocalLimit) (account, plan string) {
	return localQuotaIdentityWithLimits(tgt, prev, staticLocalLimits(localLimits))
}

func localQuotaIdentityWithLimits(tgt quotaTarget, prev *AccountQuota, getLocalLimits func() map[string]LocalLimit) (account, plan string) {
	switch tgt.provider {
	case "codex":
		codexHome := ""
		if tgt.cfg != nil {
			codexHome = tgt.cfg.CodexHome
		}
		_, account = codexOAuthCreds(codexHome)
		localLimits := resolveLocalLimits(getLocalLimits)
		for _, k := range sortedKeys(localLimits) {
			lim := localLimits[k]
			if lim.Provider == "codex" && strings.TrimSpace(lim.Plan) != "" {
				plan = strings.TrimSpace(lim.Plan)
				break
			}
		}
	case "grok":
		grokHome := ""
		if tgt.cfg != nil {
			grokHome = tgt.cfg.GrokHome
		}
		account = grokAuthAccount(grokHome)
	case "claude":
		claudeDir := ""
		if tgt.cfg != nil {
			claudeDir = tgt.cfg.ConfigDir
		}
		account = claudeAuthAccount(claudeDir)
	case "copilot":
		ghHost := ""
		if tgt.cfg != nil {
			ghHost = tgt.cfg.GHHost
		}
		account = ghHostUser(ghHost)
	case "gemini":
		override := ""
		if tgt.cfg != nil {
			override = tgt.cfg.ConfigDir
		}
		account = readGeminiActiveAccount(geminiDirWithOverride(homeDir(), override))
	case "opencode-go":
		dataDir := openCodeGoDataDir(tgt.cfg)
		for _, integration := range []string{"opencode-go", "opencode"} {
			if cred, ok := readOpenCodeGoAuthFileCredential(dataDir, integration); ok {
				account = cred.Account
				break
			}
		}
	case "openrouter":
		if prev != nil && !isPeerBorrowedQuota(*prev) && strings.TrimSpace(prev.Account) != "" {
			account = strings.TrimSpace(prev.Account)
		} else if creds, err := discoverOpenRouterCredentials(tgt.cfg); err == nil && len(creds) > 0 {
			account = openRouterAccountIdentity("", creds[0].Token)
		}
	}
	if prev != nil && !isPeerBorrowedQuota(*prev) {
		if account == "" {
			account = strings.TrimSpace(prev.Account)
		}
		if plan == "" {
			plan = strings.TrimSpace(prev.Plan)
		}
	}
	return account, plan
}

// peerQuotaMatchesLocal reports whether a peer's fresh healthy quota is safe to
// adopt for this host's target without masking a distinct local account or plan.
func peerQuotaMatchesLocal(tgt quotaTarget, localAcct, localPlan string, peer AccountQuota) bool {
	peerAcct := strings.TrimSpace(peer.Account)
	peerPlan := strings.TrimSpace(peer.Plan)
	peerName := strings.TrimSpace(peer.Name)
	localAcct = strings.TrimSpace(localAcct)
	localPlan = strings.TrimSpace(localPlan)

	isCustomTarget := tgt.cfg != nil && !strings.EqualFold(tgt.name, tgt.provider)
	if isCustomTarget {
		if localAcct != "" && peerAcct != "" {
			return strings.EqualFold(localAcct, peerAcct)
		}
		if !strings.EqualFold(peerName, tgt.name) {
			return false
		}
		if localPlan != "" && peerPlan != "" && !strings.EqualFold(localPlan, peerPlan) {
			return false
		}
		return true
	}

	// Default target: do not adopt a peer's explicitly named custom account
	// unless both share the exact same non-empty Account identity.
	if peerName != "" && !strings.EqualFold(peerName, tgt.provider) {
		if localAcct == "" || peerAcct == "" || !strings.EqualFold(localAcct, peerAcct) {
			return false
		}
	}
	if localAcct != "" {
		if peerAcct == "" || !strings.EqualFold(localAcct, peerAcct) {
			return false
		}
	}
	if localPlan != "" && peerPlan != "" && !strings.EqualFold(localPlan, peerPlan) {
		return false
	}
	return true
}

func selectPeerQuotaForTarget(tgt quotaTarget, localAcct, localPlan string, peers []fleetHostQuotas, quotaHost string, ttl, now int64) (AccountQuota, bool) {
	type peerMatch struct {
		q           AccountQuota
		host        string
		isQuotaHost bool
	}
	var best peerMatch
	found := false

	for _, ph := range peers {
		if ph.local || strings.TrimSpace(ph.host) == "" {
			continue
		}
		isQH := quotaHost != "" && fleetHostsMatch(ph.host, quotaHost)
		for _, pq := range ph.quotas {
			// Never adopt a peer-borrowed snapshot ("...@<other-host>"); only adopt
			// direct observations from the host that fetched them to prevent stale
			// boomerang echoes across the fleet.
			if isPeerBorrowedQuota(pq) {
				continue
			}
			if !strings.EqualFold(strings.TrimSpace(pq.Provider), tgt.provider) {
				continue
			}
			if pq.FetchedAt <= 0 || now-pq.FetchedAt > ttl {
				continue
			}
			if fleetQuotaQuality(pq) != 3 {
				continue
			}
			if !peerQuotaMatchesLocal(tgt, localAcct, localPlan, pq) {
				continue
			}
			cand := peerMatch{
				q:           pq,
				host:        ph.host,
				isQuotaHost: isQH,
			}
			better := !found ||
				cand.q.FetchedAt > best.q.FetchedAt ||
				(cand.q.FetchedAt == best.q.FetchedAt && cand.isQuotaHost && !best.isQuotaHost) ||
				(cand.q.FetchedAt == best.q.FetchedAt && cand.isQuotaHost == best.isQuotaHost && cand.host < best.host)
			if better {
				best = cand
				found = true
			}
		}
	}
	if !found {
		return AccountQuota{}, false
	}
	adopted := cloneAccountQuota(best.q)
	adopted.Name = tgt.name
	adopted.Source = tagQuotaSourceHost(adopted.Source, best.host)
	if idx := strings.LastIndex(adopted.Source, "@"); idx >= 0 && isLocalFleetTarget(adopted.Source[idx+1:]) {
		base := adopted.Source[:idx]
		if base == "" {
			base = "cached"
		}
		adopted.Source = base
	}
	return adopted, true
}

// collectQuotas fetches (or reads from cache) account quotas in parallel.
// On non-forced refreshes with fleet quota sharing enabled, fresh healthy peer
// caches are checked first (zero upstream API calls) and adopted when they
// match this host's local identity, avoiding redundant provider probes.
func collectQuotas(cfg *ElasticConfig, providerFilter string, refresh, cachedOnly bool, localLimits map[string]LocalLimit, now int64) QuotaReport {
	return collectQuotasWithLimits(cfg, providerFilter, refresh, cachedOnly, staticLocalLimits(localLimits), now)
}

func collectQuotasWithLimits(cfg *ElasticConfig, providerFilter string, refresh, cachedOnly bool, getLocalLimits func() map[string]LocalLimit, now int64) QuotaReport {
	ttl := int64(DefaultQuotaCacheTTL)
	if cfg != nil && cfg.Quota.CacheTTL > 0 {
		ttl = int64(cfg.Quota.CacheTTL)
	}
	cacheFile := quotaCachePath()
	cache := loadQuotaCache(cacheFile)
	targets := resolveQuotaTargets(cfg, providerFilter)

	results := make([]AccountQuota, len(targets))
	done := make([]bool, len(targets))
	canFallbackToCached := make([]bool, len(targets))

	cachedCopy := func(prev *AccountQuota) AccountQuota {
		cp := cloneAccountQuota(*prev)
		if now-cp.FetchedAt > 5 {
			cp.Source = markQuotaSourceCached(cp.Source)
		}
		enrichQuotaMetrics(&cp, now)
		return cp
	}

	shareQuotas := !refresh && !cachedOnly && fleetShareQuotasEnabled(cfg)
	quotaHost := ""
	isDesignatedPrimary := false
	if shareQuotas {
		quotaHost = fleetQuotaHost(cfg)
		isDesignatedPrimary = quotaHost != "" && isLocalFleetTarget(quotaHost)
	}
	canCheckPeers := shareQuotas && !isDesignatedPrimary

	// Pass 1: serve from local cache when valid.
	needPeerCheck := false
	for i, t := range targets {
		if !refresh {
			if prev := cache.Accounts[t.name]; prev != nil && (cachedOnly || now-prev.FetchedAt < ttl) {
				checkedAt := cache.PeerCheckedAt[t.name]
				peerCooledDown := checkedAt > 0 && checkedAt <= now && now-checkedAt < ttl
				if cachedOnly || !canCheckPeers || fleetQuotaQuality(*prev) == 3 || peerCooledDown {
					results[i] = cachedCopy(prev)
					done[i] = true
					continue
				}
				// Fresh but unhealthy (wins==0) and not yet peer-checked in this TTL:
				// allow one healthy peer upgrade check, otherwise negative-cache and
				// return cached entry without re-probing.
				canFallbackToCached[i] = true
				needPeerCheck = true
				continue
			}
		}
		if cachedOnly {
			results[i] = AccountQuota{
				Name: t.name, Provider: t.provider, Status: "unavailable",
				Source: "cached", Note: "not cached yet; run 'agent-quota --refresh'",
			}
			done[i] = true
			continue
		}
		if canCheckPeers {
			needPeerCheck = true
		}
	}

	var mu sync.Mutex
	cacheChanged := false
	snapshotsUpdated := false
	peersChecked := false

	// Pass 2: peer-first cache adoption (non-forced, non-cachedOnly, share_quotas enabled).
	if canCheckPeers && needPeerCheck {
		peersChecked = true
		localIdentResolved := make([]bool, len(targets))
		localAccts := make([]string, len(targets))
		localPlans := make([]string, len(targets))
		getIdent := func(i int) (string, string) {
			if !localIdentResolved[i] {
				localAccts[i], localPlans[i] = localQuotaIdentityWithLimits(targets[i], cache.Accounts[targets[i].name], getLocalLimits)
				localIdentResolved[i] = true
			}
			return localAccts[i], localPlans[i]
		}
		allSatisfied := func(peers []fleetHostQuotas) bool {
			for i, t := range targets {
				if done[i] {
					continue
				}
				la, lp := getIdent(i)
				if _, ok := selectPeerQuotaForTarget(t, la, lp, peers, quotaHost, ttl, now); !ok {
					return false
				}
			}
			return true
		}
		peerQuotas := collectFleetPeerQuotasStreaming(cfg, allSatisfied)
		for i, t := range targets {
			if done[i] {
				continue
			}
			if len(peerQuotas) > 0 {
				localAcct, localPlan := getIdent(i)
				if adopted, ok := selectPeerQuotaForTarget(t, localAcct, localPlan, peerQuotas, quotaHost, ttl, now); ok {
					enrichQuotaMetrics(&adopted, now)
					results[i] = adopted
					done[i] = true
					cp := cloneAccountQuota(adopted)
					cache.Accounts[t.name] = &cp
					delete(cache.PeerCheckedAt, t.name)
					cacheChanged = true
					snapshotsUpdated = true
					continue
				}
			}
			if canFallbackToCached[i] {
				if cache.PeerCheckedAt == nil {
					cache.PeerCheckedAt = map[string]int64{}
				}
				cache.PeerCheckedAt[t.name] = now
				cacheChanged = true
			}
		}
	}

	// Pass 3: fall back to fresh cached unhealthy entries without re-probing upstream.
	for i, t := range targets {
		if !done[i] && canFallbackToCached[i] {
			if prev := cache.Accounts[t.name]; prev != nil {
				results[i] = cachedCopy(prev)
				done[i] = true
			}
		}
	}

	// Pass 4: probe any remaining targets locally in parallel.
	var wg sync.WaitGroup
	for i, t := range targets {
		if done[i] {
			continue
		}
		wg.Add(1)
		go func(idx int, tgt quotaTarget) {
			defer restoreTerminalOnPanic()
			defer wg.Done()
			var q AccountQuota
			switch tgt.provider {
			case "agy":
				q = fetchAgyQuota(tgt.name, now)
			case "grok":
				q = fetchGrokQuota(tgt.name, tgt.cfg, now)
			case "codex":
				q = fetchCodexQuotaWithLimits(tgt.name, tgt.cfg, getLocalLimits, now)
			case "copilot":
				q = fetchCopilotQuota(tgt.name, tgt.cfg, getLocalLimits, now)
			case "claude":
				q = fetchClaudeQuota(tgt.name, tgt.cfg, now)
			case "gemini":
				q = fetchGeminiQuota(tgt.name, tgt.cfg, now)
			case "cursor":
				q = fetchCursorQuota(tgt.name, tgt.cfg, now)
			case "opencode-go":
				q = fetchOpenCodeGoQuota(tgt.name, tgt.cfg, now)
			case "openrouter":
				q = fetchOpenRouterQuota(tgt.name, tgt.cfg, now)
			default:
				q = AccountQuota{Name: tgt.name, Provider: tgt.provider, Status: "unavailable", Error: "unsupported provider"}
			}
			results[idx] = q
			mu.Lock()
			cp := cloneAccountQuota(q)
			cache.Accounts[tgt.name] = &cp
			if fleetQuotaQuality(cp) == 3 {
				delete(cache.PeerCheckedAt, tgt.name)
			} else if peersChecked || refresh {
				if cache.PeerCheckedAt == nil {
					cache.PeerCheckedAt = map[string]int64{}
				}
				cache.PeerCheckedAt[tgt.name] = now
			}
			cacheChanged = true
			snapshotsUpdated = true
			mu.Unlock()
		}(i, t)
	}
	wg.Wait()
	if cacheChanged {
		saveQuotaCacheWithRecord(cacheFile, cache, false)
	}
	if snapshotsUpdated && !cachedOnly && len(results) > 0 {
		_, _ = RecordQuotaHistory(filepath.Dir(cacheFile), results, LocalHostLabel(), now)
	}
	return QuotaReport{FetchedAt: now, Accounts: results}
}

func formatResetIn(resetsAt, now int64) string {
	if resetsAt <= 0 {
		return "-"
	}
	diff := resetsAt - now
	if diff <= 0 {
		return "now"
	}
	days := diff / 86400
	hours := (diff % 86400) / 3600
	mins := (diff % 3600) / 60
	switch {
	case days > 0:
		return fmt.Sprintf("in %dd %dh", days, hours)
	case hours > 0:
		return fmt.Sprintf("in %dh %dm", hours, mins)
	default:
		return fmt.Sprintf("in %dm", max(mins, 1))
	}
}

func cmdQuota(a *Args) error {
	if a.IngestClaude {
		return ingestClaudeQuota(a.Name)
	}
	if a.History || a.Events {
		return cmdQuotaHistory(a)
	}
	cfg := loadConfig(ConfigFile)
	now := int64(nowFn())
	var limitsOnce sync.Once
	var cachedLimits map[string]LocalLimit
	var getLocalLimits func() map[string]LocalLimit
	if !a.Cached {
		// Lazily load already-parsed local limits (e.g. Codex/Copilot) only if
		// a provider actually falls back to local usage tracking or codex peer matching.
		getLocalLimits = func() map[string]LocalLimit {
			limitsOnce.Do(func() {
				cachedLimits = quotaLoadLocalLimits()
			})
			return cachedLimits
		}
	}
	var statusRep ProviderStatusReport
	var statusWG sync.WaitGroup
	if !a.Cached {
		statusWG.Add(1)
		go func() {
			defer restoreTerminalOnPanic()
			defer statusWG.Done()
			statusRep = CollectProviderStatus("", nil, a.Refresh, now)
		}()
	}
	rep := collectQuotasWithLimits(cfg, a.Provider, a.Refresh, a.Cached, getLocalLimits, now)
	if strings.TrimSpace(a.Provider) == "" {
		rep.Accounts = cfg.Quota.Filter(rep.Accounts)
	}
	if a.Cached {
		statusRep = LoadProviderStatusCache("")
	} else {
		statusWG.Wait()
	}
	if len(statusRep.Statuses) > 0 {
		rep.ProviderStatus = statusRep.Statuses
	}
	if a.JSON {
		out("%s", marshalIndent(rep))
		return nil
	}
	out("%-14s %-12s %-30s %10s  %-12s  %-10s  %s", "ACCOUNT", "PLAN", "WINDOW", "REMAINING", "RESETS", "STATUS", "SOURCE")
	for _, acc := range rep.Accounts {
		plan := acc.Plan
		if plan == "" {
			plan = "-"
		}
		if len(acc.Windows) == 0 {
			msg := acc.Error
			if msg == "" {
				msg = acc.Note
			}
			out("%-14s %-12s %-30s %10s  %-12s  %-10s  %s",
				truncateRunes(acc.Name, 14), truncateRunes(plan, 12), "-", "-", "-", acc.Status, acc.Source)
			if msg != "" {
				out("  %s", msg)
			}
			continue
		}
		for i, w := range acc.Windows {
			acctCol, planCol, statusCol, srcCol := "", "", "", ""
			if i == 0 {
				acctCol = truncateRunes(acc.Name, 14)
				planCol = truncateRunes(plan, 12)
				statusCol = acc.Status
				srcCol = acc.Source
			}
			winLabel := w.Name
			if w.Group != "" {
				winLabel = w.Group + "/" + w.Name
			}
			remStr := fmt.Sprintf("%.1f%%", w.Remaining)
			if w.Unlimited {
				remStr = "unlimited"
			}
			resetStr := formatResetIn(w.ResetsAt, now)
			var extras []string
			if w.PaceText != "" && w.PaceText != "unlimited" {
				extras = append(extras, w.PaceText)
			}
			if w.Detail != "" {
				extras = append(extras, w.Detail)
			}
			extra := ""
			if len(extras) > 0 {
				extra = " (" + strings.Join(extras, "; ") + ")"
			}
			out("%-14s %-12s %-30s %10s  %-12s  %-10s  %s%s",
				acctCol, planCol, truncateRunes(winLabel, 30), remStr, resetStr, statusCol, srcCol, extra)
		}
		if acc.Payable != nil && acc.Payable.Summary != "" {
			out("  payable/reserve: %s", acc.Payable.Summary)
		}
		if acc.ResetCredits != nil && acc.ResetCredits.Summary != "" {
			out("  reset credits: %s", acc.ResetCredits.Summary)
		}
		if len(acc.Breakdown) > 0 {
			var bparts []string
			for _, b := range acc.Breakdown {
				if b.Percent > 0 || len(bparts) < 3 {
					bparts = append(bparts, fmt.Sprintf("%s %.0f%%", b.Name, b.Percent))
				}
			}
			if len(bparts) > 0 {
				out("  breakdown: %s", strings.Join(bparts, ", "))
			}
		}
		if acc.Note != "" {
			out("  note: %s", acc.Note)
		}
	}
	if warn := FormatDegradedStatusSummary(statusRep); warn != "" {
		out("provider status warning: %s", warn)
	}
	if credRep := CachedOrgCreditsSummary(""); credRep != nil {
		for _, acct := range credRep.Accounts {
			if acct.Status != "ok" && acct.Status != "info" {
				continue
			}
			if line := FormatOrgCreditSummaryLine(acct, now); line != "" {
				out("org/credits: %s", line)
			}
		}
	}
	return nil
}
