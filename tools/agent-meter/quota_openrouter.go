package meter

// OpenRouter quota tracking via OpenRouter's API:
//   - GET https://openrouter.ai/api/v1/key (key spend limit and daily/weekly/monthly usage)
//   - GET https://openrouter.ai/api/v1/credits (account credit balance)
//
// Credentials are read locally and never printed, cached, or persisted:
//   - OPENROUTER_API_KEY
//   - [quota.accounts.NAME] key_file (optional single-line API key file)
//   - Pi/omp auth.json ("openrouter")
//   - OpenCode credential DB or auth.json ("openrouter")
//   - DeepSeek Harness .env ($DSH_HOME/.env or ~/.dsh/.env OPENROUTER_API_KEY)
//
// [quota.accounts.NAME] config_dir overrides where Pi/OpenCode credentials are
// searched. Without one the default ~/.pi/agent, ~/.omp/agent and
// $XDG_DATA_HOME/opencode (~/.local/share/opencode) locations are used.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	openRouterKeyUsageEndpoint = "https://openrouter.ai/api/v1/key"
	openRouterCreditsEndpoint  = "https://openrouter.ai/api/v1/credits"
)

// Hooks replaceable in tests.
var (
	openRouterKeyEndpoint = openRouterKeyUsageEndpoint
	openRouterCreditsURL  = openRouterCreditsEndpoint
	quotaOpenRouterHTTPDo = authHTTPDo256K
)

type openRouterCredential struct {
	Token   string
	Origin  string
	Account string
}

// openRouterAccountIdentity keeps a human key label, but replaces OpenRouter's
// default masked-key label (sk-or-v1-....) or an empty label with a stable
// non-secret fingerprint so fleet quota merging can deduplicate the same key
// across machines without displaying key material.
func openRouterAccountIdentity(label, token string) string {
	label = strings.TrimSpace(label)
	if label != "" && !strings.HasPrefix(strings.ToLower(label), "sk-or-") {
		return label
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(token))
	return "key-" + hex.EncodeToString(sum[:6])
}

func openRouterCredentialUsable(token string) bool {
	token = strings.TrimSpace(token)
	if token == "" {
		return false
	}
	// Pi can store "!command" or shell-style values; never execute them here.
	if strings.HasPrefix(token, "!") || strings.HasPrefix(token, "$") || strings.HasPrefix(token, "op://") {
		return false
	}
	if strings.ContainsAny(token, "\r\n") {
		return false
	}
	return true
}

func openRouterCredentialFromJSON(raw []byte) (openRouterCredential, bool) {
	var entry struct {
		Type      string `json:"type"`
		Key       string `json:"key"`
		Access    string `json:"access"`
		AccountID string `json:"accountId"`
		Metadata  *struct {
			Email   string `json:"email"`
			OrgName string `json:"orgName"`
		} `json:"metadata"`
	}
	if json.Unmarshal(raw, &entry) != nil {
		return openRouterCredential{}, false
	}
	token := strings.TrimSpace(entry.Key)
	if token == "" {
		token = strings.TrimSpace(entry.Access)
	}
	if !openRouterCredentialUsable(token) {
		return openRouterCredential{}, false
	}
	account := ""
	if entry.Metadata != nil {
		account = firstNonEmptyTrimmed(entry.Metadata.Email, entry.Metadata.OrgName)
	}
	if account == "" {
		account = strings.TrimSpace(entry.AccountID)
	}
	return openRouterCredential{Token: token, Account: account}, true
}

func readOpenRouterAuthEntry(path string) (openRouterCredential, bool) {
	raw, ok := readOpenCodeAuthJSONEntry(path, "openrouter", true)
	if !ok {
		return openRouterCredential{}, false
	}
	cred, ok := openRouterCredentialFromJSON(raw)
	if !ok {
		return openRouterCredential{}, false
	}
	cred.Origin = path
	return cred, true
}

func readOpenRouterDBCredential(dbPath string) (openRouterCredential, bool) {
	var out openRouterCredential
	var matched bool
	if queryOpenCodeCredentialDB(dbPath, "openrouter", func(val []byte) bool {
		if cred, ok := openRouterCredentialFromJSON(val); ok {
			cred.Origin = dbPath
			out, matched = cred, true
			return true
		}
		return false
	}) && matched {
		return out, true
	}
	return openRouterCredential{}, false
}

func dedupeCleanPaths(paths []string) []string {
	out := make([]string, 0, len(paths))
	seen := make(map[string]bool, len(paths))
	for _, p := range paths {
		p = filepath.Clean(p)
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

func openRouterDataDirs(cfg *QuotaAccountConfig) []string {
	if cfg != nil {
		if s := strings.TrimSpace(cfg.ConfigDir); s != "" {
			base := expandUser(s)
			// An explicit config_dir may point at a Pi agent directory, an
			// OpenCode data directory, or a home directory containing either.
			return dedupeCleanPaths([]string{
				base,
				filepath.Join(base, "opencode"),
				filepath.Join(base, ".local", "share", "opencode"),
				filepath.Join(base, ".pi", "agent"),
				filepath.Join(base, ".omp", "agent"),
			})
		}
	}
	cands := []string{
		filepath.Join(homeDir(), ".pi", "agent"),
		filepath.Join(homeDir(), ".omp", "agent"),
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
		cands = append(cands, filepath.Join(expandUser(xdg), "opencode"))
	}
	cands = append(cands, filepath.Join(homeDir(), ".local", "share", "opencode"))
	return dedupeCleanPaths(cands)
}

func openRouterDBCredentialPaths(cfg *QuotaAccountConfig) []string {
	var cands []string
	for _, dir := range openRouterDataDirs(cfg) {
		cands = append(cands, filepath.Join(dir, "opencode.db"))
		matches, _ := filepath.Glob(filepath.Join(dir, "opencode-*.db"))
		sort.Strings(matches)
		cands = append(cands, matches...)
	}
	return dedupeCleanPaths(cands)
}

func openRouterAuthFiles(cfg *QuotaAccountConfig) []string {
	dirs := openRouterDataDirs(cfg)
	cands := make([]string, 0, len(dirs)+1)
	for _, dir := range dirs {
		cands = append(cands, filepath.Join(dir, "auth.json"))
	}
	if cfg == nil || strings.TrimSpace(cfg.ConfigDir) == "" {
		cands = append(cands, filepath.Join(homeDir(), ".config", "opencode", "auth.json"))
	}
	return dedupeCleanPaths(cands)
}

func openRouterDSHEnvFiles(cfg *QuotaAccountConfig) []string {
	var cands []string
	if cfg != nil && strings.TrimSpace(cfg.ConfigDir) != "" {
		base := expandUser(strings.TrimSpace(cfg.ConfigDir))
		cands = append(cands, filepath.Join(base, ".env"), filepath.Join(base, ".dsh", ".env"))
		return dedupeCleanPaths(cands)
	}
	if v := strings.TrimSpace(os.Getenv("DSH_HOME")); v != "" {
		cands = append(cands, filepath.Join(expandUser(v), ".env"))
	}
	cands = append(cands, filepath.Join(homeDir(), ".dsh", ".env"))
	return dedupeCleanPaths(cands)
}

func readOpenRouterEnvFile(path string) (openRouterCredential, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return openRouterCredential{}, false
	}
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") || strings.HasPrefix(line, "export\t") {
			line = strings.TrimSpace(line[len("export"):])
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(k) != "OPENROUTER_API_KEY" {
			continue
		}
		val := strings.TrimSpace(v)
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = strings.TrimSpace(val[1 : len(val)-1])
		}
		if !openRouterCredentialUsable(val) {
			continue
		}
		return openRouterCredential{Token: val, Origin: "dsh-env"}, true
	}
	return openRouterCredential{}, false
}

func readOpenRouterKeyFile(path string) (openRouterCredential, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return openRouterCredential{}, err
	}
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "OPENROUTER_API_KEY=")
		line = strings.Trim(strings.TrimSpace(line), `"'`)
		if !openRouterCredentialUsable(line) {
			continue
		}
		return openRouterCredential{Token: line, Origin: "key-file"}, nil
	}
	return openRouterCredential{}, fmt.Errorf("no usable OpenRouter API key in key_file")
}

func discoverOpenRouterCredentials(cfg *QuotaAccountConfig) ([]openRouterCredential, error) {
	if cfg != nil && strings.TrimSpace(cfg.KeyFile) != "" {
		cred, err := readOpenRouterKeyFile(cfg.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("OpenRouter key_file: %v", err)
		}
		return []openRouterCredential{cred}, nil
	}
	hasConfigDir := cfg != nil && strings.TrimSpace(cfg.ConfigDir) != ""
	if !hasConfigDir {
		for _, key := range []string{"OPENROUTER_API_KEY"} {
			if v := strings.TrimSpace(os.Getenv(key)); v != "" {
				if openRouterCredentialUsable(v) {
					return []openRouterCredential{{Token: v, Origin: key}}, nil
				}
			}
		}
	}
	var creds []openRouterCredential
	seen := map[string]bool{}
	add := func(c openRouterCredential, ok bool) {
		if !ok || !openRouterCredentialUsable(c.Token) {
			return
		}
		if seen[c.Token] {
			return
		}
		seen[c.Token] = true
		creds = append(creds, c)
	}
	for _, path := range openRouterAuthFiles(cfg) {
		add(readOpenRouterAuthEntry(path))
	}
	for _, path := range openRouterDBCredentialPaths(cfg) {
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			add(readOpenRouterDBCredential(path))
		}
	}
	for _, path := range openRouterDSHEnvFiles(cfg) {
		add(readOpenRouterEnvFile(path))
	}
	if len(creds) == 0 {
		return nil, fmt.Errorf("not signed in to OpenRouter (set OPENROUTER_API_KEY or add an openrouter key to Pi/OpenCode auth)")
	}
	return creds, nil
}

func openRouterFloat(data map[string]any, names ...string) (float64, bool) {
	for _, name := range names {
		if f, ok := floatAt(data, name); ok && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return f, true
		}
	}
	return 0, false
}

func openRouterResetWindow(reset string, now int64) (string, int64, int64) {
	r := strings.ToLower(strings.TrimSpace(reset))
	if now <= 0 {
		now = time.Now().Unix()
	}
	t := time.Unix(now, 0).UTC()
	switch r {
	case "daily", "day":
		next := time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, time.UTC)
		return "daily", 86400, next.Unix()
	case "weekly", "week":
		// Reset at the next UTC Monday 00:00.
		days := (8 - int(t.Weekday())) % 7
		if days == 0 {
			days = 7
		}
		next := time.Date(t.Year(), t.Month(), t.Day()+days, 0, 0, 0, 0, time.UTC)
		return "weekly", 7 * 86400, next.Unix()
	case "monthly", "month":
		next := time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, time.UTC)
		return "monthly", 30 * 86400, next.Unix()
	default:
		return "key limit", 0, 0
	}
}

// parseOpenRouterQuotaJSON applies /key and /credits payloads to q. It returns
// true when at least one usable value was parsed.
func parseOpenRouterQuotaJSON(keyRaw, creditsRaw []byte, q *AccountQuota, now int64) bool {
	if q == nil {
		return false
	}
	if now <= 0 {
		now = time.Now().Unix()
	}
	var keyData map[string]any
	keyOK := false
	if len(keyRaw) > 0 {
		var doc struct {
			Data map[string]any `json:"data"`
		}
		if json.Unmarshal(keyRaw, &doc) == nil && doc.Data != nil {
			keyData = doc.Data
			keyOK = true
		}
	}
	var creditsData map[string]any
	creditsOK := false
	if len(creditsRaw) > 0 {
		var doc struct {
			Data map[string]any `json:"data"`
		}
		if json.Unmarshal(creditsRaw, &doc) == nil && doc.Data != nil {
			creditsData = doc.Data
			creditsOK = true
		}
	}
	hasWindow := false
	var keyLimit, keyRemaining *float64
	keyHasUsage := false
	var usageDaily, usageWeekly, usageMonthly float64
	hasDaily, hasWeekly, hasMonthly := false, false, false
	if keyOK {
		if label := strings.TrimSpace(strAt(keyData, "label")); label != "" {
			q.Account = label
		}
		if free, ok := keyData["is_free_tier"].(bool); ok && free {
			q.Plan = "free"
		}
		if v, ok := openRouterFloat(keyData, "limit"); ok && v > 0 {
			keyLimit = optCost(v, true)
		}
		if v, ok := openRouterFloat(keyData, "limit_remaining", "limitRemaining"); ok {
			keyRemaining = optCost(v, true)
		}
		if _, ok := openRouterFloat(keyData, "usage"); ok {
			keyHasUsage = true
		}
		if v, ok := openRouterFloat(keyData, "usage_daily", "usageDaily"); ok {
			usageDaily, hasDaily = v, true
		}
		if v, ok := openRouterFloat(keyData, "usage_weekly", "usageWeekly"); ok {
			usageWeekly, hasWeekly = v, true
		}
		if v, ok := openRouterFloat(keyData, "usage_monthly", "usageMonthly"); ok {
			usageMonthly, hasMonthly = v, true
		}
	}
	var totalCredits, totalUsage float64
	creditsHasTotals := false
	if creditsOK {
		tc, okTC := openRouterFloat(creditsData, "total_credits", "totalCredits")
		tu, okTU := openRouterFloat(creditsData, "total_usage", "totalUsage")
		if okTC && okTU {
			totalCredits, totalUsage = tc, tu
			creditsHasTotals = true
		}
	}
	if keyOK && keyLimit != nil && keyRemaining != nil && *keyLimit > 0 {
		rem := clamp(*keyRemaining, 0, *keyLimit)
		usedUSD := max(0, *keyLimit-rem)
		resetName, winSec, resetsAt := openRouterResetWindow(strAt(keyData, "limit_reset"), now)
		if reset, ok := keyData["limitReset"].(string); ok && strings.TrimSpace(reset) != "" {
			resetName, winSec, resetsAt = openRouterResetWindow(reset, now)
		}
		remPct := round(100*rem / *keyLimit, 1)
		usedPct := round(100*usedUSD / *keyLimit, 1)
		win := QuotaWindow{
			Name:      resetName,
			Remaining: remPct,
			Used:      usedPct,
			WindowSec: winSec,
			ResetsAt:  resetsAt,
			Detail:    fmt.Sprintf("$%.2f remaining of $%.2f key limit", rem, *keyLimit),
		}
		remDollars := round(rem, 2)
		limitDollars := round(*keyLimit, 2)
		usedDollars := round(usedUSD, 2)
		win.RemainingUSD = &remDollars
		win.LimitUSD = &limitDollars
		win.UsedUSD = &usedDollars
		q.Windows = append(q.Windows, win)
		hasWindow = true
	}
	if creditsHasTotals && totalCredits > 0 {
		balance := max(0, totalCredits-totalUsage)
		remPct := round(clamp(100*balance/totalCredits, 0, 100), 1)
		usedPct := round(clamp(100*totalUsage/totalCredits, 0, 100), 1)
		remUSD := round(balance, 2)
		limitUSD := round(totalCredits, 2)
		usedUSD := round(totalUsage, 2)
		q.Windows = append(q.Windows, QuotaWindow{
			Name:         "credits",
			Remaining:    remPct,
			Used:         usedPct,
			RemainingUSD: &remUSD,
			LimitUSD:     &limitUSD,
			UsedUSD:      &usedUSD,
			Detail:       fmt.Sprintf("$%.2f remaining of $%.2f credits", balance, totalCredits),
		})
		hasWindow = true
	}
	if creditsHasTotals && totalCredits > 0 {
		balance := max(0, totalCredits-totalUsage)
		lim := round(totalCredits, 2)
		res := round(balance, 2)
		p := &QuotaPayable{
			Enabled:    true,
			Currency:   "USD",
			Mode:       "credits",
			UsedUSD:    round(totalUsage, 2),
			LimitUSD:   &lim,
			ReserveUSD: &res,
			Summary:    fmt.Sprintf("$%.2f used / $%.2f credits ($%.2f left)", totalUsage, totalCredits, balance),
		}
		if keyLimit != nil && keyRemaining != nil && *keyLimit > 0 {
			p.Summary += fmt.Sprintf(" · key limit $%.2f/$%.2f", max(0, *keyLimit-*keyRemaining), *keyLimit)
		}
		q.Payable = p
	} else if keyLimit != nil && keyRemaining != nil && *keyLimit > 0 && keyHasUsage {
		lim := round(*keyLimit, 2)
		used := round(max(0, *keyLimit-*keyRemaining), 2)
		res := round(max(0, *keyRemaining), 2)
		q.Payable = &QuotaPayable{
			Enabled:    true,
			Currency:   "USD",
			Mode:       "capped",
			UsedUSD:    used,
			LimitUSD:   &lim,
			ReserveUSD: &res,
			Summary:    fmt.Sprintf("$%.2f used / $%.2f key limit ($%.2f left)", used, *keyLimit, res),
		}
	}
	var noteParts []string
	if hasDaily {
		noteParts = append(noteParts, fmt.Sprintf("today $%.2f", usageDaily))
	}
	if hasWeekly {
		noteParts = append(noteParts, fmt.Sprintf("7d $%.2f", usageWeekly))
	}
	if hasMonthly {
		noteParts = append(noteParts, fmt.Sprintf("30d $%.2f", usageMonthly))
	}
	if len(noteParts) > 0 {
		q.Note = "Key spend: " + strings.Join(noteParts, " · ")
	}
	return hasWindow || creditsHasTotals || hasDaily || hasWeekly || hasMonthly
}

func fetchOpenRouterQuota(name string, cfg *QuotaAccountConfig, now int64) AccountQuota {
	if now <= 0 {
		now = time.Now().Unix()
	}
	creds, err := discoverOpenRouterCredentials(cfg)
	if err != nil {
		q := AccountQuota{Name: name, Provider: "openrouter", Source: "live", FetchedAt: now, Error: err.Error()}
		classifyQuota(&q)
		return q
	}
	var first AccountQuota
	for i, cred := range creds {
		q, retryNext := fetchOpenRouterCredential(cred, name, now)
		if q.Error == "" && (len(q.Windows) > 0 || q.Payable != nil || q.Note != "") {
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

// fetchOpenRouterCredential probes one OpenRouter API key. It returns
// retryNext=true only on HTTP 401/403 auth/permission failures so network
// transport errors or timeouts abort the credential loop immediately instead
// of multiplying serial timeouts.
func fetchOpenRouterCredential(cred openRouterCredential, name string, now int64) (AccountQuota, bool) {
	q := AccountQuota{
		Name:      name,
		Provider:  "openrouter",
		Source:    "live",
		FetchedAt: now,
	}
	fetch := func(endpoint string) (int, []byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), quotaProbeTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set("Authorization", "Bearer "+cred.Token)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", "agent-coord")
		return quotaOpenRouterHTTPDo(req)
	}
	type endpointReply struct {
		code int
		body []byte
		err  error
	}
	var keyReply, creditsReply endpointReply
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer restoreTerminalOnPanic()
		defer wg.Done()
		keyReply.code, keyReply.body, keyReply.err = fetch(openRouterKeyEndpoint)
	}()
	go func() {
		defer restoreTerminalOnPanic()
		defer wg.Done()
		creditsReply.code, creditsReply.body, creditsReply.err = fetch(openRouterCreditsURL)
	}()
	wg.Wait()

	keyOK := keyReply.err == nil && keyReply.code == http.StatusOK
	creditsOK := creditsReply.err == nil && creditsReply.code == http.StatusOK
	if !keyOK && !creditsOK {
		retryNext := false
		switch {
		case keyReply.err != nil:
			q.Error = fmt.Sprintf("openrouter usage request failed: %v", keyReply.err)
		case creditsReply.err != nil:
			q.Error = fmt.Sprintf("openrouter usage request failed: %v", creditsReply.err)
		case (keyReply.err == nil && (keyReply.code == http.StatusUnauthorized || keyReply.code == http.StatusForbidden)) ||
			(creditsReply.err == nil && (creditsReply.code == http.StatusUnauthorized || creditsReply.code == http.StatusForbidden)):
			q.Error = "OpenRouter API key rejected or lacks permission (HTTP 401/403)"
			retryNext = true
		default:
			q.Error = fmt.Sprintf("openrouter usage failed: HTTP %d/%d", keyReply.code, creditsReply.code)
		}
		classifyQuota(&q)
		return q, retryNext
	}
	// If the key endpoint rejected the credential, do not treat usable credits
	// as a valid key result.
	if keyReply.err == nil && (keyReply.code == http.StatusUnauthorized || keyReply.code == http.StatusForbidden) {
		q.Error = "OpenRouter API key rejected (HTTP 401/403)"
		classifyQuota(&q)
		return q, true
	}
	var keyBody, creditsBody []byte
	if keyOK {
		keyBody = keyReply.body
	}
	if creditsOK {
		creditsBody = creditsReply.body
	}
	if !parseOpenRouterQuotaJSON(keyBody, creditsBody, &q, now) {
		if keyOK {
			q.Error = "could not parse OpenRouter usage response"
		} else if creditsReply.err != nil {
			q.Error = fmt.Sprintf("openrouter usage request failed: %v", creditsReply.err)
		} else {
			q.Error = fmt.Sprintf("openrouter usage failed: HTTP %d", keyReply.code)
		}
	}
	if q.Error == "" && !keyOK && creditsOK {
		keyErrNote := "key usage unavailable"
		if keyReply.err != nil {
			keyErrNote = fmt.Sprintf("key usage unavailable (%v)", keyReply.err)
		} else if keyReply.code > 0 {
			keyErrNote = fmt.Sprintf("key usage unavailable (HTTP %d)", keyReply.code)
		}
		q.Note = firstNonEmptyTrimmed(keyErrNote, q.Note)
	}
	acctTrim := strings.TrimSpace(q.Account)
	if (acctTrim == "" || strings.HasPrefix(strings.ToLower(acctTrim), "sk-or-")) && cred.Account != "" {
		q.Account = cred.Account
	}
	q.Account = openRouterAccountIdentity(q.Account, cred.Token)
	classifyQuota(&q)
	return q, false
}
