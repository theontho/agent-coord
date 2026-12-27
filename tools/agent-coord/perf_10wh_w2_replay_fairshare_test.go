package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// -- Helpers for Wave 2 benchmarks and bad-condition tests

func makeSyntheticReplayEvents(n int) []map[string]any {
	rng := rand.New(rand.NewSource(42))
	events := make([]map[string]any, 0, n)
	agents := []string{"alpha", "beta", "gamma", "delta", "epsilon", "zeta"}
	labels := []string{"build", "test", "lint", "bench", "compile", "pack"}
	projects := []string{"proj-a", "proj-b", "proj-c", "proj-d"}
	t := 1_700_000_000.0
	for i := range n {
		t += float64(5 + rng.Intn(40))
		run := float64(20 + rng.Intn(240))
		wait := float64(rng.Intn(30))
		cores := float64([]int{1, 2, 4, 8}[rng.Intn(4)])
		mem := float64([]int64{GiB, 2 * GiB, 4 * GiB}[rng.Intn(3)])
		agent := agents[i%len(agents)]
		label := labels[i%len(labels)]
		proj := projects[i%len(projects)]
		events = append(events, map[string]any{
			"event":      "ended",
			"id":         fmt.Sprintf("L%d", i+1),
			"agent":      agent,
			"label":      label,
			"project":    proj,
			"time":       t + wait + run,
			"wait":       wait,
			"run":        run,
			"cores":      cores,
			"cores_peak": cores * (0.5 + 0.5*rng.Float64()),
			"cpu_s":      cores * run * (0.5 + 0.5*rng.Float64()),
			"mem":        mem,
			"mem_peak":   mem * 0.6,
			"code":       0.0,
		})
	}
	return events
}

func makeRotatedHistory100k(tb testing.TB) string {
	tb.Helper()
	dir := tb.TempDir()
	path := filepath.Join(dir, "history.jsonl")
	now := float64(time.Now().Unix())

	// 5 rotated .zst files (19,600 events each = 98,000 events), mtimes 20d..3d ago.
	agesDays := []float64{20, 15, 10, 5, 3}
	id := 1
	for idx, age := range agesDays {
		slot := len(agesDays) - idx // 5 down to 1
		baseTime := now - age*86400
		tmpPlain := filepath.Join(dir, fmt.Sprintf("seg-%d.jsonl", slot))
		var buf bytes.Buffer
		for i := range 19600 {
			evTime := baseTime + float64(i)*2.0
			switch i % 4 {
			case 0:
				fmt.Fprintf(&buf, `{"time":%.1f,"event":"waiting","id":"L%d","agent":"a%d","label":"build","cores":2,"mem":1073741824,"kind":"cores"}`+"\n", evTime, id, i%8)
			case 1:
				fmt.Fprintf(&buf, `{"time":%.1f,"event":"started","id":"L%d","agent":"a%d","label":"build","cores":2,"mem":1073741824}`+"\n", evTime, id, i%8)
			case 2:
				fmt.Fprintf(&buf, `{"time":%.1f,"event":"resized","id":"L%d","agent":"a%d","label":"build","cores":4,"mem":1073741824}`+"\n", evTime, id, i%8)
			case 3:
				fmt.Fprintf(&buf, `{"time":%.1f,"event":"ended","id":"L%d","agent":"a%d","label":"build","project":"p%d","cores":2,"mem":1073741824,"mem_peak":536870912,"wait":2.0,"run":30.0,"cpu_s":45.0,"code":0}`+"\n", evTime, id, i%8, i%4)
				id++
			}
		}
		if err := os.WriteFile(tmpPlain, buf.Bytes(), 0o600); err != nil {
			tb.Fatal(err)
		}
		dst := fmt.Sprintf("%s.%d.zst", path, slot)
		if err := compressFileZstd(tmpPlain, dst); err != nil {
			tb.Fatal(err)
		}
		_ = os.Remove(tmpPlain)
		mt := time.Unix(int64(baseTime+19600*2.0), 0)
		if err := os.Chtimes(dst, mt, mt); err != nil {
			tb.Fatal(err)
		}
	}

	// Active history.jsonl: 2,000 events in the last 1.5 days (500 ended, 1500 non-ended).
	var activeBuf bytes.Buffer
	baseRecent := now - 1.5*86400
	for i := range 2000 {
		evTime := baseRecent + float64(i)*60.0
		switch i % 4 {
		case 0:
			fmt.Fprintf(&activeBuf, `{"time":%.1f,"event":"waiting","id":"L%d","agent":"a%d","label":"test","cores":2,"mem":1073741824,"kind":"cores"}`+"\n", evTime, id, i%6)
		case 1:
			fmt.Fprintf(&activeBuf, `{"time":%.1f,"event":"started","id":"L%d","agent":"a%d","label":"test","cores":2,"mem":1073741824}`+"\n", evTime, id, i%6)
		case 2:
			fmt.Fprintf(&activeBuf, `{"time":%.1f,"event":"resized","id":"L%d","agent":"a%d","label":"test","cores":4,"mem":1073741824}`+"\n", evTime, id, i%6)
		case 3:
			fmt.Fprintf(&activeBuf, `{"time":%.1f,"event":"ended","id":"L%d","agent":"a%d","label":"test","project":"p%d","cores":2,"mem":1073741824,"mem_peak":536870912,"wait":1.0,"run":40.0,"cpu_s":60.0,"code":0}`+"\n", evTime, id, i%6, i%4)
			id++
		}
	}
	if err := os.WriteFile(path, activeBuf.Bytes(), 0o600); err != nil {
		tb.Fatal(err)
	}
	return path
}

func makeFoldUsageEvents(nEvents, nProjects int) []map[string]any {
	rng := rand.New(rand.NewSource(99))
	projects := make([]string, nProjects)
	for i := range nProjects {
		projects[i] = fmt.Sprintf("project-%04d", i)
	}
	events := make([]map[string]any, nEvents)
	t := 1_700_000_000.0
	for i := range nEvents {
		if i%17 == 0 && i > 0 {
			// Out-of-order timestamp (slightly earlier than current t)
			evTime := t - float64(1+rng.Intn(300))
			events[i] = map[string]any{
				"event":   "ended",
				"project": projects[rng.Intn(nProjects)],
				"cores":   float64(1 + rng.Intn(8)),
				"run":     float64(10 + rng.Intn(600)),
				"time":    evTime,
			}
			continue
		}
		t += float64(1 + rng.Intn(60))
		events[i] = map[string]any{
			"event":   "ended",
			"project": projects[rng.Intn(nProjects)],
			"cores":   float64(1 + rng.Intn(8)),
			"run":     float64(10 + rng.Intn(600)),
			"time":    t,
		}
	}
	return events
}

func makeRealisticJobsJSONL(n int) []byte {
	var buf bytes.Buffer
	buf.Grow(n * 220)
	labels := []string{"go-test", "cargo-build", "pytest-unit", "lint-check", "docker-pack"}
	agents := []string{"worker-a", "worker-b", "worker-c", "worker-d"}
	for i := range n {
		fmt.Fprintf(&buf, `{"v":1,"id":"L%d","t":%.1f,"as":"%s","lb":"%s","repo":"proj-%d","c":%d,"m":%d,"xp":120.0,"w":%.1f,"r":%.1f,"x":0,"mu":%d,"cps":%.2f,"src":"cg","cu":%.1f,"cs":%.1f}`+"\n",
			i+1, 1700000000.0+float64(i)*15.0, agents[i%len(agents)], labels[i%len(labels)], i%6,
			1+(i%8), int64(1+(i%4))*GiB, float64(i%12), float64(10+(i%300)), int64(256+i%1024)*MiB,
			float64(1+(i%4))*0.85, float64(10+(i%200))*0.8, float64(1+(i%20))*0.2)
	}
	return buf.Bytes()
}

func makeWeightedSamples(n int) []sizeSample {
	rng := rand.New(rand.NewSource(7))
	out := make([]sizeSample, n)
	for i := range n {
		// Include intentional ties and realistic variance.
		v := float64(100+rng.Intn(15)*50) * float64(MiB)
		out[i] = sizeSample{V: v, T: float64(1000 + i*60)}
	}
	return out
}

// referenceWeightedQuantile is the exact original algorithm for equivalence verification.
func referenceWeightedQuantile(samples []sizeSample, q, halfLife float64) float64 {
	type item struct{ v, w float64 }
	items := make([]item, len(samples))
	total := 0.0
	for i, s := range samples {
		w := math.Pow(0.5, float64(len(samples)-1-i)/halfLife)
		items[i] = item{s.V, w}
		total += w
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].v < items[j].v })
	cum := 0.0
	for _, it := range items {
		cum += it.w
		if cum >= q*total-1e-9 {
			return it.v
		}
	}
	return items[len(items)-1].v
}

// referenceFoldUsage is the exact original eager algorithm for equivalence verification.
func referenceFoldUsage(events []map[string]any, halfLife, now float64) (usage map[string]float64, saved map[string]float64, usedAt float64) {
	used := map[string]float64{}
	for _, e := range events {
		if e["event"] != "ended" || truthy(e["io"]) {
			continue
		}
		project, _ := e["project"].(string)
		run, okRun := num(e["run"])
		cores, okCores := num(e["cores"])
		at, okAt := num(e["time"])
		if project == "" || !okRun || !okCores || !okAt || math.IsNaN(run+cores+at) || math.IsInf(run+cores+at, 0) {
			continue
		}
		value := usedSince(cores, run, halfLife)
		if value <= 0 {
			continue
		}
		if at >= usedAt {
			for p, u := range used {
				used[p] = u * decayed(at-usedAt, halfLife)
			}
			usedAt = at
			used[project] += value
		} else {
			used[project] += value * decayed(usedAt-at, halfLife)
		}
	}
	saved = map[string]float64{}
	for p, u := range used {
		if u >= 0.1 {
			saved[p] = u
		}
	}
	usage = map[string]float64{}
	for p, u := range used {
		usage[p] = u * decayed(now-usedAt, halfLife)
	}
	return usage, saved, usedAt
}

// -- Benchmarks

func Benchmark10WHW2_Replay_500Jobs(b *testing.B) {
	events := makeSyntheticReplayEvents(500)
	none := func(float64) float64 { return 0 }
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		b.StopTimer()
		jobs := replayJobs(events, nil)
		dir := b.TempDir()
		b.StartTimer()
		if never := replay(jobs, replayPolicies["current"], 16, 64*GiB, none, dir); never != 0 {
			b.Fatalf("never=%d", never)
		}
	}
}

func Benchmark10WHW2_Replay_2000Jobs(b *testing.B) {
	events := makeSyntheticReplayEvents(2000)
	none := func(float64) float64 { return 0 }
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		b.StopTimer()
		jobs := replayJobs(events, nil)
		dir := b.TempDir()
		b.StartTimer()
		if never := replay(jobs, replayPolicies["current"], 16, 64*GiB, none, dir); never != 0 {
			b.Fatalf("never=%d", never)
		}
	}
}

func Benchmark10WHW2_CmdReplay_Since2d_100kRotated(b *testing.B) {
	path := makeRotatedHistory100k(b)
	oldOut := stdout
	stdout = io.Discard
	b.Cleanup(func() { stdout = oldOut })
	since := 2 * 86400.0
	cores := 16.0
	mem := int64(64 * GiB)
	args := &Args{File: path, Since: &since, Cores: &cores, Mem: &mem, JSON: true}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if err := cmdReplay(args); err != nil {
			b.Fatal(err)
		}
	}
}

func benchmarkFoldUsage(b *testing.B, nProjects int) {
	events := makeFoldUsageEvents(20000, nProjects)
	dir := b.TempDir()
	now := 1_701_000_000.0
	c := newCoordinator(filepath.Join(dir, "state.json"), Options{
		MemoryOnly: true,
		Now:        func() float64 { return now },
		Mono:       func() float64 { return now },
	})
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		c.resetLearned()
		for _, e := range events {
			c.foldUsage(e)
		}
		_ = c.projectUsage()
		_ = c.usageSaved()
	}
}

func Benchmark10WHW2_FoldUsage_P50(b *testing.B)   { benchmarkFoldUsage(b, 50) }
func Benchmark10WHW2_FoldUsage_P500(b *testing.B)  { benchmarkFoldUsage(b, 500) }
func Benchmark10WHW2_FoldUsage_P2000(b *testing.B) { benchmarkFoldUsage(b, 2000) }

func Benchmark10WHW2_AlertsStorm_150Waiters_10Ticks(b *testing.B) {
	b.ReportAllocs()
	for range b.N {
		b.StopTimer()
		dir := b.TempDir()
		now := 1_700_000_000.0
		off := false
		c := newCoordinator(filepath.Join(dir, "state.json"), Options{
			Measure:      func() Sample { return Sample{Busy: 4, Available: 16 * GiB} },
			Capacity:     func() (float64, int64) { return 8, 16 * GiB },
			Footprint:    func(int) int64 { return 0 },
			CPUSeconds:   func(int) (float64, bool) { return 0, false },
			TreePIDs:     func(int) []int { return nil },
			ScopeMemory:  func(int) (int64, *int64, bool) { return 0, nil, false },
			LeaseCgroups: func(int, bool) map[string]bool { return nil },
			GPUSample:    func() (float64, bool) { return 0, false },
			DiskFree:     func(string) int64 { return 1 << 50 },
			JobTelemetry: &off,
			Now:          func() float64 { return now },
			Mono:         func() float64 { return now },
		})
		c.stderr = func(string, ...any) {}
		c.alive = func(int) bool { return true }
		c.processStart = func(int) string { return "" }
		c.sliceCPU = func() map[string]float64 { return nil }
		c.findOutside = func() []outsideAgent { return nil }
		c.Handle(map[string]any{
			"op": "acquire", "agent": "holder", "pid": 100.0, "cores": 1.0, "mem": float64(GiB),
			"label": "hold", "locks": []any{"vm"},
		})
		for i := range 150 {
			c.Handle(map[string]any{
				"op": "acquire", "agent": fmt.Sprintf("w%d", i%20), "pid": float64(200 + i),
				"cores": 1.0, "mem": float64(GiB), "label": "wait", "locks": []any{"vm"},
			})
		}
		now += AlertLongWait + 60
		b.StartTimer()
		for range 10 {
			now += 2
			c.Tick()
		}
	}
}

func Benchmark10WHW2_FollowGrant_CancelUnavailable(b *testing.B) {
	oldSock := SocketPath
	SocketPath = filepath.Join(b.TempDir(), "missing.sock")
	b.Cleanup(func() { SocketPath = oldSock })
	oldErr := stderr
	stderr = io.Discard
	b.Cleanup(func() { stderr = oldErr })

	path := filepath.Join(b.TempDir(), "leases", "L1-1")
	info := leaseInfo{Lease: "L1", Min: 2, Max: 8, Granted: 4, Reason: "granted"}
	var totalCancel time.Duration
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		stop := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			followGrant("L1", os.Getpid(), path, info, false, stop, time.Millisecond, nil)
		}()
		time.Sleep(3 * time.Millisecond)
		t0 := time.Now()
		close(stop)
		<-done
		totalCancel += time.Since(t0)
	}
	b.ReportMetric(float64(totalCancel.Nanoseconds())/float64(b.N), "cancel-ns/op")
}

func Benchmark10WHW2_GzipMonth_100kRecords(b *testing.B) {
	payload := makeRealisticJobsJSONL(100_000)
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		b.StopTimer()
		p := filepath.Join(b.TempDir(), "2026-11.jsonl")
		if err := os.WriteFile(p, payload, 0o600); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
		if err := gzipMonth(p); err != nil {
			b.Fatal(err)
		}
	}
}

var benchQuantileSink float64

func benchmarkWeightedQuantile(b *testing.B, n int) {
	samples := makeWeightedSamples(n)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		benchQuantileSink = weightedQuantile(samples, SizeQuantile, SizeHalfLife)
	}
}

func Benchmark10WHW2_WeightedQuantile_N20(b *testing.B)  { benchmarkWeightedQuantile(b, 20) }
func Benchmark10WHW2_WeightedQuantile_N40(b *testing.B)  { benchmarkWeightedQuantile(b, 40) }
func Benchmark10WHW2_WeightedQuantile_N100(b *testing.B) { benchmarkWeightedQuantile(b, 100) }

// -- Functional & Bad-Condition Tests

func Test10WHW2_ReplayMemoryOnlyAndFIFOTies(t *testing.T) {
	t.Parallel()
	// Simultaneous arrivals at identical timestamps must preserve FIFO order.
	events := []map[string]any{
		replayedRun("a", "first", 1e6, 0, 100, 8),
		replayedRun("b", "second", 1e6, 0, 100, 8),
		replayedRun("c", "third", 1e6, 0, 100, 8),
		replayedRun("d", "too-big", 1e6+50, 0, 60, 32), // exceeds 8-core machine -> refused
	}
	jobs := replayJobs(events, nil)
	dir := t.TempDir()
	never := replay(jobs, replayPolicies["current"], 8, 16*GiB, func(float64) float64 { return 0 }, dir)
	assertEq(t, never, 1)
	assertEq(t, jobs[0].wait, 0.0)
	if jobs[1].wait < 95 || jobs[1].wait > 140 {
		t.Fatalf("second job wait = %v, want ~100-140", jobs[1].wait)
	}
	if jobs[2].wait < 195 || jobs[2].wait > 280 {
		t.Fatalf("third job wait = %v, want ~200-280", jobs[2].wait)
	}
	if !(jobs[0].started < jobs[1].started && jobs[1].started < jobs[2].started) {
		t.Fatalf("FIFO tie-breaking violated: started = [%v, %v, %v]", jobs[0].started, jobs[1].started, jobs[2].started)
	}
	if jobs[3].took != -1 {
		t.Fatalf("refused job took = %v, want -1", jobs[3].took)
	}
	// MemoryOnly: true must leave scratch dir completely untouched.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("replay wrote %d file(s) to disk despite MemoryOnly: %v", len(entries), entries)
	}
}

func Test10WHW2_CmdReplaySinceRotatedAndFallback(t *testing.T) {
	path := makeRotatedHistory100k(t)
	o, _ := captureOutput(t)
	since := 2 * 86400.0
	cores := 16.0
	mem := int64(64 * GiB)
	if err := cmdReplay(&Args{File: path, Since: &since, Cores: &cores, Mem: &mem, JSON: true}); err != nil {
		t.Fatal(err)
	}
	var res map[string]any
	if err := json.Unmarshal(o.Bytes(), &res); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, o.String())
	}
	if int(fv(res["jobs"])) != 500 {
		t.Fatalf("cmdReplay --since 2d jobs = %v, want 500", res["jobs"])
	}

	// Bad condition: active history.jsonl removed, only rotated .1.zst remains -> fallback must still work.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	o.Reset()
	sinceSmall := 3600.0
	if err := cmdReplay(&Args{File: path, Since: &sinceSmall, Cores: &cores, Mem: &mem, JSON: true}); err != nil {
		t.Fatalf("fallback when active file missing failed: %v", err)
	}
	res = nil
	if err := json.Unmarshal(o.Bytes(), &res); err != nil {
		t.Fatalf("invalid fallback json: %v", err)
	}
	if int(fv(res["jobs"])) <= 0 {
		t.Fatalf("fallback jobs = %v, want > 0", res["jobs"])
	}
}

func Test10WHW2_CmdReplaySinceClockSkewAndFullParity(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "history.jsonl")
	hostPath := filepath.Join(dir, "host.jsonl")

	// Recorded timestamps are 2 hours ahead of local wall clock (remote host clock skew),
	// while copied rotated files carry local copy mtime (older than newest - since).
	localNow := float64(time.Now().Unix())
	remoteNow := localNow + 7200

	// Rotated history.jsonl.1.zst contains ended jobs within the last 1h (remoteNow-2400..remoteNow-1800)
	// plus older jobs (remoteNow-10000). Local mtime is localNow (< since = remoteNow-3600)!
	tmpRot := filepath.Join(dir, "rot.jsonl")
	var rotBuf bytes.Buffer
	fmt.Fprintf(&rotBuf, `{"time":%.1f,"event":"ended","id":"L0","agent":"a0","label":"old","project":"p0","cores":2,"mem":1073741824,"mem_peak":536870912,"wait":1.0,"run":30.0,"cpu_s":40.0,"code":0}`+"\n", remoteNow-10000)
	for i := 1; i <= 4; i++ {
		evTime := remoteNow - 2400 + float64(i)*120
		fmt.Fprintf(&rotBuf, `{"time":%.1f,"event":"waiting","id":"L%d","agent":"a%d","label":"build","cores":2,"mem":1073741824,"kind":"cores"}`+"\n", evTime-40, i, i%2)
		fmt.Fprintf(&rotBuf, `{"time":%.1f,"event":"ended","id":"L%d","agent":"a%d","label":"build","project":"p1","cores":4,"mem":1073741824,"mem_peak":536870912,"wait":5.0,"run":45.0,"cpu_s":90.0,"code":0}`+"\n", evTime, i, i%2)
	}
	if err := os.WriteFile(tmpRot, rotBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	rotDst := path + ".1.zst"
	if err := compressFileZstd(tmpRot, rotDst); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(tmpRot)
	localMtime := time.Unix(int64(localNow), 0)
	if err := os.Chtimes(rotDst, localMtime, localMtime); err != nil {
		t.Fatal(err)
	}

	// Active history.jsonl has 2 more recent ended jobs + reserve/held/non-ended noise.
	var curBuf bytes.Buffer
	fmt.Fprintf(&curBuf, `{"time":%.1f,"event":"ended","id":"L-res","agent":"a0","label":"res","cores":2,"mem":1073741824,"wait":0,"run":20.0,"reserve":true}`+"\n", remoteNow-900)
	fmt.Fprintf(&curBuf, `{"time":%.1f,"event":"ended","id":"L5","agent":"a0","label":"build","project":"p1","cores":4,"mem":1073741824,"mem_peak":536870912,"wait":2.0,"run":50.0,"cpu_s":100.0,"code":0}`+"\n", remoteNow-600)
	fmt.Fprintf(&curBuf, `{"time":%.1f,"event":"ended","id":"L6","agent":"a1","label":"test","project":"p2","cores":2,"mem":1073741824,"mem_peak":536870912,"wait":3.0,"run":40.0,"cpu_s":60.0,"code":0}`+"\n", remoteNow)
	if err := os.WriteFile(path, curBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	// Also put rotated host.jsonl.1.zst with local mtime and remote timestamps.
	tmpHost := filepath.Join(dir, "host-rot.jsonl")
	hostLine := fmt.Sprintf(`{"time":%.1f,"busy":6.0,"leased":2.0}`+"\n", remoteNow-2000)
	if err := os.WriteFile(tmpHost, []byte(hostLine), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := compressFileZstd(tmpHost, hostPath+".1.zst"); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(tmpHost)
	if err := os.Chtimes(hostPath+".1.zst", localMtime, localMtime); err != nil {
		t.Fatal(err)
	}

	o, _ := captureOutput(t)
	since := 3600.0
	cores := 8.0
	mem := int64(32 * GiB)
	if err := cmdReplay(&Args{File: path, Since: &since, Cores: &cores, Mem: &mem, JSON: true}); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(o.Bytes(), &got); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, o.String())
	}
	if int(fv(got["jobs"])) != 6 {
		t.Fatalf("clock-skewed rotated replay jobs = %v, want 6 (L1..L6, excluding L0 & L-res)", got["jobs"])
	}

	// Exact parity check against full readHistory(0, path) filtering.
	allEvents := readHistory(0, path)
	cutoff := fv(allEvents[len(allEvents)-1]["time"]) - since
	var fullKept []map[string]any
	for _, e := range allEvents {
		if fv(e["time"]) >= cutoff {
			fullKept = append(fullKept, e)
		}
	}
	fullJobs := replayJobs(fullKept, nil)
	fullDir := t.TempDir()
	fullNever := replay(fullJobs, replayPolicies["current"], cores, mem,
		outsideLoad(readHistoryNoMtime(cutoff, hostPath), 0), fullDir)
	assertEq(t, int(fv(got["jobs"])), len(fullJobs))
	assertEq(t, int(fv(got["never_ran"])), fullNever)
	var rec, rep []map[string]any
	for _, j := range fullJobs {
		if j.took < 0 {
			continue
		}
		rec = append(rec, map[string]any{"as": j.request["agent"], "w": j.waited, "r": j.run})
		rep = append(rep, map[string]any{"as": j.request["agent"], "w": math.Max(j.wait+j.took-j.run, 0), "r": j.run})
	}
	wantRec, _ := blockedTime(rec)
	wantRep, _ := blockedTime(rep)
	gotJSON, _ := json.Marshal(got["replayed"])
	wantJSON, _ := json.Marshal(wantRep)
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("replayed parity mismatch:\ngot:  %s\nwant: %s", gotJSON, wantJSON)
	}
	gotRecJSON, _ := json.Marshal(got["recorded"])
	wantRecJSON, _ := json.Marshal(wantRec)
	if string(gotRecJSON) != string(wantRecJSON) {
		t.Fatalf("recorded parity mismatch:\ngot:  %s\nwant: %s", gotRecJSON, wantRecJSON)
	}
}

func Test10WHW2_FoldUsageEquivalenceAndBadConditions(t *testing.T) {
	t.Parallel()
	events := makeFoldUsageEvents(10000, 500)
	// Also append bad/ignored events: NaN, Inf, io, empty project, negative run, far out-of-order.
	events = append(events,
		map[string]any{"event": "ended", "project": "", "cores": 4.0, "run": 100.0, "time": 1_700_500_000.0},
		map[string]any{"event": "ended", "project": "io-proj", "cores": 4.0, "run": 100.0, "time": 1_700_500_000.0, "io": true},
		map[string]any{"event": "ended", "project": "nan-proj", "cores": math.NaN(), "run": 100.0, "time": 1_700_500_000.0},
		map[string]any{"event": "ended", "project": "inf-proj", "cores": math.Inf(1), "run": 100.0, "time": 1_700_500_000.0},
		map[string]any{"event": "ended", "project": "project-0001", "cores": 4.0, "run": 300.0, "time": 1_699_990_000.0}, // far in the past
		map[string]any{"event": "ended", "project": "project-0002", "cores": 2.0, "run": 120.0, "time": 1_700_900_000.0}, // jump ahead
		map[string]any{"event": "ended", "project": "project-0003", "cores": 3.0, "run": 180.0, "time": 1_700_100_000.0}, // out of order after jump
	)

	dir := t.TempDir()
	now := 1_700_905_000.0
	c := newCoordinator(filepath.Join(dir, "state.json"), Options{
		Now:  func() float64 { return now },
		Mono: func() float64 { return now },
	})
	c.loadSamples()
	for _, e := range events {
		c.foldUsage(e)
	}

	h := c.halfLife()
	wantUsage, wantSaved, wantUsedAt := referenceFoldUsage(events, h, now)
	gotUsage := c.projectUsage()
	gotSaved := c.usageSaved()

	assertEq(t, c.usedAt, wantUsedAt)
	assertEq(t, len(gotUsage), len(wantUsage))
	for p, want := range wantUsage {
		got := gotUsage[p]
		diff := math.Abs(got - want)
		tol := 1e-12 * math.Max(1, math.Abs(want))
		if diff > tol {
			t.Fatalf("projectUsage[%s]: got %.17g want %.17g (diff=%g > tol=%g)", p, got, want, diff, tol)
		}
	}
	assertEq(t, len(gotSaved), len(wantSaved))
	for p, want := range wantSaved {
		got := gotSaved[p]
		diff := math.Abs(got - want)
		tol := 1e-12 * math.Max(1, math.Abs(want))
		if diff > tol {
			t.Fatalf("usageSaved[%s]: got %.17g want %.17g (diff=%g > tol=%g)", p, got, want, diff, tol)
		}
	}

	// Verify learned.json round-trip keeps exact schema & values even after subsequent foldUsage calls.
	c.saveLearned(true)
	c2 := newCoordinator(filepath.Join(dir, "state.json"), Options{
		Now:  func() float64 { return now + 600 },
		Mono: func() float64 { return now + 600 },
	})
	extra := map[string]any{"event": "ended", "project": "project-0001", "cores": 4.0, "run": 120.0, "time": now + 300}
	c2.loadSamples()
	c2.foldUsage(extra)
	c.now = func() float64 { return now + 600 }
	c.foldUsage(extra)
	u1, u2 := c.projectUsage(), c2.projectUsage()
	for p, v2 := range u2 {
		v1 := u1[p]
		if math.Abs(v1-v2) > 1e-12*math.Max(1, math.Abs(v1)) {
			t.Fatalf("post-reload mismatch for %s: orig=%g reloaded=%g", p, v1, v2)
		}
	}

	// Edge case: now < c.usedAt must still match reference semantics.
	c.now = func() float64 { return c.usedAt - 3600 }
	wantPast, _, _ := referenceFoldUsage(append(events, extra), h, c.usedAt-3600)
	gotPast := c.projectUsage()
	for p, want := range wantPast {
		if math.Abs(gotPast[p]-want) > 1e-12*math.Max(1, math.Abs(want)) {
			t.Fatalf("now<usedAt mismatch for %s: got=%g want=%g", p, gotPast[p], want)
		}
	}

	// Reset mid-lifecycle must cleanly forget old per-project timestamps.
	c.resetLearned()
	c.now = func() float64 { return 200000 }
	c.foldUsage(map[string]any{"event": "ended", "project": "project-0001", "cores": 2.0, "run": 100.0, "time": 200000.0})
	wantAfterReset := usedSince(2.0, 100.0, h)
	if math.Abs(c.projectUsage()["project-0001"]-wantAfterReset) > 1e-12*wantAfterReset {
		t.Fatalf("post-reset mismatch: got=%g want=%g", c.projectUsage()["project-0001"], wantAfterReset)
	}

	// Dynamic half-life change mid-run must flush cleanly with old half-life before applying new one.
	c.resetLearned()
	c.config.UsageHalfLife = 3600
	c.foldUsage(map[string]any{"event": "ended", "project": "p1", "cores": 4.0, "run": 100.0, "time": 10000.0})
	c.foldUsage(map[string]any{"event": "ended", "project": "p2", "cores": 2.0, "run": 100.0, "time": 13600.0})
	c.config.UsageHalfLife = 7200
	c.now = func() float64 { return 20800 } // 7200s after 13600 -> halves once under new half-life
	gotDyn := c.projectUsage()
	wantP1 := usedSince(4.0, 100.0, 3600) * 0.5 * 0.5
	if math.Abs(gotDyn["p1"]-wantP1) > 1e-12*wantP1 {
		t.Fatalf("dynamic halfLife p1: got=%g want=%g", gotDyn["p1"], wantP1)
	}

	// Concurrent separate Coordinator instances must be race-free.
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			cc := newCoordinator(filepath.Join(t.TempDir(), "state.json"), Options{
				MemoryOnly: true,
				Now:        func() float64 { return 1_700_050_000 },
				Mono:       func() float64 { return 1_700_050_000 },
			})
			for i := range 200 {
				cc.foldUsage(map[string]any{
					"event": "ended", "project": fmt.Sprintf("g%d-p%d", id, i%25),
					"cores": 2.0, "run": 60.0, "time": 1_700_000_000.0 + float64(i*10),
				})
			}
			_ = cc.projectUsage()
			_ = cc.usageSaved()
		}(g)
	}
	wg.Wait()
}

func Test10WHW2_AlertsStormNoEvictionCascade(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.clock.freeze(1_700_000_000)
	f.setBusy(6) // busy machine -> no idle-with-queue alert, pure 150 long-wait storm
	holder := f.ask(1, m("agent", "holder", "locks", []any{"vm"}))
	waiters := make([]map[string]any, 150)
	for i := range waiters {
		waiters[i] = f.ask(1, m("agent", fmt.Sprintf("w%d", i), "label", "job", "locks", []any{"vm"}))
	}

	f.clock.advance(AlertLongWait + 60)
	f.c.Tick()

	if got := len(f.c.State.Alerts); got != MaxAlerts {
		t.Fatalf("active alerts after tick 1 = %d, want %d", got, MaxAlerts)
	}
	tick1Raised := len(alertEvents(f, "alert", alertLongWait))
	if tick1Raised != MaxAlerts {
		t.Fatalf("alert history events after tick 1 = %d, want %d", tick1Raised, MaxAlerts)
	}
	tick1Msgs := len(f.c.State.Messages)
	alertMsgs := 0
	for _, msg := range f.c.State.Messages {
		if strings.Contains(msg.Text, "See agent-coord status; release it if no longer needed.") {
			alertMsgs++
		}
	}
	if alertMsgs != MaxAlerts {
		t.Fatalf("long-wait inbox messages after tick 1 = %d, want %d", alertMsgs, MaxAlerts)
	}
	firstSubjects := make([]string, len(f.c.State.Alerts))
	for i, a := range f.c.State.Alerts {
		firstSubjects[i] = a.Subject
	}

	// failing-unattended while at MaxAlerts cap must not evict live alerts.
	failUnit := &Lease{ID: "L-fail", Agent: "nightly", Label: "backup", RunUnit: "backup.service"}
	f.c.noteEnd(failUnit, m("code", 1.0))
	f.c.noteEnd(failUnit, m("code", 1.0))
	if got := len(f.c.State.Alerts); got != MaxAlerts {
		t.Fatalf("failing-unattended exceeded cap: %d", got)
	}
	f.c.noteEnd(failUnit, m("code", 0.0)) // clears cleanly

	// Run 9 more ticks: ZERO repeated raises, ZERO inbox floods, ZERO evictions!
	for tick := 2; tick <= 10; tick++ {
		f.clock.advance(2)
		f.c.Tick()
		if got := len(f.c.State.Alerts); got != MaxAlerts {
			t.Fatalf("tick %d: active alerts = %d, want %d", tick, got, MaxAlerts)
		}
		if got := len(alertEvents(f, "alert", alertLongWait)); got != tick1Raised {
			t.Fatalf("tick %d: alert history flooded from %d to %d", tick, tick1Raised, got)
		}
		if got := len(f.c.State.Messages); got != tick1Msgs {
			t.Fatalf("tick %d: inbox flooded from %d to %d", tick, tick1Msgs, got)
		}
		for i, a := range f.c.State.Alerts {
			if a.Subject != firstSubjects[i] {
				t.Fatalf("tick %d: alert slot %d evicted (%s -> %s)", tick, i, firstSubjects[i], a.Subject)
			}
		}
	}

	// Resolve all 150 waiters -> all 100 active alerts clear cleanly, 0 stale suppressed keys!
	for _, w := range waiters {
		f.release(w)
	}
	f.release(holder)
	f.clock.advance(2)
	f.c.Tick()
	if got := len(f.c.State.Alerts); got != 0 {
		t.Fatalf("alerts remaining after resolution = %d, want 0", got)
	}
	if got := len(alertEvents(f, "alert-cleared", alertLongWait)); got != MaxAlerts {
		t.Fatalf("alert-cleared count = %d, want %d", got, MaxAlerts)
	}

	// Subsequent new long-wait alert raises normally.
	holder2 := f.ask(1, m("agent", "holder2", "locks", []any{"vm"}))
	late := f.ask(1, m("agent", "late", "label", "job", "locks", []any{"vm"}))
	f.clock.advance(AlertLongWait + 60)
	f.c.Tick()
	if f.c.findAlert(alertLongWait, str(late["id"])) < 0 {
		t.Fatal("new alert after storm cleared did not raise")
	}
	f.release(late)
	f.release(holder2)
}

func Test10WHW2_AlertsStormPromotionAndCriticalAlerts(t *testing.T) {
	t.Parallel()
	f := newPfix(t)
	f.clock.freeze(1_700_000_000)
	f.setBusy(6)
	holder := f.ask(1, m("agent", "holder", "scoped", true, "locks", []any{"vm"}))
	waiters := make([]map[string]any, 150)
	for i := range waiters {
		waiters[i] = f.ask(1, m("agent", fmt.Sprintf("w%d", i), "label", "job", "locks", []any{"vm"}))
	}
	f.clock.advance(AlertLongWait + 60)
	f.c.Tick()
	assertEq(t, len(f.c.State.Alerts), MaxAlerts)

	// Genuine critical pressure alert during a 150-waiter storm must NEVER be dropped or evict live alerts.
	f.mem.Full10, f.mem.Some10 = 25, 30
	f.tick(2)
	f.tick(PressureConfig{}.FreezeAfter + DefaultPressureConfig().FreezeAfter)
	if f.c.findAlert(alertPressure, "host") < 0 {
		t.Fatal("critical pressure alert was dropped during long-wait storm")
	}
	assertEq(t, len(f.c.State.Alerts), MaxAlerts+1)
	// Clear pressure so remaining capacity checks stay crisp.
	f.mem.Full10, f.mem.Some10 = 0, 0
	f.tick(2)
	f.tick(DefaultPressureConfig().ThawAfter)
	assertEq(t, f.c.findAlert(alertPressure, "host"), -1)
	assertEq(t, len(f.c.State.Alerts), MaxAlerts)

	// Resolve ONLY the first 100 waiters: all remaining 50 must promote immediately on the next Tick()!
	for i := range MaxAlerts {
		f.release(waiters[i])
	}
	f.clock.advance(2)
	f.c.Tick()
	assertEq(t, len(f.c.State.Alerts), 50)
	for i := MaxAlerts; i < 150; i++ {
		id := str(waiters[i]["id"])
		if f.c.findAlert(alertLongWait, id) < 0 {
			t.Fatalf("suppressed waiter %s was not promoted after capacity freed", id)
		}
	}
	if got := len(alertEvents(f.fixture, "alert", alertLongWait)); got != 150 {
		t.Fatalf("total long-wait alert events = %d, want 150", got)
	}
	// Extra tick must not re-fire any promoted alert.
	f.clock.advance(2)
	f.c.Tick()
	assertEq(t, len(alertEvents(f.fixture, "alert", alertLongWait)), 150)

	for i := MaxAlerts; i < 150; i++ {
		f.release(waiters[i])
	}
	f.release(holder)
}

func Test10WHW2_FollowGrantAndScopeReadyCancelFast(t *testing.T) {
	// Bad condition 1: daemon socket missing (restarting / offline).
	t.Run("unavailable-socket", func(t *testing.T) {
		oldSock := SocketPath
		SocketPath = filepath.Join(t.TempDir(), "missing.sock")
		t.Cleanup(func() { SocketPath = oldSock })
		captureOutput(t)

		path := filepath.Join(t.TempDir(), "leases", "L1-1")
		info := leaseInfo{Lease: "L1", Min: 2, Max: 8, Granted: 4, Reason: "granted"}
		stop := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			followGrant("L1", os.Getpid(), path, info, false, stop, 5*time.Millisecond, nil)
		}()
		time.Sleep(25 * time.Millisecond)
		start := time.Now()
		close(stop)
		<-done
		if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
			t.Fatalf("followGrant took %v to exit on unavailable socket (want <250ms)", elapsed)
		}
	})

	if windows {
		return
	}

	// Bad condition 2: slow/hung Unix socket that accepts and never responds.
	t.Run("stalled-daemon-followGrant", func(t *testing.T) {
		sockDir, err := os.MkdirTemp("", "ac-sock-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		sockPath := filepath.Join(sockDir, "h.sock")
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatal(err)
		}
		accepted := make(chan struct{}, 1)
		conns := make(chan net.Conn, 4)
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				conns <- conn
				select {
				case accepted <- struct{}{}:
				default:
				}
			}
		}()
		t.Cleanup(func() {
			ln.Close()
			for {
				select {
				case c := <-conns:
					c.Close()
				default:
					return
				}
			}
		})

		oldSock := SocketPath
		SocketPath = sockPath
		t.Cleanup(func() { SocketPath = oldSock })
		captureOutput(t)

		path := filepath.Join(t.TempDir(), "leases", "L1-1")
		info := leaseInfo{Lease: "L1", Min: 2, Max: 8, Granted: 4, Reason: "granted"}
		stop := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			followGrant("L1", os.Getpid(), path, info, false, stop, 5*time.Millisecond, nil)
		}()
		select {
		case <-accepted:
		case <-time.After(2 * time.Second):
			t.Fatal("followGrant never connected to stalled socket")
		}
		start := time.Now()
		close(stop)
		<-done
		if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
			t.Fatalf("followGrant took %v to exit on stalled daemon (want <250ms)", elapsed)
		}
	})

	// Bad condition 3: reportScopeReady hitting stalled daemon.
	t.Run("stalled-daemon-reportScopeReady", func(t *testing.T) {
		sockDir, err := os.MkdirTemp("", "ac-sock-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		sockPath := filepath.Join(sockDir, "s.sock")
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatal(err)
		}
		accepted := make(chan struct{}, 1)
		conns := make(chan net.Conn, 4)
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				conns <- conn
				select {
				case accepted <- struct{}{}:
				default:
				}
			}
		}()
		t.Cleanup(func() {
			ln.Close()
			for {
				select {
				case c := <-conns:
					c.Close()
				default:
					return
				}
			}
		})

		oldSock := SocketPath
		SocketPath = sockPath
		t.Cleanup(func() { SocketPath = oldSock })
		setConst(t, &scopeExistsFn, func(int, string) bool { return true })

		stop := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			reportScopeReady("L1", os.Getpid(), "agent-coord-L1-1.scope", stop)
		}()
		select {
		case <-accepted:
		case <-time.After(2 * time.Second):
			t.Fatal("reportScopeReady never connected to stalled socket")
		}
		start := time.Now()
		close(stop)
		<-done
		if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
			t.Fatalf("reportScopeReady took %v to exit on stalled daemon (want <250ms)", elapsed)
		}
	})

	// Bad condition 4: callContext aborts retry sleep immediately on cancellation.
	t.Run("callContext-abort-retry-sleep", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		missing := filepath.Join(t.TempDir(), "missing.sock")
		done := make(chan error, 1)
		go func() {
			_, err := callContext(ctx, map[string]any{"op": "poll", "id": "L1"}, missing, 30, false)
			done <- err
		}()
		time.Sleep(25 * time.Millisecond)
		start := time.Now()
		cancel()
		err := <-done
		if err == nil {
			t.Fatal("expected context cancellation error")
		}
		if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
			t.Fatalf("callContext took %v to abort retry sleep (want <250ms)", elapsed)
		}
	})
}

func Test10WHW2_GzipMonthIntegrityAndCorruptTarget(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	payload := makeRealisticJobsJSONL(10_000)
	p := filepath.Join(dir, "2026-10.jsonl")
	if err := os.WriteFile(p, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := gzipMonth(p); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatalf("source %s still exists after gzipMonth", p)
	}
	gzPath := p + ".gz"
	f, err := os.Open(gzPath)
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(f)
	if err != nil {
		f.Close()
		t.Fatal(err)
	}
	got, err := io.ReadAll(zr)
	zr.Close()
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("decompressed mismatch: got %d bytes want %d bytes", len(got), len(payload))
	}

	// Appending a second batch into an existing .jsonl.gz preserves both parts.
	extra := []byte(`{"v":1,"id":"L-extra","t":1700999999.0,"as":"a","lb":"b","c":1,"m":1073741824,"w":0,"r":5}` + "\n")
	if err := os.WriteFile(p, extra, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := gzipMonth(p); err != nil {
		t.Fatal(err)
	}
	recs := readJobs(0, dir)
	if len(recs) != 10_001 {
		t.Fatalf("merged record count = %d, want 10001", len(recs))
	}

	// Bad condition: corrupt existing .gz must fail cleanly without losing the new .jsonl or leaving .tmp.
	corruptDir := t.TempDir()
	cp := filepath.Join(corruptDir, "2026-09.jsonl")
	if err := os.WriteFile(cp, extra, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cp+".gz", []byte("not-a-gzip-stream"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := gzipMonth(cp); err == nil {
		t.Fatal("expected error when existing .gz is corrupt")
	}
	if _, err := os.Stat(cp); err != nil {
		t.Fatalf("source file was lost on corrupt .gz error: %v", err)
	}
	if _, err := os.Stat(cp + ".gz.tmp"); !os.IsNotExist(err) {
		t.Fatal("leftover .tmp file after failed gzipMonth")
	}
}

func Test10WHW2_WeightedQuantileEquivalenceAndZeroAlloc(t *testing.T) {
	// Test exact equivalence across sizes 1..100, ties, quantiles, and half-lives.
	quantiles := []float64{0.5, 0.9, 0.95, 0.99, 1.0}
	halfLives := []float64{5.0, 10.0, 20.0}
	for _, n := range []int{1, 2, 5, 19, 20, 40, 64, 65, 100} {
		samples := makeWeightedSamples(n)
		for _, q := range quantiles {
			for _, h := range halfLives {
				got := weightedQuantile(samples, q, h)
				want := referenceWeightedQuantile(samples, q, h)
				if got != want {
					t.Fatalf("n=%d q=%v h=%v: got %v want %v", n, q, h, got, want)
				}
			}
		}
	}
	// All-ties input must return the tied value.
	tied := make([]sizeSample, 40)
	for i := range tied {
		tied[i] = sizeSample{V: 42.0}
	}
	if got := weightedQuantile(tied, SizeQuantile, SizeHalfLife); got != 42.0 {
		t.Fatalf("all-tied: got %v want 42", got)
	}

	// Zero heap allocations for len <= 64.
	for _, n := range []int{20, 40, 64} {
		samples := makeWeightedSamples(n)
		allocs := testing.AllocsPerRun(200, func() {
			benchQuantileSink = weightedQuantile(samples, SizeQuantile, SizeHalfLife)
		})
		if allocs != 0 {
			t.Fatalf("weightedQuantile(n=%d) allocated %.1f times/op, want 0", n, allocs)
		}
	}
}
