package meter

// Gemini CLI quota tracking via Google Cloud Code Assist private API:
//   - Reads ~/.gemini/settings.json (auth type check) and ~/.gemini/oauth_creds.json
//     (and optional ~/.gemini/google_accounts.json for fallback email identity).
//   - Refreshes expired OAuth access tokens in memory via oauth2.googleapis.com/token
//     when refresh_token and OAuth client credentials are available (from
//     GEMINI_OAUTH_CLIENT_ID/GEMINI_OAUTH_CLIENT_SECRET, GEMINI_OAUTH2_JS_PATH, or
//     the locally installed @google/gemini-cli package).
//   - Queries cloudcode-pa.googleapis.com/v1internal:loadCodeAssist for tier/plan
//     and project ID (falling back to cloudresourcemanager.googleapis.com/v1/projects),
//     then v1internal:retrieveUserQuota for per-model 24h remaining fractions.
//   - Detects Google's June 2026 consumer-tier Gemini CLI OAuth deprecation
//     (UNSUPPORTED_CLIENT / IneligibleTierError) and directs consumer accounts to agy.
//
// Tokens and OAuth client secrets are held strictly in memory and are never
// printed, logged, or persisted to quota-cache.json.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	geminiLoadCodeAssistEndpoint = "https://cloudcode-pa.googleapis.com/v1internal:loadCodeAssist"
	geminiRetrieveQuotaEndpoint  = "https://cloudcode-pa.googleapis.com/v1internal:retrieveUserQuota"
	geminiProjectsEndpoint       = "https://cloudresourcemanager.googleapis.com/v1/projects"
	geminiTokenRefreshEndpoint   = "https://oauth2.googleapis.com/token"
	geminiConsumerMigrationMsg   = "Google deprecated Gemini CLI OAuth for individual consumer accounts; use 'agy' (Antigravity) quota instead (Workspace/Code Assist Standard accounts remain supported)"
)

type geminiOAuthClientCreds struct {
	ClientID     string
	ClientSecret string
}

// Hooks replaceable in tests.
var (
	quotaGeminiHTTPDo      = defaultGeminiHTTPDo
	quotaGeminiClientCreds = discoverGeminiOAuthClientCreds
)

func defaultGeminiHTTPDo(req *http.Request) (int, []byte, error) {
	resp, err := authHTTPClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	return resp.StatusCode, body, err
}

func geminiHTTPRequest(method, endpoint, bearerToken, contentType string, body []byte) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), quotaProbeTimeout)
	defer cancel()
	var r io.Reader
	if len(body) > 0 {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, r)
	if err != nil {
		return 0, nil, err
	}
	if bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+bearerToken)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "agent-coord")
	return quotaGeminiHTTPDo(req)
}

type geminiOAuthCredsFile struct {
	AccessToken  string  `json:"access_token"`
	IDToken      string  `json:"id_token"`
	RefreshToken string  `json:"refresh_token"`
	ExpiryDate   float64 `json:"expiry_date"` // milliseconds since epoch
}

func readGeminiAuthType(gDir string) string {
	data, err := os.ReadFile(filepath.Join(gDir, "settings.json"))
	if err != nil {
		return ""
	}
	var doc struct {
		Security struct {
			Auth struct {
				SelectedType string `json:"selectedType"`
			} `json:"auth"`
		} `json:"security"`
	}
	if json.Unmarshal(data, &doc) != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(doc.Security.Auth.SelectedType))
}

func readGeminiActiveAccount(gDir string) string {
	data, err := os.ReadFile(filepath.Join(gDir, "google_accounts.json"))
	if err != nil {
		return ""
	}
	var doc struct {
		Active string `json:"active"`
	}
	if json.Unmarshal(data, &doc) != nil {
		return ""
	}
	return strings.TrimSpace(doc.Active)
}

func readGeminiOAuthCreds(gDir string) (*geminiOAuthCredsFile, error) {
	data, err := os.ReadFile(filepath.Join(gDir, "oauth_creds.json"))
	if err != nil {
		return nil, err
	}
	var creds geminiOAuthCredsFile
	if err := json.Unmarshal(data, &creds); err != nil {
		return nil, err
	}
	creds.AccessToken = strings.TrimSpace(creds.AccessToken)
	creds.IDToken = strings.TrimSpace(creds.IDToken)
	creds.RefreshToken = strings.TrimSpace(creds.RefreshToken)
	return &creds, nil
}

// extractGeminiJWTClaims decodes non-secret identity fields (email, hd) from an
// OIDC id_token payload without logging or verifying the raw token.
func extractGeminiJWTClaims(idToken string) (email, hostedDomain string) {
	parts := strings.Split(idToken, ".")
	if len(parts) < 2 {
		return "", ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		// Fall back to standard padded base64url if padding was present.
		payload, err = base64.URLEncoding.DecodeString(parts[1])
		if err != nil {
			return "", ""
		}
	}
	var claims struct {
		Email string `json:"email"`
		HD    string `json:"hd"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return "", ""
	}
	return strings.TrimSpace(claims.Email), strings.TrimSpace(claims.HD)
}

var (
	geminiOAuthClientIDRe     = regexp.MustCompile(`(?:const|let|var)?\s*OAUTH_CLIENT_ID\s*=\s*['"]([\w\-\.]+)['"]`)
	geminiOAuthClientSecretRe = regexp.MustCompile(`(?:const|let|var)?\s*OAUTH_CLIENT_SECRET\s*=\s*['"]([\w\-]+)['"]`)

	geminiOAuthClientIDLiteral     = []byte("OAUTH_CLIENT_ID")
	geminiOAuthClientSecretLiteral = []byte("OAUTH_CLIENT_SECRET")

	geminiOAuthCacheMu    sync.RWMutex
	geminiOAuthFileCache  = map[string]geminiOAuthFileCacheEntry{}
	geminiOAuthPkgCache   = map[string]geminiOAuthPkgCacheEntry{}
	geminiOAuthDiscCache  geminiOAuthDiscCacheEntry
	geminiOAuthCacheLimit = 64
)

type geminiOAuthFileCacheEntry struct {
	mtimeNS int64
	size    int64
	creds   geminiOAuthClientCreds
	ok      bool
}

type geminiOAuthPkgCacheEntry struct {
	path    string
	mtimeNS int64
	size    int64
	creds   geminiOAuthClientCreds
}

type geminiOAuthDiscCacheEntry struct {
	pathEnv     string
	home        string
	binPath     string
	resolvedBin string
	path        string
	mtimeNS     int64
	size        int64
	creds       geminiOAuthClientCreds
}

func resetGeminiOAuthClientCache() {
	geminiOAuthCacheMu.Lock()
	geminiOAuthFileCache = map[string]geminiOAuthFileCacheEntry{}
	geminiOAuthPkgCache = map[string]geminiOAuthPkgCacheEntry{}
	geminiOAuthDiscCache = geminiOAuthDiscCacheEntry{}
	geminiOAuthCacheMu.Unlock()
}

func findGeminiOAuthTokenInBytes(data, literal []byte, re *regexp.Regexp) (string, bool) {
	const (
		prefixWindow = 32
		suffixWindow = 256
	)
	off := 0
	for off < len(data) {
		rel := bytes.Index(data[off:], literal)
		if rel < 0 {
			return "", false
		}
		idx := off + rel
		winStart := idx - prefixWindow
		if winStart < 0 {
			winStart = 0
		}
		winEnd := idx + len(literal) + suffixWindow
		if winEnd > len(data) {
			winEnd = len(data)
		}
		if m := re.FindSubmatch(data[winStart:winEnd]); len(m) >= 2 {
			return string(m[1]), true
		}
		off = idx + len(literal)
	}
	return "", false
}

func parseGeminiOAuthClientFromBytes(data []byte) (geminiOAuthClientCreds, bool) {
	cid, ok := findGeminiOAuthTokenInBytes(data, geminiOAuthClientIDLiteral, geminiOAuthClientIDRe)
	if !ok {
		return geminiOAuthClientCreds{}, false
	}
	csec, ok := findGeminiOAuthTokenInBytes(data, geminiOAuthClientSecretLiteral, geminiOAuthClientSecretRe)
	if !ok {
		return geminiOAuthClientCreds{}, false
	}
	return geminiOAuthClientCreds{ClientID: cid, ClientSecret: csec}, true
}

func parseGeminiOAuthClientFromFile(path string) (geminiOAuthClientCreds, bool) {
	creds, _, _, ok := parseGeminiOAuthClientFromFileStat(path)
	return creds, ok
}

func parseGeminiOAuthClientFromFileStat(path string) (geminiOAuthClientCreds, int64, int64, bool) {
	clean := filepath.Clean(path)
	info, err := os.Stat(clean)
	if err != nil || info.IsDir() || info.Size() > 32*1024*1024 {
		geminiOAuthCacheMu.Lock()
		delete(geminiOAuthFileCache, clean)
		geminiOAuthCacheMu.Unlock()
		return geminiOAuthClientCreds{}, 0, 0, false
	}
	mtimeNS := info.ModTime().UnixNano()
	size := info.Size()

	geminiOAuthCacheMu.RLock()
	if ent, hit := geminiOAuthFileCache[clean]; hit && ent.mtimeNS == mtimeNS && ent.size == size {
		geminiOAuthCacheMu.RUnlock()
		return ent.creds, mtimeNS, size, ent.ok
	}
	geminiOAuthCacheMu.RUnlock()

	data, err := os.ReadFile(clean)
	if err != nil {
		geminiOAuthCacheMu.Lock()
		delete(geminiOAuthFileCache, clean)
		geminiOAuthCacheMu.Unlock()
		return geminiOAuthClientCreds{}, 0, 0, false
	}
	creds, ok := parseGeminiOAuthClientFromBytes(data)

	geminiOAuthCacheMu.Lock()
	if len(geminiOAuthFileCache) >= geminiOAuthCacheLimit {
		geminiOAuthFileCache = map[string]geminiOAuthFileCacheEntry{}
	}
	geminiOAuthFileCache[clean] = geminiOAuthFileCacheEntry{
		mtimeNS: mtimeNS,
		size:    size,
		creds:   creds,
		ok:      ok,
	}
	geminiOAuthCacheMu.Unlock()
	return creds, mtimeNS, size, ok
}

func extractGeminiOAuthClientFromPackageRoot(pkgRoot string) (geminiOAuthClientCreds, bool) {
	creds, _, _, _, ok := extractGeminiOAuthClientFromPackageRootWithMeta(pkgRoot)
	return creds, ok
}

func extractGeminiOAuthClientFromPackageRootWithMeta(pkgRoot string) (geminiOAuthClientCreds, string, int64, int64, bool) {
	cleanRoot := filepath.Clean(pkgRoot)
	geminiOAuthCacheMu.RLock()
	cached, hasCached := geminiOAuthPkgCache[cleanRoot]
	geminiOAuthCacheMu.RUnlock()
	if hasCached && cached.path != "" {
		if info, err := os.Stat(cached.path); err == nil && !info.IsDir() &&
			info.ModTime().UnixNano() == cached.mtimeNS && info.Size() == cached.size {
			return cached.creds, cached.path, cached.mtimeNS, cached.size, true
		}
		geminiOAuthCacheMu.Lock()
		delete(geminiOAuthPkgCache, cleanRoot)
		geminiOAuthCacheMu.Unlock()
	}

	recordPkgHit := func(p string, mtimeNS, size int64, creds geminiOAuthClientCreds) {
		geminiOAuthCacheMu.Lock()
		if len(geminiOAuthPkgCache) >= geminiOAuthCacheLimit {
			geminiOAuthPkgCache = map[string]geminiOAuthPkgCacheEntry{}
		}
		geminiOAuthPkgCache[cleanRoot] = geminiOAuthPkgCacheEntry{
			path:    filepath.Clean(p),
			mtimeNS: mtimeNS,
			size:    size,
			creds:   creds,
		}
		geminiOAuthCacheMu.Unlock()
	}

	const oauthSub = "dist/src/code_assist/oauth2.js"
	candidates := []string{
		filepath.Join(cleanRoot, oauthSub),
		filepath.Join(cleanRoot, "node_modules", "@google", "gemini-cli-core", oauthSub),
		filepath.Join(cleanRoot, "..", "gemini-cli-core", oauthSub),
	}
	for _, p := range candidates {
		if creds, mtimeNS, size, ok := parseGeminiOAuthClientFromFileStat(p); ok {
			recordPkgHit(p, mtimeNS, size, creds)
			return creds, filepath.Clean(p), mtimeNS, size, true
		}
	}
	bundleDir := filepath.Join(cleanRoot, "bundle")
	entries, err := os.ReadDir(bundleDir)
	if err != nil {
		return geminiOAuthClientCreds{}, "", 0, 0, false
	}
	// Check gemini.js first, then chunk-*.js / other .js files.
	var jsFiles []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".js") {
			jsFiles = append(jsFiles, filepath.Join(bundleDir, e.Name()))
		}
	}
	sort.Strings(jsFiles)
	for _, p := range jsFiles {
		if creds, mtimeNS, size, ok := parseGeminiOAuthClientFromFileStat(p); ok {
			recordPkgHit(p, mtimeNS, size, creds)
			return creds, filepath.Clean(p), mtimeNS, size, true
		}
	}
	return geminiOAuthClientCreds{}, "", 0, 0, false
}

func findGeminiPackageRoot(startPath string) string {
	cur := filepath.Clean(startPath)
	if info, err := os.Stat(cur); err != nil || !info.IsDir() {
		cur = filepath.Dir(cur)
	}
	relManifests := []string{
		"package.json",
		filepath.Join("lib", "node_modules", "@google", "gemini-cli", "package.json"),
		filepath.Join("libexec", "lib", "node_modules", "@google", "gemini-cli", "package.json"),
	}
	for ascents := 0; ascents <= 8; ascents++ {
		for _, rel := range relManifests {
			manifest := filepath.Join(cur, rel)
			data, err := os.ReadFile(manifest)
			if err != nil {
				continue
			}
			var pkg struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(data, &pkg) == nil && pkg.Name == "@google/gemini-cli" {
				return filepath.Dir(manifest)
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return ""
}

func discoverGeminiOAuthClientCreds() (geminiOAuthClientCreds, bool) {
	if cid, csec := strings.TrimSpace(os.Getenv("GEMINI_OAUTH_CLIENT_ID")), strings.TrimSpace(os.Getenv("GEMINI_OAUTH_CLIENT_SECRET")); cid != "" && csec != "" {
		return geminiOAuthClientCreds{ClientID: cid, ClientSecret: csec}, true
	}
	if p := strings.TrimSpace(os.Getenv("GEMINI_OAUTH2_JS_PATH")); p != "" {
		if creds, ok := parseGeminiOAuthClientFromFile(expandUser(p)); ok {
			return creds, true
		}
	}

	pathEnv := os.Getenv("PATH")
	h := homeDir()
	binPath, lookErr := exec.LookPath("gemini")
	resolvedBin := ""
	if lookErr == nil {
		resolvedBin = binPath
		if r, err := filepath.EvalSymlinks(binPath); err == nil {
			resolvedBin = r
		}
	}

	geminiOAuthCacheMu.RLock()
	dc := geminiOAuthDiscCache
	geminiOAuthCacheMu.RUnlock()
	if dc.path != "" && dc.pathEnv == pathEnv && dc.home == h &&
		dc.binPath == binPath && dc.resolvedBin == resolvedBin {
		if info, err := os.Stat(dc.path); err == nil && !info.IsDir() &&
			info.ModTime().UnixNano() == dc.mtimeNS && info.Size() == dc.size {
			return dc.creds, true
		}
		geminiOAuthCacheMu.Lock()
		if geminiOAuthDiscCache.path == dc.path {
			geminiOAuthDiscCache = geminiOAuthDiscCacheEntry{}
		}
		geminiOAuthCacheMu.Unlock()
	}

	recordDisc := func(p string, mtimeNS, size int64, creds geminiOAuthClientCreds) {
		geminiOAuthCacheMu.Lock()
		geminiOAuthDiscCache = geminiOAuthDiscCacheEntry{
			pathEnv:     pathEnv,
			home:        h,
			binPath:     binPath,
			resolvedBin: resolvedBin,
			path:        p,
			mtimeNS:     mtimeNS,
			size:        size,
			creds:       creds,
		}
		geminiOAuthCacheMu.Unlock()
	}

	if lookErr == nil {
		if pkgRoot := findGeminiPackageRoot(resolvedBin); pkgRoot != "" {
			if creds, p, mtimeNS, size, ok := extractGeminiOAuthClientFromPackageRootWithMeta(pkgRoot); ok {
				recordDisc(p, mtimeNS, size, creds)
				return creds, true
			}
		}
	}
	// Fallback to common Homebrew / npm global installation roots.
	knownRoots := []string{
		"/opt/homebrew/lib/node_modules/@google/gemini-cli",
		"/opt/homebrew/opt/gemini-cli/libexec/lib/node_modules/@google/gemini-cli",
		"/usr/local/lib/node_modules/@google/gemini-cli",
		"/usr/local/opt/gemini-cli/libexec/lib/node_modules/@google/gemini-cli",
		filepath.Join(h, ".npm-global", "lib", "node_modules", "@google", "gemini-cli"),
	}
	for _, root := range knownRoots {
		if creds, p, mtimeNS, size, ok := extractGeminiOAuthClientFromPackageRootWithMeta(root); ok {
			recordDisc(p, mtimeNS, size, creds)
			return creds, true
		}
	}
	return geminiOAuthClientCreds{}, false
}

func isGeminiConsumerTierDeprecatedText(text string) bool {
	s := strings.ToLower(text)
	if strings.Contains(s, "unsupported_client") || strings.Contains(s, "ineligibletiererror") {
		return true
	}
	if strings.Contains(s, "no longer supported") && strings.Contains(s, "gemini code assist") {
		return true
	}
	if strings.Contains(s, "migrate") && strings.Contains(s, "antigravity") && strings.Contains(s, "gemini") {
		return true
	}
	return false
}

func refreshGeminiAccessToken(refreshToken string) (accessToken, idToken string, deprecated bool, err error) {
	client, ok := quotaGeminiClientCreds()
	if !ok {
		return "", "", false, fmt.Errorf("could not locate Gemini CLI OAuth client config (install gemini CLI or set GEMINI_OAUTH_CLIENT_ID and GEMINI_OAUTH_CLIENT_SECRET)")
	}
	form := url.Values{}
	form.Set("client_id", client.ClientID)
	form.Set("client_secret", client.ClientSecret)
	form.Set("refresh_token", refreshToken)
	form.Set("grant_type", "refresh_token")

	code, body, reqErr := geminiHTTPRequest(http.MethodPost, geminiTokenRefreshEndpoint, "", "application/x-www-form-urlencoded", []byte(form.Encode()))
	if reqErr != nil {
		return "", "", false, reqErr
	}
	if code != http.StatusOK {
		if isGeminiConsumerTierDeprecatedText(string(body)) {
			return "", "", true, fmt.Errorf("%s", geminiConsumerMigrationMsg)
		}
		return "", "", false, fmt.Errorf("OAuth token refresh failed (HTTP %d); run 'gemini' to re-authenticate", code)
	}
	var resp struct {
		AccessToken string `json:"access_token"`
		IDToken     string `json:"id_token"`
	}
	if json.Unmarshal(body, &resp) != nil || strings.TrimSpace(resp.AccessToken) == "" {
		return "", "", false, fmt.Errorf("OAuth token refresh returned invalid payload")
	}
	return strings.TrimSpace(resp.AccessToken), strings.TrimSpace(resp.IDToken), false, nil
}

type geminiCodeAssistStatus struct {
	Tier                        string
	ProjectID                   string
	PaidTierName                string
	IsConsumerClientUnsupported bool
}

func parseGeminiCodeAssistResponse(body []byte, hostedDomain string) (geminiCodeAssistStatus, bool) {
	var doc struct {
		Project     json.RawMessage `json:"cloudaicompanionProject"`
		CurrentTier *struct {
			ID string `json:"id"`
		} `json:"currentTier"`
		PaidTier *struct {
			Name string `json:"name"`
		} `json:"paidTier"`
		IneligibleTiers []struct {
			ReasonCode    string `json:"reasonCode"`
			ReasonMessage string `json:"reasonMessage"`
		} `json:"ineligibleTiers"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return geminiCodeAssistStatus{}, false
	}

	var projectID string
	if len(doc.Project) > 0 && string(doc.Project) != "null" {
		var s string
		if json.Unmarshal(doc.Project, &s) == nil {
			projectID = strings.TrimSpace(s)
		} else {
			var obj struct {
				ID        string `json:"id"`
				ProjectID string `json:"projectId"`
			}
			if json.Unmarshal(doc.Project, &obj) == nil {
				projectID = strings.TrimSpace(firstNonEmpty(obj.ID, obj.ProjectID))
			}
		}
	}

	tier := ""
	if doc.CurrentTier != nil {
		tier = strings.TrimSpace(doc.CurrentTier.ID)
	}
	paidName := ""
	if doc.PaidTier != nil {
		paidName = strings.TrimSpace(doc.PaidTier.Name)
	}

	hasUnsupported := false
	for _, it := range doc.IneligibleTiers {
		if isGeminiConsumerTierDeprecatedText(it.ReasonCode) || isGeminiConsumerTierDeprecatedText(it.ReasonMessage) {
			hasUnsupported = true
			break
		}
	}
	consumerUnsupported := paidName == "" && hostedDomain == "" && hasUnsupported

	return geminiCodeAssistStatus{
		Tier:                        tier,
		ProjectID:                   projectID,
		PaidTierName:                paidName,
		IsConsumerClientUnsupported: consumerUnsupported,
	}, true
}

func resolveGeminiPlan(st geminiCodeAssistStatus, hostedDomain string) string {
	if st.PaidTierName != "" {
		return st.PaidTierName
	}
	switch st.Tier {
	case "standard-tier":
		return "Paid"
	case "free-tier":
		if hostedDomain != "" {
			return "Workspace"
		}
		return "Free"
	case "legacy-tier":
		return "Legacy"
	default:
		return ""
	}
}

func discoverGeminiCloudProjectID(accessToken string) string {
	code, body, err := geminiHTTPRequest(http.MethodGet, geminiProjectsEndpoint, accessToken, "", nil)
	if err != nil || code != http.StatusOK {
		return ""
	}
	var doc struct {
		Projects []struct {
			ProjectID string            `json:"projectId"`
			Labels    map[string]string `json:"labels"`
		} `json:"projects"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return ""
	}
	for _, p := range doc.Projects {
		if strings.HasPrefix(p.ProjectID, "gen-lang-client") {
			return p.ProjectID
		}
		if _, ok := p.Labels["generative-language"]; ok && p.ProjectID != "" {
			return p.ProjectID
		}
	}
	return ""
}

func geminiModelTier(modelID string) string {
	low := strings.ToLower(modelID)
	switch {
	case strings.Contains(low, "flash-lite"):
		return "Flash Lite"
	case strings.Contains(low, "flash"):
		return "Flash"
	case strings.Contains(low, "pro"):
		return "Pro"
	default:
		return modelID
	}
}

// parseGeminiQuotaResponse parses Google Cloud Code Assist's retrieveUserQuota
// JSON response into normalized 24h QuotaWindow entries grouped by tier
// (Pro, Flash, Flash Lite, plus any unmatched model IDs).
func parseGeminiQuotaResponse(body []byte, q *AccountQuota) bool {
	var doc struct {
		Buckets []struct {
			RemainingFraction *float64 `json:"remainingFraction"`
			ResetTime         string   `json:"resetTime"`
			ModelID           string   `json:"modelId"`
			TokenType         string   `json:"tokenType"`
		} `json:"buckets"`
	}
	if json.Unmarshal(body, &doc) != nil || len(doc.Buckets) == 0 {
		return false
	}

	type modelSnap struct {
		modelID   string
		fraction  float64
		resetTime string
	}
	byModel := map[string]modelSnap{}
	for _, b := range doc.Buckets {
		mid := strings.TrimSpace(b.ModelID)
		if mid == "" || b.RemainingFraction == nil {
			continue
		}
		frac := clamp(*b.RemainingFraction, 0, 1)
		if prev, exists := byModel[mid]; !exists || frac < prev.fraction {
			byModel[mid] = modelSnap{modelID: mid, fraction: frac, resetTime: strings.TrimSpace(b.ResetTime)}
		}
	}
	if len(byModel) == 0 {
		return false
	}

	type tierGroup struct {
		models []modelSnap
	}
	groups := map[string]*tierGroup{}
	for _, m := range byModel {
		t := geminiModelTier(m.modelID)
		g := groups[t]
		if g == nil {
			g = &tierGroup{}
			groups[t] = g
		}
		g.models = append(g.models, m)
	}

	// Emit canonical tier order: Pro, Flash, Flash Lite, then any other groups sorted.
	canonical := []string{"Pro", "Flash", "Flash Lite"}
	seen := map[string]bool{}
	var order []string
	for _, name := range canonical {
		if _, ok := groups[name]; ok {
			order = append(order, name)
			seen[name] = true
		}
	}
	var extras []string
	for name := range groups {
		if !seen[name] {
			extras = append(extras, name)
		}
	}
	sort.Strings(extras)
	order = append(order, extras...)

	for _, tierName := range order {
		g := groups[tierName]
		sort.Slice(g.models, func(i, j int) bool { return g.models[i].modelID < g.models[j].modelID })
		best := g.models[0]
		modelNames := make([]string, 0, len(g.models))
		for _, m := range g.models {
			modelNames = append(modelNames, m.modelID)
			if m.fraction < best.fraction {
				best = m
			}
		}
		rem := clamp(best.fraction*100.0, 0, 100)
		detail := ""
		if len(modelNames) > 1 {
			detail = "limiting: " + best.modelID
		}
		q.Windows = append(q.Windows, QuotaWindow{
			Group:     tierName,
			Name:      "daily",
			Remaining: round(rem, 1),
			Used:      round(100-rem, 1),
			WindowSec: 86400,
			ResetsAt:  parseUsageTime(best.resetTime),
			ResetText: best.resetTime,
			Models:    strings.Join(modelNames, ", "),
			Detail:    detail,
		})
	}
	return len(q.Windows) > 0
}

// fetchGeminiQuota queries Gemini CLI's Google Cloud Code Assist quota using
// local ~/.gemini/oauth_creds.json credentials.
func fetchGeminiQuota(name string, cfg *QuotaAccountConfig, now int64) AccountQuota {
	if now <= 0 {
		now = time.Now().Unix()
	}
	q := AccountQuota{Name: name, Provider: "gemini", Source: "oauth-api", FetchedAt: now}
	override := ""
	if cfg != nil {
		override = cfg.ConfigDir
	}
	gDir := geminiDirWithOverride(homeDir(), override)

	switch authType := readGeminiAuthType(gDir); authType {
	case "gemini-api-key", "api-key":
		q.Error = "gemini API key auth does not expose Code Assist quota"
		classifyQuota(&q)
		return q
	case "vertex-ai":
		q.Error = "gemini Vertex AI auth does not expose Code Assist quota"
		classifyQuota(&q)
		return q
	}

	creds, err := readGeminiOAuthCreds(gDir)
	if err != nil {
		q.Account = readGeminiActiveAccount(gDir)
		q.Error = "not logged in to Gemini CLI (missing oauth_creds.json)"
		classifyQuota(&q)
		return q
	}

	email, hd := extractGeminiJWTClaims(creds.IDToken)
	if email == "" {
		email = readGeminiActiveAccount(gDir)
	}
	q.Account = email

	accessToken := creds.AccessToken
	refreshed := false
	expired := creds.ExpiryDate > 0 && int64(creds.ExpiryDate/1000) <= now
	if accessToken == "" || expired {
		if creds.RefreshToken == "" {
			q.Error = "gemini OAuth token expired with no refresh token; run 'gemini' to sign in"
			classifyQuota(&q)
			return q
		}
		newTok, newID, deprecated, rerr := refreshGeminiAccessToken(creds.RefreshToken)
		if rerr != nil {
			if deprecated {
				q.Error = geminiConsumerMigrationMsg
			} else {
				q.Error = rerr.Error()
			}
			classifyQuota(&q)
			return q
		}
		accessToken = newTok
		refreshed = true
		if newID != "" {
			if em, dom := extractGeminiJWTClaims(newID); em != "" || dom != "" {
				if em != "" {
					q.Account = em
				}
				if dom != "" {
					hd = dom
				}
			}
		}
	}

	// Step 1: loadCodeAssist for tier, plan, consumer-deprecation signal, and project ID.
	caReq := []byte(`{"metadata":{"ideType":"GEMINI_CLI","pluginType":"GEMINI"}}`)
	caCode, caBody, caErr := geminiHTTPRequest(http.MethodPost, geminiLoadCodeAssistEndpoint, accessToken, "application/json", caReq)
	// If an unrefreshed token gets 401 and we have a refresh token, refresh once and retry.
	if caErr == nil && caCode == http.StatusUnauthorized && !refreshed && creds.RefreshToken != "" {
		if newTok, _, deprecated, rerr := refreshGeminiAccessToken(creds.RefreshToken); rerr == nil {
			accessToken = newTok
			refreshed = true
			caCode, caBody, caErr = geminiHTTPRequest(http.MethodPost, geminiLoadCodeAssistEndpoint, accessToken, "application/json", caReq)
		} else if deprecated {
			q.Error = geminiConsumerMigrationMsg
			classifyQuota(&q)
			return q
		}
	}

	var caStatus geminiCodeAssistStatus
	if caErr == nil {
		if caCode == http.StatusOK {
			if parsed, ok := parseGeminiCodeAssistResponse(caBody, hd); ok {
				caStatus = parsed
				if caStatus.Tier == "" && caStatus.IsConsumerClientUnsupported {
					q.Error = geminiConsumerMigrationMsg
					classifyQuota(&q)
					return q
				}
			}
		} else if isGeminiConsumerTierDeprecatedText(string(caBody)) {
			q.Error = geminiConsumerMigrationMsg
			classifyQuota(&q)
			return q
		}
	}
	if plan := resolveGeminiPlan(caStatus, hd); plan != "" {
		q.Plan = plan
	}

	projectID := caStatus.ProjectID
	if projectID == "" {
		projectID = discoverGeminiCloudProjectID(accessToken)
	}

	// Step 2: retrieveUserQuota.
	var quotaReq []byte
	if projectID != "" {
		quotaReq, _ = json.Marshal(map[string]string{"project": projectID})
	} else {
		quotaReq = []byte(`{}`)
	}
	qCode, qBody, qErr := geminiHTTPRequest(http.MethodPost, geminiRetrieveQuotaEndpoint, accessToken, "application/json", quotaReq)
	if qErr != nil {
		q.Error = fmt.Sprintf("gemini quota request failed: %v", qErr)
		classifyQuota(&q)
		return q
	}
	if qCode != http.StatusOK {
		if isGeminiConsumerTierDeprecatedText(string(qBody)) ||
			(qCode == http.StatusForbidden && caStatus.IsConsumerClientUnsupported && caStatus.Tier != "standard-tier") {
			q.Error = geminiConsumerMigrationMsg
			classifyQuota(&q)
			return q
		}
		if qCode == http.StatusUnauthorized {
			q.Error = "gemini OAuth token unauthorized; run 'gemini' to sign in"
			classifyQuota(&q)
			return q
		}
		q.Error = fmt.Sprintf("gemini retrieveUserQuota failed: HTTP %d", qCode)
		classifyQuota(&q)
		return q
	}

	if !parseGeminiQuotaResponse(qBody, &q) {
		q.Error = "gemini retrieveUserQuota returned no quota buckets"
		classifyQuota(&q)
		return q
	}
	classifyQuota(&q)
	return q
}
