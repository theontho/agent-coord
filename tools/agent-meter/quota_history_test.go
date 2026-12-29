package meter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func setTestHomeDir(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
}

func TestQuotaHistoryRecordDedupAndSecrets(t *testing.T) {
	tmp := t.TempDir()
	setTestHomeDir(t, tmp)

	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC).Unix()
	resetAt := base + 7*86400

	mkAgy := func(ts int64, rem float64, rst int64, status, src, errMsg string) AccountQuota {
		return AccountQuota{
			Name:      "agy",
			Provider:  "agy",
			Account:   "user@example.com",
			Plan:      "pro",
			Status:    status,
			Source:    src,
			FetchedAt: ts,
			Error:     errMsg,
			Windows: []QuotaWindow{
				{Name: "weekly", Group: "Gemini Models", Remaining: rem, Used: 100 - rem, ResetsAt: rst},
			},
		}
	}

	// 1. Initial sample recorded.
	n, err := RecordQuotaHistory(tmp, []AccountQuota{mkAgy(base, 80.0, resetAt, "ok", "live", "")}, "mac-dev", base)
	if err != nil || n != 1 {
		t.Fatalf("initial RecordQuotaHistory = (%d, %v), want (1, nil)", n, err)
	}

	// 2. Identical sample 5m later (< 15m heartbeat) is deduplicated (skipped).
	n, err = RecordQuotaHistory(tmp, []AccountQuota{mkAgy(base+300, 80.04, resetAt+30, "ok", "live", "")}, "mac-dev", base+300)
	if err != nil || n != 0 {
		t.Fatalf("unchanged <15m RecordQuotaHistory = (%d, %v), want (0, nil)", n, err)
	}

	// 3. Peer-borrowed boomerang duplicate within 60s of direct sample is skipped even with delta.
	n, err = RecordQuotaHistory(tmp, []AccountQuota{mkAgy(base+30, 79.0, resetAt, "ok", "live@peer-mac", "")}, "lin-box", base+30)
	if err != nil || n != 0 {
		t.Fatalf("peer-borrowed boomerang within 60s = (%d, %v), want (0, nil)", n, err)
	}

	// 4. >= 0.1% remaining change is recorded.
	n, err = RecordQuotaHistory(tmp, []AccountQuota{mkAgy(base+360, 79.8, resetAt, "ok", "live", "")}, "mac-dev", base+360)
	if err != nil || n != 1 {
		t.Fatalf("delta >= 0.1 RecordQuotaHistory = (%d, %v), want (1, nil)", n, err)
	}

	// 5. ResetsAt change > 120s is recorded even with same RemainingPct.
	n, err = RecordQuotaHistory(tmp, []AccountQuota{mkAgy(base+420, 79.8, resetAt+600, "ok", "live", "")}, "mac-dev", base+420)
	if err != nil || n != 1 {
		t.Fatalf("reset shift >120s RecordQuotaHistory = (%d, %v), want (1, nil)", n, err)
	}

	// 6. Status change is recorded even with same RemainingPct and ResetsAt.
	n, err = RecordQuotaHistory(tmp, []AccountQuota{mkAgy(base+480, 79.8, resetAt+600, "low", "live", "")}, "mac-dev", base+480)
	if err != nil || n != 1 {
		t.Fatalf("status change RecordQuotaHistory = (%d, %v), want (1, nil)", n, err)
	}

	// 7. 15m heartbeat (>= 900s) with identical values IS recorded.
	n, err = RecordQuotaHistory(tmp, []AccountQuota{mkAgy(base+480+900, 79.8, resetAt+600, "low", "live", "")}, "mac-dev", base+480+900)
	if err != nil || n != 1 {
		t.Fatalf("15m heartbeat RecordQuotaHistory = (%d, %v), want (1, nil)", n, err)
	}

	// 8. Error / unavailable accounts are skipped, and secret-like strings are never persisted,
	// while ordinary strings containing "eyj" (e.g. heyjoe@example.com, greyjoy) ARE preserved.
	badAccts := []AccountQuota{
		{Name: "claude", Provider: "claude", Status: "unavailable", Error: "Bearer sk-secret-12345 failed", FetchedAt: base + 1500},
		{
			Name: "codex", Provider: "codex", Account: "sk-ant-secret-token", Plan: "pro",
			Status: "ok", Source: "Bearer ghp_supersecret", FetchedAt: base + 1500,
			Error: "Authorization: Bearer tok_leak",
			Windows: []QuotaWindow{
				{Name: "5h", Remaining: 91.0, Used: 9.0, ResetsAt: base + 18000},
			},
		},
		{
			Name: "gemini", Provider: "gemini", Account: "heyjoe@example.com", Plan: "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjMifQ.sig",
			Host: "greyjoy", Status: "ok", Source: "live", FetchedAt: base + 1500,
			Windows: []QuotaWindow{
				{Name: "daily", Remaining: 84.0, Used: 16.0, ResetsAt: base + 86400},
			},
		},
	}
	n, err = RecordQuotaHistory(tmp, badAccts, "mac-dev", base+1500)
	if err != nil || n != 2 {
		t.Fatalf("secret-sanitized RecordQuotaHistory = (%d, %v), want (2, nil)", n, err)
	}

	rawBytes, err := os.ReadFile(quotaHistoryPath(tmp))
	if err != nil {
		t.Fatalf("read quota-history.jsonl: %v", err)
	}
	raw := string(rawBytes)
	for _, secret := range []string{"sk-secret", "sk-ant-secret", "ghp_supersecret", "Bearer", "tok_leak", "eyJhbGci"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("quota-history.jsonl leaked secret %q:\n%s", secret, raw)
		}
	}
	for _, benign := range []string{"heyjoe@example.com", "greyjoy"} {
		if !strings.Contains(raw, benign) {
			t.Fatalf("quota-history.jsonl over-redacted benign %q:\n%s", benign, raw)
		}
	}

	pts, err := LoadQuotaHistory(tmp, QuotaHistoryQuery{Provider: "agy", Window: "Gemini Models/weekly"})
	if err != nil {
		t.Fatalf("LoadQuotaHistory: %v", err)
	}
	if len(pts) != 5 {
		t.Fatalf("expected 5 deduplicated agy points, got %d: %+v", len(pts), pts)
	}
}

func TestQuotaHistoryPruneAndRotation(t *testing.T) {
	tmp := t.TempDir()
	setTestHomeDir(t, tmp)

	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC).Unix()
	oldTS := now - (95 * 86400) // > 90d old
	recentTS := now - 3600

	// Seed an old entry directly, then record a fresh entry so auto-prune fires.
	oldPt := QuotaHistoryPoint{
		TS: oldTS, Host: "mac", Provider: "agy", Name: "agy", Window: "Gemini Models/weekly",
		RemainingPct: 50, UsedPct: 50, Source: "live", Status: "ok",
	}
	enc, _ := json.Marshal(oldPt)
	if err := os.WriteFile(quotaHistoryPath(tmp), append(enc, '\n'), 0o600); err != nil {
		t.Fatalf("write seed history: %v", err)
	}

	n, err := RecordQuotaHistory(tmp, []AccountQuota{{
		Name: "agy", Provider: "agy", Status: "ok", Source: "live", FetchedAt: recentTS,
		Windows: []QuotaWindow{{Name: "weekly", Group: "Gemini Models", Remaining: 72, Used: 28, ResetsAt: now + 86400}},
	}}, "mac", now)
	if err != nil || n != 1 {
		t.Fatalf("RecordQuotaHistory with auto-prune = (%d, %v)", n, err)
	}

	pts, err := LoadQuotaHistory(tmp, QuotaHistoryQuery{})
	if err != nil {
		t.Fatalf("LoadQuotaHistory: %v", err)
	}
	if len(pts) != 1 || pts[0].TS != recentTS {
		t.Fatalf("expected 95d-old entry auto-pruned leaving only recentTS, got %+v", pts)
	}

	// Test size-cap rotation using pruneQuotaHistoryLocked with a tight byte cap.
	path := quotaHistoryPath(tmp)
	var lines bytes.Buffer
	for i := 0; i < 40; i++ {
		p := QuotaHistoryPoint{
			TS: recentTS + int64(i*60), Host: "mac", Provider: "agy", Name: "agy",
			Window: "Gemini Models/weekly", RemainingPct: float64(100 - i), UsedPct: float64(i),
			Source: "live", Status: "ok",
		}
		b, _ := json.Marshal(p)
		lines.Write(b)
		lines.WriteByte('\n')
	}
	if err := os.WriteFile(path, lines.Bytes(), 0o600); err != nil {
		t.Fatalf("write bulk history: %v", err)
	}

	quotaHistoryMu.Lock()
	err = pruneQuotaHistoryLocked(path, now, quotaHistoryRetentionSec, 1200)
	quotaHistoryMu.Unlock()
	if err != nil {
		t.Fatalf("pruneQuotaHistoryLocked: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat pruned file: %v", err)
	}
	if info.Size() > 1200 {
		t.Fatalf("pruned file size = %d, want <= 1200", info.Size())
	}
	kept, err := LoadQuotaHistory(tmp, QuotaHistoryQuery{})
	if err != nil {
		t.Fatalf("LoadQuotaHistory after size cap: %v", err)
	}
	if len(kept) == 0 || kept[len(kept)-1].TS != recentTS+39*60 {
		t.Fatalf("expected newest entry preserved after size-cap rotation, got %+v", kept)
	}
}

func TestDetectQuotaEventsAgyCurves(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC).Unix()
	week1Reset := base + 7*86400
	week2Reset := week1Reset + 7*86400

	mk := func(dtSec int64, rem float64, rst int64) QuotaHistoryPoint {
		return QuotaHistoryPoint{
			TS: base + dtSec, Host: "mac-pro", Provider: "agy", Name: "agy",
			Window: "Gemini Models/weekly", RemainingPct: rem, UsedPct: 100 - rem,
			ResetsAt: rst, Source: "live", Status: "ok",
		}
	}

	pts := []QuotaHistoryPoint{
		mk(0, 100.0, week1Reset),
		mk(3600, 91.0, week1Reset),                 // steady burn (-9% in 60m -> no spike)
		mk(7200, 82.0, week1Reset),                 // steady burn (-9% in 60m -> no spike)
		mk(7800, 66.0, week1Reset),                 // sharp drop: -16% in 10m -> spike!
		mk(10800, 50.0, week1Reset),                // steady burn (-16% in 50m -> no spike)
		mk(11700, 74.0, week1Reset),                // mid-cycle +24% chunk back (same ResetsAt!) -> rebound, NOT reset!
		mk(14400, 12.0, week1Reset),                // steady burn (-62% in 45m -> no spike)
		mk(15000, 0.0, week1Reset),                 // hits 0% -> exhausted!
		mk(7*86400+300, 100.0, week2Reset),         // scheduled weekly reset (ResetsAt +7d) -> reset, NOT rebound!
		mk(7*86400+7200, 88.0, week2Reset),         // normal burn
		mk(14*86400+120, 99.5, week2Reset+7*86400), // second reset
	}
	// Also test crossing PrevResetsAt even if cur.ResetsAt was omitted/unchanged.
	pts = append(pts,
		QuotaHistoryPoint{
			TS: base + 14*86400 + 3600, Host: "mac-pro", Provider: "claude", Name: "claude",
			Window: "5h", RemainingPct: 40.0, UsedPct: 60.0,
			ResetsAt: base + 14*86400 + 5400, Source: "oauth-api", Status: "ok",
		},
		QuotaHistoryPoint{
			TS: base + 14*86400 + 5500, Host: "mac-pro", Provider: "claude", Name: "claude",
			Window: "5h", RemainingPct: 100.0, UsedPct: 0.0,
			ResetsAt: base + 14*86400 + 5400, Source: "oauth-api", Status: "ok",
		},
	)

	evs := DetectQuotaEvents(pts)
	if len(evs) != 6 {
		t.Fatalf("expected 6 events (spike, rebound, exhausted, reset, reset, claude crossed reset), got %d: %+v", len(evs), evs)
	}
	wantKinds := []string{"spike", "rebound", "exhausted", "reset", "reset", "reset"}
	for i, want := range wantKinds {
		if evs[i].Kind != want {
			t.Errorf("event[%d].Kind = %q, want %q (event=%+v)", i, evs[i].Kind, want, evs[i])
		}
	}
	if evs[1].DeltaPct != 24.0 || !strings.Contains(evs[1].Summary, "▲ +24.0% chunk back") {
		t.Fatalf("rebound event mismatch: %+v", evs[1])
	}
	if !strings.Contains(evs[0].Summary, "▼ -16.0% drop") {
		t.Fatalf("spike event summary mismatch: %+v", evs[0])
	}
	if !strings.Contains(evs[2].Summary, "✕ hit 0%") {
		t.Fatalf("exhausted event summary mismatch: %+v", evs[2])
	}
	if !strings.Contains(evs[3].Summary, "↺ reset") {
		t.Fatalf("reset event summary mismatch: %+v", evs[3])
	}

	// Regression: normal burn near 95-99.5% (98% -> 96%) with small +180s ResetsAt
	// jitter must NOT trigger a false-positive reset event.
	jitterPts := []QuotaHistoryPoint{
		{TS: base, Host: "mac-pro", Provider: "agy", Name: "agy", Window: "Gemini Models/weekly", RemainingPct: 98.0, UsedPct: 2.0, ResetsAt: week1Reset, Source: "live", Status: "ok"},
		{TS: base + 600, Host: "mac-pro", Provider: "agy", Name: "agy", Window: "Gemini Models/weekly", RemainingPct: 96.0, UsedPct: 4.0, ResetsAt: week1Reset + 180, Source: "live", Status: "ok"},
	}
	if jitterEvs := DetectQuotaEvents(jitterPts); len(jitterEvs) != 0 {
		t.Fatalf("98%% -> 96%% burn with +180s ResetsAt jitter emitted false-positive events: %+v", jitterEvs)
	}
}

func TestQuotaHistoryFleetMergeAndFallback(t *testing.T) {
	tmp := t.TempDir()
	setTestHomeDir(t, tmp)

	base := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC).Unix()
	// Local has a peer-borrowed sample at minute bucket base/60 and a direct sample later.
	localPts := []QuotaHistoryPoint{
		{TS: base + 5, Host: "lin-box", Provider: "agy", Name: "agy", Window: "Gemini Models/weekly", RemainingPct: 60.0, Source: "live@mac-pro", Status: "ok"},
		{TS: base + 600, Host: "lin-box", Provider: "agy", Name: "agy", Window: "Gemini Models/weekly", RemainingPct: 52.0, Source: "live", Status: "ok"},
	}
	// Remote mac-pro has the direct sample in the same minute bucket + a rebound later.
	remotePts := []QuotaHistoryPoint{
		{TS: base + 10, Host: "mac-pro", Provider: "agy", Name: "agy", Window: "Gemini Models/weekly", RemainingPct: 60.0, Source: "live", Status: "ok"},
		{TS: base + 1200, Host: "mac-pro", Provider: "agy", Name: "agy", Window: "Gemini Models/weekly", RemainingPct: 78.0, Source: "live", Status: "ok"},
	}
	merged := MergeQuotaHistoryPoints(localPts, remotePts)
	if len(merged) != 3 {
		t.Fatalf("expected 3 deduplicated merged points, got %d: %+v", len(merged), merged)
	}
	// Minute bucket base/60 MUST prefer direct non-@peer sample from mac-pro!
	if merged[0].Source != "live" || merged[0].Host != "mac-pro" {
		t.Fatalf("expected direct sample preferred over @peer, got %+v", merged[0])
	}

	// Test FetchFleetQuotaHistory with one modern peer and one older peer returning error.
	if _, err := RecordQuotaHistory(tmp, []AccountQuota{{
		Name: "agy", Provider: "agy", Status: "ok", Source: "live", FetchedAt: base + 600,
		Windows: []QuotaWindow{{Name: "weekly", Group: "Gemini Models", Remaining: 52.0, Used: 48.0, ResetsAt: base + 86400}},
	}}, "lin-box", base+600); err != nil {
		t.Fatalf("RecordQuotaHistory: %v", err)
	}

	savedSSH := fleetSSHRunFn
	t.Cleanup(func() { fleetSSHRunFn = savedSSH })
	fleetSSHRunFn = func(_ context.Context, host string, _ ...string) ([]byte, error) {
		if host == "old-peer" {
			return []byte("unknown flag --history"), errors.New("exit status 2")
		}
		rep := BuildQuotaHistoryReport(remotePts, base-3600, "7d", base+1500)
		return json.Marshal(rep)
	}

	got, err := FetchFleetQuotaHistory(context.Background(), nil, "mac-pro,old-peer,local", tmp, QuotaHistoryQuery{Provider: "agy", SinceTS: base - 3600}, "7d", true)
	if err != nil {
		t.Fatalf("FetchFleetQuotaHistory: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("expected 3 fleet merged points with graceful old-peer fallback, got %d: %+v", len(got), got)
	}

	// Test passive daemon recorder records from local quota-cache.json without live probes.
	tmpDaemon := t.TempDir()
	cachePath := filepath.Join(tmpDaemon, "quota-cache.json")
	cData, _ := json.Marshal(&QuotaCache{Accounts: map[string]*AccountQuota{
		"agy": {
			Name: "agy", Provider: "agy", Status: "ok", Source: "live", FetchedAt: base + 1800,
			Windows: []QuotaWindow{{Name: "weekly", Group: "Gemini Models", Remaining: 45.0, Used: 55.0, ResetsAt: base + 86400}},
		},
	}})
	if err := os.WriteFile(cachePath, cData, 0o600); err != nil {
		t.Fatalf("write daemon cache: %v", err)
	}
	rec := daemonRecordQuotaHistoryPass(tmpDaemon, nil, base+1800)
	if rec != 1 {
		t.Fatalf("daemonRecordQuotaHistoryPass = %d, want 1", rec)
	}
	// Repeating immediately is deduplicated (0 new records).
	if rec2 := daemonRecordQuotaHistoryPass(tmpDaemon, nil, base+1860); rec2 != 0 {
		t.Fatalf("second daemonRecordQuotaHistoryPass = %d, want 0", rec2)
	}
}

func TestQuotaHistoryCLIFlagsAndJSON(t *testing.T) {
	tmp := t.TempDir()
	setTestHomeDir(t, tmp)

	savedCache := quotaCachePath
	savedNow := nowFn
	savedOut := stdout
	t.Cleanup(func() {
		quotaCachePath = savedCache
		nowFn = savedNow
		stdout = savedOut
	})

	base := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC).Unix()
	nowFn = func() float64 { return float64(base + 7200) }
	quotaCachePath = func() string { return filepath.Join(tmp, "quota-cache.json") }

	resetAt := base + 5*86400
	samples := []struct {
		dt  int64
		rem float64
		rst int64
	}{
		{0, 62.0, resetAt},
		{1800, 38.0, resetAt},
		{3600, 62.5, resetAt}, // +24.5% chunk back (rebound!)
	}
	for _, s := range samples {
		_, err := RecordQuotaHistory(tmp, []AccountQuota{{
			Name: "agy", Provider: "agy", Account: "dev@example.com", Plan: "pro",
			Status: "ok", Source: "live", FetchedAt: base + s.dt,
			Windows: []QuotaWindow{{Name: "weekly", Group: "Gemini Models", Remaining: s.rem, Used: 100 - s.rem, ResetsAt: s.rst}},
		}}, "mac-dev", base+s.dt)
		if err != nil {
			t.Fatalf("RecordQuotaHistory: %v", err)
		}
	}

	// 1. JSON mode: agent-coord quota --history --events --provider agy --since 7d --json
	var buf bytes.Buffer
	stdout = &buf
	a, err := parseArgs([]string{"quota", "--history", "--events", "--provider", "agy", "--since", "7d", "--json"})
	if err != nil {
		t.Fatalf("parseArgs quota --history --events --json: %v", err)
	}
	if err := cmdQuota(a); err != nil {
		t.Fatalf("cmdQuota history json: %v", err)
	}
	var rep QuotaHistoryReport
	if err := json.Unmarshal(buf.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal QuotaHistoryReport: %v\nraw=%s", err, buf.String())
	}
	if rep.PointCount != 3 || rep.EventCount != 1 || len(rep.Events) != 1 || rep.Events[0].Kind != "rebound" {
		t.Fatalf("unexpected CLI JSON report: %+v", rep)
	}
	if rep.SinceLabel != "7d" {
		t.Fatalf("expected since_label=7d, got %q", rep.SinceLabel)
	}

	// 2. Human-readable --history and --events outputs.
	buf.Reset()
	aTxt, err := parseArgs([]string{"quota", "--history", "--provider", "agy"})
	if err != nil {
		t.Fatalf("parseArgs quota --history: %v", err)
	}
	if err := cmdQuota(aTxt); err != nil {
		t.Fatalf("cmdQuota history text: %v", err)
	}
	if !strings.Contains(buf.String(), "Gemini Models/weekly") || !strings.Contains(buf.String(), "▲1 rebound") {
		t.Fatalf("unexpected --history text output:\n%s", buf.String())
	}

	buf.Reset()
	aEv, err := parseArgs([]string{"quota", "--history", "--events", "--provider", "agy"})
	if err != nil {
		t.Fatalf("parseArgs quota --history --events: %v", err)
	}
	if err := cmdQuota(aEv); err != nil {
		t.Fatalf("cmdQuota events text: %v", err)
	}
	if !strings.Contains(buf.String(), "rebound") || !strings.Contains(buf.String(), "chunk back") {
		t.Fatalf("unexpected --events text output:\n%s", buf.String())
	}

	// 3. Existing agent-coord quota --cached --json remains 100% backwards-compatible.
	buf.Reset()
	aCached, err := parseArgs([]string{"quota", "--cached", "--provider", "agy", "--json"})
	if err != nil {
		t.Fatalf("parseArgs quota --cached --json: %v", err)
	}
	if err := cmdQuota(aCached); err != nil {
		t.Fatalf("cmdQuota cached json: %v", err)
	}
	var qRep QuotaReport
	if err := json.Unmarshal(buf.Bytes(), &qRep); err != nil {
		t.Fatalf("existing QuotaReport JSON broken: %v\nraw=%s", err, buf.String())
	}
	if len(qRep.Accounts) == 0 || qRep.Accounts[0].Provider != "agy" {
		t.Fatalf("unexpected cached QuotaReport: %+v", qRep)
	}
}

func TestTuiQuotaDetailsBrailleGraphEventsScrubPrivacyAndBorders(t *testing.T) {
	tmp := t.TempDir()
	setTestHomeDir(t, tmp)

	base := time.Date(2026, 12, 14, 6, 0, 0, 0, time.UTC).Unix()
	now := base + 12*3600
	resetAt := base + 5*86400

	// Build a realistic agy history with a burn spike, mid-cycle +18.4% rebound, and reset.
	pts := []QuotaHistoryPoint{
		{TS: base, Host: "secret-macbook-pro", Provider: "agy", Name: "agy", Account: "alice@corp-secret.com", Window: "Gemini Models/weekly", RemainingPct: 85.0, UsedPct: 15.0, ResetsAt: resetAt, Source: "live", Status: "ok"},
		{TS: base + 3600, Host: "secret-macbook-pro", Provider: "agy", Name: "agy", Account: "alice@corp-secret.com", Window: "Gemini Models/weekly", RemainingPct: 72.0, UsedPct: 28.0, ResetsAt: resetAt, Source: "live", Status: "ok"},
		{TS: base + 4200, Host: "secret-macbook-pro", Provider: "agy", Name: "agy", Account: "alice@corp-secret.com", Window: "Gemini Models/weekly", RemainingPct: 55.0, UsedPct: 45.0, ResetsAt: resetAt, Source: "live", Status: "ok"},            // spike -17% in 10m
		{TS: base + 14400, Host: "secret-macbook-pro", Provider: "agy", Name: "agy", Account: "alice@corp-secret.com", Window: "Gemini Models/weekly", RemainingPct: 31.2, UsedPct: 68.8, ResetsAt: resetAt, Source: "live", Status: "ok"},           // steady burn
		{TS: base + 18000, Host: "secret-macbook-pro", Provider: "agy", Name: "agy", Account: "alice@corp-secret.com", Window: "Gemini Models/weekly", RemainingPct: 49.6, UsedPct: 50.4, ResetsAt: resetAt, Source: "live", Status: "ok"},           // rebound +18.4% chunk back!
		{TS: base + 36000, Host: "secret-macbook-pro", Provider: "agy", Name: "agy", Account: "alice@corp-secret.com", Window: "Gemini Models/weekly", RemainingPct: 100.0, UsedPct: 0.0, ResetsAt: resetAt + 7*86400, Source: "live", Status: "ok"}, // reset!
		{TS: now, Host: "secret-macbook-pro", Provider: "agy", Name: "agy", Account: "alice@corp-secret.com", Window: "Gemini Models/weekly", RemainingPct: 88.0, UsedPct: 12.0, ResetsAt: resetAt + 7*86400, Source: "live", Status: "ok"},
	}
	evs := DetectQuotaEvents(pts)
	if len(evs) != 3 {
		t.Fatalf("expected 3 events (spike, rebound, reset), got %d: %+v", len(evs), evs)
	}

	makeModel := func() *tuiModel {
		m := &tuiModel{
			tab:               tuiTabQuotas,
			winIdx:            1, // 7d
			trendDayIdx:       -1,
			trendHoverCol:     -1,
			quotaHistScrubCol: -1,
			mouseEnabled:      true,
			snap: tuiSnapshot{
				now:          now,
				host:         "secret-macbook-pro",
				loadedQuotas: true,
				quotaAt:      now - 15,
				quotas: []AccountQuota{
					{
						Name: "agy", Provider: "agy", Account: "alice@corp-secret.com", Plan: "pro",
						Host: "secret-macbook-pro", Status: "ok", Source: "live", FetchedAt: now - 15,
						Windows: []QuotaWindow{
							{Name: "weekly", Group: "Gemini Models", Remaining: 88.0, Used: 12.0, ResetsAt: resetAt + 7*86400, PaceText: "0.7x pace"},
						},
					},
				},
			},
		}
		m.detailOpen[tuiTabQuotas] = true
		return m
	}

	// 1. Full Braille graph + Event Marker Strip + Recent Events + exact border widths at 150x42, 110x32, 44x24.
	m := makeModel()
	m.quotaHistPoints = pts
	m.quotaHistEvents = evs
	m.quotaHistLoaded = true

	for _, sz := range [][2]int{{150, 42}, {110, 32}, {44, 24}} {
		w, h := sz[0], sz[1]
		frame := m.renderFrame(w, h, true)
		plain := stripANSI(frame)
		assertTuiBoxBordersAligned(t, "quota-details-graph", frame, w, h)
		if !strings.Contains(plain, "Quota Details") {
			t.Fatalf("%dx%d missing Quota Details:\n%s", w, h, plain)
		}
		// Must contain Unicode Braille glyphs (U+2801..U+28FF).
		hasBraille := false
		for _, r := range plain {
			if r >= 0x2801 && r <= 0x28ff {
				hasBraille = true
				break
			}
		}
		if !hasBraille {
			t.Fatalf("%dx%d expected Braille plot characters in Quota Details:\n%s", w, h, plain)
		}
		// Must show event markers (rebound ▲, reset ↺, spike ▼).
		for _, sym := range []string{"▲", "↺", "▼"} {
			if !strings.Contains(plain, sym) {
				t.Fatalf("%dx%d missing event marker %s:\n%s", w, h, sym, plain)
			}
		}
		if w >= 110 && !strings.Contains(plain, "+18.4% chunk back") {
			t.Fatalf("%dx%d missing rebound summary in Recent Events:\n%s", w, h, plain)
		}
	}

	// 2. Mouse hover, left-drag, click-to-pin, and [/] keyboard scrub (reusing tuiGraphMouseState).
	_ = m.renderFrame(150, 42, true)
	b, _, ok := m.layout.chartBounds()
	if !ok || !b.valid() {
		t.Fatalf("expected valid chartBounds for Quota Details Braille graph, got %+v ok=%v", b, ok)
	}

	// Hover 1 column at a time across plotStartCol and plotStartCol+5.
	dirty, _, _, _ := m.handleKeyDirty(tuiKeyEvent{kind: keyMouse, mouseBtn: 35, mouseCol: b.plotStartCol, mouseRow: b.topRow})
	if !dirty || m.quotaHistScrubCol != 0 || m.quotaHistPinned {
		t.Fatalf("hover col 0: dirty=%v col=%d pinned=%v", dirty, m.quotaHistScrubCol, m.quotaHistPinned)
	}
	// Redundant hover on same column must NOT trigger redraw (dirty=false).
	dirtySame, _, _, _ := m.handleKeyDirty(tuiKeyEvent{kind: keyMouse, mouseBtn: 35, mouseCol: b.plotStartCol, mouseRow: b.topRow})
	if dirtySame {
		t.Fatalf("expected dirty=false for redundant same-column hover")
	}
	// Move 1 column right.
	dirtyNext, _, _, _ := m.handleKeyDirty(tuiKeyEvent{kind: keyMouse, mouseBtn: 35, mouseCol: b.plotStartCol + 1, mouseRow: b.topRow})
	if !dirtyNext || m.quotaHistScrubCol != 1 {
		t.Fatalf("hover col 1: dirty=%v col=%d", dirtyNext, m.quotaHistScrubCol)
	}
	// Find exact rebound column and hover it; verify readout mentions rebound & remaining %.
	reboundCol := tsToQuotaPlotCol(evs[1].TS, pts[0].TS, pts[len(pts)-1].TS, b.plotWidth)
	m.handleKeyDirty(tuiKeyEvent{kind: keyMouse, mouseBtn: 35, mouseCol: b.plotStartCol + reboundCol, mouseRow: b.topRow})
	if m.quotaHistScrubCol != reboundCol {
		t.Fatalf("expected scrubCol=%d, got %d", reboundCol, m.quotaHistScrubCol)
	}
	hoverFrame := m.renderFrame(150, 42, true)
	assertTuiBoxBordersAligned(t, "quota-details-hover", hoverFrame, 150, 42)
	if !strings.Contains(stripANSI(hoverFrame), "49.6% rem") || !strings.Contains(stripANSI(hoverFrame), "▲ +18.4% chunk back") {
		t.Fatalf("expected live scrub readout for rebound column:\n%s", stripANSI(hoverFrame))
	}

	// Left-drag beyond right edge clamps to plotWidth-1; release does not leave pinned.
	m.handleKeyDirty(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: b.plotStartCol + 2, mouseRow: b.topRow})
	m.handleKeyDirty(tuiKeyEvent{kind: keyMouse, mouseBtn: 32, mouseCol: b.plotStartCol + b.plotWidth + 20, mouseRow: b.topRow})
	if m.quotaHistScrubCol != b.plotWidth-1 {
		t.Fatalf("drag edge clamp: got col %d, want %d", m.quotaHistScrubCol, b.plotWidth-1)
	}
	m.handleKeyDirty(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseRelease: true, mouseCol: b.plotStartCol + b.plotWidth - 1, mouseRow: b.topRow})
	if m.quotaHistPinned {
		t.Fatalf("drag release must not trap crosshair in pinned state")
	}

	// Keyboard [/] scrub pins and steps 1 column at a time; Esc clears scrub without closing Quota Details.
	m.quotaHistScrubCol = -1
	m.quotaHistPinned = false
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: ']'})
	if !m.quotaHistPinned || m.quotaHistScrubCol != 0 {
		t.Fatalf("']' should pin col 0, got col=%d pinned=%v", m.quotaHistScrubCol, m.quotaHistPinned)
	}
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: ']'})
	if m.quotaHistScrubCol != 1 {
		t.Fatalf("second ']' should step to col 1, got %d", m.quotaHistScrubCol)
	}
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: '['})
	if m.quotaHistScrubCol != 0 {
		t.Fatalf("'[' should step back to col 0, got %d", m.quotaHistScrubCol)
	}
	m.handleKey(tuiKeyEvent{kind: keyEsc})
	if m.quotaHistPinned || m.quotaHistScrubCol != -1 || !m.detailOpen[tuiTabQuotas] {
		t.Fatalf("first Esc should clear scrub while keeping Quota Details open: col=%d pinned=%v open=%v",
			m.quotaHistScrubCol, m.quotaHistPinned, m.detailOpen[tuiTabQuotas])
	}

	// 3. Honest <2 samples state (0 and 1 sample — NEVER a fake flat 0% Braille chart).
	for _, count := range []int{0, 1} {
		mSmall := makeModel()
		mSmall.quotaHistPoints = pts[:count]
		mSmall.quotaHistLoaded = true
		f := mSmall.renderFrame(150, 42, true)
		assertTuiBoxBordersAligned(t, "quota-details-small", f, 150, 42)
		plain := stripANSI(f)
		if !strings.Contains(plain, "Tracking active") || !strings.Contains(plain, "≥2 samples") {
			t.Fatalf("count=%d expected honest Tracking active state:\n%s", count, plain)
		}
		for _, r := range plain {
			if r >= 0x2801 && r <= 0x28ff {
				t.Fatalf("count=%d must not render a fake Braille graph:\n%s", count, plain)
			}
		}
	}

	// 4. Honest Loading state.
	mLoad := makeModel()
	mLoad.quotaHistLoading = true
	fLoad := mLoad.renderFrame(150, 42, true)
	assertTuiBoxBordersAligned(t, "quota-details-loading", fLoad, 150, 42)
	if !strings.Contains(stripANSI(fLoad), "Loading quota history...") {
		t.Fatalf("expected Loading quota history state:\n%s", stripANSI(fLoad))
	}

	// 5. Honest Error state + Privacy 1 & 2 scrubbing (host, account, error text).
	for _, priv := range []int{1, 2} {
		mErr := makeModel()
		mErr.privacy = priv
		mErr.quotaHistErr = "open /Users/alice/.local/state/agent-coord/quota-history.jsonl on secret-macbook-pro: permission denied"
		fErr := mErr.renderFrame(150, 42, true)
		assertTuiBoxBordersAligned(t, "quota-details-err-privacy", fErr, 150, 42)
		plainErr := stripANSI(fErr)
		if !strings.Contains(plainErr, "Error loading quota history:") {
			t.Fatalf("privacy=%d missing error banner:\n%s", priv, plainErr)
		}
		for _, leak := range []string{"secret-macbook-pro", "alice@corp-secret.com", "/Users/alice"} {
			if strings.Contains(plainErr, leak) {
				t.Fatalf("privacy=%d leaked %q in error frame:\n%s", priv, leak, plainErr)
			}
		}

		// Also verify full graph + scrub readout + recent events under privacy 1 & 2!
		mPriv := makeModel()
		mPriv.privacy = priv
		mPriv.quotaHistPoints = pts
		mPriv.quotaHistEvents = evs
		mPriv.quotaHistLoaded = true
		mPriv.quotaHistScrubCol = 4
		mPriv.quotaHistPinned = true
		for _, sz := range [][2]int{{150, 42}, {44, 24}} {
			fPriv := mPriv.renderFrame(sz[0], sz[1], true)
			assertTuiBoxBordersAligned(t, "quota-details-graph-privacy", fPriv, sz[0], sz[1])
			plainPriv := stripANSI(fPriv)
			for _, leak := range []string{"secret-macbook-pro", "alice@corp-secret.com"} {
				if strings.Contains(plainPriv, leak) {
					t.Fatalf("privacy=%d %dx%d leaked %q:\n%s", priv, sz[0], sz[1], leak, plainPriv)
				}
			}
		}
	}
}

func TestQuotaHistoryAutoRecordAndWindowSwitch(t *testing.T) {
	tmp := t.TempDir()
	setTestHomeDir(t, tmp)

	savedCache := quotaCachePath
	savedNow := nowFn
	t.Cleanup(func() {
		quotaCachePath = savedCache
		nowFn = savedNow
	})

	now := time.Date(2026, 12, 15, 14, 0, 0, 0, time.UTC).Unix()
	nowFn = func() float64 { return float64(now) }
	cachePath := filepath.Join(tmp, "quota-cache.json")
	quotaCachePath = func() string { return cachePath }

	// saveQuotaCache automatically records fresh samples into quota-history.jsonl.
	saveQuotaCache(cachePath, &QuotaCache{
		Accounts: map[string]*AccountQuota{
			"agy": {
				Name: "agy", Provider: "agy", Account: "alice@secret.test", Plan: "pro",
				Status: "ok", Source: "live", FetchedAt: now - 3*86400,
				Windows: []QuotaWindow{{Name: "weekly", Group: "Gemini Models", Remaining: 70.0, Used: 30.0, ResetsAt: now + 4*86400}},
			},
		},
	})
	saveQuotaCache(cachePath, &QuotaCache{
		Accounts: map[string]*AccountQuota{
			"agy": {
				Name: "agy", Provider: "agy", Account: "alice@secret.test", Plan: "pro",
				Status: "ok", Source: "live", FetchedAt: now - 3600,
				Windows: []QuotaWindow{{Name: "weekly", Group: "Gemini Models", Remaining: 40.0, Used: 60.0, ResetsAt: now + 4*86400}},
			},
		},
	})
	saveQuotaCache(cachePath, &QuotaCache{
		Accounts: map[string]*AccountQuota{
			"agy": {
				Name: "agy", Provider: "agy", Account: "alice@secret.test", Plan: "pro",
				Status: "ok", Source: "live", FetchedAt: now - 600,
				Windows: []QuotaWindow{{Name: "weekly", Group: "Gemini Models", Remaining: 62.0, Used: 38.0, ResetsAt: now + 4*86400}},
			},
		},
	})

	pts, err := LoadQuotaHistory(tmp, QuotaHistoryQuery{Provider: "agy"})
	if err != nil {
		t.Fatalf("LoadQuotaHistory: %v", err)
	}
	if len(pts) != 3 {
		t.Fatalf("expected 3 auto-recorded points from saveQuotaCache, got %d", len(pts))
	}

	// Disk-backed TUI under --privacy 1 still matches the unredacted series and responds to 'w' window cycling.
	m := newTuiModel(&Args{Tab: "quotas", Privacy: 1}, &ElasticConfig{})
	m.quotaHistoryDir = tmp
	m.fleetEnabled = false
	m.snap = tuiSnapshot{
		now:          now,
		host:         "secret-host",
		loadedQuotas: true,
		quotaAt:      now - 600,
		quotas: []AccountQuota{
			{
				Name: "agy", Provider: "agy", Account: "alice@secret.test", Plan: "pro",
				Host: "secret-host", Status: "ok", Source: "live", FetchedAt: now - 600,
				Windows: []QuotaWindow{{Name: "weekly", Group: "Gemini Models", Remaining: 62.0, Used: 38.0, ResetsAt: now + 4*86400}},
			},
		},
	}
	m.detailOpen[tuiTabQuotas] = true

	// Default 7d window includes all 3 points (3d ago, 1h ago, 10m ago) + rebound event!
	frame7d := m.renderFrame(140, 40, true)
	assertTuiBoxBordersAligned(t, "disk-quota-hist-7d", frame7d, 140, 40)
	plain7d := stripANSI(frame7d)
	if !strings.Contains(plain7d, "3 samples") || !strings.Contains(plain7d, "+22.0% chunk back") {
		t.Fatalf("expected 3 samples and +22.0%% rebound in 7d window under privacy=1:\n%s", plain7d)
	}
	if strings.Contains(plain7d, "alice@secret.test") || strings.Contains(plain7d, "secret-host") {
		t.Fatalf("privacy=1 leaked secrets in disk-backed Quota Details:\n%s", plain7d)
	}

	// Cycle w: 7d -> 30d -> 365d -> 24h (only 2 recent points inside 24h!).
	for i := 0; i < 3; i++ {
		m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'w'})
	}
	if m.sinceLabel() != "24h" {
		t.Fatalf("expected window 24h after 3x 'w', got %q", m.sinceLabel())
	}
	frame24h := m.renderFrame(140, 40, true)
	assertTuiBoxBordersAligned(t, "disk-quota-hist-24h", frame24h, 140, 40)
	if !strings.Contains(stripANSI(frame24h), "2 samples") || !strings.Contains(stripANSI(frame24h), "Quota History (24h):") {
		t.Fatalf("expected 2 samples in 24h window:\n%s", stripANSI(frame24h))
	}

	// Regression: mouse row-click, 'g', and Home on 3:Quotas with Quota Details open
	// must reset scrub state and mark quotaHistNeedsFetch = true.
	m.snap.quotas = append(m.snap.quotas, AccountQuota{
		Name: "claude", Provider: "claude", Account: "alice@secret.test", Plan: "max",
		Host: "secret-host", Status: "ok", Source: "oauth-api", FetchedAt: now - 300,
		Windows: []QuotaWindow{{Name: "5h", Remaining: 80.0, Used: 20.0, ResetsAt: now + 7200}},
	})
	_ = m.renderFrame(140, 40, true)
	m.quotaHistScrubCol = 3
	m.quotaHistPinned = true
	m.quotaHistNeedsFetch = false
	// Click row 1 (claude) in list.
	if m.layout.listStartRow <= 0 {
		t.Fatalf("expected valid listStartRow, got %d", m.layout.listStartRow)
	}
	m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: 5, mouseRow: m.layout.listStartRow + 1})
	if m.cursor[tuiTabQuotas] != 1 || m.quotaHistScrubCol != -1 || m.quotaHistPinned || !m.quotaHistNeedsFetch {
		t.Fatalf("mouse row-click failed to reset scrub/arm fetch: cur=%d col=%d pinned=%v needsFetch=%v",
			m.cursor[tuiTabQuotas], m.quotaHistScrubCol, m.quotaHistPinned, m.quotaHistNeedsFetch)
	}
	// Press 'g' back to row 0.
	m.quotaHistScrubCol = 2
	m.quotaHistPinned = true
	m.quotaHistNeedsFetch = false
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'g'})
	if m.cursor[tuiTabQuotas] != 0 || m.quotaHistScrubCol != -1 || m.quotaHistPinned || !m.quotaHistNeedsFetch {
		t.Fatalf("'g' failed to reset scrub/arm fetch: cur=%d col=%d pinned=%v needsFetch=%v",
			m.cursor[tuiTabQuotas], m.quotaHistScrubCol, m.quotaHistPinned, m.quotaHistNeedsFetch)
	}
	// Move to row 1, then press Home back to row 0.
	m.cursor[tuiTabQuotas] = 1
	m.quotaHistScrubCol = 4
	m.quotaHistPinned = true
	m.quotaHistNeedsFetch = false
	m.handleKey(tuiKeyEvent{kind: keyHome})
	if m.cursor[tuiTabQuotas] != 0 || m.quotaHistScrubCol != -1 || m.quotaHistPinned || !m.quotaHistNeedsFetch {
		t.Fatalf("Home failed to reset scrub/arm fetch: cur=%d col=%d pinned=%v needsFetch=%v",
			m.cursor[tuiTabQuotas], m.quotaHistScrubCol, m.quotaHistPinned, m.quotaHistNeedsFetch)
	}
}

func TestQuotaHistoryMultiAccountIsolationStaleReplayAndFileLock(t *testing.T) {
	tmp := t.TempDir()
	setTestHomeDir(t, tmp)

	base := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC).Unix()
	resetAt := base + 18000

	// 1. Two distinct accounts sharing default Name="claude": Alice (direct) and Bob (peer within 60s).
	// Alice's direct sample MUST NOT suppress Bob's peer sample!
	n1, err := RecordQuotaHistory(tmp, []AccountQuota{
		{
			Name: "claude", Provider: "claude", Account: "alice@example.com", Plan: "max",
			Status: "ok", Source: "oauth-api", FetchedAt: base,
			Windows: []QuotaWindow{{Name: "5h", Remaining: 20.0, Used: 80.0, ResetsAt: resetAt}},
		},
		{
			Name: "claude", Provider: "claude", Account: "bob@example.com", Plan: "pro",
			Status: "ok", Source: "oauth-api@peer-linux", FetchedAt: base + 15,
			Windows: []QuotaWindow{{Name: "5h", Remaining: 90.0, Used: 10.0, ResetsAt: resetAt}},
		},
	}, "mac-dev", base+15)
	if err != nil || n1 != 2 {
		t.Fatalf("expected both Alice (direct) and Bob (peer) recorded, got (%d, %v)", n1, err)
	}

	// 2. Replaying an older stale sample (ts < prev.TS) with a different remaining %
	// MUST be rejected so repeated daemon passes never duplicate stale peer snapshots.
	nStale, err := RecordQuotaHistory(tmp, []AccountQuota{
		{
			Name: "claude", Provider: "claude", Account: "alice@example.com", Plan: "max",
			Status: "ok", Source: "oauth-api@peer-linux", FetchedAt: base - 300,
			Windows: []QuotaWindow{{Name: "5h", Remaining: 55.0, Used: 45.0, ResetsAt: resetAt}},
		},
	}, "mac-dev", base+30)
	if err != nil || nStale != 0 {
		t.Fatalf("older stale replay should be skipped, got (%d, %v)", nStale, err)
	}

	// 3. DetectQuotaEvents & BuildQuotaHistoryReport keep Alice (20%) and Bob (90%) in
	// separate series (ZERO false +70% rebound across accounts!).
	allPts, err := LoadQuotaHistory(tmp, QuotaHistoryQuery{Provider: "claude"})
	if err != nil {
		t.Fatalf("LoadQuotaHistory: %v", err)
	}
	if len(allPts) != 2 {
		t.Fatalf("expected 2 points (Alice + Bob), got %d: %+v", len(allPts), allPts)
	}
	if evs := DetectQuotaEvents(allPts); len(evs) != 0 {
		t.Fatalf("distinct accounts sharing Name='claude' caused false events: %+v", evs)
	}
	rep := BuildQuotaHistoryReport(allPts, base-3600, "7d", base+60)
	if len(rep.Series) != 2 {
		t.Fatalf("expected 2 separate series for Alice and Bob, got %d: %+v", len(rep.Series), rep.Series)
	}

	// 4. MergeQuotaHistoryPoints keeps Alice and Bob separate inside the same minute bucket.
	merged := MergeQuotaHistoryPoints(allPts[:1], allPts[1:])
	if len(merged) != 2 {
		t.Fatalf("MergeQuotaHistoryPoints collapsed distinct accounts in same minute bucket: %+v", merged)
	}

	// 5. filterQuotaHistoryForRow rejects conflicting non-empty Account IDs even when Name matches.
	aliceOnly := filterQuotaHistoryForRow(allPts, "claude", "claude", "alice@example.com", "5h")
	if len(aliceOnly) != 1 || aliceOnly[0].Account != "alice@example.com" {
		t.Fatalf("filterQuotaHistoryForRow mixed Bob into Alice: %+v", aliceOnly)
	}

	// 6. Cross-process sidecar lock recovers stale lock files (>30s old) cleanly.
	lockPath := quotaHistoryPath(tmp) + ".lock"
	if err := os.WriteFile(lockPath, []byte("99999 0\n"), 0o600); err != nil {
		t.Fatalf("write stale lock: %v", err)
	}
	staleTime := time.Now().Add(-2 * time.Minute)
	if err := os.Chtimes(lockPath, staleTime, staleTime); err != nil {
		t.Fatalf("chtimes stale lock: %v", err)
	}
	if err := PruneQuotaHistory(tmp, base+60); err != nil {
		t.Fatalf("PruneQuotaHistory should recover stale lock, got: %v", err)
	}
	if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("expected sidecar lock file cleaned up after PruneQuotaHistory, err=%v", err)
	}
}

func TestAcquireQuotaHistoryFileLockNoStaleTOCTOU(t *testing.T) {
	tmp := t.TempDir()
	histPath := quotaHistoryPath(tmp)
	lockPath := histPath + ".lock"

	unlockA, err := acquireQuotaHistoryFileLock(histPath)
	if err != nil {
		t.Fatalf("acquire A: %v", err)
	}
	// Backdate A's active lock file beyond 30s to simulate the old stale-mtime TOCTOU trigger.
	stale := time.Now().Add(-2 * time.Minute)
	if err := os.Chtimes(lockPath, stale, stale); err != nil {
		unlockA()
		t.Fatalf("chtimes active lock: %v", err)
	}

	bAcquired := make(chan func(), 1)
	bErr := make(chan error, 1)
	go func() {
		u, err := acquireQuotaHistoryFileLock(histPath)
		if err != nil {
			bErr <- err
			return
		}
		bAcquired <- u
	}()

	// B must NOT steal or delete A's active lock even though its ModTime looks >30s stale.
	select {
	case u := <-bAcquired:
		u()
		unlockA()
		t.Fatalf("B acquired lock concurrently while A still held it")
	case err := <-bErr:
		unlockA()
		t.Fatalf("B errored unexpectedly: %v", err)
	case <-time.After(60 * time.Millisecond):
	}
	if _, err := os.Stat(lockPath); err != nil {
		unlockA()
		t.Fatalf("B deleted A's active lock file: %v", err)
	}

	unlockA()

	select {
	case unlockB := <-bAcquired:
		unlockB()
	case err := <-bErr:
		t.Fatalf("B failed after A unlocked: %v", err)
	case <-time.After(time.Second):
		t.Fatalf("B timed out waiting for A to unlock")
	}
	if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("expected lock file cleaned up after B unlocked, err=%v", err)
	}
}
