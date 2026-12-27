package meter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	// DefaultProviderStatusCacheTTL is the 5-minute TTL for cached status-page responses.
	DefaultProviderStatusCacheTTL = 300
	providerStatusHTTPTimeout     = 4 * time.Second
	providerStatusMaxBodyBytes    = 4 << 20 // 4 MiB cap (Google incidents.json is ~300 KiB)
)

// DefaultStatusProviders lists the default providers checked by CollectProviderStatus.
var DefaultStatusProviders = []string{"claude", "codex", "copilot", "agy", "gemini", "cursor", "grok"}

// ProviderStatus is the normalized health snapshot for one coding-agent provider's
// public status page.
type ProviderStatus struct {
	Provider      string `json:"provider"`
	Indicator     string `json:"indicator"`                // "none", "minor", "major", "critical", "maintenance", "unknown"
	Description   string `json:"description,omitempty"`    // e.g. "All Systems Operational"
	IncidentTitle string `json:"incident_title,omitempty"` // optional active incident name when degraded
	URL           string `json:"url,omitempty"`            // human status page URL
	UpdatedAt     int64  `json:"updated_at,omitempty"`     // unix seconds
	FetchedAt     int64  `json:"fetched_at"`               // unix seconds
	Error         string `json:"error,omitempty"`          // non-empty on fetch/parse failure; Indicator stays "unknown"
}

// ProviderStatusReport holds the aggregated status snapshot across providers.
type ProviderStatusReport struct {
	FetchedAt int64                     `json:"fetched_at"`
	Statuses  map[string]ProviderStatus `json:"statuses"`
}

// Hooks replaceable in tests.
var (
	providerStatusHTTPClient = &http.Client{
		Timeout: providerStatusHTTPTimeout,
	}
	providerStatusHTTPDo = func(req *http.Request) (*http.Response, error) {
		return providerStatusHTTPClient.Do(req)
	}
	providerStatusCachePath = func() string {
		return filepath.Join(filepath.Dir(StateFile), "provider_status.json")
	}
)

type providerStatusSourceKind int

const (
	statusSourceStatuspage providerStatusSourceKind = iota
	statusSourceGoogleIncidents
)

type providerStatusSpec struct {
	kind     providerStatusSourceKind
	humanURL string
	urls     []string
	softFail bool // suppress noisy Error string on 403/404/DNS (e.g. grok)
}

var providerStatusSpecs = map[string]providerStatusSpec{
	"claude": {
		kind:     statusSourceStatuspage,
		humanURL: "https://status.claude.com",
		urls: []string{
			"https://status.claude.com/api/v2/summary.json",
			"https://status.claude.com/api/v2/status.json",
			"https://status.anthropic.com/api/v2/status.json",
		},
	},
	"codex": {
		kind:     statusSourceStatuspage,
		humanURL: "https://status.openai.com",
		urls: []string{
			"https://status.openai.com/api/v2/summary.json",
			"https://status.openai.com/api/v2/status.json",
		},
	},
	"copilot": {
		kind:     statusSourceStatuspage,
		humanURL: "https://www.githubstatus.com",
		urls: []string{
			"https://www.githubstatus.com/api/v2/summary.json",
			"https://www.githubstatus.com/api/v2/status.json",
		},
	},
	"cursor": {
		kind:     statusSourceStatuspage,
		humanURL: "https://status.cursor.com",
		urls: []string{
			"https://status.cursor.com/api/v2/summary.json",
			"https://status.cursor.com/api/v2/status.json",
		},
	},
	"grok": {
		kind:     statusSourceStatuspage,
		humanURL: "https://status.x.ai",
		urls: []string{
			"https://status.x.ai/api/compat/summary.json",
			"https://status.x.ai/api/v2/status.json",
		},
		softFail: true,
	},
	"agy": {
		kind:     statusSourceGoogleIncidents,
		humanURL: "https://status.cloud.google.com",
		urls: []string{
			"https://status.cloud.google.com/incidents.json",
		},
	},
	"gemini": {
		kind:     statusSourceGoogleIncidents,
		humanURL: "https://status.cloud.google.com",
		urls: []string{
			"https://status.cloud.google.com/incidents.json",
		},
	},
}

// IsDegraded reports whether st represents an active degradation or maintenance
// event. Operational ("none") and unknown/error states return false.
func IsDegraded(st ProviderStatus) bool {
	switch strings.ToLower(strings.TrimSpace(st.Indicator)) {
	case "minor", "major", "critical", "maintenance":
		return true
	default:
		return false
	}
}

func statusIndicatorRank(indicator string) int {
	switch strings.ToLower(strings.TrimSpace(indicator)) {
	case "critical":
		return 4
	case "major":
		return 3
	case "minor":
		return 2
	case "maintenance":
		return 1
	default:
		return 0
	}
}

func normalizeStatusIndicator(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "none", "operational", "available":
		return "none"
	case "minor", "degraded_performance", "partial_outage", "low", "service_information":
		return "minor"
	case "major", "major_outage", "medium", "service_disruption":
		return "major"
	case "critical", "high", "service_outage":
		return "critical"
	case "maintenance", "under_maintenance", "service_maintenance", "scheduled_maintenance":
		return "maintenance"
	default:
		return "unknown"
	}
}

func parseStatusTimestamp(raw string) int64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.Unix()
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.Unix()
	}
	return 0
}

// ---------------------------------------------------------------- Atlassian Statuspage v2

type statuspagePayload struct {
	Page *struct {
		Name      string `json:"name"`
		URL       string `json:"url"`
		UpdatedAt string `json:"updated_at"`
	} `json:"page"`
	Status *struct {
		Indicator   string `json:"indicator"`
		Description string `json:"description"`
	} `json:"status"`
	Incidents []struct {
		Name      string `json:"name"`
		Status    string `json:"status"`
		Impact    string `json:"impact"`
		CreatedAt string `json:"created_at"`
		UpdatedAt string `json:"updated_at"`
	} `json:"incidents"`
	ScheduledMaintenances []struct {
		Name      string `json:"name"`
		Status    string `json:"status"`
		Impact    string `json:"impact"`
		UpdatedAt string `json:"updated_at"`
	} `json:"scheduled_maintenances"`
}

// ParseStatuspageJSON parses an Atlassian Statuspage v2 /api/v2/status.json or
// /api/v2/summary.json payload into a normalized ProviderStatus.
func ParseStatuspageJSON(provider, defaultURL string, data []byte, now int64) (ProviderStatus, error) {
	var p statuspagePayload
	if err := json.Unmarshal(data, &p); err != nil {
		return ProviderStatus{}, fmt.Errorf("invalid statuspage json: %w", err)
	}
	if p.Status == nil || (strings.TrimSpace(p.Status.Indicator) == "" && strings.TrimSpace(p.Status.Description) == "") {
		return ProviderStatus{}, errors.New("statuspage json missing status object")
	}

	indicator := normalizeStatusIndicator(p.Status.Indicator)
	desc := strings.TrimSpace(p.Status.Description)
	if desc == "" && indicator == "none" {
		desc = "All Systems Operational"
	}

	pageURL := strings.TrimSpace(defaultURL)
	var updatedAt int64
	if p.Page != nil {
		if u := strings.TrimSpace(p.Page.URL); u != "" {
			pageURL = strings.TrimRight(u, "/")
		}
		updatedAt = parseStatusTimestamp(p.Page.UpdatedAt)
	}

	var incidentTitle string
	if IsDegraded(ProviderStatus{Indicator: indicator}) {
		bestRank := -1
		var bestUpdated int64
		for _, inc := range p.Incidents {
			st := strings.ToLower(strings.TrimSpace(inc.Status))
			if st == "resolved" || st == "postmortem" || st == "completed" {
				continue
			}
			name := strings.TrimSpace(inc.Name)
			if name == "" {
				continue
			}
			rank := statusIndicatorRank(normalizeStatusIndicator(inc.Impact))
			ts := parseStatusTimestamp(inc.UpdatedAt)
			if ts == 0 {
				ts = parseStatusTimestamp(inc.CreatedAt)
			}
			if rank > bestRank || (rank == bestRank && ts > bestUpdated) {
				bestRank = rank
				bestUpdated = ts
				incidentTitle = name
			}
		}
		if incidentTitle == "" && indicator == "maintenance" {
			for _, m := range p.ScheduledMaintenances {
				st := strings.ToLower(strings.TrimSpace(m.Status))
				if st == "completed" || st == "resolved" {
					continue
				}
				if name := strings.TrimSpace(m.Name); name != "" {
					incidentTitle = name
					if updatedAt == 0 {
						updatedAt = parseStatusTimestamp(m.UpdatedAt)
					}
					break
				}
			}
		}
		if updatedAt == 0 && bestUpdated > 0 {
			updatedAt = bestUpdated
		}
	}

	return ProviderStatus{
		Provider:      provider,
		Indicator:     indicator,
		Description:   desc,
		IncidentTitle: incidentTitle,
		URL:           pageURL,
		UpdatedAt:     updatedAt,
		FetchedAt:     now,
	}, nil
}

// ---------------------------------------------------------------- Google Cloud / Workspace Incidents

const googleWorkspaceGeminiProductID = "npdyhgECDJ6tB66MxXyo"

var markdownLinkRe = regexp.MustCompile(`\[([^\]]+)\]\([^)]+\)`)

type googleIncidentProduct struct {
	ID           string `json:"id"`
	Title        string `json:"title"`
	CurrentTitle string `json:"current_title"`
}

type googleIncidentUpdate struct {
	When     string `json:"when"`
	Created  string `json:"created"`
	Modified string `json:"modified"`
	Status   string `json:"status"`
	Text     string `json:"text"`
}

type googleIncident struct {
	ID                        string                  `json:"id"`
	Begin                     string                  `json:"begin"`
	Created                   string                  `json:"created"`
	End                       string                  `json:"end"`
	Modified                  string                  `json:"modified"`
	ExternalDesc              string                  `json:"external_desc"`
	StatusImpact              string                  `json:"status_impact"`
	Severity                  string                  `json:"severity"`
	ServiceKey                string                  `json:"service_key"`
	ServiceName               string                  `json:"service_name"`
	URI                       string                  `json:"uri"`
	AffectedProducts          []googleIncidentProduct `json:"affected_products"`
	CurrentlyAffectedProducts []googleIncidentProduct `json:"currently_affected_products"`
	MostRecentUpdate          *googleIncidentUpdate   `json:"most_recent_update"`
	Updates                   []googleIncidentUpdate  `json:"updates"`
}

func isGoogleAIProductText(s string) bool {
	low := strings.ToLower(strings.TrimSpace(s))
	if low == "" {
		return false
	}
	return strings.Contains(low, "gemini") ||
		strings.Contains(low, "vertex ai") ||
		strings.Contains(low, "vertex ") ||
		strings.Contains(low, "generative ai") ||
		strings.Contains(low, "generative language")
}

func isGoogleAIProduct(p googleIncidentProduct) bool {
	if strings.TrimSpace(p.ID) == googleWorkspaceGeminiProductID {
		return true
	}
	return isGoogleAIProductText(p.Title) || isGoogleAIProductText(p.CurrentTitle)
}

func isGoogleAIIncident(inc googleIncident) bool {
	if inc.CurrentlyAffectedProducts != nil {
		for _, p := range inc.CurrentlyAffectedProducts {
			if isGoogleAIProduct(p) {
				return true
			}
		}
		return false
	}
	for _, p := range inc.AffectedProducts {
		if isGoogleAIProduct(p) {
			return true
		}
	}
	return isGoogleAIProductText(inc.ServiceName)
}

func googleIncidentIndicator(inc googleIncident) string {
	var updateStatus string
	if inc.MostRecentUpdate != nil {
		updateStatus = strings.TrimSpace(inc.MostRecentUpdate.Status)
	} else if len(inc.Updates) > 0 {
		updateStatus = strings.TrimSpace(inc.Updates[len(inc.Updates)-1].Status)
	}
	if strings.EqualFold(updateStatus, "AVAILABLE") {
		return "none"
	}
	if strings.EqualFold(updateStatus, "SERVICE_MAINTENANCE") ||
		strings.EqualFold(updateStatus, "SCHEDULED_MAINTENANCE") ||
		strings.EqualFold(strings.TrimSpace(inc.StatusImpact), "SERVICE_MAINTENANCE") ||
		strings.EqualFold(strings.TrimSpace(inc.StatusImpact), "SCHEDULED_MAINTENANCE") {
		return "maintenance"
	}
	switch strings.ToLower(strings.TrimSpace(inc.Severity)) {
	case "low":
		return "minor"
	case "medium":
		return "major"
	case "high":
		return "critical"
	}
	for _, st := range []string{updateStatus, inc.StatusImpact} {
		if ind := normalizeStatusIndicator(st); ind != "unknown" {
			return ind
		}
	}
	return "minor"
}

func cleanGoogleSummary(raw string) string {
	s := strings.ReplaceAll(raw, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	for _, line := range strings.Split(s, "\n") {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		low := strings.ToLower(t)
		if strings.HasPrefix(t, "#") ||
			strings.HasPrefix(low, "**summary") ||
			strings.HasPrefix(low, "**description") ||
			low == "summary" || low == "description" {
			continue
		}
		t = strings.ReplaceAll(t, "**", "")
		t = markdownLinkRe.ReplaceAllString(t, "$1")
		t = strings.TrimPrefix(t, "- ")
		t = strings.TrimSpace(t)
		if t != "" {
			return t
		}
	}
	return ""
}

// ParseGoogleIncidentsJSON parses a Google Cloud or Google Workspace incidents.json
// array for active incidents affecting Gemini, Vertex AI, or Generative AI products.
func ParseGoogleIncidentsJSON(provider, defaultURL string, data []byte, now int64) (ProviderStatus, error) {
	var incidents []googleIncident
	if err := json.Unmarshal(data, &incidents); err != nil {
		return ProviderStatus{}, fmt.Errorf("invalid google incidents json: %w", err)
	}

	pageURL := strings.TrimRight(strings.TrimSpace(defaultURL), "/")
	bestRank := 0
	var bestUpdated int64
	var bestIndicator string
	var bestDesc string

	for _, inc := range incidents {
		if strings.TrimSpace(inc.End) != "" {
			continue // resolved incident
		}
		if !isGoogleAIIncident(inc) {
			continue
		}
		ind := googleIncidentIndicator(inc)
		rank := statusIndicatorRank(ind)
		if rank == 0 {
			continue
		}
		var ts int64
		if inc.MostRecentUpdate != nil {
			ts = parseStatusTimestamp(inc.MostRecentUpdate.When)
			if ts == 0 {
				ts = parseStatusTimestamp(inc.MostRecentUpdate.Modified)
			}
		}
		if ts == 0 {
			ts = parseStatusTimestamp(inc.Modified)
		}
		if ts == 0 {
			ts = parseStatusTimestamp(inc.Begin)
		}
		if ts == 0 {
			ts = parseStatusTimestamp(inc.Created)
		}

		if rank > bestRank || (rank == bestRank && ts > bestUpdated) {
			bestRank = rank
			bestUpdated = ts
			bestIndicator = ind
			desc := strings.TrimSpace(inc.ExternalDesc)
			if desc == "" && inc.MostRecentUpdate != nil {
				desc = cleanGoogleSummary(inc.MostRecentUpdate.Text)
			}
			if desc == "" && len(inc.Updates) > 0 {
				desc = cleanGoogleSummary(inc.Updates[len(inc.Updates)-1].Text)
			}
			bestDesc = desc
		}
	}

	if bestRank == 0 {
		return ProviderStatus{
			Provider:    provider,
			Indicator:   "none",
			Description: "Operational",
			URL:         pageURL,
			FetchedAt:   now,
		}, nil
	}

	if bestDesc == "" {
		bestDesc = "Active incident affecting Gemini / Vertex AI"
	}
	return ProviderStatus{
		Provider:      provider,
		Indicator:     bestIndicator,
		Description:   bestDesc,
		IncidentTitle: bestDesc,
		URL:           pageURL,
		UpdatedAt:     bestUpdated,
		FetchedAt:     now,
	}, nil
}

// ---------------------------------------------------------------- HTTP fetch + deduplication

type statusFetchResult struct {
	body       []byte
	statusCode int
	err        error
}

// statusURLFetcher deduplicates concurrent GETs for the same URL within one
// CollectProviderStatus call (e.g. agy + gemini sharing status.cloud.google.com).
type statusURLFetcher struct {
	mu    sync.Mutex
	calls map[string]*statusInFlight
}

type statusInFlight struct {
	done chan struct{}
	res  statusFetchResult
}

func newStatusURLFetcher() *statusURLFetcher {
	return &statusURLFetcher{calls: map[string]*statusInFlight{}}
}

func (f *statusURLFetcher) get(ctx context.Context, rawURL string) statusFetchResult {
	f.mu.Lock()
	if call, ok := f.calls[rawURL]; ok {
		f.mu.Unlock()
		select {
		case <-call.done:
			return call.res
		case <-ctx.Done():
			return statusFetchResult{err: ctx.Err()}
		}
	}
	call := &statusInFlight{done: make(chan struct{})}
	f.calls[rawURL] = call
	f.mu.Unlock()

	call.res = fetchProviderStatusURL(ctx, rawURL)
	close(call.done)
	return call.res
}

func fetchProviderStatusURL(ctx context.Context, rawURL string) statusFetchResult {
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), providerStatusHTTPTimeout)
		defer cancel()
	} else if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, providerStatusHTTPTimeout)
		defer cancel()
	}
	if err := ctx.Err(); err != nil {
		return statusFetchResult{err: err}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return statusFetchResult{err: err}
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "agent-coord/provider-status")

	resp, err := providerStatusHTTPDo(req)
	if err != nil {
		return statusFetchResult{err: err}
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, providerStatusMaxBodyBytes))
	if err != nil {
		return statusFetchResult{statusCode: resp.StatusCode, err: err}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return statusFetchResult{
			statusCode: resp.StatusCode,
			err:        fmt.Errorf("http %d", resp.StatusCode),
		}
	}
	return statusFetchResult{body: body, statusCode: resp.StatusCode}
}

func providerStatusURLHost(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Host)
}

func fetchOneProviderStatus(provider string, fetcher *statusURLFetcher, now int64) ProviderStatus {
	spec, ok := providerStatusSpecs[provider]
	if !ok {
		return ProviderStatus{
			Provider:  provider,
			Indicator: "unknown",
			FetchedAt: now,
			Error:     "unsupported status provider",
		}
	}

	// Single shared per-provider deadline across all fallback URLs so one hung
	// provider never multiplies providerStatusHTTPTimeout by len(spec.urls).
	provCtx, cancel := context.WithTimeout(context.Background(), providerStatusHTTPTimeout)
	defer cancel()

	var failedHosts map[string]bool
	var lastErr error
	for _, u := range spec.urls {
		if provCtx.Err() != nil {
			if lastErr == nil {
				lastErr = provCtx.Err()
			}
			break
		}
		host := providerStatusURLHost(u)
		if host != "" && failedHosts[host] {
			continue
		}
		res := fetcher.get(provCtx, u)
		if res.err != nil {
			lastErr = res.err
			// On dial/transport/timeout errors (no HTTP status received), skip
			// remaining fallback URLs pointing at the same unreachable host.
			if res.statusCode == 0 && host != "" {
				if failedHosts == nil {
					failedHosts = map[string]bool{}
				}
				failedHosts[host] = true
			}
			continue
		}
		var st ProviderStatus
		var parseErr error
		switch spec.kind {
		case statusSourceStatuspage:
			st, parseErr = ParseStatuspageJSON(provider, spec.humanURL, res.body, now)
		case statusSourceGoogleIncidents:
			st, parseErr = ParseGoogleIncidentsJSON(provider, spec.humanURL, res.body, now)
		}
		if parseErr != nil {
			lastErr = parseErr
			continue
		}
		return st
	}

	errMsg := ""
	if lastErr != nil && !spec.softFail {
		errMsg = lastErr.Error()
	}
	return ProviderStatus{
		Provider:  provider,
		Indicator: "unknown",
		URL:       spec.humanURL,
		FetchedAt: now,
		Error:     errMsg,
	}
}

// ---------------------------------------------------------------- file cache

// LoadProviderStatusCache reads the cached ProviderStatusReport from cacheFile
// without performing any network calls. Missing or corrupt cache files return an
// empty report.
func LoadProviderStatusCache(cacheFile string) ProviderStatusReport {
	if cacheFile == "" {
		cacheFile = providerStatusCachePath()
	}
	rep := ProviderStatusReport{Statuses: map[string]ProviderStatus{}}
	if cacheFile == "" {
		return rep
	}
	data, err := os.ReadFile(cacheFile)
	if err != nil {
		return rep
	}
	var loaded ProviderStatusReport
	if json.Unmarshal(data, &loaded) == nil && loaded.Statuses != nil {
		return loaded
	}
	return rep
}

func saveProviderStatusCache(cacheFile string, rep ProviderStatusReport) {
	if cacheFile == "" {
		return
	}
	dir := filepath.Dir(cacheFile)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	data, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return
	}
	data = append(data, '\n')

	tmpFile, err := os.CreateTemp(dir, ".provider_status.*.tmp")
	if err != nil {
		return
	}
	tmpPath := tmpFile.Name()
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	if err := os.Rename(tmpPath, cacheFile); err != nil {
		_ = os.Remove(tmpPath)
	}
}

func normalizeProviderList(providers []string) []string {
	src := providers
	if len(src) == 0 {
		src = DefaultStatusProviders
	}
	seen := make(map[string]bool, len(src))
	out := make([]string, 0, len(src))
	for _, p := range src {
		p = strings.ToLower(strings.TrimSpace(p))
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

// CollectProviderStatus fetches (or serves from the 5-minute file cache) public
// status-page health for providers in parallel. When cacheFile is empty it
// defaults to <stateDir>/provider_status.json.
func CollectProviderStatus(cacheFile string, providers []string, refresh bool, now int64) ProviderStatusReport {
	if now <= 0 {
		now = time.Now().Unix()
	}
	if cacheFile == "" {
		cacheFile = providerStatusCachePath()
	}
	targets := normalizeProviderList(providers)
	cache := LoadProviderStatusCache(cacheFile)
	if cache.Statuses == nil {
		cache.Statuses = map[string]ProviderStatus{}
	}

	out := ProviderStatusReport{
		FetchedAt: now,
		Statuses:  make(map[string]ProviderStatus, len(targets)),
	}

	var toFetch []string
	for _, p := range targets {
		if !refresh {
			if prev, ok := cache.Statuses[p]; ok && prev.FetchedAt > 0 && now-prev.FetchedAt < DefaultProviderStatusCacheTTL {
				out.Statuses[p] = prev
				continue
			}
		}
		toFetch = append(toFetch, p)
	}

	if len(toFetch) > 0 {
		fetcher := newStatusURLFetcher()
		var wg sync.WaitGroup
		var mu sync.Mutex

		for _, p := range toFetch {
			wg.Add(1)
			go func(prov string) {
				defer restoreTerminalOnPanic()
				defer wg.Done()
				st := fetchOneProviderStatus(prov, fetcher, now)
				mu.Lock()
				out.Statuses[prov] = st
				cache.Statuses[prov] = st
				mu.Unlock()
			}(p)
		}
		wg.Wait()

		cache.FetchedAt = now
		saveProviderStatusCache(cacheFile, cache)
	}

	return out
}

// ---------------------------------------------------------------- formatting

func truncateStatusDetail(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(s), " ")
	if maxRunes <= 3 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return strings.TrimSpace(string(runes[:maxRunes-3])) + "..."
}

// FormatDegradedStatusSummary returns "" when all providers are operational or
// unknown (zero visual clutter), or a concise warning strip such as
// "claude: minor (Elevated API errors)" when one or more providers are degraded.
func FormatDegradedStatusSummary(rep ProviderStatusReport) string {
	if len(rep.Statuses) == 0 {
		return ""
	}
	var degraded []ProviderStatus
	for _, st := range rep.Statuses {
		if IsDegraded(st) {
			degraded = append(degraded, st)
		}
	}
	if len(degraded) == 0 {
		return ""
	}
	sort.Slice(degraded, func(i, j int) bool {
		ri, rj := statusIndicatorRank(degraded[i].Indicator), statusIndicatorRank(degraded[j].Indicator)
		if ri != rj {
			return ri > rj
		}
		return degraded[i].Provider < degraded[j].Provider
	})

	parts := make([]string, 0, len(degraded))
	for _, st := range degraded {
		ind := normalizeStatusIndicator(st.Indicator)
		detail := strings.TrimSpace(st.IncidentTitle)
		if detail == "" {
			detail = strings.TrimSpace(st.Description)
		}
		detail = truncateStatusDetail(detail, 72)
		if detail == "" {
			parts = append(parts, fmt.Sprintf("%s: %s", st.Provider, ind))
		} else {
			parts = append(parts, fmt.Sprintf("%s: %s (%s)", st.Provider, ind, detail))
		}
	}
	return strings.Join(parts, " | ")
}
