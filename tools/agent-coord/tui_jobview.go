package main

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// TuiJobSummary is a unified view model for both completed agent-coord/bedside
// jobs and currently active leases shown in the TUI job list & full-screen
// telemetry graph view.
type TuiJobSummary struct {
	ID            string
	Unit          string
	Label         string
	Agent         string
	Repo          string
	State         string // "HELD" / "DONE" / "OOM" / "FAIL"
	Active        bool
	StartTS       int64
	EndTS         int64
	WallSec       float64
	WaitSec       float64
	ResCores      float64
	ResMemBytes   int64
	CoresAvg      float64
	CoresP95      float64
	CoresMax      float64
	CPUUserS      float64
	CPUSysS       float64
	MemAvgBytes   int64
	MemPeakBytes  int64
	IOReadBytes   int64
	IOWriteBytes  int64
	EnergyCPUWh   float64
	EnergyGPUWh   float64
	EnergyTotalWh float64
	WattsAvg      float64
	CostUSD       float64
	Currency      string
	GPUSMAvg      float64
	VRAMPeakBytes int64
	HasGPU        bool
	PSICPUS       float64
	PSIMemS       float64
	PSIIOS        float64
	HasPSI        bool
}

// TuiJobSeries holds decoded time-series telemetry fetched from bedside
// Protocol 4 for one job's [StartTS, EndTS] execution window.
type TuiJobSeries struct {
	JobID       string
	CPUCores    []float64
	CPUMax      float64
	CPUIsPct    bool // true when hostCores <= 0 and CPU values remain in %
	MemBytes    []float64
	MemMaxBytes float64
	PowerW      []float64
	PowerMaxW   float64
	PowerMetric string
	GPUPct      []float64
	GPUMaxPct   float64
	Loaded      bool
	Err         string
	Tier        string
	StepSec     uint32
	StartTS     int64
	EndTS       int64
}

// jobViewRGB is an sRGB color triplet used by the pluggable Braille graph
// gradient renderer.
type jobViewRGB [3]uint8

// jobViewGradStop is one vertical color stop (At in [0, 1], bottom -> top).
type jobViewGradStop struct {
	At    float64
	Color jobViewRGB
}

var (
	// jobViewHistoryQueryFn is injectable for deterministic unit tests.
	jobViewHistoryQueryFn = QueryBedsideHistoryOnce

	// jobBrailleRenderFn renders a 2x4 Braille vertical-gradient area graph.
	// Parent wiring may swap this to tui_braille.go's RenderBrailleGraph.
	jobBrailleRenderFn = jobViewRenderBrailleGraph

	// jobSectionRuleFn renders a bedside-style horizontal section divider:
	//   ── left ───────── right ──
	// Parent wiring may swap this to tui_braille.go's tuiSectionRule.
	jobSectionRuleFn = jobViewSectionRule

	// jobNiceTopFn rounds a raw maximum up to a clean axis ceiling.
	// Parent wiring may swap this to tui_braille.go's tuiNiceTop.
	jobNiceTopFn = jobViewNiceTop

	// Bedside-inspired vertical gradients (bottom -> top).
	jobViewGradCPU = []jobViewGradStop{
		{0.0, jobViewRGB{80, 227, 164}},  // mint
		{0.55, jobViewRGB{246, 196, 83}}, // gold
		{1.0, jobViewRGB{255, 107, 107}}, // coral
	}
	jobViewGradMem = []jobViewGradStop{
		{0.0, jobViewRGB{244, 143, 177}}, // rose
		{1.0, jobViewRGB{255, 64, 129}},  // hot-pink
	}
	jobViewGradPower = []jobViewGradStop{
		{0.0, jobViewRGB{100, 181, 246}}, // blue
		{1.0, jobViewRGB{179, 136, 255}}, // lavender
	}
	jobViewGradGPU = []jobViewGradStop{
		{0.0, jobViewRGB{38, 198, 218}}, // teal
		{1.0, jobViewRGB{171, 71, 188}}, // violet
	}
)

// LoadRecentJobsForTUI loads completed jobs from agent-coord's job/history
// store over the last sinceSec seconds, optionally enriches them read-only
// with bedside's monthly jobs/*.jsonl files (silently ignoring missing dirs),
// sorts newest-first by EndTS, and caps the result at limit (if limit > 0).
func LoadRecentJobsForTUI(sinceSec float64, limit int, bedsideDir string, now int64) []TuiJobSummary {
	if now <= 0 {
		now = int64(nowFn())
	}
	since := 0.0
	if sinceSec > 0 {
		since = float64(now) - sinceSec
		if since < 0 {
			since = 0
		}
	}

	records := loadCoordJobRecords(since)

	var bedsideByID map[string]BedsideJobRecord
	bdir := defaultBedsideJobsDir(bedsideDir)
	if ds, err := readBedsideJobs(bdir, since); err == nil && ds != nil && len(ds.Records) > 0 {
		records, _, _ = mergeBedsideJobs(records, ds)
		bedsideByID = make(map[string]BedsideJobRecord, len(ds.Records))
		for _, rec := range ds.Records {
			if id := rec.LeaseID(); id != "" {
				if _, exists := bedsideByID[id]; !exists {
					bedsideByID[id] = rec
				}
			}
		}
	}

	out := make([]TuiJobSummary, 0, len(records))
	for _, r := range records {
		var bPtr *BedsideJobRecord
		if id := str(r["id"]); id != "" && bedsideByID != nil {
			if br, ok := bedsideByID[id]; ok {
				bCopy := br
				bPtr = &bCopy
			}
		}
		out = append(out, jobViewSummaryFromRecord(r, bPtr))
	}

	sort.SliceStable(out, func(i, j int) bool {
		if out[i].EndTS != out[j].EndTS {
			return out[i].EndTS > out[j].EndTS
		}
		if out[i].StartTS != out[j].StartTS {
			return out[i].StartTS > out[j].StartTS
		}
		return out[i].ID > out[j].ID
	})

	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

func jobViewSummaryFromRecord(r map[string]any, b *BedsideJobRecord) TuiJobSummary {
	s := TuiJobSummary{
		ID:            str(r["id"]),
		Unit:          firstNonEmpty(str(r["unit"]), str(r["scope"])),
		Label:         str(r["lb"]),
		Agent:         str(r["as"]),
		Repo:          str(r["repo"]),
		Active:        false,
		EndTS:         int64(math.Round(numOr(r, "t", 0))),
		WallSec:       numOr(r, "r", 0),
		WaitSec:       numOr(r, "w", 0),
		ResCores:      numOr(r, "c", 0),
		ResMemBytes:   int64(math.Round(numOr(r, "m", 0))),
		CoresAvg:      numOr(r, "ca", 0),
		CoresP95:      numOr(r, "c95", 0),
		CoresMax:      jobViewFirstPositive(numOr(r, "cp", 0), numOr(r, "cps", 0)),
		CPUUserS:      numOr(r, "cu", 0),
		CPUSysS:       numOr(r, "cs", 0),
		MemAvgBytes:   int64(math.Round(numOr(r, "ma", 0))),
		MemPeakBytes:  int64(math.Round(jobViewFirstPositive(numOr(r, "mu", 0), numOr(r, "mp", 0)))),
		IOReadBytes:   int64(math.Round(numOr(r, "rb", 0))),
		IOWriteBytes:  int64(math.Round(numOr(r, "wb", 0))),
		EnergyCPUWh:   numOr(r, "ewc", 0),
		EnergyGPUWh:   numOr(r, "ewg", 0),
		EnergyTotalWh: numOr(r, "ew", 0),
		WattsAvg:      numOr(r, "wa", 0),
		CostUSD:       numOr(r, "cost", 0),
		Currency:      str(r["cur"]),
		GPUSMAvg:      jobViewFirstPositive(numOr(r, "gu", 0), numOr(r, "gx", 0)),
		VRAMPeakBytes: int64(math.Round(numOr(r, "gm", 0))),
	}

	if cpuS, memS, ioS, ok := jobViewExtractPSI(r["ps"]); ok {
		s.PSICPUS, s.PSIMemS, s.PSIIOS = cpuS, memS, ioS
		s.HasPSI = true
	}

	if b != nil {
		if s.Unit == "" {
			s.Unit = b.Unit
		}
		if s.Label == "" {
			s.Label = b.Label
		}
		if s.Agent == "" {
			s.Agent = b.As
		}
		if s.Repo == "" && b.Repo != "" {
			s.Repo = repoLabel(b.Repo)
		}
		if s.EndTS == 0 && b.End > 0 {
			s.EndTS = b.End
		}
		if b.Start > 0 {
			s.StartTS = b.Start
		}
		if s.WallSec <= 0 && b.Wall > 0 {
			s.WallSec = float64(b.Wall)
		}
		if s.ResCores <= 0 && b.ResCores > 0 {
			s.ResCores = b.ResCores
		}
		if s.ResMemBytes <= 0 && b.ResMem > 0 {
			s.ResMemBytes = int64(math.Round(b.ResMem))
		}
		if s.CoresAvg <= 0 && b.CoresAvg > 0 {
			s.CoresAvg = b.CoresAvg
		}
		if s.CoresP95 <= 0 && b.CoresP95 > 0 {
			s.CoresP95 = b.CoresP95
		}
		if s.CoresMax <= 0 && b.CoresMax > 0 {
			s.CoresMax = b.CoresMax
		}
		if s.CPUUserS <= 0 && b.CPUUserS > 0 {
			s.CPUUserS = b.CPUUserS
		}
		if s.CPUSysS <= 0 && b.CPUSysS > 0 {
			s.CPUSysS = b.CPUSysS
		}
		if s.MemAvgBytes <= 0 && b.MemAvg > 0 {
			s.MemAvgBytes = b.MemAvg
		}
		if s.MemPeakBytes <= 0 && b.MemPeak > 0 {
			s.MemPeakBytes = b.MemPeak
		}
		if s.IOReadBytes <= 0 && b.IOR > 0 {
			s.IOReadBytes = b.IOR
		}
		if s.IOWriteBytes <= 0 && b.IOW > 0 {
			s.IOWriteBytes = b.IOW
		}
		if s.EnergyCPUWh <= 0 && b.ECPUWh > 0 {
			s.EnergyCPUWh = b.ECPUWh
		}
		if s.EnergyGPUWh <= 0 && b.EGPUWh > 0 {
			s.EnergyGPUWh = b.EGPUWh
		}
		if s.EnergyTotalWh <= 0 && b.EWh > 0 {
			s.EnergyTotalWh = b.EWh
		}
		if s.CostUSD <= 0 && b.Cost != nil && *b.Cost > 0 {
			s.CostUSD = *b.Cost
		}
		if s.Currency == "" && b.Currency != "" {
			s.Currency = b.Currency
		}
		if s.GPUSMAvg <= 0 && b.SMAvg != nil && *b.SMAvg > 0 {
			s.GPUSMAvg = *b.SMAvg
		}
		if s.VRAMPeakBytes <= 0 && b.VRAMPeak != nil && *b.VRAMPeak > 0 {
			s.VRAMPeakBytes = *b.VRAMPeak
		}
		if !s.HasPSI && (b.PSICPUS != nil || b.PSIMemS != nil || b.PSIIOS != nil) {
			if b.PSICPUS != nil {
				s.PSICPUS = *b.PSICPUS
			}
			if b.PSIMemS != nil {
				s.PSIMemS = *b.PSIMemS
			}
			if b.PSIIOS != nil {
				s.PSIIOS = *b.PSIIOS
			}
			s.HasPSI = true
		}
	}

	if s.StartTS == 0 && s.EndTS > 0 {
		if s.WallSec > 0 {
			s.StartTS = s.EndTS - int64(math.Ceil(s.WallSec))
		} else {
			s.StartTS = s.EndTS
		}
	}
	if s.WallSec <= 0 && s.EndTS > s.StartTS && s.StartTS > 0 {
		s.WallSec = float64(s.EndTS - s.StartTS)
	}
	if s.EnergyTotalWh <= 0 && (s.EnergyCPUWh > 0 || s.EnergyGPUWh > 0) {
		s.EnergyTotalWh = s.EnergyCPUWh + s.EnergyGPUWh
	}
	if s.WattsAvg <= 0 && s.EnergyTotalWh > 0 && s.WallSec > 0 {
		s.WattsAvg = s.EnergyTotalWh * 3600.0 / s.WallSec
	}
	if s.CostUSD > 0 && s.Currency == "" {
		s.Currency = "$"
	}
	if s.CoresMax > 0 && s.CoresP95 > s.CoresMax {
		s.CoresP95 = s.CoresMax
	}

	s.HasGPU = s.GPUSMAvg > 0 || s.VRAMPeakBytes > 0 || s.EnergyGPUWh > 0 ||
		(b != nil && (b.SMAvg != nil || b.VRAMPeak != nil || (b.GPUActiveS != nil && *b.GPUActiveS > 0)))
	s.State = jobViewClassifyState(r)
	return s
}

func jobViewClassifyState(r map[string]any) string {
	why := strings.ToLower(strings.TrimSpace(str(r["why"])))
	oomKills := numOr(r, "ok", 0)
	oomEvents := numOr(r, "oo", 0)
	sig := int(numOr(r, "sg", 0))
	code, hasCode := num(r["x"])

	if why == "oom" || why == "memory-cap" || oomKills > 0 || oomEvents > 0 ||
		(sig == 9 && strings.Contains(why, "mem")) {
		return "OOM"
	}
	if (hasCode && code != 0) || sig != 0 || (why != "" && why != "ok" && why != "done") {
		return "FAIL"
	}
	return "DONE"
}

func jobViewExtractPSI(raw any) (cpuS, memS, ioS float64, ok bool) {
	if raw == nil {
		return 0, 0, 0, false
	}
	firstElem := func(v any) (float64, bool) {
		switch arr := v.(type) {
		case []float64:
			if len(arr) > 0 {
				return arr[0], true
			}
		case []any:
			if len(arr) > 0 {
				if f, isNum := num(arr[0]); isNum {
					return f, true
				}
			}
		default:
			if f, isNum := num(v); isNum {
				return f, true
			}
		}
		return 0, false
	}
	switch m := raw.(type) {
	case map[string][]float64:
		if v, exists := m["c"]; exists && len(v) > 0 {
			cpuS, ok = v[0], true
		}
		if v, exists := m["m"]; exists && len(v) > 0 {
			memS, ok = v[0], true
		}
		if v, exists := m["i"]; exists && len(v) > 0 {
			ioS, ok = v[0], true
		}
	case map[string]any:
		if v, found := firstElem(m["c"]); found {
			cpuS, ok = v, true
		}
		if v, found := firstElem(m["m"]); found {
			memS, ok = v, true
		}
		if v, found := firstElem(m["i"]); found {
			ioS, ok = v, true
		}
	}
	return cpuS, memS, ioS, ok
}

// JobSummaryFromActiveLease builds a live-window TuiJobSummary ([start, now])
// from an active lease map returned by `agent-coord status`, so pressing Enter
// on an active lease opens the same full-screen telemetry graph view.
func JobSummaryFromActiveLease(lease map[string]any, now int64) TuiJobSummary {
	if now <= 0 {
		now = int64(nowFn())
	}
	if lease == nil {
		return TuiJobSummary{State: "HELD", Active: true, StartTS: now, EndTS: now}
	}

	askedTS := numOr(lease, "asked", 0)
	grantedTS := numOr(lease, "granted", 0)
	startF := grantedTS
	if startF <= 0 {
		startF = askedTS
	}
	startTS := int64(math.Floor(startF))
	if startTS <= 0 {
		startTS = now
	}
	endTS := now
	if endTS < startTS {
		endTS = startTS
	}
	wallSec := float64(endTS - startTS)
	if startF > 0 && float64(endTS) > startF {
		wallSec = float64(endTS) - startF
	}
	waitSec := 0.0
	if askedTS > 0 && grantedTS > askedTS {
		waitSec = grantedTS - askedTS
	}

	repo := str(lease["repo"])
	if repo != "" {
		repo = repoLabel(repo)
	}
	if repo == "" {
		repo = str(lease["project"])
	}

	unit := firstNonEmpty(str(lease["scope"]), firstNonEmpty(str(lease["run_unit"]), str(lease["unit"])))
	memUsed := int64(math.Round(numOr(lease, "mem_used", 0)))
	memPeak := int64(math.Round(numOr(lease, "mem_peak", 0)))
	if memUsed > memPeak {
		memPeak = memUsed
	}

	measuredCores := numOr(lease, "measured_cores", 0)
	coresPeak := math.Max(numOr(lease, "cores_peak", 0), measuredCores)

	vramBytes := int64(0)
	if vramMiB := numOr(lease, "peak_vram_mib", 0); vramMiB > 0 {
		vramBytes = int64(math.Round(vramMiB * float64(MiB)))
	} else if vb := numOr(lease, "peak_vram_bytes", 0); vb > 0 {
		vramBytes = int64(math.Round(vb))
	}
	gpuAvg := jobViewFirstPositive(numOr(lease, "gpu_pct_avg", 0), numOr(lease, "gpu_pct", 0))
	gpuPeak := numOr(lease, "gpu_pct_peak", 0)

	s := TuiJobSummary{
		ID:            str(lease["id"]),
		Unit:          unit,
		Label:         str(lease["label"]),
		Agent:         str(lease["agent"]),
		Repo:          repo,
		State:         "HELD",
		Active:        true,
		StartTS:       startTS,
		EndTS:         endTS,
		WallSec:       wallSec,
		WaitSec:       waitSec,
		ResCores:      numOr(lease, "cores", 0),
		ResMemBytes:   int64(math.Round(numOr(lease, "mem", 0))),
		CoresAvg:      measuredCores,
		CoresMax:      coresPeak,
		MemAvgBytes:   memUsed,
		MemPeakBytes:  memPeak,
		IOReadBytes:   int64(math.Round(numOr(lease, "io_read_bytes", 0))),
		IOWriteBytes:  int64(math.Round(numOr(lease, "io_write_bytes", 0))),
		EnergyTotalWh: numOr(lease, "energy_wh", 0),
		WattsAvg:      jobViewFirstPositive(numOr(lease, "watts_avg", 0), numOr(lease, "watts", 0)),
		CostUSD:       numOr(lease, "cost_usd", 0),
		Currency:      str(lease["currency"]),
		GPUSMAvg:      gpuAvg,
		VRAMPeakBytes: vramBytes,
		HasGPU:        gpuAvg > 0 || gpuPeak > 0 || vramBytes > 0,
	}
	if s.CostUSD > 0 && s.Currency == "" {
		s.Currency = "$"
	}

	// Active lease PSI fields in status are average % of elapsed wall time.
	_, hasPC := num(lease["psi_cpu_avg"])
	_, hasPM := num(lease["psi_mem_avg"])
	_, hasPI := num(lease["psi_io_avg"])
	if hasPC || hasPM || hasPI {
		s.HasPSI = true
		if wallSec > 0 {
			s.PSICPUS = numOr(lease, "psi_cpu_avg", 0) / 100.0 * wallSec
			s.PSIMemS = numOr(lease, "psi_mem_avg", 0) / 100.0 * wallSec
			s.PSIIOS = numOr(lease, "psi_io_avg", 0) / 100.0 * wallSec
		}
	}
	return s
}

// FetchJobTimeSeries queries bedside Protocol 4 history over [job.StartTS, job.EndTS+1]
// and decodes CPU, memory, power, and optional GPU series for full-screen graphing.
func FetchJobTimeSeries(ctx context.Context, job TuiJobSummary, targetCols int, hostCores float64, hostMemBytes int64) TuiJobSeries {
	_ = hostMemBytes // reserved for future host-memory ceiling normalization
	out := TuiJobSeries{
		JobID:  job.ID,
		Loaded: true,
	}

	endTS := job.EndTS
	if endTS <= 0 {
		endTS = int64(nowFn())
	}
	startTS := job.StartTS
	if startTS <= 0 {
		if job.WallSec > 0 {
			startTS = endTS - int64(math.Ceil(job.WallSec))
		} else {
			startTS = endTS - 60
		}
	}
	if endTS < startTS {
		endTS = startTS
	}
	runSec := endTS - startTS
	if runSec < 1 {
		runSec = 1
	}

	targetBuckets := max(16, targetCols*2)
	step := uint32(max(int64(1), runSec/int64(targetBuckets)))
	out.StartTS = startTS
	out.EndTS = endTS + 1
	out.StepSec = step

	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
	}

	metrics := []string{"cpu", "mem.used", "p.wall", "p.pkg", "p.cpu", "g0.u", "g0.pw", "g0.mem"}
	hist, err := jobViewHistoryQueryFn(ctx, "", startTS, endTS+1, step, metrics)
	if err != nil {
		out.Err = err.Error()
		return out
	}
	if hist == nil {
		out.Err = "empty history response"
		return out
	}

	out.Tier = hist.Tier
	if hist.Step > 0 {
		out.StepSec = hist.Step
	}

	byName := make(map[string]BedsideHistorySeries, len(hist.Series))
	for _, s := range hist.Series {
		byName[s.Name] = s
	}

	extract := func(name string, transform func(float64) float64) (vals []float64, maxVal float64, anyValid bool) {
		s, ok := byName[name]
		if !ok || len(s.Buckets) == 0 {
			return nil, 0, false
		}
		vals = make([]float64, len(s.Buckets))
		for i, b := range s.Buckets {
			if !b.Valid {
				continue
			}
			anyValid = true
			v := transform(b.Avg)
			if v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
				v = 0
			}
			vals[i] = v
			if v > maxVal {
				maxVal = v
			}
		}
		if !anyValid {
			return nil, 0, false
		}
		return vals, maxVal, true
	}

	// CPU: convert host % -> cores when hostCores > 0, else retain %.
	if hostCores > 0 {
		if vals, mx, ok := extract("cpu", func(pct float64) float64 { return pct * hostCores / 100.0 }); ok {
			out.CPUCores = vals
			out.CPUMax = mx
		}
	} else {
		out.CPUIsPct = true
		if vals, mx, ok := extract("cpu", func(pct float64) float64 { return pct }); ok {
			out.CPUCores = vals
			out.CPUMax = mx
		}
	}

	// Memory: bedside "mem.used" is in MiB -> convert to bytes.
	if vals, mx, ok := extract("mem.used", func(mib float64) float64 { return mib * float64(MiB) }); ok {
		out.MemBytes = vals
		out.MemMaxBytes = mx
	}

	// Power: prefer p.wall -> p.pkg -> p.cpu -> g0.pw.
	// Prefer the first metric in priority order with positive readings, falling
	// back to the first valid metric if all readings are zero.
	var fallbackPower []float64
	var fallbackPowerMetric string
	for _, metric := range []string{"p.wall", "p.pkg", "p.cpu", "g0.pw"} {
		vals, mx, ok := extract(metric, func(w float64) float64 { return w })
		if !ok {
			continue
		}
		if mx > 0 {
			out.PowerW = vals
			out.PowerMaxW = mx
			out.PowerMetric = metric
			break
		}
		if fallbackPower == nil {
			fallbackPower = vals
			fallbackPowerMetric = metric
		}
	}
	if len(out.PowerW) == 0 && len(fallbackPower) > 0 {
		out.PowerW = fallbackPower
		out.PowerMetric = fallbackPowerMetric
	}

	// GPU utilization %: include only when any bucket > 0.
	if vals, mx, ok := extract("g0.u", func(pct float64) float64 { return pct }); ok && mx > 0 {
		out.GPUPct = vals
		out.GPUMaxPct = mx
	}

	return out
}

// RenderFullScreenJobView renders a bedside-style full-screen job detail and
// stacked Braille telemetry graph view, returning exact height lines each
// fitted to exact width visible cells.
func RenderFullScreenJobView(job TuiJobSummary, series *TuiJobSeries, host string, width, height int, pal tuiPalette) []string {
	if height <= 0 {
		return nil
	}
	if width <= 0 {
		width = 40
	}

	header := jobViewRenderHeader(job, host, width, pal)
	maxFooter := height - len(header) - 6
	if maxFooter < 3 {
		maxFooter = max(1, height-len(header)-2)
	}
	footer := jobViewRenderFooter(job, width, maxFooter, pal)

	// Guard tiny terminals gracefully so we always return exact height lines.
	if height <= len(header) {
		out := make([]string, height)
		for i := 0; i < height; i++ {
			out[i] = tuiFit(header[i], width)
		}
		return out
	}
	if height < len(header)+len(footer)+1 {
		out := make([]string, 0, height)
		out = append(out, header...)
		rem := height - len(out)
		for i := 0; i < rem && i < len(footer); i++ {
			out = append(out, footer[i])
		}
		for len(out) < height {
			out = append(out, tuiFit("", width))
		}
		return out
	}

	midH := height - len(header) - len(footer)
	mid := jobViewRenderMiddle(job, series, width, midH, pal)

	lines := make([]string, 0, height)
	lines = append(lines, header...)
	lines = append(lines, mid...)
	lines = append(lines, footer...)
	for len(lines) < height {
		lines = append(lines, tuiFit("", width))
	}
	if len(lines) > height {
		lines = lines[:height]
	}
	for i := range lines {
		lines[i] = tuiFit(lines[i], width)
	}
	return lines
}

func jobViewRenderHeader(job TuiJobSummary, host string, width int, pal tuiPalette) []string {
	hostName := strings.TrimSpace(host)
	if hostName == "" {
		hostName = "local"
	}
	lbl := strings.TrimSpace(job.Label)
	if lbl == "" {
		lbl = firstNonEmpty(job.ID, "job")
	}

	wallStr := jobViewFmtDuration(job.WallSec)
	var rightPlain, rightStyled string
	if job.Active {
		rightPlain = fmt.Sprintf("running · %s", wallStr)
		rightStyled = pal.green + "running" + pal.reset + pal.dim + " · " + pal.reset + wallStr
	} else {
		endClock := jobViewFmtClock(job.EndTS)
		statePrefix := ""
		stateStyled := ""
		if job.State == "OOM" {
			statePrefix = "OOM · "
			stateStyled = pal.red + pal.bold + "OOM" + pal.reset + pal.dim + " · " + pal.reset
		} else if job.State == "FAIL" {
			statePrefix = "FAIL · "
			stateStyled = pal.red + "FAIL" + pal.reset + pal.dim + " · " + pal.reset
		}
		rightPlain = fmt.Sprintf("%sended %s · %s", statePrefix, endClock, wallStr)
		rightStyled = stateStyled + pal.dim + "ended " + pal.reset + endClock + pal.dim + " · " + pal.reset + wallStr
	}

	// Line 1: <bold host> · jobs · <bold label> (left) + right-aligned status.
	rightW := utf8.RuneCountInString(rightPlain)
	prefixPlain := hostName + " · jobs · "
	prefixW := utf8.RuneCountInString(prefixPlain)
	var line1 string
	if rightW+6 < width {
		availLbl := width - rightW - 2 - prefixW
		if availLbl >= 4 {
			clipLbl := truncateRunes(lbl, availLbl)
			leftStyled := pal.bold + hostName + pal.reset + pal.dim + " · jobs · " + pal.reset + pal.bold + clipLbl + pal.reset
			gap := max(1, width-tuiVisibleWidth(leftStyled)-rightW)
			line1 = leftStyled + strings.Repeat(" ", gap) + rightStyled
		} else {
			// Compact narrow fallback: omit host prefix so label + time stay legible.
			shortPrefix := "jobs · "
			availShort := max(4, width-rightW-2-utf8.RuneCountInString(shortPrefix))
			clipLbl := truncateRunes(lbl, availShort)
			leftStyled := pal.dim + shortPrefix + pal.reset + pal.bold + clipLbl + pal.reset
			gap := max(1, width-tuiVisibleWidth(leftStyled)-rightW)
			line1 = leftStyled + strings.Repeat(" ", gap) + rightStyled
		}
	} else {
		line1 = pal.bold + hostName + pal.reset + pal.dim + " · jobs · " + pal.reset + pal.bold + lbl + pal.reset
	}

	// Line 2 (muted): <id> · <unit> · agent <agent> · repo <repo>
	var meta2 []string
	if job.ID != "" {
		meta2 = append(meta2, job.ID)
	}
	if job.Unit != "" {
		meta2 = append(meta2, job.Unit)
	}
	if job.Agent != "" {
		meta2 = append(meta2, "agent "+job.Agent)
	}
	if job.Repo != "" {
		meta2 = append(meta2, "repo "+job.Repo)
	}
	line2Text := strings.Join(meta2, " · ")
	if line2Text == "" {
		line2Text = "-"
	}
	line2 := pal.dim + line2Text + pal.reset

	// Line 3 (muted): started HH:MM:SS · ended HH:MM:SS · wall 6m14s · reserved 4.0 cores 9.0G
	var meta3 []string
	meta3 = append(meta3, "started "+jobViewFmtClock(job.StartTS))
	if job.Active {
		meta3 = append(meta3, "running")
	} else {
		meta3 = append(meta3, "ended "+jobViewFmtClock(job.EndTS))
	}
	meta3 = append(meta3, "wall "+wallStr)
	if job.ResCores > 0 || job.ResMemBytes > 0 {
		var rparts []string
		if job.ResCores > 0 {
			rparts = append(rparts, fmt.Sprintf("%.1f cores", job.ResCores))
		}
		if job.ResMemBytes > 0 {
			rparts = append(rparts, jobViewFmtBytes(job.ResMemBytes))
		}
		meta3 = append(meta3, "reserved "+strings.Join(rparts, " "))
	}
	line3 := pal.dim + strings.Join(meta3, " · ") + pal.reset

	return []string{
		tuiFit(line1, width),
		tuiFit(line2, width),
		tuiFit(line3, width),
	}
}

type jobViewGraphSpec struct {
	title  string
	right  string
	values []float64
	top    float64
	grad   []jobViewGradStop
}

func jobViewRenderMiddle(job TuiJobSummary, series *TuiJobSeries, width, midH int, pal tuiPalette) []string {
	if midH <= 0 {
		return nil
	}

	// Loading state: never show fake empty graphs.
	if series == nil || !series.Loaded {
		lines := make([]string, midH)
		msgRow := midH / 2
		msg := pal.dim + "Loading time-series telemetry from bedside..." + pal.reset
		pad := max(0, (width-tuiVisibleWidth(msg))/2)
		for i := 0; i < midH; i++ {
			if i == msgRow {
				lines[i] = tuiFit(strings.Repeat(" ", pad)+msg, width)
			} else {
				lines[i] = tuiFit("", width)
			}
		}
		return lines
	}

	// Build available stacked graph panels when bedside returned buckets.
	var specs []jobViewGraphSpec
	if series.Err == "" {
		if len(series.CPUCores) > 0 {
			if series.CPUIsPct {
				top := jobNiceTopFn(math.Max(series.CPUMax, 1))
				if series.CPUMax <= 100 && top > 100 {
					top = 100
				}
				specs = append(specs, jobViewGraphSpec{
					title:  "cpu %",
					right:  fmt.Sprintf("max %.1f%% · top %s%%", series.CPUMax, jobViewFmtAxisNum(top)),
					values: series.CPUCores,
					top:    top,
					grad:   jobViewGradCPU,
				})
			} else {
				rawMax := math.Max(series.CPUMax, job.ResCores)
				top := jobNiceTopFn(math.Max(rawMax, 0.5))
				right := fmt.Sprintf("max %.2f · top %s", series.CPUMax, jobViewFmtAxisNum(top))
				if job.ResCores > 0 {
					right = fmt.Sprintf("max %.2f · reserved %.1f · top %s", series.CPUMax, job.ResCores, jobViewFmtAxisNum(top))
				}
				specs = append(specs, jobViewGraphSpec{
					title:  "cpu cores",
					right:  right,
					values: series.CPUCores,
					top:    top,
					grad:   jobViewGradCPU,
				})
			}
		}
		if len(series.MemBytes) > 0 {
			topBytes := jobViewNiceTopBytes(series.MemMaxBytes)
			specs = append(specs, jobViewGraphSpec{
				title:  "memory",
				right:  fmt.Sprintf("peak %s · top %s", jobViewFmtBytesFloat(series.MemMaxBytes), jobViewFmtBytesFloat(topBytes)),
				values: series.MemBytes,
				top:    topBytes,
				grad:   jobViewGradMem,
			})
		}
		if len(series.PowerW) > 0 {
			topW := jobNiceTopFn(math.Max(series.PowerMaxW, 1))
			right := fmt.Sprintf("max %.1fW · top %s", series.PowerMaxW, jobViewFmtAxisNum(topW))
			if job.EnergyTotalWh > 0 {
				right = fmt.Sprintf("max %.1fW · %.2fWh · top %s", series.PowerMaxW, job.EnergyTotalWh, jobViewFmtAxisNum(topW))
			}
			specs = append(specs, jobViewGraphSpec{
				title:  "power W",
				right:  right,
				values: series.PowerW,
				top:    topW,
				grad:   jobViewGradPower,
			})
		} else if len(series.GPUPct) > 0 {
			topG := jobNiceTopFn(math.Max(series.GPUMaxPct, 1))
			if series.GPUMaxPct <= 100 && topG > 100 {
				topG = 100
			}
			specs = append(specs, jobViewGraphSpec{
				title:  "gpu %",
				right:  fmt.Sprintf("max %.1f%% · top %s%%", series.GPUMaxPct, jobViewFmtAxisNum(topG)),
				values: series.GPUPct,
				top:    topG,
				grad:   jobViewGradGPU,
			})
		}
	}

	// Fallback summary meter panel when bedside daemon is unavailable or returned 0 buckets.
	if len(specs) == 0 {
		return jobViewRenderFallbackPanel(job, series.Err, width, midH, pal)
	}

	// Ensure each rendered graph gets at least 1 rule line + 1 Braille row.
	maxPanels := max(1, midH/2)
	if len(specs) > maxPanels {
		specs = specs[:maxPanels]
	}

	n := len(specs)
	graphRowsTotal := midH - n // 1 rule line per graph
	if graphRowsTotal < n {
		graphRowsTotal = n
	}
	baseH := graphRowsTotal / n
	extra := graphRowsTotal % n

	lines := make([]string, 0, midH)
	for i, sp := range specs {
		gH := baseH
		if i < extra {
			gH++
		}
		lines = append(lines, jobSectionRuleFn(sp.title, sp.right, width, pal))
		graphLines := jobBrailleRenderFn(sp.values, sp.top, width, gH, sp.grad, pal)
		for len(graphLines) < gH {
			graphLines = append(graphLines, "")
		}
		if len(graphLines) > gH {
			graphLines = graphLines[:gH]
		}
		for _, gl := range graphLines {
			lines = append(lines, tuiFit(gl, width))
		}
	}
	for len(lines) < midH {
		lines = append(lines, tuiFit("", width))
	}
	if len(lines) > midH {
		lines = lines[:midH]
	}
	return lines
}

func jobViewRenderFallbackPanel(job TuiJobSummary, errMsg string, width, midH int, pal tuiPalette) []string {
	meterW := jobViewClampInt(width/4, 8, 24)
	if width < 52 {
		meterW = 8
	}

	var rows []string
	rows = append(rows, jobSectionRuleFn("job summary", job.State, width, pal))

	// CPU meter: peak or avg vs reserved.
	cpuDenom := job.ResCores
	if cpuDenom <= 0 {
		cpuDenom = math.Max(job.CoresMax, math.Max(job.CoresAvg, 1))
	}
	cpuVal := job.CoresAvg
	if cpuVal <= 0 {
		cpuVal = job.CoresMax
	}
	cpuFrac := clamp(cpuVal/cpuDenom, 0, 1)
	var cpuStats []string
	if job.CoresAvg > 0 {
		cpuStats = append(cpuStats, fmt.Sprintf("avg %.2fc", job.CoresAvg))
	}
	if job.CoresP95 > 0 {
		p95 := job.CoresP95
		if job.CoresMax > 0 && p95 > job.CoresMax {
			p95 = job.CoresMax
		}
		cpuStats = append(cpuStats, fmt.Sprintf("p95 %.2fc", p95))
	}
	if job.CoresMax > 0 {
		cpuStats = append(cpuStats, fmt.Sprintf("max %.2fc", job.CoresMax))
	}
	if job.ResCores > 0 {
		cpuStats = append(cpuStats, fmt.Sprintf("res %.1fc", job.ResCores))
	}
	if len(cpuStats) == 0 {
		cpuStats = append(cpuStats, "no samples")
	}
	rows = append(rows, fmt.Sprintf(" %sCPU%s  %s  %s", pal.bold, pal.reset, tuiMeter(cpuFrac, meterW, pal, false), strings.Join(cpuStats, " · ")))

	// Memory meter: peak vs reserved.
	memDenom := float64(job.ResMemBytes)
	if memDenom <= 0 {
		memDenom = math.Max(float64(job.MemPeakBytes), float64(MiB))
	}
	memFrac := clamp(float64(job.MemPeakBytes)/memDenom, 0, 1)
	var memStats []string
	if job.MemAvgBytes > 0 {
		memStats = append(memStats, "avg "+jobViewFmtBytes(job.MemAvgBytes))
	}
	if job.MemPeakBytes > 0 {
		memStats = append(memStats, "peak "+jobViewFmtBytes(job.MemPeakBytes))
	}
	if job.ResMemBytes > 0 {
		memStats = append(memStats, "res "+jobViewFmtBytes(job.ResMemBytes))
	}
	if len(memStats) == 0 {
		memStats = append(memStats, "no samples")
	}
	rows = append(rows, fmt.Sprintf(" %sMEM%s  %s  %s", pal.bold, pal.reset, tuiMeter(memFrac, meterW, pal, false), strings.Join(memStats, " · ")))

	// Optional GPU meter.
	if job.HasGPU {
		gpuFrac := clamp(job.GPUSMAvg/100.0, 0, 1)
		gDetail := fmt.Sprintf("sm %.0f%%", job.GPUSMAvg)
		if job.VRAMPeakBytes > 0 {
			gDetail += " · vram " + jobViewFmtBytes(job.VRAMPeakBytes)
		}
		if job.EnergyGPUWh > 0 {
			gDetail += fmt.Sprintf(" · %.2fWh", job.EnergyGPUWh)
		}
		rows = append(rows, fmt.Sprintf(" %sGPU%s  %s  %s", pal.bold, pal.reset, tuiMeter(gpuFrac, meterW, pal, false), gDetail))
	}

	// Energy / power summary if measured.
	if job.EnergyTotalWh > 0 || job.WattsAvg > 0 {
		amber := jobViewAmberColor(pal)
		var eParts []string
		if job.WattsAvg > 0 {
			eParts = append(eParts, fmt.Sprintf("avg %.1fW", job.WattsAvg))
		}
		if job.EnergyTotalWh > 0 {
			eParts = append(eParts, fmt.Sprintf("total %.2fWh", job.EnergyTotalWh))
		}
		if job.CostUSD > 0 {
			eParts = append(eParts, "cost "+formatEnergyCost(job.CostUSD, job.Currency))
		}
		rows = append(rows, fmt.Sprintf(" %sPWR%s  %s%s%s", pal.bold, pal.reset, amber, strings.Join(eParts, " · "), pal.reset))
	}

	// Wait / I/O / PSI detail row if room.
	var misc []string
	if job.WaitSec > 0 {
		misc = append(misc, "wait "+jobViewFmtDuration(job.WaitSec))
	}
	if job.IOReadBytes > 0 || job.IOWriteBytes > 0 {
		misc = append(misc, fmt.Sprintf("io %s/%s", jobViewFmtBytes(job.IOReadBytes), jobViewFmtBytes(job.IOWriteBytes)))
	}
	if job.HasPSI {
		misc = append(misc, fmt.Sprintf("psi cpu %.1fs mem %.1fs io %.1fs", job.PSICPUS, job.PSIMemS, job.PSIIOS))
	}
	if len(misc) > 0 {
		rows = append(rows, " "+pal.dim+strings.Join(misc, " · ")+pal.reset)
	}

	// Dim explanation note at bottom of fallback panel.
	noteReason := strings.TrimSpace(errMsg)
	if noteReason == "" {
		noteReason = "no time-series buckets in window"
	}
	note := " " + pal.dim + fmt.Sprintf("time-series graphs need local bedside daemon (%s)", noteReason) + pal.reset

	if len(rows) >= midH {
		rows = rows[:max(0, midH-1)]
	}
	if midH >= 2 && len(rows) < midH-1 {
		rows = append(rows, "")
	}
	rows = append(rows, note)

	out := make([]string, 0, midH)
	for _, r := range rows {
		out = append(out, tuiFit(r, width))
	}
	for len(out) < midH {
		out = append(out, tuiFit("", width))
	}
	if len(out) > midH {
		out = out[:midH]
	}
	return out
}

func jobViewWrapParts(parts []string, sep string, width int, prefixStyle, suffixStyle string) []string {
	if len(parts) == 0 {
		return nil
	}
	sepW := utf8.RuneCountInString(sep)
	var lines []string
	cur := parts[0]
	curW := utf8.RuneCountInString(cur)
	for _, p := range parts[1:] {
		pw := utf8.RuneCountInString(p)
		if curW+sepW+pw <= width {
			cur += sep + p
			curW += sepW + pw
		} else {
			lines = append(lines, tuiFit(prefixStyle+cur+suffixStyle, width))
			cur = p
			curW = pw
		}
	}
	lines = append(lines, tuiFit(prefixStyle+cur+suffixStyle, width))
	return lines
}

func jobViewRenderFooter(job TuiJobSummary, width, maxLines int, pal tuiPalette) []string {
	// Line 1: cores avg 2.80 · p95 4.00 · max 4.02 · cpu user 860.4s · sys 186.4s
	var cpuParts []string
	cpuParts = append(cpuParts, fmt.Sprintf("cores avg %.2f", job.CoresAvg))
	if job.CoresP95 > 0 {
		p95 := job.CoresP95
		if job.CoresMax > 0 && p95 > job.CoresMax {
			p95 = job.CoresMax
		}
		cpuParts = append(cpuParts, fmt.Sprintf("p95 %.2f", p95))
	}
	cpuParts = append(cpuParts, fmt.Sprintf("max %.2f", job.CoresMax))
	if job.CPUUserS > 0 || job.CPUSysS > 0 {
		cpuParts = append(cpuParts, fmt.Sprintf("cpu user %.1fs", job.CPUUserS))
		cpuParts = append(cpuParts, fmt.Sprintf("sys %.1fs", job.CPUSysS))
	}

	// Line 2: mem avg 2.8G · peak 4.3G · io read 0B · written 0B
	var memParts []string
	if job.MemAvgBytes > 0 {
		memParts = append(memParts, "mem avg "+jobViewFmtBytes(job.MemAvgBytes))
		memParts = append(memParts, "peak "+jobViewFmtBytes(job.MemPeakBytes))
	} else {
		memParts = append(memParts, "mem peak "+jobViewFmtBytes(job.MemPeakBytes))
	}
	if width < 52 {
		memParts = append(memParts, fmt.Sprintf("io %s/%s", jobViewFmtBytes(job.IOReadBytes), jobViewFmtBytes(job.IOWriteBytes)))
	} else {
		memParts = append(memParts, "io read "+jobViewFmtBytes(job.IOReadBytes))
		memParts = append(memParts, "written "+jobViewFmtBytes(job.IOWriteBytes))
	}

	// Line 3 (warm amber #f6c453): energy cpu 3.32Wh · gpu 0.00Wh · total 3.32Wh · cost $0.0018
	var energyParts []string
	energyStyle := pal.dim
	if job.EnergyTotalWh > 0 || job.EnergyCPUWh > 0 || job.EnergyGPUWh > 0 || job.CostUSD > 0 {
		eCPU := job.EnergyCPUWh
		if eCPU == 0 && job.EnergyGPUWh == 0 && job.EnergyTotalWh > 0 {
			eCPU = job.EnergyTotalWh
		}
		energyParts = append(energyParts,
			fmt.Sprintf("energy cpu %.2fWh", eCPU),
			fmt.Sprintf("gpu %.2fWh", job.EnergyGPUWh),
			fmt.Sprintf("total %.2fWh", job.EnergyTotalWh),
		)
		if job.CostUSD > 0 {
			energyParts = append(energyParts, "cost "+formatEnergyCost(job.CostUSD, job.Currency))
		}
		energyStyle = jobViewAmberColor(pal)
	} else if job.WattsAvg > 0 {
		energyParts = append(energyParts, fmt.Sprintf("energy avg %.1fW", job.WattsAvg), "total 0.00Wh")
		energyStyle = jobViewAmberColor(pal)
	} else {
		energyParts = append(energyParts, "energy cpu 0.00Wh", "gpu 0.00Wh", "total 0.00Wh")
	}

	// Line 4: omitted when !job.HasPSI && !job.HasGPU (+1 row for Braille graphs on macOS/Windows).
	var line4Parts []string
	if job.HasPSI {
		if width < 52 {
			line4Parts = append(line4Parts, fmt.Sprintf("psi cpu %.1fs", job.PSICPUS), fmt.Sprintf("mem %.1fs", job.PSIMemS), fmt.Sprintf("io %.1fs", job.PSIIOS))
		} else {
			line4Parts = append(line4Parts, fmt.Sprintf("pressure stalls cpu %.1fs · mem %.1fs · io %.1fs",
				job.PSICPUS, job.PSIMemS, job.PSIIOS))
		}
	}
	if job.HasGPU {
		gpuSeg := fmt.Sprintf("gpu sm %.0f%%", job.GPUSMAvg)
		if job.VRAMPeakBytes > 0 {
			gpuSeg += " · vram " + jobViewFmtBytes(job.VRAMPeakBytes)
		}
		line4Parts = append(line4Parts, gpuSeg)
	}

	var out []string
	out = append(out, jobViewWrapParts(cpuParts, " · ", width, "", "")...)
	out = append(out, jobViewWrapParts(memParts, " · ", width, "", "")...)
	out = append(out, jobViewWrapParts(energyParts, " · ", width, energyStyle, pal.reset)...)
	if len(line4Parts) > 0 {
		out = append(out, jobViewWrapParts(line4Parts, " · ", width, pal.dim, pal.reset)...)
	}
	if maxLines > 0 && len(out) > maxLines {
		// Fall back to 1-line-per-group fitted lines on ultra-short terminals
		// so the Braille graphs keep vertical room.
		compact := make([]string, 0, 4)
		compact = append(compact, tuiFit(strings.Join(cpuParts, " · "), width))
		compact = append(compact, tuiFit(strings.Join(memParts, " · "), width))
		compact = append(compact, tuiFit(energyStyle+strings.Join(energyParts, " · ")+pal.reset, width))
		if len(line4Parts) > 0 {
			compact = append(compact, tuiFit(pal.dim+strings.Join(line4Parts, " · ")+pal.reset, width))
		}
		if len(compact) > maxLines {
			compact = compact[:maxLines]
		}
		return compact
	}
	return out
}

// ---------------------------------------------------------------- Braille fallback & formatting helpers

// jobViewRenderBrailleGraph is a self-contained 2x4 Braille vertical-gradient
// area graph renderer used by default until wired to tui_braille.go.
func jobViewRenderBrailleGraph(values []float64, maxVal float64, width, height int, grad []jobViewGradStop, pal tuiPalette) []string {
	if height <= 0 {
		return nil
	}
	if width <= 0 {
		return make([]string, height)
	}
	if maxVal <= 0 {
		for _, v := range values {
			if v > maxVal {
				maxVal = v
			}
		}
		if maxVal <= 0 {
			maxVal = 1
		}
	}

	subCols := width * 2
	subRows := height * 4
	sampled := jobViewResampleSeries(values, subCols)

	// Braille dot bits indexed by [subCol 0..1][subRowFromTop 0..3].
	dotBits := [2][4]rune{
		{0x01, 0x02, 0x04, 0x40},
		{0x08, 0x10, 0x20, 0x80},
	}

	// Precompute filled sub-row count (0..subRows) for each horizontal sub-column.
	filled := make([]int, subCols)
	for x, v := range sampled {
		if v <= 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			continue
		}
		frac := v / maxVal
		if frac > 1 {
			frac = 1
		}
		h := int(math.Round(frac * float64(subRows)))
		if h == 0 {
			h = 1 // keep non-zero activity visible on the baseline
		}
		if h > subRows {
			h = subRows
		}
		filled[x] = h
	}

	lines := make([]string, height)
	for row := 0; row < height; row++ {
		var b strings.Builder
		b.Grow(width * 4)
		rowColor := ""
		if pal.color && len(grad) > 0 {
			// t=0 at bottom row, t=1 at top row.
			t := 1.0
			if height > 1 {
				t = 1.0 - float64(row)/float64(height-1)
			}
			rgb := jobViewSampleGrad(grad, t)
			rowColor = fmt.Sprintf("\x1b[38;2;%d;%d;%dm", rgb[0], rgb[1], rgb[2])
			b.WriteString(rowColor)
		}
		for col := 0; col < width; col++ {
			var mask rune
			for dx := 0; dx < 2; dx++ {
				fh := filled[col*2+dx]
				if fh <= 0 {
					continue
				}
				for dy := 0; dy < 4; dy++ {
					// Sub-row index counted upward from the bottom of the graph.
					globalSubFromTop := row*4 + dy
					subFromBottom := subRows - 1 - globalSubFromTop
					if subFromBottom < fh {
						mask |= dotBits[dx][dy]
					}
				}
			}
			if mask == 0 {
				b.WriteByte(' ')
			} else {
				b.WriteRune(0x2800 + mask)
			}
		}
		if rowColor != "" {
			b.WriteString(pal.reset)
		}
		lines[row] = b.String()
	}
	return lines
}

// jobViewResampleSeries resamples values into n horizontal sub-columns:
// max-pooling when downsampling (preserving peaks) and linear interpolation
// when upsampling (keeping short windows smooth).
func jobViewResampleSeries(values []float64, n int) []float64 {
	if n <= 0 {
		return nil
	}
	out := make([]float64, n)
	m := len(values)
	if m == 0 {
		return out
	}
	if m == 1 {
		for i := range out {
			out[i] = values[0]
		}
		return out
	}
	if m >= n {
		// Downsample by max over each bucket slice so spikes are never lost.
		for i := 0; i < n; i++ {
			lo := i * m / n
			hi := (i + 1) * m / n
			if hi <= lo {
				hi = lo + 1
			}
			if hi > m {
				hi = m
			}
			best := values[lo]
			for j := lo + 1; j < hi; j++ {
				if values[j] > best {
					best = values[j]
				}
			}
			out[i] = best
		}
		return out
	}
	// Upsample linearly across [0, m-1].
	for i := 0; i < n; i++ {
		pos := float64(i) * float64(m-1) / float64(n-1)
		lo := int(math.Floor(pos))
		hi := min(m-1, lo+1)
		frac := pos - float64(lo)
		out[i] = values[lo]*(1-frac) + values[hi]*frac
	}
	return out
}

func jobViewSampleGrad(stops []jobViewGradStop, t float64) jobViewRGB {
	if len(stops) == 0 {
		return jobViewRGB{200, 200, 200}
	}
	if t <= stops[0].At || len(stops) == 1 {
		return stops[0].Color
	}
	last := stops[len(stops)-1]
	if t >= last.At {
		return last.Color
	}
	for i := 0; i+1 < len(stops); i++ {
		a, b := stops[i], stops[i+1]
		if t >= a.At && t <= b.At {
			span := b.At - a.At
			if span <= 0 {
				return b.Color
			}
			u := (t - a.At) / span
			return jobViewRGB{
				uint8(math.Round(float64(a.Color[0])*(1-u) + float64(b.Color[0])*u)),
				uint8(math.Round(float64(a.Color[1])*(1-u) + float64(b.Color[1])*u)),
				uint8(math.Round(float64(a.Color[2])*(1-u) + float64(b.Color[2])*u)),
			}
		}
	}
	return last.Color
}

// jobViewSectionRule renders a crisp bedside-style section header:
//
//	── cpu cores ───────── max 4.02 · reserved 4.0 · top 5 ──
func jobViewSectionRule(left, right string, width int, pal tuiPalette) string {
	if width <= 0 {
		return ""
	}
	if width < 8 {
		return tuiFit(left, width)
	}
	leftClip := truncateRunes(left, max(2, width-6))
	leftPart := pal.dim + "── " + pal.reset + pal.bold + leftClip + pal.reset + " "
	leftW := 3 + utf8.RuneCountInString(leftClip) + 1

	rightPart := ""
	rightW := 0
	if right != "" {
		// Reserve at least 1 middle dash + " ──" (3) after right.
		maxRight := width - leftW - 5
		if maxRight >= 3 {
			rClip := truncateRunes(right, maxRight)
			rightPart = " " + pal.dim + rClip + " ──" + pal.reset
			rightW = 1 + utf8.RuneCountInString(rClip) + 3
		}
	}
	if rightPart == "" {
		dashes := max(0, width-leftW)
		return tuiFit(leftPart+pal.dim+strings.Repeat("─", dashes)+pal.reset, width)
	}
	dashes := max(1, width-leftW-rightW)
	return tuiFit(leftPart+pal.dim+strings.Repeat("─", dashes)+pal.reset+rightPart, width)
}

// jobViewNiceTop rounds v up to a clean 1-2-5 axis ceiling (e.g. 4.02 -> 5, 56.3 -> 100).
func jobViewNiceTop(v float64) float64 {
	if v <= 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return 1
	}
	exp := math.Floor(math.Log10(v))
	pow := math.Pow(10, exp)
	norm := v / pow
	var mult float64
	switch {
	case norm <= 1.0:
		mult = 1
	case norm <= 2.0:
		mult = 2
	case norm <= 5.0:
		mult = 5
	default:
		mult = 10
	}
	return mult * pow
}

// jobViewNiceTopBytes rounds a byte peak up cleanly in GiB or MiB units with
// modest headroom (e.g. 4.3G -> 5.0G).
func jobViewNiceTopBytes(peakBytes float64) float64 {
	if peakBytes <= 0 {
		return float64(GiB)
	}
	if peakBytes >= float64(GiB) {
		gib := peakBytes / float64(GiB)
		return jobNiceTopFn(gib) * float64(GiB)
	}
	if peakBytes >= float64(MiB) {
		mib := peakBytes / float64(MiB)
		return jobNiceTopFn(mib) * float64(MiB)
	}
	return jobNiceTopFn(peakBytes)
}

func jobViewAmberColor(pal tuiPalette) string {
	if !pal.color {
		return ""
	}
	return "\x1b[38;2;246;196;83m"
}

func jobViewFmtDuration(sec float64) string {
	if sec <= 0 || math.IsNaN(sec) || math.IsInf(sec, 0) {
		return "0s"
	}
	total := int64(math.Round(sec))
	if total < 60 {
		return fmt.Sprintf("%ds", total)
	}
	if total < 3600 {
		return fmt.Sprintf("%dm%02ds", total/60, total%60)
	}
	h := total / 3600
	m := (total % 3600) / 60
	s := total % 60
	if s == 0 {
		return fmt.Sprintf("%dh%02dm", h, m)
	}
	return fmt.Sprintf("%dh%02dm%02ds", h, m, s)
}

func jobViewFmtClock(ts int64) string {
	if ts <= 0 {
		return "-"
	}
	return time.Unix(ts, 0).Format("15:04:05")
}

func jobViewFmtBytes(b int64) string {
	if b <= 0 {
		return "0B"
	}
	return humanBytesShort(float64(b))
}

func jobViewFmtBytesFloat(b float64) string {
	if b <= 0 || math.IsNaN(b) || math.IsInf(b, 0) {
		return "0B"
	}
	return humanBytesShort(b)
}

func jobViewFmtAxisNum(v float64) string {
	if v == math.Trunc(v) && math.Abs(v) < 1e9 {
		return fmt.Sprintf("%d", int64(v))
	}
	return fmt.Sprintf("%.1f", v)
}

func jobViewFirstPositive(a, b float64) float64 {
	if a > 0 {
		return a
	}
	if b > 0 {
		return b
	}
	return 0
}

func jobViewClampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
