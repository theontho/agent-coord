package meter

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ---------------------------------------------------------------- fixtures

func make10WHW3LargeSession(baseTS int64, numSubs, numJobs int) LinkedSession {
	ownCost := 42.50
	var subTotUsage TokenUsage
	subs := make([]LinkedSubagent, numSubs)
	for i := 0; i < numSubs; i++ {
		c := float64(numSubs-i)*0.15 + 0.05
		u := TokenUsage{
			Input:      int64(20_000 + (i%50)*1000),
			Output:     int64(8_000 + (i%30)*500),
			CacheRead:  int64(500_000 + (i%40)*20_000),
			CacheWrite: int64(25_000),
			Reasoning:  int64(2_000),
			Turns:      int64(4 + i%12),
			Cost:       &c,
		}
		subTotUsage.Add(u)
		sStart := baseTS + int64((i%240)*30)
		sEnd := sStart + int64(120+(i%5)*60)
		subs[i] = LinkedSubagent{
			Session: fmt.Sprintf("sub-worker-%05d-secret", i+1),
			Repo:    "agent-coord",
			Cwd:     fmt.Sprintf("/Users/alice/src/agent-coord/wt-%03d", i%16),
			Model:   "claude-opus-4-6",
			FirstTS: sStart,
			LastTS:  sEnd,
			Usage:   u,
		}
	}

	jobs := make([]LinkedCoordJob, numJobs)
	for i := 0; i < numJobs; i++ {
		ec := 0
		why := "done"
		if i%17 == 1 {
			ec = 137
			why = "oom"
		}
		jStart := baseTS + int64((i%180)*40)
		runSec := float64(45 + (i%6)*30)
		jobs[i] = LinkedCoordJob{
			ID:           fmt.Sprintf("L%05d", 10000+i),
			Host:         "mac-work",
			Agent:        fmt.Sprintf("wt-agent-%02d", i%8),
			Repo:         "agent-coord",
			Label:        fmt.Sprintf("go test ./pkg/mod%d", i%20),
			Cores:        float64(2 + i%6),
			Mem:          int64(2+(i%6)) * GiB,
			RunSec:       runSec,
			ExitCode:     &ec,
			Why:          why,
			EndedAt:      jStart + int64(runSec),
			EnergyWh:     float64(5+i%25) * 0.4,
			PowerCostUSD: float64(5+i%25) * 0.0002,
			Currency:     "$",
		}
	}

	own := TokenUsage{
		Input:      400_000,
		Output:     120_000,
		CacheRead:  4_000_000,
		CacheWrite: 150_000,
		Turns:      35,
		Cost:       &ownCost,
	}
	tot := own
	tot.Add(subTotUsage)
	return LinkedSession{
		Host:           "mac-work",
		Kind:           "claude",
		Session:        "root-sess-10wh-w3-secret",
		Repo:           "agent-coord",
		Cwd:            "/Users/alice/src/agent-coord",
		Branch:         "perf/10wh-w3-test",
		Model:          "claude-opus-4-6",
		Title:          "Large session benchmark fixture",
		FirstTS:        baseTS,
		LastTS:         baseTS + 7200,
		OwnUsage:       own,
		SubagentCount:  numSubs,
		SubagentUsage:  subTotUsage,
		TotalUsage:     tot,
		Subagents:      subs,
		CoordJobCount:  numJobs,
		CoordCoreSec:   18000,
		CoordEnergyWh:  64.2,
		CoordPowerCost: 0.015,
		CoordCurrency:  "$",
		CoordJobs:      jobs,
		LinkedPRs:      []string{"agent-coord#101", "agent-coord#102"},
	}
}

func make10WHW3LargeTracker(baseTS int64, numFiles, numBuckets int, targetRepo, targetKind string, includeTargetBuckets bool) *UsageTracker {
	st := emptyUsageState()
	// Spread files and buckets across 365 days ending at baseTS+7200.
	const yearSec = int64(365 * 86400)
	earliest := baseTS - yearSec + 7200

	kinds := []string{"claude", "codex", "opencode", "cursor"}
	repos := []string{"agent-coord", "other-alpha", "other-beta", "other-gamma"}

	for i := 0; i < numFiles; i++ {
		// Leave a clean gap around [baseTS, baseTS+7200] so no sibling overlaps target session.
		ts := earliest + int64(i)*((yearSec-86400)/int64(max(1, numFiles)))
		path := fmt.Sprintf("/Users/alice/.claude/projects/repo-%d/sess-%06d.jsonl", i%4, i)
		st.Files[path] = &TrackedFile{
			Kind:    kinds[i%len(kinds)],
			MtimeNS: (ts + 600) * 1e9,
			Ctx: ParseCtx{
				Session: fmt.Sprintf("hist-sess-%06d", i),
				Cwd:     fmt.Sprintf("/Users/alice/src/%s", repos[i%len(repos)]),
				FirstTS: ts,
				LastTS:  ts + 600,
			},
		}
	}

	stepSpan := (yearSec - 86400) / int64(max(1, numBuckets))
	if stepSpan < 1 {
		stepSpan = 1
	}
	for i := 0; i < numBuckets; i++ {
		rawTS := earliest + int64(i)*stepSpan
		bTS := (rawTS / usageBucketSec) * usageBucketSec
		c := 0.25
		k := fmt.Sprintf("%d|%s|m%d|%s|%d", bTS, kinds[i%len(kinds)], i%5, repos[i%len(repos)], i)
		st.Buckets[k] = &UsageBucket{
			TS:    bTS,
			Kind:  kinds[i%len(kinds)],
			Model: fmt.Sprintf("model-%d", i%5),
			Repo:  repos[i%len(repos)],
			Usage: TokenUsage{
				Input:  10_000,
				Output: 2_500,
				Turns:  3,
				Cost:   &c,
			},
		}
	}

	if includeTargetBuckets {
		// Add 8 matching 15-minute buckets inside [baseTS, baseTS+7200).
		alignedStart := (baseTS / usageBucketSec) * usageBucketSec
		for j := 0; j < 8; j++ {
			bTS := alignedStart + int64(j)*usageBucketSec
			c := 1.50 + float64(j)*0.25
			k := fmt.Sprintf("target|%d|%s|%s", bTS, targetKind, targetRepo)
			st.Buckets[k] = &UsageBucket{
				TS:    bTS,
				Kind:  targetKind,
				Model: "claude-opus-4-6",
				Repo:  targetRepo,
				Usage: TokenUsage{
					Input:     80_000 + int64(j)*5000,
					Output:    20_000 + int64(j)*1000,
					CacheRead: 200_000,
					Turns:     8,
					Cost:      &c,
				},
			}
		}
	}

	return &UsageTracker{
		state:    st,
		loaded:   true,
		lastScan: baseTS + 7200,
	}
}

func make10WHW3SessionSeries(baseTS int64, nBins int) *TuiSessionSeries {
	bucketTS := make([]int64, nBins)
	tpm := make([]float64, nBins)
	sph := make([]float64, nBins)
	spb := make([]float64, nBins)
	cpu := make([]float64, nBins)
	mem := make([]float64, nBins)
	pwr := make([]float64, nBins)
	step := int64(7200 / max(1, nBins))
	for i := 0; i < nBins; i++ {
		bucketTS[i] = baseTS + int64(i)*step
		tpm[i] = 12000 + float64((i*7)%30)*500
		sph[i] = 4.5 + float64((i*5)%20)*0.4
		spb[i] = sph[i] / 60.0
		cpu[i] = 2.0 + float64(i%8)*0.75
		mem[i] = float64(8*GiB) + float64(i%6)*float64(GiB)
		pwr[i] = 35.0 + float64(i%10)*4.5
	}
	return &TuiSessionSeries{
		SessionID:        "root-sess-10wh-w3-secret",
		Host:             "mac-work",
		Loaded:           true,
		Source:           "usage-buckets",
		StartTS:          baseTS,
		EndTS:            baseTS + 7200,
		BucketSec:        step,
		BucketTS:         bucketTS,
		TokensPerMin:     tpm,
		SpendPerHour:     sph,
		SpendPerBucket:   spb,
		PeakTokensPerMin: 27000,
		PeakSpendPerHour: 12.5,
		TotalTokens:      50_000_000,
		TotalSpend:       48.25,
		HasCost:          true,
		HasHostTelemetry: true,
		HostTier:         "1m",
		HostStartTS:      baseTS,
		HostEndTS:        baseTS + 7201,
		HostStepSec:      uint32(step),
		HostCPUCores:     cpu,
		HostCPUMax:       7.25,
		HostMemBytes:     mem,
		HostMemMaxBytes:  float64(13 * GiB),
		HostPowerW:       pwr,
		HostPowerMaxW:    75.5,
		HostEnergyWh:     92.4,
		HostHasPrice:     true,
		HostPricePerKWh:  0.22,
		HostCurrency:     "$",
		HostPowerCost:    0.0203,
	}
}

// ---------------------------------------------------------------- Benchmarks

// Target 1: redactJobAssocRows on a large session with many subagents & jobs.
func Benchmark10WHW3_RedactJobAssocRows_LargeSession(b *testing.B) {
	baseTS := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC).Unix()
	sess := make10WHW3LargeSession(baseTS, 800, 200)
	linkedSubs := make([]TuiJobLinkedSubagent, len(sess.Subagents))
	for i, s := range sess.Subagents {
		linkedSubs[i] = TuiJobLinkedSubagent{Subagent: s, MatchKind: "overlap"}
	}
	rows := BuildJobAssocRows([]TuiJobLinkedSession{{
		Session:   sess,
		MatchKind: "direct",
		Subagents: linkedSubs,
	}})

	for _, level := range []int{1, 2} {
		b.Run(fmt.Sprintf("privacy=%d", level), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				r := newTuiPrivacyRedactor(level)
				out := redactJobAssocRows(rows, r)
				if len(out) != len(rows) {
					b.Fatalf("unexpected rows: %d", len(out))
				}
			}
		})
	}
}

// Target 2a: BuildSessionTimeSeries scanning 30k Files + 200k Buckets.
func Benchmark10WHW3_BuildSessionTimeSeries_30kFiles200kBuckets(b *testing.B) {
	baseTS := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC).Unix()
	tr := make10WHW3LargeTracker(baseTS, 30_000, 200_000, "agent-coord", "claude", true)
	sess := make10WHW3LargeSession(baseTS, 20, 5)
	sess.Host = "" // local session

	savedHist := jobViewHistoryQueryFn
	jobViewHistoryQueryFn = func(_ context.Context, _ string, _, _ int64, _ uint32, _ []string) (*BedsideHistory, error) {
		return nil, errors.New("bedside disabled in benchmark")
	}
	b.Cleanup(func() { jobViewHistoryQueryFn = savedHist })

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ser := BuildSessionTimeSeries(context.Background(), tr, sess, 96, 12, 32*GiB)
		if ser.Source != "usage-buckets" || len(ser.TokensPerMin) == 0 {
			b.Fatalf("unexpected series: source=%q len=%d", ser.Source, len(ser.TokensPerMin))
		}
	}
}

// Target 2b: BuildSessionTimeSeries session-tree accumulation with 2,000 subagents.
func Benchmark10WHW3_BuildSessionTimeSeries_SessionTree_2kSubagents(b *testing.B) {
	baseTS := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC).Unix()
	sess := make10WHW3LargeSession(baseTS, 2000, 50)
	sess.Host = "" // local session

	savedHist := jobViewHistoryQueryFn
	jobViewHistoryQueryFn = func(_ context.Context, _ string, _, _ int64, _ uint32, _ []string) (*BedsideHistory, error) {
		return nil, errors.New("bedside disabled in benchmark")
	}
	b.Cleanup(func() { jobViewHistoryQueryFn = savedHist })

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ser := BuildSessionTimeSeries(context.Background(), nil, sess, 96, 12, 32*GiB)
		if ser.Source != "session-tree" || len(ser.TokensPerMin) == 0 {
			b.Fatalf("unexpected series: source=%q len=%d", ser.Source, len(ser.TokensPerMin))
		}
	}
}

// Target 3a: tuiSessionViewCache on Enter (inline inspector card expand/fold) with 3k items.
func Benchmark10WHW3_SessionViewCache_EnterExpandFold_3kItems(b *testing.B) {
	baseTS := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC).Unix()
	sess := make10WHW3LargeSession(baseTS, 2000, 1000)
	series := make10WHW3SessionSeries(baseTS, 96)
	pal := makeTuiPalette(true)

	for _, priv := range []int{0, 1} {
		b.Run(fmt.Sprintf("privacy=%d", priv), func(b *testing.B) {
			st := DefaultSessionViewState()
			st.Privacy = priv
			st.HostExpanded = true
			if priv > 0 {
				st.redactor = newTuiPrivacyRedactor(priv)
			}
			st.cache = &tuiSessionViewCache{}

			// Warm initial frame.
			_ = RenderFullScreenSessionView(sess, series, "mac-work", 140, 44, &st, pal, nil)
			targetSub := sess.Subagents[0].Session

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if i%2 == 0 {
					st.ExpandedSubID = targetSub
				} else {
					st.ExpandedSubID = ""
				}
				lines := RenderFullScreenSessionView(sess, series, "mac-work", 140, 44, &st, pal, nil)
				if len(lines) != 44 {
					b.Fatalf("unexpected height: %d", len(lines))
				}
			}
		})
	}
}

// Target 3b: tuiSessionViewCache on Space (subagent branch collapse/expand) with 3k items.
func Benchmark10WHW3_SessionViewCache_SpaceCollapse_3kItems(b *testing.B) {
	baseTS := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC).Unix()
	sess := make10WHW3LargeSession(baseTS, 2000, 1000)
	series := make10WHW3SessionSeries(baseTS, 96)
	pal := makeTuiPalette(true)

	// Find a subagent that owns at least one child job.
	assoc := AssociateSessionJobsToSubagents(sess)
	targetSub := sess.Subagents[0].Session
	for _, s := range sess.Subagents {
		if len(assoc.BySubagent[s.Session]) > 0 {
			targetSub = s.Session
			break
		}
	}

	for _, priv := range []int{0, 1} {
		b.Run(fmt.Sprintf("privacy=%d", priv), func(b *testing.B) {
			st := DefaultSessionViewState()
			st.Privacy = priv
			st.HostExpanded = true
			if priv > 0 {
				st.redactor = newTuiPrivacyRedactor(priv)
			}
			st.cache = &tuiSessionViewCache{}
			st.CollapsedSubs = map[string]bool{targetSub: true}
			st.collapseGen = 1

			// Warm initial frame.
			_ = RenderFullScreenSessionView(sess, series, "mac-work", 140, 44, &st, pal, nil)

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				st.CollapsedSubs[targetSub] = (i%2 == 0)
				st.collapseGen++
				lines := RenderFullScreenSessionView(sess, series, "mac-work", 140, 44, &st, pal, nil)
				if len(lines) != 44 {
					b.Fatalf("unexpected height: %d", len(lines))
				}
			}
		})
	}
}

// Target 4: Repeated lookups against an offline remote peer.
func Benchmark10WHW3_RemoteBedside_OfflinePeer(b *testing.B) {
	savedHost := fleetHostnameFn
	savedRemote := remoteBedsideHistoryQueryFn
	savedNow := remoteBedsideNowFn
	savedCoreNow := nowFn
	clearRemoteBedsideCache()
	resetFleetHostnameCache()
	b.Cleanup(func() {
		fleetHostnameFn = savedHost
		remoteBedsideHistoryQueryFn = savedRemote
		remoteBedsideNowFn = savedNow
		nowFn = savedCoreNow
		clearRemoteBedsideCache()
		resetFleetHostnameCache()
	})

	fleetHostnameFn = func() (string, error) { return "mac-work.local", nil }
	resetFleetHostnameCache()
	curTime := time.Date(2026, 12, 20, 15, 0, 0, 0, time.UTC)
	remoteBedsideNowFn = func() time.Time { return curTime }
	nowFn = func() float64 { return float64(curTime.Unix()) }

	// Simulate realistic offline SSH dial failure latency (1ms).
	remoteBedsideHistoryQueryFn = func(_ context.Context, sshTarget string, _, _ int64, _ uint32, _ []string) (*BedsideHistory, BedsideInfo, error) {
		time.Sleep(1 * time.Millisecond)
		return nil, BedsideInfo{}, fmt.Errorf("ssh: connect to host %s port 22: Connection timed out", sshTarget)
	}

	peers := []string{"mac@offline-box.ts.net"}
	job := TuiJobSummary{
		ID: "L99001", Host: "offline-box", State: "DONE",
		StartTS: curTime.Unix() - 600, EndTS: curTime.Unix() - 300, WallSec: 300,
	}

	// Prime first attempt before timing steady-state repeated lookups against offline peer.
	_ = FetchJobTimeSeriesWithPeers(context.Background(), job, 100, 0, 0, peers)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		job.ID = fmt.Sprintf("L99%03d", i%50)
		ser := FetchJobTimeSeriesWithPeers(context.Background(), job, 100, 0, 0, peers)
		if !ser.Loaded || ser.Err == "" {
			b.Fatalf("expected offline error, got %+v", ser)
		}
	}
}

// ---------------------------------------------------------------- Equivalence & Bad-Condition Tests

func referenceRedactJobAssocRows(rows []TuiJobAssocRow, r *tuiPrivacyRedactor) []TuiJobAssocRow {
	if r == nil || r.level <= 0 || len(rows) == 0 {
		return rows
	}
	out := make([]TuiJobAssocRow, len(rows))
	for i, row := range rows {
		row.Session = RedactLinkedSession(row.Session, r)
		if row.Subagent != nil {
			sub := *row.Subagent
			sub.Usage = cloneTokenUsage(sub.Usage)
			if sub.Session != "" {
				sub.Session = r.alias("sub", sub.Session)
			}
			if sub.Cwd != "" {
				sub.Cwd = "~/" + r.alias("path", sub.Cwd)
			}
			if sub.Repo != "" {
				sub.Repo = r.repo(sub.Repo)
			}
			row.Subagent = &sub
		}
		out[i] = row
	}
	return out
}

func Test10WHW3_RedactJobAssocRowsEquivalenceAndIsolation(t *testing.T) {
	baseTS := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC).Unix()
	sessA := make10WHW3LargeSession(baseTS, 12, 6)
	sessB := make10WHW3LargeSession(baseTS+3600, 5, 3)
	sessB.Session = "root-sess-second-secret"
	sessB.Host = "lin-peer-b"
	sessB.Repo = "other-repo"
	sessB.CoordCoreSec = math.NaN() // edge case: NaN float must not break map key handling

	linkedA := TuiJobLinkedSession{Session: sessA, MatchKind: "direct"}
	for _, s := range sessA.Subagents {
		linkedA.Subagents = append(linkedA.Subagents, TuiJobLinkedSubagent{Subagent: s, MatchKind: "overlap"})
	}
	linkedB := TuiJobLinkedSession{Session: sessB, MatchKind: "overlap"}
	for _, s := range sessB.Subagents {
		linkedB.Subagents = append(linkedB.Subagents, TuiJobLinkedSubagent{Subagent: s, MatchKind: "direct"})
	}
	rows := BuildJobAssocRows([]TuiJobLinkedSession{linkedA, linkedB})
	// Interleave an extra row referencing sessA again (non-consecutive repeat).
	rows = append(rows, rows[1])

	// Empty / nil redactor / privacy=0 pass-through.
	if got := redactJobAssocRows(nil, newTuiPrivacyRedactor(1)); got != nil {
		t.Fatalf("expected nil for nil rows, got %+v", got)
	}
	if got := redactJobAssocRows(rows, nil); len(got) != len(rows) {
		t.Fatalf("nil redactor altered length")
	}
	if got := redactJobAssocRows(rows, newTuiPrivacyRedactor(0)); len(got) != len(rows) {
		t.Fatalf("privacy=0 altered length")
	}

	origFirstSessID := rows[0].Session.Session
	origFirstSubID := rows[1].Subagent.Session

	for _, level := range []int{1, 2} {
		rGot := newTuiPrivacyRedactor(level)
		rRef := newTuiPrivacyRedactor(level)
		got := redactJobAssocRows(rows, rGot)
		ref := referenceRedactJobAssocRows(rows, rRef)

		if len(got) != len(ref) {
			t.Fatalf("privacy=%d len mismatch: %d vs %d", level, len(got), len(ref))
		}
		for i := range got {
			// Compare NaN fields carefully, then deep-equal rest.
			g, e := got[i], ref[i]
			if math.IsNaN(g.Session.CoordCoreSec) && math.IsNaN(e.Session.CoordCoreSec) {
				g.Session.CoordCoreSec = 0
				e.Session.CoordCoreSec = 0
			}
			if !reflect.DeepEqual(g, e) {
				t.Fatalf("privacy=%d row %d mismatch:\ngot:  %+v\nwant: %+v", level, i, g, e)
			}
		}
		if !reflect.DeepEqual(rGot.maps, rRef.maps) {
			t.Fatalf("privacy=%d redactor alias maps diverged", level)
		}
	}

	// Verify input rows were never mutated.
	if rows[0].Session.Session != origFirstSessID || rows[1].Subagent.Session != origFirstSubID {
		t.Fatalf("input rows mutated: sess=%q sub=%q", rows[0].Session.Session, rows[1].Subagent.Session)
	}

	// Nil vs non-nil empty slice equivalence (Subagents, CoordJobs, LinkedPRs).
	nilSess := LinkedSession{
		Host: "mac-work", Kind: "claude", Session: "empty-shape-sess",
		Repo: "agent-coord", FirstTS: baseTS, LastTS: baseTS + 60,
	}
	emptySliceSess := nilSess
	emptySliceSess.Subagents = []LinkedSubagent{}
	emptySliceSess.CoordJobs = []LinkedCoordJob{}
	emptySliceSess.LinkedPRs = []string{}
	shapeRows := []TuiJobAssocRow{
		{Session: nilSess, MatchKind: "direct"},
		{Session: emptySliceSess, MatchKind: "direct"},
		{Session: emptySliceSess, MatchKind: "overlap"},
		{Session: nilSess, MatchKind: "overlap"},
	}
	for _, level := range []int{1, 2} {
		gotShape := redactJobAssocRows(shapeRows, newTuiPrivacyRedactor(level))
		refShape := referenceRedactJobAssocRows(shapeRows, newTuiPrivacyRedactor(level))
		if !reflect.DeepEqual(gotShape, refShape) {
			t.Fatalf("privacy=%d nil vs empty slice shape mismatch:\ngot:  %+v\nwant: %+v", level, gotShape, refShape)
		}
		if gotShape[0].Session.Subagents != nil || gotShape[0].Session.CoordJobs != nil || gotShape[0].Session.LinkedPRs != nil {
			t.Fatalf("privacy=%d row 0 lost nil slice shape", level)
		}
		if gotShape[1].Session.Subagents == nil || gotShape[1].Session.CoordJobs == nil || gotShape[1].Session.LinkedPRs == nil {
			t.Fatalf("privacy=%d row 1 lost non-nil empty slice shape", level)
		}
	}
}

func Test10WHW3_BuildSessionTimeSeries_EdgeWindowsCorruptAndMutations(t *testing.T) {
	savedHist := jobViewHistoryQueryFn
	jobViewHistoryQueryFn = func(_ context.Context, _ string, _, _ int64, _ uint32, _ []string) (*BedsideHistory, error) {
		return nil, errors.New("bedside disabled")
	}
	t.Cleanup(func() { jobViewHistoryQueryFn = savedHist })

	baseTS := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC).Unix()
	tr := make10WHW3LargeTracker(baseTS, 300, 1000, "agent-coord", "claude", true)

	// Inject corrupt / out-of-order / huge-span / nil entries into Files and Buckets.
	tr.state.Files["corrupt-nil.jsonl"] = nil
	tr.state.Files["corrupt-huge-span.jsonl"] = &TrackedFile{
		Kind:    "codex", // different kind -> must not block claude
		MtimeNS: (baseTS + 999999) * 1e9,
		Ctx: ParseCtx{
			Session: "corrupt-long",
			Cwd:     "/Users/alice/src/other-repo",
			FirstTS: 1,
			LastTS:  baseTS + 999999,
		},
	}
	tr.state.Files["corrupt-inverted.jsonl"] = &TrackedFile{
		Kind: "claude",
		Ctx: ParseCtx{
			Session: "corrupt-inv",
			Cwd:     "/Users/alice/src/agent-coord",
			FirstTS: baseTS + 50000,
			LastTS:  baseTS - 50000, // inverted: LastTS < FirstTS
		},
	}
	tr.state.Buckets["corrupt-nil-bucket"] = nil
	negCost := -5.0
	tr.state.Buckets["corrupt-zero-ts"] = &UsageBucket{
		TS:    0,
		Kind:  "claude",
		Repo:  "agent-coord",
		Usage: TokenUsage{Input: 100, Cost: &negCost},
	}

	sess := make10WHW3LargeSession(baseTS, 15, 4)
	sess.Host = ""

	// 1. Initial query uses matching usage-buckets.
	s1 := BuildSessionTimeSeries(context.Background(), tr, sess, 96, 8, 16*GiB)
	if s1.Source != "usage-buckets" || len(s1.TokensPerMin) == 0 || s1.PeakTokensPerMin <= 0 {
		t.Fatalf("expected usage-buckets series, got source=%q len=%d peak=%.2f", s1.Source, len(s1.TokensPerMin), s1.PeakTokensPerMin)
	}

	// 2. Repeated query hits warm index and returns exact identical output.
	s2 := BuildSessionTimeSeries(context.Background(), tr, sess, 96, 8, 16*GiB)
	if !reflect.DeepEqual(s1, s2) {
		t.Fatalf("warm query differed from cold query:\ns1=%+v\ns2=%+v", s1, s2)
	}

	// 3. Zero-width edge window (startTS == endTS) hitting an exact bucket boundary.
	alignedTS := (baseTS / usageBucketSec) * usageBucketSec
	pointSess := LinkedSession{
		Kind:    "claude",
		Session: "point-sess",
		Repo:    "agent-coord",
		FirstTS: alignedTS,
		LastTS:  alignedTS,
	}
	sPoint := BuildSessionTimeSeries(context.Background(), tr, pointSess, 60, 8, 16*GiB)
	if sPoint.Source != "usage-buckets" || len(sPoint.TokensPerMin) != 1 || sPoint.TokensPerMin[0] <= 0 {
		t.Fatalf("point window should match boundary bucket: %+v", sPoint)
	}

	// 4. Mutation: adding an overlapping sibling root file in same (kind, repo) MUST invalidate index
	// and switch BuildSessionTimeSeries from usage-buckets to session-tree.
	tr.mu.Lock()
	tr.state.Files["/Users/alice/.claude/projects/repo-0/sibling-overlap.jsonl"] = &TrackedFile{
		Kind: "claude",
		Ctx: ParseCtx{
			Session: "overlapping-sibling-sess",
			Cwd:     "/Users/alice/src/agent-coord",
			FirstTS: baseTS + 600,
			LastTS:  baseTS + 1200,
		},
	}
	tr.mu.Unlock()

	sOverlap := BuildSessionTimeSeries(context.Background(), tr, sess, 96, 8, 16*GiB)
	if sOverlap.Source != "session-tree" {
		t.Fatalf("expected session-tree after adding overlapping sibling file, got %q", sOverlap.Source)
	}

	// 5. Removing that sibling file restores usage-buckets.
	tr.mu.Lock()
	delete(tr.state.Files, "/Users/alice/.claude/projects/repo-0/sibling-overlap.jsonl")
	tr.mu.Unlock()

	sRestored := BuildSessionTimeSeries(context.Background(), tr, sess, 96, 8, 16*GiB)
	if sRestored.Source != "usage-buckets" || !reflect.DeepEqual(s1, sRestored) {
		t.Fatalf("expected restored usage-buckets matching s1, got source=%q", sRestored.Source)
	}

	// 6. Concurrent callers under -race.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for k := 0; k < 20; k++ {
				got := BuildSessionTimeSeries(context.Background(), tr, sess, 48+(id%3)*16, 8, 16*GiB)
				if got.Source != "usage-buckets" || len(got.TokensPerMin) == 0 {
					t.Errorf("goroutine %d unexpected series: source=%q len=%d", id, got.Source, len(got.TokensPerMin))
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

func Test10WHW3_SessionViewCache_ExactEquivalenceAcrossActionsAndPrivacy(t *testing.T) {
	baseTS := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC).Unix()
	sess := make10WHW3LargeSession(baseTS, 40, 25)
	// Include an unlabeled job to test strict alias-order equivalence in privacy modes.
	sess.CoordJobs[0].Label = ""
	sess.CoordJobs[len(sess.CoordJobs)-1].Label = ""
	series := make10WHW3SessionSeries(baseTS, 96)
	pal := makeTuiPalette(true)

	assoc := AssociateSessionJobsToSubagents(sess)
	var subWithJobs string
	for _, s := range sess.Subagents {
		if len(assoc.BySubagent[s.Session]) > 0 {
			subWithJobs = s.Session
			break
		}
	}
	if subWithJobs == "" {
		t.Fatal("fixture needs at least one subagent with child jobs")
	}

	// Test both labeled-only session and unlabeled-job session.
	sessLabeled := make10WHW3LargeSession(baseTS, 40, 25)
	for name, curSess := range map[string]LinkedSession{"labeled": sessLabeled, "with_unlabeled_job": sess} {
		t.Run(name, func(t *testing.T) {
			cachedSt := DefaultSessionViewState()
			cachedSt.HostExpanded = true
			cachedSt.cache = &tuiSessionViewCache{}

			steps := []struct {
				desc  string
				apply func(st *TuiSessionViewState)
			}{
				{"init_p0", func(st *TuiSessionViewState) { st.Privacy = 0; st.redactor = nil }},
				{"enter_expand_p0", func(st *TuiSessionViewState) { st.ExpandedSubID = subWithJobs }},
				{"space_collapse_p0", func(st *TuiSessionViewState) {
					if st.CollapsedSubs == nil {
						st.CollapsedSubs = map[string]bool{}
					}
					st.CollapsedSubs[subWithJobs] = true
					st.collapseGen++
				}},
				{"space_expand_p0", func(st *TuiSessionViewState) {
					st.CollapsedSubs[subWithJobs] = false
					st.collapseGen++
				}},
				{"enter_fold_p0", func(st *TuiSessionViewState) { st.ExpandedSubID = "" }},
				{"toggle_p1", func(st *TuiSessionViewState) { st.Privacy = 1; st.redactor = newTuiPrivacyRedactor(1) }},
				{"enter_expand_p1", func(st *TuiSessionViewState) { st.ExpandedSubID = subWithJobs }},
				{"space_collapse_p1", func(st *TuiSessionViewState) {
					st.CollapsedSubs[subWithJobs] = true
					st.collapseGen++
				}},
				{"enter_fold_p1", func(st *TuiSessionViewState) { st.ExpandedSubID = "" }},
				{"toggle_p2", func(st *TuiSessionViewState) { st.Privacy = 2; st.redactor = newTuiPrivacyRedactor(2) }},
				{"enter_expand_p2", func(st *TuiSessionViewState) { st.ExpandedSubID = subWithJobs }},
				{"space_expand_p2", func(st *TuiSessionViewState) {
					st.CollapsedSubs[subWithJobs] = false
					st.collapseGen++
				}},
				{"filter_subagents_p2", func(st *TuiSessionViewState) { st.FilterMode = "subagents" }},
				{"sort_tokens_p2", func(st *TuiSessionViewState) { st.SortMode = "tokens" }},
				{"filter_jobs_p2", func(st *TuiSessionViewState) { st.FilterMode = "jobs" }},
				{"filter_all_p0", func(st *TuiSessionViewState) {
					st.FilterMode = "all"
					st.SortMode = "cost"
					st.Privacy = 0
					st.redactor = nil
				}},
			}

			for _, step := range steps {
				step.apply(&cachedSt)
				// Build an uncached reference state using a fresh redactor (or cloned state).
				refSt := cloneSessionViewState(cachedSt)
				if refSt.Privacy > 0 {
					// Use identical fresh redactor for both on privacy toggle transitions?
					// For exact equivalence when st.redactor is shared vs fresh:
					refRed := newTuiPrivacyRedactor(refSt.Privacy)
					// Copy redactor into fresh refSt and compare against cached render
					// when cachedSt also uses a fresh redactor of the same privacy level,
					// OR verify with shared redactor below.
					_ = refRed
				}
				var cachedLayout, refLayout TuiSessionViewLayout
				gotLines := RenderFullScreenSessionView(curSess, series, "mac-work", 132, 40, &cachedSt, pal, &cachedLayout)

				// Compare with uncached render using the same state & redactor.
				refSt.Cursor = cachedSt.Cursor
				refSt.Scroll = cachedSt.Scroll
				refLines := RenderFullScreenSessionView(curSess, series, "mac-work", 132, 40, &refSt, pal, &refLayout)

				if !reflect.DeepEqual(gotLines, refLines) {
					t.Fatalf("step %q rendered frame mismatch!\ngot:\n%s\nwant:\n%s",
						step.desc,
						stripANSI(strings.Join(gotLines, "\n")),
						stripANSI(strings.Join(refLines, "\n")))
				}
				if !reflect.DeepEqual(cachedLayout, refLayout) {
					t.Fatalf("step %q layout mismatch:\ngot:  %+v\nwant: %+v", step.desc, cachedLayout, refLayout)
				}
			}
		})
	}
}

func Test10WHW3_RemoteBedside_NegativeCacheBackoffRecoveryAndBadConditions(t *testing.T) {
	savedHost := fleetHostnameFn
	savedRemote := remoteBedsideHistoryQueryFn
	savedNow := remoteBedsideNowFn
	savedCoreNow := nowFn
	clearRemoteBedsideCache()
	resetFleetHostnameCache()
	t.Cleanup(func() {
		fleetHostnameFn = savedHost
		remoteBedsideHistoryQueryFn = savedRemote
		remoteBedsideNowFn = savedNow
		nowFn = savedCoreNow
		clearRemoteBedsideCache()
		resetFleetHostnameCache()
	})
	fleetHostnameFn = func() (string, error) { return "mac-work.local", nil }
	resetFleetHostnameCache()

	var timeMu sync.Mutex
	curTime := time.Date(2026, 12, 20, 15, 0, 0, 0, time.UTC)
	remoteBedsideNowFn = func() time.Time {
		timeMu.Lock()
		defer timeMu.Unlock()
		return curTime
	}
	nowFn = func() float64 {
		timeMu.Lock()
		defer timeMu.Unlock()
		return float64(curTime.Unix())
	}

	var calls atomic.Int32
	var mode atomic.Int32 // 0 = offline, 1 = canceled, 2 = healthy
	remoteBedsideHistoryQueryFn = func(_ context.Context, sshTarget string, start, _ int64, step uint32, _ []string) (*BedsideHistory, BedsideInfo, error) {
		calls.Add(1)
		switch mode.Load() {
		case 1:
			return nil, BedsideInfo{}, context.Canceled
		case 2:
			return &BedsideHistory{
				Start: start, Step: max(uint32(1), step), NB: 2, Tier: "1s",
				Series: []BedsideHistorySeries{
					{Name: "cpu", Scale: 10, Buckets: []BedsideHistoryBucket{{Valid: true, Avg: 40}, {Valid: true, Avg: 50}}},
				},
			}, BedsideInfo{Host: sshTarget, Cores: 8}, nil
		default:
			return nil, BedsideInfo{}, fmt.Errorf("ssh %s: connection refused", sshTarget)
		}
	}

	peers := []string{"mac@offline-peer.ts.net", "alice@100.64.0.2", "alice@100.64.0.3"}

	// 1. Caller cancellation (context.Canceled) must NEVER be negatively cached.
	mode.Store(1)
	job := TuiJobSummary{
		ID: "L501", Host: "offline-peer", State: "DONE",
		StartTS: curTime.Unix() - 300, EndTS: curTime.Unix() - 60, WallSec: 240,
	}
	_ = FetchJobTimeSeriesWithPeers(context.Background(), job, 80, 0, 0, peers)
	_ = FetchJobTimeSeriesWithPeers(context.Background(), job, 80, 0, 0, peers)
	if calls.Load() != 2 {
		t.Fatalf("context.Canceled must not be cached; want 2 dials, got %d", calls.Load())
	}

	// 2. Real offline failure caches for 30s across different jobs on the same peer.
	mode.Store(0)
	ser1 := FetchJobTimeSeriesWithPeers(context.Background(), job, 80, 0, 0, peers)
	if !ser1.Loaded || !strings.Contains(ser1.Err, "connection refused") || ser1.SSHTarget != "mac@offline-peer.ts.net" {
		t.Fatalf("unexpected initial offline job series: %+v", ser1)
	}
	if calls.Load() != 3 {
		t.Fatalf("expected 3 dials so far, got %d", calls.Load())
	}
	for i := 0; i < 15; i++ {
		otherJob := job
		otherJob.ID = fmt.Sprintf("L5%02d", i+2)
		ser := FetchJobTimeSeriesWithPeers(context.Background(), otherJob, 80, 0, 0, peers)
		if !ser.Loaded || !strings.Contains(ser.Err, "connection refused") || ser.SSHTarget != "mac@offline-peer.ts.net" {
			t.Fatalf("negative cache hit %d returned unexpected series: %+v", i, ser)
		}
	}
	if calls.Load() != 3 {
		t.Fatalf("expected negative cache to block repeated dials (still 3), got %d", calls.Load())
	}

	// 3. Session lookups on the offline peer also negatively cache across sessions.
	sess := LinkedSession{
		Host: "offline-peer", Kind: "codex", Session: "sess-off-1",
		FirstTS: curTime.Unix() - 600, LastTS: curTime.Unix() - 120,
		TotalUsage: TokenUsage{Input: 1000, Output: 200, Turns: 2},
	}
	s1 := BuildSessionTimeSeriesWithPeers(context.Background(), nil, sess, 80, 0, 0, peers)
	if !s1.Loaded || !strings.Contains(s1.HostErr, "connection refused") {
		t.Fatalf("expected offline session error, got %+v", s1)
	}
	if calls.Load() != 4 {
		t.Fatalf("expected 4 dials, got %d", calls.Load())
	}
	sess2 := sess
	sess2.Session = "sess-off-2"
	s2 := BuildSessionTimeSeriesWithPeers(context.Background(), nil, sess2, 80, 0, 0, peers)
	if !s2.Loaded || !strings.Contains(s2.HostErr, "connection refused") || calls.Load() != 4 {
		t.Fatalf("expected session negative cache hit (4 dials), got calls=%d err=%q", calls.Load(), s2.HostErr)
	}

	// 4. invalidateRemoteBedsideCache (e.g. pressing `r`) immediately clears backoff and allows recovery.
	mode.Store(2)
	invalidateRemoteBedsideCache("offline-peer", "job", job.ID)
	recovered := FetchJobTimeSeriesWithPeers(context.Background(), job, 80, 0, 0, peers)
	if !recovered.Loaded || recovered.Err != "" || !near(recovered.CPUMax, 4.0) {
		t.Fatalf("expected immediate recovery after invalidateRemoteBedsideCache, got %+v", recovered)
	}
	if calls.Load() != 5 {
		t.Fatalf("expected 5 dials after manual invalidate, got %d", calls.Load())
	}

	// 5. Session negative cache expires automatically after 30s TTL and recovers.
	timeMu.Lock()
	curTime = curTime.Add(29 * time.Second)
	timeMu.Unlock()
	sStillCached := BuildSessionTimeSeriesWithPeers(context.Background(), nil, sess, 80, 0, 0, peers)
	if sStillCached.HostErr == "" || calls.Load() != 5 {
		t.Fatalf("expected session negative cache still active at 29s, calls=%d err=%q", calls.Load(), sStillCached.HostErr)
	}
	timeMu.Lock()
	curTime = curTime.Add(2 * time.Second) // 31s total
	timeMu.Unlock()
	sRecovered := BuildSessionTimeSeriesWithPeers(context.Background(), nil, sess, 80, 0, 0, peers)
	if !sRecovered.Loaded || sRecovered.HostErr != "" || !sRecovered.HasHostTelemetry || calls.Load() != 6 {
		t.Fatalf("expected session recovery after 31s TTL expiry, calls=%d ser=%+v", calls.Load(), sRecovered)
	}

	// 6. Distinct IPv4 peers are isolated (100.64.0.2 offline does not poison 100.64.0.3).
	mode.Store(0)
	jobIP2 := job
	jobIP2.Host = "100.64.0.2"
	jobIP2.ID = "LIP2"
	_ = FetchJobTimeSeriesWithPeers(context.Background(), jobIP2, 80, 0, 0, peers)
	mode.Store(2)
	jobIP3 := job
	jobIP3.Host = "100.64.0.3"
	jobIP3.ID = "LIP3"
	serIP3 := FetchJobTimeSeriesWithPeers(context.Background(), jobIP3, 80, 0, 0, peers)
	if !serIP3.Loaded || serIP3.Err != "" || !near(serIP3.CPUMax, 4.0) {
		t.Fatalf("100.64.0.2 negative cache must not affect 100.64.0.3: %+v", serIP3)
	}

	// 7. Concurrent callers against offline peer under -race.
	mode.Store(0)
	clearRemoteBedsideCache()
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for k := 0; k < 25; k++ {
				j := job
				j.ID = fmt.Sprintf("LRACE-%d-%d", id, k)
				got := FetchJobTimeSeriesWithPeers(context.Background(), j, 80, 0, 0, peers)
				if !got.Loaded || got.Err == "" {
					t.Errorf("concurrent offline lookup missing error: %+v", got)
					return
				}
				if k == 10 && id == 0 {
					invalidateRemoteBedsideCache("offline-peer", "job", j.ID)
				}
			}
		}(g)
	}
	wg.Wait()

	// 8. Expired caller deadline or context.DeadlineExceeded must NEVER poison the negative cache
	// (including when formatRemoteBedsideError discards context.DeadlineExceeded identity).
	clearRemoteBedsideCache()
	calls.Store(0)
	var returnFormattedTimeout atomic.Bool
	remoteBedsideHistoryQueryFn = func(ctx context.Context, sshTarget string, start, _ int64, step uint32, _ []string) (*BedsideHistory, BedsideInfo, error) {
		calls.Add(1)
		if ctx.Err() != nil {
			if returnFormattedTimeout.Load() {
				// Simulate formatRemoteBedsideError turning DeadlineExceeded into a plain error.
				return nil, BedsideInfo{}, fmt.Errorf("remote bedside timeout (%s)", sshTarget)
			}
			return nil, BedsideInfo{}, ctx.Err()
		}
		if mode.Load() == 1 {
			return nil, BedsideInfo{}, context.DeadlineExceeded
		}
		return &BedsideHistory{
			Start: start, Step: max(uint32(1), step), NB: 2, Tier: "1s",
			Series: []BedsideHistorySeries{
				{Name: "cpu", Scale: 10, Buckets: []BedsideHistoryBucket{{Valid: true, Avg: 40}, {Valid: true, Avg: 50}}},
			},
		}, BedsideInfo{Host: sshTarget, Cores: 8}, nil
	}

	// 8a. Direct context.DeadlineExceeded error is not cached (Job + Session).
	mode.Store(1)
	_ = FetchJobTimeSeriesWithPeers(context.Background(), job, 80, 0, 0, peers)
	_ = BuildSessionTimeSeriesWithPeers(context.Background(), nil, sess, 80, 0, 0, peers)
	mode.Store(2)
	jHealthy := FetchJobTimeSeriesWithPeers(context.Background(), job, 80, 0, 0, peers)
	sHealthy := BuildSessionTimeSeriesWithPeers(context.Background(), nil, sess, 80, 0, 0, peers)
	if jHealthy.Err != "" || !near(jHealthy.CPUMax, 4.0) || sHealthy.HostErr != "" || !sHealthy.HasHostTelemetry {
		t.Fatalf("direct DeadlineExceeded poisoned cache: job=%+v sess=%+v", jHealthy, sHealthy)
	}

	// 8b. Expired caller deadline with formatRemoteBedsideError-style error is not cached (Job + Session).
	clearRemoteBedsideCache()
	returnFormattedTimeout.Store(true)
	expiredCtx, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()
	jExp := FetchJobTimeSeriesWithPeers(expiredCtx, job, 80, 0, 0, peers)
	sExp := BuildSessionTimeSeriesWithPeers(expiredCtx, nil, sess, 80, 0, 0, peers)
	if jExp.Err == "" || sExp.HostErr == "" {
		t.Fatalf("expected timeout error on expired ctx: job=%+v sess=%+v", jExp, sExp)
	}
	mode.Store(2)
	jFresh := FetchJobTimeSeriesWithPeers(context.Background(), job, 80, 0, 0, peers)
	sFresh := BuildSessionTimeSeriesWithPeers(context.Background(), nil, sess, 80, 0, 0, peers)
	if jFresh.Err != "" || !near(jFresh.CPUMax, 4.0) || sFresh.HostErr != "" || !sFresh.HasHostTelemetry {
		t.Fatalf("expired caller deadline poisoned cache: job=%+v sess=%+v", jFresh, sFresh)
	}
}

func Test10WHW3_BuildSessionTimeSeries_InPlaceDriftAndBinEquivalence(t *testing.T) {
	savedHist := jobViewHistoryQueryFn
	jobViewHistoryQueryFn = func(_ context.Context, _ string, _, _ int64, _ uint32, _ []string) (*BedsideHistory, error) {
		return nil, errors.New("bedside disabled")
	}
	t.Cleanup(func() { jobViewHistoryQueryFn = savedHist })

	baseTS := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC).Unix()

	// 1. Exact numeric equivalence of clamped session-tree bin distribution against naive O(S*96) reference.
	sess := make10WHW3LargeSession(baseTS, 250, 10)
	sess.Host = ""
	// Add edge intervals: zero-length point, full-span, unpriced, and zero-token subagents.
	zeroCost := 0.0
	bigCost := 9.75
	sess.Subagents = append(sess.Subagents,
		LinkedSubagent{Session: "pt-sub", FirstTS: baseTS + 1234, LastTS: baseTS + 1234, Usage: TokenUsage{Input: 5000, Cost: &bigCost}},
		LinkedSubagent{Session: "full-sub", FirstTS: baseTS, LastTS: baseTS + 7200, Usage: TokenUsage{Input: 96000, Cost: nil}},
		LinkedSubagent{Session: "zero-sub", FirstTS: baseTS + 100, LastTS: baseTS + 500, Usage: TokenUsage{Input: 0, Cost: &zeroCost}},
	)
	got := BuildSessionTimeSeries(context.Background(), nil, sess, 96, 8, 16*GiB)
	if got.Source != "session-tree" || len(got.TokensPerMin) != 96 {
		t.Fatalf("unexpected series: source=%q bins=%d", got.Source, len(got.TokensPerMin))
	}

	// Naive reference computation (unclamped 0..numBins loop).
	startTS, endTS := sessionTimeBounds(sess)
	numBins := 96
	binWidthSec := float64(endTS-startTS) / float64(numBins)
	refTok := make([]float64, numBins)
	refCost := make([]float64, numBins)
	naiveDist := func(lo, hi, tokens int64, cost *float64) {
		if tokens <= 0 && (cost == nil || *cost <= 0) {
			return
		}
		cVal := 0.0
		if cost != nil {
			cVal = sessionFiniteNonNeg(*cost)
		}
		if lo <= 0 {
			lo = startTS
		}
		if hi <= 0 || hi < lo {
			hi = lo
		}
		lo = max(startTS, min(endTS, lo))
		hi = max(lo, min(endTS, hi))
		if hi == lo {
			idx := jobViewClampInt(int(float64(lo-startTS)/float64(endTS-startTS)*float64(numBins)), 0, numBins-1)
			refTok[idx] += float64(tokens)
			refCost[idx] += cVal
			return
		}
		dur := float64(hi - lo)
		for i := 0; i < numBins; i++ {
			bLo := float64(startTS) + float64(i)*binWidthSec
			bHi := bLo + binWidthSec
			ov := math.Min(float64(hi), bHi) - math.Max(float64(lo), bLo)
			if ov <= 0 {
				continue
			}
			w := ov / dur
			refTok[i] += float64(tokens) * w
			refCost[i] += cVal * w
		}
	}
	naiveDist(sess.FirstTS, sess.LastTS, sess.OwnUsage.Total(), sess.OwnUsage.Cost)
	for _, sub := range sess.Subagents {
		naiveDist(sub.FirstTS, sub.LastTS, sub.Usage.Total(), sub.Usage.Cost)
	}
	effMin := binWidthSec / 60.0
	effHr := binWidthSec / 3600.0
	for i := 0; i < numBins; i++ {
		wantTPM := refTok[i] / effMin
		wantSPH := refCost[i] / effHr
		if math.Abs(got.TokensPerMin[i]-wantTPM) > 1e-6*math.Max(1, wantTPM) {
			t.Fatalf("bin %d TokensPerMin mismatch: got %.9f want %.9f", i, got.TokensPerMin[i], wantTPM)
		}
		if math.Abs(got.SpendPerHour[i]-wantSPH) > 1e-6*math.Max(1, wantSPH) {
			t.Fatalf("bin %d SpendPerHour mismatch: got %.9f want %.9f", i, got.SpendPerHour[i], wantSPH)
		}
	}

	// 2. In-place timestamp mutation on a bucket (same map len, same lastScan) is caught by drift guard.
	tr := make10WHW3LargeTracker(baseTS, 120, 400, "agent-coord", "claude", true)
	sBefore := BuildSessionTimeSeries(context.Background(), tr, sess, 96, 8, 16*GiB)
	if sBefore.Source != "usage-buckets" {
		t.Fatalf("expected usage-buckets before drift, got %q", sBefore.Source)
	}
	// Mutate all target buckets' TS far out of window IN PLACE without changing map length or lastScan.
	tr.mu.Lock()
	for k, b := range tr.state.Buckets {
		if strings.HasPrefix(k, "target|") {
			b.TS -= 30 * 86400
		}
	}
	tr.mu.Unlock()
	sAfter := BuildSessionTimeSeries(context.Background(), tr, sess, 96, 8, 16*GiB)
	if sAfter.Source != "session-tree" {
		t.Fatalf("expected drift guard to detect in-place bucket TS mutation and fall back to session-tree, got %q", sAfter.Source)
	}

	// 3. Creating > sessionTrackerIndexMaxCached distinct trackers keeps cache bounded.
	for i := 0; i < sessionTrackerIndexMaxCached+4; i++ {
		tTemp := make10WHW3LargeTracker(baseTS, 80, 100, "agent-coord", "claude", true)
		_ = BuildSessionTimeSeries(context.Background(), tTemp, sess, 60, 8, 16*GiB)
	}
	sessionTrackerIndexMu.Lock()
	cachedCount := len(sessionTrackerIndexes)
	sessionTrackerIndexMu.Unlock()
	if cachedCount > sessionTrackerIndexMaxCached {
		t.Fatalf("side-index cache exceeded cap: %d > %d", cachedCount, sessionTrackerIndexMaxCached)
	}

	// 4. Tracker stateRev invalidates index when an unsampled bucket or file enters the window
	// via UsageTracker mutations (even if len(Files) or sampled probes don't catch it).
	trMut := make10WHW3LargeTracker(baseTS, 120, 400, "agent-coord", "claude", true)
	unscaledSess := LinkedSession{
		Kind: "claude", Session: "unscaled-sess", Repo: "agent-coord",
		FirstTS: baseTS, LastTS: baseTS + 7200,
	}
	sUnscaledBefore := BuildSessionTimeSeries(context.Background(), trMut, unscaledSess, 96, 8, 16*GiB)
	if sUnscaledBefore.Source != "usage-buckets" {
		t.Fatalf("expected usage-buckets on warm tracker, got %q", sUnscaledBefore.Source)
	}
	trMut.mu.Lock()
	trMut.addBucketLocked(baseTS+900, "claude", "claude-opus-4-6", "agent-coord", TokenUsage{Input: 900_000, Turns: 1})
	trMut.mu.Unlock()
	sUnscaledAfter := BuildSessionTimeSeries(context.Background(), trMut, unscaledSess, 96, 8, 16*GiB)
	if sUnscaledAfter.TotalTokens <= sUnscaledBefore.TotalTokens {
		t.Fatalf("expected addBucketLocked to invalidate index: before=%d after=%d",
			sUnscaledBefore.TotalTokens, sUnscaledAfter.TotalTokens)
	}
	// Update an existing file into the session window via applyFileScanResultLocked (map length unchanged).
	var replacePath string
	trMut.mu.Lock()
	for p, tf := range trMut.state.Files {
		if tf != nil && tf.Kind == "claude" && tf.Ctx.LastTS < baseTS-86400 {
			replacePath = p
			break
		}
	}
	if replacePath == "" {
		trMut.mu.Unlock()
		t.Fatal("expected an older claude tracked file in fixture")
	}
	trMut.applyFileScanResultLocked(fileScanResult{
		task: fileScanTask{kind: "claude", path: replacePath, size: 123, mtimeNS: (baseTS + 1200) * 1e9, mtimeUnix: baseTS + 1200},
		ctx: ParseCtx{
			Session: "moved-sibling-sess",
			Cwd:     "/Users/alice/src/agent-coord",
			FirstTS: baseTS + 300,
			LastTS:  baseTS + 1200,
		},
	}, baseTS-365*86400)
	trMut.mu.Unlock()
	sSiblingMoved := BuildSessionTimeSeries(context.Background(), trMut, unscaledSess, 96, 8, 16*GiB)
	if sSiblingMoved.Source != "session-tree" {
		t.Fatalf("expected index invalidation when file moved into window via applyFileScanResultLocked, got %q", sSiblingMoved.Source)
	}
}

func Test10WHW3_SessionViewCache_NoOverInvalidationOnEnterAndSpace(t *testing.T) {
	baseTS := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC).Unix()
	sess := make10WHW3LargeSession(baseTS, 50, 30)
	series := make10WHW3SessionSeries(baseTS, 96)
	pal := makeTuiPalette(true)

	assoc := AssociateSessionJobsToSubagents(sess)
	var subWithJobs string
	for _, s := range sess.Subagents {
		if len(assoc.BySubagent[s.Session]) > 0 {
			subWithJobs = s.Session
			break
		}
	}

	for _, priv := range []int{0, 1, 2} {
		cache := &tuiSessionViewCache{}
		st := DefaultSessionViewState()
		st.Privacy = priv
		st.HostExpanded = true
		if priv > 0 {
			st.redactor = newTuiPrivacyRedactor(priv)
		}
		st.cache = cache
		st.CollapsedSubs = map[string]bool{subWithJobs: true}
		st.collapseGen = 1

		// Warm frame.
		_ = RenderFullScreenSessionView(sess, series, "mac-work", 140, 44, &st, pal, nil)
		baseRedVer0 := cache.baseRedactedVer
		baseTreeVer0 := cache.baseTreeVer
		redTreeVer0 := cache.redactedTreeVer
		telVer0 := cache.telVer

		// Enter (expand inline inspector card): must NOT bust baseRedacted, baseTree, redactedTree, or telemetry!
		st.ExpandedSubID = subWithJobs
		_ = RenderFullScreenSessionView(sess, series, "mac-work", 140, 44, &st, pal, nil)
		if cache.baseRedactedVer != baseRedVer0 || cache.baseTreeVer != baseTreeVer0 || cache.redactedTreeVer != redTreeVer0 || cache.telVer != telVer0 {
			t.Fatalf("privacy=%d Enter over-invalidated cache: baseRed %d->%d, baseTree %d->%d, redTree %d->%d, tel %d->%d",
				priv, baseRedVer0, cache.baseRedactedVer, baseTreeVer0, cache.baseTreeVer, redTreeVer0, cache.redactedTreeVer, telVer0, cache.telVer)
		}

		// Space (expand branch): must NOT bust baseRedacted, baseTree, or telemetry!
		st.CollapsedSubs[subWithJobs] = false
		st.collapseGen++
		_ = RenderFullScreenSessionView(sess, series, "mac-work", 140, 44, &st, pal, nil)
		if cache.baseRedactedVer != baseRedVer0 || cache.baseTreeVer != baseTreeVer0 || cache.telVer != telVer0 {
			t.Fatalf("privacy=%d Space over-invalidated cache: baseRed %d->%d, baseTree %d->%d, tel %d->%d",
				priv, baseRedVer0, cache.baseRedactedVer, baseTreeVer0, cache.baseTreeVer, telVer0, cache.telVer)
		}
		if cache.redactedTreeVer == redTreeVer0 {
			t.Fatalf("privacy=%d Space should update redactedTreeVer", priv)
		}

		// In-place CollapsedSubs mutation with collapseGen==0 (legacy caller pattern) still updates tree!
		st.collapseGen = 0
		st.CollapsedSubs[subWithJobs] = true
		lines1 := RenderFullScreenSessionView(sess, series, "mac-work", 140, 44, &st, pal, nil)
		st.CollapsedSubs[subWithJobs] = false
		lines2 := RenderFullScreenSessionView(sess, series, "mac-work", 140, 44, &st, pal, nil)
		if reflect.DeepEqual(lines1, lines2) {
			t.Fatalf("privacy=%d in-place CollapsedSubs toggle with collapseGen=0 failed to update rendered frame", priv)
		}
	}
}
