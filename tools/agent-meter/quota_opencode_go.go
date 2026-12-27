package meter

// OpenCode Go quota tracking via OpenCode's usage API:
//   - GET https://opencode.ai/inference/go/v1/usage with an API key
//   - GET https://opencode.ai/zen/go/v1/usage with an OAuth access token and
//     x-opencode-org-id
//
// Credentials are read locally and never printed, logged, or persisted:
//   - OPENCODE_GO_API_KEY or OPENCODE_API_KEY
//   - OpenCode 2.x "credential" table in <dataDir>/opencode.db
//     (or opencode-*.db / $OPENCODE_DB); prefers the "opencode-go" integration
//     and falls back to the active "opencode" integration
//   - legacy <dataDir>/auth.json ("opencode-go", then "opencode")
//
// The default data directory is $XDG_DATA_HOME/opencode or
// ~/.local/share/opencode; [quota.accounts.NAME] config_dir overrides it.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	openCodeGoKeyUsageEndpoint   = "https://opencode.ai/inference/go/v1/usage"
	openCodeGoOAuthUsageEndpoint = "https://opencode.ai/zen/go/v1/usage"
)

// Hooks replaceable in tests.
var (
	openCodeGoKeyEndpoint   = openCodeGoKeyUsageEndpoint
	openCodeGoOAuthEndpoint = openCodeGoOAuthUsageEndpoint
	quotaOpenCodeGoHTTPDo   = defaultOpenCodeGoHTTPDo
)

// openCodeGoCredential is one local OpenCode Go credential candidate. Token is
// held in memory only and is never serialized into quota results or errors.
type openCodeGoCredential struct {
	Kind        string // "key" or "oauth"
	Token       string
	OrgID       string
	ExpiresAtMS int64
	Account     string
	Origin      string // env name, credential-db, or auth-file
}

func defaultOpenCodeGoHTTPDo(req *http.Request) (int, []byte, error) {
	resp, err := authHTTPClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	return resp.StatusCode, body, err
}

// openCodeGoDataDir resolves the OpenCode data directory (which holds
// opencode.db and legacy auth.json). A config_dir may point directly at the
// data directory, at an XDG data root containing opencode/, or at a home
// directory containing .local/share/opencode/.
func openCodeGoDataDir(cfg *QuotaAccountConfig) string {
	if cfg != nil {
		if s := strings.TrimSpace(cfg.ConfigDir); s != "" {
			base := expandUser(s)
			cands := []string{
				base,
				filepath.Join(base, "opencode"),
				filepath.Join(base, ".local", "share", "opencode"),
			}
			for _, c := range cands {
				if openCodeGoDirHasData(c) {
					return c
				}
			}
			return base
		}
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
		return filepath.Join(expandUser(xdg), "opencode")
	}
	return filepath.Join(homeDir(), ".local", "share", "opencode")
}

func openCodeGoDirHasData(dir string) bool {
	for _, name := range []string{"opencode.db", "auth.json"} {
		if info, err := os.Stat(filepath.Join(dir, name)); err == nil && !info.IsDir() {
			return true
		}
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "opencode-*.db"))
	return len(matches) > 0
}

func openCodeGoDBPaths(dataDir string) []string {
	if v := strings.TrimSpace(os.Getenv("OPENCODE_DB")); v != "" && v != ":memory:" {
		p := expandUser(v)
		if !filepath.IsAbs(p) {
			p = filepath.Join(dataDir, p)
		}
		return []string{p}
	}
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		p = filepath.Clean(p)
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	add(filepath.Join(dataDir, "opencode.db"))
	matches, _ := filepath.Glob(filepath.Join(dataDir, "opencode-*.db"))
	sort.Strings(matches)
	for _, p := range matches {
		add(p)
	}
	return out
}

type openCodeGoCredMeta struct {
	OrgID      string `json:"orgID"`
	OrgIDAlt   string `json:"orgId"`
	Email      string `json:"email"`
	OrgName    string `json:"orgName"`
	AccountID  string `json:"accountID"`
	AccountAlt string `json:"accountId"`
}

type openCodeGoStoredCred struct {
	Type      string              `json:"type"`
	Key       string              `json:"key"`
	Access    string              `json:"access"`
	Expires   any                 `json:"expires"`
	AccountID string              `json:"accountId"`
	Metadata  *openCodeGoCredMeta `json:"metadata"`
}

func parseOpenCodeGoExpiryMS(v any) int64 {
	var n float64
	switch x := v.(type) {
	case float64:
		n = x
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		if err != nil {
			return 0
		}
		n = f
	default:
		return 0
	}
	if n <= 0 {
		return 0
	}
	if n > 1e12 {
		return int64(n)
	}
	if n > 1e9 {
		return int64(n * 1000)
	}
	return 0
}

func parseOpenCodeGoCredentialValue(raw []byte) (openCodeGoCredential, bool) {
	var doc openCodeGoStoredCred
	if json.Unmarshal(raw, &doc) != nil {
		return openCodeGoCredential{}, false
	}
	orgID := ""
	if doc.Metadata != nil {
		orgID = firstNonEmptyTrimmed(doc.Metadata.OrgID, doc.Metadata.OrgIDAlt)
	}
	account := ""
	if doc.Metadata != nil {
		account = firstNonEmptyTrimmed(doc.Metadata.Email, doc.Metadata.OrgName, doc.Metadata.AccountID, doc.Metadata.AccountAlt)
	}
	if account == "" {
		account = strings.TrimSpace(doc.AccountID)
	}
	switch strings.ToLower(strings.TrimSpace(doc.Type)) {
	case "key", "api":
		tok := strings.TrimSpace(doc.Key)
		if tok == "" {
			return openCodeGoCredential{}, false
		}
		return openCodeGoCredential{
			Kind:        "key",
			Token:       tok,
			OrgID:       orgID,
			Account:     account,
			ExpiresAtMS: parseOpenCodeGoExpiryMS(doc.Expires),
		}, true
	case "oauth":
		tok := strings.TrimSpace(doc.Access)
		if tok == "" {
			return openCodeGoCredential{}, false
		}
		return openCodeGoCredential{
			Kind:        "oauth",
			Token:       tok,
			OrgID:       orgID,
			ExpiresAtMS: parseOpenCodeGoExpiryMS(doc.Expires),
			Account:     account,
		}, true
	}
	return openCodeGoCredential{}, false
}

func readOpenCodeGoDBCredential(dataDir, integrationID string) (openCodeGoCredential, bool) {
	sql := "SELECT value FROM credential WHERE integration_id = '" + integrationID +
		"' AND COALESCE(active, 1) != 0 ORDER BY COALESCE(active, 1) DESC, time_updated DESC LIMIT 1;"
	for _, dbPath := range openCodeGoDBPaths(dataDir) {
		info, err := os.Stat(dbPath)
		if err != nil || info.IsDir() {
			continue
		}
		raw, err := runCursorSQLite(dbPath, sql)
		if err != nil {
			continue
		}
		for _, row := range splitSQLiteASCII(raw) {
			if len(row) < 1 {
				continue
			}
			val := strings.TrimSpace(row[0])
			if val == "" {
				continue
			}
			if cred, ok := parseOpenCodeGoCredentialValue([]byte(val)); ok {
				cred.Origin = "credential-db"
				return cred, true
			}
		}
	}
	return openCodeGoCredential{}, false
}

func readOpenCodeGoAuthFileCredential(dataDir, integrationID string) (openCodeGoCredential, bool) {
	data, err := os.ReadFile(filepath.Join(dataDir, "auth.json"))
	if err != nil {
		return openCodeGoCredential{}, false
	}
	var entries map[string]json.RawMessage
	if json.Unmarshal(data, &entries) != nil {
		return openCodeGoCredential{}, false
	}
	raw, ok := entries[integrationID]
	if !ok {
		// Legacy keys may carry a trailing slash.
		for k, v := range entries {
			if strings.TrimRight(k, "/") == integrationID {
				raw, ok = v, true
				break
			}
		}
	}
	if !ok {
		return openCodeGoCredential{}, false
	}
	cred, ok := parseOpenCodeGoCredentialValue(raw)
	if !ok {
		return openCodeGoCredential{}, false
	}
	cred.Origin = "auth-file"
	return cred, true
}

func discoverOpenCodeGoCredentials(cfg *QuotaAccountConfig) ([]openCodeGoCredential, error) {
	for _, key := range []string{"OPENCODE_GO_API_KEY", "OPENCODE_API_KEY"} {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			return []openCodeGoCredential{{Kind: "key", Token: v, Origin: key}}, nil
		}
	}
	dataDir := openCodeGoDataDir(cfg)
	var creds []openCodeGoCredential
	seen := map[string]bool{}
	add := func(c openCodeGoCredential, ok bool) {
		if !ok {
			return
		}
		dedupe := c.Kind + "\x00" + c.Token + "\x00" + c.OrgID
		if seen[dedupe] {
			return
		}
		seen[dedupe] = true
		creds = append(creds, c)
	}
	add(readOpenCodeGoDBCredential(dataDir, "opencode-go"))
	add(readOpenCodeGoAuthFileCredential(dataDir, "opencode-go"))
	add(readOpenCodeGoDBCredential(dataDir, "opencode"))
	add(readOpenCodeGoAuthFileCredential(dataDir, "opencode"))
	if len(creds) == 0 {
		return nil, fmt.Errorf("not signed in to OpenCode Go (no credential found in %s; run 'opencode auth login opencode-go' or set OPENCODE_GO_API_KEY)", dataDir)
	}
	return creds, nil
}

func isOpenCodeGoEntitlementError(body []byte) bool {
	var doc struct {
		Error struct {
			Type string `json:"type"`
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &doc) == nil {
		if strings.EqualFold(doc.Error.Type, "EntitlementError") || strings.EqualFold(doc.Error.Code, "entitlement_error") {
			return true
		}
	}
	return strings.Contains(strings.ToLower(string(body)), "entitlementerror")
}

type openCodeGoMeter struct {
	Status       string   `json:"status"`
	Percent      *float64 `json:"percent"`
	UsagePercent *float64 `json:"usagePercent"`
	ResetsAt     any      `json:"resetsAt"`
	ResetInSec   *int64   `json:"resetInSec"`
}

// parseOpenCodeGoUsageJSON decodes the nested {usage:{rolling,weekly,monthly}}
// response (and the early flat rollingUsage/weeklyUsage/monthlyUsage shape)
// into normalized 5h/weekly/monthly windows. A rate-limited meter is treated
// as exhausted even if its reported percentage is below 100.
func parseOpenCodeGoUsageJSON(raw []byte, q *AccountQuota, now int64) bool {
	if q == nil {
		return false
	}
	if now <= 0 {
		now = time.Now().Unix()
	}
	var doc struct {
		Plan  string `json:"plan"`
		Usage struct {
			Rolling *openCodeGoMeter `json:"rolling"`
			Weekly  *openCodeGoMeter `json:"weekly"`
			Monthly *openCodeGoMeter `json:"monthly"`
		} `json:"usage"`
		RollingUsage *openCodeGoMeter `json:"rollingUsage"`
		WeeklyUsage  *openCodeGoMeter `json:"weeklyUsage"`
		MonthlyUsage *openCodeGoMeter `json:"monthlyUsage"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return false
	}
	rolling := doc.Usage.Rolling
	if rolling == nil {
		rolling = doc.RollingUsage
	}
	weekly := doc.Usage.Weekly
	if weekly == nil {
		weekly = doc.WeeklyUsage
	}
	monthly := doc.Usage.Monthly
	if monthly == nil {
		monthly = doc.MonthlyUsage
	}
	if doc.Plan != "" && q.Plan == "" {
		q.Plan = strings.TrimSpace(doc.Plan)
	}
	meters := []struct {
		name string
		sec  int64
		m    *openCodeGoMeter
	}{
		{"5h", 5 * 3600, rolling},
		{"weekly", 7 * 86400, weekly},
		{"monthly", 30 * 86400, monthly},
	}
	for _, item := range meters {
		m := item.m
		if m == nil {
			continue
		}
		var usedPct float64
		switch {
		case m.Percent != nil:
			usedPct = *m.Percent
		case m.UsagePercent != nil:
			usedPct = *m.UsagePercent
		default:
			continue
		}
		limited := strings.EqualFold(strings.TrimSpace(m.Status), "rate-limited")
		used := clamp(usedPct, 0, 100)
		if limited {
			used = 100
		}
		resetsAt := parseUsageTime(m.ResetsAt)
		resetText := ""
		if s, ok := m.ResetsAt.(string); ok {
			resetText = strings.TrimSpace(s)
		}
		if resetsAt == 0 && m.ResetInSec != nil && *m.ResetInSec > 0 {
			resetsAt = now + *m.ResetInSec
		}
		used = round(used, 1)
		q.Windows = append(q.Windows, QuotaWindow{
			Name:      item.name,
			Remaining: round(100-used, 1),
			Used:      used,
			WindowSec: item.sec,
			ResetsAt:  resetsAt,
			ResetText: resetText,
		})
	}
	return len(q.Windows) > 0
}

// fetchOpenCodeGoCredential probes one OpenCode Go credential. It returns
// retryNext=true only when the credential itself is locally expired or rejected
// with HTTP 401/403 so network transport errors or timeouts abort the fallback
// loop immediately instead of multiplying serial timeouts.
func fetchOpenCodeGoCredential(cred openCodeGoCredential, name string, now int64) (AccountQuota, bool) {
	source := "live"
	endpoint := openCodeGoKeyEndpoint
	if cred.Kind == "oauth" {
		source = "oauth-api"
		endpoint = openCodeGoOAuthEndpoint
	}
	q := AccountQuota{
		Name:      name,
		Provider:  "opencode-go",
		Account:   cred.Account,
		Source:    source,
		FetchedAt: now,
	}
	if cred.Kind == "oauth" && cred.ExpiresAtMS > 0 && cred.ExpiresAtMS <= now*1000 {
		q.Error = "OpenCode OAuth token expired; run 'opencode' to sign in again"
		classifyQuota(&q)
		return q, true
	}
	ctx, cancel := context.WithTimeout(context.Background(), quotaProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		q.Error = fmt.Sprintf("opencode go usage request failed: %v", err)
		classifyQuota(&q)
		return q, false
	}
	req.Header.Set("Authorization", "Bearer "+cred.Token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "agent-coord")
	if cred.OrgID != "" {
		req.Header.Set("x-opencode-org-id", cred.OrgID)
	}
	code, body, err := quotaOpenCodeGoHTTPDo(req)
	if err != nil {
		q.Error = fmt.Sprintf("opencode go usage request failed: %v", err)
		classifyQuota(&q)
		return q, false
	}
	retryNext := false
	switch {
	case code == http.StatusUnauthorized:
		q.Error = "OpenCode Go credential rejected (HTTP 401); run 'opencode auth login opencode-go' or set OPENCODE_GO_API_KEY"
		retryNext = true
	case code == http.StatusForbidden:
		if isOpenCodeGoEntitlementError(body) {
			q.Error = "no active OpenCode Go subscription for this credential"
		} else {
			q.Error = "opencode go usage failed: HTTP 403"
		}
		retryNext = true
	case code != http.StatusOK:
		q.Error = fmt.Sprintf("opencode go usage failed: HTTP %d", code)
	default:
		if !parseOpenCodeGoUsageJSON(body, &q, now) {
			q.Error = "could not parse OpenCode Go usage response (no rolling/weekly/monthly meters)"
		}
	}
	classifyQuota(&q)
	return q, retryNext
}

// fetchOpenCodeGoQuota queries OpenCode's Go usage endpoint using local
// credentials (environment key, OpenCode's credential DB, or legacy auth.json).
func fetchOpenCodeGoQuota(name string, cfg *QuotaAccountConfig, now int64) AccountQuota {
	if now <= 0 {
		now = time.Now().Unix()
	}
	creds, err := discoverOpenCodeGoCredentials(cfg)
	if err != nil {
		q := AccountQuota{Name: name, Provider: "opencode-go", Source: "live", FetchedAt: now, Error: err.Error()}
		classifyQuota(&q)
		return q
	}
	var first AccountQuota
	for i, cred := range creds {
		q, retryNext := fetchOpenCodeGoCredential(cred, name, now)
		if q.Error == "" && len(q.Windows) > 0 {
			return q
		}
		if i == 0 {
			first = q
		}
		if !retryNext {
			return first
		}
	}
	return first
}
