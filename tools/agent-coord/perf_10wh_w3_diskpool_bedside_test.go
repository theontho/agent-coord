package main

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

// -----------------------------------------------------------------------------
// Reference helpers (naive linear implementations for equivalence verification)
// -----------------------------------------------------------------------------

func refReadBedsideJobFile(path string, since float64) ([]BedsideJobRecord, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var r io.Reader = f
	if strings.HasSuffix(path, ".gz") {
		gz, err := gzip.NewReader(f)
		if err != nil {
			return nil, err
		}
		defer gz.Close()
		r = gz
	}
	var out []BedsideJobRecord
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec BedsideJobRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue
		}
		if rec.LeaseID() == "" && rec.Label == "" && rec.End == 0 {
			continue
		}
		if float64(rec.End) < since {
			continue
		}
		out = append(out, rec)
	}
	return out, nil
}

func refMergeBedsideJobs(own []map[string]any, ds *BedsideJobsDataset) (merged []map[string]any, added int, enriched int) {
	merged = make([]map[string]any, len(own))
	byID := map[string]int{}
	for i, r := range own {
		cp := make(map[string]any, len(r))
		for k, v := range r {
			cp[k] = v
		}
		merged[i] = cp
		if id := str(cp["id"]); id != "" {
			byID[id] = i
		}
	}
	if ds == nil || len(ds.Records) == 0 {
		return merged, 0, 0
	}
	seenBedside := map[string]bool{}
	for _, b := range ds.Records {
		id := b.LeaseID()
		if id != "" {
			if seenBedside[id] {
				continue
			}
			seenBedside[id] = true
		}
		if idx, exists := byID[id]; exists && id != "" {
			dst := merged[idx]
			brec := bedsideJobToCoordRecord(b)
			changed := false
			for _, key := range []string{"ew", "ewc", "ewg", "wa", "cost", "cur", "gm", "gu", "rb", "wb", "ps"} {
				if !has(dst, key) && has(brec, key) {
					dst[key] = brec[key]
					changed = true
				}
			}
			if changed {
				enriched++
			}
			continue
		}
		rec := bedsideJobToCoordRecord(b)
		if id != "" {
			byID[id] = len(merged)
		}
		merged = append(merged, rec)
		added++
	}
	return merged, added, enriched
}

func refLoadCoordJobRecords(since float64, jobsDir, histPath string) []map[string]any {
	var records []map[string]any
	month := time.Unix(int64(since), 0).UTC().Format("2006-01")
	if since < 0 {
		month = time.Unix(0, 0).UTC().Format("2006-01")
	}
	paths, _ := filepath.Glob(filepath.Join(jobsDir, "*.jsonl*"))
	for _, p := range paths {
		name := strings.SplitN(filepath.Base(p), ".", 2)[0]
		if !monthPattern.MatchString(name) || name < month {
			continue
		}
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		var r io.Reader = f
		if strings.HasSuffix(p, ".gz") {
			gz, err := gzip.NewReader(f)
			if err != nil {
				f.Close()
				continue
			}
			r = gz
			defer gz.Close()
		}
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
		for sc.Scan() {
			var rec map[string]any
			if json.Unmarshal(sc.Bytes(), &rec) != nil || rec == nil {
				continue
			}
			if numOr(rec, "t", 0) >= since {
				records = append(records, rec)
			}
		}
		f.Close()
	}
	seen := map[string]bool{}
	for _, r := range records {
		seen[str(r["id"])] = true
	}
	var histEvents []map[string]any
	for _, name := range historyFiles(histPath) {
		rc, err := openHistoryFile(name)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(rc)
		sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
		for sc.Scan() {
			var e map[string]any
			if json.Unmarshal(sc.Bytes(), &e) == nil && e != nil && numOr(e, "time", 0) >= since {
				if e["event"] == "ended" || e["event"] == "waiting" {
					histEvents = append(histEvents, e)
				}
			}
		}
		rc.Close()
	}
	for _, r := range jobsFromHistory(histEvents) {
		if !seen[str(r["id"])] {
			records = append(records, r)
		}
	}
	return records
}

// -----------------------------------------------------------------------------
// Dataset generators for benchmarks
// -----------------------------------------------------------------------------

func createDiskTree(tb testing.TB, dir string, dirs, filesPerDir, fileBytes int) {
	tb.Helper()
	payload := make([]byte, fileBytes)
	for i := range payload {
		payload[i] = byte('a' + (i % 26))
	}
	for d := 0; d < dirs; d++ {
		sub := filepath.Join(dir, fmt.Sprintf("d%03d", d))
		if err := os.MkdirAll(sub, 0o700); err != nil {
			tb.Fatal(err)
		}
		for f := 0; f < filesPerDir; f++ {
			p := filepath.Join(sub, fmt.Sprintf("f%04d.o", f))
			if err := os.WriteFile(p, payload, 0o600); err != nil {
				tb.Fatal(err)
			}
		}
	}
}

func fsTotalBytesForBench(tb testing.TB, dir string) (int64, bool) {
	tb.Helper()
	if runtime.GOOS == "windows" {
		return 0, false
	}
	out, err := exec.Command("df", "-k", dir).Output()
	if err != nil {
		return 0, false
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) < 2 {
		return 0, false
	}
	fields := strings.Fields(lines[len(lines)-1])
	if len(fields) < 2 {
		return 0, false
	}
	kb, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || kb <= 0 {
		return 0, false
	}
	return kb * 1024, true
}

func writeBedsideBenchFile(tb testing.TB, path string, n int, baseEnd int64, step int64) {
	tb.Helper()
	f, err := os.Create(path)
	if err != nil {
		tb.Fatal(err)
	}
	bw := bufio.NewWriterSize(f, 256*1024)
	for i := 0; i < n; i++ {
		endTS := baseEnd + int64(i)*step
		startTS := endTS - 45
		fmt.Fprintf(bw,
			`{"v":1,"lease":"L%06d","unit":"ac-L%06d.scope","label":"go test","as":"worker-%d","repo":"/src/repo-%d","locks":"gpu","start":%d,"end":%d,"wall":45,"res_cores":4,"res_mem":8589934592,"cpu_user_s":82.4,"cpu_sys_s":6.1,"cpu_seen_s":88.5,"cores_avg":1.97,"cores_p95":3.1,"cores_max":3.8,"mem_peak":1073741824,"mem_avg":536870912,"io_r":1048576,"io_w":524288,"psi_cpu_s":0.4,"psi_mem_s":0.1,"psi_io_s":0.2,"vram_peak":2147483648,"sm_avg":42.5,"gpu_active_s":30.0,"e_cpu_wh":1.23,"e_gpu_wh":2.34,"e_wh":3.57,"cost":0.0012,"currency":"$"}`+"\n",
			i, i, i%8, i%4, startTS, endTS)
	}
	if err := bw.Flush(); err != nil {
		f.Close()
		tb.Fatal(err)
	}
	if err := f.Close(); err != nil {
		tb.Fatal(err)
	}
}

func setupCoordJobsAndHistory(tb testing.TB, nJobs int, legacyEvery int) (stateDir string, nowTS float64) {
	tb.Helper()
	stateDir = tb.TempDir()
	jobsDir := filepath.Join(stateDir, "jobs")
	if err := os.MkdirAll(jobsDir, 0o700); err != nil {
		tb.Fatal(err)
	}
	// Anchor at real wall clock so useMtimeSkip behaves realistically.
	now := time.Now().UTC().Truncate(time.Second)
	nowTS = float64(now.Unix())
	startTS := nowTS - 25*86400
	step := (nowTS - startTS) / float64(nJobs)

	// Open monthly job files on demand.
	jobFiles := map[string]*bufio.Writer{}
	jobClosers := []*os.File{}
	getJobWriter := func(ts float64) *bufio.Writer {
		m := time.Unix(int64(ts), 0).UTC().Format("2006-01")
		if bw, ok := jobFiles[m]; ok {
			return bw
		}
		f, err := os.Create(filepath.Join(jobsDir, m+".jsonl"))
		if err != nil {
			tb.Fatal(err)
		}
		jobClosers = append(jobClosers, f)
		bw := bufio.NewWriterSize(f, 256*1024)
		jobFiles[m] = bw
		return bw
	}

	// Split history into 2 rotated .zst archives (older thirds) + active history.jsonl (newest third).
	histBase := filepath.Join(stateDir, "history.jsonl")
	writeZst := func(path string, fromIdx, toIdx int, mtime time.Time) {
		f, err := os.Create(path)
		if err != nil {
			tb.Fatal(err)
		}
		enc, err := zstd.NewWriter(f)
		if err != nil {
			f.Close()
			tb.Fatal(err)
		}
		bw := bufio.NewWriterSize(enc, 256*1024)
		for i := fromIdx; i < toIdx; i++ {
			ts := startTS + float64(i)*step
			id := fmt.Sprintf("L%06d", i)
			fmt.Fprintf(bw, `{"time":%.1f,"event":"waiting","id":"%s","kind":"cores","agent":"a%d","label":"build"}`+"\n", ts-55, id, i%4)
			fmt.Fprintf(bw, `{"time":%.1f,"event":"started","id":"%s","agent":"a%d","label":"build","wait":10}`+"\n", ts-45, id, i%4)
			fmt.Fprintf(bw, `{"time":%.1f,"event":"ended","id":"%s","agent":"a%d","label":"build","cores":4,"mem":8589934592,"wait":10,"run":45,"code":0,"mem_peak":1073741824,"cores_peak":2.4}`+"\n", ts, id, i%4)
		}
		if err := bw.Flush(); err != nil {
			tb.Fatal(err)
		}
		if err := enc.Close(); err != nil {
			tb.Fatal(err)
		}
		if err := f.Close(); err != nil {
			tb.Fatal(err)
		}
		_ = os.Chtimes(path, mtime, mtime)
	}

	third := nJobs / 3
	writeZst(histBase+".2.zst", 0, third, time.Unix(int64(startTS+float64(third)*step), 0))
	writeZst(histBase+".1.zst", third, 2*third, time.Unix(int64(startTS+float64(2*third)*step), 0))

	hf, err := os.Create(histBase)
	if err != nil {
		tb.Fatal(err)
	}
	hbw := bufio.NewWriterSize(hf, 256*1024)
	for i := 2 * third; i < nJobs; i++ {
		ts := startTS + float64(i)*step
		id := fmt.Sprintf("L%06d", i)
		fmt.Fprintf(hbw, `{"time":%.1f,"event":"waiting","id":"%s","kind":"cores","agent":"a%d","label":"build"}`+"\n", ts-55, id, i%4)
		fmt.Fprintf(hbw, `{"time":%.1f,"event":"started","id":"%s","agent":"a%d","label":"build","wait":10}`+"\n", ts-45, id, i%4)
		fmt.Fprintf(hbw, `{"time":%.1f,"event":"ended","id":"%s","agent":"a%d","label":"build","cores":4,"mem":8589934592,"wait":10,"run":45,"code":0,"mem_peak":1073741824,"cores_peak":2.4}`+"\n", ts, id, i%4)
	}
	if err := hbw.Flush(); err != nil {
		tb.Fatal(err)
	}
	if err := hf.Close(); err != nil {
		tb.Fatal(err)
	}

	for i := 0; i < nJobs; i++ {
		if legacyEvery > 0 && i%legacyEvery == 0 {
			continue // legacy lease present only in history
		}
		ts := startTS + float64(i)*step
		bw := getJobWriter(ts)
		fmt.Fprintf(bw,
			`{"v":1,"id":"L%06d","t":%.1f,"as":"a%d","lb":"build","repo":"agent-coord","c":4,"m":8589934592,"xp":300,"w":10,"wk":"cores","r":45,"x":0,"mu":1073741824,"cps":2.4,"src":"cg","cu":80.1,"cs":5.3,"mp":1073741824,"rb":1048576,"wb":524288,"ca":1.89,"cp":2.4,"ew":1.234,"wa":98.3}`+"\n",
			i, ts, i%4)
	}
	for _, bw := range jobFiles {
		if err := bw.Flush(); err != nil {
			tb.Fatal(err)
		}
	}
	for _, f := range jobClosers {
		if err := f.Close(); err != nil {
			tb.Fatal(err)
		}
	}
	return stateDir, nowTS
}

// -----------------------------------------------------------------------------
// Benchmarks (10WH Wave 3 PR #6)
// -----------------------------------------------------------------------------

func Benchmark10WHW3_DiskSlotQuotaHit(b *testing.B) {
	slotDir := b.TempDir()
	// 50 dirs x 100 files = 5,000 files (~20 MiB allocated).
	createDiskTree(b, slotDir, 50, 100, 4096)

	b.Run("SharedFS_OverQuota_EarlyStop", func(b *testing.B) {
		// 512 KiB quota on a 20 MiB directory: fallback walk can stop after ~120 files.
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if !diskSlotQuotaHit(slotDir, 512*1024) {
				b.Fatal("expected quota hit")
			}
		}
	})

	b.Run("DedicatedFS_StatfsFastPath", func(b *testing.B) {
		fsTotal, ok := fsTotalBytesForBench(b, slotDir)
		if !ok {
			b.Skip("could not read filesystem total bytes")
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_ = diskSlotQuotaHit(slotDir, fsTotal)
		}
	})
}

func Benchmark10WHW3_ReloadDiskPool_PickDiskSlot(b *testing.B) {
	b.Run("NoPool_DiskPoolStatus", func(b *testing.B) {
		dir := b.TempDir()
		c := newCoordinator(filepath.Join(dir, "state.json"), Options{
			HistoryFile:  filepath.Join(dir, "history.jsonl"),
			Capacity:     func() (float64, int64) { return 8, 64 * GiB },
			JobTelemetry: ptr(false),
		})
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_ = c.diskPoolStatus()
		}
	})

	b.Run("WithPool_ReloadUnchanged", func(b *testing.B) {
		dir := b.TempDir()
		poolDir := filepath.Join(dir, "pool")
		slots := make([]*DiskSlot, 8)
		for i := range slots {
			p := filepath.Join(poolDir, fmt.Sprintf("slot%d", i+1))
			if err := os.MkdirAll(p, 0o700); err != nil {
				b.Fatal(err)
			}
			slots[i] = &DiskSlot{Name: fmt.Sprintf("slot%d", i+1), Path: p, Size: 50 * GiB, State: "free"}
		}
		raw, _ := json.MarshalIndent(DiskPoolState{FS: "btrfs", Path: poolDir, Mount: poolDir, Slots: slots}, "", "  ")
		if err := os.WriteFile(filepath.Join(poolDir, "pool.json"), raw, 0o644); err != nil {
			b.Fatal(err)
		}
		ptrRaw, _ := json.Marshal(diskPoolPointer{Path: poolDir})
		if err := os.WriteFile(filepath.Join(dir, "disk-pool.json"), ptrRaw, 0o644); err != nil {
			b.Fatal(err)
		}
		c := newCoordinator(filepath.Join(dir, "state.json"), Options{
			HistoryFile:  filepath.Join(dir, "history.jsonl"),
			Capacity:     func() (float64, int64) { return 8, 64 * GiB },
			JobTelemetry: ptr(false),
		})
		c.reloadDiskPool()
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			c.reloadDiskPool()
		}
	})

	b.Run("WithPool_PickSlotQueue64", func(b *testing.B) {
		dir := b.TempDir()
		poolDir := filepath.Join(dir, "pool")
		slots := make([]*DiskSlot, 8)
		for i := range slots {
			p := filepath.Join(poolDir, fmt.Sprintf("slot%d", i+1))
			if err := os.MkdirAll(p, 0o700); err != nil {
				b.Fatal(err)
			}
			slots[i] = &DiskSlot{Name: fmt.Sprintf("slot%d", i+1), Path: p, Size: 50 * GiB, State: "held", Lease: fmt.Sprintf("H%d", i), Agent: "a"}
		}
		raw, _ := json.MarshalIndent(DiskPoolState{FS: "btrfs", Path: poolDir, Mount: poolDir, Slots: slots}, "", "  ")
		if err := os.WriteFile(filepath.Join(poolDir, "pool.json"), raw, 0o644); err != nil {
			b.Fatal(err)
		}
		ptrRaw, _ := json.Marshal(diskPoolPointer{Path: poolDir})
		if err := os.WriteFile(filepath.Join(dir, "disk-pool.json"), ptrRaw, 0o644); err != nil {
			b.Fatal(err)
		}
		c := newCoordinator(filepath.Join(dir, "state.json"), Options{
			HistoryFile:  filepath.Join(dir, "history.jsonl"),
			Capacity:     func() (float64, int64) { return 8, 64 * GiB },
			JobTelemetry: ptr(false),
		})
		c.reloadDiskPool()
		for _, s := range c.State.DiskPool.Slots {
			s.State = "held"
		}
		queue := make([]*Lease, 64)
		for i := range queue {
			queue[i] = &Lease{ID: fmt.Sprintf("W%d", i), DiskSlotSize: 40 * GiB}
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			for _, req := range queue {
				_, _ = c.pickDiskSlot(req)
			}
		}
	})
}

func Benchmark10WHW3_BedsideJobs(b *testing.B) {
	dir := b.TempDir()
	path := filepath.Join(dir, "2026-11.jsonl")
	const totalLines = 50000
	baseEnd := int64(1762000000)
	step := int64(52) // 50,000 * 52s ~= 30.1 days
	writeBedsideBenchFile(b, path, totalLines, baseEnd, step)
	lastEnd := baseEnd + int64(totalLines-1)*step

	b.Run("ReadFile_Full30d_50k", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			recs, err := readBedsideJobFile(path, 0)
			if err != nil || len(recs) != totalLines {
				b.Fatalf("len=%d err=%v", len(recs), err)
			}
		}
	})

	b.Run("ReadFile_Since1h_50k", func(b *testing.B) {
		since := float64(lastEnd - 3600)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			recs, err := readBedsideJobFile(path, since)
			if err != nil || len(recs) == 0 {
				b.Fatalf("len=%d err=%v", len(recs), err)
			}
		}
	})

	// Prepare merge dataset: 10,000 own records, 10,000 bedside records (9,500 already complete, 500 needing enrichment, 500 new).
	const nOwn = 10000
	own := make([]map[string]any, nOwn)
	for i := 0; i < nOwn; i++ {
		rec := map[string]any{
			"v": 1.0, "id": fmt.Sprintf("L%06d", i), "t": float64(baseEnd + int64(i)*step),
			"as": "a1", "lb": "go test", "c": 4.0, "m": float64(8 * GiB), "w": 1.0, "r": 45.0,
		}
		if i%20 != 0 {
			// Already has all enrichable telemetry fields.
			rec["ew"] = 3.57
			rec["ewc"] = 1.23
			rec["ewg"] = 2.34
			rec["wa"] = 285.6
			rec["cost"] = 0.0012
			rec["cur"] = "$"
			rec["gm"] = float64(2 * GiB)
			rec["gu"] = 42.5
			rec["rb"] = float64(MiB)
			rec["wb"] = float64(512 * 1024)
			rec["ps"] = map[string]any{"c": []any{0.4, 0.0}}
		}
		own[i] = rec
	}
	vram := int64(2 * GiB)
	sm := 42.5
	cost := 0.0012
	psi := 0.4
	brecs := make([]BedsideJobRecord, nOwn+500)
	for i := range brecs {
		brecs[i] = BedsideJobRecord{
			V: 1, Lease: fmt.Sprintf("L%06d", i), Label: "go test", As: "a1", Repo: "/src/r",
			Start: baseEnd + int64(i)*step - 45, End: baseEnd + int64(i)*step, Wall: 45,
			ResCores: 4, ResMem: float64(8 * GiB), MemPeak: GiB, IOR: MiB, IOW: 512 * 1024,
			PSICPUS: &psi, VRAMPeak: &vram, SMAvg: &sm,
			ECPUWh: 1.23, EGPUWh: 2.34, EWh: 3.57, Cost: &cost, Currency: "$",
		}
	}
	ds := &BedsideJobsDataset{Records: brecs, JobCount: len(brecs)}

	b.Run("MergeJobs_10kOverlap", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			merged, added, enriched := mergeBedsideJobs(own, ds)
			if len(merged) != nOwn+500 || added != 500 || enriched != 500 {
				b.Fatalf("len=%d added=%d enriched=%d", len(merged), added, enriched)
			}
		}
	})

	b.Run("MergeJobs_10kEmptyBedside", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			merged, added, enriched := mergeBedsideJobs(own, nil)
			if len(merged) != nOwn || added != 0 || enriched != 0 {
				b.Fatalf("len=%d added=%d enriched=%d", len(merged), added, enriched)
			}
		}
	})
}

func Benchmark10WHW3_LoadCoordJobRecords(b *testing.B) {
	// 15,000 jobs across 25 days (99.5% in jobs/, 0.5% legacy history-only, 45,000 history lines across .2.zst, .1.zst, active).
	stateDir, nowTS := setupCoordJobsAndHistory(b, 15000, 200)
	oldState, oldHist := StateFile, HistoryFile
	StateFile = filepath.Join(stateDir, "state.json")
	HistoryFile = filepath.Join(stateDir, "history.jsonl")
	b.Cleanup(func() { StateFile, HistoryFile = oldState, oldHist })

	b.Run("Full30d_15k", func(b *testing.B) {
		since := nowTS - 30*86400
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			recs := loadCoordJobRecords(since)
			if len(recs) != 15000 {
				b.Fatalf("got %d records, want 15000", len(recs))
			}
		}
	})

	b.Run("Since1h_15k", func(b *testing.B) {
		since := nowTS - 3600
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			recs := loadCoordJobRecords(since)
			if len(recs) == 0 {
				b.Fatal("expected recent records")
			}
		}
	})
}

// -----------------------------------------------------------------------------
// Equivalence & bad-condition unit tests
// -----------------------------------------------------------------------------

func Test10WHW3_ReadBedsideJobFile_EquivalenceAndBadConditions(t *testing.T) {
	dir := t.TempDir()

	// 1. Large sorted file (> 64 KiB to exercise binary-seek) with interspersed corrupt lines,
	// blank lines, and escaped "end":0 inside label string.
	largePath := filepath.Join(dir, "2026-11.jsonl")
	f, err := os.Create(largePath)
	if err != nil {
		t.Fatal(err)
	}
	baseEnd := int64(1762000000)
	const nLines = 2000
	for i := 0; i < nLines; i++ {
		if i%250 == 10 {
			_, _ = f.WriteString("not valid json {{{ truncated\n")
			_, _ = f.WriteString("   \n")
		}
		endTS := baseEnd + int64(i)*60
		lbl := "go test"
		if i%100 == 5 {
			lbl = `tricky \"end\":0 label`
		}
		fmt.Fprintf(f, `{"v":1,"lease":"L%04d","label":%q,"as":"a","start":%d,"end":%d,"wall":30,"e_wh":1.5}`+"\n",
			i, lbl, endTS-30, endTS)
	}
	// Add a truncated line with no trailing newline at EOF.
	_, _ = f.WriteString(`{"v":1,"lease":"TRUNC","end":`)
	_ = f.Close()

	cutoffs := []float64{
		0,
		float64(baseEnd - 100),
		float64(baseEnd),
		float64(baseEnd + 1),
		float64(baseEnd + 60*500),
		float64(baseEnd+60*500) + 0.5,
		float64(baseEnd + 60*(nLines-1)),
		float64(baseEnd + 60*nLines),
	}
	for _, since := range cutoffs {
		got, err := readBedsideJobFile(largePath, since)
		if err != nil {
			t.Fatalf("since=%.1f: %v", since, err)
		}
		want, err := refReadBedsideJobFile(largePath, since)
		if err != nil {
			t.Fatalf("ref since=%.1f: %v", since, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("large sorted since=%.1f mismatch: got %d recs, want %d recs", since, len(got), len(want))
		}
	}

	// 2. Local out-of-order jitter (±180s) in a > 64 KiB file.
	jitterPath := filepath.Join(dir, "2026-10.jsonl")
	jf, err := os.Create(jitterPath)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1500; i++ {
		jitter := int64((i%7)-3) * 60
		endTS := baseEnd + int64(i)*60 + jitter
		fmt.Fprintf(jf, `{"v":1,"lease":"J%04d","label":"jitter","as":"a","start":%d,"end":%d,"wall":10,"e_wh":0.5}`+"\n",
			i, endTS-10, endTS)
	}
	_ = jf.Close()
	for _, since := range []float64{0, float64(baseEnd + 60*750), float64(baseEnd + 60*1490)} {
		got, err := readBedsideJobFile(jitterPath, since)
		if err != nil {
			t.Fatal(err)
		}
		want, err := refReadBedsideJobFile(jitterPath, since)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("jitter since=%.1f mismatch: got %d, want %d", since, len(got), len(want))
		}
	}

	// 3. Reversed (globally out-of-order) > 64 KiB file: must fall back to full scan and match exact output.
	revPath := filepath.Join(dir, "2026-09.jsonl")
	rf, err := os.Create(revPath)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1500; i >= 0; i-- {
		endTS := baseEnd + int64(i)*60
		fmt.Fprintf(rf, `{"v":1,"lease":"R%04d","label":"rev","as":"a","start":%d,"end":%d,"wall":10,"e_wh":0.5}`+"\n",
			i, endTS-10, endTS)
	}
	_ = rf.Close()
	gotRev, err := readBedsideJobFile(revPath, float64(baseEnd+60*1200))
	if err != nil {
		t.Fatal(err)
	}
	wantRev, err := refReadBedsideJobFile(revPath, float64(baseEnd+60*1200))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotRev, wantRev) {
		t.Fatalf("reversed mismatch: got %d, want %d", len(gotRev), len(wantRev))
	}

	// 4. Empty file and tiny 1-line file.
	emptyPath := filepath.Join(dir, "2026-08.jsonl")
	if err := os.WriteFile(emptyPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if recs, err := readBedsideJobFile(emptyPath, float64(baseEnd)); err != nil || len(recs) != 0 {
		t.Fatalf("empty file: recs=%v err=%v", recs, err)
	}

	// 5. Gzipped and zstd-compressed files.
	gzPath := filepath.Join(dir, "2026-07.jsonl.gz")
	gf, err := os.Create(gzPath)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(gf)
	_, _ = gz.Write([]byte(`{"v":1,"lease":"G1","label":"gz","end":1000}` + "\n" + `{"v":1,"lease":"G2","label":"gz","end":2000}` + "\n"))
	_ = gz.Close()
	_ = gf.Close()
	gotGZ, err := readBedsideJobFile(gzPath, 1500)
	wantGZ, _ := refReadBedsideJobFile(gzPath, 1500)
	if err != nil || !reflect.DeepEqual(gotGZ, wantGZ) {
		t.Fatalf("gz mismatch: got=%+v want=%+v err=%v", gotGZ, wantGZ, err)
	}

	zstPath := filepath.Join(dir, "2026-06.jsonl.zst")
	zf, err := os.Create(zstPath)
	if err != nil {
		t.Fatal(err)
	}
	zw, err := zstd.NewWriter(zf)
	if err != nil {
		zf.Close()
		t.Fatal(err)
	}
	_, _ = zw.Write([]byte(`{"v":1,"lease":"Z1","label":"zst","end":1000}` + "\n" + `{"v":1,"lease":"Z2","label":"zst","end":2500}` + "\n"))
	_ = zw.Close()
	_ = zf.Close()
	gotZst, err := readBedsideJobFile(zstPath, 1500)
	if err != nil || len(gotZst) != 1 || gotZst[0].Lease != "Z2" {
		t.Fatalf("zst mismatch: got=%+v err=%v", gotZst, err)
	}

	// 6. Isolated recent outlier near start of >64 KiB sorted file + duplicate/spaced/escaped/nested keys.
	// Must pass identically on BOTH cold read (index build) and warm read (cached block index).
	outlierPath := filepath.Join(dir, "2026-05.jsonl")
	of, err := os.Create(outlierPath)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1600; i++ {
		if i == 3 {
			// Isolated recent outlier near start of file.
			fmt.Fprintf(of, `{"v":1,"lease":"OUTLIER-START","label":"outlier","as":"a","start":%d,"end":%d,"wall":10}`+"\n",
				baseEnd+60*2000-10, baseEnd+60*2000)
		}
		if i == 1500 {
			// Duplicate key with spacing, escaped key, and nested shadowing.
			fmt.Fprintf(of, `{"v":1,"lease":"DUP-SP","end":0,"end" :%d}`+"\n", baseEnd+60*1900)
			fmt.Fprintf(of, `{"v":1,"lease":"ESC-KEY","end":0,"\u0065nd":%d}`+"\n", baseEnd+60*1901)
			fmt.Fprintf(of, `{"v":1,"lease":"NESTED-END","meta":{"end":0},"end":%d}`+"\n", baseEnd+60*1902)
		}
		endTS := baseEnd + int64(i)*60
		fmt.Fprintf(of, `{"v":1,"lease":"S%04d","label":"sorted","as":"a","start":%d,"end":%d,"wall":10}`+"\n",
			i, endTS-10, endTS)
	}
	_ = of.Close()
	for pass := 0; pass < 2; pass++ {
		for _, since := range []float64{float64(baseEnd + 60*1550), float64(baseEnd + 60*1850)} {
			got, err := readBedsideJobFile(outlierPath, since)
			if err != nil {
				t.Fatalf("pass=%d since=%.1f: %v", pass, since, err)
			}
			want, err := refReadBedsideJobFile(outlierPath, since)
			if err != nil {
				t.Fatalf("ref pass=%d since=%.1f: %v", pass, since, err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("outlier pass=%d since=%.1f mismatch: got %d recs, want %d recs", pass, since, len(got), len(want))
			}
		}
	}
}

func Test10WHW3_MergeBedsideJobs_NonMutationAndParity(t *testing.T) {
	vram := int64(4 * GiB)
	sm := 65.25
	cost := 0.0045
	zeroCost := 0.0
	psiC := 1.25
	psiM := 0.55

	makeOwn := func() []map[string]any {
		return []map[string]any{
			// 0: needs all enrichable fields
			{"v": 1.0, "id": "L1", "t": 1000.0, "as": "a", "lb": "build", "c": 4.0, "m": float64(8 * GiB), "w": 0.0, "r": 100.0},
			// 1: already has ew/wa/cost/cur/gm/gu/rb/wb/ps/ewc/ewg (must NOT be modified or counted as enriched)
			{
				"v": 1.0, "id": "L2", "t": 1100.0, "as": "a", "lb": "test", "c": 2.0, "m": float64(4 * GiB), "w": 0.0, "r": 50.0,
				"ew": 1.0, "ewc": 0.5, "ewg": 0.5, "wa": 72.0, "cost": 0.01, "cur": "€",
				"gm": float64(GiB), "gu": 10.0, "rb": 100.0, "wb": 200.0, "ps": map[string]any{"c": []any{0.1, 0.0}},
			},
			// 2: partially populated (has ew and rb, missing rest)
			{"v": 1.0, "id": "L3", "t": 1200.0, "as": "b", "lb": "lint", "c": 1.0, "m": float64(GiB), "w": 0.0, "r": 20.0, "ew": 0.5, "rb": 999.0},
			// 3: not in bedside at all
			{"v": 1.0, "id": "L4", "t": 1300.0, "as": "c", "lb": "only-own", "c": 1.0, "m": float64(GiB), "w": 0.0, "r": 10.0},
		}
	}

	ds := &BedsideJobsDataset{
		Records: []BedsideJobRecord{
			// Enriches L1 (Wall==0 so wa derived from End-Start=100)
			{V: 1, Lease: "L1", Label: "build", As: "a", Start: 900, End: 1000, Wall: 0,
				IOR: 1024, IOW: 2048, PSICPUS: &psiC, PSIMemS: &psiM, VRAMPeak: &vram, SMAvg: &sm,
				ECPUWh: 2.0, EGPUWh: 3.0, EWh: 5.0, Cost: &cost, Currency: "$"},
			// Duplicate L1 in bedside -> must be ignored
			{V: 1, Lease: "L1", Label: "build", As: "a", End: 1000, EWh: 99.0},
			// Overlaps L2 which already has every field -> must NOT increment enriched
			{V: 1, Lease: "L2", Label: "test", As: "a", End: 1100, Wall: 50,
				IOR: 500, IOW: 600, PSICPUS: &psiC, VRAMPeak: &vram, SMAvg: &sm,
				ECPUWh: 9.0, EGPUWh: 9.0, EWh: 18.0, Cost: &cost, Currency: "$"},
			// Partially enriches L3; Currency set with zero Cost -> cur must NOT be added
			{V: 1, Lease: "L3", Label: "lint", As: "b", End: 1200, Wall: 20,
				IOR: 111, IOW: 222, EWh: 2.0, Cost: &zeroCost, Currency: "GBP"},
			// New record absent from own
			{V: 1, Lease: "L5", Label: "new", As: "d", Repo: "/a/b/myrepo", Locks: "gpu,nas",
				Start: 1350, End: 1400, Wall: 50, EWh: 1.5},
			// Empty-ID bedside record -> appended
			{V: 1, Label: "anon", As: "d", End: 1450, Wall: 10, EWh: 0.2},
		},
	}

	own := makeOwn()
	snap := makeOwn()

	gotMerged, gotAdded, gotEnriched := mergeBedsideJobs(own, ds)
	wantMerged, wantAdded, wantEnriched := refMergeBedsideJobs(makeOwn(), ds)

	// Input slice maps must NOT have been mutated.
	if !reflect.DeepEqual(own, snap) {
		t.Fatalf("mergeBedsideJobs mutated input own:\ngot:  %#v\nwant: %#v", own, snap)
	}
	if gotAdded != wantAdded || gotEnriched != wantEnriched {
		t.Fatalf("counts got=(added=%d, enriched=%d) want=(added=%d, enriched=%d)",
			gotAdded, gotEnriched, wantAdded, wantEnriched)
	}
	if !reflect.DeepEqual(gotMerged, wantMerged) {
		t.Fatalf("merged mismatch:\ngot:  %#v\nwant: %#v", gotMerged, wantMerged)
	}

	// Also verify nil/empty ds parity.
	gotNil, aNil, eNil := mergeBedsideJobs(own, nil)
	wantNil, waNil, weNil := refMergeBedsideJobs(makeOwn(), nil)
	if aNil != waNil || eNil != weNil || !reflect.DeepEqual(gotNil, wantNil) {
		t.Fatalf("nil ds mismatch: got=(%d,%d,%v) want=(%d,%d,%v)", aNil, eNil, gotNil, waNil, weNil, wantNil)
	}
}

func Test10WHW3_LoadCoordJobRecords_ParityAndBadConditions(t *testing.T) {
	stateDir, nowTS := setupCoordJobsAndHistory(t, 1200, 15)
	// Inject corrupt lines into active history.jsonl and the latest jobs/*.jsonl.
	histPath := filepath.Join(stateDir, "history.jsonl")
	hf, err := os.OpenFile(histPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = hf.WriteString("corrupt json line without brace\n{\"event\":\"ended\",\"id\":\"BROKEN\"\n")
	// Add a legacy lease with waiting events and a legacy lease with wait==0.
	_, _ = hf.WriteString(fmt.Sprintf(`{"time":%.1f,"event":"waiting","id":"LEGACY-W","kind":"mem","agent":"a","label":"old"}`+"\n", nowTS-100))
	_, _ = hf.WriteString(fmt.Sprintf(`{"time":%.1f,"event":"ended","id":"LEGACY-W","agent":"a","label":"old","cores":2,"mem":1073741824,"wait":30,"run":60,"code":0}`+"\n", nowTS-10))
	_, _ = hf.WriteString(fmt.Sprintf(`{"time":%.1f,"event":"ended","id":"LEGACY-NW","agent":"a","label":"old2","cores":1,"mem":1073741824,"wait":0,"run":10,"code":137}`+"\n", nowTS-5))
	// Duplicate/spaced/escaped/nested keys must not be falsely discarded by raw prefilters.
	_, _ = hf.WriteString(fmt.Sprintf(`{"id":"WRONG","id" :"LEGACY-DUP","time":0,"time" :%.1f,"event":"ended","agent":"a","label":"dup","cores":1,"mem":1073741824,"wait":0,"run":5,"code":0}`+"\n", nowTS-4))
	_, _ = hf.WriteString(fmt.Sprintf(`{"nested":{"id":"L000000","time":0},"time":0,"\u0074ime":%.1f,"event":"ended","id":"LEGACY-ESC","agent":"a","label":"esc","cores":1,"mem":1073741824,"wait":0,"run":5,"code":0}`+"\n", nowTS-3))
	_ = hf.Close()

	jobsDir := filepath.Join(stateDir, "jobs")
	jobFiles, _ := filepath.Glob(filepath.Join(jobsDir, "*.jsonl"))
	if len(jobFiles) > 0 {
		jf, err := os.OpenFile(jobFiles[len(jobFiles)-1], os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = jf.WriteString("not json\n{\"id\":\"BAD\"\n")
		// Also test nested objects/arrays, escaped strings, non-ASCII, duplicate/spaced keys, and unknown keys via fallback path.
		_, _ = jf.WriteString(fmt.Sprintf(`{"v":1,"id":"NESTED-1","t":%.1f,"as":"a","lb":"caf\u00e9 \"quoted\"","lk":["gpu","nas"],"wq":{"cores":12.5,"mem":4.0},"ps":{"c":[0.5,0.1]},"custom_extra":"keepme","r":20,"w":16.5,"c":2,"m":1073741824}`+"\n", nowTS-2))
		_, _ = jf.WriteString(fmt.Sprintf(`{"v":1,"id":"DUP-JOB","t":0,"t" :%.1f,"as":"a","lb":"dup","c":1,"m":1073741824,"w":0,"r":5}`+"\n", nowTS-1))
		_ = jf.Close()
	}

	oldState, oldHist := StateFile, HistoryFile
	StateFile = filepath.Join(stateDir, "state.json")
	HistoryFile = histPath
	t.Cleanup(func() { StateFile, HistoryFile = oldState, oldHist })

	for _, since := range []float64{0, nowTS - 30*86400, nowTS - 12*86400, nowTS - 3600, nowTS + 3600} {
		got := loadCoordJobRecords(since)
		want := refLoadCoordJobRecords(since, jobsDir, histPath)
		if len(got) != len(want) {
			t.Fatalf("since=%.1f len mismatch: got %d, want %d", since, len(got), len(want))
		}
		if !reflect.DeepEqual(got, want) {
			for i := range got {
				if !reflect.DeepEqual(got[i], want[i]) {
					t.Fatalf("since=%.1f record[%d] mismatch:\ngot:  %#v\nwant: %#v", since, i, got[i], want[i])
				}
			}
		}
	}
}

func Test10WHW3_DiskSlotQuotaHit_FastPathAndBadConditions(t *testing.T) {
	slotDir := t.TempDir()
	// Write ~200 KiB of data inside slotDir.
	for i := 0; i < 50; i++ {
		if err := os.WriteFile(filepath.Join(slotDir, fmt.Sprintf("f%02d.bin", i)), make([]byte, 4096), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Dedicated FS under quota (< 90%): O(1) statfs returns false without walking.
	setConst(t, &diskSlotFSStatFn, func(string) (int64, int64, bool) {
		return 100 * GiB, 60 * GiB, true // 40% used
	})
	if diskSlotQuotaHit(slotDir, 100*GiB) {
		t.Fatal("expected dedicated FS at 40% used to return false")
	}

	// 2. Dedicated FS over quota (>= 95%): O(1) statfs returns true even though dir only has 200 KiB.
	setConst(t, &diskSlotFSStatFn, func(string) (int64, int64, bool) {
		return 100 * GiB, 4 * GiB, true // 96% used
	})
	if !diskSlotQuotaHit(slotDir, 100*GiB) {
		t.Fatal("expected dedicated FS at 96% used to return true")
	}

	// 3. Dedicated FS borderline (92% used): conservatively falls back to treeBytesAtLeast.
	setConst(t, &diskSlotFSStatFn, func(string) (int64, int64, bool) {
		return 200 * 1024, 16 * 1024, true // 92% used of 200 KiB
	})
	if !diskSlotQuotaHit(slotDir, 200*1024) {
		t.Fatal("expected borderline dedicated FS fallback walk to detect >=95% actual bytes")
	}

	// 4. Shared FS (total >> slotSize, outside ±5%): falls back to treeBytesAtLeast.
	setConst(t, &diskSlotFSStatFn, func(string) (int64, int64, bool) {
		return 1000 * GiB, 500 * GiB, true
	})
	if !diskSlotQuotaHit(slotDir, 100*1024) {
		t.Fatal("expected shared FS fallback walk to detect 200 KiB >= 95% of 100 KiB")
	}
	if diskSlotQuotaHit(slotDir, 50*MiB) {
		t.Fatal("expected shared FS fallback walk to return false for 200 KiB < 95% of 50 MiB")
	}

	// 5. Statfs failure (ok=false): falls back cleanly to walk.
	setConst(t, &diskSlotFSStatFn, func(string) (int64, int64, bool) {
		return 0, 0, false
	})
	if !diskSlotQuotaHit(slotDir, 100*1024) || diskSlotQuotaHit(slotDir, 50*MiB) {
		t.Fatal("statfs failure fallback mismatch")
	}

	// 6. Bad conditions: empty path, missing path, vanished files / unreadable dir.
	if diskSlotQuotaHit("", 1024) {
		t.Fatal("empty slotPath should return false")
	}
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	if treeBytesAtLeast(missing, 1024) {
		t.Fatal("missing dir should return false for positive limit")
	}
	// Broken symlink inside slotDir should not break treeBytesAtLeast.
	if runtime.GOOS != "windows" {
		_ = os.Symlink(filepath.Join(slotDir, "vanished-target"), filepath.Join(slotDir, "dangling-link"))
		if !treeBytesAtLeast(slotDir, 100*1024) {
			t.Fatal("dangling symlink broke treeBytesAtLeast")
		}

		// 7. Real diskSlotFSStat mountinfo verification: shared FS and bind mounts
		// must NOT use statfs (so a nearly-full shared FS matching slotSize never
		// falsely marks an empty/small slot as over quota).
		setConst(t, &diskSlotFSStatFn, diskSlotFSStat)
		realSlot := resolvePath(slotDir)
		parentMount := filepath.Dir(realSlot)
		sharedMI := filepath.Join(t.TempDir(), "mountinfo-shared")
		if err := os.WriteFile(sharedMI, []byte(fmt.Sprintf("10 1 8:1 / %s rw,relatime - xfs /dev/sda1 rw,prjquota\n", parentMount)), 0o644); err != nil {
			t.Fatal(err)
		}
		setConst(t, &mountInfoPath, sharedMI)
		if _, _, ok := diskSlotFSStat(slotDir); ok {
			t.Fatal("expected shared FS mountinfo to reject statfs fast path")
		}
		if fsTotal, ok := fsTotalBytesForBench(t, slotDir); ok && diskSlotQuotaHit(slotDir, fsTotal) {
			t.Fatal("shared FS matching slotSize should not trigger disk-quota via statfs")
		}

		bindMI := filepath.Join(t.TempDir(), "mountinfo-bind")
		if err := os.WriteFile(bindMI, []byte(fmt.Sprintf("11 1 8:1 /subdir %s rw,relatime - ext4 /dev/sda1 rw\n", realSlot)), 0o644); err != nil {
			t.Fatal(err)
		}
		setConst(t, &mountInfoPath, bindMI)
		if _, _, ok := diskSlotFSStat(slotDir); ok {
			t.Fatal("expected bind mount mountinfo (root != /) to reject statfs fast path")
		}

		dedMI := filepath.Join(t.TempDir(), "mountinfo-dedicated")
		if err := os.WriteFile(dedMI, []byte(fmt.Sprintf("12 1 0:42 / %s rw,relatime - zfs pool/slot1 rw\n", realSlot)), 0o644); err != nil {
			t.Fatal(err)
		}
		setConst(t, &mountInfoPath, dedMI)
		if total, avail, ok := diskSlotFSStat(slotDir); !ok || total <= 0 || avail < 0 {
			t.Fatalf("expected dedicated non-bind mount to allow statfs, got total=%d avail=%d ok=%v", total, avail, ok)
		}
	}
}

func Test10WHW3_ReloadDiskPool_CacheAndInvalidation(t *testing.T) {
	invalidateDiskPoolCache("")
	dir := t.TempDir()
	c := newCoordinator(filepath.Join(dir, "state.json"), Options{
		HistoryFile:  filepath.Join(dir, "history.jsonl"),
		Capacity:     func() (float64, int64) { return 8, 64 * GiB },
		JobTelemetry: ptr(false),
	})
	// Startup saw ENOENT; negative cache is populated for dir/disk-pool.json.
	if c.diskPoolStatus() != nil {
		t.Fatalf("expected nil disk pool initially, got %v", c.diskPoolStatus())
	}

	// Immediately create pool + disk-pool.json (within negative TTL!).
	poolDir := filepath.Join(dir, "pool")
	slot1 := filepath.Join(poolDir, "slot1")
	slot2 := filepath.Join(poolDir, "slot2")
	if err := os.MkdirAll(slot1, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(slot2, 0o700); err != nil {
		t.Fatal(err)
	}
	manifest := DiskPoolState{
		FS: "btrfs", Path: poolDir, Mount: poolDir,
		Slots: []*DiskSlot{{Name: "slot1", Path: slot1, Size: 50 * GiB, State: "free"}},
	}
	raw, _ := json.MarshalIndent(manifest, "", "  ")
	manifestPath := filepath.Join(poolDir, "pool.json")
	if err := os.WriteFile(manifestPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	ptrPath := filepath.Join(dir, "disk-pool.json")
	ptrRaw, _ := json.Marshal(diskPoolPointer{Path: poolDir})
	if err := os.WriteFile(ptrPath, ptrRaw, 0o644); err != nil {
		t.Fatal(err)
	}

	// Explicit disk-slot validation must immediately discover the newly created pool.
	if msg := c.validateDiskSlotRequest(40*GiB, ""); msg != "" {
		t.Fatalf("expected newly created pool to be discovered immediately, got error: %s", msg)
	}
	if c.State.DiskPool == nil || len(c.State.DiskPool.Slots) != 1 {
		t.Fatalf("expected 1 slot, got %#v", c.State.DiskPool)
	}

	// Hold slot1, then update pool.json WITH THE EXACT SAME MTIME (coarse FS simulation)
	// adding slot2 -> size change must trigger reload while preserving slot1's held state!
	c.State.DiskPool.Slots[0].State = "held"
	c.State.DiskPool.Slots[0].Lease = "L1"
	c.State.DiskPool.Slots[0].Agent = "a1"
	origStat, err := os.Stat(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	manifest.Slots = append(manifest.Slots, &DiskSlot{Name: "slot2", Path: slot2, Size: 100 * GiB, State: "free"})
	raw2, _ := json.MarshalIndent(manifest, "", "  ")
	if err := os.WriteFile(manifestPath, raw2, 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(manifestPath, origStat.ModTime(), origStat.ModTime())

	c.reloadDiskPool()
	if len(c.State.DiskPool.Slots) != 2 {
		t.Fatalf("same-mtime size-changed pool.json did not reload: slots=%d", len(c.State.DiskPool.Slots))
	}
	if c.State.DiskPool.Slots[0].State != "held" || c.State.DiskPool.Slots[0].Lease != "L1" {
		t.Fatalf("held slot state lost on reload: %+v", c.State.DiskPool.Slots[0])
	}

	// Even when pool is already loaded, an admission pass (c.admit) must reload
	// an updated manifest before granting a queued request (e.g., if slot2's path
	// was relocated in pool.json while a queued request waited).
	slot2Reloc := filepath.Join(poolDir, "slot2-relocated")
	if err := os.MkdirAll(slot2Reloc, 0o700); err != nil {
		t.Fatal(err)
	}
	manifest.Slots[1].Path = slot2Reloc
	raw3, _ := json.MarshalIndent(manifest, "", "  ")
	if err := os.WriteFile(manifestPath, raw3, 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(manifestPath, origStat.ModTime().Add(2*time.Second), origStat.ModTime().Add(2*time.Second))
	c.State.Queue = append(c.State.Queue, &Lease{
		ID:           "L2",
		Agent:        "a2",
		Cores:        1,
		Mem:          GiB,
		DiskSlotSize: 80 * GiB,
		DiskSlotReq:  "slot2",
	})
	c.mu.Lock()
	c.admit()
	c.mu.Unlock()
	if len(c.State.Leases) != 1 || c.State.Leases[0].DiskSlotPath != slot2Reloc {
		t.Fatalf("expected admitPass to reload manifest and grant relocated path %q, got leases=%+v", slot2Reloc, c.State.Leases)
	}

	// Concurrent cache access under -race.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				_ = c.diskPoolManifestPath(i%10 == 0)
			}
		}()
	}
	wg.Wait()
}
