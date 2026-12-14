package main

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
//
// Results are cached in <stateDir>/quota-cache.json (default TTL 5 min) so
// status and frequent checks stay instant and respect provider rate limits.

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	DefaultQuotaCacheTTL = 300 // seconds (5 min)
	quotaProbeTimeout    = 8 * time.Second
)

// DefaultQuotaProviders are probed when no custom [quota.accounts.*] are set.
var DefaultQuotaProviders = []string{"agy", "claude", "codex", "grok", "copilot"}

// QuotaConfig holds [quota] and [quota.accounts.NAME] settings from config.toml.
type QuotaConfig struct {
	CacheTTL float64                        // seconds; 0 -> DefaultQuotaCacheTTL
	Accounts map[string]*QuotaAccountConfig // name -> account definition
}

// QuotaAccountConfig defines one account to track under [quota.accounts.NAME].
type QuotaAccountConfig struct {
	Provider  string // agy, claude, codex, grok, copilot
	ConfigDir string // optional CLAUDE_CONFIG_DIR
	CodexHome string // optional CODEX_HOME
	GrokHome  string // optional GROK_HOME
	GHHost    string // optional GitHub hostname for gh api
}

// QuotaWindow is one rate-limit or credit window for an account.
type QuotaWindow struct {
	Name      string  `json:"name"`
	Group     string  `json:"group,omitempty"`
	Remaining float64 `json:"remaining_percent"`
	Used      float64 `json:"used_percent"`
	Unlimited bool    `json:"unlimited,omitempty"`
	ResetsAt  int64   `json:"resets_at,omitempty"`
	ResetText string  `json:"reset_text,omitempty"`
	Detail    string  `json:"detail,omitempty"`
}

// AccountQuota is the current quota snapshot for one provider account.
type AccountQuota struct {
	Name      string        `json:"name"`
	Provider  string        `json:"provider"`
	Account   string        `json:"account,omitempty"`
	Plan      string        `json:"plan,omitempty"`
	Status    string        `json:"status"` // ok, low, critical, unlimited, info, unavailable
	Source    string        `json:"source"` // live, local-log, statusline, oauth-api, cached
	FetchedAt int64         `json:"fetched_at"`
	Windows   []QuotaWindow `json:"windows,omitempty"`
	Note      string        `json:"note,omitempty"`
	Error     string        `json:"error,omitempty"`
}

// QuotaCache is persisted at <stateDir>/quota-cache.json.
type QuotaCache struct {
	Accounts map[string]*AccountQuota `json:"accounts"`
}

// QuotaReport is returned by "agent-coord quota --json".
type QuotaReport struct {
	FetchedAt int64          `json:"fetched_at"`
	Accounts  []AccountQuota `json:"accounts"`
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
	quotaCodexRPC            = fetchCodexRateLimitsRPC
	quotaClaudeAPI           = fetchClaudeOAuthUsage
	quotaCachePath           = func() string { return filepath.Join(filepath.Dir(StateFile), "quota-cache.json") }
	quotaStdin     io.Reader = os.Stdin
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
					default:
						config.Errors = append(config.Errors, fmt.Sprintf("%s: unknown setting quota.accounts.%s.%s", path, name, ak))
					}
				}
				if !contains(DefaultQuotaProviders, acc.Provider) {
					config.Errors = append(config.Errors, fmt.Sprintf("%s: quota.accounts.%s.provider must be one of %s; ignored",
						path, name, strings.Join(DefaultQuotaProviders, ", ")))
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
	c := &QuotaCache{Accounts: map[string]*AccountQuota{}}
	if path == "" {
		return c
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return c
	}
	var loaded QuotaCache
	if json.Unmarshal(data, &loaded) == nil && loaded.Accounts != nil {
		return &loaded
	}
	return c
}

func saveQuotaCache(path string, c *QuotaCache) {
	if path == "" || c == nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return
	}
	tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
	}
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
}

// ---------------------------------------------------------------- provider fetchers

func envWithOverride(key, val string) []string {
	if val == "" {
		return nil
	}
	return setEnv(os.Environ(), key, val)
}

// fetchAgyQuota parses "agy usage --json".
func fetchAgyQuota(name string, now int64) AccountQuota {
	q := AccountQuota{Name: name, Provider: "agy", Source: "live", FetchedAt: now}
	raw, err := quotaRunCmd(quotaProbeTimeout, nil, "agy", "usage", "--json")
	if err != nil {
		q.Error = fmt.Sprintf("agy usage failed: %v", err)
		classifyQuota(&q)
		return q
	}
	var doc struct {
		Status  string `json:"status"`
		Command struct {
			Data struct {
				Groups []struct {
					Name    string `json:"name"`
					Buckets []struct {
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
	for _, g := range doc.Command.Data.Groups {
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
				ResetsAt:  parseUsageTime(b.ResetTime),
				ResetText: b.ResetTime,
			})
		}
	}
	classifyQuota(&q)
	return q
}

// fetchGrokQuota parses "grok usage --json".
func fetchGrokQuota(name string, cfg *QuotaAccountConfig, now int64) AccountQuota {
	q := AccountQuota{Name: name, Provider: "grok", Source: "live", FetchedAt: now}
	var env []string
	if cfg != nil && cfg.GrokHome != "" {
		env = envWithOverride("GROK_HOME", cfg.GrokHome)
	}
	raw, err := quotaRunCmd(quotaProbeTimeout, env, "grok", "usage", "--json")
	if err != nil {
		q.Error = fmt.Sprintf("grok usage failed: %v", err)
		classifyQuota(&q)
		return q
	}
	var doc struct {
		Status      string  `json:"status"`
		Plan        string  `json:"plan"`
		Period      string  `json:"period"`
		UsedPercent float64 `json:"usedPercent"`
		ResetsAt    string  `json:"resetsAt"`
		PayAsYouGo  *struct {
			Mode      string  `json:"mode"`
			UsedCents float64 `json:"usedCents"`
		} `json:"payAsYouGo"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		q.Error = fmt.Sprintf("could not parse grok usage JSON: %v", err)
		classifyQuota(&q)
		return q
	}
	q.Plan = doc.Plan
	used := clamp(doc.UsedPercent, 0, 100)
	period := doc.Period
	if period == "" {
		period = "weekly"
	}
	detail := ""
	if doc.PayAsYouGo != nil && doc.PayAsYouGo.Mode != "" {
		detail = fmt.Sprintf("pay-as-you-go: %s ($%.2f)", doc.PayAsYouGo.Mode, doc.PayAsYouGo.UsedCents/100)
	}
	q.Windows = append(q.Windows, QuotaWindow{
		Name:      period,
		Remaining: round(100-used, 1),
		Used:      round(used, 1),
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

// fetchCodexQuota queries Codex live rate limits via app-server RPC, falling
// back to the latest local ~/.codex/sessions rate_limits entry.
func fetchCodexQuota(name string, cfg *QuotaAccountConfig, localLimits map[string]LocalLimit, now int64) AccountQuota {
	q := AccountQuota{Name: name, Provider: "codex", Source: "live", FetchedAt: now}
	codexHome := ""
	if cfg != nil {
		codexHome = cfg.CodexHome
	}
	raw, err := quotaCodexRPC(codexHome)
	if err == nil {
		if parseCodexRPCResponse(raw, &q) {
			classifyQuota(&q)
			return q
		}
	}
	// Fallback to local log limits parsed from ~/.codex/sessions.
	var fallback []LocalLimit
	for _, lim := range localLimits {
		if lim.Provider == "codex" {
			fallback = append(fallback, lim)
		}
	}
	if len(fallback) > 0 {
		sort.Slice(fallback, func(i, j int) bool { return fallback[i].Name < fallback[j].Name })
		q.Source = "local-log"
		q.Plan = fallback[0].Plan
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
			if e.Credits.Unlimited {
				detail = "credits: unlimited"
			} else if e.Credits.Balance != nil {
				detail = "credits: " + *e.Credits.Balance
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
func fetchCopilotQuota(name string, cfg *QuotaAccountConfig, localLimits map[string]LocalLimit, now int64) AccountQuota {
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
	for _, lim := range localLimits {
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
		q.Windows = append(q.Windows, QuotaWindow{
			Name:      k,
			Remaining: round(rem, 1),
			Used:      round(100-rem, 1),
			Unlimited: s.Unlimited,
			ResetsAt:  resetsAt,
			ResetText: resetText,
			Detail:    strings.Join(details, ", "),
		})
	}
	return len(q.Windows) > 0 || q.LoginOrPlanPresent()
}

func (q *AccountQuota) LoginOrPlanPresent() bool { return q.Account != "" || q.Plan != "" }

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

func fetchClaudeOAuthUsage(token string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), quotaProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.anthropic.com/api/oauth/usage", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "claude-code/2.0")
	resp, err := http.DefaultClient.Do(req)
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

func fetchClaudeQuota(name string, cfg *QuotaAccountConfig, now int64) AccountQuota {
	q := AccountQuota{Name: name, Provider: "claude", Source: "live", FetchedAt: now}
	claudeDir := ""
	if cfg != nil {
		claudeDir = cfg.ConfigDir
	}
	raw, err := quotaRunCmd(quotaProbeTimeout, envWithOverride("CLAUDE_CONFIG_DIR", claudeDir), "claude", "auth", "status")
	if err == nil {
		var auth struct {
			LoggedIn         bool   `json:"loggedIn"`
			Email            string `json:"email"`
			OrgName          string `json:"orgName"`
			SubscriptionType string `json:"subscriptionType"`
			PlanTier         string `json:"planTier"`
		}
		if json.Unmarshal([]byte(raw), &auth) == nil {
			q.Account = auth.Email
			q.Plan = auth.PlanTier
			if q.Plan == "" {
				q.Plan = auth.SubscriptionType
			}
			if !auth.LoggedIn {
				q.Error = "claude not logged in"
				classifyQuota(&q)
				return q
			}
		}
	} else {
		q.Error = fmt.Sprintf("claude auth status failed: %v", err)
	}

	// 1. Check statusLine-ingested snapshot (zero API calls, never rate-limited).
	if data, err := os.ReadFile(claudeStatusLinePath(name)); err == nil {
		var snap struct {
			FetchedAt int64         `json:"fetched_at"`
			Windows   []QuotaWindow `json:"windows"`
		}
		if json.Unmarshal(data, &snap) == nil && len(snap.Windows) > 0 && now-snap.FetchedAt < 86400 {
			q.Windows = snap.Windows
			q.Source = "statusline"
			q.FetchedAt = snap.FetchedAt
			q.Error = ""
			classifyQuota(&q)
			return q
		}
	}

	// 2. If a local OAuth token is present (env or .credentials.json), fetch live usage.
	if tok := claudeOAuthToken(claudeDir); tok != "" {
		if body, apiErr := quotaClaudeAPI(tok); apiErr == nil {
			if wins := parseClaudeUsageWindows(body); len(wins) > 0 {
				q.Windows = wins
				q.Source = "oauth-api"
				q.Error = ""
				classifyQuota(&q)
				return q
			}
		} else if q.Error == "" {
			q.Note = fmt.Sprintf("live OAuth usage query failed (%v); configure Claude statusLine with 'agent-coord quota --ingest-claude' for zero-API live limits", apiErr)
		}
	} else if q.Error == "" {
		q.Note = "account verified via claude auth status; add 'agent-coord quota --ingest-claude' as a Claude statusLine hook (or set CLAUDE_CODE_OAUTH_TOKEN) for live 5h/7d percentages"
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
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	snap := map[string]any{
		"fetched_at": int64(nowFn()),
		"windows":    windows,
	}
	encoded, _ := json.MarshalIndent(snap, "", "  ")
	tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	if err := os.WriteFile(tmp, append(encoded, '\n'), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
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
	for _, p := range DefaultQuotaProviders {
		if covered[p] {
			continue
		}
		if len(filter) == 0 || filter[p] {
			targets = append(targets, quotaTarget{name: p, provider: p})
		}
	}
	return targets
}

// collectQuotas fetches (or reads from cache) account quotas in parallel.
func collectQuotas(cfg *ElasticConfig, providerFilter string, refresh, cachedOnly bool, localLimits map[string]LocalLimit, now int64) QuotaReport {
	ttl := int64(DefaultQuotaCacheTTL)
	if cfg != nil && cfg.Quota.CacheTTL > 0 {
		ttl = int64(cfg.Quota.CacheTTL)
	}
	cacheFile := quotaCachePath()
	cache := loadQuotaCache(cacheFile)
	targets := resolveQuotaTargets(cfg, providerFilter)

	results := make([]AccountQuota, len(targets))
	var wg sync.WaitGroup
	var mu sync.Mutex
	cacheChanged := false

	for i, t := range targets {
		if !refresh {
			if prev := cache.Accounts[t.name]; prev != nil && (cachedOnly || now-prev.FetchedAt < ttl) {
				cp := *prev
				if cp.Source != "cached" && now-cp.FetchedAt > 5 {
					cp.Source = "cached"
				}
				results[i] = cp
				continue
			}
		}
		if cachedOnly {
			results[i] = AccountQuota{
				Name: t.name, Provider: t.provider, Status: "unavailable",
				Source: "cached", Note: "not cached yet; run 'agent-coord quota --refresh'",
			}
			continue
		}
		wg.Add(1)
		go func(idx int, tgt quotaTarget) {
			defer wg.Done()
			var q AccountQuota
			switch tgt.provider {
			case "agy":
				q = fetchAgyQuota(tgt.name, now)
			case "grok":
				q = fetchGrokQuota(tgt.name, tgt.cfg, now)
			case "codex":
				q = fetchCodexQuota(tgt.name, tgt.cfg, localLimits, now)
			case "copilot":
				q = fetchCopilotQuota(tgt.name, tgt.cfg, localLimits, now)
			case "claude":
				q = fetchClaudeQuota(tgt.name, tgt.cfg, now)
			default:
				q = AccountQuota{Name: tgt.name, Provider: tgt.provider, Status: "unavailable", Error: "unsupported provider"}
			}
			results[idx] = q
			mu.Lock()
			cp := q
			cache.Accounts[tgt.name] = &cp
			cacheChanged = true
			mu.Unlock()
		}(i, t)
	}
	wg.Wait()
	if cacheChanged {
		saveQuotaCache(cacheFile, cache)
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
	cfg := loadConfig(ConfigFile)
	now := int64(nowFn())
	var localLimits map[string]LocalLimit
	if !a.Cached {
		// Load any already-parsed local limits (e.g. Codex/Copilot) without blocking on a full scan.
		tr := newUsageTracker(UsageOptions{})
		localLimits = tr.LocalLimits()
	}
	rep := collectQuotas(cfg, a.Provider, a.Refresh, a.Cached, localLimits, now)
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
			extra := ""
			if w.Detail != "" {
				extra = " (" + w.Detail + ")"
			}
			out("%-14s %-12s %-30s %10s  %-12s  %-10s  %s%s",
				acctCol, planCol, truncateRunes(winLabel, 30), remStr, resetStr, statusCol, srcCol, extra)
		}
		if acc.Note != "" {
			out("  note: %s", acc.Note)
		}
	}
	return nil
}

// cachedQuotaSummaryAt returns a compact status summary from cachePath without
// making any network or subprocess calls (returns nil when empty).
func cachedQuotaSummaryAt(cachePath string) any {
	cache := loadQuotaCache(cachePath)
	if len(cache.Accounts) == 0 {
		return nil
	}
	out := make([]*AccountQuota, 0, len(cache.Accounts))
	for _, k := range sortedKeys(cache.Accounts) {
		out = append(out, cache.Accounts[k])
	}
	return out
}

func printStatusQuota(s map[string]any) {
	items, ok := s["quota"].([]any)
	if !ok || len(items) == 0 {
		return
	}
	var parts []string
	for _, raw := range items {
		acc, _ := raw.(map[string]any)
		name := str(acc["name"])
		status := str(acc["status"])
		wins, _ := acc["windows"].([]any)
		if len(wins) == 0 {
			if plan := str(acc["plan"]); plan != "" {
				parts = append(parts, fmt.Sprintf("%s(%s)", name, plan))
			}
			continue
		}
		if status == "unlimited" {
			parts = append(parts, name+"=unlim")
			continue
		}
		minRem := 100.0
		minWin := ""
		for _, wr := range wins {
			w, _ := wr.(map[string]any)
			if truthy(w["unlimited"]) {
				continue
			}
			r := fv(w["remaining_percent"])
			if minWin == "" || r < minRem {
				minRem = r
				minWin = str(w["name"])
			}
		}
		if minWin != "" {
			parts = append(parts, fmt.Sprintf("%s=%.0f%%(%s)", name, minRem, minWin))
		}
	}
	if len(parts) > 0 {
		out("quota (cached): %s", strings.Join(parts, "  "))
	}
}
