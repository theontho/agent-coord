package meter

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func assertAgentCoordFrameGeometry(t *testing.T, frame string, w, h int, label string) {
	t.Helper()
	lines := strings.Split(frame, "\n")
	if len(lines) != h {
		t.Fatalf("%s (%dx%d): got %d lines, want %d\n%s", label, w, h, len(lines), h, stripANSI(frame))
	}
	for i, ln := range lines {
		vis := tuiVisibleWidth(ln)
		if vis != w {
			t.Fatalf("%s (%dx%d): line %d has visible width %d, want %d: %q", label, w, h, i+1, vis, w, stripANSI(ln))
		}
	}
}

func assertNoFakeEmptyMarkers(t *testing.T, plain, label string, forbidden []string) {
	t.Helper()
	for _, bad := range forbidden {
		if strings.Contains(plain, bad) {
			t.Errorf("%s: found misleading empty-state text %q in:\n%s", label, bad, plain)
		}
	}
}

func newColdTestModel(now int64, fleetEnabled bool, peers []string) *tuiModel {
	args := &Args{}
	if fleetEnabled {
		args.Hosts = strings.Join(peers, ",")
	}
	m := newTuiModel(args, &ElasticConfig{})
	m.fleetEnabled = fleetEnabled
	m.fleetPeers = append([]string(nil), peers...)
	m.cachedFleetPeers = append([]string(nil), peers...)
	hasRemote := false
	for _, p := range peers {
		if p != "local" {
			hasRemote = true
			break
		}
	}
	m.cachedHasRemoteFleet = hasRemote
	m.snap.now = now
	m.snap.host = "local-dev"
	m.refreshingStatus = true
	m.refreshingUsage = true
	m.refreshingQuota = true
	m.refreshingOrgCredits = true
	m.refreshingStorage = true
	if fleetEnabled {
		m.refreshingFleet = true
	}
	return m
}

func TestTuiColdFrame0AllTabsLocalAndFleet(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC).Unix()
	modes := []struct {
		name         string
		fleetEnabled bool
		peers        []string
	}{
		{name: "local", fleetEnabled: false, peers: []string{"local"}},
		{name: "fleet-with-local", fleetEnabled: true, peers: []string{"local", "peer-a"}},
		{name: "fleet-remote-only", fleetEnabled: true, peers: []string{"peer-a", "peer-b"}},
	}
	tabs := []struct {
		tab   tuiTab
		name  string
		byIdx int
		extra func(*tuiModel)
	}{
		{tab: tuiTabOverview, name: "overview"},
		{tab: tuiTabUsage, name: "usage-agent", byIdx: 0},
		{tab: tuiTabUsage, name: "usage-bedside", byIdx: 0, extra: func(m *tuiModel) { m.showBedside = true }},
		{tab: tuiTabUsage, name: "usage-pr", byIdx: tuiUsageGroupIndex("pr")},
		{tab: tuiTabQuotas, name: "quotas"},
		{tab: tuiTabSessions, name: "sessions"},
		{tab: tuiTabLeases, name: "jobs"},
	}
	forbidden := []string{
		"No active leases",
		"No linked sessions",
		"No recent jobs",
		"No usage recorded",
		"No usage found",
		"No quotas found",
		"No org credit",
		"No provider accounts",
		"No PRs ",
		"No sessions ",
		"No leases",
		"No storage",
		"0 held",
		"0 sessions",
		"0 PRs",
		"0 jobs",
	}

	for _, mode := range modes {
		for _, tc := range tabs {
			m := newColdTestModel(now, mode.fleetEnabled, mode.peers)
			m.tab = tc.tab
			m.groupIdx = tc.byIdx
			if tc.extra != nil {
				tc.extra(m)
			}

			// Verify non-selectability on cold unloaded state.
			if rc := m.rowCount(m.tab); rc != 0 {
				t.Errorf("%s/%s: cold frame-0 rowCount=%d, want 0", mode.name, tc.name, rc)
			}
			m.handleKey(tuiKeyEvent{kind: keyEnter})
			m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'i'})
			if m.sessionViewOpen || m.jobViewOpen || m.detailOpen[m.tab] {
				t.Errorf("%s/%s: Enter/'i' on cold loading panel opened overlay (sess=%v job=%v detail=%v)",
					mode.name, tc.name, m.sessionViewOpen, m.jobViewOpen, m.detailOpen[m.tab])
			}

			for _, sz := range [][2]int{{150, 42}, {44, 24}} {
				for _, color := range []bool{true, false} {
					label := fmt.Sprintf("%s/%s/color=%v", mode.name, tc.name, color)
					frame := m.renderFrame(sz[0], sz[1], color)
					assertAgentCoordFrameGeometry(t, frame, sz[0], sz[1], label)
					plain := stripANSI(frame)
					if !strings.Contains(strings.ToLower(plain), "loading") {
						t.Errorf("%s (%dx%d): expected explicit Loading indicator, got:\n%s", label, sz[0], sz[1], plain)
					}
					assertNoFakeEmptyMarkers(t, plain, label, forbidden)
				}
			}
		}
	}
}

func TestTuiWarmRollupCacheFrame0HonestPartialStates(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC).Unix()
	today := time.Unix(now, 0).Format("2006-01-02")

	localRL := UsageRollup{
		Version:     usageRollupVersion,
		GeneratedAt: now - 120,
		Host:        "local-dev",
		Daily: []UsageRollupRow{
			{Day: today, Kind: "claude", Model: "claude-opus-4-6", Repo: "agent-coord", Input: 10000, Output: 4000, Turns: 5, Cost: 1.40, HasCost: true},
		},
		Last24h: []UsageRollupRow{
			{Day: today, Kind: "claude", Model: "claude-opus-4-6", Repo: "agent-coord", Input: 10000, Output: 4000, Turns: 5, Cost: 1.40, HasCost: true},
		},
	}
	if err := SaveUsageRollup("", localRL); err != nil {
		t.Fatalf("SaveUsageRollup: %v", err)
	}

	// Test in fleet mode where only local rollup exists (peer-a not yet cached on disk).
	m := newTuiModel(&Args{Tab: "usage", Hosts: "local,peer-a"}, &ElasticConfig{})
	m.snap.now = now
	m.snap.host = "local-dev"
	m.refreshingUsage = true
	m.refreshingStatus = true
	m.refreshingQuota = true
	m.refreshingOrgCredits = true
	m.refreshingFleet = true
	if !m.loadInitialRollupCaches(now) {
		t.Fatal("expected loadInitialRollupCaches to load local rollup")
	}

	// Rollup cache must ONLY mark loadedUsage=true, usageFromCache=true, and NEVER other sources.
	if !m.snap.loadedUsage || !m.snap.usageFromCache {
		t.Fatalf("expected loadedUsage=true usageFromCache=true; got %v %v", m.snap.loadedUsage, m.snap.usageFromCache)
	}
	if !m.snap.usagePartialFleet {
		t.Fatalf("expected usagePartialFleet=true when peer-a has no cached rollup")
	}
	if m.snap.loadedLive || m.snap.loadedLinked || m.snap.loadedJobs || m.snap.loadedProvAnalytics || m.snap.loadedFleet || m.snap.loadedBedside {
		t.Fatalf("rollup cache falsely marked other sources loaded: live=%v linked=%v jobs=%v prov=%v fleet=%v bedside=%v",
			m.snap.loadedLive, m.snap.loadedLinked, m.snap.loadedJobs, m.snap.loadedProvAnalytics, m.snap.loadedFleet, m.snap.loadedBedside)
	}

	// 2:Usage shows cached rollup WITH explicit cached/local-only/refreshing notice.
	m.tab = tuiTabUsage
	m.groupIdx = 0
	usagePlain := stripANSI(m.renderFrame(150, 42, false))
	if !strings.Contains(usagePlain, "claude") {
		t.Errorf("2:Usage should show cached claude row:\n%s", usagePlain)
	}
	if !strings.Contains(strings.ToLower(usagePlain), "cached") && !strings.Contains(strings.ToLower(usagePlain), "local") {
		t.Errorf("2:Usage should show cached/local-only status tag:\n%s", usagePlain)
	}
	if !strings.Contains(strings.ToLower(usagePlain), "loading fleet") && !strings.Contains(strings.ToLower(usagePlain), "refreshing") {
		t.Errorf("2:Usage should indicate fleet/background refresh is in flight:\n%s", usagePlain)
	}

	// 2:Usage by PR MUST still show Loading (linked sessions not loaded by rollup!).
	m.groupIdx = tuiUsageGroupIndex("pr")
	prPlain := stripANSI(m.renderFrame(150, 42, false))
	if !strings.Contains(strings.ToLower(prPlain), "loading") {
		t.Errorf("2:Usage by PR should show Loading when only rollup cache loaded:\n%s", prPlain)
	}
	assertNoFakeEmptyMarkers(t, prPlain, "warm-rollup/usage-pr", []string{"No PRs", "0 PRs"})

	// 1:Overview: even after local status arrives (empty leases), Active must NOT claim "No active leases"
	// while live sessions & fleet peers are still loading!
	m.snap.loadedStatus = true
	m.snap.status = map[string]any{
		"capacity": map[string]any{"cores": 12.0, "mem": float64(64 * GiB)},
		"free":     map[string]any{"cores": 12.0, "mem": float64(64 * GiB)},
		"leases":   []any{},
		"queue":    []any{},
		"locks":    map[string]any{},
	}
	m.tab = tuiTabOverview
	ovPlain := stripANSI(m.renderFrame(150, 42, false))
	if !strings.Contains(strings.ToLower(ovPlain), "loading") {
		t.Errorf("1:Overview should show Loading for live sessions/quotas/fleet:\n%s", ovPlain)
	}
	assertNoFakeEmptyMarkers(t, ovPlain, "warm-rollup/overview", []string{
		"No active leases",
		"No quotas found",
		"No recent jobs",
	})

	// 3:Quotas, 4:Sessions, 5:Jobs must ALL still honestly show Loading!
	for _, tc := range []struct {
		tab  tuiTab
		name string
		bad  []string
	}{
		{tuiTabQuotas, "quotas", []string{"No quotas found", "No org credit", "No provider"}},
		{tuiTabSessions, "sessions", []string{"No linked sessions", "0 sessions"}},
		{tuiTabLeases, "jobs", []string{"No recent jobs", "0 jobs"}},
	} {
		m.tab = tc.tab
		frame := m.renderFrame(150, 42, false)
		assertAgentCoordFrameGeometry(t, frame, 150, 42, "warm-rollup/"+tc.name)
		plain := stripANSI(frame)
		if !strings.Contains(strings.ToLower(plain), "loading") {
			t.Errorf("warm-rollup/%s: expected Loading, got:\n%s", tc.name, plain)
		}
		assertNoFakeEmptyMarkers(t, plain, "warm-rollup/"+tc.name, tc.bad)
		if m.rowCount(m.tab) != 0 {
			t.Errorf("warm-rollup/%s: rowCount=%d, want 0 while unloaded", tc.name, m.rowCount(m.tab))
		}
	}
}

func TestTuiErrorStatesNeverDisguisedAsEmpty(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC).Unix()

	t.Run("all-local-errors", func(t *testing.T) {
		m := newTuiModel(&Args{}, &ElasticConfig{})
		m.fleetEnabled = false
		m.fleetPeers = []string{"local"}
		m.snap = tuiSnapshot{
			now:                 now,
			host:                "dev-box",
			loadedStatus:        true,
			statusErr:           "daemon socket refused",
			loadedUsage:         true,
			usageErr:            "usage scan timed out",
			loadedLive:          true,
			loadedLinked:        true,
			linkedSince:         "7d",
			linkedErr:           "linked scanner failed",
			loadedJobs:          true,
			jobsSince:           "7d",
			jobsErr:             "jobs db unreadable",
			loadedQuotas:        true,
			quotaErr:            "quota cli unreachable",
			loadedOrgCredits:    true,
			orgCreditsErr:       "org billing API 503",
			loadedProvAnalytics: true,
			loadedBedside:       true,
			bedsideSince:        "7d",
			bedsideErr:          "bedside db locked",
			loadedStorage:       true,
			storageErr:          "storage permission denied",
		}

		cases := []struct {
			tab         tuiTab
			byIdx       int
			showBedside bool
			want        []string
			bad         []string
		}{
			{
				tab:  tuiTabOverview,
				want: []string{"daemon socket refused", "usage scan timed out", "quota cli unreachable"},
				bad:  []string{"No active leases", "No quotas found", "No token usage"},
			},
			{
				tab:         tuiTabUsage,
				byIdx:       0,
				showBedside: true,
				want:        []string{"usage scan timed out", "bedside db locked"},
				bad:         []string{"No token usage", "No usage found"},
			},
			{
				tab:   tuiTabUsage,
				byIdx: tuiUsageGroupIndex("pr"),
				want:  []string{"linked scanner failed"},
				bad:   []string{"No PRs"},
			},
			{
				tab:  tuiTabQuotas,
				want: []string{"quota cli unreachable", "org billing API 503"},
				bad:  []string{"No quotas found", "No org credit"},
			},
			{
				tab:  tuiTabSessions,
				want: []string{"linked scanner failed"},
				bad:  []string{"No linked sessions"},
			},
			{
				tab:  tuiTabLeases,
				want: []string{"daemon socket refused", "jobs db unreadable"},
				bad:  []string{"No active leases", "No recent jobs"},
			},
		}

		for _, tc := range cases {
			m.tab = tc.tab
			m.groupIdx = tc.byIdx
			m.showBedside = tc.showBedside
			if rc := m.rowCount(m.tab); rc != 0 {
				t.Errorf("tab=%d by=%d: error state rowCount=%d, want 0", tc.tab, tc.byIdx, rc)
			}
			for _, sz := range [][2]int{{150, 42}, {44, 24}} {
				frame := m.renderFrame(sz[0], sz[1], false)
				assertAgentCoordFrameGeometry(t, frame, sz[0], sz[1], fmt.Sprintf("err-tab-%d-%d", tc.tab, tc.byIdx))
				plain := stripANSI(frame)
				if sz[0] == 150 {
					for _, w := range tc.want {
						if !strings.Contains(plain, w) {
							t.Errorf("tab=%d by=%d: expected error text %q in:\n%s", tc.tab, tc.byIdx, w, plain)
						}
					}
				}
				assertNoFakeEmptyMarkers(t, plain, fmt.Sprintf("err-tab-%d-%d", tc.tab, tc.byIdx), tc.bad)
			}
		}
	})

	t.Run("timeout-message-sets-explicit-errors", func(t *testing.T) {
		m := newColdTestModel(now, false, []string{"local"})
		var lastScan int64
		changed := m.applyUsageMsg(tuiUsageMsg{
			seq:      1,
			sinceLbl: "7d",
			timedOut: true,
			errMsg:   "refresh timed out after 8s",
			fleet:    false,
		}, 1, &lastScan)
		if !changed {
			t.Fatal("expected applyUsageMsg(timedOut) to return changed=true")
		}
		if m.snap.usageErr == "" || m.snap.linkedErr == "" || m.snap.jobsErr == "" {
			t.Fatalf("expected timeout to populate usageErr/linkedErr/jobsErr; got %q / %q / %q",
				m.snap.usageErr, m.snap.linkedErr, m.snap.jobsErr)
		}
		m.tab = tuiTabUsage
		plain := stripANSI(m.renderFrame(150, 42, false))
		if !strings.Contains(plain, "timed out") {
			t.Errorf("2:Usage should show timeout error:\n%s", plain)
		}
		assertNoFakeEmptyMarkers(t, plain, "timeout/usage", []string{"No usage recorded", "No usage found"})
	})

	t.Run("fleet-all-offline-and-partial-offline", func(t *testing.T) {
		m := newColdTestModel(now, true, []string{"peer-a", "peer-b"})
		m.refreshingFleet = false
		m.refreshingUsage = false
		m.refreshingStatus = false
		m.refreshingQuota = false
		m.refreshingOrgCredits = false
		m.snap.loadedFleet = true
		m.snap.loadedStatus = true
		m.snap.loadedUsage = true
		m.snap.loadedLive = true
		m.snap.loadedLinked = true
		m.snap.linkedSince = "7d"
		m.snap.linkedFleet = true
		m.snap.loadedJobs = true
		m.snap.jobsSince = "7d"
		m.snap.jobsFleet = true
		m.snap.loadedQuotas = true
		m.snap.loadedOrgCredits = true
		m.snap.fleet = &FleetSnapshot{
			Hosts: []FleetHostSummary{
				{Host: "peer-a", Online: false, Error: "ssh connection refused"},
				{Host: "peer-b", Online: false, Error: "dial tcp timeout"},
			},
		}
		_, m.snap.fleetErr = summarizeFleetErrors(m.snap.fleet)

		for _, tab := range []tuiTab{tuiTabOverview, tuiTabUsage, tuiTabQuotas, tuiTabSessions, tuiTabLeases} {
			m.tab = tab
			frame := m.renderFrame(150, 42, false)
			assertAgentCoordFrameGeometry(t, frame, 150, 42, fmt.Sprintf("fleet-offline-tab-%d", tab))
			plain := stripANSI(frame)
			if !strings.Contains(plain, "ssh connection refused") && !strings.Contains(plain, "peer-a") && !strings.Contains(plain, "offline") {
				t.Errorf("fleet-offline tab=%d: expected fleet error/offline indicator:\n%s", tab, plain)
			}
			assertNoFakeEmptyMarkers(t, plain, fmt.Sprintf("fleet-offline-tab-%d", tab), []string{
				"No active leases",
				"No linked sessions",
				"No recent jobs",
				"No usage recorded",
				"No quotas found",
				"No org credit",
			})
		}
	})

	t.Run("sessionview-and-jobview-honest-states", func(t *testing.T) {
		pal := makeTuiPalette(false)
		sess := LinkedSession{
			Kind: "claude", Session: "sess-unpriced", Repo: "agent-coord", Model: "custom-local-model",
			FirstTS: now - 600, LastTS: now - 10,
			TotalUsage: TokenUsage{Input: 5000, Output: 2000},
		}
		series := &TuiSessionSeries{
			Loaded:           true,
			SessionID:        "sess-unpriced",
			BucketTS:         []int64{now - 300, now - 240, now - 180, now - 120, now - 60, now},
			TokensPerMin:     []float64{1000, 1200, 800, 900, 1100, 1000},
			PeakTokensPerMin: 1200,
			TotalTokens:      7000,
			HasCost:          false,
			HasHostTelemetry: false,
			HostErr:          "bedside daemon unreachable",
		}
		st := &TuiSessionViewState{Metric: "spend", HostExpanded: true}
		lines := RenderFullScreenSessionView(sess, series, "dev-box", 130, 34, st, pal, nil)
		plain := stripANSI(strings.Join(lines, "\n"))
		if !strings.Contains(plain, "bedside daemon unreachable") {
			t.Errorf("SessionView should display HostErr, got:\n%s", plain)
		}
		if !strings.Contains(strings.ToLower(plain), "no cost data") && !strings.Contains(strings.ToLower(plain), "unpriced") {
			t.Errorf("SessionView spend metric on unpriced session should explain no cost data, got:\n%s", plain)
		}

		// JobView loading linked sessions vs error linked sessions vs bedside error.
		job := TuiJobSummary{ID: "L900", Agent: "claude-1", Repo: "agent-coord", Label: "go test", ResCores: 4, ResMemBytes: 8 * GiB, StartTS: now - 300}
		jobSeriesErr := &TuiJobSeries{Loaded: true, Err: "bedside sqlite busy"}
		jLinesLoad := RenderFullScreenJobViewWithState(job, jobSeriesErr, nil, "dev-box", 130, 34, &TuiJobViewState{LinkedLoading: true}, pal, nil)
		jPlainLoad := stripANSI(strings.Join(jLinesLoad, "\n"))
		if !strings.Contains(strings.ToLower(jPlainLoad), "loading") {
			t.Errorf("JobView with LinkedLoading should show loading state:\n%s", jPlainLoad)
		}
		if strings.Contains(jPlainLoad, "No associated sessions matched") {
			t.Errorf("JobView with LinkedLoading must NOT say No associated sessions matched:\n%s", jPlainLoad)
		}
		if !strings.Contains(jPlainLoad, "bedside sqlite busy") {
			t.Errorf("JobView should surface series.Err:\n%s", jPlainLoad)
		}

		jLinesErr := RenderFullScreenJobViewWithState(job, jobSeriesErr, nil, "dev-box", 130, 34, &TuiJobViewState{LinkedErr: "session index corrupted"}, pal, nil)
		jPlainErr := stripANSI(strings.Join(jLinesErr, "\n"))
		if !strings.Contains(jPlainErr, "session index corrupted") {
			t.Errorf("JobView with LinkedErr should display error:\n%s", jPlainErr)
		}
		if strings.Contains(jPlainErr, "No associated sessions matched") {
			t.Errorf("JobView with LinkedErr must NOT say No associated sessions matched:\n%s", jPlainErr)
		}
	})

	t.Run("stale-cached-usage-with-error-and-storage-err", func(t *testing.T) {
		m := sampleTuiModel(now)
		m.snap.usageErr = "refresh timed out after 8s"
		m.snap.storage = nil
		m.snap.storageErr = "storage permission denied"
		m.snap.allAnalytics.Window30dTokens = 100000
		m.snap.allAnalytics.Daily = []DailyPoint{
			{Date: "2026-12-13", Tokens: 50000},
			{Date: "2026-12-14", Tokens: 50000},
		}
		m.tab = tuiTabUsage
		plain := stripANSI(m.renderFrame(150, 42, false))
		if !strings.Contains(plain, "claude") {
			t.Errorf("stale cached usage should still show cached claude row:\n%s", plain)
		}
		if !strings.Contains(plain, "stale") {
			t.Errorf("stale cached usage + error should show stale indicator:\n%s", plain)
		}
		if !strings.Contains(plain, "disk err") {
			t.Errorf("30d trend header should show disk err when storageErr != empty:\n%s", plain)
		}
	})

	t.Run("partial-offline-fleet-preserves-online-data-with-error-cue", func(t *testing.T) {
		m := newColdTestModel(now, true, []string{"local", "peer-a"})
		m.refreshingFleet = false
		m.refreshingUsage = false
		m.refreshingStatus = false
		m.refreshingQuota = false
		m.refreshingOrgCredits = false
		m.snap.loadedFleet = true
		m.snap.loadedStatus = true
		m.snap.loadedUsage = true
		m.snap.loadedLive = true
		m.snap.loadedLinked = true
		m.snap.linkedSince = "7d"
		m.snap.linkedFleet = true
		m.snap.loadedJobs = true
		m.snap.jobsSince = "7d"
		m.snap.jobsFleet = true
		m.snap.loadedQuotas = true
		m.snap.loadedOrgCredits = true
		m.snap.status = map[string]any{
			"capacity": map[string]any{"cores": 12.0, "mem": float64(64 * GiB)},
			"free":     map[string]any{"cores": 12.0, "mem": float64(64 * GiB)},
			"leases":   []any{},
		}
		m.snap.fleet = &FleetSnapshot{
			Hosts: []FleetHostSummary{
				{Host: "local-dev", Local: true, Online: true, TotalTokens: 12000},
				{Host: "peer-a", Online: false, Error: "ssh handshake failed"},
			},
		}
		_, m.snap.fleetErr = summarizeFleetErrors(m.snap.fleet)
		m.tab = tuiTabOverview
		plain := stripANSI(m.renderFrame(150, 42, false))
		if !strings.Contains(plain, "peer-a") || !strings.Contains(plain, "1/2 peers offline") || !strings.Contains(plain, "ssh handshake failed") {
			t.Errorf("partial-offline fleet overview should show 1/2 peers offline and peer-a error:\n%s", plain)
		}
	})
}

func TestTuiTrueEmptyStatesWhenLoadedCleanly(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC).Unix()
	m := newTuiModel(&Args{}, &ElasticConfig{})
	m.fleetEnabled = false
	m.fleetPeers = []string{"local"}
	m.snap = tuiSnapshot{
		now:                 now,
		host:                "clean-host",
		loadedStatus:        true,
		loadedUsage:         true,
		loadedLive:          true,
		loadedLinked:        true,
		linkedSince:         "7d",
		loadedJobs:          true,
		jobsSince:           "7d",
		loadedQuotas:        true,
		loadedOrgCredits:    true,
		loadedProvAnalytics: true,
		loadedBedside:       true,
		bedsideSince:        "7d",
		loadedStorage:       true,
		loadedAgents:        true,
		loadedPeaks:         true,
		loadedReport:        true,
		status: map[string]any{
			"capacity": map[string]any{"cores": 12.0, "mem": float64(64 * GiB)},
			"free":     map[string]any{"cores": 12.0, "mem": float64(64 * GiB)},
			"leases":   []any{},
			"queue":    []any{},
			"locks":    map[string]any{},
		},
		orgCredits: &OrgCreditReport{},
	}

	checks := []struct {
		tab  tuiTab
		want string
	}{
		{tuiTabOverview, "No active leases"},
		{tuiTabUsage, "No token usage"},
		{tuiTabQuotas, "No "},
		{tuiTabSessions, "No linked sessions"},
		{tuiTabLeases, "No active leases"},
	}
	for _, tc := range checks {
		m.tab = tc.tab
		for _, sz := range [][2]int{{150, 42}, {44, 24}} {
			frame := m.renderFrame(sz[0], sz[1], false)
			assertAgentCoordFrameGeometry(t, frame, sz[0], sz[1], fmt.Sprintf("true-empty-tab-%d", tc.tab))
			plain := stripANSI(frame)
			if sz[0] == 150 && !strings.Contains(plain, tc.want) {
				t.Errorf("true-empty tab=%d: expected genuine empty state containing %q, got:\n%s", tc.tab, tc.want, plain)
			}
			if strings.Contains(strings.ToLower(plain), "loading ") {
				t.Errorf("true-empty tab=%d: unexpected Loading text when everything loaded cleanly:\n%s", tc.tab, plain)
			}
		}
	}
}

func TestTuiLoadingAndErrorPrivacyRedaction(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC).Unix()
	secrets := []string{
		"secret-macbook",
		"gpu-box-01",
		"tail99.ts.net",
		"alice@corp-secret.io",
		"/Users/alice",
	}

	for _, level := range []int{1, 2} {
		m := newTuiModel(&Args{Privacy: level, Hosts: "local,gpu-box-01"}, &ElasticConfig{})
		m.fleetEnabled = true
		m.fleetPeers = []string{"local", "gpu-box-01"}
		m.cachedFleetPeers = []string{"local", "gpu-box-01"}
		m.cachedHasRemoteFleet = true
		m.snap = tuiSnapshot{
			now:                 now,
			host:                "secret-macbook",
			loadedStatus:        true,
			statusErr:           "secret-macbook socket /Users/alice/.local/state/coord.sock refused",
			loadedUsage:         true,
			usageErr:            "failed scanning /Users/alice/private-repo on secret-macbook",
			loadedLive:          true,
			loadedLinked:        true,
			linkedSince:         "7d",
			linkedFleet:         true,
			linkedErr:           "gpu-box-01.tail99.ts.net rejected alice@corp-secret.io",
			loadedJobs:          true,
			jobsSince:           "7d",
			jobsFleet:           true,
			jobsErr:             "ssh gpu-box-01 failed reading /Users/alice/jobs.json",
			loadedQuotas:        true,
			quotaErr:            "quota error for alice@corp-secret.io on secret-macbook",
			loadedOrgCredits:    true,
			orgCreditsErr:       "billing fetch failed for alice@corp-secret.io on gpu-box-01",
			orgCredits:          &OrgCreditReport{Warnings: []string{"stale token for alice@corp-secret.io at /Users/alice/.config/creds"}},
			loadedProvAnalytics: true,
			loadedBedside:       true,
			bedsideSince:        "7d",
			bedsideErr:          "bedside db /Users/alice/bedside.db locked on secret-macbook",
			loadedStorage:       true,
			storageErr:          "stat /Users/alice/.claude failed on secret-macbook",
			loadedFleet:         true,
			fleet: &FleetSnapshot{
				Hosts: []FleetHostSummary{
					{Host: "gpu-box-01", Online: false, Error: "ssh gpu-box-01.tail99.ts.net denied for alice@corp-secret.io"},
				},
			},
			fleetErr: "gpu-box-01: ssh gpu-box-01.tail99.ts.net denied for alice@corp-secret.io",
		}

		for _, tab := range []tuiTab{tuiTabOverview, tuiTabUsage, tuiTabQuotas, tuiTabSessions, tuiTabLeases} {
			m.tab = tab
			plain := stripANSI(m.renderFrame(150, 42, false))
			for _, sec := range secrets {
				if strings.Contains(plain, sec) {
					t.Errorf("privacy=%d tab=%d leaked secret %q in:\n%s", level, tab, sec, plain)
				}
			}
		}

		// Also verify JobView & SessionView error redaction via the redactor helper.
		redSnap, _ := tuiRedactSnapshotWithPeers(m.snap, level, m.usageBy(), m.fleetPeers)
		for _, field := range []string{
			redSnap.statusErr, redSnap.usageErr, redSnap.linkedErr, redSnap.jobsErr,
			redSnap.bedsideErr, redSnap.quotaErr, redSnap.orgCreditsErr, redSnap.storageErr, redSnap.fleetErr,
		} {
			for _, sec := range secrets {
				if strings.Contains(field, sec) {
					t.Errorf("privacy=%d redacted snapshot field leaked %q: %q", level, sec, field)
				}
			}
		}
	}
}

func TestTuiVerifier7Regressions(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC).Unix()
	today := time.Unix(now, 0).Format("2006-01-02")
	localRL := UsageRollup{
		Version:     usageRollupVersion,
		GeneratedAt: now - 30,
		Host:        "local-dev",
		Daily: []UsageRollupRow{
			{Day: today, Kind: "claude", Model: "claude-opus-4-6", Repo: "agent-coord", Input: 1000, Output: 500, Turns: 2, Cost: 0.2, HasCost: true},
		},
		Last24h: []UsageRollupRow{
			{Day: today, Kind: "claude", Model: "claude-opus-4-6", Repo: "agent-coord", Input: 1000, Output: 500, Turns: 2, Cost: 0.2, HasCost: true},
		},
	}

	t.Run("navChanged-fastpath-schedules-resync-for-unloaded-fleet-sessions-jobs", func(t *testing.T) {
		// Case A: User toggled Local -> Fleet while a local usage refresh was in flight.
		m := newColdTestModel(now, true, []string{"local", "peer-a"})
		m.tab = tuiTabUsage
		m.localRollup = &localRL
		m.snap.loadedFleet = false
		var lastScan int64
		m.applyUsageMsg(tuiUsageMsg{
			seq:         1,
			by:          "agent",
			sinceLbl:    "7d",
			fleet:       false, // in-flight refresh was for Local; user toggled to Fleet
			localRollup: &localRL,
			now:         now,
		}, 1, &lastScan)
		if !m.usageNeedsResync {
			t.Fatal("expected usageNeedsResync=true when navChanged hits rollup fast-path with fleetEnabled && !loadedFleet")
		}

		// Case B: User changed window on 4:Sessions while a 7d refresh was in flight.
		mSess := newColdTestModel(now, false, []string{"local"})
		mSess.tab = tuiTabSessions
		mSess.winIdx = 2 // 30d
		mSess.localRollup = &localRL
		mSess.applyUsageMsg(tuiUsageMsg{
			seq:         1,
			by:          "agent",
			sinceLbl:    "7d",
			fleet:       false,
			localRollup: &localRL,
			now:         now,
		}, 1, &lastScan)
		if !mSess.usageNeedsResync {
			t.Fatal("expected usageNeedsResync=true when navChanged hits rollup fast-path on 4:Sessions with mismatched linkedSince")
		}

		// Case C: User changed window on 5:Jobs while a 7d refresh was in flight.
		mJobs := newColdTestModel(now, false, []string{"local"})
		mJobs.tab = tuiTabLeases
		mJobs.winIdx = 2 // 30d
		mJobs.localRollup = &localRL
		mJobs.applyUsageMsg(tuiUsageMsg{
			seq:         1,
			by:          "agent",
			sinceLbl:    "7d",
			fleet:       false,
			localRollup: &localRL,
			now:         now,
		}, 1, &lastScan)
		if !mJobs.usageNeedsResync {
			t.Fatal("expected usageNeedsResync=true when navChanged hits rollup fast-path on 5:Jobs with mismatched jobsSince")
		}
	})

	t.Run("overview-active-header-shows-error-not-loading-after-timeout", func(t *testing.T) {
		m := newColdTestModel(now, false, []string{"local"})
		m.snap.loadedStatus = true
		m.snap.status = map[string]any{
			"capacity": map[string]any{"cores": 12.0, "mem": float64(64 * GiB)},
			"free":     map[string]any{"cores": 12.0, "mem": float64(64 * GiB)},
			"leases":   []any{},
		}
		var lastScan int64
		m.applyUsageMsg(tuiUsageMsg{
			seq:      1,
			sinceLbl: "7d",
			timedOut: true,
			errMsg:   "refresh timed out after 8s",
			fleet:    false,
		}, 1, &lastScan)

		m.tab = tuiTabOverview
		plain := stripANSI(m.renderFrame(150, 42, false))
		var activeHeader string
		for _, ln := range strings.Split(plain, "\n") {
			if strings.Contains(ln, "Active Leases & Live Sessions") {
				activeHeader = ln
				break
			}
		}
		if activeHeader == "" {
			t.Fatalf("could not find Active Leases & Live Sessions header in:\n%s", plain)
		}
		if strings.Contains(activeHeader, "loading") {
			t.Errorf("Active header must NOT show 'loading' above timeout error body: %q", activeHeader)
		}
		if !strings.Contains(activeHeader, "error") {
			t.Errorf("Active header should show 'error' on timeout: %q", activeHeader)
		}
		if !strings.Contains(plain, "refresh timed out after 8s") {
			t.Errorf("Active body should show timeout error:\n%s", plain)
		}
	})

	t.Run("jobs-tab-excludes-stale-recent-jobs-when-leases-active-and-jobs-pending", func(t *testing.T) {
		m := sampleTuiModel(now)
		m.tab = tuiTabLeases
		m.snap.status = map[string]any{
			"capacity": map[string]any{"cores": 12.0, "mem": float64(64 * GiB)},
			"free":     map[string]any{"cores": 8.0, "mem": float64(56 * GiB)},
			"leases": []any{
				map[string]any{"id": "L101", "agent": "claude-1", "cores": 4.0, "mem": float64(8 * GiB), "label": "active job"},
			},
		}
		m.snap.recentJobs = []TuiJobSummary{
			{ID: "J-old-1", Agent: "claude-1", State: "DONE", Label: "stale 7d job"},
			{ID: "J-old-2", Agent: "codex-1", State: "DONE", Label: "stale 7d job 2"},
		}
		m.snap.loadedJobs = true
		m.snap.jobsSince = "7d"
		// Switch window to 30d -> jobsSince ("7d") no longer matches current scope ("30d"), so recentJobs are unrendered.
		m.winIdx = 2 // 30d
		if rc := m.rowCount(tuiTabLeases); rc != 1 {
			t.Fatalf("rowCount(tuiTabLeases) with 1 active lease and out-of-scope recentJobs = %d, want 1", rc)
		}
		m.cursor[tuiTabLeases] = 1 // index that used to point at stale J-old-1
		if _, ok := m.selectedJobSummary(); ok {
			t.Fatal("selectedJobSummary() must NOT return an unrendered out-of-scope recent job")
		}
		m.cursor[tuiTabLeases] = 0
		got, ok := m.selectedJobSummary()
		if !ok || got.ID != "L101" {
			t.Fatalf("selectedJobSummary() at index 0 = (%+v, %v), want active lease L101", got, ok)
		}
	})
}

func TestTuiCopilotReviewRegressions(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC).Unix()
	today := time.Unix(now, 0).Format("2006-01-02")

	t.Run("partial-fleet-error-propagates-to-empty-panels-and-labels-nonempty", func(t *testing.T) {
		m := newColdTestModel(now, true, []string{"local", "peer-a"})
		m.refreshingFleet = false
		m.refreshingUsage = false
		m.refreshingStatus = false
		m.refreshingQuota = false
		m.refreshingOrgCredits = false
		m.snap.loadedFleet = true
		m.snap.loadedStatus = true
		m.snap.loadedUsage = true
		m.snap.loadedLive = true
		m.snap.loadedLinked = true
		m.snap.linkedSince = "7d"
		m.snap.linkedFleet = true
		m.snap.loadedJobs = true
		m.snap.jobsSince = "7d"
		m.snap.jobsFleet = true
		m.snap.fleet = &FleetSnapshot{
			Hosts: []FleetHostSummary{
				{Host: "local-dev", Local: true, Online: true},
				{Host: "peer-a", Online: false, Error: "ssh refused"},
			},
		}
		_, m.snap.fleetErr = summarizeFleetErrors(m.snap.fleet)

		// Empty Sessions and Usage by PR MUST show fleet error, NEVER true empty!
		m.tab = tuiTabSessions
		sessPlain := stripANSI(m.renderFrame(150, 42, false))
		if !strings.Contains(sessPlain, "ssh refused") || strings.Contains(sessPlain, "No linked sessions") {
			t.Errorf("partial fleet error with 0 sessions must show error, not empty:\n%s", sessPlain)
		}
		m.tab = tuiTabUsage
		m.groupIdx = tuiUsageGroupIndex("pr") // pr
		prPlain := stripANSI(m.renderFrame(150, 42, false))
		if !strings.Contains(prPlain, "ssh refused") || strings.Contains(prPlain, "No linked PRs") {
			t.Errorf("partial fleet error with 0 PRs must show error, not empty:\n%s", prPlain)
		}

		// With an online session present, keep the row AND label partial · err!
		m.snap.linked.Sessions = []LinkedSession{{Kind: "claude", Session: "s1", Repo: "agent-coord", Host: "local-dev", LastTS: now - 30}}
		m.tab = tuiTabSessions
		sessNonEmpty := stripANSI(m.renderFrame(150, 42, false))
		if !strings.Contains(sessNonEmpty, "agent-coord") || !strings.Contains(sessNonEmpty, "partial · err") {
			t.Errorf("partial fleet error with online session must keep row and show partial · err:\n%s", sessNonEmpty)
		}
	})

	t.Run("rollup-recompute-preserves-prior-timeout-usageErr", func(t *testing.T) {
		m := sampleTuiModel(now)
		m.localRollup = &UsageRollup{
			Version:     usageRollupVersion,
			GeneratedAt: now - 60,
			Host:        "test-host",
			Daily: []UsageRollupRow{
				{Day: today, Kind: "claude", Model: "claude-opus-4-6", Repo: "agent-coord", Input: 5000, Output: 2000, Turns: 4, Cost: 0.50, HasCost: true},
			},
		}
		m.snap.usageErr = "refresh timed out after 8s"
		m.groupIdx = tuiUsageGroupIndex("model") // model
		if !m.recomputeUsageFromRollups(now) {
			t.Fatal("expected recomputeUsageFromRollups to succeed")
		}
		if m.snap.usageErr != "refresh timed out after 8s" {
			t.Fatalf("recomputeUsageFromRollups cleared usageErr: got %q", m.snap.usageErr)
		}
	})

	t.Run("nonempty-sessions-and-usage-by-pr-show-stale-err-even-when-paginated", func(t *testing.T) {
		m := sampleTuiModel(now)
		m.snap.linkedErr = "refresh timed out after 8s"
		// Populate enough rows to force pagination at height=24.
		m.snap.linked.Sessions = nil
		m.snap.linked.PRs = nil
		for i := 0; i < 30; i++ {
			m.snap.linked.Sessions = append(m.snap.linked.Sessions, LinkedSession{
				Kind: "claude", Session: fmt.Sprintf("sess-%02d", i), Repo: "agent-coord", LastTS: now - int64(i*60),
			})
			m.snap.linked.PRs = append(m.snap.linked.PRs, LinkedPR{
				Key: fmt.Sprintf("agent-coord#%d", i+1), Stage: "ready", SessionCount: 1, Title: "PR title",
			})
		}

		m.tab = tuiTabSessions
		sessFrame := m.renderFrame(130, 24, false)
		assertAgentCoordFrameGeometry(t, sessFrame, 130, 24, "paginated-stale-sessions")
		sessPlain := stripANSI(sessFrame)
		if !strings.Contains(sessPlain, "stale · err") || !strings.Contains(sessPlain, "refresh timed out") {
			t.Errorf("paginated stale Sessions should show stale · err and error banner:\n%s", sessPlain)
		}

		m.tab = tuiTabUsage
		m.groupIdx = tuiUsageGroupIndex("pr") // pr
		prFrame := m.renderFrame(130, 24, false)
		assertAgentCoordFrameGeometry(t, prFrame, 130, 24, "paginated-stale-pr")
		prPlain := stripANSI(prFrame)
		if !strings.Contains(prPlain, "stale · err") || !strings.Contains(prPlain, "refresh timed out") {
			t.Errorf("paginated stale Usage by PR should show stale · err and error banner:\n%s", prPlain)
		}
	})

	t.Run("jobview-nonempty-assoc-labels-loading-and-stale-err", func(t *testing.T) {
		pal := makeTuiPalette(false)
		job := TuiJobSummary{ID: "L900", Agent: "claude-1", Repo: "agent-coord", Label: "go test", ResCores: 4, ResMemBytes: 8 * GiB, StartTS: now - 300}
		series := &TuiJobSeries{Loaded: true}
		linked := []TuiJobLinkedSession{
			{Session: LinkedSession{Kind: "claude", Session: "sess-1", Repo: "agent-coord", Model: "claude-opus-4-6"}, MatchKind: "direct"},
		}

		loadLines := RenderFullScreenJobViewWithState(job, series, linked, "dev-box", 130, 34, &TuiJobViewState{LinkedLoading: true}, pal, nil)
		loadPlain := stripANSI(strings.Join(loadLines, "\n"))
		if !strings.Contains(loadPlain, "cached · loading") || !strings.Contains(loadPlain, "sess-1") {
			t.Errorf("JobView nonempty assoc while LinkedLoading should keep row and label cached · loading:\n%s", loadPlain)
		}

		errLines := RenderFullScreenJobViewWithState(job, series, linked, "dev-box", 130, 34, &TuiJobViewState{LinkedErr: "refresh timed out after 8s"}, pal, nil)
		errPlain := stripANSI(strings.Join(errLines, "\n"))
		if !strings.Contains(errPlain, "stale · err") || !strings.Contains(errPlain, "refresh timed out") || !strings.Contains(errPlain, "sess-1") {
			t.Errorf("JobView nonempty assoc with LinkedErr should keep row and show stale · err:\n%s", errPlain)
		}
	})
}
