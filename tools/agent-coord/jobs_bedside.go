package main

// Read-only loader, merger, and comparator for bedside's per-job summary files
// (~/.local/state/bedside/jobs/YYYY-MM.jsonl, docs/FORMAT.md "Job files").
//
// Mirrors usage_bedside.go:
//   - readBedsideJobs parses bedside's monthly job summary JSONL files;
//   - mergeBedsideJobs overlays bedside records onto agent-coord's job history
//     without double-counting (deduping by lease ID, enriching missing power /
//     GPU / IO / PSI fields on overlapping records);
//   - compareBedsideJobs compares agent-coord and bedside job summaries side by
//     side per group (label, as, repo).

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// BedsideJobRecord is one JSON line from bedside's jobs/YYYY-MM.jsonl.
// Nullable fields (macOS pressure/VRAM/GPU) use pointers.
type BedsideJobRecord struct {
	V          int      `json:"v"`
	Lease      string   `json:"lease"`
	ID         string   `json:"id,omitempty"` // fallback alias
	Unit       string   `json:"unit"`
	Label      string   `json:"label"`
	As         string   `json:"as"`
	Repo       string   `json:"repo"`
	Locks      string   `json:"locks"`
	Start      int64    `json:"start"`
	End        int64    `json:"end"`
	Wall       int64    `json:"wall"`
	ResCores   float64  `json:"res_cores"`
	ResMem     float64  `json:"res_mem"`
	CPUUserS   float64  `json:"cpu_user_s"`
	CPUSysS    float64  `json:"cpu_sys_s"`
	CPUSeenS   float64  `json:"cpu_seen_s"`
	CoresAvg   float64  `json:"cores_avg"`
	CoresP95   float64  `json:"cores_p95"`
	CoresMax   float64  `json:"cores_max"`
	MemPeak    int64    `json:"mem_peak"`
	MemAvg     int64    `json:"mem_avg"`
	IOR        int64    `json:"io_r"`
	IOW        int64    `json:"io_w"`
	PSICPUS    *float64 `json:"psi_cpu_s"`
	PSIMemS    *float64 `json:"psi_mem_s"`
	PSIIOS     *float64 `json:"psi_io_s"`
	VRAMPeak   *int64   `json:"vram_peak"`
	SMAvg      *float64 `json:"sm_avg"`
	GPUActiveS *float64 `json:"gpu_active_s"`
	ECPUWh     float64  `json:"e_cpu_wh"`
	EGPUWh     float64  `json:"e_gpu_wh"`
	EWh        float64  `json:"e_wh"`
	Cost       *float64 `json:"cost,omitempty"`
	Currency   string   `json:"currency,omitempty"`
}

func (b BedsideJobRecord) LeaseID() string {
	if s := strings.TrimSpace(b.Lease); s != "" {
		return s
	}
	if s := strings.TrimSpace(b.ID); s != "" {
		return s
	}
	return strings.TrimSpace(b.Unit)
}

// BedsideJobsDataset holds parsed job records read from bedside's jobs/ store.
type BedsideJobsDataset struct {
	Dir        string             `json:"dir"`
	FilesRead  []string           `json:"files_read"`
	Records    []BedsideJobRecord `json:"-"`
	JobCount   int                `json:"job_count"`
	OldestTS   int64              `json:"oldest_ts,omitempty"`
	NewestTS   int64              `json:"newest_ts,omitempty"`
	TotalWh    float64            `json:"total_wh"`
	TotalCPUWh float64            `json:"total_cpu_wh"`
	TotalGPUWh float64            `json:"total_gpu_wh"`
}

// BedsideJobCompareRow compares agent-coord and bedside job history for one group.
type BedsideJobCompareRow struct {
	Group           string   `json:"group"`
	CoordJobs       int      `json:"coord_jobs"`
	BedsideJobs     int      `json:"bedside_jobs"`
	OverlapJobs     int      `json:"overlap_jobs"`
	CoordRunS       float64  `json:"coord_run_s"`
	BedsideRunS     float64  `json:"bedside_run_s"`
	CoordWh         float64  `json:"coord_wh"`
	BedsideWh       float64  `json:"bedside_wh"`
	CoordMemPeak    int64    `json:"coord_mem_peak,omitempty"`
	BedsideMemPeak  int64    `json:"bedside_mem_peak,omitempty"`
	CoordVRAMPeak   int64    `json:"coord_vram_peak,omitempty"`
	BedsideVRAMPeak int64    `json:"bedside_vram_peak,omitempty"`
	DeltaWhPct      *float64 `json:"delta_wh_pct,omitempty"`
}

func defaultBedsideJobsDir(override string) string {
	if strings.TrimSpace(override) != "" {
		p := expandUser(strings.TrimSpace(override))
		if st, err := os.Stat(filepath.Join(p, "jobs")); err == nil && st.IsDir() {
			return filepath.Join(p, "jobs")
		}
		return p
	}
	if env := strings.TrimSpace(os.Getenv("BEDSIDE_DATA_DIR")); env != "" {
		return filepath.Join(expandUser(env), "jobs")
	}
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		base = stateHome()
	}
	return filepath.Join(base, "bedside", "jobs")
}

// readBedsideJobs reads bedside's YYYY-MM.jsonl (and .jsonl.gz) job files
// (read-only), keeping jobs that ended at or after since.
func readBedsideJobs(dir string, since float64) (*BedsideJobsDataset, error) {
	if dir == "" {
		return nil, fmt.Errorf("bedside jobs directory is empty")
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("bedside jobs directory not found at %s", dir)
	}
	ds := &BedsideJobsDataset{Dir: dir}
	minMonth := ""
	if since > 0 {
		minMonth = time.Unix(int64(since), 0).UTC().Format("2006-01")
	}
	paths, _ := filepath.Glob(filepath.Join(dir, "*.jsonl*"))
	sort.Strings(paths)
	for _, p := range paths {
		base := filepath.Base(p)
		stem := strings.SplitN(base, ".", 2)[0]
		if !monthPattern.MatchString(stem) {
			continue
		}
		if minMonth != "" && stem < minMonth {
			continue
		}
		recs, err := readBedsideJobFile(p, since)
		if err != nil {
			continue
		}
		ds.FilesRead = append(ds.FilesRead, base)
		for _, r := range recs {
			ds.Records = append(ds.Records, r)
			if ds.OldestTS == 0 || (r.End > 0 && r.End < ds.OldestTS) {
				ds.OldestTS = r.End
			}
			if r.End > ds.NewestTS {
				ds.NewestTS = r.End
			}
			ds.TotalWh += r.EWh
			ds.TotalCPUWh += r.ECPUWh
			ds.TotalGPUWh += r.EGPUWh
		}
	}
	ds.JobCount = len(ds.Records)
	ds.TotalWh = round(ds.TotalWh, 3)
	ds.TotalCPUWh = round(ds.TotalCPUWh, 3)
	ds.TotalGPUWh = round(ds.TotalGPUWh, 3)
	return ds, nil
}

func readBedsideJobFile(path string, since float64) ([]BedsideJobRecord, error) {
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

// bedsideJobToCoordRecord converts a bedside job summary into agent-coord's
// compact job record map format so summarizeJobs, cmdReport, and cmdJobs handle
// both seamlessly.
func bedsideJobToCoordRecord(b BedsideJobRecord) map[string]any {
	id := b.LeaseID()
	wall := float64(b.Wall)
	if wall <= 0 && b.End > b.Start && b.Start > 0 {
		wall = float64(b.End - b.Start)
	}
	rec := map[string]any{
		"v":      1.0,
		"id":     id,
		"t":      float64(b.End),
		"as":     b.As,
		"lb":     b.Label,
		"c":      b.ResCores,
		"m":      b.ResMem,
		"w":      0.0,
		"r":      wall,
		"source": "bedside",
	}
	if b.Repo != "" {
		rec["repo"] = repoLabel(b.Repo)
	}
	if b.Locks != "" {
		var locks []string
		for _, lk := range strings.Split(b.Locks, ",") {
			if lk = strings.TrimSpace(lk); lk != "" {
				locks = append(locks, lk)
			}
		}
		if len(locks) > 0 {
			rec["lk"] = locks
		}
	}
	if b.CPUUserS > 0 || b.CPUSysS > 0 {
		rec["cu"] = round(b.CPUUserS, 1)
		rec["cs"] = round(b.CPUSysS, 1)
	}
	if b.CoresAvg > 0 {
		rec["ca"] = round(b.CoresAvg, 2)
	}
	if b.CoresMax > 0 {
		rec["cp"] = round(b.CoresMax, 2)
	}
	if b.MemPeak > 0 {
		rec["mu"] = float64(b.MemPeak)
	}
	if b.IOR > 0 {
		rec["rb"] = float64(b.IOR)
	}
	if b.IOW > 0 {
		rec["wb"] = float64(b.IOW)
	}
	if b.PSICPUS != nil || b.PSIMemS != nil || b.PSIIOS != nil {
		ps := map[string]any{}
		if b.PSICPUS != nil {
			ps["c"] = []any{round(*b.PSICPUS, 1), 0.0}
		}
		if b.PSIMemS != nil {
			ps["m"] = []any{round(*b.PSIMemS, 1), 0.0}
		}
		if b.PSIIOS != nil {
			ps["i"] = []any{round(*b.PSIIOS, 1), 0.0}
		}
		if len(ps) > 0 {
			rec["ps"] = ps
		}
	}
	if b.VRAMPeak != nil && *b.VRAMPeak > 0 {
		rec["gm"] = float64(*b.VRAMPeak)
	}
	if b.SMAvg != nil && *b.SMAvg > 0 {
		rec["gu"] = round(*b.SMAvg, 1)
	}
	if b.EWh > 0 {
		rec["ew"] = round(b.EWh, 3)
		if wall > 0 {
			rec["wa"] = round(b.EWh*3600.0/wall, 1)
		}
	}
	if b.ECPUWh > 0 {
		rec["ewc"] = round(b.ECPUWh, 3)
	}
	if b.EGPUWh > 0 {
		rec["ewg"] = round(b.EGPUWh, 3)
	}
	if b.Cost != nil && *b.Cost > 0 {
		rec["cost"] = round(*b.Cost, 4)
		if b.Currency != "" {
			rec["cur"] = b.Currency
		}
	}
	return rec
}

// mergeBedsideJobs overlays historical bedside job summaries onto own without
// double-counting: records with a matching lease ID are kept once and enriched
// with any missing energy/GPU/IO/PSI telemetry from bedside; records absent
// from own are appended.
func mergeBedsideJobs(own []map[string]any, ds *BedsideJobsDataset) (merged []map[string]any, added int, enriched int) {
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

// compareBedsideJobs compares agent-coord job records and bedside job summaries
// side by side, grouped by "label", "as", or "repo".
func compareBedsideJobs(own []map[string]any, ds *BedsideJobsDataset, by string) []BedsideJobCompareRow {
	key := map[string]string{"label": "lb", "as": "as", "repo": "repo"}[by]
	if key == "" {
		key = "lb"
	}
	type agg struct {
		coordIDs map[string]bool
		row      BedsideJobCompareRow
	}
	groups := map[string]*agg{}
	ensure := func(name string) *agg {
		if name == "" {
			name = "?"
		}
		a := groups[name]
		if a == nil {
			a = &agg{coordIDs: map[string]bool{}, row: BedsideJobCompareRow{Group: name}}
			groups[name] = a
		}
		return a
	}
	for _, r := range own {
		name := str(r[key])
		if key == "repo" && name != "" {
			name = repoLabel(name)
		}
		a := ensure(name)
		a.row.CoordJobs++
		if id := str(r["id"]); id != "" {
			a.coordIDs[id] = true
		}
		a.row.CoordRunS += numOr(r, "r", 0)
		a.row.CoordWh += numOr(r, "ew", 0)
		if mp := int64(numOr(r, "mu", 0)); mp > a.row.CoordMemPeak {
			a.row.CoordMemPeak = mp
		}
		if vp := int64(numOr(r, "gm", 0)); vp > a.row.CoordVRAMPeak {
			a.row.CoordVRAMPeak = vp
		}
	}
	if ds != nil {
		for _, b := range ds.Records {
			var name string
			switch key {
			case "as":
				name = b.As
			case "repo":
				if b.Repo != "" {
					name = repoLabel(b.Repo)
				}
			default:
				name = b.Label
			}
			a := ensure(name)
			a.row.BedsideJobs++
			if id := b.LeaseID(); id != "" && a.coordIDs[id] {
				a.row.OverlapJobs++
			}
			wall := float64(b.Wall)
			if wall <= 0 && b.End > b.Start && b.Start > 0 {
				wall = float64(b.End - b.Start)
			}
			a.row.BedsideRunS += wall
			a.row.BedsideWh += b.EWh
			if b.MemPeak > a.row.BedsideMemPeak {
				a.row.BedsideMemPeak = b.MemPeak
			}
			if b.VRAMPeak != nil && *b.VRAMPeak > a.row.BedsideVRAMPeak {
				a.row.BedsideVRAMPeak = *b.VRAMPeak
			}
		}
	}
	rows := make([]BedsideJobCompareRow, 0, len(groups))
	for _, a := range groups {
		r := a.row
		r.CoordRunS = round(r.CoordRunS, 1)
		r.BedsideRunS = round(r.BedsideRunS, 1)
		r.CoordWh = round(r.CoordWh, 3)
		r.BedsideWh = round(r.BedsideWh, 3)
		if r.BedsideWh > 0 {
			d := round(100.0*(r.CoordWh-r.BedsideWh)/r.BedsideWh, 1)
			r.DeltaWhPct = &d
		}
		rows = append(rows, r)
	}
	sort.Slice(rows, func(i, j int) bool {
		wi := math.Max(rows[i].CoordWh, rows[i].BedsideWh)
		wj := math.Max(rows[j].CoordWh, rows[j].BedsideWh)
		if wi != wj {
			return wi > wj
		}
		ri := math.Max(rows[i].CoordRunS, rows[i].BedsideRunS)
		rj := math.Max(rows[j].CoordRunS, rows[j].BedsideRunS)
		if ri != rj {
			return ri > rj
		}
		return rows[i].Group < rows[j].Group
	})
	return rows
}
