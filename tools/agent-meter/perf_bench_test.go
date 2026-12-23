package meter

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func makeBenchBuckets(n int, now int64) map[string]*UsageBucket {
	kinds := []string{"claude", "codex", "agy", "gemini", "grok", "copilot", "cursor"}
	models := []string{"claude-opus-4-6", "gpt-5.4", "gemini-3.8-flash", "grok-4", "claude-sonnet-4-6"}
	repos := []string{"agent-coord", "pr-coord", "skill-dump", "web-app", "ml-pipeline", "infra"}
	buckets := make(map[string]*UsageBucket, n)
	for i := 0; i < n; i++ {
		// Spread across 180 days (so ~5/6 are outside the 30-day window, matching real histories).
		ts := now - int64((i%17280)*900)
		kind := kinds[i%len(kinds)]
		model := models[i%len(models)]
		repo := repos[i%len(repos)]
		cost := float64(1+i%20) * 0.01
		key := fmt.Sprintf("b%d", i)
		buckets[key] = &UsageBucket{
			TS:    ts,
			Kind:  kind,
			Model: model,
			Repo:  repo,
			Usage: TokenUsage{
				Input:      int64(500 + i%5000),
				Output:     int64(100 + i%1000),
				CacheRead:  int64(2000 + i%10000),
				CacheWrite: int64(50 + i%500),
				Turns:      int64(1 + i%5),
				Cost:       &cost,
			},
		}
	}
	return buckets
}

func BenchmarkBuildProviderAnalytics(b *testing.B) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.Local).Unix()
	buckets := makeBenchBuckets(20000, now)
	providers := []string{"all", "claude", "codex", "agy", "gemini", "grok", "copilot", "cursor"}

	b.Run("SingleProvider_20kBuckets", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_ = BuildProviderAnalytics(buckets, "claude", now+3*86400, 7*86400, now)
		}
	})

	b.Run("All7ProvidersLoop_20kBuckets", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			for _, p := range providers {
				_ = BuildProviderAnalytics(buckets, p, now+3*86400, 7*86400, now)
			}
		}
	})

	specs := make([]ProviderAnalyticsSpec, len(providers))
	for i, p := range providers {
		specs[i] = ProviderAnalyticsSpec{Provider: p, ResetsAt: now + 3*86400, WindowSec: 7 * 86400}
	}
	b.Run("All7ProvidersBatched_20kBuckets", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_ = BuildAllProviderAnalytics(buckets, specs, now)
		}
	})
}

func BenchmarkScanAgentStorage(b *testing.B) {
	home := b.TempDir()
	// Create 5,000 files across 50 directories under ~/.claude/projects.
	payload := []byte(`{"type":"assistant","tokens":123}`)
	for d := 0; d < 50; d++ {
		dir := filepath.Join(home, ".claude", "projects", fmt.Sprintf("proj-%02d", d))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			b.Fatal(err)
		}
		for f := 0; f < 100; f++ {
			p := filepath.Join(dir, fmt.Sprintf("sess-%03d.jsonl", f))
			if err := os.WriteFile(p, payload, 0o644); err != nil {
				b.Fatal(err)
			}
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rep := ScanAgentStorage(home, 200000)
		if rep.TotalFiles != 5000 {
			b.Fatalf("expected 5000 files, got %d", rep.TotalFiles)
		}
	}
}

func BenchmarkBuildLinkedReport(b *testing.B) {
	root := b.TempDir()
	now := int64(1797200000)
	tr := newUsageTracker(UsageOptions{
		StatePath:   filepath.Join(root, "usage.json"),
		HomeDir:     root,
		OpenCodeDir: filepath.Join(root, "no-opencode"),
	})
	tr.ensureLoaded()
	repos := []string{"agent-coord", "pr-coord", "skill-dump", "web-app", "ml-pipeline"}
	// 500 active sessions + 500 expired sessions to exercise filter-while-copying.
	for i := 0; i < 1000; i++ {
		repo := repos[i%len(repos)]
		ts := now - int64((i%500)*60)
		if i >= 500 {
			ts = now - 30*86400 // outside 7d window
		}
		cost := 0.25
		branch := fmt.Sprintf("feat-%d", i)
		if i%10 == 0 {
			branch = fmt.Sprintf("pr-%d", 1+(i/10)%30)
		}
		tr.state.Files[fmt.Sprintf("/home/u/.claude/projects/%s/sess-%04d.jsonl", repo, i)] = &TrackedFile{
			Kind:    "claude",
			Size:    1024,
			MtimeNS: ts * 1e9,
			Ctx: ParseCtx{
				Session: fmt.Sprintf("sess-%04d", i),
				Cwd:     filepath.Join("/src", repo),
				Branch:  branch,
				Model:   "claude-opus-4-6",
				FirstTS: ts - 600,
				LastTS:  ts,
				Sum:     TokenUsage{Input: 1000, Output: 200, Turns: 2, Cost: &cost},
			},
		}
	}

	// 200 agent-coord jobs.
	jobsDir := filepath.Join(root, "jobs")
	if err := os.MkdirAll(jobsDir, 0o755); err != nil {
		b.Fatal(err)
	}
	var jobLines strings.Builder
	for i := 0; i < 200; i++ {
		repo := repos[i%len(repos)]
		rec, _ := json.Marshal(map[string]any{
			"id":   fmt.Sprintf("L%04d", i),
			"as":   fmt.Sprintf("worker-%d", i%30),
			"lb":   fmt.Sprintf("pr-%d test", 1+i%30),
			"repo": repo,
			"c":    4.0,
			"m":    float64(2 * GiB),
			"r":    60.0,
			"t":    float64(now - int64(i*90)),
		})
		jobLines.Write(rec)
		jobLines.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(jobsDir, "2026-12.jsonl"), []byte(jobLines.String()), 0o644); err != nil {
		b.Fatal(err)
	}

	// 30 PRs in pr-coord state.json.
	prCoordDir := filepath.Join(root, "pr-coord")
	prStateDir := filepath.Join(prCoordDir, "agent-coord")
	if err := os.MkdirAll(prStateDir, 0o755); err != nil {
		b.Fatal(err)
	}
	var prs []map[string]any
	var agents []map[string]any
	for i := 1; i <= 30; i++ {
		prs = append(prs, map[string]any{"number": i, "title": fmt.Sprintf("PR #%d", i), "stage": "ci"})
		agents = append(agents, map[string]any{"name": fmt.Sprintf("worker-%d", i-1), "pr": fmt.Sprintf("#%d", i)})
	}
	prBytes, _ := json.Marshal(map[string]any{"prs": prs, "agents": agents})
	if err := os.WriteFile(filepath.Join(prStateDir, "state.json"), prBytes, 0o644); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rep := tr.BuildLinkedReport(7*86400, "", jobsDir, []string{prCoordDir}, now)
		if len(rep.Sessions) != 500 {
			b.Fatalf("expected 500 sessions, got %d", len(rep.Sessions))
		}
	}
}

func BenchmarkUsageTrackerScan(b *testing.B) {
	now := int64(1797200000)
	tsISO := "2026-12-13T21:00:00Z"

	makeBenchHome := func(b *testing.B) string {
		b.Helper()
		home := b.TempDir()
		write := func(rel, body string) {
			p := filepath.Join(home, rel)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				b.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
				b.Fatal(err)
			}
		}
		// 16 files x 250 lines = 4000 lines across claude, codex, agy.
		filler := strings.Repeat("x", 1024)
		for f := 0; f < 6; f++ {
			var sb strings.Builder
			for l := 0; l < 250; l++ {
				fmt.Fprintf(&sb,
					`{"type":"assistant","sessionId":"cs-%d","cwd":"/src/agent-coord","gitBranch":"main","timestamp":"%s","requestId":"req-%d-%d","message":{"id":"msg-%d-%d","model":"claude-opus-4-6","stop_reason":"end_turn","content":"%s","usage":{"input_tokens":1200,"output_tokens":300,"cache_read_input_tokens":5000,"cache_creation_input_tokens":200}}}`+"\n",
					f, tsISO, f, l, f, l, filler)
			}
			write(fmt.Sprintf(".claude/projects/agent-coord/sess-%d.jsonl", f), sb.String())
		}
		for f := 0; f < 5; f++ {
			var sb strings.Builder
			fmt.Fprintf(&sb, `{"timestamp":"%s","type":"session_meta","payload":{"id":"cx-%d","cwd":"/src/agent-coord","git":{"branch":"main"}}}`+"\n", tsISO, f)
			fmt.Fprintf(&sb, `{"timestamp":"%s","type":"turn_context","payload":{"model":"gpt-5.4","cwd":"/src/agent-coord"}}`+"\n", tsISO)
			for l := 1; l <= 248; l++ {
				fmt.Fprintf(&sb,
					`{"timestamp":"%s","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":%d,"cached_input_tokens":%d,"output_tokens":%d,"reasoning_output_tokens":%d,"cache_write_input_tokens":0}}}}`+"\n",
					tsISO, l*1500, l*1000, l*200, l*50)
			}
			write(fmt.Sprintf(".codex/sessions/2026/12/13/rollout-%d.jsonl", f), sb.String())
		}
		for f := 0; f < 5; f++ {
			var sb strings.Builder
			for l := 1; l <= 250; l++ {
				fmt.Fprintf(&sb,
					`{"source":"MODEL","step_index":%d,"model":"gemini-3.8-flash","created_at":"%s","content":"%s","input_tokens":800,"cache_read_tokens":400,"output_tokens":150,"thinking_tokens":40}`+"\n",
					l, tsISO, filler)
			}
			write(fmt.Sprintf(".gemini/antigravity-cli/brain/agy-%d/.system_generated/logs/transcript_full.jsonl", f), sb.String())
		}
		return home
	}

	b.Run("ColdScan16Files4000Lines", func(b *testing.B) {
		home := makeBenchHome(b)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			tr := newUsageTracker(UsageOptions{
				StatePath:   filepath.Join(b.TempDir(), "usage.json"),
				HomeDir:     home,
				OpenCodeDir: filepath.Join(home, "no-opencode"),
			})
			tr.Scan(now)
		}
	})

	b.Run("WarmScanUnchangedWithAgyMeta", func(b *testing.B) {
		home := makeBenchHome(b)
		// Add agy history.jsonl + fake conversation_summaries.db.
		base := filepath.Join(home, ".gemini", "antigravity-cli")
		var hist strings.Builder
		for i := 0; i < 200; i++ {
			fmt.Fprintf(&hist, `{"conversationId":"agy-%d","workspace":"/src/agent-coord"}`+"\n", i)
		}
		if err := os.WriteFile(filepath.Join(base, "history.jsonl"), []byte(hist.String()), 0o644); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(base, "conversation_summaries.db"), []byte("fake-db"), 0o644); err != nil {
			b.Fatal(err)
		}
		origSQL := sqlite3RunFn
		sqlite3RunFn = func(dbPath, sql string) ([]byte, error) {
			return []byte("agy-0\x1fBench Title\x1f[\"file:///src/agent-coord\"]\x1f\x1e"), nil
		}
		defer func() { sqlite3RunFn = origSQL }()

		tr := newUsageTracker(UsageOptions{
			StatePath:   filepath.Join(b.TempDir(), "usage.json"),
			HomeDir:     home,
			OpenCodeDir: filepath.Join(home, "no-opencode"),
		})
		tr.Scan(now) // prime state
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			tr.Scan(now)
		}
	})
}

func BenchmarkParseJSONLLine(b *testing.B) {
	prices := loadPriceTable("")
	filler := strings.Repeat("a", 2048)

	claudeLine := []byte(fmt.Sprintf(
		`{"type":"assistant","sessionId":"cs-1","cwd":"/src/agent-coord","gitBranch":"main","timestamp":"2026-12-13T21:00:00Z","requestId":"req-1","message":{"id":"msg-1","model":"claude-opus-4-6","stop_reason":"end_turn","content":"%s","usage":{"input_tokens":1200,"output_tokens":300,"cache_read_input_tokens":5000,"cache_creation_input_tokens":200,"output_tokens_details":{"thinking_tokens":80},"cache_creation":{"ephemeral_1h_input_tokens":100},"server_tool_use":{"web_search_requests":1},"inference_geo":"us","speed":"fast"}}}`,
		filler))
	codexLine := []byte(`{"timestamp":"2026-12-13T21:00:00Z","type":"event_msg","payload":{"type":"token_count","rate_limits":{"plan_type":"pro","primary":{"used_percent":42.5,"window_minutes":300,"resets_at":1797210000}},"info":{"total_token_usage":{"input_tokens":5000,"cached_input_tokens":3000,"output_tokens":600,"reasoning_output_tokens":120,"cache_write_input_tokens":100}}}}`)
	agyLine := []byte(fmt.Sprintf(
		`{"source":"MODEL","step_index":42,"model":"gemini-3.8-flash","created_at":"2026-12-13T21:00:00Z","content":"%s","input_tokens":800,"cache_read_tokens":400,"output_tokens":150,"thinking_tokens":40}`,
		filler))

	b.Run("ClaudeAssistant", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			var ctx ParseCtx
			var out ParseOut
			parseClaudeLine(claudeLine, &ctx, nil, prices, &out)
		}
	})

	b.Run("CodexTokenCount", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			ctx := ParseCtx{Model: "gpt-5.4"}
			var out ParseOut
			parseCodexLine(codexLine, &ctx, prices, &out)
		}
	})

	b.Run("AgyModel", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			var ctx ParseCtx
			var out ParseOut
			parseAgyLine(agyLine, &ctx, prices, &out)
		}
	})
}
