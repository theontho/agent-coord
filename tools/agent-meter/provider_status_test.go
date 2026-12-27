package meter

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func fakeHTTPResponse(statusCode int, body string) *http.Response {
	return &http.Response{
		StatusCode: statusCode,
		Header:     make(http.Header),
		Body:       io.NopCloser(bytes.NewBufferString(body)),
	}
}

func TestProviderStatusIsDegraded(t *testing.T) {
	t.Parallel()
	cases := []struct {
		indicator string
		want      bool
	}{
		{"none", false},
		{"unknown", false},
		{"", false},
		{"operational", false},
		{"minor", true},
		{"major", true},
		{"critical", true},
		{"maintenance", true},
		{" CRITICAL ", true},
	}
	for _, tc := range cases {
		got := IsDegraded(ProviderStatus{Indicator: tc.indicator})
		if got != tc.want {
			t.Errorf("IsDegraded(%q) = %v, want %v", tc.indicator, got, tc.want)
		}
	}
}

func TestProviderStatusParseStatuspage(t *testing.T) {
	t.Parallel()
	const now int64 = 1797222000

	t.Run("operational_status_json", func(t *testing.T) {
		raw := `{"page":{"id":"tymt9n04zgry","name":"Claude","url":"https://status.claude.com","updated_at":"2026-12-14T03:09:23.498Z"},"status":{"indicator":"none","description":"All Systems Operational"}}`
		st, err := ParseStatuspageJSON("claude", "https://status.claude.com", []byte(raw), now)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if st.Indicator != "none" || st.Description != "All Systems Operational" {
			t.Fatalf("unexpected status: %+v", st)
		}
		if st.IncidentTitle != "" {
			t.Fatalf("expected empty IncidentTitle, got %q", st.IncidentTitle)
		}
		if st.URL != "https://status.claude.com" || st.UpdatedAt == 0 || st.FetchedAt != now {
			t.Fatalf("unexpected metadata: %+v", st)
		}
		if IsDegraded(st) {
			t.Fatalf("expected operational status not degraded")
		}
	})

	t.Run("degraded_summary_picks_highest_active_incident", func(t *testing.T) {
		raw := `{
			"page": {"url": "https://status.openai.com/", "updated_at": "2026-12-13T21:56:13Z"},
			"status": {"indicator": "major", "description": "Partial System Degradation"},
			"incidents": [
				{"name": "Old resolved outage", "status": "resolved", "impact": "critical", "updated_at": "2026-12-13T20:00:00Z"},
				{"name": "Minor latency spike", "status": "monitoring", "impact": "minor", "updated_at": "2026-12-13T21:50:00Z"},
				{"name": "Elevated error rates in ChatGPT, Codex", "status": "investigating", "impact": "major", "updated_at": "2026-12-13T21:56:13Z"}
			]
		}`
		st, err := ParseStatuspageJSON("codex", "https://status.openai.com", []byte(raw), now)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if st.Indicator != "major" {
			t.Fatalf("indicator = %q, want major", st.Indicator)
		}
		if st.IncidentTitle != "Elevated error rates in ChatGPT, Codex" {
			t.Fatalf("IncidentTitle = %q", st.IncidentTitle)
		}
		if st.URL != "https://status.openai.com" {
			t.Fatalf("URL = %q", st.URL)
		}
		if !IsDegraded(st) {
			t.Fatalf("expected degraded")
		}
	})

	t.Run("maintenance_uses_scheduled_maintenance", func(t *testing.T) {
		raw := `{
			"page": {"url": "https://www.githubstatus.com"},
			"status": {"indicator": "maintenance", "description": "Under Maintenance"},
			"scheduled_maintenances": [
				{"name": "Completed maintenance", "status": "completed", "impact": "maintenance"},
				{"name": "Copilot backend upgrade", "status": "in_progress", "impact": "maintenance", "updated_at": "2026-12-14T02:00:00Z"}
			]
		}`
		st, err := ParseStatuspageJSON("copilot", "https://www.githubstatus.com", []byte(raw), now)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if st.Indicator != "maintenance" || st.IncidentTitle != "Copilot backend upgrade" || st.UpdatedAt == 0 {
			t.Fatalf("unexpected maintenance status: %+v", st)
		}
	})

	t.Run("invalid_or_html_returns_error", func(t *testing.T) {
		for _, bad := range []string{
			`<!DOCTYPE html><title>Attention Required! | Cloudflare</title>`,
			`{}`,
			`{"page":{"name":"Empty"}}`,
		} {
			if _, err := ParseStatuspageJSON("grok", "https://status.x.ai", []byte(bad), now); err == nil {
				t.Errorf("expected error for input %q", bad)
			}
		}
	})
}

func TestProviderStatusParseGoogleIncidents(t *testing.T) {
	t.Parallel()
	const now int64 = 1797222000

	t.Run("empty_array_is_operational", func(t *testing.T) {
		st, err := ParseGoogleIncidentsJSON("gemini", "https://status.cloud.google.com", []byte(`[]`), now)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if st.Indicator != "none" || st.Description != "Operational" || IsDegraded(st) {
			t.Fatalf("unexpected status: %+v", st)
		}
	})

	t.Run("resolved_gemini_and_active_unrelated_ignored", func(t *testing.T) {
		raw := `[
			{
				"id": "old1",
				"begin": "2026-02-27T12:37:00+00:00",
				"end": "2026-02-27T14:35:00+00:00",
				"external_desc": "Resolved Vertex Gemini issue",
				"severity": "high",
				"affected_products": [{"title": "Vertex Gemini API", "id": "Z0FZJAMvEB4j3NbCJs6B"}]
			},
			{
				"id": "other1",
				"begin": "2026-12-14T01:00:00+00:00",
				"end": "",
				"external_desc": "Cloud SQL maintenance",
				"severity": "high",
				"affected_products": [{"title": "Cloud SQL", "id": "sql1"}]
			},
			{
				"id": "mitigated1",
				"begin": "2026-12-14T02:00:00+00:00",
				"end": "",
				"external_desc": "Partially mitigated",
				"severity": "medium",
				"affected_products": [{"title": "Vertex AI", "id": "v1"}],
				"currently_affected_products": []
			}
		]`
		st, err := ParseGoogleIncidentsJSON("agy", "https://status.cloud.google.com", []byte(raw), now)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if st.Indicator != "none" || st.Description != "Operational" {
			t.Fatalf("expected operational, got %+v", st)
		}
	})

	t.Run("severity_mapping_and_worst_active_selected", func(t *testing.T) {
		cases := []struct {
			severity string
			want     string
		}{
			{"low", "minor"},
			{"medium", "major"},
			{"high", "critical"},
		}
		for _, tc := range cases {
			raw := `[{
				"id": "act1",
				"begin": "2026-12-14T03:00:00+00:00",
				"modified": "2026-12-14T03:15:00+00:00",
				"external_desc": "Elevated error rates on Vertex Gemini API",
				"severity": "` + tc.severity + `",
				"affected_products": [{"title": "Vertex Gemini API", "id": "Z0FZJAMvEB4j3NbCJs6B"}]
			}]`
			st, err := ParseGoogleIncidentsJSON("gemini", "https://status.cloud.google.com", []byte(raw), now)
			if err != nil {
				t.Fatalf("severity %s: unexpected error: %v", tc.severity, err)
			}
			if st.Indicator != tc.want {
				t.Fatalf("severity %s: indicator = %q, want %q", tc.severity, st.Indicator, tc.want)
			}
			if st.IncidentTitle != "Elevated error rates on Vertex Gemini API" || st.UpdatedAt == 0 {
				t.Fatalf("severity %s: unexpected fields: %+v", tc.severity, st)
			}
		}

		// Multiple active incidents: pick critical over minor.
		multi := `[
			{
				"id": "low1",
				"begin": "2026-12-14T03:00:00+00:00",
				"external_desc": "Minor Generative AI latency",
				"severity": "low",
				"affected_products": [{"title": "Generative AI on Vertex AI", "id": "g1"}]
			},
			{
				"id": "high1",
				"begin": "2026-12-14T03:10:00+00:00",
				"external_desc": "Major Gemini API outage",
				"severity": "high",
				"affected_products": [{"title": "Gemini", "id": "npdyhgECDJ6tB66MxXyo"}]
			}
		]`
		st, err := ParseGoogleIncidentsJSON("agy", "https://status.cloud.google.com", []byte(multi), now)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if st.Indicator != "critical" || st.IncidentTitle != "Major Gemini API outage" {
			t.Fatalf("expected critical incident to win, got %+v", st)
		}
	})

	t.Run("workspace_update_text_fallback_and_available_recovery", func(t *testing.T) {
		raw := `[{
			"id": "ws1",
			"begin": "2026-12-14T03:00:00+00:00",
			"status_impact": "SERVICE_DISRUPTION",
			"affected_products": [{"id": "npdyhgECDJ6tB66MxXyo"}],
			"most_recent_update": {
				"when": "2026-12-14T03:20:00+00:00",
				"status": "SERVICE_DISRUPTION",
				"text": "# Incident Report\n## Summary\n- **Gemini** requests are failing in [us-central1](https://example.com)."
			}
		}]`
		st, err := ParseGoogleIncidentsJSON("gemini", "https://status.cloud.google.com", []byte(raw), now)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if st.Indicator != "major" || st.Description != "Gemini requests are failing in us-central1." {
			t.Fatalf("unexpected workspace status: %+v", st)
		}

		recovered := `[{
			"id": "ws2",
			"begin": "2026-12-14T03:00:00+00:00",
			"affected_products": [{"id": "npdyhgECDJ6tB66MxXyo"}],
			"most_recent_update": {"status": "AVAILABLE", "text": "Recovered"}
		}]`
		st2, err := ParseGoogleIncidentsJSON("gemini", "https://status.cloud.google.com", []byte(recovered), now)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if st2.Indicator != "none" || IsDegraded(st2) {
			t.Fatalf("expected AVAILABLE update to be operational, got %+v", st2)
		}
	})
}

func TestProviderStatusCollectParallelCacheAndFallback(t *testing.T) {
	origDo := providerStatusHTTPDo
	t.Cleanup(func() { providerStatusHTTPDo = origDo })

	var mu sync.Mutex
	urlHits := map[string]int{}
	var totalHits atomic.Int64

	providerStatusHTTPDo = func(req *http.Request) (*http.Response, error) {
		u := req.URL.String()
		totalHits.Add(1)
		mu.Lock()
		urlHits[u]++
		mu.Unlock()

		switch u {
		case "https://status.claude.com/api/v2/summary.json",
			"https://status.claude.com/api/v2/status.json":
			return fakeHTTPResponse(http.StatusServiceUnavailable, "unavailable"), nil
		case "https://status.anthropic.com/api/v2/status.json":
			return fakeHTTPResponse(http.StatusOK, `{"page":{"url":"https://status.claude.com","updated_at":"2026-12-14T03:00:00Z"},"status":{"indicator":"minor","description":"Elevated API errors"}}`), nil
		case "https://status.openai.com/api/v2/summary.json":
			return fakeHTTPResponse(http.StatusOK, `{"page":{"url":"https://status.openai.com","updated_at":"2026-12-14T03:00:00Z"},"status":{"indicator":"none","description":"All Systems Operational"}}`), nil
		case "https://www.githubstatus.com/api/v2/summary.json":
			return fakeHTTPResponse(http.StatusOK, `{"page":{"url":"https://www.githubstatus.com","updated_at":"2026-12-14T03:00:00Z"},"status":{"indicator":"none","description":"All Systems Operational"}}`), nil
		case "https://status.cursor.com/api/v2/summary.json":
			return fakeHTTPResponse(http.StatusOK, `{"page":{"url":"https://status.cursor.com","updated_at":"2026-12-14T03:00:00Z"},"status":{"indicator":"none","description":"All Systems Operational"}}`), nil
		case "https://status.x.ai/api/compat/summary.json":
			return fakeHTTPResponse(http.StatusNotFound, "not found"), nil
		case "https://status.x.ai/api/v2/status.json":
			return fakeHTTPResponse(http.StatusForbidden, "<html>Cloudflare</html>"), nil
		case "https://status.cloud.google.com/incidents.json":
			return fakeHTTPResponse(http.StatusOK, `[]`), nil
		default:
			return fakeHTTPResponse(http.StatusNotFound, "unexpected url: "+u), nil
		}
	}

	dir := t.TempDir()
	cacheFile := filepath.Join(dir, "provider_status.json")
	const baseNow int64 = 1797222000

	// Seed a corrupt cache file to verify graceful recovery.
	if err := os.WriteFile(cacheFile, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}

	rep := CollectProviderStatus(cacheFile, nil, false, baseNow)
	if rep.FetchedAt != baseNow {
		t.Fatalf("FetchedAt = %d, want %d", rep.FetchedAt, baseNow)
	}
	if len(rep.Statuses) != len(DefaultStatusProviders) {
		t.Fatalf("len(Statuses) = %d, want %d", len(rep.Statuses), len(DefaultStatusProviders))
	}

	// Claude fell back to status.anthropic.com cleanly.
	if st := rep.Statuses["claude"]; st.Indicator != "minor" || st.Description != "Elevated API errors" {
		t.Fatalf("claude status = %+v", st)
	}
	// Grok 404/403 stays "unknown" with no noisy error.
	if st := rep.Statuses["grok"]; st.Indicator != "unknown" || st.Error != "" || IsDegraded(st) {
		t.Fatalf("grok status = %+v", st)
	}
	// agy and gemini share status.cloud.google.com/incidents.json with a single HTTP call.
	mu.Lock()
	googleHits := urlHits["https://status.cloud.google.com/incidents.json"]
	mu.Unlock()
	if googleHits != 1 {
		t.Fatalf("expected 1 deduplicated fetch for Google incidents, got %d", googleHits)
	}
	if rep.Statuses["agy"].Indicator != "none" || rep.Statuses["gemini"].Indicator != "none" {
		t.Fatalf("expected agy & gemini operational, got agy=%+v gemini=%+v", rep.Statuses["agy"], rep.Statuses["gemini"])
	}

	// Verify cache file written cleanly with no leftover temp files.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "provider_status.json" {
		t.Fatalf("unexpected files in cache dir: %v", entries)
	}

	// Within 5-minute TTL: zero HTTP calls.
	hitsBefore := totalHits.Load()
	repCached := CollectProviderStatus(cacheFile, nil, false, baseNow+120)
	if totalHits.Load() != hitsBefore {
		t.Fatalf("expected cache hit with 0 HTTP calls, got %d new calls", totalHits.Load()-hitsBefore)
	}
	if repCached.Statuses["claude"].Indicator != "minor" {
		t.Fatalf("cached claude status = %+v", repCached.Statuses["claude"])
	}

	// Force refresh bypasses cache.
	repRefresh := CollectProviderStatus(cacheFile, []string{"codex"}, true, baseNow+130)
	if totalHits.Load() == hitsBefore {
		t.Fatalf("expected refresh=true to make HTTP call")
	}
	if len(repRefresh.Statuses) != 1 || repRefresh.Statuses["codex"].Indicator != "none" {
		t.Fatalf("partial refresh result = %+v", repRefresh.Statuses)
	}
	// Partial refresh must preserve other cached providers in cache file.
	loaded := LoadProviderStatusCache(cacheFile)
	if _, ok := loaded.Statuses["claude"]; !ok {
		t.Fatalf("partial refresh dropped cached claude entry")
	}

	// After 5-minute TTL expires: refetches automatically.
	hitsBeforeExpiry := totalHits.Load()
	_ = CollectProviderStatus(cacheFile, []string{"codex"}, false, baseNow+130+DefaultProviderStatusCacheTTL+1)
	if totalHits.Load() == hitsBeforeExpiry {
		t.Fatalf("expected TTL expiry to trigger refetch")
	}
}

func TestProviderStatusNetworkErrorNeverFakeOutage(t *testing.T) {
	origDo := providerStatusHTTPDo
	t.Cleanup(func() { providerStatusHTTPDo = origDo })

	providerStatusHTTPDo = func(req *http.Request) (*http.Response, error) {
		return nil, errors.New("dial tcp: lookup failed")
	}

	cacheFile := filepath.Join(t.TempDir(), "provider_status.json")
	rep := CollectProviderStatus(cacheFile, []string{"claude", "gemini", "unknown-prov"}, true, 1797222000)

	for _, p := range []string{"claude", "gemini", "unknown-prov"} {
		st, ok := rep.Statuses[p]
		if !ok {
			t.Fatalf("missing provider %q", p)
		}
		if st.Indicator != "unknown" {
			t.Errorf("%s indicator = %q, want unknown", p, st.Indicator)
		}
		if IsDegraded(st) {
			t.Errorf("%s error status must never be degraded", p)
		}
		if st.Error == "" {
			t.Errorf("%s expected non-empty Error field", p)
		}
	}
	if summary := FormatDegradedStatusSummary(rep); summary != "" {
		t.Fatalf("expected empty summary on network errors, got %q", summary)
	}
}

func TestProviderStatusFormatDegradedSummary(t *testing.T) {
	t.Parallel()
	// Operational + unknown -> empty string (zero visual clutter).
	clean := ProviderStatusReport{
		Statuses: map[string]ProviderStatus{
			"claude":  {Provider: "claude", Indicator: "none", Description: "All Systems Operational"},
			"codex":   {Provider: "codex", Indicator: "none", Description: "All Systems Operational"},
			"grok":    {Provider: "grok", Indicator: "unknown"},
			"copilot": {Provider: "copilot", Indicator: "unknown", Error: "timeout"},
		},
	}
	if got := FormatDegradedStatusSummary(clean); got != "" {
		t.Fatalf("expected empty summary when no provider degraded, got %q", got)
	}

	// Single degraded provider.
	single := ProviderStatusReport{
		Statuses: map[string]ProviderStatus{
			"claude": {Provider: "claude", Indicator: "minor", Description: "Elevated API errors"},
			"codex":  {Provider: "codex", Indicator: "none", Description: "All Systems Operational"},
		},
	}
	if got := FormatDegradedStatusSummary(single); got != "claude: minor (Elevated API errors)" {
		t.Fatalf("got %q, want %q", got, "claude: minor (Elevated API errors)")
	}

	// Multiple degraded providers sorted by severity desc then provider asc; long detail truncated.
	longDesc := strings.Repeat("a", 100)
	multi := ProviderStatusReport{
		Statuses: map[string]ProviderStatus{
			"copilot": {Provider: "copilot", Indicator: "maintenance", Description: "Scheduled maintenance"},
			"codex":   {Provider: "codex", Indicator: "minor", IncidentTitle: "Elevated error rates in ChatGPT, Codex", Description: "Partial System Degradation"},
			"claude":  {Provider: "claude", Indicator: "critical", IncidentTitle: longDesc},
			"agy":     {Provider: "agy", Indicator: "minor", Description: "Vertex latency"},
		},
	}
	got := FormatDegradedStatusSummary(multi)
	parts := strings.Split(got, " | ")
	if len(parts) != 4 {
		t.Fatalf("expected 4 parts, got %d: %q", len(parts), got)
	}
	if !strings.HasPrefix(parts[0], "claude: critical (") || !strings.HasSuffix(parts[0], "...)") {
		t.Fatalf("expected truncated critical claude first, got %q", parts[0])
	}
	if parts[1] != "agy: minor (Vertex latency)" {
		t.Fatalf("parts[1] = %q", parts[1])
	}
	if parts[2] != "codex: minor (Elevated error rates in ChatGPT, Codex)" {
		t.Fatalf("parts[2] = %q", parts[2])
	}
	if parts[3] != "copilot: maintenance (Scheduled maintenance)" {
		t.Fatalf("parts[3] = %q", parts[3])
	}
}
