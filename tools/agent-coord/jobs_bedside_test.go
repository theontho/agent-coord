package main

import (
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestReadBedsideJobsAndMergeDedup(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	ts1 := now.Add(-48 * time.Hour).Unix()
	ts2 := now.Add(-24 * time.Hour).Unix()
	tsOld := time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC).Unix()

	// Linux bedside job record (with PSI, VRAM, SM, energy) + macOS job record (null PSI/VRAM).
	decLines := strings.Join([]string{
		`{"v":1,"lease":"L10","unit":"agent-coord-L10-1234.scope","label":"cargo test","as":"wt1","repo":"/home/u/bedside","locks":"gpu","start":` +
			strconv.FormatInt(ts1-120, 10) + `,"end":` + strconv.FormatInt(ts1, 10) + `,"wall":120,"res_cores":4.00,"res_mem":8589934592,"cpu_user_s":210.5,"cpu_sys_s":12.3,"cpu_seen_s":222.8,"cores_avg":1.86,"cores_p95":3.50,"cores_max":4.00,"mem_peak":2147483648,"mem_avg":1073741824,"io_r":104857600,"io_w":52428800,"psi_cpu_s":1.2,"psi_mem_s":0.4,"psi_io_s":0.8,"vram_peak":4294967296,"sm_avg":75.5,"gpu_active_s":90,"e_cpu_wh":2.500,"e_gpu_wh":5.000,"e_wh":7.500}`,
		`{"v":1,"lease":"L11","unit":"pid-5555","label":"go test","as":"wt2","repo":"/home/u/agent-coord","locks":"","start":` +
			strconv.FormatInt(ts2-60, 10) + `,"end":` + strconv.FormatInt(ts2, 10) + `,"wall":60,"res_cores":2.00,"res_mem":4294967296,"cpu_user_s":80.0,"cpu_sys_s":5.0,"cpu_seen_s":85.0,"cores_avg":1.42,"cores_p95":1.75,"cores_max":2.00,"mem_peak":1073741824,"mem_avg":536870912,"io_r":10485760,"io_w":2097152,"psi_cpu_s":null,"psi_mem_s":null,"psi_io_s":null,"vram_peak":null,"sm_avg":null,"gpu_active_s":null,"e_cpu_wh":0.800,"e_gpu_wh":0.000,"e_wh":0.800}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "2026-12.jsonl"), []byte(decLines), 0o600); err != nil {
		t.Fatal(err)
	}
	// Older gzipped month file.
	octLine := `{"v":1,"lease":"L1","unit":"agent-coord-L1-99.scope","label":"old-build","as":"wt1","repo":"/home/u/bedside","locks":"","start":` +
		strconv.FormatInt(tsOld-300, 10) + `,"end":` + strconv.FormatInt(tsOld, 10) + `,"wall":300,"res_cores":4,"res_mem":4294967296,"mem_peak":1073741824,"e_cpu_wh":1.2,"e_gpu_wh":0,"e_wh":1.2}` + "\n"
	gzFile, err := os.Create(filepath.Join(dir, "2026-10.jsonl.gz"))
	if err != nil {
		t.Fatal(err)
	}
	gw := gzip.NewWriter(gzFile)
	_, _ = gw.Write([]byte(octLine))
	_ = gw.Close()
	_ = gzFile.Close()

	// Read all months.
	dsAll, err := readBedsideJobs(dir, 0)
	if err != nil {
		t.Fatalf("readBedsideJobs all: %v", err)
	}
	if dsAll.JobCount != 3 || len(dsAll.FilesRead) != 2 || !near(dsAll.TotalWh, 9.5) {
		t.Fatalf("dsAll mismatch: %+v", dsAll)
	}

	// Read only last 7 days -> skips 2026-10.jsonl.gz.
	dsRecent, err := readBedsideJobs(dir, float64(now.Add(-7*24*time.Hour).Unix()))
	if err != nil {
		t.Fatalf("readBedsideJobs recent: %v", err)
	}
	if dsRecent.JobCount != 2 || len(dsRecent.FilesRead) != 1 {
		t.Fatalf("dsRecent mismatch: %+v", dsRecent)
	}

	// Own agent-coord records already contain L10 (without energy/VRAM) and L12 (not in bedside).
	own := []map[string]any{
		reportRecord("cargo test", map[string]any{"id": "L10", "t": float64(ts1), "as": "wt1", "repo": "bedside", "r": 120.0, "mu": float64(2 * GiB)}),
		reportRecord("lint", map[string]any{"id": "L12", "t": float64(ts2), "as": "wt3", "repo": "bedside", "r": 30.0, "ew": 0.25}),
	}
	merged, added, enriched := mergeBedsideJobs(own, dsRecent)
	if len(merged) != 3 || added != 1 || enriched != 1 {
		t.Fatalf("mergeBedsideJobs: len=%d added=%d enriched=%d", len(merged), added, enriched)
	}
	// L10 must not be duplicated and should be enriched with bedside's energy & VRAM.
	var l10Count int
	for _, r := range merged {
		if str(r["id"]) == "L10" {
			l10Count++
			if !near(numOr(r, "ew", 0), 7.5) || int64(numOr(r, "gm", 0)) != 4*GiB || !near(numOr(r, "gu", 0), 75.5) {
				t.Fatalf("L10 not enriched: %+v", r)
			}
		}
	}
	if l10Count != 1 {
		t.Fatalf("L10 duplicated: count=%d", l10Count)
	}

	// Summary aggregation includes energy & VRAM.
	summary := summarizeJobs(merged, "label")
	byLabel := map[string]map[string]any{}
	for _, row := range summary {
		byLabel[str(row["group"])] = row
	}
	if !near(fv(byLabel["cargo test"]["energy_wh_total"]), 7.5) || int64(fv(byLabel["cargo test"]["vram_peak_max"])) != 4*GiB {
		t.Fatalf("summary cargo test: %+v", byLabel["cargo test"])
	}
	if !near(fv(byLabel["go test"]["energy_wh_total"]), 0.8) {
		t.Fatalf("summary go test: %+v", byLabel["go test"])
	}

	// Side-by-side comparison.
	cmp := compareBedsideJobs(own, dsRecent, "label")
	cmpBy := map[string]BedsideJobCompareRow{}
	for _, r := range cmp {
		cmpBy[r.Group] = r
	}
	if c := cmpBy["cargo test"]; c.CoordJobs != 1 || c.BedsideJobs != 1 || c.OverlapJobs != 1 || !near(c.BedsideWh, 7.5) || c.BedsideVRAMPeak != 4*GiB {
		t.Fatalf("compare cargo test: %+v", c)
	}
	if c := cmpBy["go test"]; c.CoordJobs != 0 || c.BedsideJobs != 1 || c.OverlapJobs != 0 {
		t.Fatalf("compare go test: %+v", c)
	}
	if c := cmpBy["lint"]; c.CoordJobs != 1 || c.BedsideJobs != 0 || !near(c.CoordWh, 0.25) {
		t.Fatalf("compare lint: %+v", c)
	}
}

func TestCLIJobsAndReportBedsideFlags(t *testing.T) {
	now := float64(time.Now().Unix())
	bedDir := t.TempDir()
	line := `{"v":1,"lease":"L50","unit":"agent-coord-L50-1.scope","label":"train","as":"wt1","repo":"/tmp/ml","locks":"gpu","start":` +
		strconv.FormatInt(int64(now)-300, 10) + `,"end":` + strconv.FormatInt(int64(now)-10, 10) + `,"wall":290,"res_cores":8,"res_mem":17179869184,"cores_avg":6.5,"cores_max":8,"mem_peak":8589934592,"io_r":52428800,"io_w":10485760,"vram_peak":12884901888,"sm_avg":88.0,"e_cpu_wh":4.0,"e_gpu_wh":18.5,"e_wh":22.5}` + "\n"
	month := time.Unix(int64(now), 0).UTC().Format("2006-01")
	if err := os.WriteFile(filepath.Join(bedDir, month+".jsonl"), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}

	ownJobs := []map[string]any{
		reportRecord("build", map[string]any{"id": "L51", "t": now - 5, "r": 60.0, "ew": 1.25, "wa": 75.0, "cost": 0.0005, "cur": "$", "rb": float64(20 * MiB), "wb": float64(5 * MiB)}),
	}
	oldJobs, oldHist := readJobsFn, readHistoryFn
	readJobsFn = func(float64, string) []map[string]any { return append([]map[string]any(nil), ownJobs...) }
	readHistoryFn = func(float64, string) []map[string]any { return nil }
	t.Cleanup(func() { readJobsFn, readHistoryFn = oldJobs, oldHist })
	t.Setenv("AGENT_COORD_AS", "tester")

	// 1. agent-coord jobs --bedside --bedside-dir DIR (text)
	o, _ := captureOutput(t)
	if code := run([]string{"jobs", "--bedside", "--bedside-dir", bedDir}); code != 0 {
		t.Fatalf("jobs --bedside exit %d", code)
	}
	if !strings.Contains(o.String(), "L50") || !strings.Contains(o.String(), "L51") || !strings.Contains(o.String(), "22.50") {
		t.Fatalf("jobs --bedside text:\n%s", o.String())
	}

	// 2. agent-coord jobs --bedside --json
	o, _ = captureOutput(t)
	if code := run([]string{"jobs", "--bedside", "--bedside-dir", bedDir, "--json"}); code != 0 {
		t.Fatalf("jobs --bedside --json exit %d", code)
	}
	var jobsOut map[string]any
	if err := json.Unmarshal(o.Bytes(), &jobsOut); err != nil {
		t.Fatalf("jobs json: %v\n%s", err, o.String())
	}
	if fv(jobsOut["bedside_added"]) != 1 || len(jobsOut["jobs"].([]any)) != 2 {
		t.Fatalf("jobs json mismatch: %+v", jobsOut)
	}

	// 3. agent-coord jobs --bedside-compare
	o, _ = captureOutput(t)
	if code := run([]string{"jobs", "--bedside-compare", "--bedside-dir", bedDir}); code != 0 {
		t.Fatalf("jobs --bedside-compare exit %d", code)
	}
	if !strings.Contains(o.String(), "train") || !strings.Contains(o.String(), "22.50") {
		t.Fatalf("jobs --bedside-compare:\n%s", o.String())
	}

	// 4. agent-coord report --bedside --json
	o, _ = captureOutput(t)
	if code := run([]string{"report", "--bedside", "--bedside-dir", bedDir, "--json"}); code != 0 {
		t.Fatalf("report --bedside --json exit %d", code)
	}
	var repOut map[string]any
	if err := json.Unmarshal(o.Bytes(), &repOut); err != nil {
		t.Fatalf("report json: %v", err)
	}
	if fv(repOut["jobs"]) != 2 || fv(repOut["bedside_added"]) != 1 {
		t.Fatalf("report json mismatch: %+v", repOut)
	}
}
