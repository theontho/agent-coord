package meter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

// ---------------------------------------------------------------------------
// Benchmarks (BEFORE vs AFTER Wave 2 10Wh views & quotas optimizations)
// ---------------------------------------------------------------------------

// Benchmark10WHW2_SessionViewStatusTick_500Subs simulates 2s coordinator status
// ticks (with load jitter > 0.1 so applyStatusMsg bumps snapGen) while the user
// is inspecting a heavy SessionView (500 subagents, 1,000 coord jobs).
func Benchmark10WHW2_SessionViewStatusTick_500Subs(b *testing.B) {
	m, w, h := makeHeavySessionFixture(500, 1000)
	baseNow := m.snap.now
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		st := map[string]any{
			"load":   []any{float64(1 + (i % 5)), 1.0, 0.8},
			"leases": []any{},
		}
		m.applyStatusMsg(tuiStatusMsg{st: st, now: baseNow + int64(i*2)})
		_ = m.renderFrame(w, h, true)
	}
}

// Benchmark10WHW2_JobViewStatusTick_200Sessions simulates 2s coordinator status
// ticks while the user is inspecting a heavy JobView with 200 linked sessions.
func Benchmark10WHW2_JobViewStatusTick_200Sessions(b *testing.B) {
	m, w, h := makeHeavyJobFixture(200)
	baseNow := m.snap.now
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		st := map[string]any{
			"load":   []any{float64(1 + (i % 5)), 1.0, 0.8},
			"leases": []any{},
		}
		m.applyStatusMsg(tuiStatusMsg{st: st, now: baseNow + int64(i*2)})
		_ = m.renderFrame(w, h, true)
	}
}

func make50kPowerModel(tab tuiTab) (*tuiModel, int, int) {
	m, w, h := makeUsageTrendFixture()
	m.tab = tab
	seen := make(map[string]bool, 50000)
	for i := 0; i < 50000; i++ {
		seen[normalizeJobSeenKey("", fmt.Sprintf("L%06d", i), m.snap.host)] = true
	}
	m.snap.loadedJobs = true
	m.snap.jobsPower = &TuiPowerTotals{
		TotalWh:         12450.5,
		LocalUnpricedWh: 120.0,
		ByCurrency:      map[string]float64{"$": 2.48},
		SeenJobKeys:     seen,
	}
	m.snap.status = map[string]any{
		"bedside": map[string]any{
			"watts":         48.5,
			"price_per_kwh": 0.20,
			"currency":      "$",
		},
		"leases": []any{
			map[string]any{
				"id":        "L000001",
				"energy_wh": 1.2,
				"cost_usd":  0.0003,
				"currency":  "$",
			},
		},
	}
	return m, w, h
}

// Benchmark10WHW2_PowerSummary_50kSeenKeys benchmarks recentJobsPowerSummary(),
// 2:Usage mouse hover scrub, and 1:Overview render when SeenJobKeys holds 50,000 jobs.
func Benchmark10WHW2_PowerSummary_50kSeenKeys(b *testing.B) {
	b.Run("DirectSummary", func(b *testing.B) {
		m, _, _ := make50kPowerModel(tuiTabUsage)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			wh, cost, ok := m.recentJobsPowerSummary()
			if !ok || wh <= 0 || cost == "" {
				b.Fatalf("unexpected summary: wh=%v cost=%q ok=%v", wh, cost, ok)
			}
		}
	})

	b.Run("UsageHoverScrub", func(b *testing.B) {
		m, w, h := make50kPowerModel(tuiTabUsage)
		_ = m.renderFrame(w, h, true)
		bounds, _, ok := m.layout.chartBounds()
		if !ok {
			b.Fatal("missing chart bounds")
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			col := bounds.plotStartCol + (i % max(bounds.plotWidth, 1))
			m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 35, mouseCol: col, mouseRow: bounds.topRow})
			_ = m.renderFrame(w, h, true)
		}
	})

	b.Run("OverviewRender", func(b *testing.B) {
		m, w, h := make50kPowerModel(tuiTabOverview)
		_ = m.renderFrame(w, h, true)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_ = m.renderFrame(w, h, true)
		}
	})
}

func write10kJobFiles(tb testing.TB, now int64) (stateFile, histFile, bedDir string) {
	tb.Helper()
	root := tb.TempDir()
	stateFile = filepath.Join(root, "state.json")
	histFile = filepath.Join(root, "history.jsonl")
	jobsDir := filepath.Join(root, "jobs")
	bedDir = filepath.Join(root, "bedside", "jobs")
	if err := os.MkdirAll(jobsDir, 0o755); err != nil {
		tb.Fatal(err)
	}
	if err := os.MkdirAll(bedDir, 0o755); err != nil {
		tb.Fatal(err)
	}

	month := time.Unix(now, 0).UTC().Format("2006-01")
	var coordSB strings.Builder
	var bedSB strings.Builder
	// 5,000 coord jobs + 5,000 bedside jobs (2,500 overlap + 2,500 bedside-only).
	for i := 0; i < 5000; i++ {
		ts := now - int64((i%5000)*10)
		fmt.Fprintf(&coordSB,
			`{"v":1,"id":"L%05d","t":%d,"as":"worker-%d","lb":"go test pkg-%d","repo":"agent-coord","c":4,"m":4294967296,"w":1.5,"r":42.5,"x":0,"ca":2.4,"cp":3.8,"cu":80.2,"cs":12.1,"mu":1073741824}`+"\n",
			i, ts, i%16, i%50)
	}
	for i := 2500; i < 7500; i++ {
		ts := now - int64((i%5000)*10)
		fmt.Fprintf(&bedSB,
			`{"v":1,"lease":"L%05d","unit":"agent-coord-L%05d.scope","label":"go test pkg-%d","as":"worker-%d","repo":"/src/agent-coord","start":%d,"end":%d,"wall":42,"res_cores":4,"res_mem":4294967296,"cpu_user_s":80.2,"cpu_sys_s":12.1,"cores_avg":2.4,"cores_p95":3.5,"cores_max":3.8,"mem_peak":1073741824,"mem_avg":536870912,"io_r":1048576,"io_w":2097152,"psi_cpu_s":1.2,"psi_mem_s":0.1,"psi_io_s":0.3,"e_cpu_wh":0.62,"e_gpu_wh":0.0,"e_wh":0.62,"cost":0.0002,"currency":"$"}`+"\n",
			i, i, i%50, i%16, ts-42, ts)
	}
	if err := os.WriteFile(filepath.Join(jobsDir, month+".jsonl"), []byte(coordSB.String()), 0o644); err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bedDir, month+".jsonl"), []byte(bedSB.String()), 0o644); err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(histFile, []byte(""), 0o644); err != nil {
		tb.Fatal(err)
	}
	return stateFile, histFile, bedDir
}

// Benchmark10WHW2_LoadRecentJobs_10kJobs benchmarks LoadRecentJobsForTUIWithTotals
// on 5,000 coord + 5,000 bedside jobs (cold parse + merge vs warm unchanged ticks).
func Benchmark10WHW2_LoadRecentJobs_10kJobs(b *testing.B) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).Unix()
	stateFile, histFile, bedDir := write10kJobFiles(b, now)

	origState, origHist := StateFile, HistoryFile
	StateFile = stateFile
	HistoryFile = histFile
	defer func() {
		StateFile = origState
		HistoryFile = origHist
	}()

	b.Run("WarmUnchanged", func(b *testing.B) {
		// Prime once before timing warm ticks.
		jobs, tot := LoadRecentJobsForTUIWithTotals(7*86400, 50, bedDir, now)
		if len(jobs) != 50 || len(tot.SeenJobKeys) != 7500 {
			b.Fatalf("unexpected prime result: len=%d seen=%d", len(jobs), len(tot.SeenJobKeys))
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			jobs, tot := LoadRecentJobsForTUIWithTotals(7*86400, 50, bedDir, now)
			if len(jobs) != 50 || len(tot.SeenJobKeys) != 7500 {
				b.Fatalf("unexpected warm result: len=%d seen=%d", len(jobs), len(tot.SeenJobKeys))
			}
		}
	})

	b.Run("ColdParseAndMerge", func(b *testing.B) {
		month := time.Unix(now, 0).UTC().Format("2006-01")
		coordPath := filepath.Join(filepath.Dir(stateFile), "jobs", month+".jsonl")
		bedPath := filepath.Join(bedDir, month+".jsonl")
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			// Touch mtime so each iteration exercises a true cold parse & merge.
			b.StopTimer()
			mt := time.Unix(now+int64(i+1), int64((i+1)*1000))
			_ = os.Chtimes(coordPath, mt, mt)
			_ = os.Chtimes(bedPath, mt, mt)
			b.StartTimer()

			jobs, tot := LoadRecentJobsForTUIWithTotals(7*86400, 50, bedDir, now)
			if len(jobs) != 50 || len(tot.SeenJobKeys) != 7500 {
				b.Fatalf("unexpected cold result: len=%d seen=%d", len(jobs), len(tot.SeenJobKeys))
			}
		}
	})
}

func write3_8MiBQuotaHistory(tb testing.TB, dir string, now int64) string {
	tb.Helper()
	path := quotaHistoryPath(dir)
	var sb strings.Builder
	sb.Grow(4 * 1024 * 1024)
	// ~190 bytes per line * 20,000 lines ≈ 3.8 MiB.
	for i := 0; i < 20000; i++ {
		ts := now - int64(20000-i)*60
		fmt.Fprintf(&sb,
			`{"ts":%d,"host":"workstation-1","provider":"claude","name":"claude","account":"dev@example.com","plan":"max_20x","window":"5h","remaining":%.1f,"used":%.1f,"resets_at":%d,"status":"ok","source":"oauth-api"}`+"\n",
			ts, float64(50+(i%50)), float64(50-(i%50)), now+18000)
	}
	if err := os.WriteFile(path, []byte(sb.String()), 0o600); err != nil {
		tb.Fatal(err)
	}
	return path
}

// Benchmark10WHW2_WarmQuotaAndHistory_3_8MiB benchmarks warm-cache collectQuotas
// with a 3.8 MiB quota-history.jsonl (simulating fresh CLI invocations where
// quotaHistoryTail is cold) AND LoadQuotaHistory scanning the 3.8 MiB file.
func Benchmark10WHW2_WarmQuotaAndHistory_3_8MiB(b *testing.B) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).Unix()
	dir := b.TempDir()
	cachePath := filepath.Join(dir, "quota-cache.json")
	write3_8MiBQuotaHistory(b, dir, now)

	// Seed a warm quota-cache.json directly without touching history.
	qCache := &QuotaCache{
		Accounts: map[string]*AccountQuota{
			"claude": {
				Name:      "claude",
				Provider:  "claude",
				Account:   "dev@example.com",
				Plan:      "max_20x",
				Status:    "ok",
				Source:    "oauth-api",
				FetchedAt: now - 30,
				Windows: []QuotaWindow{
					{Name: "5h", Remaining: 80, Used: 20, WindowSec: 18000, ResetsAt: now + 18000},
				},
			},
		},
	}
	rawCache, _ := json.MarshalIndent(qCache, "", "  ")
	if err := os.WriteFile(cachePath, append(rawCache, '\n'), 0o600); err != nil {
		b.Fatal(err)
	}

	origCachePath := quotaCachePath
	quotaCachePath = func() string { return cachePath }
	defer func() { quotaCachePath = origCachePath }()

	cfg := DefaultElasticConfig()
	cfg.Quota.CacheTTL = 300
	cfg.Quota.Accounts = map[string]*QuotaAccountConfig{
		"claude": {Provider: "claude"},
	}

	b.Run("WarmCollectQuotas_FreshProcess", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			// Clear in-memory tail cache to match a fresh `agent-quota` CLI run!
			b.StopTimer()
			quotaHistoryMu.Lock()
			delete(quotaHistoryTail, quotaHistoryPath(dir))
			quotaHistoryMu.Unlock()
			b.StartTimer()

			rep := collectQuotas(cfg, "claude", false, false, nil, now)
			if len(rep.Accounts) != 1 || rep.Accounts[0].Status != "ok" {
				b.Fatalf("unexpected warm quota: %+v", rep)
			}
		}
	})

	b.Run("LoadQuotaHistory_3_8MiB", func(b *testing.B) {
		scanDir := b.TempDir()
		write3_8MiBQuotaHistory(b, scanDir, now)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			pts, err := LoadQuotaHistory(scanDir, QuotaHistoryQuery{Provider: "claude"})
			if err != nil || len(pts) != 20000 {
				b.Fatalf("LoadQuotaHistory: err=%v len=%d", err, len(pts))
			}
		}
	})
}

func setupThreeOpenRouterCreds(tb testing.TB) string {
	tb.Helper()
	home := tb.TempDir()
	tb.Setenv("HOME", home)
	tb.Setenv("USERPROFILE", home)
	tb.Setenv("XDG_DATA_HOME", "")
	tb.Setenv("DSH_HOME", filepath.Join(home, ".dsh"))
	tb.Setenv("OPENROUTER_API_KEY", "")

	write := func(rel, body string) {
		p := filepath.Join(home, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			tb.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			tb.Fatal(err)
		}
	}
	write(".pi/agent/auth.json", `{"openrouter":{"type":"api_key","key":"sk-or-v1-cred-one-00000000000000000001"}}`)
	write(".local/share/opencode/auth.json", `{"openrouter":{"type":"api_key","key":"sk-or-v1-cred-two-00000000000000000002"}}`)
	write(".dsh/.env", "OPENROUTER_API_KEY=sk-or-v1-cred-three-00000000000000000003\n")
	return home
}

func setupThreeOpenCodeGoCreds(tb testing.TB) string {
	tb.Helper()
	home := tb.TempDir()
	tb.Setenv("HOME", home)
	tb.Setenv("USERPROFILE", home)
	tb.Setenv("XDG_DATA_HOME", "")
	tb.Setenv("OPENCODE_DB", "")
	tb.Setenv("OPENCODE_GO_API_KEY", "")
	tb.Setenv("OPENCODE_API_KEY", "")

	dataDir := filepath.Join(home, ".local", "share", "opencode")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		tb.Fatal(err)
	}
	dbPath := filepath.Join(dataDir, "opencode.db")
	if err := os.WriteFile(dbPath, []byte("fake-db"), 0o600); err != nil {
		tb.Fatal(err)
	}
	authJSON := `{"opencode-go":{"type":"key","key":"oc-cred-2"},"opencode":{"type":"key","key":"oc-cred-3"}}`
	if err := os.WriteFile(filepath.Join(dataDir, "auth.json"), []byte(authJSON), 0o600); err != nil {
		tb.Fatal(err)
	}
	return dbPath
}

// Benchmark10WHW2_QuotaProbes_DroppedNetwork benchmarks multi-credential
// OpenRouter & OpenCodeGo probes against a real hanging httptest.Server
// (50ms per-attempt timeout) and Claude auth status + OAuth concurrency.
func Benchmark10WHW2_QuotaProbes_DroppedNetwork(b *testing.B) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).Unix()
	const attemptTimeout = 40 * time.Millisecond

	b.Run("OpenRouter_3Creds_Timeout", func(b *testing.B) {
		setupThreeOpenRouterCreds(b)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		defer srv.Close()

		savedKey, savedCreds, savedDo := openRouterKeyEndpoint, openRouterCreditsURL, quotaOpenRouterHTTPDo
		openRouterKeyEndpoint = srv.URL + "/api/v1/key"
		openRouterCreditsURL = srv.URL + "/api/v1/credits"
		quotaOpenRouterHTTPDo = func(req *http.Request) (int, []byte, error) {
			ctx, cancel := context.WithTimeout(req.Context(), attemptTimeout)
			defer cancel()
			return defaultOpenRouterHTTPDo(req.Clone(ctx))
		}
		defer func() {
			openRouterKeyEndpoint, openRouterCreditsURL, quotaOpenRouterHTTPDo = savedKey, savedCreds, savedDo
		}()

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			q := fetchOpenRouterQuota("openrouter", nil, now)
			if q.Error == "" {
				b.Fatalf("expected timeout error, got %+v", q)
			}
		}
	})

	b.Run("OpenCodeGo_3Creds_Timeout", func(b *testing.B) {
		dbPath := setupThreeOpenCodeGoCreds(b)
		savedSQL := sqlite3RunFn
		sqlite3RunFn = func(gotDB, sql string) ([]byte, error) {
			if gotDB == dbPath && strings.Contains(sql, "'opencode-go'") {
				return []byte(`{"type":"key","key":"oc-cred-1"}` + "\x1e"), nil
			}
			return nil, nil
		}
		defer func() { sqlite3RunFn = savedSQL }()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		defer srv.Close()

		savedKey, savedOAuth, savedDo := openCodeGoKeyEndpoint, openCodeGoOAuthEndpoint, quotaOpenCodeGoHTTPDo
		openCodeGoKeyEndpoint = srv.URL + "/inference/go/v1/usage"
		openCodeGoOAuthEndpoint = srv.URL + "/zen/go/v1/usage"
		quotaOpenCodeGoHTTPDo = func(req *http.Request) (int, []byte, error) {
			ctx, cancel := context.WithTimeout(req.Context(), attemptTimeout)
			defer cancel()
			return defaultOpenCodeGoHTTPDo(req.Clone(ctx))
		}
		defer func() {
			openCodeGoKeyEndpoint, openCodeGoOAuthEndpoint, quotaOpenCodeGoHTTPDo = savedKey, savedOAuth, savedDo
		}()

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			q := fetchOpenCodeGoQuota("opencode-go", nil, now)
			if q.Error == "" {
				b.Fatalf("expected timeout error, got %+v", q)
			}
		}
	})

	b.Run("Claude_AuthAndOAuthOverlap", func(b *testing.B) {
		dir := b.TempDir()
		b.Setenv("HOME", dir)
		b.Setenv("USERPROFILE", dir)
		b.Setenv("CLAUDE_CONFIG_DIR", "")
		b.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "bench-token")

		savedRun, savedProf, savedAPI := quotaRunCmd, quotaClaudeProfileAPI, quotaClaudeAPI
		quotaRunCmd = func(_ time.Duration, _ []string, _ string, _ ...string) (string, error) {
			time.Sleep(40 * time.Millisecond)
			return `{"loggedIn":true,"email":"bench@example.com","planTier":"max_20x"}`, nil
		}
		quotaClaudeProfileAPI = func(string) ([]byte, error) {
			time.Sleep(20 * time.Millisecond)
			return []byte(`{"account":{"has_claude_max":true},"organization":{"organization_type":"claude_max","subscription_status":"active"}}`), nil
		}
		quotaClaudeAPI = func(string) ([]byte, error) {
			time.Sleep(20 * time.Millisecond)
			return []byte(`{"five_hour":{"utilization":25,"resets_at":"2026-12-15T00:00:00Z"}}`), nil
		}
		defer func() {
			quotaRunCmd, quotaClaudeProfileAPI, quotaClaudeAPI = savedRun, savedProf, savedAPI
		}()

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			q := fetchClaudeQuota("claude", nil, now)
			if q.Status != "ok" || len(q.Windows) != 1 {
				b.Fatalf("unexpected claude quota: %+v", q)
			}
		}
	})
}

// ---------------------------------------------------------------------------
// Bad-Condition, Immutability, Equivalence & Invalidation Tests
// ---------------------------------------------------------------------------

func Test10WHW2_StatusTickPreservesViewCachesAndInvalidatesOnChange(t *testing.T) {
	// 1. SessionView: 2s status tick preserves sessionViewCache pointer & sub-caches.
	sm, sw, sh := makeHeavySessionFixture(40, 80)
	scPtr := sm.sessionViewCache
	if scPtr == nil {
		t.Fatal("expected sessionViewCache to be populated after initial render")
	}
	gen0 := sm.snapGen
	sm.applyStatusMsg(tuiStatusMsg{
		st:  map[string]any{"load": []any{2.5, 1.5, 1.0}, "leases": []any{}},
		now: sm.snap.now + 2,
	})
	if sm.snapGen != gen0+1 {
		t.Fatalf("expected status tick to bump snapGen: %d -> %d", gen0, sm.snapGen)
	}
	if sm.sessionViewCache != scPtr {
		t.Fatal("status tick bumpSnapGen must not destroy sessionViewCache")
	}
	_ = sm.renderFrame(sw, sh, true)
	if sm.sessionViewCache != scPtr {
		t.Fatal("renderFrame after status tick must keep reusing sessionViewCache")
	}
	// Privacy toggle still redacts cleanly without stale cache output!
	sm.privacy = 2
	redFrame := stripANSI(sm.renderFrame(sw, sh, true))
	if strings.Contains(redFrame, "workstation-1") {
		t.Fatalf("privacy=2 leaked host through preserved sessionViewCache:\n%s", redFrame)
	}
	sm.privacy = 0
	// refreshActiveSessionFromSnap still invalidates sessionViewCache when session changes.
	sm.snap.linked.Sessions = []LinkedSession{sm.sessionViewSession}
	upd := sm.sessionViewSession
	c := 777.77
	upd.TotalUsage.Cost = &c
	sm.snap.linked.Sessions[0] = upd
	sm.refreshActiveSessionFromSnap()
	if sm.sessionViewCache != nil {
		t.Fatal("refreshActiveSessionFromSnap must invalidate sessionViewCache")
	}
	updFrame := stripANSI(sm.renderFrame(sw, sh, true))
	if !strings.Contains(updFrame, "$777.77") {
		t.Fatalf("expected updated cost $777.77 after refreshActiveSessionFromSnap")
	}

	// 2. JobView: 2s status tick preserves jobViewCache & lookupVer (zero FindSessionsForJob).
	jm, jw, jh := makeHeavyJobFixture(40)
	jcPtr := jm.jobViewCache
	if jcPtr == nil {
		t.Fatal("expected jobViewCache to be populated after initial render")
	}
	ver0 := jcPtr.lookupVer
	jgen0 := jm.snapGen
	jm.applyStatusMsg(tuiStatusMsg{
		st:  map[string]any{"load": []any{3.1, 2.0, 1.2}, "leases": []any{}},
		now: jm.snap.now + 2,
	})
	if jm.snapGen != jgen0+1 {
		t.Fatalf("expected JobView status tick to bump snapGen: %d -> %d", jgen0, jm.snapGen)
	}
	if jm.jobViewCache != jcPtr {
		t.Fatal("status tick bumpSnapGen must not destroy jobViewCache")
	}
	_ = jm.renderFrame(jw, jh, true)
	if jcPtr.lookupVer != ver0 {
		t.Fatalf("2s status tick recomputed JobView assoc lookup: lookupVer %d -> %d", ver0, jcPtr.lookupVer)
	}

	// applyUsageMsg updating linked sessions MUST invalidate lookupVer and render the new session.
	newSess := jm.snap.linked.Sessions[0]
	newSess.Session = "sess-brand-new-linked"
	newSess.Subagents = nil
	newSess.CoordJobs = []LinkedCoordJob{{ID: jm.jobViewJob.ID, Host: jm.jobViewJob.Host}}
	var lastScan int64
	jm.applyUsageMsg(tuiUsageMsg{
		seq:    1,
		linked: LinkedUsageReport{Sessions: []LinkedSession{newSess}},
		now:    jm.snap.now + 30,
	}, 1, &lastScan)
	afterUsageFrame := stripANSI(jm.renderFrame(jw, jh, true))
	if jcPtr.lookupVer == ver0 {
		t.Fatal("applyUsageMsg with updated linked sessions must bump lookupVer")
	}
	if !strings.Contains(afterUsageFrame, "sess-brand-new-linked") {
		t.Fatalf("JobView failed to show updated linked session after applyUsageMsg:\n%s", afterUsageFrame)
	}

	// Quota & inbox ticks preserve JobView lookupVer (effectiveLinkedGen stays constant).
	ver1 := jcPtr.lookupVer
	jm.applyQuotaMsg([]AccountQuota{{Name: "claude", Provider: "claude", Status: "ok"}}, jm.snap.now+31)
	jm.applyInboxMsg(tuiInboxMsg{messages: []TuiInboxMessage{{ID: 1, From: "a", To: "b", Text: "hi"}}, now: jm.snap.now + 32})
	_ = jm.renderFrame(jw, jh, true)
	if jcPtr.lookupVer != ver1 {
		t.Fatalf("quota/inbox tick recomputed JobView assoc lookup: lookupVer %d -> %d", ver1, jcPtr.lookupVer)
	}

	// SessionView metric/filter/sort/resize changes invalidate cleanly.
	sm.sessionViewState.Metric = "spend"
	spendFrame := stripANSI(sm.renderFrame(sw, sh, true))
	if !strings.Contains(spendFrame, "spend") {
		t.Fatalf("SessionView did not switch to spend metric:\n%s", spendFrame)
	}
	sm.sessionViewState.Metric = "tokens"
	sm.sessionViewState.FilterMode = "oom"
	oomFrame := stripANSI(sm.renderFrame(sw, sh, true))
	if oomFrame == updFrame {
		t.Fatalf("SessionView FilterMode=oom returned stale frame")
	}
	resizedFrame := stripANSI(sm.renderFrame(sw+20, sh, true))
	if lines := strings.Split(resizedFrame, "\n"); len(lines) == 0 || tuiVisibleWidth(lines[0]) != sw+20 {
		t.Fatalf("SessionView resize did not re-fit width to %d", sw+20)
	}
}

func Test10WHW2_RecentJobsPowerSummary_ImmutabilityAndEquivalence(t *testing.T) {
	m, _, _ := make50kPowerModel(tuiTabOverview)
	// Add mixed currency + active leases (one seen, one unseen priced in EUR, one unseen local unpriced).
	m.snap.jobsPower.ByCurrency = map[string]float64{"$": 2.50}
	origByCur := map[string]float64{"$": 2.50}
	origSeenLen := len(m.snap.jobsPower.SeenJobKeys)
	m.snap.status = map[string]any{
		"bedside": map[string]any{
			"watts":         55.0,
			"price_per_kwh": 0.25,
			"currency":      "$",
		},
		"leases": []any{
			// Already seen in SeenJobKeys -> must be skipped!
			map[string]any{"id": "L000010", "energy_wh": 999.0, "cost_usd": 99.0, "currency": "$"},
			// Unseen active lease with EUR power cost.
			map[string]any{"id": "L999901", "host": "eu-peer", "energy_wh": 50.0, "power_cost_usd": 0.15, "currency": "€"},
			// Unseen local unpriced active lease -> adds to LocalUnpricedWh -> priced via bedside status.
			map[string]any{"id": "L999902", "energy_wh": 80.0},
		},
	}

	wh, costText, ok := m.recentJobsPowerSummary()
	if !ok {
		t.Fatal("expected hasPowerCost=true")
	}
	// TotalWh = 12450.5 + 50.0 + 80.0 = 12580.5 (L000010 skipped!).
	if !near(wh, 12580.5) {
		t.Fatalf("totalWh = %.3f, want 12580.5", wh)
	}
	// LocalUnpricedWh = 120.0 + 80.0 = 200.0 Wh -> 0.2 kWh * $0.25 = $0.05 -> $2.55, plus €0.15.
	wantCost := formatEnergyCost(2.55, "$") + " + " + formatEnergyCost(0.15, "€")
	if costText != wantCost {
		t.Fatalf("costText = %q, want %q", costText, wantCost)
	}

	// Immutability check: m.snap.jobsPower must NEVER be mutated!
	if !reflect.DeepEqual(m.snap.jobsPower.ByCurrency, origByCur) {
		t.Fatalf("m.snap.jobsPower.ByCurrency was mutated: got %+v want %+v", m.snap.jobsPower.ByCurrency, origByCur)
	}
	if len(m.snap.jobsPower.SeenJobKeys) != origSeenLen {
		t.Fatalf("m.snap.jobsPower.SeenJobKeys length changed: %d vs %d", len(m.snap.jobsPower.SeenJobKeys), origSeenLen)
	}

	// Zero-mutation fast path (single currency, no active leases, no local unpriced).
	m.snap.jobsPower.LocalUnpricedWh = 0
	m.snap.status = nil
	wh2, cost2, ok2 := m.recentJobsPowerSummary()
	if !ok2 || !near(wh2, 12450.5) || cost2 != formatEnergyCost(2.50, "$") {
		t.Fatalf("fast path mismatch: wh=%v cost=%q ok=%v", wh2, cost2, ok2)
	}
	if !reflect.DeepEqual(m.snap.jobsPower.ByCurrency, origByCur) {
		t.Fatalf("fast path mutated ByCurrency: %+v", m.snap.jobsPower.ByCurrency)
	}
}

func Test10WHW2_LoadRecentJobs_EquivalenceInvalidationCorruptAndConcurrent(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).Unix()
	root := t.TempDir()
	stateFile := filepath.Join(root, "state.json")
	histFile := filepath.Join(root, "history.jsonl")
	jobsDir := filepath.Join(root, "jobs")
	bedDir := filepath.Join(root, "bedside", "jobs")
	if err := os.MkdirAll(jobsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(bedDir, 0o755); err != nil {
		t.Fatal(err)
	}

	month := time.Unix(now, 0).UTC().Format("2006-01")
	coordPath := filepath.Join(jobsDir, month+".jsonl")
	bedPath := filepath.Join(bedDir, month+".jsonl")

	// Include valid coord-only (OOM + FAIL + PSI), overlapping, explicit-null fields,
	// corrupt/truncated lines, history-only ended job, and bedside-only GPU + sub-cent small-telemetry jobs.
	coordLines := strings.Join([]string{
		`{"v":1,"id":"L100","t":` + strconv.FormatInt(now-600, 10) + `,"as":"wt1","lb":"build","repo":"app","c":4,"m":4294967296,"w":2.0,"r":100.0,"x":0,"ca":2.5,"cp":3.9,"cu":200.1,"cs":20.4,"mu":1073741824}`,
		`{"v":1,"id":"L101","t":` + strconv.FormatInt(now-500, 10) + `,"as":"wt2","lb":"oom-job","repo":"ml","c":8,"m":8589934592,"w":0,"r":60,"x":137,"ok":1,"why":"oom","mu":8589934592}`,
		`{"v":1,"id":"L102","t":` + strconv.FormatInt(now-400, 10) + `,"as":"wt3","lb":"fail-job","repo":"infra","c":2,"m":2147483648,"w":5,"r":30,"x":1,"ps":{"c":[1.5,0.2],"m":[0.4,0.0],"i":[0.8,0.1]}}`,
		`{"v":1,"id":"L106","t":` + strconv.FormatInt(now-350, 10) + `,"as":"wt6","lb":"null-guard","repo":"gpu","c":2,"m":1073741824,"w":0,"r":20,"x":0,"gu":null,"gx":80,"ew":null,"cost":null}`,
		`{corrupt truncated json line without closing brace`,
		``,
	}, "\n") + "\n"
	histLines := strings.Join([]string{
		`{"event":"ended","id":"L103","time":` + strconv.FormatInt(now-300, 10) + `,"agent":"wt-hist","label":"hist-job","repo":"legacy","cores":2,"mem":1073741824,"wait":1,"run":15,"code":0,"energy_wh":0.5,"cost_usd":0.0001,"currency":"$"}`,
		`{"event":"ended","id":"L100","time":` + strconv.FormatInt(now-600, 10) + `,"agent":"dup-ignored","label":"dup","cores":1,"mem":1,"wait":0,"run":1}`,
		`{truncated history line`,
	}, "\n") + "\n"
	bedLines := strings.Join([]string{
		`{"v":1,"lease":"L100","unit":"agent-coord-L100.scope","label":"build","as":"wt1","repo":"/src/app","start":` + strconv.FormatInt(now-700, 10) + `,"end":` + strconv.FormatInt(now-600, 10) + `,"wall":100,"res_cores":4,"res_mem":4294967296,"cpu_user_s":200.1,"cpu_sys_s":20.4,"cores_avg":2.5,"cores_p95":3.6,"cores_max":3.9,"mem_peak":1073741824,"mem_avg":536870912,"io_r":2048,"io_w":4096,"psi_cpu_s":2.3,"psi_mem_s":0.2,"psi_io_s":0.5,"e_cpu_wh":1.2345,"e_gpu_wh":0,"e_wh":1.2345,"cost":0.00046,"currency":"$"}`,
		`{"v":1,"lease":"L104","unit":"agent-coord-L104.scope","label":"gpu-run","as":"wt4","repo":"/src/gpu","start":` + strconv.FormatInt(now-200, 10) + `,"end":` + strconv.FormatInt(now-100, 10) + `,"wall":100,"res_cores":4,"res_mem":4294967296,"cpu_user_s":50.14,"cpu_sys_s":5.16,"cores_avg":1.234,"cores_p95":2.1,"cores_max":3.456,"mem_peak":2147483648,"mem_avg":1073741824,"io_r":100,"io_w":200,"psi_cpu_s":0.55,"psi_mem_s":0.14,"psi_io_s":0.26,"vram_peak":4294967296,"sm_avg":75.24,"gpu_active_s":90,"e_cpu_wh":0.5,"e_gpu_wh":2.5,"e_wh":3.0,"cost":0.00123,"currency":"€"}`,
		`{"v":1,"lease":"L106","unit":"agent-coord-L106.scope","label":"null-guard","as":"wt6","repo":"/src/gpu","start":` + strconv.FormatInt(now-370, 10) + `,"end":` + strconv.FormatInt(now-350, 10) + `,"wall":20,"sm_avg":20,"e_wh":5.0,"cost":0.5,"currency":"$"}`,
		`{"v":1,"lease":"L107","unit":"agent-coord-L107.scope","label":"micro-bedside","as":"wt7","repo":"/src/micro","start":` + strconv.FormatInt(now-90, 10) + `,"end":` + strconv.FormatInt(now-80, 10) + `,"wall":10,"res_cores":1,"res_mem":1048576,"cpu_user_s":0.02,"cpu_sys_s":0.01,"cores_avg":0.002,"cores_max":0.003,"sm_avg":0.02,"e_cpu_wh":0.0001,"e_gpu_wh":0.0001,"e_wh":0.0002,"cost":0.00002,"currency":"$"}`,
		`{corrupt bedside json`,
	}, "\n") + "\n"

	if err := os.WriteFile(coordPath, []byte(coordLines), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(histFile, []byte(histLines), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bedPath, []byte(bedLines), 0o644); err != nil {
		t.Fatal(err)
	}

	origState, origHist := StateFile, HistoryFile
	StateFile = stateFile
	HistoryFile = histFile
	defer func() {
		StateFile = origState
		HistoryFile = origHist
	}()

	// Reference result using the original map[string]any + mergeBedsideJobs pipeline.
	refRecords := loadCoordJobRecords(float64(now - 86400))
	refDS, _ := readBedsideJobs(bedDir, float64(now-86400))
	refMerged, _, _ := mergeBedsideJobs(refRecords, refDS)
	refBedByID := map[string]BedsideJobRecord{}
	for _, r := range refDS.Records {
		if id := r.LeaseID(); id != "" {
			if _, ok := refBedByID[id]; !ok {
				refBedByID[id] = r
			}
		}
	}
	localHost := shortFleetHost(LocalHostLabel())
	var refJobs []TuiJobSummary
	for _, r := range refMerged {
		var bPtr *BedsideJobRecord
		if id := str(r["id"]); id != "" {
			if br, ok := refBedByID[id]; ok {
				cp := br
				bPtr = &cp
			}
		}
		s := jobViewSummaryFromRecord(r, bPtr)
		if s.Host == "" {
			s.Host = localHost
		}
		refJobs = append(refJobs, s)
	}
	refTot := summarizeJobsPowerTotals(refJobs, localHost)

	// Compare cold AND warm cached results against reference.
	gotCold, totCold := LoadRecentJobsForTUIWithTotals(86400, 50, bedDir, now)
	gotWarm, totWarm := LoadRecentJobsForTUIWithTotals(86400, 50, bedDir, now)
	if len(gotCold) != 7 || len(gotWarm) != 7 {
		t.Fatalf("expected 7 jobs, got cold=%d warm=%d", len(gotCold), len(gotWarm))
	}
	if !reflect.DeepEqual(gotCold, gotWarm) || !reflect.DeepEqual(totCold, totWarm) {
		t.Fatalf("cold vs warm mismatch:\ncold=%+v\nwarm=%+v", gotCold, gotWarm)
	}
	// Map by ID and assert exact field equality against reference!
	refByID := map[string]TuiJobSummary{}
	for _, r := range refJobs {
		refByID[r.ID] = r
	}
	for _, g := range gotCold {
		want, ok := refByID[g.ID]
		if !ok {
			t.Fatalf("unexpected job ID %q", g.ID)
		}
		if !reflect.DeepEqual(g, want) {
			t.Fatalf("job %s mismatch:\n got=%+v\nwant=%+v", g.ID, g, want)
		}
	}
	if j106 := func() TuiJobSummary {
		for _, g := range gotCold {
			if g.ID == "L106" {
				return g
			}
		}
		return TuiJobSummary{}
	}(); j106.GPUSMAvg != 80 || j106.EnergyTotalWh != 5.0 || j106.CostUSD != 0.5 {
		t.Fatalf("explicit-null guard L106 mismatch: %+v", j106)
	}
	if j107 := func() TuiJobSummary {
		for _, g := range gotCold {
			if g.ID == "L107" {
				return g
			}
		}
		return TuiJobSummary{}
	}(); !near(j107.CostUSD, 0.00002) || !near(j107.EnergyTotalWh, 0.0002) || !near(j107.GPUSMAvg, 0.02) || !near(j107.CPUUserS, 0.02) {
		t.Fatalf("small-telemetry bedside-only L107 lost precision: %+v", j107)
	}
	if !reflect.DeepEqual(totCold, refTot) {
		t.Fatalf("power totals mismatch:\n got=%+v\nwant=%+v", totCold, refTot)
	}

	// Cache invalidation when coord file grows.
	extraCoord := `{"v":1,"id":"L105","t":` + strconv.FormatInt(now-50, 10) + `,"as":"wt5","lb":"new-job","repo":"app","c":2,"m":1073741824,"w":0,"r":10,"x":0}` + "\n"
	if err := os.WriteFile(coordPath, []byte(coordLines+extraCoord), 0o644); err != nil {
		t.Fatal(err)
	}
	gotAfterAppend, _ := LoadRecentJobsForTUIWithTotals(86400, 50, bedDir, now)
	if len(gotAfterAppend) != 8 || gotAfterAppend[0].ID != "L105" {
		t.Fatalf("cache failed to invalidate after coord file append: got %d jobs, first=%+v", len(gotAfterAppend), gotAfterAppend[0])
	}

	// Top-K min-heap (len > limit*4) matches full sort.SliceStable order including ties.
	var bulkSB strings.Builder
	for i := 0; i < 250; i++ {
		// Deliberate EndTS ties every 5 jobs to exercise tie-breaking by StartTS/ID.
		endTS := now - int64((i/5)*100)
		fmt.Fprintf(&bulkSB, `{"v":1,"id":"LB%03d","t":%d,"as":"wt","lb":"bulk","repo":"app","c":1,"m":1024,"w":0,"r":%d,"x":0}`+"\n",
			i, endTS, 10+(i%7))
	}
	bulkDir := t.TempDir()
	bulkJobsDir := filepath.Join(bulkDir, "jobs")
	if err := os.MkdirAll(bulkJobsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bulkJobsDir, month+".jsonl"), []byte(bulkSB.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	StateFile = filepath.Join(bulkDir, "state.json")
	HistoryFile = filepath.Join(bulkDir, "history.jsonl")
	top50, totAll := LoadRecentJobsForTUIWithTotals(86400, 50, filepath.Join(bulkDir, "no-bedside"), now)
	all250, totFull := LoadRecentJobsForTUIWithTotals(86400, 0, filepath.Join(bulkDir, "no-bedside"), now)
	if len(top50) != 50 || len(all250) != 250 {
		t.Fatalf("unexpected bulk lengths: top50=%d all250=%d", len(top50), len(all250))
	}
	if !reflect.DeepEqual(top50, all250[:50]) {
		t.Fatalf("top-K heap diverged from full sort.SliceStable")
	}
	if !reflect.DeepEqual(totAll, totFull) {
		t.Fatalf("top-K totals diverged from full-window totals")
	}

	// Restore main test StateFile/HistoryFile for concurrent race test.
	StateFile = stateFile
	HistoryFile = histFile

	// Concurrent reads under -race.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				jobs, _ := LoadRecentJobsForTUIWithTotals(86400, 50, bedDir, now)
				if len(jobs) != 8 {
					t.Errorf("concurrent load got %d jobs, want 8", len(jobs))
				}
			}
		}()
	}
	wg.Wait()
}

func Test10WHW2_HistoryFileIndependentCacheAndCutoff(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).Unix()
	root := t.TempDir()
	stateFile := filepath.Join(root, "state.json")
	histFile := filepath.Join(root, "history.jsonl")
	archFile := histFile + ".1.zst"

	archContent := strings.Join([]string{
		fmt.Sprintf(`{"event":"ended","id":"H-OLD","time":%d,"agent":"wt","label":"old","cores":1,"mem":1024,"wait":0,"run":5,"code":0}`, now-3600),
		fmt.Sprintf(`{"event":"ended","id":"H-MID","time":%d,"agent":"wt","label":"mid","cores":1,"mem":1024,"wait":0,"run":5,"code":0}`, now-1800),
	}, "\n") + "\n"
	af, err := os.Create(archFile)
	if err != nil {
		t.Fatal(err)
	}
	zw, err := zstd.NewWriter(af)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zw.Write([]byte(archContent)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := af.Close(); err != nil {
		t.Fatal(err)
	}

	active1 := fmt.Sprintf(`{"event":"ended","id":"H-ACT1","time":%d,"agent":"wt","label":"act1","cores":1,"mem":1024,"wait":0,"run":5,"code":0}`+"\n", now-100)
	if err := os.WriteFile(histFile, []byte(active1), 0o644); err != nil {
		t.Fatal(err)
	}

	setConst(t, &StateFile, stateFile)
	setConst(t, &HistoryFile, histFile)

	var mu sync.Mutex
	parses := map[string]int{}
	setConst(t, &onCoordHistoryFileParsed, func(p string) {
		mu.Lock()
		parses[p]++
		mu.Unlock()
	})

	// 1. Short window (2000s): excludes H-OLD, includes H-MID and H-ACT1.
	got1, _ := LoadRecentJobsForTUIWithTotals(2000, 50, filepath.Join(root, "no-bedside"), now)
	if len(got1) != 2 || got1[0].ID != "H-ACT1" || got1[1].ID != "H-MID" {
		t.Fatalf("short window mismatch: got %+v", got1)
	}
	if parses[archFile] != 1 || parses[histFile] != 1 {
		t.Fatalf("unexpected initial parse counts: %+v", parses)
	}

	// 2. Appending to active history.jsonl MUST NOT re-decompress/re-parse unchanged archive.
	active2 := active1 + fmt.Sprintf(`{"event":"ended","id":"H-ACT2","time":%d,"agent":"wt","label":"act2","cores":1,"mem":1024,"wait":0,"run":5,"code":0}`+"\n", now-50)
	if err := os.WriteFile(histFile, []byte(active2), 0o644); err != nil {
		t.Fatal(err)
	}
	got2, _ := LoadRecentJobsForTUIWithTotals(2000, 50, filepath.Join(root, "no-bedside"), now)
	if len(got2) != 3 || got2[0].ID != "H-ACT2" {
		t.Fatalf("after active append mismatch: got %+v", got2)
	}
	if parses[archFile] != 1 || parses[histFile] != 2 {
		t.Fatalf("active append re-parsed unchanged archive: %+v", parses)
	}

	// 3. Advancing clock (narrower cutoff) hits cache with zero re-parses.
	got3, _ := LoadRecentJobsForTUIWithTotals(2000, 50, filepath.Join(root, "no-bedside"), now+10)
	if len(got3) != 3 || parses[archFile] != 1 || parses[histFile] != 2 {
		t.Fatalf("advancing clock caused unexpected re-parse: len=%d parses=%+v", len(got3), parses)
	}

	// 4. Widening window (7200s) re-parses to include previously cutoff-filtered H-OLD.
	got4, _ := LoadRecentJobsForTUIWithTotals(7200, 50, filepath.Join(root, "no-bedside"), now+10)
	if len(got4) != 4 || got4[3].ID != "H-OLD" {
		t.Fatalf("widened window failed to restore H-OLD: got %+v", got4)
	}
}

func Test10WHW2_WarmQuotaSkipsHistoryAndScannerHandlesLargeAndCorruptLines(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).Unix()
	dir := t.TempDir()
	cachePath := filepath.Join(dir, "quota-cache.json")
	histPath := quotaHistoryPath(dir)

	// 1. Seed a warm cache WITHOUT history file; warm collectQuotas must NOT create/record history!
	qCache := &QuotaCache{
		Accounts: map[string]*AccountQuota{
			"claude": {
				Name:      "claude",
				Provider:  "claude",
				Account:   "dev@example.com",
				Plan:      "max_20x",
				Status:    "ok",
				Source:    "oauth-api",
				FetchedAt: now - 30,
				Windows:   []QuotaWindow{{Name: "5h", Remaining: 80, Used: 20, WindowSec: 18000, ResetsAt: now + 18000}},
			},
		},
	}
	rawCache, _ := json.MarshalIndent(qCache, "", "  ")
	if err := os.WriteFile(cachePath, append(rawCache, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}

	setConst(t, &quotaCachePath, func() string { return cachePath })
	cfg := DefaultElasticConfig()
	cfg.Quota.CacheTTL = 300
	cfg.Quota.Accounts = map[string]*QuotaAccountConfig{"claude": {Provider: "claude"}}

	repWarm := collectQuotas(cfg, "claude", false, false, nil, now)
	if len(repWarm.Accounts) != 1 || repWarm.Accounts[0].Status != "ok" {
		t.Fatalf("warm collectQuotas failed: %+v", repWarm)
	}
	if _, err := os.Stat(histPath); !os.IsNotExist(err) {
		t.Fatalf("warm collectQuotas with !cacheChanged must NOT write quota-history.jsonl (stat err=%v)", err)
	}

	// 2. Refresh (cacheChanged=true) MUST record history ONCE (not twice!).
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "test-tok")
	setConst(t, &quotaRunCmd, func(_ time.Duration, _ []string, _ string, _ ...string) (string, error) {
		return `{"loggedIn":true,"email":"dev@example.com","planTier":"max_20x"}`, nil
	})
	setConst(t, &quotaClaudeProfileAPI, func(string) ([]byte, error) {
		return []byte(`{"account":{"has_claude_max":true},"organization":{"organization_type":"claude_max","subscription_status":"active"}}`), nil
	})
	setConst(t, &quotaClaudeAPI, func(string) ([]byte, error) {
		return []byte(`{"five_hour":{"utilization":30,"resets_at":"2026-12-15T00:00:00Z"}}`), nil
	})
	repFresh := collectQuotas(cfg, "claude", true, false, nil, now)
	if len(repFresh.Accounts) != 1 || len(repFresh.Accounts[0].Windows) != 1 {
		t.Fatalf("refresh collectQuotas failed: %+v", repFresh)
	}
	pts, err := LoadQuotaHistory(dir, QuotaHistoryQuery{Provider: "claude"})
	if err != nil || len(pts) != 1 {
		t.Fatalf("expected exactly 1 recorded history point after refresh, got len=%d err=%v", len(pts), err)
	}

	// 3. Scanner 64 KiB buffer handles >64 KiB lines (up to 1 MiB) and skips corrupt lines.
	bigNote := strings.Repeat("a", 80*1024)
	bigLine := fmt.Sprintf(
		`{"ts":%d,"host":"h1","provider":"claude","name":"claude","account":"%s","window":"5h","remaining":70,"used":30,"status":"ok"}`+"\n"+
			`{corrupt truncated line`+"\n",
		now+60, bigNote)
	f, err := os.OpenFile(histPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(bigLine)
	_ = f.Close()

	pts2, err := LoadQuotaHistory(dir, QuotaHistoryQuery{Provider: "claude"})
	if err != nil || len(pts2) != 2 {
		t.Fatalf("LoadQuotaHistory failed on >64KiB + corrupt line: len=%d err=%v", len(pts2), err)
	}
	if err := PruneQuotaHistory(dir, now+120); err != nil {
		t.Fatalf("PruneQuotaHistory failed on >64KiB + corrupt line: %v", err)
	}
}

func Test10WHW2_QuotaProbes_TimeoutAbortsAndAuthFallsBack(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).Unix()
	const attemptTimeout = 60 * time.Millisecond

	t.Run("OpenRouter transport timeout aborts after 1 credential", func(t *testing.T) {
		setupThreeOpenRouterCreds(t)
		var authsMu sync.Mutex
		seenAuths := map[string]bool{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authsMu.Lock()
			seenAuths[r.Header.Get("Authorization")] = true
			authsMu.Unlock()
			<-r.Context().Done()
		}))
		defer srv.Close()

		savedKey, savedCreds, savedDo := openRouterKeyEndpoint, openRouterCreditsURL, quotaOpenRouterHTTPDo
		openRouterKeyEndpoint = srv.URL + "/api/v1/key"
		openRouterCreditsURL = srv.URL + "/api/v1/credits"
		quotaOpenRouterHTTPDo = func(req *http.Request) (int, []byte, error) {
			ctx, cancel := context.WithTimeout(req.Context(), attemptTimeout)
			defer cancel()
			return defaultOpenRouterHTTPDo(req.Clone(ctx))
		}
		t.Cleanup(func() {
			openRouterKeyEndpoint, openRouterCreditsURL, quotaOpenRouterHTTPDo = savedKey, savedCreds, savedDo
		})

		q := fetchOpenRouterQuota("openrouter", nil, now)
		if q.Error == "" {
			t.Fatalf("expected timeout error, got %+v", q)
		}
		authsMu.Lock()
		nAuths := len(seenAuths)
		authsMu.Unlock()
		if nAuths != 1 {
			t.Fatalf("OpenRouter retried %d credentials on network timeout; want 1", nAuths)
		}
	})

	t.Run("OpenRouter HTTP 401 still falls back to cred #2", func(t *testing.T) {
		setupThreeOpenRouterCreds(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			auth := r.Header.Get("Authorization")
			if strings.Contains(auth, "cred-one") {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			switch r.URL.Path {
			case "/api/v1/key":
				_, _ = w.Write([]byte(`{"data":{"limit":100,"limit_remaining":80,"limit_reset":"daily","usage":20}}`))
			case "/api/v1/credits":
				_, _ = w.Write([]byte(`{"data":{"total_credits":50,"total_usage":10}}`))
			}
		}))
		defer srv.Close()

		savedKey, savedCreds, savedDo := openRouterKeyEndpoint, openRouterCreditsURL, quotaOpenRouterHTTPDo
		openRouterKeyEndpoint = srv.URL + "/api/v1/key"
		openRouterCreditsURL = srv.URL + "/api/v1/credits"
		quotaOpenRouterHTTPDo = defaultOpenRouterHTTPDo
		t.Cleanup(func() {
			openRouterKeyEndpoint, openRouterCreditsURL, quotaOpenRouterHTTPDo = savedKey, savedCreds, savedDo
		})

		q := fetchOpenRouterQuota("openrouter", nil, now)
		if q.Error != "" || q.Status != "ok" {
			t.Fatalf("expected cred #2 fallback success, got %+v", q)
		}
	})

	t.Run("OpenRouter mixed HTTP 403 + transport timeout aborts after 1 credential", func(t *testing.T) {
		setupThreeOpenRouterCreds(t)
		var authsMu sync.Mutex
		seenAuths := map[string]bool{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authsMu.Lock()
			seenAuths[r.Header.Get("Authorization")] = true
			authsMu.Unlock()
			if r.URL.Path == "/api/v1/credits" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			<-r.Context().Done()
		}))
		defer srv.Close()

		savedKey, savedCreds, savedDo := openRouterKeyEndpoint, openRouterCreditsURL, quotaOpenRouterHTTPDo
		openRouterKeyEndpoint = srv.URL + "/api/v1/key"
		openRouterCreditsURL = srv.URL + "/api/v1/credits"
		quotaOpenRouterHTTPDo = func(req *http.Request) (int, []byte, error) {
			ctx, cancel := context.WithTimeout(req.Context(), attemptTimeout)
			defer cancel()
			return defaultOpenRouterHTTPDo(req.Clone(ctx))
		}
		t.Cleanup(func() {
			openRouterKeyEndpoint, openRouterCreditsURL, quotaOpenRouterHTTPDo = savedKey, savedCreds, savedDo
		})

		q := fetchOpenRouterQuota("openrouter", nil, now)
		if q.Error == "" {
			t.Fatalf("expected timeout error on mixed 403+timeout, got %+v", q)
		}
		authsMu.Lock()
		nAuths := len(seenAuths)
		authsMu.Unlock()
		if nAuths != 1 {
			t.Fatalf("OpenRouter retried %d credentials on mixed 403+timeout; want 1", nAuths)
		}
	})

	t.Run("OpenCodeGo transport timeout aborts after 1 credential", func(t *testing.T) {
		dbPath := setupThreeOpenCodeGoCreds(t)
		setConst(t, &sqlite3RunFn, func(gotDB, sql string) ([]byte, error) {
			if gotDB == dbPath && strings.Contains(sql, "'opencode-go'") {
				return []byte(`{"type":"key","key":"oc-cred-1"}` + "\x1e"), nil
			}
			return nil, nil
		})
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			<-r.Context().Done()
		}))
		defer srv.Close()

		savedKey, savedOAuth, savedDo := openCodeGoKeyEndpoint, openCodeGoOAuthEndpoint, quotaOpenCodeGoHTTPDo
		openCodeGoKeyEndpoint = srv.URL + "/inference/go/v1/usage"
		openCodeGoOAuthEndpoint = srv.URL + "/zen/go/v1/usage"
		quotaOpenCodeGoHTTPDo = func(req *http.Request) (int, []byte, error) {
			ctx, cancel := context.WithTimeout(req.Context(), attemptTimeout)
			defer cancel()
			return defaultOpenCodeGoHTTPDo(req.Clone(ctx))
		}
		t.Cleanup(func() {
			openCodeGoKeyEndpoint, openCodeGoOAuthEndpoint, quotaOpenCodeGoHTTPDo = savedKey, savedOAuth, savedDo
		})

		q := fetchOpenCodeGoQuota("opencode-go", nil, now)
		if q.Error == "" {
			t.Fatalf("expected timeout error, got %+v", q)
		}
		if got := attempts.Load(); got != 1 {
			t.Fatalf("OpenCodeGo attempted %d credentials on network timeout; want 1", got)
		}
	})

	t.Run("OpenCodeGo HTTP 401 and 403 still fall back to cred #2", func(t *testing.T) {
		dbPath := setupThreeOpenCodeGoCreds(t)
		setConst(t, &sqlite3RunFn, func(gotDB, sql string) ([]byte, error) {
			if gotDB == dbPath && strings.Contains(sql, "'opencode-go'") {
				return []byte(`{"type":"key","key":"oc-cred-1"}` + "\x1e"), nil
			}
			return nil, nil
		})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Header.Get("Authorization") {
			case "Bearer oc-cred-1":
				w.WriteHeader(http.StatusUnauthorized)
			case "Bearer oc-cred-2":
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"type":"EntitlementError"}}`))
			default:
				_, _ = w.Write([]byte(`{"usage":{"rolling":{"status":"ok","percent":15,"resetsAt":"2026-12-17T17:00:00Z"}}}`))
			}
		}))
		defer srv.Close()

		savedKey, savedOAuth, savedDo := openCodeGoKeyEndpoint, openCodeGoOAuthEndpoint, quotaOpenCodeGoHTTPDo
		openCodeGoKeyEndpoint = srv.URL + "/inference/go/v1/usage"
		openCodeGoOAuthEndpoint = srv.URL + "/zen/go/v1/usage"
		quotaOpenCodeGoHTTPDo = defaultOpenCodeGoHTTPDo
		t.Cleanup(func() {
			openCodeGoKeyEndpoint, openCodeGoOAuthEndpoint, quotaOpenCodeGoHTTPDo = savedKey, savedOAuth, savedDo
		})

		q := fetchOpenCodeGoQuota("opencode-go", nil, now)
		if q.Error != "" || q.Status != "ok" || len(q.Windows) != 1 {
			t.Fatalf("expected cred #3 fallback success after 401+403, got %+v", q)
		}
	})

	t.Run("Claude concurrent auth status + OAuth preserves precedence and skips usage on transport timeout", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("HOME", dir)
		t.Setenv("USERPROFILE", dir)
		t.Setenv("CLAUDE_CONFIG_DIR", "")
		t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "test-tok")

		// A. Overlaps auth status (60ms) with /profile (25ms) + /usage (25ms) -> < 100ms total.
		setConst(t, &quotaRunCmd, func(_ time.Duration, _ []string, _ string, _ ...string) (string, error) {
			time.Sleep(60 * time.Millisecond)
			return `{"loggedIn":true,"email":"a@b.com","planTier":"max_20x"}`, nil
		})
		setConst(t, &quotaClaudeProfileAPI, func(string) ([]byte, error) {
			time.Sleep(25 * time.Millisecond)
			return []byte(`{"account":{"has_claude_max":true},"organization":{"organization_type":"claude_max","subscription_status":"active"}}`), nil
		})
		setConst(t, &quotaClaudeAPI, func(string) ([]byte, error) {
			time.Sleep(25 * time.Millisecond)
			return []byte(`{"five_hour":{"utilization":20,"resets_at":"2026-12-15T00:00:00Z"}}`), nil
		})
		start := time.Now()
		q := fetchClaudeQuota("claude", nil, now)
		elapsed := time.Since(start)
		if q.Status != "ok" || q.Plan != "max_20x" || q.Account != "a@b.com" || len(q.Windows) != 1 {
			t.Fatalf("unexpected concurrent Claude result: %+v", q)
		}
		if elapsed > 100*time.Millisecond {
			t.Fatalf("Claude auth status and OAuth did not run concurrently: elapsed=%v", elapsed)
		}

		// B. loggedIn:false still wins over OAuth token.
		setConst(t, &quotaRunCmd, func(_ time.Duration, _ []string, _ string, _ ...string) (string, error) {
			return `{"loggedIn":false}`, nil
		})
		qLoggedOut := fetchClaudeQuota("claude", nil, now)
		if qLoggedOut.Error != "claude not logged in" {
			t.Fatalf("expected 'claude not logged in', got %+v", qLoggedOut)
		}

		// C. Transport timeout on /profile aborts without hanging on /usage.
		setConst(t, &quotaRunCmd, func(_ time.Duration, _ []string, _ string, _ ...string) (string, error) {
			return `{"loggedIn":true,"email":"a@b.com","planTier":"max_20x"}`, nil
		})
		setConst(t, &quotaClaudeProfileAPI, func(string) ([]byte, error) {
			return nil, context.DeadlineExceeded
		})
		var usageCalls atomic.Int32
		setConst(t, &quotaClaudeAPI, func(string) ([]byte, error) {
			usageCalls.Add(1)
			return nil, errors.New("should not be called after transport timeout")
		})
		qTimeout := fetchClaudeQuota("claude", nil, now)
		if usageCalls.Load() != 0 {
			t.Fatalf("expected 0 /usage calls after /profile transport timeout, got %d", usageCalls.Load())
		}
		if !strings.Contains(qTimeout.Note, "OAuth failed") {
			t.Fatalf("expected OAuth failed note after timeout, got %+v", qTimeout)
		}

		// D. loggedIn:false cancels in-flight /profile HTTP probe immediately and skips /usage.
		profEntered := make(chan struct{}, 1)
		profCanceled := make(chan struct{}, 1)
		var usageHTTPCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/profile" {
				select {
				case profEntered <- struct{}{}:
				default:
				}
				<-r.Context().Done()
				select {
				case profCanceled <- struct{}{}:
				default:
				}
				return
			}
			usageHTTPCount.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		savedProfURL, savedCedarURL, savedPlainURL := claudeOAuthProfileEndpoint, claudeOAuthUsageCedarEndpoint, claudeOAuthUsageEndpoint
		claudeOAuthProfileEndpoint = srv.URL + "/profile"
		claudeOAuthUsageCedarEndpoint = srv.URL + "/usage?cedar_ember=1"
		claudeOAuthUsageEndpoint = srv.URL + "/usage"
		t.Cleanup(func() {
			claudeOAuthProfileEndpoint = savedProfURL
			claudeOAuthUsageCedarEndpoint = savedCedarURL
			claudeOAuthUsageEndpoint = savedPlainURL
		})
		setConst(t, &quotaRunCmd, func(_ time.Duration, _ []string, _ string, _ ...string) (string, error) {
			select {
			case <-profEntered:
			case <-time.After(500 * time.Millisecond):
			}
			return `{"loggedIn":false}`, nil
		})
		// Restore default HTTP helpers to test real context cancellation.
		setConst(t, &quotaClaudeProfileAPI, fetchClaudeOAuthProfile)
		setConst(t, &quotaClaudeAPI, fetchClaudeOAuthUsage)

		cancelStart := time.Now()
		qCanceled := fetchClaudeQuota("claude", nil, now)
		cancelElapsed := time.Since(cancelStart)
		if qCanceled.Error != "claude not logged in" {
			t.Fatalf("expected 'claude not logged in', got %+v", qCanceled)
		}
		if cancelElapsed > 500*time.Millisecond {
			t.Fatalf("fetchClaudeQuota waited %v instead of returning immediately on loggedIn:false", cancelElapsed)
		}
		select {
		case <-profCanceled:
		case <-time.After(500 * time.Millisecond):
			t.Fatal("expected in-flight /profile HTTP request to be canceled on loggedIn:false")
		}
		if usageHTTPCount.Load() != 0 {
			t.Fatalf("expected 0 /usage calls after loggedIn:false, got %d", usageHTTPCount.Load())
		}
	})
}
