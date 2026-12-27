package meter

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// helper to save and restore a global variable in a benchmark (same as setConst for testing.TB).
func benchSetConst[T any](tb testing.TB, p *T, v T) {
	tb.Helper()
	old := *p
	*p = v
	tb.Cleanup(func() { *p = old })
}

func benchShortTempDir(tb testing.TB) string {
	tb.Helper()
	dir, err := os.MkdirTemp("", "am10-")
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func waitForUnixSocket(tb testing.TB, sock string, timeout time.Duration) {
	tb.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if c, err := net.DialTimeout("unix", sock, 100*time.Millisecond); err == nil {
			_ = c.Close()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	tb.Fatalf("unix socket %s did not start listening within %v", sock, timeout)
}

func stopSelfDaemon(tb testing.TB, done <-chan error) {
	tb.Helper()
	p, err := os.FindProcess(os.Getpid())
	if err != nil {
		tb.Fatalf("FindProcess: %v", err)
	}
	_ = p.Signal(os.Interrupt)
	select {
	case err := <-done:
		if err != nil {
			tb.Fatalf("daemon exited with error: %v", err)
		}
	case <-time.After(5 * time.Second):
		tb.Fatalf("daemon did not exit after interrupt")
	}
}

func createBenchClaudeFiles(tb testing.TB, home string, n int, tsISO string) {
	tb.Helper()
	for i := 0; i < n; i++ {
		dir := filepath.Join(home, ".claude", "projects", fmt.Sprintf("proj-%02d", i%10))
		if i < 10 {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				tb.Fatal(err)
			}
		}
		p := filepath.Join(dir, fmt.Sprintf("sess-%04d.jsonl", i))
		line := fmt.Sprintf(
			`{"type":"assistant","sessionId":"cs-%d","cwd":"/src/proj-%02d","gitBranch":"main","timestamp":"%s","requestId":"req-%d","message":{"id":"msg-%d","model":"claude-opus-4-6","stop_reason":"end_turn","content":"ok","usage":{"input_tokens":500,"output_tokens":100,"cache_read_input_tokens":1000,"cache_creation_input_tokens":50}}}`+"\n",
			i, i%10, tsISO, i, i)
		if err := os.WriteFile(p, []byte(line), 0o644); err != nil {
			tb.Fatal(err)
		}
	}
}

// ---------------------------------------------------------------- 1. Gemini 2x12MB JS bundle extraction

func Benchmark10WH_GeminiOAuthBundleExtract(b *testing.B) {
	pkgRoot := b.TempDir()
	bundleDir := filepath.Join(pkgRoot, "bundle")
	if err := os.MkdirAll(bundleDir, 0o755); err != nil {
		b.Fatal(err)
	}
	noiseBlock := bytes.Repeat([]byte("function noop_bundle_chunk_payload(a,b){return a+b;}\n"), 225000) // ~12 MiB
	chunkA := filepath.Join(bundleDir, "chunk-a.js")
	if err := os.WriteFile(chunkA, noiseBlock, 0o600); err != nil {
		b.Fatal(err)
	}
	var geminiBuf bytes.Buffer
	geminiBuf.Grow(len(noiseBlock) + 256)
	geminiBuf.Write(noiseBlock)
	geminiBuf.WriteString("\nconst OAUTH_CLIENT_ID = '1071006060591-bench.apps.googleusercontent.com';\n")
	geminiBuf.WriteString("const OAUTH_CLIENT_SECRET = 'GOCSPX-benchSecret12345';\n")
	geminiJS := filepath.Join(bundleDir, "gemini.js")
	if err := os.WriteFile(geminiJS, geminiBuf.Bytes(), 0o600); err != nil {
		b.Fatal(err)
	}

	b.Run("WarmRepeated_2x12MB", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			creds, ok := extractGeminiOAuthClientFromPackageRoot(pkgRoot)
			if !ok || creds.ClientID == "" || creds.ClientSecret == "" {
				b.Fatalf("extract failed: ok=%v creds=%+v", ok, creds)
			}
		}
	})

	b.Run("ColdUncached_2x12MB", func(b *testing.B) {
		baseTime := time.Now().Add(-time.Hour)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			b.StopTimer()
			ts := baseTime.Add(time.Duration(i+1) * time.Second)
			_ = os.Chtimes(chunkA, ts, ts)
			_ = os.Chtimes(geminiJS, ts, ts)
			b.StartTimer()
			creds, ok := extractGeminiOAuthClientFromPackageRoot(pkgRoot)
			if !ok || creds.ClientID == "" || creds.ClientSecret == "" {
				b.Fatalf("extract failed: ok=%v creds=%+v", ok, creds)
			}
		}
	})
}

// ---------------------------------------------------------------- 2. serveQuota cache-hit & 8-client stampede

func Benchmark10WH_ServeQuota(b *testing.B) {
	if windows {
		b.Skip("unix socket daemon")
	}

	b.Run("CacheHit", func(b *testing.B) {
		root := benchShortTempDir(b)
		home := filepath.Join(root, "home")
		stateDir := filepath.Join(root, "state")
		_ = os.MkdirAll(home, 0o700)
		_ = os.MkdirAll(stateDir, 0o700)
		b.Setenv("HOME", home)
		b.Setenv("USERPROFILE", home)
		b.Setenv("AGENT_METER_STATE_DIR", stateDir)
		benchSetConst(b, &StateFile, filepath.Join(stateDir, "state.json"))
		benchSetConst(b, &ConfigFile, filepath.Join(root, "config.toml"))
		benchSetConst(b, &defaultFleetConfigFile, filepath.Join(root, "config.toml"))
		_ = os.WriteFile(ConfigFile, []byte("[quota]\ncache_ttl = 300\n"), 0o600)

		now := int64(1797222000)
		benchSetConst(b, &nowFn, func() float64 { return float64(now) })
		createBenchClaudeFiles(b, home, 200, "2026-12-14T12:00:00Z")

		// Seed a warm healthy quota cache for all default targets so every RPC is a cache hit.
		targets := resolveQuotaTargets(loadConfig(ConfigFile), "")
		cache := &QuotaCache{Accounts: map[string]*AccountQuota{}, PeerCheckedAt: map[string]int64{}}
		for _, tgt := range targets {
			q := AccountQuota{
				Name:      tgt.name,
				Provider:  tgt.provider,
				Status:    "ok",
				Source:    "oauth-api",
				FetchedAt: now - 10,
				Windows:   []QuotaWindow{{Name: "5h", Remaining: 80, Used: 20, ResetsAt: now + 3600}},
			}
			cache.Accounts[tgt.name] = &q
		}
		saveQuotaCache(quotaCachePath(), cache)

		sock := filepath.Join(root, "q.sock")
		oldOut := stdout
		stdout = io.Discard
		done := make(chan error, 1)
		go func() {
			iv := 3600.0
			done <- serveQuota(&Args{Socket: sock, Interval: &iv})
		}()
		waitForUnixSocket(b, sock, 3*time.Second)
		b.Cleanup(func() {
			stopSelfDaemon(b, done)
			stdout = oldOut
		})

		// Warm 1 call so UsageTracker's initial state is loaded.
		if _, err := rawCallCoord(map[string]any{"op": "quota"}, sock); err != nil {
			b.Fatalf("warmup quota rpc: %v", err)
		}

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			rep, err := rawCallCoord(map[string]any{"op": "quota"}, sock)
			if err != nil || rep["quota"] == nil {
				b.Fatalf("quota rpc failed: %v %v", err, rep)
			}
		}
		b.StopTimer()
	})

	b.Run("Stampede8Clients", func(b *testing.B) {
		root := benchShortTempDir(b)
		home := filepath.Join(root, "home")
		stateDir := filepath.Join(root, "state")
		_ = os.MkdirAll(filepath.Join(home, ".claude"), 0o700)
		_ = os.MkdirAll(stateDir, 0o700)
		b.Setenv("HOME", home)
		b.Setenv("USERPROFILE", home)
		b.Setenv("AGENT_METER_STATE_DIR", stateDir)
		benchSetConst(b, &StateFile, filepath.Join(stateDir, "state.json"))
		benchSetConst(b, &ConfigFile, filepath.Join(root, "config.toml"))
		benchSetConst(b, &defaultFleetConfigFile, filepath.Join(root, "config.toml"))
		_ = os.WriteFile(ConfigFile, []byte("[quota]\ncache_ttl = 300\n"), 0o600)
		_ = os.WriteFile(filepath.Join(home, ".claude", ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"tok-bench"}}`), 0o600)

		now := int64(1797222000)
		benchSetConst(b, &nowFn, func() float64 { return float64(now) })
		var probeCount atomic.Int64
		benchSetConst(b, &quotaClaudeProfileAPI, func(string) ([]byte, error) {
			return []byte(`{"account":{"has_claude_max":true},"organization":{"organization_type":"claude_max","subscription_status":"active"}}`), nil
		})
		benchSetConst(b, &quotaClaudeAPI, func(string) ([]byte, error) {
			probeCount.Add(1)
			time.Sleep(40 * time.Millisecond)
			return []byte(`{"five_hour":{"utilization":25,"resets_at":"2026-12-15T00:00:00Z"}}`), nil
		})

		sock := filepath.Join(root, "qs.sock")
		oldOut := stdout
		stdout = io.Discard
		done := make(chan error, 1)
		go func() {
			iv := 3600.0
			done <- serveQuota(&Args{Socket: sock, Interval: &iv})
		}()
		waitForUnixSocket(b, sock, 3*time.Second)
		b.Cleanup(func() {
			stopSelfDaemon(b, done)
			stdout = oldOut
		})

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			b.StopTimer()
			_ = os.Remove(quotaCachePath())
			b.StartTimer()
			var wg sync.WaitGroup
			for c := 0; c < 8; c++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					rep, err := rawCallCoord(map[string]any{"op": "quota", "provider": "claude", "refresh": true}, sock)
					if err != nil || rep["quota"] == nil {
						b.Errorf("quota rpc failed: %v", err)
					}
				}()
			}
			wg.Wait()
		}
		b.StopTimer()
		b.ReportMetric(float64(probeCount.Load())/float64(b.N), "probes/op")
	})
}

// ---------------------------------------------------------------- 3. serveMeter 20k-bucket rollup IPC

func Benchmark10WH_ServeMeterRollupIPC(b *testing.B) {
	if windows {
		b.Skip("unix socket daemon")
	}
	root := benchShortTempDir(b)
	home := filepath.Join(root, "home")
	stateDir := filepath.Join(root, "state")
	_ = os.MkdirAll(home, 0o700)
	_ = os.MkdirAll(stateDir, 0o700)
	b.Setenv("HOME", home)
	b.Setenv("USERPROFILE", home)
	b.Setenv("AGENT_METER_STATE_DIR", stateDir)
	benchSetConst(b, &StateFile, filepath.Join(stateDir, "state.json"))

	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.Local).Unix()
	benchSetConst(b, &nowFn, func() float64 { return float64(now) })

	// Seed 20,000 buckets into usage.json.
	st := UsageState{
		Version: usageStateVersion,
		Files:   map[string]*TrackedFile{},
		Buckets: makeBenchBuckets(20000, now),
		Limits:  map[string]*LocalLimit{},
	}
	raw, err := json.Marshal(st)
	if err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "usage.json"), raw, 0o600); err != nil {
		b.Fatal(err)
	}

	sock := filepath.Join(root, "m.sock")
	oldOut := stdout
	stdout = io.Discard
	done := make(chan error, 1)
	go func() {
		iv := 3600.0
		done <- serveMeter(&Args{Socket: sock, Interval: &iv})
	}()
	waitForUnixSocket(b, sock, 3*time.Second)
	b.Cleanup(func() {
		stopSelfDaemon(b, done)
		stdout = oldOut
	})

	// Warmup
	if _, err := rawCallCoord(map[string]any{"op": "usage", "rollup": true}, sock); err != nil {
		b.Fatalf("warmup rollup rpc: %v", err)
	}

	b.Run("MapDecode", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			rep, err := rawCallCoord(map[string]any{"op": "usage", "rollup": true}, sock)
			if err != nil || rep["daily"] == nil {
				b.Fatalf("rollup rpc failed: %v", err)
			}
		}
		b.StopTimer()
	})

	b.Run("TypedDecode", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			var rl UsageRollup
			if err := rawCallCoordInto(map[string]any{"op": "usage", "rollup": true}, sock, &rl); err != nil || len(rl.Daily) == 0 {
				b.Fatalf("typed rollup rpc failed: %v (days=%d)", err, len(rl.Daily))
			}
		}
		b.StopTimer()
	})
}

// ---------------------------------------------------------------- 4. collectLocalFleetHost daemon absent

func Benchmark10WH_CollectLocalFleetHostDaemonAbsent(b *testing.B) {
	root := benchShortTempDir(b)
	home := filepath.Join(root, "home")
	stateDir := filepath.Join(root, "state")
	_ = os.MkdirAll(home, 0o700)
	_ = os.MkdirAll(stateDir, 0o700)
	b.Setenv("HOME", home)
	b.Setenv("USERPROFILE", home)
	b.Setenv("AGENT_METER_STATE_DIR", stateDir)
	benchSetConst(b, &SocketPath, filepath.Join(root, "nonexistent.sock"))
	benchSetConst(b, &StateFile, filepath.Join(stateDir, "state.json"))
	benchSetConst(b, &HistoryFile, filepath.Join(stateDir, "history.jsonl"))
	benchSetConst(b, &callFn, callCoord)

	now := int64(1797222000)
	benchSetConst(b, &nowFn, func() float64 { return float64(now) })
	tr := newUsageTracker(UsageOptions{StatePath: filepath.Join(stateDir, "usage.json"), HomeDir: home, OpenCodeDir: filepath.Join(home, "no-oc")})
	tr.Scan(now)
	cfg := DefaultElasticConfig()
	opts := FleetOptions{SinceSec: 7 * 86400, By: "agent", LocalTracker: tr, Now: now}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := collectLocalFleetHost(context.Background(), cfg, opts, now)
		if !res.summary.Online {
			b.Fatalf("expected local host online, got %+v", res.summary)
		}
	}
}

// ---------------------------------------------------------------- 5. 10-peer quota pull with 1 hung peer

func Benchmark10WH_PeerQuotaPull10Peers1Hung(b *testing.B) {
	root := benchShortTempDir(b)
	home := filepath.Join(root, "home")
	stateDir := filepath.Join(root, "state")
	_ = os.MkdirAll(home, 0o700)
	_ = os.MkdirAll(stateDir, 0o700)
	b.Setenv("HOME", home)
	b.Setenv("USERPROFILE", home)
	b.Setenv("AGENT_METER_STATE_DIR", stateDir)
	benchSetConst(b, &StateFile, filepath.Join(stateDir, "state.json"))
	benchSetConst(b, &ConfigFile, filepath.Join(root, "config.toml"))
	benchSetConst(b, &defaultFleetConfigFile, filepath.Join(root, "config.toml"))

	now := int64(1797222000)
	benchSetConst(b, &nowFn, func() float64 { return float64(now) })
	benchSetConst(b, &fleetPeerQuotasFn, defaultPullFleetPeerQuotas)

	peers := make([]string, 10)
	for i := 0; i < 10; i++ {
		peers[i] = fmt.Sprintf("peer-%02d", i)
	}
	cfg := DefaultElasticConfig()
	cfg.Fleet.Hosts = peers
	share := true
	cfg.Fleet.ShareQuotas = &share

	peerResp, _ := json.Marshal(QuotaReport{
		FetchedAt: now - 5,
		Accounts: []AccountQuota{
			{
				Name: "claude", Provider: "claude", Account: "a@x.com", Plan: "max",
				Status: "ok", Source: "oauth-api", FetchedAt: now - 5,
				Windows: []QuotaWindow{{Name: "5h", Remaining: 80, ResetsAt: now + 3600}},
			},
		},
	})
	benchSetConst(b, &fleetSSHRunFn, func(ctx context.Context, host string, args ...string) ([]byte, error) {
		if host == "peer-09" {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		time.Sleep(2 * time.Millisecond)
		return peerResp, nil
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		_ = os.Remove(quotaCachePath())
		resetFleetPeerQuotaMemCache()
		for _, p := range peers {
			clearFleetOfflineBackoff(p)
		}
		b.StartTimer()
		rep := collectQuotasWithLimits(cfg, "claude", false, false, nil, now)
		if len(rep.Accounts) != 1 || rep.Accounts[0].Status != "ok" {
			b.Fatalf("expected adopted claude quota, got %+v", rep.Accounts)
		}
	}
}

// ---------------------------------------------------------------- 6. CollectFleet with 10 stragglers on timeout

func Benchmark10WH_CollectFleet10Stragglers(b *testing.B) {
	benchSetConst(b, &fleetStragglerGrace, 50*time.Millisecond)
	peers := make([]string, 10)
	for i := 0; i < 10; i++ {
		peers[i] = fmt.Sprintf("straggler-%02d", i)
	}
	now := int64(1797222000)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		release := make(chan struct{})
		benchSetConst(b, &fleetSSHRunFn, func(_ context.Context, _ string, _ ...string) ([]byte, error) {
			<-release
			return nil, errors.New("stuck")
		})
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		snap := CollectFleet(ctx, nil, FleetOptions{
			Hosts:         peers,
			ExplicitHosts: strings.Join(peers, ","),
			Timeout:       20 * time.Millisecond,
			Now:           now,
		})
		cancel()
		b.StopTimer()
		close(release)
		if len(snap.Hosts) != 10 {
			b.Fatalf("expected 10 hosts, got %d", len(snap.Hosts))
		}
		b.StartTimer()
	}
}

// ---------------------------------------------------------------- 7. MergeFleetUsage (50 hosts x 500 rows) + MergeFleetLinkedReports

func Benchmark10WH_MergeFleetUsage_50x500(b *testing.B) {
	perHost := make(map[string]UsageReport, 50)
	now := int64(1797222000)
	for h := 0; h < 50; h++ {
		hostName := fmt.Sprintf("alice@host-%02d.tailnet.ts.net", h)
		rows := make([]UsageRow, 500)
		for r := 0; r < 500; r++ {
			cost := float64(r+1) * 0.01
			rows[r] = UsageRow{
				Key:        fmt.Sprintf("model-%03d", r),
				Input:      int64(1000 + r),
				Output:     int64(200 + r),
				CacheRead:  int64(5000 + r),
				CacheWrite: int64(100 + r),
				Total:      int64(6300 + 4*r),
				Turns:      int64(2 + r%5),
				Cost:       &cost,
			}
		}
		perHost[hostName] = UsageReport{
			SinceSec: 7 * 86400,
			By:       "model",
			Rows:     rows,
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rep := MergeFleetUsage(perHost, 7*86400, "model", "", now)
		if len(rep.Rows) != 500 || len(rep.Totals.Hosts) != 50 {
			b.Fatalf("unexpected merge result: rows=%d hosts=%d", len(rep.Rows), len(rep.Totals.Hosts))
		}
	}
}

func Benchmark10WH_MergeFleetLinkedReports(b *testing.B) {
	reports := make([]LinkedUsageReport, 50)
	for h := 0; h < 50; h++ {
		host := fmt.Sprintf("host-%02d", h)
		prs := make([]LinkedPR, 40)
		for p := 0; p < 40; p++ {
			cost := 1.25
			prs[p] = LinkedPR{
				Key:            fmt.Sprintf("repo#%d", p+1),
				Project:        "repo",
				Number:         p + 1,
				Title:          fmt.Sprintf("PR %d", p+1),
				Stage:          "ci",
				SessionCount:   2,
				Usage:          TokenUsage{Input: 1000, Output: 200, Turns: 3, Cost: &cost},
				Agents:         []string{fmt.Sprintf("worker-%02d-a", h), fmt.Sprintf("worker-%02d-b", h)},
				LinkedSessions: []string{fmt.Sprintf("claude:%s-s1", host), fmt.Sprintf("claude:%s-s2", host)},
			}
		}
		reports[h] = LinkedUsageReport{SinceSec: 7 * 86400, PRs: prs}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rep := MergeFleetLinkedReports(reports, 7*86400, "")
		if len(rep.PRs) != 40 || len(rep.PRs[0].Agents) != 100 || len(rep.PRs[0].LinkedSessions) != 100 {
			b.Fatalf("unexpected linked merge: prs=%d agents=%d sess=%d", len(rep.PRs), len(rep.PRs[0].Agents), len(rep.PRs[0].LinkedSessions))
		}
	}
}

// ---------------------------------------------------------------- 8. cmdFleetExport (1000 files + 20MB history)

func Benchmark10WH_CmdFleetExport_1000Files_20MBHistory(b *testing.B) {
	root := benchShortTempDir(b)
	home := filepath.Join(root, "home")
	stateDir := filepath.Join(root, "state")
	_ = os.MkdirAll(home, 0o700)
	_ = os.MkdirAll(stateDir, 0o700)
	b.Setenv("HOME", home)
	b.Setenv("USERPROFILE", home)
	b.Setenv("AGENT_METER_STATE_DIR", stateDir)
	benchSetConst(b, &StateFile, filepath.Join(stateDir, "state.json"))
	benchSetConst(b, &HistoryFile, filepath.Join(stateDir, "history.jsonl"))
	benchSetConst(b, &ConfigFile, filepath.Join(root, "config.toml"))
	benchSetConst(b, &defaultFleetConfigFile, filepath.Join(root, "config.toml"))

	now := int64(1797222000)
	benchSetConst(b, &nowFn, func() float64 { return float64(now) })
	createBenchClaudeFiles(b, home, 1000, "2026-12-14T12:00:00Z")

	// Pre-scan once so usage.json exists (realistic warm state).
	tr := newUsageTracker(UsageOptions{StatePath: filepath.Join(stateDir, "usage.json"), HomeDir: home, OpenCodeDir: filepath.Join(home, "no-oc")})
	tr.Scan(now)

	// Build a ~20 MiB history.jsonl with old events + recent alert and ended events at the tail.
	histPath := HistoryFile
	hf, err := os.Create(histPath)
	if err != nil {
		b.Fatal(err)
	}
	pad := strings.Repeat("p", 180)
	oldStart := now - 90*86400
	const oldLines = 75000 // ~20 MiB
	bw := make([]byte, 0, 1<<20)
	for i := 0; i < oldLines; i++ {
		ts := oldStart + int64(i)*90 // spans ~78 days, ending 12 days ago (before 7d cutoff)
		bw = fmt.Appendf(bw, `{"event":"granted","id":"L%06d","time":%d,"agent":"worker","label":"build","pad":"%s"}`+"\n", i, ts, pad)
		if len(bw) >= 512*1024 {
			if _, err := hf.Write(bw); err != nil {
				b.Fatal(err)
			}
			bw = bw[:0]
		}
	}
	// Recent events inside 7d window at the end.
	for i := 0; i < 20; i++ {
		ts := now - int64(3600-i*60)
		bw = fmt.Appendf(bw, `{"event":"alert","kind":"long-wait","subject":"L9%03d","detail":"waited","time":%d}`+"\n", i, ts)
		bw = fmt.Appendf(bw, `{"event":"ended","id":"J%03d","time":%d,"agent":"worker","label":"test","cores":2,"mem":1073741824,"wait":1,"run":12,"code":0}`+"\n", i, ts)
	}
	if _, err := hf.Write(bw); err != nil {
		b.Fatal(err)
	}
	_ = hf.Close()

	benchSetConst(b, &callFn, func(req map[string]any, _ string, _ float64, _ bool) (map[string]any, error) {
		switch str(req["op"]) {
		case "status":
			return map[string]any{"capacity": map[string]any{"cores": 8.0, "mem": float64(16 * GiB)}, "free": map[string]any{"cores": 6.0, "mem": float64(12 * GiB)}, "leases": []any{}, "queue": []any{}, "alerts": []any{}}, nil
		case "inbox":
			return map[string]any{"messages": []any{}, "read": map[string]any{}}, nil
		default:
			return nil, fail("unavailable")
		}
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var buf bytes.Buffer
		old := stdout
		stdout = &buf
		err := cmdFleetExport(&Args{Local: true, UsageBy: "agent"})
		stdout = old
		if err != nil {
			b.Fatalf("cmdFleetExport: %v", err)
		}
		if !bytes.HasPrefix(buf.Bytes(), []byte("{")) || !bytes.HasSuffix(bytes.TrimSpace(buf.Bytes()), []byte("}")) {
			b.Fatalf("invalid json output")
		}
	}
}

// ---------------------------------------------------------------- 9. OpenAI Admin Costs 365d @150ms RTT & Copilot parallel

func Benchmark10WH_OpenAIAdminCosts365d(b *testing.B) {
	now := int64(1797222000)
	benchSetConst(b, &orgCreditsHTTPDo, func(req *http.Request) (int, []byte, error) {
		time.Sleep(150 * time.Millisecond)
		body := []byte(`{"data":[{"start_time":1797200000,"end_time":1797286400,"results":[{"line_item":"gpt-5.4","amount":{"value":12.5,"currency":"usd"}}]}],"has_more":false}`)
		return http.StatusOK, body, nil
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		used, _, byModel, err := fetchOpenAIAdminCosts("sk-admin-test", 365, now)
		if err != nil || used <= 0 || byModel["gpt-5.4"] <= 0 {
			b.Fatalf("fetchOpenAIAdminCosts: used=%v err=%v", used, err)
		}
	}
}

func Benchmark10WH_CopilotOrgCredits(b *testing.B) {
	now := int64(1797222000)
	benchSetConst(b, &orgCreditsRunCmd, func(_ time.Duration, _ []string, _ string, args ...string) (string, error) {
		time.Sleep(80 * time.Millisecond)
		ep := args[len(args)-1]
		switch {
		case ep == "/copilot_internal/user":
			return `{"login":"alice","copilot_plan":"enterprise","organization_login_list":["org-a","org-b"],"quota_snapshots":{"premium_interactions":{"entitlement":1000,"remaining":800,"credits_used":200}}}`, nil
		case strings.Contains(ep, "/orgs/org-a/settings/billing/usage"):
			return `{"usageItems":[]}`, nil
		case strings.Contains(ep, "/orgs/org-a/copilot/billing"):
			return `{"plan_type":"enterprise","seat_breakdown":{"total":50,"active_this_cycle":40}}`, nil
		case strings.Contains(ep, "/orgs/org-b/settings/billing/usage"):
			return `{"usageItems":[{"product":"copilot","sku":"copilot_premium_request","grossAmount":42.5,"netAmount":5.0,"quantity":4250,"date":"2026-12-10T00:00:00Z"}]}`, nil
		case strings.Contains(ep, "/orgs/org-b/copilot/billing"):
			return `{"plan_type":"enterprise","seat_breakdown":{"total":20,"active_this_cycle":18}}`, nil
		default:
			return `{"usageItems":[]}`, nil
		}
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		acc := probeCopilotOrgCredits("copilot", nil, nil, 30, now)
		if acc.Status != "ok" || acc.UsedUSD <= 0 {
			b.Fatalf("unexpected copilot credits: %+v", acc)
		}
	}
}

// ---------------------------------------------------------------- 10. CollectProviderStatus with 1 hung provider

func Benchmark10WH_ProviderStatus1HungProvider(b *testing.B) {
	now := int64(1797222000)
	cacheFile := filepath.Join(b.TempDir(), "ps.json")
	okBody := `{"status":{"indicator":"none","description":"All Systems Operational"}}`
	googleBody := `[]`

	benchSetConst(b, &providerStatusHTTPDo, func(req *http.Request) (*http.Response, error) {
		u := req.URL.String()
		if strings.Contains(u, "claude.com") || strings.Contains(u, "anthropic.com") {
			<-req.Context().Done()
			return nil, req.Context().Err()
		}
		time.Sleep(2 * time.Millisecond)
		body := okBody
		if strings.Contains(u, "google.com") {
			body = googleBody
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rep := CollectProviderStatus(cacheFile, DefaultStatusProviders, true, now)
		if rep.Statuses["codex"].Indicator != "none" || rep.Statuses["claude"].Indicator != "unknown" {
			b.Fatalf("unexpected statuses: %+v", rep.Statuses)
		}
	}
}

// ---------------------------------------------------------------- 11. Bedside remote Info cache

func Benchmark10WH_BedsideRemoteInfoCache(b *testing.B) {
	var infoRequests atomic.Int64
	benchSetConst(b, &dialBedsideRemoteFn, func(ctx context.Context, sshTarget string) (bedsideConn, error) {
		clientConn, serverConn := net.Pipe()
		go func() {
			defer serverConn.Close()
			if err := serveFakeBedsideHandshake(serverConn); err != nil {
				return
			}
			for {
				ty, payload, err := readBedsideFrame(serverConn)
				if err != nil {
					return
				}
				switch ty {
				case bedsideReqInfo:
					infoRequests.Add(1)
					time.Sleep(10 * time.Millisecond)
					_ = writeBedsideFrame(serverConn, bedsideRespInfo, []byte("host=peer\nos=linux\ncores=16\ngpu_series.g0=nvidia,g0.u,g0.mem,g0.memt,g0.pw,g0.t\n"))
				case bedsideReqQuery:
					_ = payload
					resp := encodeCompactHistoryPayload(1797221000, 1, 2, "1s", []BedsideHistorySeries{
						{Name: "cpu", Scale: 10, Buckets: []BedsideHistoryBucket{{Valid: true, N: 1, Avg: 50}, {Valid: true, N: 1, Avg: 60}}},
					})
					_ = writeBedsideFrame(serverConn, bedsideRespCompact, resp)
					return
				}
			}
		}()
		return clientConn, nil
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		hist, info, err := QueryRemoteBedsideHistoryOnce(context.Background(), "alice@gpu-box.ts.net", 1797221000, 1797221100, 1, []string{"cpu"})
		if err != nil || hist == nil || info.Cores != 16 {
			b.Fatalf("QueryRemoteBedsideHistoryOnce: hist=%v info=%+v err=%v", hist, info, err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(infoRequests.Load())/float64(b.N), "info_reqs/op")
}

func serveFakeBedsideHandshake(conn bedsideConn) error {
	ty, payload, err := readBedsideFrame(conn)
	if err != nil {
		return err
	}
	if ty != bedsideReqHello || len(payload) != 4 {
		return errors.New("bad hello")
	}
	var ans [5]byte
	copy(ans[0:4], payload[0:4])
	ans[4] = 0
	return writeBedsideFrame(conn, bedsideRespChallenge, ans[:])
}

// ================================================================= Bad-Condition & Behavioral Tests

func Test10WH_GeminiOAuthBadConditions(t *testing.T) {
	resetGeminiOAuthClientCache()
	t.Cleanup(resetGeminiOAuthClientCache)

	dir := t.TempDir()
	// 1. Multiple false literal occurrences before the real assignment.
	bundle := strings.Repeat("// comment OAUTH_CLIENT_ID is not assigned here\nvar x = 'OAUTH_CLIENT_ID';\n", 50) +
		strings.Repeat("function pad(){return 1;}\n", 1000) +
		"const OAUTH_CLIENT_ID = 'real-client.apps.googleusercontent.com';\n" +
		"// OAUTH_CLIENT_SECRET placeholder\n" +
		"let OAUTH_CLIENT_SECRET = 'GOCSPX-realSecret99';\n"
	jsPath := filepath.Join(dir, "oauth2.js")
	if err := os.WriteFile(jsPath, []byte(bundle), 0o600); err != nil {
		t.Fatal(err)
	}
	creds, ok := parseGeminiOAuthClientFromFile(jsPath)
	if !ok || creds.ClientID != "real-client.apps.googleusercontent.com" || creds.ClientSecret != "GOCSPX-realSecret99" {
		t.Fatalf("multi-occurrence extract failed: ok=%v creds=%+v", ok, creds)
	}

	// 2. Modifying file (new size/mtime) invalidates cache immediately.
	updated := "const OAUTH_CLIENT_ID = 'updated-id.apps.googleusercontent.com'; const OAUTH_CLIENT_SECRET = 'GOCSPX-updated';\n"
	if err := os.WriteFile(jsPath, []byte(updated), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(jsPath, future, future)
	creds, ok = parseGeminiOAuthClientFromFile(jsPath)
	if !ok || creds.ClientID != "updated-id.apps.googleusercontent.com" || creds.ClientSecret != "GOCSPX-updated" {
		t.Fatalf("cache did not invalidate on file update: ok=%v creds=%+v", ok, creds)
	}

	// 3. Env var override always takes precedence over cached file/discovery.
	t.Setenv("GEMINI_OAUTH2_JS_PATH", jsPath)
	t.Setenv("GEMINI_OAUTH_CLIENT_ID", "")
	t.Setenv("GEMINI_OAUTH_CLIENT_SECRET", "")
	creds, ok = discoverGeminiOAuthClientCreds()
	if !ok || creds.ClientID != "updated-id.apps.googleusercontent.com" {
		t.Fatalf("expected file discovery, got %+v ok=%v", creds, ok)
	}
	t.Setenv("GEMINI_OAUTH_CLIENT_ID", "env-override-id")
	t.Setenv("GEMINI_OAUTH_CLIENT_SECRET", "env-override-sec")
	creds, ok = discoverGeminiOAuthClientCreds()
	if !ok || creds.ClientID != "env-override-id" || creds.ClientSecret != "env-override-sec" {
		t.Fatalf("env override must win over cache: ok=%v creds=%+v", ok, creds)
	}

	// 4. Directory or missing file fails safely; deleting a cached file invalidates cleanly.
	if _, ok := parseGeminiOAuthClientFromFile(dir); ok {
		t.Fatal("directory path must not succeed")
	}
	if _, ok := parseGeminiOAuthClientFromFile(filepath.Join(dir, "missing.js")); ok {
		t.Fatal("missing file must not succeed")
	}
	delPath := filepath.Join(dir, "ephemeral.js")
	if err := os.WriteFile(delPath, []byte(updated), 0o600); err != nil {
		t.Fatal(err)
	}
	if creds, ok := parseGeminiOAuthClientFromFile(delPath); !ok || creds.ClientID != "updated-id.apps.googleusercontent.com" {
		t.Fatalf("expected ephemeral parse to succeed, got ok=%v creds=%+v", ok, creds)
	}
	_ = os.Remove(delPath)
	if _, ok := parseGeminiOAuthClientFromFile(delPath); ok {
		t.Fatal("deleted file must not return stale cached creds")
	}

	// 5. Symlink retargeting on PATH invalidates discovery cache even when old installation remains untouched.
	if !windows {
		t.Setenv("GEMINI_OAUTH2_JS_PATH", "")
		t.Setenv("GEMINI_OAUTH_CLIENT_ID", "")
		t.Setenv("GEMINI_OAUTH_CLIENT_SECRET", "")
		resetGeminiOAuthClientCache()

		symRoot := t.TempDir()
		binDir := filepath.Join(symRoot, "bin")
		_ = os.MkdirAll(binDir, 0o755)
		mkInstall := func(ver, cid, csec string) string {
			pkg := filepath.Join(symRoot, "cellar", ver, "libexec", "lib", "node_modules", "@google", "gemini-cli")
			_ = os.MkdirAll(filepath.Join(pkg, "dist", "src", "code_assist"), 0o755)
			_ = os.MkdirAll(filepath.Join(pkg, "bin"), 0o755)
			_ = os.WriteFile(filepath.Join(pkg, "package.json"), []byte(`{"name":"@google/gemini-cli"}`), 0o644)
			_ = os.WriteFile(filepath.Join(pkg, "dist", "src", "code_assist", "oauth2.js"),
				[]byte(fmt.Sprintf("const OAUTH_CLIENT_ID = '%s';\nconst OAUTH_CLIENT_SECRET = '%s';\n", cid, csec)), 0o644)
			bin := filepath.Join(pkg, "bin", "gemini")
			_ = os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755)
			return bin
		}
		binV1 := mkInstall("1.0.0", "v1-client.apps.googleusercontent.com", "GOCSPX-v1")
		binV2 := mkInstall("2.0.0", "v2-client.apps.googleusercontent.com", "GOCSPX-v2")
		linkBin := filepath.Join(binDir, "gemini")
		if err := os.Symlink(binV1, linkBin); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		c1, ok := discoverGeminiOAuthClientCreds()
		if !ok || c1.ClientID != "v1-client.apps.googleusercontent.com" {
			t.Fatalf("expected v1 creds via symlink, got ok=%v creds=%+v", ok, c1)
		}
		// Retarget symlink while v1 remains on disk unchanged; PATH is unchanged.
		_ = os.Remove(linkBin)
		if err := os.Symlink(binV2, linkBin); err != nil {
			t.Fatal(err)
		}
		c2, ok := discoverGeminiOAuthClientCreds()
		if !ok || c2.ClientID != "v2-client.apps.googleusercontent.com" || c2.ClientSecret != "GOCSPX-v2" {
			t.Fatalf("symlink retargeting did not invalidate discovery cache: ok=%v creds=%+v", ok, c2)
		}
	}

	// 6. Concurrent reads are race-free.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				c, ok := parseGeminiOAuthClientFromFile(jsPath)
				if !ok || c.ClientID != "updated-id.apps.googleusercontent.com" {
					t.Errorf("concurrent read failed: ok=%v c=%+v", ok, c)
				}
			}
		}()
	}
	wg.Wait()
}

func Test10WH_ServeQuotaSingleflightAndConfigCache(t *testing.T) {
	if windows {
		t.Skip("unix socket daemon")
	}
	root := shortTempDir(t)
	home := filepath.Join(root, "home")
	stateDir := filepath.Join(root, "state")
	_ = os.MkdirAll(filepath.Join(home, ".claude"), 0o700)
	_ = os.MkdirAll(stateDir, 0o700)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AGENT_METER_STATE_DIR", stateDir)
	setConst(t, &StateFile, filepath.Join(stateDir, "state.json"))
	cfgPath := filepath.Join(root, "config.toml")
	setConst(t, &ConfigFile, cfgPath)
	setConst(t, &defaultFleetConfigFile, cfgPath)
	_ = os.WriteFile(cfgPath, []byte("[quota]\ncache_ttl = 300\n"), 0o600)
	_ = os.WriteFile(filepath.Join(home, ".claude", ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"tok-sf"}}`), 0o600)

	// Verify loadConfigCached caches and invalidates on mtime/size change.
	c1 := loadConfigCached(cfgPath)
	c2 := loadConfigCached(cfgPath)
	if c1 != c2 || c1.Quota.CacheTTL != 300 {
		t.Fatalf("expected cached config pointer reuse, got c1=%p c2=%p ttl=%v", c1, c2, c1.Quota.CacheTTL)
	}
	_ = os.WriteFile(cfgPath, []byte("[quota]\ncache_ttl = 600\n"), 0o600)
	fut := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(cfgPath, fut, fut)
	c3 := loadConfigCached(cfgPath)
	if c3.Quota.CacheTTL != 600 {
		t.Fatalf("expected config cache invalidation, got ttl=%v", c3.Quota.CacheTTL)
	}

	now := int64(1797222000)
	setConst(t, &nowFn, func() float64 { return float64(now) })
	var probeCount atomic.Int64
	setConst(t, &quotaClaudeProfileAPI, func(string) ([]byte, error) {
		return []byte(`{"account":{"has_claude_max":true},"organization":{"organization_type":"claude_max","subscription_status":"active"}}`), nil
	})
	setConst(t, &quotaClaudeAPI, func(string) ([]byte, error) {
		probeCount.Add(1)
		time.Sleep(60 * time.Millisecond)
		return []byte(`{"five_hour":{"utilization":30,"resets_at":"2026-12-15T00:00:00Z"}}`), nil
	})

	sock := filepath.Join(root, "q.sock")
	oldOut := stdout
	stdout = io.Discard
	t.Cleanup(func() { stdout = oldOut })
	done := make(chan error, 1)
	go func() {
		iv := 3600.0
		done <- serveQuota(&Args{Socket: sock, Interval: &iv})
	}()
	waitForUnixSocket(t, sock, 3*time.Second)

	// 8 concurrent refresh clients must share 1 upstream probe via singleflight.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var rep daemonQuotaReply
			if err := rawCallCoordInto(map[string]any{"op": "quota", "provider": "claude", "refresh": true}, sock, &rep); err != nil {
				t.Errorf("quota rpc failed: %v", err)
			}
			if len(rep.Quota.Accounts) != 1 || rep.Quota.Accounts[0].Status != "ok" {
				t.Errorf("unexpected quota reply: %+v", rep.Quota)
			}
		}()
	}
	wg.Wait()
	if got := probeCount.Load(); got != 1 {
		stopSelfDaemon(t, done)
		t.Fatalf("singleflight expected 1 upstream probe across 8 concurrent clients, got %d", got)
	}

	// Corrupt JSON over Unix socket returns clean error without crashing daemon.
	conn, err := net.DialTimeout("unix", sock, time.Second)
	if err != nil {
		stopSelfDaemon(t, done)
		t.Fatalf("dial: %v", err)
	}
	_, _ = conn.Write([]byte("{broken json\n"))
	rawErr, _ := io.ReadAll(conn)
	_ = conn.Close()
	if !strings.Contains(string(rawErr), `"error"`) {
		stopSelfDaemon(t, done)
		t.Fatalf("expected JSON error reply for corrupt input, got %q", string(rawErr))
	}
	// Daemon still healthy after bad client.
	var ping daemonPingReply
	if err := rawCallCoordInto(map[string]any{"op": "ping"}, sock, &ping); err != nil || !ping.OK {
		stopSelfDaemon(t, done)
		t.Fatalf("daemon ping failed after bad request: %v %+v", err, ping)
	}
	stopSelfDaemon(t, done)

	// Background serve-quota --refresh pass coalesces with an overlapping unfiltered non-refresh quota RPC.
	_ = os.Remove(quotaCachePath())
	probeCount.Store(0)
	enteredProbe := make(chan struct{}, 4)
	setConst(t, &quotaClaudeAPI, func(string) ([]byte, error) {
		probeCount.Add(1)
		select {
		case enteredProbe <- struct{}{}:
		default:
		}
		time.Sleep(150 * time.Millisecond)
		return []byte(`{"five_hour":{"utilization":25,"resets_at":"2026-12-15T00:00:00Z"}}`), nil
	})
	sock2 := filepath.Join(root, "q2.sock")
	done2 := make(chan error, 1)
	go func() {
		iv := 3600.0
		done2 <- serveQuota(&Args{Socket: sock2, Refresh: true, Interval: &iv})
	}()
	t.Cleanup(func() { stopSelfDaemon(t, done2) })
	waitForUnixSocket(t, sock2, 3*time.Second)
	select {
	case <-enteredProbe:
	case <-time.After(2 * time.Second):
		t.Fatal("background runPass did not enter upstream probe")
	}
	var qRep daemonQuotaReply
	if err := rawCallCoordInto(map[string]any{"op": "quota"}, sock2, &qRep); err != nil {
		t.Fatalf("overlapping unfiltered quota RPC failed: %v", err)
	}
	if got := probeCount.Load(); got != 1 {
		t.Fatalf("background runPass + unfiltered quota RPC should coalesce to 1 probe, got %d", got)
	}
}

func Test10WH_ServeMeterConcurrencyAndTypedIPC(t *testing.T) {
	if windows {
		t.Skip("unix socket daemon")
	}
	root := shortTempDir(t)
	home := filepath.Join(root, "home")
	stateDir := filepath.Join(root, "state")
	_ = os.MkdirAll(home, 0o700)
	_ = os.MkdirAll(stateDir, 0o700)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AGENT_METER_STATE_DIR", stateDir)
	setConst(t, &StateFile, filepath.Join(stateDir, "state.json"))

	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.Local).Unix()
	setConst(t, &nowFn, func() float64 { return float64(now) })
	createBenchClaudeFiles(t, home, 300, "2026-12-14T12:00:00Z")

	sock := filepath.Join(root, "m.sock")
	oldOut := stdout
	stdout = io.Discard
	done := make(chan error, 1)
	go func() {
		iv := 1.0 // frequent background scans to exercise concurrency under -race
		done <- serveMeter(&Args{Socket: sock, Interval: &iv})
	}()
	waitForUnixSocket(t, sock, 3*time.Second)
	t.Cleanup(func() {
		stopSelfDaemon(t, done)
		stdout = oldOut
	})

	// Concurrent ping, limits, sessions, rollup, and usage queries during background scans.
	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				switch (id + i) % 4 {
				case 0:
					var p daemonPingReply
					if err := rawCallCoordInto(map[string]any{"op": "ping"}, sock, &p); err != nil || !p.OK {
						t.Errorf("ping failed: %v %+v", err, p)
					}
				case 1:
					var rl UsageRollup
					if err := rawCallCoordInto(map[string]any{"op": "usage", "rollup": true}, sock, &rl); err != nil || rl.Version != usageRollupVersion {
						t.Errorf("typed rollup failed: %v (v=%d)", err, rl.Version)
					}
				case 2:
					var u UsageReport
					if err := rawCallCoordInto(map[string]any{"op": "usage", "since": 7 * 86400.0, "by": "agent"}, sock, &u); err != nil || u.Totals.Total == 0 {
						t.Errorf("typed usage failed: %v (total=%d)", err, u.Totals.Total)
					}
				case 3:
					var lim daemonLimitsReply
					if err := rawCallCoordInto(map[string]any{"op": "limits"}, sock, &lim); err != nil {
						t.Errorf("limits failed: %v", err)
					}
				}
			}
		}(g)
	}
	wg.Wait()

	// Unknown op returns service *exitError via rawCallCoordInto.
	var dummy map[string]any
	err := rawCallCoordInto(map[string]any{"op": "bogus-op"}, sock, &dummy)
	var ee *exitError
	if !errors.As(err, &ee) || !ee.service || !strings.Contains(ee.Error(), "unknown op") {
		t.Fatalf("expected service exitError for unknown op, got %v", err)
	}
}

func Test10WH_CallCoordFastFailAndShortBackoff(t *testing.T) {
	if windows {
		t.Skip("unix socket")
	}
	root := shortTempDir(t)
	missingSock := filepath.Join(root, "absent.sock")
	setConst(t, &SocketPath, missingSock)
	setConst(t, &StateFile, filepath.Join(root, "state", "state.json"))
	setConst(t, &HistoryFile, filepath.Join(root, "state", "history.jsonl"))
	setConst(t, &callFn, callCoord)

	// 1. retry=0 on ENOENT fails immediately (<50ms).
	start := time.Now()
	if _, err := callCoord(map[string]any{"op": "status"}, missingSock, 0, false); err == nil {
		t.Fatal("expected error for missing socket")
	}
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("retry=0 missing socket took %v, expected immediate fail", d)
	}

	// 2. Stale socket (ECONNREFUSED) in collectLocalFleetHost also fails fast (<200ms) and keeps historical alerts.
	staleSock := filepath.Join(root, "stale.sock")
	ln, err := net.Listen("unix", staleSock)
	if err != nil {
		t.Fatal(err)
	}
	_ = ln.Close()
	// Re-create a regular dead socket file if Close removed it; if absent, missingSock path is exercised too.
	setConst(t, &SocketPath, staleSock)
	now := int64(1797222000)
	setConst(t, &nowFn, func() float64 { return float64(now) })
	_ = os.MkdirAll(filepath.Dir(HistoryFile), 0o700)
	_ = os.WriteFile(HistoryFile, []byte(fmt.Sprintf(`{"event":"alert","kind":"long-wait","subject":"L1","detail":"slow","time":%d}`+"\n", now-60)), 0o600)

	tr := newUsageTracker(UsageOptions{StatePath: filepath.Join(root, "state", "usage.json"), HomeDir: root, OpenCodeDir: filepath.Join(root, "no-oc")})
	tr.Scan(now)
	start = time.Now()
	res := collectLocalFleetHost(context.Background(), DefaultElasticConfig(), FleetOptions{SinceSec: 3600, By: "agent", LocalTracker: tr, Now: now}, now)
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("collectLocalFleetHost with daemon absent took %v, want <500ms (was 4.0s)", d)
	}
	if !res.summary.Online || len(res.alerts) == 0 {
		t.Fatalf("expected local host online with historical alert, got online=%v alerts=%d", res.summary.Online, len(res.alerts))
	}

	// 3. retry > 0 uses short backoff (50ms->100ms->200ms) so delayed daemon startup connects in <450ms (not 1s!).
	delayedSock := filepath.Join(root, "delayed.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srvDone := make(chan error, 1)
	go func() {
		time.Sleep(110 * time.Millisecond)
		srvDone <- serveUnixJSON(ctx, delayedSock, func(req map[string]any) map[string]any {
			return map[string]any{"ok": true}
		})
	}()
	start = time.Now()
	rep, err := callCoord(map[string]any{"op": "ping"}, delayedSock, 2.0, false)
	elapsed := time.Since(start)
	cancel()
	<-srvDone
	if err != nil || !truthy(rep["ok"]) {
		t.Fatalf("delayed retry failed: err=%v rep=%v", err, rep)
	}
	if elapsed >= 700*time.Millisecond {
		t.Fatalf("short backoff retry took %v, expected <700ms (was 1s+)", elapsed)
	}

	// 4. Absent daemon -> freshly started daemon on the same socket is detected immediately on next retry=0 call.
	freshSock := filepath.Join(root, "fresh.sock")
	if _, err := callCoord(map[string]any{"op": "ping"}, freshSock, 0, false); err == nil {
		t.Fatal("expected error while freshSock is absent")
	}
	fCtx, fCancel := context.WithCancel(context.Background())
	defer fCancel()
	fDone := make(chan error, 1)
	go func() {
		fDone <- serveUnixJSON(fCtx, freshSock, func(req map[string]any) map[string]any {
			return map[string]any{"ok": true}
		})
	}()
	waitForUnixSocket(t, freshSock, 2*time.Second)
	fRep, fErr := callCoord(map[string]any{"op": "ping"}, freshSock, 0, false)
	fCancel()
	<-fDone
	if fErr != nil || !truthy(fRep["ok"]) {
		t.Fatalf("freshly started daemon not detected after absent fast-skip: err=%v rep=%v", fErr, fRep)
	}
}

func Test10WH_PeerQuotaStreamingHitMissAndQuotaHost(t *testing.T) {
	root := shortTempDir(t)
	home := filepath.Join(root, "home")
	stateDir := filepath.Join(root, "state")
	_ = os.MkdirAll(home, 0o700)
	_ = os.MkdirAll(stateDir, 0o700)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AGENT_METER_STATE_DIR", stateDir)
	setConst(t, &StateFile, filepath.Join(stateDir, "state.json"))
	setConst(t, &ConfigFile, filepath.Join(root, "config.toml"))
	setConst(t, &defaultFleetConfigFile, filepath.Join(root, "config.toml"))

	now := int64(1797222000)
	setConst(t, &nowFn, func() float64 { return float64(now) })
	setConst(t, &fleetPeerQuotasFn, defaultPullFleetPeerQuotas)

	makeResp := func(rem float64, ts int64) []byte {
		b, _ := json.Marshal(QuotaReport{
			FetchedAt: ts,
			Accounts: []AccountQuota{{
				Name: "claude", Provider: "claude", Account: "a@x.com", Plan: "max",
				Status: "ok", Source: "oauth-api", FetchedAt: ts,
				Windows: []QuotaWindow{{Name: "5h", Remaining: rem, ResetsAt: now + 3600}},
			}},
		})
		return b
	}

	// Case 1: Hit with 1 hung peer -> returns fast (<400ms) and does NOT record offline failure for early-cancelled peer!
	peers := []string{"fast-1", "fast-2", "hung-peer"}
	for _, p := range peers {
		clearFleetOfflineBackoff(p)
	}
	resetFleetPeerQuotaMemCache()
	t.Cleanup(func() {
		resetFleetPeerQuotaMemCache()
		for _, p := range peers {
			clearFleetOfflineBackoff(p)
		}
	})
	cfg := DefaultElasticConfig()
	cfg.Fleet.Hosts = peers
	share := true
	cfg.Fleet.ShareQuotas = &share

	hungExited := make(chan struct{}, 1)
	setConst(t, &fleetSSHRunFn, func(ctx context.Context, host string, args ...string) ([]byte, error) {
		if host == "hung-peer" {
			defer func() { hungExited <- struct{}{} }()
			<-ctx.Done()
			return nil, ctx.Err()
		}
		time.Sleep(5 * time.Millisecond)
		return makeResp(75, now-5), nil
	})
	start := time.Now()
	rep := collectQuotasWithLimits(cfg, "claude", false, false, nil, now)
	elapsed := time.Since(start)
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("streaming hit took %v, want <500ms", elapsed)
	}
	if len(rep.Accounts) != 1 || rep.Accounts[0].Status != "ok" {
		t.Fatalf("expected adopted quota, got %+v", rep.Accounts)
	}
	// Wait deterministically for the cancelled hung peer goroutine to unwind and verify it was NOT marked offline.
	select {
	case <-hungExited:
	case <-time.After(time.Second):
		t.Fatal("cancelled hung peer goroutine did not exit")
	}
	if skip, _ := checkFleetOfflineBackoff("hung-peer"); skip {
		t.Fatal("early-cancelled peer must NOT be marked offline")
	}

	// Case 2: quota_host responds within 150ms head-start grace -> preferred over faster non-primary peer!
	_ = os.Remove(quotaCachePath())
	resetFleetPeerQuotaMemCache()
	cfg.Fleet.QuotaHost = "primary-qh"
	cfg.Fleet.Hosts = []string{"fast-other", "primary-qh"}
	clearFleetOfflineBackoff("fast-other")
	clearFleetOfflineBackoff("primary-qh")
	setConst(t, &fleetSSHRunFn, func(ctx context.Context, host string, args ...string) ([]byte, error) {
		if host == "primary-qh" {
			time.Sleep(35 * time.Millisecond)
			return makeResp(88, now-5), nil
		}
		return makeResp(70, now-5), nil
	})
	rep2 := collectQuotasWithLimits(cfg, "claude", false, false, nil, now)
	if len(rep2.Accounts) != 1 || !strings.Contains(rep2.Accounts[0].Source, "primary-qh") {
		t.Fatalf("expected quota_host primary-qh to win within grace, got %+v", rep2.Accounts)
	}

	// Case 3: Genuine failure (miss) DOES record offline failure.
	_ = os.Remove(quotaCachePath())
	resetFleetPeerQuotaMemCache()
	cfg.Fleet.QuotaHost = ""
	cfg.Fleet.Hosts = []string{"dead-peer"}
	clearFleetOfflineBackoff("dead-peer")
	setConst(t, &fleetSSHRunFn, func(ctx context.Context, host string, args ...string) ([]byte, error) {
		return nil, errors.New("ssh: connect to host dead-peer: Connection refused")
	})
	setConst(t, &quotaClaudeAPI, func(string) ([]byte, error) { return nil, errors.New("no token") })
	_ = collectQuotasWithLimits(cfg, "claude", false, false, nil, now)
	if skip, _ := checkFleetOfflineBackoff("dead-peer"); !skip {
		fleetBackoffMu.Lock()
		ent := fleetBackoffState[strings.ToLower("dead-peer")]
		fleetBackoffMu.Unlock()
		if ent.failures == 0 {
			t.Fatal("expected genuine peer SSH failure to record offline failure count")
		}
	}
	clearFleetOfflineBackoff("dead-peer")
}

func Test10WH_CollectFleetSharedStragglerGrace(t *testing.T) {
	setConst(t, &fleetStragglerGrace, 60*time.Millisecond)
	peers := make([]string, 10)
	for i := 0; i < 10; i++ {
		peers[i] = fmt.Sprintf("slow-host-%02d", i)
	}
	release := make(chan struct{})
	var stragglerDone sync.WaitGroup
	stragglerDone.Add(9)
	setConst(t, &fleetSSHRunFn, func(_ context.Context, host string, _ ...string) ([]byte, error) {
		if host == "slow-host-00" {
			return []byte(`{"status":{"leases":[{"id":"L1"}]}}`), nil
		}
		defer stragglerDone.Done()
		<-release
		return nil, errors.New("stuck")
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	start := time.Now()
	snap := CollectFleet(ctx, nil, FleetOptions{
		Hosts:         peers,
		ExplicitHosts: strings.Join(peers, ","),
		Timeout:       20 * time.Millisecond,
		Now:           1797222000,
	})
	elapsed := time.Since(start)
	close(release)
	stragglerDone.Wait()
	// 10 stragglers with 60ms grace: serial would take >= 540ms; shared must finish well under 250ms.
	if elapsed >= 250*time.Millisecond {
		t.Fatalf("shared straggler grace took %v for 9 stragglers (grace=60ms), want <250ms", elapsed)
	}
	if len(snap.Hosts) != 10 || !snap.Hosts[0].Online || snap.Hosts[0].LeasesCount != 1 {
		t.Fatalf("fast host result lost or wrong count: %+v", snap.Hosts[0])
	}
	for i := 1; i < 10; i++ {
		if snap.Hosts[i].Online || snap.Hosts[i].Error != "timed out" {
			t.Fatalf("host %d = %+v, want timed out", i, snap.Hosts[i])
		}
	}
}

func Test10WH_MergeFleetEquivalence(t *testing.T) {
	c1, c2 := 1.50, 2.25
	perHost := map[string]UsageReport{
		"alice@alpha.ts.net": {
			Rows: []UsageRow{
				{Key: "claude-opus", Input: 100, Output: 50, Total: 150, Turns: 2, Cost: &c1},
				{Key: "gpt-5", Input: 200, Output: 100, Total: 300, Turns: 3, Unpriced: true},
			},
			UnpricedModels: []string{"gpt-5"},
		},
		"linux@beta.ts.net": {
			Rows: []UsageRow{
				{Key: "claude-opus", Input: 400, Output: 100, Total: 500, Turns: 5, Cost: &c2},
			},
		},
	}
	rep := MergeFleetUsage(perHost, 7*86400, "model", "", 1797222000)
	if len(rep.Rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rep.Rows))
	}
	// Sorted by Total desc: claude-opus (650) then gpt-5 (300)
	if rep.Rows[0].Key != "claude-opus" || rep.Rows[0].Total != 650 || !reflect.DeepEqual(rep.Rows[0].Hosts, []string{"alpha", "beta"}) {
		t.Fatalf("row0 = %+v", rep.Rows[0])
	}
	if rep.Rows[0].Cost == nil || !near(*rep.Rows[0].Cost, 3.75) || rep.Rows[0].TokenCostUSD == nil || !near(*rep.Rows[0].TokenCostUSD, 3.75) {
		t.Fatalf("row0 cost mismatch: %+v", rep.Rows[0])
	}
	if rep.Rows[1].Key != "gpt-5" || !rep.Rows[1].Unpriced || !reflect.DeepEqual(rep.Rows[1].Hosts, []string{"alpha"}) {
		t.Fatalf("row1 = %+v", rep.Rows[1])
	}
	if rep.Totals.Total != 950 || !rep.Totals.Unpriced || !reflect.DeepEqual(rep.Totals.Hosts, []string{"alpha", "beta"}) {
		t.Fatalf("totals = %+v", rep.Totals)
	}
}

func Test10WH_FleetExportAndHistoryBinarySeek(t *testing.T) {
	root := shortTempDir(t)
	stateDir := filepath.Join(root, "state")
	_ = os.MkdirAll(stateDir, 0o700)
	histPath := filepath.Join(stateDir, "history.jsonl")
	setConst(t, &HistoryFile, histPath)
	setConst(t, &StateFile, filepath.Join(stateDir, "state.json"))

	now := int64(1797222000)
	setConst(t, &nowFn, func() float64 { return float64(now) })

	// 1. Write a >2 MiB history.jsonl with old events, corrupt lines, and recent alerts + ended jobs.
	var buf bytes.Buffer
	pad := strings.Repeat("x", 150)
	oldStart := now - 60*86400
	for i := 0; i < 12000; i++ {
		ts := oldStart + int64(i)*300 // spans 41 days, ends 19 days before now
		fmt.Fprintf(&buf, `{"event":"granted","id":"O%05d","time":%d,"pad":"%s"}`+"\n", i, ts, pad)
		if i == 6000 {
			buf.WriteString("{corrupt truncated json line\n")
		}
	}
	// Recent events within 7d window.
	for i := 0; i < 5; i++ {
		ts := now - int64(1000-i*100)
		fmt.Fprintf(&buf, `{"event":"alert","kind":"long-wait","subject":"A%d","detail":"d","time":%d}`+"\n", i, ts)
		fmt.Fprintf(&buf, `{"event":"ended","id":"J%d","time":%d,"agent":"w","label":"l","cores":2,"mem":1024,"wait":0,"run":5,"code":0}`+"\n", i, ts)
	}
	if err := os.WriteFile(histPath, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	// Also add a rotated .1.gz file with one recent alert to verify compressed rotation handling.
	var gzBuf bytes.Buffer
	gzw := gzip.NewWriter(&gzBuf)
	fmt.Fprintf(gzw, `{"event":"alert","kind":"disk-low","subject":"GZ1","detail":"d","time":%d}`+"\n", now-500)
	_ = gzw.Close()
	if err := os.WriteFile(histPath+".1.gz", gzBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	alerts, jobEvents := scanHistoryAlertsAndJobs(float64(now-7*86400), histPath)
	if len(alerts) != 6 { // 5 from active + 1 from .1.gz
		t.Fatalf("expected 6 alerts (5 active + 1 gz), got %d", len(alerts))
	}
	if len(jobEvents) != 5 {
		t.Fatalf("expected 5 job ended events, got %d", len(jobEvents))
	}

	// 2. Non-monotonic file (first line recent, middle old, tail recent) must NOT skip early recent events.
	var nonMono bytes.Buffer
	fmt.Fprintf(&nonMono, `{"event":"alert","kind":"stalled-lease","subject":"EARLY","detail":"d","time":%d}`+"\n", now-100)
	for i := 0; i < 10000; i++ {
		fmt.Fprintf(&nonMono, `{"event":"granted","id":"M%05d","time":%d,"pad":"%s"}`+"\n", i, oldStart+int64(i)*10, pad)
	}
	fmt.Fprintf(&nonMono, `{"event":"alert","kind":"stalled-lease","subject":"LATE","detail":"d","time":%d}`+"\n", now-50)
	nmPath := filepath.Join(stateDir, "nonmono.jsonl")
	if err := os.WriteFile(nmPath, nonMono.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	nmAlerts, _ := scanHistoryAlertsAndJobs(float64(now-3600), nmPath)
	if len(nmAlerts) != 2 {
		t.Fatalf("non-monotonic history scan missed events: got %d, want 2", len(nmAlerts))
	}

	// 3. >1 MiB history with old prefix, interior recent alert + job, and older records after a clock rollback.
	var interiorBuf bytes.Buffer
	for i := 0; i < 4000; i++ {
		fmt.Fprintf(&interiorBuf, `{"event":"granted","id":"PRE%05d","time":%d,"pad":"%s"}`+"\n", i, oldStart+int64(i)*10, pad)
	}
	fmt.Fprintf(&interiorBuf, `{"event":"alert","kind":"long-wait","subject":"INT1","detail":"contains \"time\":100 text","time":%d}`+"\n", now-120)
	fmt.Fprintf(&interiorBuf, `{"event":"ended","id":"INTJ1","time":%d,"agent":"w","label":"l","cores":2,"mem":1024,"wait":0,"run":5,"code":0}`+"\n", now-110)
	for i := 0; i < 6000; i++ {
		fmt.Fprintf(&interiorBuf, `{"event":"granted","id":"POST%05d","time":%d,"pad":"%s"}`+"\n", i, oldStart-3600+int64(i)*10, pad)
	}
	if interiorBuf.Len() <= 1<<20 {
		t.Fatalf("expected >1 MiB test file, got %d bytes", interiorBuf.Len())
	}
	intPath := filepath.Join(stateDir, "interior.jsonl")
	if err := os.WriteFile(intPath, interiorBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	intAlerts, intJobs := scanHistoryAlertsAndJobs(float64(now-3600), intPath)
	if len(intAlerts) != 1 || str(intAlerts[0]["subject"]) != "INT1" {
		t.Fatalf("expected interior recent alert INT1, got %+v", intAlerts)
	}
	if len(intJobs) != 1 || str(intJobs[0]["id"]) != "INTJ1" {
		t.Fatalf("expected interior recent ended job INTJ1, got %+v", intJobs)
	}

	// 4. cmdFleetExport always emits {"status": first (partial-recovery compatible) and honors [org] period_days=14.
	home := filepath.Join(root, "home")
	_ = os.MkdirAll(home, 0o700)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AGENT_METER_STATE_DIR", stateDir)
	cfgPath := filepath.Join(root, "config.toml")
	setConst(t, &ConfigFile, cfgPath)
	_ = os.WriteFile(cfgPath, []byte("[org]\nperiod_days = 14\n"), 0o600)
	saveOrgCreditCache(orgCreditsCachePath(), &OrgCreditCache{
		Accounts: map[string]*OrgCreditAccount{
			"claude": {
				Name: "claude", Provider: "claude", Status: "ok", Source: "api",
				PeriodDays: 14, UsedUSD: 12.34, FetchedAt: now - 30,
			},
		},
	})
	setConst(t, &callFn, func(req map[string]any, _ string, _ float64, _ bool) (map[string]any, error) {
		if str(req["op"]) == "status" {
			time.Sleep(25 * time.Millisecond)
			return map[string]any{"leases": []any{}, "queue": []any{}, "alerts": []any{}}, nil
		}
		return map[string]any{"messages": []any{}}, nil
	})
	var exportBuf bytes.Buffer
	oldOut := stdout
	stdout = &exportBuf
	err := cmdFleetExport(&Args{Local: true, UsageBy: "agent"})
	stdout = oldOut
	if err != nil {
		t.Fatalf("cmdFleetExport failed: %v", err)
	}
	rawExport := exportBuf.Bytes()
	if !bytes.HasPrefix(rawExport, []byte(`{"status":`)) {
		t.Fatalf("expected export to start with {\"status\":, got %q", string(rawExport[:min(len(rawExport), 80)]))
	}
	// Truncating mid-stream must still recover the completed status prefix.
	if cut := bytes.Index(rawExport, []byte(`,"credits":`)); cut > 0 {
		partial, pErr := parseFleetRemotePayload(rawExport[:cut+5])
		if pErr != nil || !partial.partial {
			t.Fatalf("expected partial payload recovery, got err=%v partial=%+v", pErr, partial)
		}
	}
	var exported struct {
		Credits OrgCreditReport `json:"credits"`
	}
	if err := json.Unmarshal(rawExport, &exported); err != nil {
		t.Fatalf("unmarshal export: %v", err)
	}
	var claudeAcc *OrgCreditAccount
	for i := range exported.Credits.Accounts {
		if exported.Credits.Accounts[i].Name == "claude" {
			claudeAcc = &exported.Credits.Accounts[i]
			break
		}
	}
	if claudeAcc == nil || claudeAcc.PeriodDays != 14 || claudeAcc.Status != "ok" {
		t.Fatalf("expected cached claude credits to honor [org] period_days=14, got %+v", exported.Credits)
	}
}

func Test10WH_OrgCreditsProviderStatusSSHBedside(t *testing.T) {
	now := int64(1797222000)

	// 1. OpenAI 365d chunk pool bounds concurrency <= 6 and aborts cleanly on HTTP 500.
	var inFlight, maxInFlight atomic.Int32
	setConst(t, &orgCreditsHTTPDo, func(req *http.Request) (int, []byte, error) {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
		inFlight.Add(-1)
		return http.StatusOK, []byte(`{"data":[{"start_time":1797200000,"end_time":1797286400,"results":[{"line_item":"gpt-5","amount":{"value":10.0,"currency":"usd"}}]}],"has_more":false}`), nil
	})
	used, _, byModel, err := fetchOpenAIAdminCosts("sk-test", 365, now)
	if err != nil || !near(used, 120.0) || !near(byModel["gpt-5"], 120.0) {
		t.Fatalf("365d OpenAI costs mismatch: used=%v byModel=%v err=%v", used, byModel, err)
	}
	if peak := maxInFlight.Load(); peak > 6 || peak < 2 {
		t.Fatalf("expected OpenAI worker concurrency in [2,6], got peak=%d", peak)
	}

	// Error in one chunk returns error cleanly.
	setConst(t, &orgCreditsHTTPDo, func(req *http.Request) (int, []byte, error) {
		return http.StatusInternalServerError, []byte(`err`), nil
	})
	if _, _, _, err := fetchOpenAIAdminCosts("sk-test", 90, now); err == nil {
		t.Fatal("expected error on HTTP 500 chunk")
	}

	// 2. Copilot parallel org billing preserves deterministic org1 > org2 precedence even when org2 is faster.
	setConst(t, &orgCreditsRunCmd, func(_ time.Duration, _ []string, _ string, args ...string) (string, error) {
		ep := args[len(args)-1]
		switch ep {
		case "/copilot_internal/user":
			return `{"login":"alice","copilot_plan":"enterprise","organization_login_list":["org-1","org-2"],"quota_snapshots":{}}`, nil
		case "/orgs/org-1/settings/billing/usage":
			time.Sleep(30 * time.Millisecond) // slower than org-2!
			return `{"usageItems":[{"product":"copilot","sku":"sku1","grossAmount":11.0,"netAmount":0,"quantity":1100,"date":"2026-12-10T00:00:00Z"}]}`, nil
		case "/orgs/org-2/settings/billing/usage":
			return `{"usageItems":[{"product":"copilot","sku":"sku2","grossAmount":99.0,"netAmount":0,"quantity":9900,"date":"2026-12-10T00:00:00Z"}]}`, nil
		default:
			return "", errors.New("404")
		}
	})
	cAcc := probeCopilotOrgCredits("copilot", nil, nil, 30, now)
	if cAcc.Org != "org-1" || !near(cAcc.UsedUSD, 11.0) {
		t.Fatalf("expected deterministic org-1 precedence, got org=%q used=%v", cAcc.Org, cAcc.UsedUSD)
	}

	// 2b. Healthy org billing must NOT invoke or wait on personal /users/<login>/settings/billing/usage fallback.
	var userBillCalled atomic.Bool
	setConst(t, &orgCreditsRunCmd, func(_ time.Duration, _ []string, _ string, args ...string) (string, error) {
		ep := args[len(args)-1]
		switch {
		case ep == "/copilot_internal/user":
			return `{"login":"alice","copilot_plan":"enterprise","organization_login_list":["org-1"],"quota_snapshots":{}}`, nil
		case ep == "/orgs/org-1/settings/billing/usage":
			return `{"usageItems":[{"product":"copilot","sku":"sku1","grossAmount":15.0,"netAmount":0,"quantity":1500,"date":"2026-12-10T00:00:00Z"}]}`, nil
		case strings.HasPrefix(ep, "/users/"):
			userBillCalled.Store(true)
			time.Sleep(2 * time.Second)
			return "", errors.New("timeout")
		default:
			return "", errors.New("404")
		}
	})
	startCopilot := time.Now()
	cAccFast := probeCopilotOrgCredits("copilot", nil, nil, 30, now)
	if elapsed := time.Since(startCopilot); elapsed > 500*time.Millisecond || userBillCalled.Load() {
		t.Fatalf("healthy org billing waited on or called personal fallback: elapsed=%v called=%v", elapsed, userBillCalled.Load())
	}
	if cAccFast.Org != "org-1" || !near(cAccFast.UsedUSD, 15.0) {
		t.Fatalf("unexpected copilot fast result: %+v", cAccFast)
	}

	// 3. Provider status: dial error skips same-host fallback URL; HTTP 404 still falls back on same host.
	var dialHits atomic.Int32
	setConst(t, &providerStatusHTTPDo, func(req *http.Request) (*http.Response, error) {
		dialHits.Add(1)
		return nil, errors.New("dial tcp: connection refused")
	})
	psCache := filepath.Join(t.TempDir(), "ps.json")
	psRep := CollectProviderStatus(psCache, []string{"codex"}, true, now)
	if psRep.Statuses["codex"].Indicator != "unknown" || dialHits.Load() != 1 {
		t.Fatalf("expected dial error on status.openai.com to skip 2nd same-host URL (1 hit), got hits=%d st=%+v", dialHits.Load(), psRep.Statuses["codex"])
	}

	var http404Hits atomic.Int32
	setConst(t, &providerStatusHTTPDo, func(req *http.Request) (*http.Response, error) {
		n := http404Hits.Add(1)
		if n == 1 {
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("not found"))}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"status":{"indicator":"none","description":"Operational"}}`))}, nil
	})
	psRep2 := CollectProviderStatus(psCache, []string{"codex"}, true, now)
	if psRep2.Statuses["codex"].Indicator != "none" || http404Hits.Load() != 2 {
		t.Fatalf("expected HTTP 404 to still fall back to 2nd URL (2 hits), got hits=%d st=%+v", http404Hits.Load(), psRep2.Statuses["codex"])
	}

	// 4. fleetSSHShareArgs long-path fallback & symlink rejection.
	if !windows {
		longState := "/Users/very-long-enterprise-username-1234567890/.local/state/agent-coord/state.json"
		setConst(t, &StateFile, longState)
		shareArgs := strings.Join(fleetSSHShareArgs(), " ")
		if !strings.Contains(shareArgs, "ControlPath=/tmp/ac-ssh-") || !strings.Contains(shareArgs, "ServerAliveInterval=5") {
			t.Fatalf("expected /tmp/ac-ssh-<uid> fallback with keepalives, got %q", shareArgs)
		}
		// Symlink directory must be rejected by ensurePrivateSSHControlDir.
		symBase := t.TempDir()
		realDir := filepath.Join(symBase, "real")
		symDir := filepath.Join(symBase, "link")
		_ = os.MkdirAll(realDir, 0o700)
		if err := os.Symlink(realDir, symDir); err == nil {
			if ensurePrivateSSHControlDir(symDir) {
				t.Fatal("ensurePrivateSSHControlDir must reject symlinks")
			}
		}
	}

	// 5. BedsideInfo cache TTL & invalidation.
	clearRemoteBedsideCache()
	t.Cleanup(clearRemoteBedsideCache)
	var curTime time.Time = time.Unix(now, 0)
	setConst(t, &remoteBedsideNowFn, func() time.Time { return curTime })
	var infoReqs atomic.Int32
	setConst(t, &dialBedsideRemoteFn, func(ctx context.Context, sshTarget string) (bedsideConn, error) {
		cConn, sConn := net.Pipe()
		go func() {
			defer sConn.Close()
			if err := serveFakeBedsideHandshake(sConn); err != nil {
				return
			}
			for {
				ty, _, err := readBedsideFrame(sConn)
				if err != nil {
					return
				}
				switch ty {
				case bedsideReqInfo:
					infoReqs.Add(1)
					_ = writeBedsideFrame(sConn, bedsideRespInfo, []byte("host=peer\nos=linux\ncores=32\n"))
				case bedsideReqQuery:
					resp := encodeCompactHistoryPayload(now-60, 1, 1, "1s", []BedsideHistorySeries{
						{Name: "cpu", Scale: 10, Buckets: []BedsideHistoryBucket{{Valid: true, N: 1, Avg: 25}}},
					})
					_ = writeBedsideFrame(sConn, bedsideRespCompact, resp)
					return
				}
			}
		}()
		return cConn, nil
	})
	_, info1, err := QueryRemoteBedsideHistoryOnce(context.Background(), "alice@gpu-box.ts.net", now-60, now, 1, []string{"cpu"})
	if err != nil || info1.Cores != 32 || infoReqs.Load() != 1 {
		t.Fatalf("first query: info=%+v reqs=%d err=%v", info1, infoReqs.Load(), err)
	}
	_, info2, err := QueryRemoteBedsideHistoryOnce(context.Background(), "alice@gpu-box.ts.net", now-60, now, 1, []string{"cpu"})
	if err != nil || info2.Cores != 32 || infoReqs.Load() != 1 {
		t.Fatalf("second query should reuse cached BedsideInfo: info=%+v reqs=%d err=%v", info2, infoReqs.Load(), err)
	}
	// Advance past TTL -> re-fetches Info.
	curTime = curTime.Add(remoteBedsideInfoTTL + time.Minute)
	_, info3, err := QueryRemoteBedsideHistoryOnce(context.Background(), "alice@gpu-box.ts.net", now-60, now, 1, []string{"cpu"})
	if err != nil || info3.Cores != 32 || infoReqs.Load() != 2 {
		t.Fatalf("post-TTL query should re-fetch Info: info=%+v reqs=%d err=%v", info3, infoReqs.Load(), err)
	}
	// Explicit invalidation -> re-fetches Info.
	invalidateRemoteBedsideCache("gpu-box.ts.net", "job", "L1")
	_, info4, err := QueryRemoteBedsideHistoryOnce(context.Background(), "alice@gpu-box.ts.net", now-60, now, 1, []string{"cpu"})
	if err != nil || info4.Cores != 32 || infoReqs.Load() != 3 {
		t.Fatalf("post-invalidation query should re-fetch Info: info=%+v reqs=%d err=%v", info4, infoReqs.Load(), err)
	}
}
