package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

// bench10WHFixtures holds a realistic huge-scale dataset:
//   - 5-file rotated history (150k+ events: .4.zst, .3.zst, .2.gz, .1.gz, active ~6 MiB)
//   - 35k jobs/*.jsonl records (current month ~6+ MiB)
//   - 40k host.jsonl samples (~8 MiB)
type bench10WHFixtures struct {
	dir      string
	histPath string
	jobsDir  string
	hostPath string
	now      float64
	since1h  float64
	since30d float64
}

func build10WHFixtures(tb testing.TB) *bench10WHFixtures {
	tb.Helper()
	dir := tb.TempDir()
	now := float64(time.Now().Unix())
	histPath := filepath.Join(dir, "history.jsonl")
	jobsDir := filepath.Join(dir, "jobs")
	if err := os.MkdirAll(jobsDir, 0o755); err != nil {
		tb.Fatal(err)
	}
	hostPath := filepath.Join(dir, "host.jsonl")

	// Build 5 history files spanning 25 days (total 155,000 events):
	//   history.jsonl.4.zst : 31,000 events  [now-25d .. now-20d]
	//   history.jsonl.3.zst : 31,000 events  [now-20d .. now-15d]
	//   history.jsonl.2.gz  : 31,000 events  [now-15d .. now-10d]
	//   history.jsonl.1.gz  : 31,000 events  [now-10d .. now-5d]
	//   history.jsonl       : 31,000 events  [now-5d  .. now] (~6+ MiB uncompressed)
	type fileSpec struct {
		path   string
		startT float64
		endT   float64
		count  int
		baseID int
	}
	day := 86400.0
	specs := []fileSpec{
		{histPath + ".4.zst", now - 25*day, now - 20*day, 31000, 0},
		{histPath + ".3.zst", now - 20*day, now - 15*day, 31000, 31000},
		{histPath + ".2.gz", now - 15*day, now - 10*day, 31000, 62000},
		{histPath + ".1.gz", now - 10*day, now - 5*day, 31000, 93000},
		{histPath, now - 5*day, now, 31000, 124000},
	}

	labels := []string{"build:go", "test:unit", "test:e2e", "lint:vet", "bench:perf", "docker:img"}
	eventKinds := []string{"acquired", "granted", "waiting", "resized", "waiting", "released", "acquired", "granted", "waiting", "ended"}

	var jobLines bytes.Buffer
	jobCount := 0

	for _, sp := range specs {
		var buf bytes.Buffer
		span := sp.endT - sp.startT
		for i := 0; i < sp.count; i++ {
			t := sp.startT + span*float64(i)/float64(sp.count)
			ev := eventKinds[i%len(eventKinds)]
			lbl := labels[i%len(labels)]
			id := fmt.Sprintf("L%06d", sp.baseID+i/10)
			switch ev {
			case "ended":
				fmt.Fprintf(&buf, `{"agent":"worker-a","code":0,"cores":4,"cores_peak":3.2,"event":"ended","id":%q,"label":%q,"mem":4294967296,"mem_peak":1073741824,"project":"agent-coord","run":12.5,"time":%.1f,"wait":0.4}`+"\n",
					id, lbl, t)
			case "waiting":
				fmt.Fprintf(&buf, `{"agent":"worker-a","cores":4,"event":"waiting","id":%q,"kind":"cores","label":%q,"mem":4294967296,"reason":"waiting for cores","time":%.1f}`+"\n",
					id, lbl, t)
			default:
				fmt.Fprintf(&buf, `{"agent":"worker-a","cores":4,"event":%q,"id":%q,"label":%q,"mem":4294967296,"project":"agent-coord","time":%.1f}`+"\n",
					ev, id, lbl, t)
			}
		}
		writeHistoryBlob(tb, sp.path, buf.Bytes(), time.Unix(int64(sp.endT), 0))
	}

	// Build 35,000 job records in current UTC month (uncompressed) so that
	// 95%+ of recent ended history IDs are already present in jobs/*.jsonl.
	monthName := time.Unix(int64(now), 0).UTC().Format("2006-01")
	monthStart := now - 25*day
	for i := 0; i < 35000; i++ {
		t := monthStart + (now-monthStart)*float64(i)/35000.0
		// Match IDs from the active history tail for the last 3,100 jobs (except every 20th,
		// so loadCoordJobRecords exercises both seen-skip and history-rebuild paths).
		id := fmt.Sprintf("J%06d", i)
		if i >= 35000-3100 {
			histIdx := 124000/10 + (i - (35000 - 3100))
			if histIdx%20 != 0 {
				id = fmt.Sprintf("L%06d", histIdx)
			}
		}
		lbl := labels[i%len(labels)]
		fmt.Fprintf(&jobLines, `{"as":"worker-a","c":4,"ca":2.1,"cp":3.2,"id":%q,"lb":%q,"m":4294967296,"mu":1073741824,"r":12.5,"repo":"agent-coord","t":%.1f,"v":1,"w":0.4,"wk":"cores","x":0}`+"\n",
			id, lbl, t)
		jobCount++
	}
	if err := os.WriteFile(filepath.Join(jobsDir, monthName+".jsonl"), jobLines.Bytes(), 0o644); err != nil {
		tb.Fatal(err)
	}
	_ = jobCount

	// Build 40,000 host.jsonl samples (~27.7 days at 1/min, ~8 MiB).
	var hostBuf bytes.Buffer
	hostStart := now - 40000*60.0
	for i := 0; i < 40000; i++ {
		t := hostStart + float64(i)*60.0
		fmt.Fprintf(&hostBuf, `{"agents_slice":1.2,"available":17179869184,"busy":4.5,"claimed":4,"cores":16,"cpu_psi":[1.2,0.1],"event":"host","io_psi":[0.3,0],"leased":3.1,"leases":2,"mem_psi":[0.2,0],"queue":0,"time":%.1f}`+"\n", t)
	}
	if err := os.WriteFile(hostPath, hostBuf.Bytes(), 0o644); err != nil {
		tb.Fatal(err)
	}

	return &bench10WHFixtures{
		dir:      dir,
		histPath: histPath,
		jobsDir:  jobsDir,
		hostPath: hostPath,
		now:      now,
		since1h:  now - 3600,
		since30d: now - 30*day,
	}
}

func writeHistoryBlob(tb testing.TB, path string, data []byte, mtime time.Time) {
	tb.Helper()
	f, err := os.Create(path)
	if err != nil {
		tb.Fatal(err)
	}
	switch {
	case strings.HasSuffix(path, ".zst"):
		enc, err := zstd.NewWriter(f)
		if err != nil {
			f.Close()
			tb.Fatal(err)
		}
		if _, err := enc.Write(data); err != nil {
			enc.Close()
			f.Close()
			tb.Fatal(err)
		}
		if err := enc.Close(); err != nil {
			f.Close()
			tb.Fatal(err)
		}
	case strings.HasSuffix(path, ".gz"):
		gz := gzip.NewWriter(f)
		if _, err := gz.Write(data); err != nil {
			gz.Close()
			f.Close()
			tb.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			f.Close()
			tb.Fatal(err)
		}
	default:
		if _, err := f.Write(data); err != nil {
			f.Close()
			tb.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		tb.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		tb.Fatal(err)
	}
}

func setupGitRepoAndWorktree(tb testing.TB) (repoSubdir, wtSubdir, repoName, wtName string) {
	tb.Helper()
	root := tb.TempDir()
	mainRepo := filepath.Join(root, "my-main-repo")
	if err := os.MkdirAll(mainRepo, 0o755); err != nil {
		tb.Fatal(err)
	}
	runGit := func(dir string, args ...string) {
		tb.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=bench",
			"GIT_AUTHOR_EMAIL=bench@example.com",
			"GIT_COMMITTER_NAME=bench",
			"GIT_COMMITTER_EMAIL=bench@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			tb.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
		}
	}
	runGit(mainRepo, "init", "-q")
	runGit(mainRepo, "commit", "--allow-empty", "-q", "-m", "init")
	repoSubdir = filepath.Join(mainRepo, "a", "b", "c")
	if err := os.MkdirAll(repoSubdir, 0o755); err != nil {
		tb.Fatal(err)
	}
	wtDir := filepath.Join(root, "wt-feature-xyz")
	runGit(mainRepo, "worktree", "add", "-q", "-b", "feat-xyz", wtDir)
	wtSubdir = filepath.Join(wtDir, "nested", "dir")
	if err := os.MkdirAll(wtSubdir, 0o755); err != nil {
		tb.Fatal(err)
	}
	return repoSubdir, wtSubdir, "my-main-repo", "wt-feature-xyz"
}

// ===========================================================================
// Reproducible Benchmarks (BEFORE vs AFTER)
// ===========================================================================

func Benchmark10WH_ReadHistory1h(b *testing.B) {
	fx := build10WHFixtures(b)
	oldNow := nowFn
	nowFn = func() float64 { return fx.now }
	b.Cleanup(func() { nowFn = oldNow })

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		evs := readHistory(fx.since1h, fx.histPath)
		if len(evs) == 0 {
			b.Fatal("expected non-empty history events")
		}
	}
}

func Benchmark10WH_ReadJobs1h(b *testing.B) {
	fx := build10WHFixtures(b)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		recs := readJobs(fx.since1h, fx.jobsDir)
		if len(recs) == 0 {
			b.Fatal("expected non-empty job records")
		}
	}
}

func Benchmark10WH_LoadCoordJobRecords1h(b *testing.B) {
	fx := build10WHFixtures(b)
	oldHist, oldState, oldNow := HistoryFile, StateFile, nowFn
	HistoryFile = fx.histPath
	StateFile = filepath.Join(fx.dir, "state.json")
	nowFn = func() float64 { return fx.now }
	b.Cleanup(func() {
		HistoryFile, StateFile, nowFn = oldHist, oldState, oldNow
	})

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		recs := loadCoordJobRecords(fx.since1h)
		if len(recs) == 0 {
			b.Fatal("expected non-empty coord job records")
		}
	}
}

func Benchmark10WH_HistoryPeaks30d(b *testing.B) {
	fx := build10WHFixtures(b)
	oldHist, oldNow, oldOut := HistoryFile, nowFn, stdout
	HistoryFile = fx.histPath
	nowFn = func() float64 { return fx.now }
	stdout = io.Discard
	b.Cleanup(func() {
		HistoryFile, nowFn, stdout = oldHist, oldNow, oldOut
	})

	prefix := "test:"
	sinceSec := 30 * 86400.0
	args := &Args{Action: "history", Peaks: &prefix, Since: &sinceSec, Last: 20, JSON: true}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := cmdHistory(args); err != nil {
			b.Fatal(err)
		}
	}
}

func Benchmark10WH_HostSamples1h(b *testing.B) {
	fx := build10WHFixtures(b)
	oldHist, oldNow, oldOut := HistoryFile, nowFn, stdout
	HistoryFile = fx.histPath
	nowFn = func() float64 { return fx.now }
	stdout = io.Discard
	b.Cleanup(func() {
		HistoryFile, nowFn, stdout = oldHist, oldNow, oldOut
	})

	args := &Args{Action: "history", Host: true, JSON: true}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := printHostSamples(args, fx.since1h); err != nil {
			b.Fatal(err)
		}
	}
}

func Benchmark10WH_GitDetectNormalRepo(b *testing.B) {
	repoSubdir, _, wantRepo, _ := setupGitRepoAndWorktree(b)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		a := agentForCwd(repoSubdir)
		r := gitRepo(repoSubdir)
		if a != wantRepo || r != wantRepo {
			b.Fatalf("got agent=%q repo=%q, want %q", a, r, wantRepo)
		}
	}
}

func Benchmark10WH_GitDetectWorktree(b *testing.B) {
	_, wtSubdir, wantRepo, wantWT := setupGitRepoAndWorktree(b)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		a := agentForCwd(wtSubdir)
		r := gitRepo(wtSubdir)
		if a != wantWT || r != wantRepo {
			b.Fatalf("got agent=%q repo=%q, want agent=%q repo=%q", a, r, wantWT, wantRepo)
		}
	}
}

// ===========================================================================
// Bad-Condition & Behavioral Equivalence Tests
// ===========================================================================

// linearReadJSONL is a ground-truth unoptimized reference reader for verifying
// binary-search seek and raw-byte prefilters against every possible edge case.
func linearReadJSONL(t *testing.T, path, timeKey string, since float64) []map[string]any {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []map[string]any
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for sc.Scan() {
		trimmed := bytes.TrimSpace(sc.Bytes())
		if len(trimmed) == 0 {
			continue
		}
		var m map[string]any
		if json.Unmarshal(trimmed, &m) == nil && m != nil && numOr(m, timeKey, 0) >= since {
			out = append(out, m)
		}
	}
	return out
}

func Test10WH_HistoryOutOfOrderAndCorrupt(t *testing.T) {
	dir := t.TempDir()
	baseT := 1700000000.0

	t.Run("history_out_of_order_within_margin", func(t *testing.T) {
		path := filepath.Join(dir, "ooo_history.jsonl")
		var buf bytes.Buffer
		// > 256 KiB so binary search seek activates (> 128 KiB threshold).
		for i := 0; i < 3000; i++ {
			ts := baseT + float64(i)*10.0
			// Inject out-of-order jitter up to -45s (within 60s safety margin).
			if i%7 == 0 {
				ts -= 45.0
			}
			fmt.Fprintf(&buf, `{"agent":"a","cores":2,"event":"ended","id":"E%05d","label":"lbl","mem":1048576,"time":%.1f}`+"\n", i, ts)
		}
		if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, since := range []float64{baseT, baseT + 15000, baseT + 29500, baseT + 40000} {
			want := linearReadJSONL(t, path, "time", since)
			got := readHistory(since, path)
			if len(got) != len(want) {
				t.Fatalf("since=%.1f: got %d events, want %d", since, len(got), len(want))
			}
			for i := range want {
				if str(got[i]["id"]) != str(want[i]["id"]) {
					t.Fatalf("since=%.1f idx=%d: got id=%v, want %v", since, i, got[i]["id"], want[i]["id"])
				}
			}
		}
	})

	t.Run("history_corrupt_and_truncated_lines", func(t *testing.T) {
		path := filepath.Join(dir, "corrupt_history.jsonl")
		var buf bytes.Buffer
		for i := 0; i < 3000; i++ {
			ts := baseT + float64(i)*10.0
			// Corrupt probe with valid prefix ({"time":0,INVALID}) and spaced JSON formatting.
			if i == 1500 {
				buf.WriteString(`{"time":0,INVALID}` + "\n")
			}
			if i == 1500 || i == 2250 || i == 2800 {
				buf.WriteString("{corrupt truncated json without closing brace\n")
				buf.WriteString(`{"event":"no_timestamp_here"}` + "\n")
			}
			// Include a line with spaced JSON formatting ("time" : ...) and an
			// embedded escaped `"time":0` inside label to verify raw prefilter safety.
			if i == 2900 {
				fmt.Fprintf(&buf, `{ "agent" : "a", "event" : "ended", "id" : "SPACED", "label" : "foo \"time\":0 bar", "time" : %.1f }`+"\n", ts)
				continue
			}
			fmt.Fprintf(&buf, `{"agent":"a","cores":2,"event":"ended","id":"C%05d","label":"lbl \"time\":1","mem":1048576,"time":%.1f}`+"\n", i, ts)
		}
		// Add a valid trailing line without newline.
		fmt.Fprintf(&buf, `{"agent":"a","cores":2,"event":"ended","id":"LAST_NO_NL","label":"lbl","mem":1048576,"time":%.1f}`, baseT+30050.0)
		if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, since := range []float64{baseT + 5000, baseT + 14000, baseT + 28500, baseT + 30040} {
			want := linearReadJSONL(t, path, "time", since)
			got := readHistory(since, path)
			if len(got) != len(want) {
				t.Fatalf("corrupt since=%.1f: got %d events, want %d", since, len(got), len(want))
			}
			for i := range want {
				if str(got[i]["id"]) != str(want[i]["id"]) {
					t.Fatalf("corrupt since=%.1f idx=%d: got %v, want %v", since, i, got[i]["id"], want[i]["id"])
				}
			}
		}

		// Ensure seekJSONLSince falls back to offset 0 when a probed line is invalid JSON
		// with a valid-looking numeric prefix ({"time":0,INVALID}).
		probePath := filepath.Join(dir, "corrupt_probe.jsonl")
		var pbuf bytes.Buffer
		for i := 0; i <= 1500; i++ {
			fmt.Fprintf(&pbuf, `{"agent":"a","event":"ended","id":"P%05d","time":%.1f}`+"\n", i, baseT+float64(i)*10)
		}
		// Place corrupt line immediately after P01500 so mid lands in P01500 and reads this line.
		pbuf.WriteString(`{"time":0,INVALID}` + "\n")
		for i := 1501; i < 3000; i++ {
			fmt.Fprintf(&pbuf, `{"agent":"a","event":"ended","id":"P%05d","time":%.1f}`+"\n", i, baseT+float64(i)*10)
		}
		if err := os.WriteFile(probePath, pbuf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(probePath)
		if err != nil {
			t.Fatal(err)
		}
		seekJSONLSince(f, timeKeyJSON, baseT+1000)
		off, err := f.Seek(0, io.SeekCurrent)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		if off != 0 {
			t.Fatalf("seekJSONLSince on corrupt midpoint probe moved to offset %d, want 0", off)
		}
		gotProbe := readHistory(baseT+1000, probePath)
		wantProbe := linearReadJSONL(t, probePath, "time", baseT+1000)
		if len(gotProbe) != len(wantProbe) {
			t.Fatalf("corrupt probe readHistory: got %d events, want %d", len(gotProbe), len(wantProbe))
		}
		// Also test nested-only + spaced-colon records in readHistory.
		nestedPath := filepath.Join(dir, "nested_history.jsonl")
		var nbuf bytes.Buffer
		for i := 0; i < 2000; i++ {
			fmt.Fprintf(&nbuf, `{"nested":{"time":1,"id":"wrong"},"time" :%.1f,"event":"ended","id" :"N%05d","label":"lbl"}`+"\n", baseT+float64(i)*10, i)
		}
		if err := os.WriteFile(nestedPath, nbuf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		gotNested := readHistory(baseT+19900, nestedPath)
		wantNested := linearReadJSONL(t, nestedPath, "time", baseT+19900)
		if len(gotNested) != len(wantNested) {
			t.Fatalf("nested/spaced: got %d, want %d (off=%d)", len(gotNested), len(wantNested), off)
		}
	})

	t.Run("jobs_out_of_order_and_corrupt", func(t *testing.T) {
		jdir := filepath.Join(dir, "jobs")
		if err := os.MkdirAll(jdir, 0o755); err != nil {
			t.Fatal(err)
		}
		month := time.Unix(int64(baseT), 0).UTC().Format("2006-01")
		jpath := filepath.Join(jdir, month+".jsonl")
		var buf bytes.Buffer
		for i := 0; i < 3000; i++ {
			ts := baseT + float64(i)*10.0
			if i%9 == 0 {
				ts -= 40.0
			}
			if i == 1500 || i == 2700 {
				buf.WriteString("NOT-JSON-LINE\n")
			}
			fmt.Fprintf(&buf, `{"as":"a","c":2,"id":"J%05d","lb":"foo \"t\":0","m":1048576,"r":5,"t":%.1f,"v":1,"w":0,"x":0}`+"\n", i, ts)
		}
		if err := os.WriteFile(jpath, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, since := range []float64{baseT + 20000, baseT + 29500, baseT + 50000} {
			want := linearReadJSONL(t, jpath, "t", since)
			got := readJobs(since, jdir)
			if len(got) != len(want) {
				t.Fatalf("jobs since=%.1f: got %d, want %d", since, len(got), len(want))
			}
			for i := range want {
				if str(got[i]["id"]) != str(want[i]["id"]) {
					t.Fatalf("jobs since=%.1f idx=%d: got %v, want %v", since, i, got[i]["id"], want[i]["id"])
				}
			}
		}
	})

	t.Run("host_samples_seek_and_filter", func(t *testing.T) {
		hdir := filepath.Join(dir, "hosttest")
		if err := os.MkdirAll(hdir, 0o755); err != nil {
			t.Fatal(err)
		}
		hostPath := filepath.Join(hdir, "host.jsonl")
		var buf bytes.Buffer
		for i := 0; i < 3000; i++ {
			ts := baseT + float64(i)*60.0
			fmt.Fprintf(&buf, `{"available":8589934592,"busy":2.5,"claimed":2,"cores":8,"event":"host","leased":2,"leases":1,"queue":0,"time":%.1f}`+"\n", ts)
		}
		if err := os.WriteFile(hostPath, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		oldHist := HistoryFile
		HistoryFile = filepath.Join(hdir, "history.jsonl")
		t.Cleanup(func() { HistoryFile = oldHist })

		stdoutBuf, _ := captureOutput(t)
		since := baseT + 2990*60.0 // last 10 samples
		if err := printHostSamples(&Args{Host: true, JSON: true}, since); err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(stdoutBuf.String()), "\n")
		if len(lines) != 10 {
			t.Fatalf("got %d host samples, want 10", len(lines))
		}
	})
}

func Test10WH_LoadCoordJobRecordsEquivalence(t *testing.T) {
	dir := t.TempDir()
	now := float64(time.Now().Unix())
	histPath := filepath.Join(dir, "history.jsonl")
	jobsDir := filepath.Join(dir, "jobs")
	if err := os.MkdirAll(jobsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	month := time.Unix(int64(now), 0).UTC().Format("2006-01")
	jpath := filepath.Join(jobsDir, month+".jsonl")

	var hbuf, jbuf bytes.Buffer
	// Write > 150 KiB so seek activates, including:
	// - old entries before since
	// - entries present in both jobs/*.jsonl and history.jsonl (must be deduped)
	// - entries only in history.jsonl with waiting + ended (must be rebuilt with wk)
	// - entries with escaped JSON strings in id (must fall back safely)
	since := now - 3600
	for i := 0; i < 2000; i++ {
		t := now - 7200 + float64(i)*3.6
		id := fmt.Sprintf("ID-%04d", i)
		if i == 1950 {
			id = `esc"id`
		}
		if i == 1960 {
			id = `hist"only`
		}
		idJSON, _ := json.Marshal(id)
		fmt.Fprintf(&hbuf, `{"agent":"a","cores":2,"event":"waiting","id":%s,"kind":"cores","label":"lbl","mem":1048576,"time":%.1f}`+"\n", idJSON, t-10)
		fmt.Fprintf(&hbuf, `{"agent":"a","code":0,"cores":2,"event":"ended","id":%s,"label":"lbl","mem":1048576,"run":5,"time":%.1f,"wait":10}`+"\n", idJSON, t)
		if i != 1960 && i%10 != 0 {
			fmt.Fprintf(&jbuf, `{"as":"a","c":2,"id":%s,"lb":"lbl","m":1048576,"r":5,"t":%.1f,"v":1,"w":10,"wk":"cores","x":0}`+"\n", idJSON, t)
		}
	}
	if err := os.WriteFile(histPath, hbuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(jpath, jbuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	oldHist, oldState, oldNow := HistoryFile, StateFile, nowFn
	HistoryFile = histPath
	StateFile = filepath.Join(dir, "state.json")
	nowFn = func() float64 { return now }
	t.Cleanup(func() { HistoryFile, StateFile, nowFn = oldHist, oldState, oldNow })

	got := loadCoordJobRecords(since)

	// Compute reference using full unoptimized linear reads + jobsFromHistory.
	refJobs := linearReadJSONL(t, jpath, "t", since)
	refSeen := map[string]bool{}
	for _, r := range refJobs {
		refSeen[str(r["id"])] = true
	}
	refHist := linearReadJSONL(t, histPath, "time", since)
	want := append([]map[string]any(nil), refJobs...)
	for _, r := range jobsFromHistory(refHist) {
		if !refSeen[str(r["id"])] {
			want = append(want, r)
		}
	}

	if len(got) != len(want) {
		t.Fatalf("loadCoordJobRecords count=%d, want %d", len(got), len(want))
	}
	gotByID := map[string]map[string]any{}
	for _, r := range got {
		gotByID[str(r["id"])] = r
	}
	for _, w := range want {
		id := str(w["id"])
		g, ok := gotByID[id]
		if !ok {
			t.Fatalf("missing id %q in loadCoordJobRecords", id)
		}
		if str(g["wk"]) != str(w["wk"]) {
			t.Fatalf("id %q: wk=%q, want %q", id, str(g["wk"]), str(w["wk"]))
		}
	}
	if _, ok := gotByID[`esc"id`]; !ok {
		t.Fatal(`missing escaped job id esc"id`)
	}
	if _, ok := gotByID[`hist"only`]; !ok {
		t.Fatal(`missing history-only escaped job id hist"only`)
	}
}

func Test10WH_PeaksStreamingEquivalence(t *testing.T) {
	fx := build10WHFixtures(t)
	oldHist, oldNow := HistoryFile, nowFn
	HistoryFile = fx.histPath
	nowFn = func() float64 { return fx.now }
	t.Cleanup(func() { HistoryFile, nowFn = oldHist, oldNow })

	// Compare streaming cmdHistory --peaks against peaks(readHistory(...)).
	prefix := "test:"
	sinceSec := 10 * 86400.0
	want := peaks(readHistory(fx.now-sinceSec, fx.histPath), prefix, 15)

	stdoutBuf, _ := captureOutput(t)
	if err := cmdHistory(&Args{Action: "history", Peaks: &prefix, Since: &sinceSec, Last: 15, JSON: true}); err != nil {
		t.Fatal(err)
	}
	var got map[string]map[string]any
	if err := json.Unmarshal(stdoutBuf.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal cmdHistory --peaks JSON: %v\n%s", err, stdoutBuf.String())
	}
	wantJSON, _ := json.Marshal(want)
	gotJSON, _ := json.Marshal(got)
	if !bytes.Equal(wantJSON, gotJSON) {
		t.Fatalf("streaming peaks mismatch:\ngot:  %s\nwant: %s", gotJSON, wantJSON)
	}

	// Verify readHistoryFn test override is still respected!
	oldReadHistory := readHistoryFn
	calledOverride := false
	readHistoryFn = func(float64, string) []map[string]any {
		calledOverride = true
		return []map[string]any{
			{"event": "ended", "label": "override:job", "mem": float64(2 * GiB), "mem_peak": float64(GiB), "code": 0.0, "time": fx.now},
		}
	}
	t.Cleanup(func() { readHistoryFn = oldReadHistory })

	stdoutBuf.Reset()
	ovPrefix := "override:"
	if err := cmdHistory(&Args{Action: "history", Peaks: &ovPrefix, Since: &sinceSec, JSON: true}); err != nil {
		t.Fatal(err)
	}
	if !calledOverride {
		t.Fatal("cmdHistory --peaks ignored readHistoryFn override")
	}
	if !strings.Contains(stdoutBuf.String(), `"override:job"`) {
		t.Fatalf("expected override:job in peaks output, got: %s", stdoutBuf.String())
	}
}

func Test10WH_GitDirsEquivalence(t *testing.T) {
	repoSubdir, wtSubdir, wantRepo, wantWT := setupGitRepoAndWorktree(t)

	// 1. Normal repo (root + nested subdir).
	if got := agentForCwd(repoSubdir); got != wantRepo {
		t.Fatalf("normal repo agentForCwd = %q, want %q", got, wantRepo)
	}
	if got := gitRepo(repoSubdir); got != wantRepo {
		t.Fatalf("normal repo gitRepo = %q, want %q", got, wantRepo)
	}

	// 2. Linked worktree (nested subdir).
	if got := agentForCwd(wtSubdir); got != wantWT {
		t.Fatalf("worktree agentForCwd = %q, want %q", got, wantWT)
	}
	if got := gitRepo(wtSubdir); got != wantRepo {
		t.Fatalf("worktree gitRepo = %q, want %q", got, wantRepo)
	}

	// 3. Simulated submodule (.git file pointing to relative gitdir without commondir).
	subRoot := t.TempDir()
	parentDir := filepath.Join(subRoot, "parent-repo")
	modGitDir := filepath.Join(parentDir, ".git", "modules", "my-sub")
	subWork := filepath.Join(parentDir, "deps", "my-sub", "pkg")
	if err := os.MkdirAll(modGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modGitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(subWork, 0o755); err != nil {
		t.Fatal(err)
	}
	subTop := filepath.Join(parentDir, "deps", "my-sub")
	if err := os.WriteFile(filepath.Join(subTop, ".git"), []byte("gitdir: ../../.git/modules/my-sub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := agentForCwd(subWork); got != "my-sub" {
		t.Fatalf("submodule agentForCwd = %q, want my-sub", got)
	}
	if got := gitRepo(subWork); got != "my-sub" {
		t.Fatalf("submodule gitRepo = %q, want my-sub", got)
	}

	// 4. Non-git directory.
	nonGit := filepath.Join(t.TempDir(), "plain-folder")
	if err := os.MkdirAll(nonGit, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := agentForCwd(nonGit); got != "plain-folder" {
		t.Fatalf("non-git agentForCwd = %q, want plain-folder", got)
	}
	if got := gitRepo(nonGit); got != "plain-folder" {
		t.Fatalf("non-git gitRepo = %q, want plain-folder", got)
	}

	// 5. Symlinked subdir outside repo resolves to physical repo/worktree.
	aliasDir := filepath.Join(t.TempDir(), "repo-alias")
	if err := os.Symlink(repoSubdir, aliasDir); err == nil {
		if got := agentForCwd(aliasDir); got != wantRepo {
			t.Fatalf("symlink agentForCwd = %q, want %q", got, wantRepo)
		}
		if got := gitRepo(aliasDir); got != wantRepo {
			t.Fatalf("symlink gitRepo = %q, want %q", got, wantRepo)
		}
	}

	// 6. Bare repository (root and objects/pack), including nested inside another repo.
	outerBareParent := t.TempDir()
	outerRepo := filepath.Join(outerBareParent, "outer-repo")
	if err := os.MkdirAll(outerRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	initGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
		}
	}
	initGit(outerRepo, "init", "-q")
	nestedBare := filepath.Join(outerRepo, "sub", "inner-bare.git")
	if err := os.MkdirAll(nestedBare, 0o755); err != nil {
		t.Fatal(err)
	}
	initGit(nestedBare, "init", "-q", "--bare")
	packDir := filepath.Join(nestedBare, "objects", "pack")
	if err := os.MkdirAll(packDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := gitRepo(nestedBare); got != "inner-bare" {
		t.Fatalf("bare root gitRepo = %q, want inner-bare", got)
	}
	if got := gitRepo(packDir); got != "inner-bare" {
		t.Fatalf("bare pack gitRepo = %q, want inner-bare", got)
	}
	if got := agentForCwd(packDir); got != "pack" {
		t.Fatalf("bare pack agentForCwd = %q, want pack", got)
	}

	// 7. GIT_DIR override falls back to git.
	mainGitDir := filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(repoSubdir))), ".git")
	t.Setenv("GIT_DIR", mainGitDir)
	if got := gitRepo(nonGit); got != wantRepo {
		t.Fatalf("GIT_DIR fallback gitRepo = %q, want %q", got, wantRepo)
	}
}

func Test10WH_ValidateSkipsDefaultAgentForReadOnlyCommands(t *testing.T) {
	t.Setenv("AGENT_COORD_AS", "sentinel-agent")
	noAgentCmds := [][]string{
		{"status"},
		{"history"},
		{"alerts"},
		{"agents"},
		{"why", "L1"},
		{"report"},
		{"jobs"},
		{"serve"},
		{"delegate", "status"},
		{"replay", "history.jsonl"},
	}
	for _, argv := range noAgentCmds {
		a, err := parseArgs(argv)
		if err != nil {
			t.Fatalf("parseArgs(%v): %v", argv, err)
		}
		if err := validate(a); err != nil {
			t.Fatalf("validate(%v): %v", argv, err)
		}
		if a.Agent != "" {
			t.Errorf("validate(%v) populated a.Agent=%q, want empty", argv, a.Agent)
		}
	}

	// Commands that DO need a.Agent must still populate it.
	needAgentCmds := [][]string{
		{"check", "--cores=1", "--mem=1G"},
		{"send", "--to=all", "hi"},
		{"inbox"},
		{"lock", "--reason", "bench", "gpu"},
	}
	for _, argv := range needAgentCmds {
		a, err := parseArgs(argv)
		if err != nil {
			t.Fatalf("parseArgs(%v): %v", argv, err)
		}
		if err := validate(a); err != nil {
			t.Fatalf("validate(%v): %v", argv, err)
		}
		if a.Agent != "sentinel-agent" {
			t.Errorf("validate(%v) a.Agent=%q, want sentinel-agent", argv, a.Agent)
		}
	}
}

func Test10WH_CommandOutputGrandchildTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix process-group timeout test")
	}
	// Spawn a shell that forks a background grandchild inheriting stdout/stderr
	// for 5 seconds. Without process-group kill + WaitDelay, Output() hangs for
	// the full 5s even though the timeout is 300ms.
	timeout := 300 * time.Millisecond
	start := time.Now()
	_, err := commandOutput([]string{"sh", "-c", "(sleep 5) & echo started; sleep 5"}, timeout)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected timeout error from commandOutput")
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("commandOutput hung for %v (timeout was %v); grandchild leaked stdout!", elapsed, timeout)
	}

	// Verify early-exit parent (zombie) with lingering grandchild holding stdout.
	start = time.Now()
	_, err = commandOutput([]string{"sh", "-c", "(sleep 5) & echo early"}, timeout)
	elapsed = time.Since(start)
	if err == nil {
		t.Fatal("expected timeout error when grandchild holds stdout after parent exit")
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("commandOutput hung for %v on zombie-parent grandchild leak (timeout was %v)", elapsed, timeout)
	}

	// Verify runOutput as well.
	start = time.Now()
	_, err = runOutput(timeout, "", "sh", "-c", "(sleep 5) & echo started; sleep 5")
	elapsed = time.Since(start)
	if err == nil {
		t.Fatal("expected timeout error from runOutput")
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("runOutput hung for %v (timeout was %v); grandchild leaked stdout!", elapsed, timeout)
	}
}

func Test10WH_CheckHostSlowAndDropped(t *testing.T) {
	stdoutBuf, _ := captureOutput(t)
	saved := commandOutput
	t.Cleanup(func() { commandOutput = saved })

	var mu sync.Mutex
	seenArgvs := map[string][]string{}
	commandOutput = func(argv []string, _ time.Duration) (string, error) {
		host := argv[len(argv)-2]
		mu.Lock()
		seenArgvs[host] = append([]string(nil), argv...)
		mu.Unlock()
		switch host {
		case "fast-ok":
			return `{"ok":true,"reason":null,"free":{"cores":8,"mem":17179869184},"queue":0}` + "\n", nil
		case "slow-ok":
			time.Sleep(80 * time.Millisecond)
			return `{"ok":true,"reason":null,"free":{"cores":12,"mem":17179869184},"queue":0}` + "\n", nil
		case "blackhole":
			time.Sleep(120 * time.Millisecond)
			return "", errors.New("Connection closed by remote host (ServerAlive timeout)")
		default:
			return "", errors.New("ssh: connect to host unreachable: Operation timed out")
		}
	}

	a, err := parseArgs([]string{"check", "--cores=2", "--mem=4G", "--json", "--hosts", "blackhole,fast-ok,unreachable,slow-ok"})
	if err != nil {
		t.Fatal(err)
	}
	if err := validate(a); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	code, err := cmdCheck(a)
	elapsed := time.Since(start)
	if err != nil || code != 0 {
		t.Fatalf("cmdCheck code=%d err=%v", code, err)
	}
	// All 4 hosts must be probed concurrently, not serially (max ~120ms, not 200ms+).
	if elapsed > 2*time.Second {
		t.Fatalf("checkHosts took %v, expected parallel execution", elapsed)
	}

	// Verify SSH keepalive flags are passed on every remote host.
	for _, host := range []string{"fast-ok", "slow-ok", "blackhole", "unreachable"} {
		joined := strings.Join(seenArgvs[host], " ")
		if !strings.Contains(joined, "-o ServerAliveInterval=3") || !strings.Contains(joined, "-o ServerAliveCountMax=2") {
			t.Fatalf("host %s missing SSH keepalive options: %s", host, joined)
		}
	}

	var results []hostCheck
	if err := json.Unmarshal(stdoutBuf.Bytes(), &results); err != nil {
		t.Fatalf("unmarshal check --hosts JSON: %v", err)
	}
	if len(results) != 4 {
		t.Fatalf("got %d results, want 4", len(results))
	}
	if results[0].Host != "slow-ok" || !results[0].OK {
		t.Fatalf("expected slow-ok (12 cores) first, got %+v", results[0])
	}
	if results[1].Host != "fast-ok" || !results[1].OK {
		t.Fatalf("expected fast-ok (8 cores) second, got %+v", results[1])
	}
	errHosts := []string{results[2].Host, results[3].Host}
	sort.Strings(errHosts)
	if strings.Join(errHosts, ",") != "blackhole,unreachable" {
		t.Fatalf("expected dropped hosts last, got %v", errHosts)
	}
	if results[2].Error == "" || results[3].Error == "" {
		t.Fatalf("expected error messages on dropped hosts: %+v %+v", results[2], results[3])
	}
}

func Test10WH_ExtractJSONRawHelpers(t *testing.T) {
	// Float extraction edge cases.
	floatCases := []struct {
		line   string
		key    []byte
		want   float64
		wantOK bool
	}{
		{`{"time":1700000123.5,"event":"ended"}`, timeKeyJSON, 1700000123.5, true},
		{`{"event":"ended","time":1700000000}`, timeKeyJSON, 1700000000, true},
		{`{"t":-12.25,"id":"x"}`, tKeyJSON, -12.25, true},
		{`{"t":1.7e9,"id":"x"}`, tKeyJSON, 1.7e9, true},
		{`{"label":"foo \"time\":0","time":1700000001}`, timeKeyJSON, 1700000001, true},
		{`{"start_time":1,"time":1700000002}`, timeKeyJSON, 1700000002, true},
		{`{"nested":{"time":1},"time":1700000003}`, timeKeyJSON, 1700000003, true},
		{`{"nested":{"time":1},"time" :1700000003}`, timeKeyJSON, 1700000003, true},
		{`{"time" : 1700000004}`, timeKeyJSON, 1700000004, true},
		{`{"nested":{"time":1}}`, timeKeyJSON, 0, false},
		// Duplicate top-level key (even with whitespace before colon) -> ok=false.
		{`{"time":1,"time" :2}`, timeKeyJSON, 0, false},
		// Escaped top-level key -> ok=false.
		{`{"\u0074ime":1700000005}`, timeKeyJSON, 0, false},
		// Non-numeric / corrupt value -> ok=false.
		{`{"time":"not-a-number"}`, timeKeyJSON, 0, false},
		{`{"time":123abc}`, timeKeyJSON, 0, false},
		{`{"time":0,INVALID}`, timeKeyJSON, 0, false},
	}
	for _, tc := range floatCases {
		got, ok := extractJSONFloat([]byte(tc.line), tc.key)
		if ok != tc.wantOK || (ok && got != tc.want) {
			t.Errorf("extractJSONFloat(%q, %q) = (%v, %v), want (%v, %v)", tc.line, tc.key, got, ok, tc.want, tc.wantOK)
		}
	}

	// String extraction edge cases.
	strCases := []struct {
		line   string
		key    []byte
		want   string
		wantOK bool
	}{
		{`{"id":"L000123","event":"ended"}`, idKeyJSON, "L000123", true},
		{`{"event":"ended","id":"abc-99"}`, idKeyJSON, "abc-99", true},
		{`{"nested":{"id":"a"},"id":"b"}`, idKeyJSON, "b", true},
		{`{"nested":{"id":"a"},"id" :"b"}`, idKeyJSON, "b", true},
		{`{"nested":{"id":"a"}}`, idKeyJSON, "", false},
		// Escaped quote / backslash -> must return ok=false to fall back to json.Unmarshal.
		{`{"id":"esc\"quote","event":"ended"}`, idKeyJSON, "", false},
		{`{"id":"back\\slash","event":"ended"}`, idKeyJSON, "", false},
		// Duplicate top-level key -> ok=false.
		{`{"id":"a","id" :"b"}`, idKeyJSON, "", false},
		// Escaped top-level key -> ok=false.
		{`{"\u0069d":"a"}`, idKeyJSON, "", false},
		// Non-string value -> ok=false.
		{`{"id":12345}`, idKeyJSON, "", false},
	}
	for _, tc := range strCases {
		got, ok := extractJSONString([]byte(tc.line), tc.key)
		if ok != tc.wantOK || (ok && string(got) != tc.want) {
			t.Errorf("extractJSONString(%q, %q) = (%q, %v), want (%q, %v)", tc.line, tc.key, string(got), ok, tc.want, tc.wantOK)
		}
	}
}
