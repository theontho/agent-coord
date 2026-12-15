package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func costSepFloatPtr(v float64) *float64 { return &v }

func buildCostSeparationModel(now int64, withPrice bool, currency string) *tuiModel {
	if currency == "" {
		currency = "$"
	}
	day := time.Unix(now, 0).UTC().Format("2006-01-02")

	bsMap := map[string]any{
		"connected": true,
		"wall_w":    42.5,
		"pkg_w":     28.0,
	}
	if withPrice {
		bsMap["price_per_kwh"] = 0.24
		bsMap["currency"] = currency
	}

	jobCost1 := 0.0
	jobCost2 := 0.0
	leaseCost := 0.0
	if withPrice {
		jobCost1 = 0.2995
		jobCost2 = 0.0018
		leaseCost = 0.0120
	}

	recentJobs := []TuiJobSummary{
		{
			ID:            "L101",
			Host:          "dev-box",
			Label:         "cargo test --workspace",
			Agent:         "wt-cost",
			Repo:          "agent-coord",
			State:         "DONE",
			StartTS:       now - 1800,
			EndTS:         now - 1200,
			WallSec:       600,
			ResCores:      4,
			ResMemBytes:   8 * GiB,
			CoresAvg:      3.2,
			CoresMax:      4.0,
			MemPeakBytes:  5 * GiB,
			EnergyCPUWh:   1200.0,
			EnergyGPUWh:   48.0,
			EnergyTotalWh: 1248.0,
			WattsAvg:      74.9,
			CostUSD:       jobCost1,
			PowerCostUSD:  jobCost1,
			Currency:      currency,
		},
		{
			ID:            "L102",
			Host:          "dev-box",
			Label:         "go test ./...",
			Agent:         "wt-cost",
			Repo:          "agent-coord",
			State:         "DONE",
			StartTS:       now - 600,
			EndTS:         now - 226,
			WallSec:       374,
			ResCores:      4,
			ResMemBytes:   4 * GiB,
			CoresAvg:      2.8,
			CoresMax:      4.0,
			MemPeakBytes:  2 * GiB,
			EnergyCPUWh:   3.32,
			EnergyGPUWh:   0.0,
			EnergyTotalWh: 3.32,
			WattsAvg:      32.0,
			CostUSD:       jobCost2,
			PowerCostUSD:  jobCost2,
			Currency:      currency,
		},
	}

	activeLease := map[string]any{
		"id":        "L200",
		"agent":     "wt-live",
		"project":   "agent-coord",
		"label":     "pytest -q",
		"cores":     2.0,
		"mem":       float64(4 * GiB),
		"mem_used":  float64(2 * GiB),
		"granted":   float64(now - 300),
		"watts":     55.0,
		"energy_wh": 50.0,
	}
	if withPrice {
		activeLease["cost_usd"] = leaseCost
		activeLease["power_cost_usd"] = leaseCost
		activeLease["currency"] = currency
	}

	sess := LinkedSession{
		Host:          "dev-box",
		Kind:          "claude",
		Session:       "sess-cost-001",
		Repo:          "agent-coord",
		Branch:        "feat-cost-sep",
		Model:         "claude-opus-4-6",
		FirstTS:       now - 3600,
		LastTS:        now - 100,
		OwnUsage:      TokenUsage{Input: 100_000, Output: 50_000, CacheRead: 800_000_000, Turns: 40, Cost: costSepFloatPtr(200.00)},
		SubagentCount: 1,
		SubagentUsage: TokenUsage{Input: 40_000, Output: 20_000, CacheRead: 133_200_000, Turns: 12, Cost: costSepFloatPtr(73.66)},
		TotalUsage:    TokenUsage{Input: 140_000, Output: 70_000, CacheRead: 933_200_000, Turns: 52, Cost: costSepFloatPtr(273.66)},
		Subagents: []LinkedSubagent{
			{
				Session: "sub-001",
				Model:   "claude-sonnet-4-5",
				FirstTS: now - 3000,
				LastTS:  now - 500,
				Usage:   TokenUsage{Input: 40_000, Output: 20_000, CacheRead: 133_200_000, Turns: 12, Cost: costSepFloatPtr(73.66)},
			},
		},
		CoordJobCount:  1,
		CoordCoreSec:   1496,
		CoordEnergyWh:  3.32,
		CoordPowerCost: jobCost2,
		CoordCurrency:  currency,
		CoordJobs: []LinkedCoordJob{
			{
				ID:           "L102",
				Host:         "dev-box",
				Agent:        "wt-cost",
				Label:        "go test ./...",
				Repo:         "agent-coord",
				Cores:        4,
				Mem:          4 * GiB,
				RunSec:       374,
				EndedAt:      now - 226,
				EnergyWh:     3.32,
				PowerCostUSD: jobCost2,
				Currency:     currency,
			},
		},
		LinkedPRs: []string{"agent-coord#99"},
	}

	m := newTuiModel(&Args{}, &ElasticConfig{})
	m.fleetEnabled = false
	m.fleetPeers = nil
	m.chartByCost = true
	m.snap = tuiSnapshot{
		now:                 now,
		host:                "dev-box",
		loadedStatus:        true,
		loadedUsage:         true,
		loadedLive:          true,
		loadedJobs:          true,
		loadedLinked:        true,
		loadedQuotas:        true,
		loadedOrgCredits:    true,
		loadedProvAnalytics: true,
		loadedBedside:       true,
		usageSince:          "7d",
		usageBy:             "agent",
		jobsSince:           "7d",
		linkedSince:         "7d",
		bedsideSince:        "7d",
		status: map[string]any{
			"capacity":  map[string]any{"cores": 12.0, "mem": float64(64 * GiB)},
			"free":      map[string]any{"cores": 10.0, "mem": float64(48 * GiB)},
			"available": float64(48 * GiB),
			"load":      []any{1.2, 1.0, 0.8},
			"leases":    []any{activeLease},
			"queue":     []any{},
			"locks":     []any{},
			"bedside":   bsMap,
		},
		usage: UsageReport{
			SinceSec: 7 * 86400,
			By:       "agent",
			Rows: []UsageRow{
				{Key: "claude", Input: 140_000, Output: 70_000, CacheRead: 933_200_000, Total: 933_410_000, Turns: 52, Cost: costSepFloatPtr(273.66), TokenCostUSD: costSepFloatPtr(273.66)},
			},
			Totals: UsageRow{Key: "total", Input: 140_000, Output: 70_000, CacheRead: 933_200_000, Total: 933_410_000, Turns: 52, Cost: costSepFloatPtr(273.66), TokenCostUSD: costSepFloatPtr(273.66)},
		},
		allAnalytics: ProviderAnalyticsSummary{
			Provider:         "all",
			Window30dTokens:  933_410_000,
			Window30dCost:    273.66,
			Window30dHasCost: true,
			Daily: []DailyPoint{
				{Date: day, Tokens: 933_410_000, Turns: 52, Cost: 273.66, HasCost: true, TopModel: "claude-opus-4-6", TopModelTokens: 800_000_000, TopModelCost: 200.00},
			},
		},
		provAnalytics: map[string]ProviderAnalyticsSummary{
			"claude": {
				Provider:         "claude",
				Window30dTokens:  933_410_000,
				Window30dCost:    273.66,
				Window30dHasCost: true,
				Today:            DailyPoint{Date: day, Tokens: 933_410_000, Cost: 273.66, HasCost: true},
				Daily:            []DailyPoint{{Date: day, Tokens: 933_410_000, Cost: 273.66, HasCost: true}},
			},
		},
		quotas: []AccountQuota{
			{
				Name:      "claude-max",
				Provider:  "claude",
				Plan:      "max",
				Status:    "ok",
				Source:    "oauth",
				FetchedAt: now - 30,
				Windows:   []QuotaWindow{{Name: "5h", Used: 25, Remaining: 75, ResetsAt: now + 3600}},
			},
		},
		quotaAt: now - 30,
		orgCredits: &OrgCreditReport{
			FetchedAt:    now - 30,
			TotalUsedUSD: 150.00,
			TotalRemUSD:  350.00,
			Accounts: []OrgCreditAccount{
				{
					Name:         "claude-org",
					Provider:     "claude",
					Org:          "Acme",
					Status:       "ok",
					Source:       "admin-api",
					UsedUSD:      150.00,
					RemainingUSD: 350.00,
					GrantUSD:     500.00,
					PeriodLabel:  "30d",
					FetchedAt:    now - 30,
				},
			},
		},
		linked: LinkedUsageReport{
			SinceSec: 7 * 86400,
			Sessions: []LinkedSession{sess},
			PRs: []LinkedPR{
				{
					Key:            "agent-coord#99",
					Project:        "agent-coord",
					Number:         99,
					Title:          "Separate token cost from power cost",
					Stage:          "review",
					SessionCount:   1,
					SubagentCount:  1,
					Usage:          sess.TotalUsage,
					CoordJobCount:  1,
					CoordCoreSec:   1496,
					CoordEnergyWh:  3.32,
					CoordPowerCost: jobCost2,
					CoordCurrency:  currency,
				},
			},
		},
		recentJobs: recentJobs,
		bedsideDS:  &BedsideDataset{BucketCount: 12},
		bedsideRows: []BedsideCompareRow{
			{Agent: "claude", CoordTotal: 933_410_000, BedsideTotal: 933_410_000, CoordCost: costSepFloatPtr(273.66), BedsideCost: costSepFloatPtr(273.66)},
		},
	}
	return m
}

func TestCostSeparation_OverviewTab(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC).Unix()

	// 1. With electricity pricing configured: Token cost and Power cost are
	// strictly separated and never blended ($273.66 != $273.97).
	m := buildCostSeparationModel(now, true, "$")
	m.tab = tuiTabOverview
	for _, sz := range [][2]int{{150, 42}, {44, 24}} {
		frame := stripANSI(m.renderFrame(sz[0], sz[1], false))
		assertTuiBoxBordersAligned(t, fmt.Sprintf("overview %dx%d", sz[0], sz[1]), frame, sz[0], sz[1])
		if sz[0] < 48 {
			if !strings.Contains(frame, "tok $274") {
				t.Fatalf("overview %dx%d missing compact token cost label:\n%s", sz[0], sz[1], frame)
			}
		} else if !strings.Contains(frame, "tok $273.66") {
			t.Fatalf("overview %dx%d missing explicit token cost label:\n%s", sz[0], sz[1], frame)
		}
		if !strings.Contains(frame, "pwr $0.31") {
			t.Fatalf("overview %dx%d missing explicit power cost label (expected pwr $0.31 from 0.2995+0.0018+0.0120):\n%s", sz[0], sz[1], frame)
		}
		if strings.Contains(frame, "$273.97") {
			t.Fatalf("overview %dx%d must NEVER blend token cost and power cost:\n%s", sz[0], sz[1], frame)
		}
	}
	wide := stripANSI(m.renderFrame(150, 42, false))
	for _, want := range []string{"tok $273.66", "Power cost (7d): pwr $0.31 (1.30 kWh)"} {
		if !strings.Contains(wide, want) {
			t.Fatalf("overview wide missing %q:\n%s", want, wide)
		}
	}

	// 2. Without electricity pricing configured: show kWh without fake $0.00!
	mNoPrice := buildCostSeparationModel(now, false, "$")
	mNoPrice.tab = tuiTabOverview
	wideNoPrice := stripANSI(mNoPrice.renderFrame(150, 42, false))
	if !strings.Contains(wideNoPrice, "Power (7d): 1.30 kWh") {
		t.Fatalf("overview unpriced missing energy readout:\n%s", wideNoPrice)
	}
	if strings.Contains(wideNoPrice, "pwr $0.00") || strings.Contains(wideNoPrice, "Power cost") {
		t.Fatalf("overview unpriced must NOT fabricate $0.00 power cost:\n%s", wideNoPrice)
	}
}

func TestCostSeparation_UsageTabAndDailyInspect(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC).Unix()
	m := buildCostSeparationModel(now, true, "$")
	m.tab = tuiTabUsage
	m.trendDayIdx = 0
	m.detailOpen[tuiTabUsage] = true
	m.showBedside = true

	for _, sz := range [][2]int{{150, 42}, {90, 28}, {44, 24}} {
		frame := stripANSI(m.renderFrame(sz[0], sz[1], false))
		assertTuiBoxBordersAligned(t, fmt.Sprintf("usage %dx%d", sz[0], sz[1]), frame, sz[0], sz[1])
		if !strings.Contains(frame, "TOK_COST") {
			t.Fatalf("usage %dx%d missing TOK_COST header:\n%s", sz[0], sz[1], frame)
		}
		if strings.Contains(frame, "EST_COST") {
			t.Fatalf("usage %dx%d still has ambiguous EST_COST header:\n%s", sz[0], sz[1], frame)
		}
		if !strings.Contains(frame, "Power: 1.30 kWh ($0.31)") {
			t.Fatalf("usage %dx%d missing explicit Power: X.XX kWh ($Y.YY) line:\n%s", sz[0], sz[1], frame)
		}
		if strings.Contains(frame, "$273.97") {
			t.Fatalf("usage %dx%d must never sum token and power costs:\n%s", sz[0], sz[1], frame)
		}
	}

	wide := stripANSI(m.renderFrame(150, 42, false))
	for _, want := range []string{
		"tok $273.66",
		"30-Day Daily Trend — Token Spend",
		"tok spend (c:toggle)",
		"top: claude-opus-4-6 (tok $200.00)",
		"Token cost: $273.66",
		"AC_TOK$",
		"BS_TOK$",
	} {
		if !strings.Contains(wide, want) {
			t.Fatalf("usage wide missing %q:\n%s", want, wide)
		}
	}

	// Usage by PR also uses TOK_COST and separates linked jobs power cost in PR Details.
	for i, g := range tuiUsageGroups {
		if g == "pr" {
			m.groupIdx = i
			break
		}
	}
	prFrame := stripANSI(m.renderFrame(150, 42, false))
	for _, want := range []string{"TOK_COST", "tok $273.66", "Power (linked jobs): pwr $0.0018 (3.32Wh)"} {
		if !strings.Contains(prFrame, want) {
			t.Fatalf("usage-by-pr missing %q:\n%s", want, prFrame)
		}
	}
	if strings.Contains(prFrame, "EST_COST") {
		t.Fatalf("usage-by-pr still has ambiguous EST_COST:\n%s", prFrame)
	}
}

func TestCostSeparation_QuotasSessionsAndJobsTabs(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC).Unix()
	m := buildCostSeparationModel(now, true, "$")

	// 3:Quotas & Org Credit Details
	m.tab = tuiTabQuotas
	m.detailOpen[tuiTabQuotas] = true
	m.cursor[tuiTabQuotas] = 0
	qFrame := stripANSI(m.renderFrame(150, 42, false))
	assertTuiBoxBordersAligned(t, "quotas 150x42", qFrame, 150, 42)
	for _, want := range []string{"30d Token Spend:", "tok $273.66", "credits used $150.00 │ rem $350.00"} {
		if !strings.Contains(qFrame, want) {
			t.Fatalf("quotas drawer missing %q:\n%s", want, qFrame)
		}
	}
	// Select Org Credits row (index 1) to inspect Org Credit Details.
	m.cursor[tuiTabQuotas] = 1
	ocFrame := stripANSI(m.renderFrame(150, 42, false))
	assertTuiBoxBordersAligned(t, "org credits 150x42", ocFrame, 150, 42)
	for _, want := range []string{"Credits Used:", "30d Token Spend:", "tok $273.66"} {
		if !strings.Contains(ocFrame, want) {
			t.Fatalf("org credit details missing %q:\n%s", want, ocFrame)
		}
	}

	// 4:Sessions tab
	m.tab = tuiTabSessions
	m.detailOpen[tuiTabSessions] = true
	sFrame := stripANSI(m.renderFrame(150, 42, false))
	assertTuiBoxBordersAligned(t, "sessions 150x42", sFrame, 150, 42)
	for _, want := range []string{"TOK_COST", "PWR_COST", "$273.66", "$0.0018", "Power (linked jobs): pwr $0.0018 (3.32Wh)"} {
		if !strings.Contains(sFrame, want) {
			t.Fatalf("sessions tab missing %q:\n%s", want, sFrame)
		}
	}
	if strings.Contains(sFrame, "EST_COST") || strings.Contains(sFrame, "$273.6618") {
		t.Fatalf("sessions tab has EST_COST or blended cost:\n%s", sFrame)
	}

	// 5:Jobs tab
	m.tab = tuiTabLeases
	m.detailOpen[tuiTabLeases] = true
	m.cursor[tuiTabLeases] = 1 // completed job L101
	jFrame := stripANSI(m.renderFrame(150, 42, false))
	assertTuiBoxBordersAligned(t, "jobs 150x42", jFrame, 150, 42)
	for _, want := range []string{"ENERGY", "PWR_COST", "3.32Wh", "$0.0018", "Power cost: $0.30"} {
		if !strings.Contains(jFrame, want) {
			t.Fatalf("jobs tab missing %q:\n%s", want, jFrame)
		}
	}
	// Active lease details (index 0) also show Power cost separately.
	m.cursor[tuiTabLeases] = 0
	lFrame := stripANSI(m.renderFrame(150, 42, false))
	if !strings.Contains(lFrame, "Power cost: $0.01") {
		t.Fatalf("active lease details missing Power cost:\n%s", lFrame)
	}
}

func TestCostSeparation_SessionViewAndJobView(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC).Unix()
	m := buildCostSeparationModel(now, true, "$")
	sess := m.snap.linked.Sessions[0]

	ser := &TuiSessionSeries{
		SessionID:        sess.Session,
		Host:             "dev-box",
		Loaded:           true,
		StartTS:          sess.FirstTS,
		EndTS:            sess.LastTS,
		BucketSec:        300,
		BucketTS:         []int64{sess.FirstTS + 150, sess.FirstTS + 450, sess.LastTS - 150},
		TokensPerMin:     []float64{50000, 120000, 80000},
		PeakTokensPerMin: 120000,
		TotalTokens:      sess.TotalUsage.Total(),
		SpendPerHour:     []float64{12.0, 28.0, 18.0},
		PeakSpendPerHour: 28.0,
		SpendPerBucket:   []float64{2.50, 5.67, 3.10},
		TotalSpend:       273.66,
		HasCost:          true,
		Source:           "usage-buckets",
		HasHostTelemetry: true,
		HostStartTS:      sess.FirstTS,
		HostEndTS:        sess.LastTS + 1,
		HostStepSec:      1200,
		HostCPUCores:     []float64{2.0, 4.0, 3.0},
		HostCPUMax:       4.0,
		HostMemBytes:     []float64{float64(16 * GiB), float64(20 * GiB), float64(18 * GiB)},
		HostMemMaxBytes:  float64(20 * GiB),
		HostPowerW:       []float64{17.6, 42.0, 24.0},
		HostPowerMaxW:    42.0,
		HostPowerMetric:  "p.wall",
		HostEnergyWh:     248.0,
	}
	ApplyBedsidePricingToSessionSeries(ser, 0.5645, "$") // 0.248 kWh * 0.5645 ≈ $0.14

	st := DefaultSessionViewState()
	st.ScrubCol = 10
	st.ScrubPinned = true
	lines := RenderFullScreenSessionView(sess, ser, "dev-box", 150, 42, &st, makeTuiPalette(false), nil)
	plain := stripANSI(strings.Join(lines, "\n"))
	for _, want := range []string{
		"933.4M tok · tok $273.66 · pwr $0.14 (248.0Wh)",
		"c:tok$",
		"tok $",
		"pwr 17.6W ($0.0099/h)",
		"TOK_COST",
		"pwr $0.0018",
	} {
		if !strings.Contains(plain, want) {
			t.Fatalf("SessionView missing %q:\n%s", want, plain)
		}
	}
	if strings.Contains(plain, "$273.80") {
		t.Fatalf("SessionView blended token cost and power cost:\n%s", plain)
	}
	// Verify job row does NOT place power cost in TOK_COST column (must stay '-').
	for _, ln := range strings.Split(plain, "\n") {
		if strings.Contains(ln, "L102") && strings.Contains(ln, "go test") {
			idxPwr := strings.Index(ln, "pwr $0.0018")
			idxDash := strings.Index(ln, "       -        -")
			if idxPwr < 0 || idxDash < 0 {
				t.Fatalf("SessionView job row must put power cost in SPEC/INFO and keep TOKENS/TOK_COST as '-': %q", ln)
			}
		}
	}

	// Spend graph mode title explicitly says "token spend".
	st.Metric = "spend"
	spendPlain := stripANSI(strings.Join(RenderFullScreenSessionView(sess, ser, "dev-box", 150, 42, &st, makeTuiPalette(false), nil), "\n"))
	if !strings.Contains(spendPlain, "token spend ($/h)") {
		t.Fatalf("SessionView spend mode missing explicit 'token spend ($/h)' title:\n%s", spendPlain)
	}

	// Without price configured: show host 248.0Wh with NO fake $0.00!
	serUnpriced := *ser
	serUnpriced.HostHasPrice = false
	serUnpriced.HostPricePerKWh = 0
	serUnpriced.HostPowerCost = 0
	stUnpriced := DefaultSessionViewState()
	stUnpriced.ScrubCol = 10
	stUnpriced.ScrubPinned = true
	unpricedPlain := stripANSI(strings.Join(RenderFullScreenSessionView(sess, &serUnpriced, "dev-box", 150, 42, &stUnpriced, makeTuiPalette(false), nil), "\n"))
	if !strings.Contains(unpricedPlain, "host 248.0Wh") {
		t.Fatalf("SessionView unpriced missing 'host 248.0Wh':\n%s", unpricedPlain)
	}
	if strings.Contains(unpricedPlain, "pwr $0.00 ") || strings.Contains(unpricedPlain, "pwr $0.00)") ||
		strings.Contains(unpricedPlain, "$0.00/h") || strings.Contains(unpricedPlain, "$0.0000") {
		t.Fatalf("SessionView unpriced must NOT fabricate $0.00 power cost:\n%s", unpricedPlain)
	}

	// JobView with EUR currency symbol and associated sessions panel.
	jobEUR := m.snap.recentJobs[1]
	jobEUR.Currency = "€"
	jobSer := &TuiJobSeries{
		JobID:       jobEUR.ID,
		Host:        "dev-box",
		Loaded:      true,
		StartTS:     jobEUR.StartTS,
		EndTS:       jobEUR.EndTS,
		CPUCores:    []float64{1.5, 3.0, 2.5},
		CPUMax:      3.0,
		MemBytes:    []float64{float64(1 * GiB), float64(2 * GiB), 1.5 * float64(GiB)},
		MemMaxBytes: float64(2 * GiB),
		PowerW:      []float64{25.0, 40.0, 30.0},
		PowerMaxW:   40.0,
		PowerMetric: "p.wall",
	}
	assoc := FindSessionsForJob(jobEUR, m.snap.linked.Sessions)
	jSt := DefaultJobViewState()
	jLines := RenderFullScreenJobViewWithState(jobEUR, jobSer, assoc, "dev-box", 150, 42, &jSt, makeTuiPalette(false), nil)
	jPlain := stripANSI(strings.Join(jLines, "\n"))
	for _, want := range []string{
		"energy cpu 3.32Wh · gpu 0.00Wh · total 3.32Wh · power cost €0.0018",
		"TOK_COST",
		"$273.66",
	} {
		if !strings.Contains(jPlain, want) {
			t.Fatalf("JobView missing %q:\n%s", want, jPlain)
		}
	}
}

func TestCostSeparation_PrivacyLevel2RedactionAndBorders(t *testing.T) {
	// Unit checks for sub-cent USD and non-USD currency masking preserving exact visible width.
	cases := []struct {
		in   string
		leak []string
	}{
		{"│ energy total 3.32Wh · power cost $0.0018 │", []string{"0.0018", "$0."}},
		{"│ energy total 3.32Wh · power cost €0.0018 │", []string{"0.0018", "€0."}},
		{"│ 933.4M tok · tok $273.66 · pwr £0.14 (248.0Wh) │", []string{"273.66", "0.14"}},
		{"│ pwr 17.6W ($0.0042/h) · tok $5.67 │", []string{"0.0042", "5.67"}},
	}
	for _, tc := range cases {
		masked := tuiMaskMoneyLine(tc.in)
		if gotW, wantW := tuiVisibleWidth(masked), tuiVisibleWidth(tc.in); gotW != wantW {
			t.Fatalf("tuiMaskMoneyLine width shift for %q: got %d want %d (%q)", tc.in, gotW, wantW, masked)
		}
		for _, bad := range tc.leak {
			if strings.Contains(masked, bad) {
				t.Fatalf("tuiMaskMoneyLine leaked %q in %q", bad, masked)
			}
		}
	}

	// Full-frame privacy=2 checks across all 5 tabs + SessionView + JobView at 150x42 and 44x24.
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC).Unix()
	m := buildCostSeparationModel(now, true, "$")
	m.privacy = 2
	leaks := []string{"273.66", "200.00", "73.66", "0.0018", "0.2995", "0.31", "150.00", "350.00", "0.0099"}

	for _, tab := range []tuiTab{tuiTabOverview, tuiTabUsage, tuiTabQuotas, tuiTabSessions, tuiTabLeases} {
		m.tab = tab
		m.detailOpen[tab] = true
		for _, sz := range [][2]int{{150, 42}, {44, 24}} {
			frame := stripANSI(m.renderFrame(sz[0], sz[1], false))
			assertTuiBoxBordersAligned(t, fmt.Sprintf("priv2 tab=%d %dx%d", tab, sz[0], sz[1]), frame, sz[0], sz[1])
			for _, bad := range leaks {
				if strings.Contains(frame, bad) {
					t.Fatalf("priv2 tab=%d %dx%d leaked %q:\n%s", tab, sz[0], sz[1], bad, frame)
				}
			}
		}
	}

	// Full-screen SessionView and JobView at privacy=2 with EUR and USD power costs.
	sess := m.snap.linked.Sessions[0]
	ser := &TuiSessionSeries{
		SessionID:        sess.Session,
		Host:             "dev-box",
		Loaded:           true,
		StartTS:          sess.FirstTS,
		EndTS:            sess.LastTS,
		BucketSec:        300,
		BucketTS:         []int64{sess.FirstTS + 150, sess.LastTS - 150},
		TokensPerMin:     []float64{50000, 120000},
		PeakTokensPerMin: 120000,
		TotalTokens:      sess.TotalUsage.Total(),
		SpendPerHour:     []float64{12.0, 28.0},
		PeakSpendPerHour: 28.0,
		SpendPerBucket:   []float64{5.67, 3.10},
		TotalSpend:       273.66,
		HasCost:          true,
		HasHostTelemetry: true,
		HostStartTS:      sess.FirstTS,
		HostEndTS:        sess.LastTS + 1,
		HostStepSec:      1200,
		HostCPUCores:     []float64{2.0, 4.0},
		HostCPUMax:       4.0,
		HostPowerW:       []float64{17.6, 42.0},
		HostPowerMaxW:    42.0,
		HostEnergyWh:     248.0,
	}
	ApplyBedsidePricingToSessionSeries(ser, 0.5645, "€")

	for _, sz := range [][2]int{{150, 42}, {44, 24}} {
		st := DefaultSessionViewState()
		st.Privacy = 2
		st.ScrubCol = 5
		st.ScrubPinned = true
		sLines := RenderFullScreenSessionView(sess, ser, "dev-box", sz[0], sz[1], &st, makeTuiPalette(false), nil)
		for i, ln := range sLines {
			if vw := tuiVisibleWidth(ln); vw != sz[0] {
				t.Fatalf("SessionView priv2 %dx%d line %d width %d != %d", sz[0], sz[1], i, vw, sz[0])
			}
		}
		sPlain := stripANSI(strings.Join(sLines, "\n"))
		for _, bad := range append(leaks, "0.14", "5.67") {
			if strings.Contains(sPlain, bad) {
				t.Fatalf("SessionView priv2 %dx%d leaked %q:\n%s", sz[0], sz[1], bad, sPlain)
			}
		}

		jobEUR := m.snap.recentJobs[1]
		jobEUR.Currency = "€"
		jSt := DefaultJobViewState()
		jSt.Privacy = 2
		assoc := FindSessionsForJob(jobEUR, m.snap.linked.Sessions)
		jLines := RenderFullScreenJobViewWithState(jobEUR, &TuiJobSeries{JobID: jobEUR.ID, Loaded: true, PowerW: []float64{30, 40}, PowerMaxW: 40}, assoc, "dev-box", sz[0], sz[1], &jSt, makeTuiPalette(false), nil)
		for i, ln := range jLines {
			if vw := tuiVisibleWidth(ln); vw != sz[0] {
				t.Fatalf("JobView priv2 %dx%d line %d width %d != %d", sz[0], sz[1], i, vw, sz[0])
			}
		}
		jPlain := stripANSI(strings.Join(jLines, "\n"))
		for _, bad := range leaks {
			if strings.Contains(jPlain, bad) {
				t.Fatalf("JobView priv2 %dx%d leaked %q:\n%s", sz[0], sz[1], bad, jPlain)
			}
		}
	}
}

func TestCostSeparation_CLIFormattersAndJSONBackwardsCompat(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC).Unix()
	m := buildCostSeparationModel(now, true, "$")

	// Capture stdout from CLI printers.
	captureOut := func(fn func()) string {
		orig := stdout
		var buf bytes.Buffer
		stdout = &buf
		defer func() { stdout = orig }()
		fn()
		return buf.String()
	}

	// 1. agent-coord usage
	usageOut := captureOut(func() { printUsageReport(&m.snap.usage, false, false) })
	if !strings.Contains(usageOut, "TOK_COST") || strings.Contains(usageOut, "EST_COST") {
		t.Fatalf("printUsageReport header must use TOK_COST:\n%s", usageOut)
	}

	// 2. agent-coord usage --live
	liveRep := UsageReport{
		Live: []LiveAgentSession{
			{Kind: "claude", State: "working", Repo: "agent-coord", Model: "claude-opus-4-6", Usage: TokenUsage{Input: 1000, Output: 500, Cost: costSepFloatPtr(1.25)}},
		},
	}
	liveOut := captureOut(func() { printUsageReport(&liveRep, false, true) })
	if !strings.Contains(liveOut, "TOK_COST") {
		t.Fatalf("printUsageReport(live) header must use TOK_COST:\n%s", liveOut)
	}

	// 3. agent-coord usage --sessions (both TOK_COST and PWR_COST separated)
	sessOut := captureOut(func() { printLinkedSessions(m.snap.linked.Sessions) })
	for _, want := range []string{"TOK_COST", "PWR_COST", "$273.66", "$0.0018"} {
		if !strings.Contains(sessOut, want) {
			t.Fatalf("printLinkedSessions missing %q:\n%s", want, sessOut)
		}
	}

	// 4. agent-coord usage --by pr
	prOut := captureOut(func() { printLinkedPRs(m.snap.linked.PRs) })
	if !strings.Contains(prOut, "TOK_COST") || strings.Contains(prOut, "EST_COST") {
		t.Fatalf("printLinkedPRs header must use TOK_COST:\n%s", prOut)
	}

	// 5. agent-coord usage --bedside-compare
	cmpOut := captureOut(func() { printBedsideCompare(m.snap.bedsideDS, m.snap.bedsideRows) })
	if !strings.Contains(cmpOut, "AC_TOK$") || !strings.Contains(cmpOut, "BS_TOK$") {
		t.Fatalf("printBedsideCompare headers must use AC_TOK$/BS_TOK$:\n%s", cmpOut)
	}

	// 6. agent-coord fleet
	fleetOut := FormatFleetUsageTable(FleetSnapshot{
		Hosts: []FleetHostSummary{{Host: "dev-box", Local: true, Online: true, TotalTokens: 1000, TotalTurns: 2, TotalCost: costSepFloatPtr(1.50)}},
		Usage: m.snap.usage,
	})
	if !strings.Contains(fleetOut, "TOK_COST") || strings.Contains(fleetOut, "EST_COST") {
		t.Fatalf("FormatFleetUsageTable must use TOK_COST:\n%s", fleetOut)
	}

	// 7. Lease & history telemetry tags explicitly mark power cost as pwr.
	leaseTag := formatLeaseTelemetryTag(map[string]any{"watts": 42.0, "energy_wh": 3.32, "cost_usd": 0.0018, "currency": "$"})
	if !strings.Contains(leaseTag, "pwr $0.0018") {
		t.Fatalf("formatLeaseTelemetryTag missing 'pwr $0.0018': %q", leaseTag)
	}
	histParts := strings.Join(formatHistoryTelemetryParts(map[string]any{"watts_avg": 42.0, "energy_wh": 3.32, "cost_usd": 0.0018, "currency": "$"}), ", ")
	if !strings.Contains(histParts, "pwr $0.0018") {
		t.Fatalf("formatHistoryTelemetryParts missing 'pwr $0.0018': %q", histParts)
	}

	// 8. Backwards-compatible JSON keys: existing keys preserved + explicit keys populated.
	rowJSON, err := json.Marshal(m.snap.usage.Totals)
	if err != nil {
		t.Fatal(err)
	}
	var rowMap map[string]any
	if err := json.Unmarshal(rowJSON, &rowMap); err != nil {
		t.Fatal(err)
	}
	if !near(fv(rowMap["cost"]), 273.66) || !near(fv(rowMap["token_cost_usd"]), 273.66) {
		t.Fatalf("UsageRow JSON must keep cost and populate token_cost_usd: %s", string(rowJSON))
	}

	jobJSON, err := json.Marshal(m.snap.recentJobs[1])
	if err != nil {
		t.Fatal(err)
	}
	var jobMap map[string]any
	if err := json.Unmarshal(jobJSON, &jobMap); err != nil {
		t.Fatal(err)
	}
	if !near(fv(jobMap["cost_usd"]), 0.0018) || !near(fv(jobMap["power_cost_usd"]), 0.0018) {
		t.Fatalf("TuiJobSummary JSON must keep cost_usd and populate power_cost_usd: %s", string(jobJSON))
	}

	sumRows := summarizeJobs([]map[string]any{
		{"id": "L102", "lb": "go test", "as": "wt", "c": 4.0, "m": float64(4 * GiB), "r": 374.0, "w": 0.0, "ew": 3.32, "wa": 32.0, "cost": 0.0018, "cur": "$"},
	}, "label")
	if len(sumRows) != 1 || !near(fv(sumRows[0]["cost_total"]), 0.0018) || !near(fv(sumRows[0]["power_cost_total"]), 0.0018) {
		t.Fatalf("summarizeJobs must keep cost_total and populate power_cost_total: %+v", sumRows)
	}
}

func TestFleetBadgeExplicitHostWording(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC).Unix()
	m := buildCostSeparationModel(now, true, "$")
	m.fleetEnabled = true
	m.fleetPeers = []string{"local", "box-2", "box-3"}

	// Loading state (before fleet snapshot arrives)
	m.snap.loadedFleet = false
	m.snap.fleet = nil
	m.snap.fleetErr = ""
	if got := m.fleetBadgeText(false); got != "[FLEET · …/3 hosts]" {
		t.Fatalf("loading fleet badge: got %q, want [FLEET · …/3 hosts]", got)
	}
	if got := m.fleetBadgeText(true); got != "FLEET(…/3)" {
		t.Fatalf("compact loading fleet badge: got %q, want FLEET(…/3)", got)
	}
	m.snap.loadedFleet = true

	// Singular host
	m.snap.fleet = &FleetSnapshot{
		Hosts: []FleetHostSummary{{Host: "box-1", Local: true, Online: true}},
	}
	if got := m.fleetBadgeText(false); got != "[FLEET · 1 host]" {
		t.Fatalf("singular fleet badge: got %q, want [FLEET · 1 host]", got)
	}

	// Plural hosts
	m.snap.fleet = &FleetSnapshot{
		Hosts: []FleetHostSummary{
			{Host: "box-1", Local: true, Online: true},
			{Host: "box-2", Online: true},
			{Host: "box-3", Online: true},
		},
	}
	if got := m.fleetBadgeText(false); got != "[FLEET · 3 hosts]" {
		t.Fatalf("plural fleet badge: got %q, want [FLEET · 3 hosts]", got)
	}
	if got := m.fleetBadgeText(true); got != "FLEET(3)" {
		t.Fatalf("compact fleet badge: got %q, want FLEET(3)", got)
	}

	// Partial online hosts
	m.snap.fleet.Hosts[2].Online = false
	if got := m.fleetBadgeText(false); got != "[FLEET · 2/3 hosts]" {
		t.Fatalf("partial fleet badge: got %q, want [FLEET · 2/3 hosts]", got)
	}
	if got := m.fleetBadgeText(true); got != "FLEET(2/3)" {
		t.Fatalf("compact partial fleet badge: got %q, want FLEET(2/3)", got)
	}
}

func TestCostSeparation_RemoteBedsidePricingAppliedWithoutLocalLeakage(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC).Unix()
	origQuery := remoteBedsideHistoryQueryFn
	t.Cleanup(func() {
		remoteBedsideHistoryQueryFn = origQuery
		clearRemoteBedsideCache()
	})
	clearRemoteBedsideCache()

	// 1. Remote host WITH configured EUR electricity price: remote bedside pricing
	// populates HostPowerCost and HostCurrency on the remote session series.
	remoteBedsideHistoryQueryFn = func(ctx context.Context, sshTarget string, fromSec, toSec int64, step uint32, metrics []string) (*BedsideHistory, BedsideInfo, error) {
		hist := &BedsideHistory{
			Tier: "1m",
			Step: 60,
			Series: []BedsideHistorySeries{
				{
					Name: "p.wall",
					Buckets: []BedsideHistoryBucket{
						{Avg: 120.0, Valid: true},
						{Avg: 120.0, Valid: true},
					},
				},
			},
		}
		info := BedsideInfo{
			Host:        "remote-eu",
			Cores:       16,
			PricePerKWh: 0.30,
			HasPrice:    true,
			Currency:    "€",
		}
		return hist, info, nil
	}

	sess := LinkedSession{
		Host:       "remote-eu",
		Kind:       "claude",
		Session:    "sess-remote-eur",
		Repo:       "agent-coord",
		FirstTS:    now - 3600,
		LastTS:     now - 3480,
		TotalUsage: TokenUsage{Input: 100_000, Output: 50_000, Turns: 5, Cost: costSepFloatPtr(12.50)},
	}
	s := BuildSessionTimeSeriesWithPeers(context.Background(), nil, sess, 80, 0, 0, []string{"remote-eu"})
	if !s.HasHostTelemetry || !s.HostHasPrice || s.HostCurrency != "€" {
		t.Fatalf("expected remote EUR bedside pricing on series, got %+v", s)
	}
	if s.HostPowerCost <= 0 {
		t.Fatalf("expected positive remote HostPowerCost, got %v (energy=%v Wh)", s.HostPowerCost, s.HostEnergyWh)
	}
	pal := makeTuiPalette(false)
	st := DefaultSessionViewState()
	lines := RenderFullScreenSessionView(sess, &s, "remote-eu", 140, 36, &st, pal, nil)
	out := strings.Join(lines, "\n")
	if !strings.Contains(out, "tok $12.50") || !strings.Contains(out, "pwr €") {
		t.Fatalf("remote session view must separate tok $12.50 and remote pwr €:\n%s", out)
	}

	// 2. Remote host WITHOUT configured electricity price: must show Wh without fabricating $0.00.
	clearRemoteBedsideCache()
	remoteBedsideHistoryQueryFn = func(ctx context.Context, sshTarget string, fromSec, toSec int64, step uint32, metrics []string) (*BedsideHistory, BedsideInfo, error) {
		hist := &BedsideHistory{
			Tier: "1m",
			Step: 60,
			Series: []BedsideHistorySeries{
				{
					Name:    "p.wall",
					Buckets: []BedsideHistoryBucket{{Avg: 90.0, Valid: true}},
				},
			},
		}
		info := BedsideInfo{
			Host:     "remote-unpriced",
			Cores:    8,
			HasPrice: false,
		}
		return hist, info, nil
	}
	sess2 := sess
	sess2.Host = "remote-unpriced"
	sess2.Session = "sess-remote-unpriced"
	s2 := BuildSessionTimeSeriesWithPeers(context.Background(), nil, sess2, 80, 0, 0, []string{"remote-unpriced"})
	if s2.HostHasPrice || s2.HostPowerCost != 0 {
		t.Fatalf("unpriced remote host must not fabricate HostPowerCost, got %+v", s2)
	}
}

func TestCostSeparation_UTF8CurrencyColumnAlignment(t *testing.T) {
	// Verify rune-aware right-alignment for multi-byte currency symbols (€, £, ¥).
	for _, tc := range []struct {
		s    string
		w    int
		want int
	}{
		{"€0.30", 8, 8},
		{"€0.0018", 8, 8},
		{"£0.14", 9, 9},
		{"¥25", 8, 8},
		{"$0.30", 8, 8},
	} {
		got := padLeftRunes(tc.s, tc.w)
		if n := tuiVisibleWidth(got); n != tc.want {
			t.Fatalf("padLeftRunes(%q, %d) = %q visible width %d, want %d", tc.s, tc.w, got, n, tc.want)
		}
	}

	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC).Unix()
	m := buildCostSeparationModel(now, true, "€")

	// 4:Sessions PWR_COST column alignment with €
	m.tab = tuiTabSessions
	sessFrame := stripANSI(m.renderFrame(150, 42, false))
	assertTuiBoxBordersAligned(t, "sessions EUR 150x42", sessFrame, 150, 42)
	var hdrIdx, rowIdx int
	for _, ln := range strings.Split(sessFrame, "\n") {
		if strings.Contains(ln, "PWR_COST") && strings.Contains(ln, "PRS / SESSION") {
			hdrIdx = tuiVisibleWidth(ln[:strings.Index(ln, "PRS / SESSION")])
		}
		if strings.Contains(ln, "€0.0018") && strings.Contains(ln, "agent-coord#99") {
			rowIdx = tuiVisibleWidth(ln[:strings.Index(ln, "agent-coord#99")])
		}
	}
	if hdrIdx == 0 || hdrIdx != rowIdx {
		t.Fatalf("4:Sessions EUR column misaligned: header PRS col=%d, row PRS col=%d\n%s", hdrIdx, rowIdx, sessFrame)
	}

	// 5:Jobs PWR_COST column alignment with €
	m.tab = tuiTabLeases
	jobsFrame := stripANSI(m.renderFrame(150, 42, false))
	assertTuiBoxBordersAligned(t, "jobs EUR 150x42", jobsFrame, 150, 42)
	var jHdrIdx, jRowIdx int
	for _, ln := range strings.Split(jobsFrame, "\n") {
		if strings.Contains(ln, "PWR_COST") && strings.Contains(ln, "REPO / PROJECT") {
			jHdrIdx = tuiVisibleWidth(ln[:strings.Index(ln, "REPO / PROJECT")])
		}
		if strings.Contains(ln, "L102") && strings.Contains(ln, "€0.0018") {
			jRowIdx = tuiVisibleWidth(ln[:strings.Index(ln, "agent-coord")])
		}
	}
	if jHdrIdx == 0 || jHdrIdx != jRowIdx {
		t.Fatalf("5:Jobs EUR column misaligned: header REPO col=%d, row REPO col=%d\n%s", jHdrIdx, jRowIdx, jobsFrame)
	}

	// CLI printLinkedSessions PWR_COST column alignment with €
	var buf bytes.Buffer
	oldOut := stdout
	stdout = &buf
	printLinkedSessions(m.snap.linked.Sessions)
	stdout = oldOut
	cliOut := buf.String()
	var cHdrIdx, cRowIdx int
	for _, ln := range strings.Split(cliOut, "\n") {
		if strings.Contains(ln, "PWR_COST") && strings.Contains(ln, "JOBS") {
			cHdrIdx = tuiVisibleWidth(ln[:strings.Index(ln, "JOBS")])
		}
		if strings.Contains(ln, "€0.0018") && strings.Contains(ln, "agent-coord#99") {
			idx := strings.Index(ln, "€0.0018") + len("€0.0018")
			rest := ln[idx:]
			if pos := strings.Index(rest, "1"); pos >= 0 {
				cRowIdx = tuiVisibleWidth(ln[:idx+pos])
			}
		}
	}
	if cHdrIdx == 0 || cRowIdx < cHdrIdx {
		t.Fatalf("CLI printLinkedSessions EUR column misaligned: hdr JOBS col=%d, row JOBS col=%d\n%s", cHdrIdx, cRowIdx, cliOut)
	}
}

func TestCostSeparation_FleetPowerSummaryNoLocalLeakAndMixedCurrencies(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC).Unix()

	// Case 1: Fleet mode with local host included and local bedside price configured,
	// but ONLY an unpriced remote job has energy Wh. Local price must NOT leak onto remote Wh.
	m := buildCostSeparationModel(now, true, "$")
	m.fleetEnabled = true
	m.fleetPeers = []string{"local", "remote-unpriced"}
	m.snap.loadedFleet = true
	m.snap.jobsFleet = true
	m.snap.status["leases"] = []any{}
	m.snap.recentJobs = []TuiJobSummary{
		{
			ID:            "R1",
			Host:          "remote-unpriced",
			Label:         "remote-build",
			State:         "DONE",
			EnergyTotalWh: 500.0,
		},
	}
	wh, costTxt, hasCost := m.recentJobsPowerSummary()
	if !near(wh, 500.0) || hasCost || costTxt != "" {
		t.Fatalf("remote unpriced job must not inherit local bedside price: wh=%v cost=%q has=%v", wh, costTxt, hasCost)
	}

	// Case 2: Fleet mode with local unpriced job (100Wh) + remote unpriced job (500Wh).
	// Local fallback price ($0.24/kWh) applies ONLY to local 100Wh ($0.024 -> $0.02), not 600Wh ($0.14).
	m.snap.recentJobs = append(m.snap.recentJobs, TuiJobSummary{
		ID:            "L1",
		Host:          "dev-box",
		Label:         "local-build",
		State:         "DONE",
		EnergyTotalWh: 100.0,
	})
	wh, costTxt, hasCost = m.recentJobsPowerSummary()
	if !near(wh, 600.0) || !hasCost || costTxt != "$0.02" {
		t.Fatalf("local fallback must apply only to local 100Wh ($0.02), not remote 500Wh: wh=%v cost=%q has=%v", wh, costTxt, hasCost)
	}

	// Case 3: Fleet mode with mixed currencies ($ on local + € on remote).
	// Must NEVER silently sum $ + € into one $ figure; keep currencies distinct.
	m.snap.recentJobs = []TuiJobSummary{
		{
			ID:            "L-US",
			Host:          "dev-box",
			Label:         "us-job",
			State:         "DONE",
			EnergyTotalWh: 1000.0,
			CostUSD:       0.30,
			PowerCostUSD:  0.30,
			Currency:      "$",
		},
		{
			ID:            "R-EU",
			Host:          "remote-eu",
			Label:         "eu-job",
			State:         "DONE",
			EnergyTotalWh: 500.0,
			CostUSD:       0.15,
			PowerCostUSD:  0.15,
			Currency:      "€",
		},
	}
	wh, costTxt, hasCost = m.recentJobsPowerSummary()
	if !near(wh, 1500.0) || !hasCost || costTxt != "$0.30 + €0.15" {
		t.Fatalf("mixed fleet currencies must remain separated as '$0.30 + €0.15', got wh=%v cost=%q has=%v", wh, costTxt, hasCost)
	}
	if strings.Contains(costTxt, "0.45") {
		t.Fatalf("mixed currencies must never be summed to 0.45: %q", costTxt)
	}

	// Verify privacy=2 masks BOTH $0.30 and €0.15 cleanly without shifting borders.
	m.privacy = 2
	m.tab = tuiTabUsage
	m.snap.usageFleet = true
	m.snap.fleet = &FleetSnapshot{
		Hosts: []FleetHostSummary{
			{Host: "dev-box", Local: true, Online: true},
			{Host: "remote-eu", Online: true},
		},
	}
	frame := stripANSI(m.renderFrame(150, 42, false))
	assertTuiBoxBordersAligned(t, "fleet mixed-currency priv2 150x42", frame, 150, 42)
	if strings.Contains(frame, "0.30") || strings.Contains(frame, "0.15") {
		t.Fatalf("privacy=2 leaked mixed-currency power cost:\n%s", frame)
	}
}

func TestCostSeparation_CopilotReviewRegressions(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC).Unix()

	// 1. Privacy level 2 must NOT leak power costs for non-whitelisted currencies
	// like "CHF " or "₹" across Jobs table, JobView, Overview, Usage, Sessions, and SessionView.
	for _, cur := range []string{"CHF ", "₹"} {
		m := buildCostSeparationModel(now, true, cur)
		m.privacy = 2
		leaks := []string{"0.0018", "0.2995", "0.0120", "0.31", "273.66"}
		for _, tab := range []tuiTab{tuiTabOverview, tuiTabUsage, tuiTabSessions, tuiTabLeases} {
			m.tab = tab
			m.detailOpen[tab] = true
			frame := stripANSI(m.renderFrame(150, 42, false))
			assertTuiBoxBordersAligned(t, fmt.Sprintf("priv2 %q tab=%d", cur, tab), frame, 150, 42)
			for _, bad := range leaks {
				if strings.Contains(frame, bad) {
					t.Fatalf("privacy=2 (%q) tab=%d leaked %q:\n%s", cur, tab, bad, frame)
				}
			}
		}
		job := m.snap.recentJobs[1]
		jSt := DefaultJobViewState()
		jSt.Privacy = 2
		jLines := RenderFullScreenJobViewWithState(
			job,
			&TuiJobSeries{JobID: job.ID, Loaded: true, PowerW: []float64{30, 40}, PowerMaxW: 40},
			FindSessionsForJob(job, m.snap.linked.Sessions),
			"dev-box", 150, 42, &jSt, makeTuiPalette(false), nil,
		)
		jPlain := stripANSI(strings.Join(jLines, "\n"))
		for _, bad := range leaks {
			if strings.Contains(jPlain, bad) {
				t.Fatalf("JobView privacy=2 (%q) leaked %q:\n%s", cur, bad, jPlain)
			}
		}
	}

	// 2. Host-scoped lease ID deduplication: Host A completed L1 must NOT drop Host B active L1,
	// while a duplicate same-host active L1 IS deduplicated.
	m := buildCostSeparationModel(now, true, "$")
	m.fleetEnabled = true
	m.fleetPeers = []string{"local", "remote-b"}
	m.snap.loadedFleet = true
	m.snap.jobsFleet = true
	m.snap.status["leases"] = []any{}
	m.snap.fleet = &FleetSnapshot{
		Hosts: []FleetHostSummary{
			{Host: "dev-box", Local: true, Online: true},
			{Host: "remote-b", Online: true},
		},
		Leases: []map[string]any{
			{
				"id":             "L1",
				"host":           "dev-box",
				"energy_wh":      100.0,
				"cost_usd":       0.10,
				"power_cost_usd": 0.10,
				"currency":       "$",
			},
			{
				"id":             "L1",
				"host":           "remote-b",
				"energy_wh":      200.0,
				"cost_usd":       0.20,
				"power_cost_usd": 0.20,
				"currency":       "$",
			},
		},
	}
	m.snap.recentJobs = []TuiJobSummary{
		{
			ID:            "L1",
			Host:          "dev-box",
			State:         "DONE",
			EnergyTotalWh: 100.0,
			CostUSD:       0.10,
			PowerCostUSD:  0.10,
			Currency:      "$",
		},
	}
	wh, costTxt, hasCost := m.recentJobsPowerSummary()
	if !near(wh, 300.0) || !hasCost || costTxt != "$0.30" {
		t.Fatalf("host-scoped lease dedup failed: expected 300Wh / $0.30, got wh=%v cost=%q has=%v", wh, costTxt, hasCost)
	}

	// 3. Untruncated window totals (jobsPower) take precedence over truncated display slice.
	m2 := buildCostSeparationModel(now, true, "$")
	m2.snap.status["leases"] = []any{}
	m2.snap.jobsPower = &TuiPowerTotals{
		TotalWh:    3500.0,
		ByCurrency: map[string]float64{"$": 0.84},
		SeenJobKeys: map[string]bool{
			normalizeJobSeenKey("dev-box", "L101", "dev-box"): true,
		},
	}
	wh2, costTxt2, hasCost2 := m2.recentJobsPowerSummary()
	if !near(wh2, 3500.0) || !hasCost2 || costTxt2 != "$0.84" {
		t.Fatalf("expected untruncated jobsPower totals (3500Wh / $0.84), got wh=%v cost=%q has=%v", wh2, costTxt2, hasCost2)
	}

	// 4. parseFleetJobsJSONWithTotals preserves untruncated remote window totals.
	rawRemoteJobs := []byte(`{
		"jobs": [{"id": "L1", "ew": 10.0, "cost": 0.01, "cur": "$"}],
		"window_jobs_total": 85,
		"window_energy_wh": 2400.0,
		"window_power_cost_by_currency": {"$": 0.60}
	}`)
	rJobs, rTot := parseFleetJobsJSONWithTotals(rawRemoteJobs, "remote-box")
	if len(rJobs) != 1 || !near(rTot.TotalWh, 2400.0) || !near(rTot.ByCurrency["$"], 0.60) {
		t.Fatalf("parseFleetJobsJSONWithTotals lost window totals: jobs=%d tot=%+v", len(rJobs), rTot)
	}

	// 5. MergeFleetLinkedReports aggregates PR power across hosts on BOTH unfiltered
	// and agent-filtered paths without mixing incompatible currencies.
	repA := LinkedUsageReport{
		SinceSec: 7 * 86400,
		Sessions: []LinkedSession{
			{
				Host:           "box-a",
				Kind:           "claude",
				Session:        "s-a",
				TotalUsage:     TokenUsage{Input: 1000, Cost: costSepFloatPtr(1.0)},
				CoordJobCount:  1,
				CoordEnergyWh:  100.0,
				CoordPowerCost: 0.10,
				CoordCurrency:  "$",
				LinkedPRs:      []string{"repo#1"},
			},
		},
		PRs: []LinkedPR{
			{
				Key:            "repo#1",
				Project:        "repo",
				Number:         1,
				Usage:          TokenUsage{Input: 1000, Cost: costSepFloatPtr(1.0)},
				CoordJobCount:  1,
				CoordEnergyWh:  100.0,
				CoordPowerCost: 0.10,
				CoordCurrency:  "$",
				LinkedSessions: []string{"claude:s-a"},
			},
		},
	}
	repB := LinkedUsageReport{
		SinceSec: 7 * 86400,
		Sessions: []LinkedSession{
			{
				Host:           "box-b",
				Kind:           "claude",
				Session:        "s-b",
				TotalUsage:     TokenUsage{Input: 2000, Cost: costSepFloatPtr(2.0)},
				CoordJobCount:  2,
				CoordEnergyWh:  250.0,
				CoordPowerCost: 0.25,
				CoordCurrency:  "$",
				LinkedPRs:      []string{"repo#1"},
			},
		},
		PRs: []LinkedPR{
			{
				Key:            "repo#1",
				Project:        "repo",
				Number:         1,
				Usage:          TokenUsage{Input: 2000, Cost: costSepFloatPtr(2.0)},
				CoordJobCount:  2,
				CoordEnergyWh:  250.0,
				CoordPowerCost: 0.25,
				CoordCurrency:  "$",
				LinkedSessions: []string{"claude:s-b"},
			},
		},
	}
	for _, af := range []string{"", "claude"} {
		merged := MergeFleetLinkedReports([]LinkedUsageReport{repA, repB}, 7*86400, af)
		if len(merged.PRs) != 1 || !near(merged.PRs[0].CoordEnergyWh, 350.0) || !near(merged.PRs[0].CoordPowerCost, 0.35) || merged.PRs[0].CoordCurrency != "$" {
			t.Fatalf("MergeFleetLinkedReports(agent=%q) same-currency PR power mismatch: %+v", af, merged.PRs)
		}
	}

	// Mixed currency PR merge must sum Wh but never blend $ + €.
	repB.Sessions[0].CoordCurrency = "€"
	repB.PRs[0].CoordCurrency = "€"
	for _, af := range []string{"", "claude"} {
		merged := MergeFleetLinkedReports([]LinkedUsageReport{repA, repB}, 7*86400, af)
		if len(merged.PRs) != 1 || !near(merged.PRs[0].CoordEnergyWh, 350.0) || merged.PRs[0].CoordPowerCost != 0 || merged.PRs[0].CoordCurrency != "" {
			t.Fatalf("MergeFleetLinkedReports(agent=%q) mixed-currency PR power must suppress blended cost: %+v", af, merged.PRs)
		}
	}
}
