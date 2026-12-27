package meter

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// TuiJobSummary is a unified view model for both completed agent-coord/bedside
// jobs and currently active leases shown in the TUI job list & full-screen
// telemetry graph view.
type TuiJobSummary struct {
	ID            string  `json:"id,omitempty"`
	Host          string  `json:"host,omitempty"`
	Unit          string  `json:"unit,omitempty"`
	Label         string  `json:"label,omitempty"`
	Agent         string  `json:"agent,omitempty"`
	Repo          string  `json:"repo,omitempty"`
	State         string  `json:"state,omitempty"` // "HELD" / "DONE" / "OOM" / "FAIL"
	Active        bool    `json:"active,omitempty"`
	StartTS       int64   `json:"start_ts,omitempty"`
	EndTS         int64   `json:"end_ts,omitempty"`
	WallSec       float64 `json:"wall_sec,omitempty"`
	WaitSec       float64 `json:"wait_sec,omitempty"`
	ResCores      float64 `json:"res_cores,omitempty"`
	ResMemBytes   int64   `json:"res_mem_bytes,omitempty"`
	CoresAvg      float64 `json:"cores_avg,omitempty"`
	CoresP95      float64 `json:"cores_p95,omitempty"`
	CoresMax      float64 `json:"cores_max,omitempty"`
	CPUUserS      float64 `json:"cpu_user_s,omitempty"`
	CPUSysS       float64 `json:"cpu_sys_s,omitempty"`
	MemAvgBytes   int64   `json:"mem_avg_bytes,omitempty"`
	MemPeakBytes  int64   `json:"mem_peak_bytes,omitempty"`
	IOReadBytes   int64   `json:"io_read_bytes,omitempty"`
	IOWriteBytes  int64   `json:"io_write_bytes,omitempty"`
	EnergyCPUWh   float64 `json:"energy_cpu_wh,omitempty"`
	EnergyGPUWh   float64 `json:"energy_gpu_wh,omitempty"`
	EnergyTotalWh float64 `json:"energy_total_wh,omitempty"`
	WattsAvg      float64 `json:"watts_avg,omitempty"`
	CostUSD       float64 `json:"cost_usd,omitempty"`
	PowerCostUSD  float64 `json:"power_cost_usd,omitempty"`
	Currency      string  `json:"currency,omitempty"`
	GPUSMAvg      float64 `json:"gpu_sm_avg,omitempty"`
	VRAMPeakBytes int64   `json:"vram_peak_bytes,omitempty"`
	HasGPU        bool    `json:"has_gpu,omitempty"`
	PSICPUS       float64 `json:"psi_cpu_s,omitempty"`
	PSIMemS       float64 `json:"psi_mem_s,omitempty"`
	PSIIOS        float64 `json:"psi_io_s,omitempty"`
	HasPSI        bool    `json:"has_psi,omitempty"`
}

// TuiJobSeries holds decoded time-series telemetry fetched from bedside
// Protocol 4 for one job's [StartTS, EndTS] execution window.
type TuiJobSeries struct {
	JobID       string
	Host        string
	SSHTarget   string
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
// TuiPowerTotals holds untruncated window-wide job electricity totals computed
// before capping recentJobs for display (50 local / 100 fleet).
type TuiPowerTotals struct {
	TotalWh         float64            `json:"total_wh,omitempty"`
	ByCurrency      map[string]float64 `json:"by_currency,omitempty"`
	LocalUnpricedWh float64            `json:"local_unpriced_wh,omitempty"`
	SeenJobKeys     map[string]bool    `json:"-"` // normalized host\x00id for lease dedup
}

func normalizeJobHostKey(host, localHost string) string {
	h := strings.TrimSpace(host)
	if h == "" || isLocalFleetTarget(h) {
		return "__local__"
	}
	if localHost != "" && strings.EqualFold(shortFleetHost(h), shortFleetHost(localHost)) {
		return "__local__"
	}
	return strings.ToLower(shortFleetHost(h))
}

func normalizeJobSeenKey(host, id, localHost string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return ""
	}
	return normalizeJobHostKey(host, localHost) + "\x00" + id
}

func summarizeJobsPowerTotals(jobs []TuiJobSummary, localHost string) TuiPowerTotals {
	var tot TuiPowerTotals
	for i := range jobs {
		j := &jobs[i]
		if k := normalizeJobSeenKey(j.Host, j.ID, localHost); k != "" {
			if tot.SeenJobKeys == nil {
				tot.SeenJobKeys = make(map[string]bool, len(jobs))
			}
			tot.SeenJobKeys[k] = true
		}
		if j.EnergyTotalWh > 0 {
			tot.TotalWh += j.EnergyTotalWh
		}
		if pc := jobViewPowerCost(*j); pc > 0 {
			cur := firstNonEmpty(strings.TrimSpace(j.Currency), "$")
			if tot.ByCurrency == nil {
				tot.ByCurrency = make(map[string]float64, 2)
			}
			tot.ByCurrency[cur] += pc
		} else if j.EnergyTotalWh > 0 && normalizeJobHostKey(j.Host, localHost) == "__local__" {
			tot.LocalUnpricedWh += j.EnergyTotalWh
		}
	}
	return tot
}

func cloneTuiPowerTotals(src *TuiPowerTotals) *TuiPowerTotals {
	if src == nil {
		return nil
	}
	cp := TuiPowerTotals{
		TotalWh:         src.TotalWh,
		LocalUnpricedWh: src.LocalUnpricedWh,
	}
	if len(src.ByCurrency) > 0 {
		cp.ByCurrency = make(map[string]float64, len(src.ByCurrency))
		for k, v := range src.ByCurrency {
			cp.ByCurrency[k] = v
		}
	}
	if len(src.SeenJobKeys) > 0 {
		cp.SeenJobKeys = make(map[string]bool, len(src.SeenJobKeys))
		for k, v := range src.SeenJobKeys {
			cp.SeenJobKeys[k] = v
		}
	}
	return &cp
}

func mergeTuiPowerTotals(dst *TuiPowerTotals, src TuiPowerTotals, includeLocalUnpriced bool) {
	if dst == nil {
		return
	}
	dst.TotalWh += src.TotalWh
	if includeLocalUnpriced {
		dst.LocalUnpricedWh += src.LocalUnpricedWh
	}
	if len(src.ByCurrency) > 0 {
		if dst.ByCurrency == nil {
			dst.ByCurrency = map[string]float64{}
		}
		for k, v := range src.ByCurrency {
			if v > 0 {
				dst.ByCurrency[k] += v
			}
		}
	}
	if len(src.SeenJobKeys) > 0 {
		if dst.SeenJobKeys == nil {
			dst.SeenJobKeys = map[string]bool{}
		}
		for k, v := range src.SeenJobKeys {
			if v {
				dst.SeenJobKeys[k] = true
			}
		}
	}
}

type tuiJobsFileStamp struct {
	size  int64
	mtime int64
}

// coordJobPresenceMask records which optional telemetry keys were explicitly
// present on a coordinator job record, matching mergeBedsideJobs's !has(dst, k)
// rounding semantics without allocating or deep-copying map[string]any.
type coordJobPresenceMask uint16

const (
	coordHasEW coordJobPresenceMask = 1 << iota
	coordHasEWC
	coordHasEWG
	coordHasWA
	coordHasCost
	coordHasCur
	coordHasGM
	coordHasGU
	coordHasRB
	coordHasWB
	coordHasPS
)

type tuiCachedCoordJob struct {
	endTime float64
	summary TuiJobSummary
	present coordJobPresenceMask
}

type tuiCachedCoordFile struct {
	stamp       tuiJobsFileStamp
	cachedSince float64
	minEnd      float64
	maxEnd      float64
	jobs        []tuiCachedCoordJob
}

type tuiCachedBedsideFile struct {
	stamp   tuiJobsFileStamp
	minEnd  int64
	maxEnd  int64
	records []BedsideJobRecord
}

var tuiJobsFileCache struct {
	mu           sync.Mutex
	coordFiles   map[string]tuiCachedCoordFile
	bedsideFiles map[string]tuiCachedBedsideFile
	histFiles    map[string]tuiCachedCoordFile
}

var onCoordHistoryFileParsed func(path string)

const tuiJobsFileCacheMaxEntries = 256

func isDefaultReadJobsFn() bool {
	return reflect.ValueOf(readJobsFn).Pointer() == reflect.ValueOf(readJobs).Pointer()
}

type coordJobJSONLine struct {
	ID    string          `json:"id"`
	Host  string          `json:"host"`
	Unit  string          `json:"unit"`
	Scope string          `json:"scope"`
	LB    string          `json:"lb"`
	As    string          `json:"as"`
	Repo  string          `json:"repo"`
	T     float64         `json:"t"`
	R     float64         `json:"r"`
	W     float64         `json:"w"`
	C     float64         `json:"c"`
	M     float64         `json:"m"`
	CA    float64         `json:"ca"`
	C95   float64         `json:"c95"`
	CP    float64         `json:"cp"`
	CPS   float64         `json:"cps"`
	CU    float64         `json:"cu"`
	CS    float64         `json:"cs"`
	MA    float64         `json:"ma"`
	MU    float64         `json:"mu"`
	MP    float64         `json:"mp"`
	RB    *float64        `json:"rb"`
	WB    *float64        `json:"wb"`
	EWC   *float64        `json:"ewc"`
	EWG   *float64        `json:"ewg"`
	EW    *float64        `json:"ew"`
	WA    *float64        `json:"wa"`
	Cost  *float64        `json:"cost"`
	Cur   *string         `json:"cur"`
	GU    *float64        `json:"gu"`
	GX    float64         `json:"gx"`
	GM    *float64        `json:"gm"`
	PS    json.RawMessage `json:"ps"`
	Why   string          `json:"why"`
	OK    float64         `json:"ok"`
	OO    float64         `json:"oo"`
	SG    float64         `json:"sg"`
	X     *float64        `json:"x"`
}

func coordRecordPresenceMask(r map[string]any) coordJobPresenceMask {
	var m coordJobPresenceMask
	if has(r, "ew") {
		m |= coordHasEW
	}
	if has(r, "ewc") {
		m |= coordHasEWC
	}
	if has(r, "ewg") {
		m |= coordHasEWG
	}
	if has(r, "wa") {
		m |= coordHasWA
	}
	if has(r, "cost") {
		m |= coordHasCost
	}
	if has(r, "cur") {
		m |= coordHasCur
	}
	if has(r, "gm") {
		m |= coordHasGM
	}
	if has(r, "gu") {
		m |= coordHasGU
	}
	if has(r, "rb") {
		m |= coordHasRB
	}
	if has(r, "wb") {
		m |= coordHasWB
	}
	if has(r, "ps") {
		m |= coordHasPS
	}
	return m
}

func parseCoordJobLineToCached(raw []byte) (tuiCachedCoordJob, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return tuiCachedCoordJob{}, false
	}
	var jl coordJobJSONLine
	// Route records containing JSON nulls (e.g. {"gu":null,"gx":80}) through the
	// map fallback so explicit-null key presence matches mergeBedsideJobs/has().
	if bytes.Contains(trimmed, []byte("null")) || json.Unmarshal(trimmed, &jl) != nil {
		var r map[string]any
		if json.Unmarshal(trimmed, &r) != nil || r == nil {
			return tuiCachedCoordJob{}, false
		}
		return tuiCachedCoordJob{
			endTime: numOr(r, "t", 0),
			summary: jobViewSummaryFromRecordRaw(r),
			present: coordRecordPresenceMask(r),
		}, true
	}
	var mask coordJobPresenceMask
	s := TuiJobSummary{
		ID:           jl.ID,
		Host:         shortFleetHost(jl.Host),
		Unit:         firstNonEmpty(jl.Unit, jl.Scope),
		Label:        jl.LB,
		Agent:        jl.As,
		Repo:         jl.Repo,
		Active:       false,
		EndTS:        int64(math.Round(jl.T)),
		WallSec:      jl.R,
		WaitSec:      jl.W,
		ResCores:     jl.C,
		ResMemBytes:  int64(math.Round(jl.M)),
		CoresAvg:     jl.CA,
		CoresP95:     jl.C95,
		CoresMax:     jobViewFirstPositive(jl.CP, jl.CPS),
		CPUUserS:     jl.CU,
		CPUSysS:      jl.CS,
		MemAvgBytes:  int64(math.Round(jl.MA)),
		MemPeakBytes: int64(math.Round(jobViewFirstPositive(jl.MU, jl.MP))),
	}
	if jl.RB != nil {
		mask |= coordHasRB
		s.IOReadBytes = int64(math.Round(*jl.RB))
	}
	if jl.WB != nil {
		mask |= coordHasWB
		s.IOWriteBytes = int64(math.Round(*jl.WB))
	}
	if jl.EWC != nil {
		mask |= coordHasEWC
		s.EnergyCPUWh = *jl.EWC
	}
	if jl.EWG != nil {
		mask |= coordHasEWG
		s.EnergyGPUWh = *jl.EWG
	}
	if jl.EW != nil {
		mask |= coordHasEW
		s.EnergyTotalWh = *jl.EW
	}
	if jl.WA != nil {
		mask |= coordHasWA
		s.WattsAvg = *jl.WA
	}
	if jl.Cost != nil {
		mask |= coordHasCost
		s.CostUSD = *jl.Cost
	}
	if jl.Cur != nil {
		mask |= coordHasCur
		s.Currency = *jl.Cur
	}
	var gu float64
	if jl.GU != nil {
		mask |= coordHasGU
		gu = *jl.GU
	}
	s.GPUSMAvg = jobViewFirstPositive(gu, jl.GX)
	if jl.GM != nil {
		mask |= coordHasGM
		s.VRAMPeakBytes = int64(math.Round(*jl.GM))
	}
	if len(jl.PS) > 0 && !bytes.Equal(bytes.TrimSpace(jl.PS), []byte("null")) {
		mask |= coordHasPS
		var psRaw any
		if json.Unmarshal(jl.PS, &psRaw) == nil {
			if cpuS, memS, ioS, ok := jobViewExtractPSI(psRaw); ok {
				s.PSICPUS, s.PSIMemS, s.PSIIOS = cpuS, memS, ioS
				s.HasPSI = true
			}
		}
	}
	why := strings.ToLower(strings.TrimSpace(jl.Why))
	sig := int(jl.SG)
	if why == "oom" || why == "memory-cap" || jl.OK > 0 || jl.OO > 0 ||
		(sig == 9 && strings.Contains(why, "mem")) {
		s.State = "OOM"
	} else if (jl.X != nil && *jl.X != 0) || sig != 0 || (why != "" && why != "ok" && why != "done") {
		s.State = "FAIL"
	} else {
		s.State = "DONE"
	}
	return tuiCachedCoordJob{
		endTime: jl.T,
		summary: s,
		present: mask,
	}, true
}

func readCoordJobFileCached(path string) tuiCachedCoordFile {
	fi, err := os.Stat(path)
	if err != nil {
		return tuiCachedCoordFile{}
	}
	stamp := tuiJobsFileStamp{size: fi.Size(), mtime: fi.ModTime().UnixNano()}
	tuiJobsFileCache.mu.Lock()
	if entry, ok := tuiJobsFileCache.coordFiles[path]; ok && entry.stamp == stamp {
		tuiJobsFileCache.mu.Unlock()
		return entry
	}
	tuiJobsFileCache.mu.Unlock()

	rc, err := openHistoryFile(path)
	if err != nil {
		return tuiCachedCoordFile{}
	}
	defer rc.Close()

	var jobs []tuiCachedCoordJob
	minEnd, maxEnd := math.Inf(1), math.Inf(-1)
	sc := bufio.NewScanner(rc)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for sc.Scan() {
		if job, ok := parseCoordJobLineToCached(sc.Bytes()); ok {
			if job.endTime < minEnd {
				minEnd = job.endTime
			}
			if job.endTime > maxEnd {
				maxEnd = job.endTime
			}
			jobs = append(jobs, job)
		}
	}
	if len(jobs) == 0 {
		minEnd, maxEnd = 0, 0
	}
	entry := tuiCachedCoordFile{stamp: stamp, minEnd: minEnd, maxEnd: maxEnd, jobs: jobs}

	tuiJobsFileCache.mu.Lock()
	if tuiJobsFileCache.coordFiles == nil || len(tuiJobsFileCache.coordFiles) >= tuiJobsFileCacheMaxEntries {
		tuiJobsFileCache.coordFiles = make(map[string]tuiCachedCoordFile)
	}
	tuiJobsFileCache.coordFiles[path] = entry
	tuiJobsFileCache.mu.Unlock()
	return entry
}

func readCoordHistoryFileCached(path string, stamp tuiJobsFileStamp, since float64) tuiCachedCoordFile {
	tuiJobsFileCache.mu.Lock()
	if entry, ok := tuiJobsFileCache.histFiles[path]; ok && entry.stamp == stamp && entry.cachedSince <= since {
		tuiJobsFileCache.mu.Unlock()
		return entry
	}
	tuiJobsFileCache.mu.Unlock()

	rc, err := openHistoryFile(path)
	if err != nil {
		return tuiCachedCoordFile{}
	}
	defer rc.Close()

	var histEvents []map[string]any
	endedSub := []byte(`"ended"`)
	sc := bufio.NewScanner(rc)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for sc.Scan() {
		trimmed := bytes.TrimSpace(sc.Bytes())
		if len(trimmed) == 0 || !bytes.Contains(trimmed, endedSub) {
			continue
		}
		if since > 0 {
			if ts, ok := extractHistoryLineTime(trimmed); ok && ts < since {
				continue
			}
		}
		var e map[string]any
		if json.Unmarshal(trimmed, &e) == nil && e != nil && numOr(e, "time", 0) >= since {
			histEvents = append(histEvents, e)
		}
	}
	if onCoordHistoryFileParsed != nil {
		onCoordHistoryFileParsed(path)
	}

	recs := jobsFromHistory(histEvents)
	jobs := make([]tuiCachedCoordJob, 0, len(recs))
	minEnd, maxEnd := math.Inf(1), math.Inf(-1)
	for _, r := range recs {
		endT := numOr(r, "t", 0)
		if endT < minEnd {
			minEnd = endT
		}
		if endT > maxEnd {
			maxEnd = endT
		}
		jobs = append(jobs, tuiCachedCoordJob{
			endTime: endT,
			summary: jobViewSummaryFromRecordRaw(r),
			present: coordRecordPresenceMask(r),
		})
	}
	if len(jobs) == 0 {
		minEnd, maxEnd = 0, 0
	}
	entry := tuiCachedCoordFile{
		stamp:       stamp,
		cachedSince: since,
		minEnd:      minEnd,
		maxEnd:      maxEnd,
		jobs:        jobs,
	}

	tuiJobsFileCache.mu.Lock()
	if tuiJobsFileCache.histFiles == nil || len(tuiJobsFileCache.histFiles) >= tuiJobsFileCacheMaxEntries {
		tuiJobsFileCache.histFiles = make(map[string]tuiCachedCoordFile)
	}
	tuiJobsFileCache.histFiles[path] = entry
	tuiJobsFileCache.mu.Unlock()
	return entry
}

func loadCoordHistoryJobsCached(since float64) []tuiCachedCoordJob {
	histPath := HistoryFile
	files := historyFiles(histPath)
	useMtimeSkip := since > 0 && math.Abs(nowFn()-float64(time.Now().Unix())) < 300
	var out []tuiCachedCoordJob
	for _, name := range files {
		fi, err := os.Stat(name)
		if err != nil {
			continue
		}
		if useMtimeSkip && name != histPath && float64(fi.ModTime().Unix())+60 < since {
			continue
		}
		stamp := tuiJobsFileStamp{size: fi.Size(), mtime: fi.ModTime().UnixNano()}
		cf := readCoordHistoryFileCached(name, stamp, since)
		if len(cf.jobs) == 0 || cf.maxEnd < since {
			continue
		}
		if cf.minEnd >= since {
			out = append(out, cf.jobs...)
			continue
		}
		for _, j := range cf.jobs {
			if j.endTime >= since {
				out = append(out, j)
			}
		}
	}
	return out
}

func readBedsideJobFileCached(path string) tuiCachedBedsideFile {
	fi, err := os.Stat(path)
	if err != nil {
		return tuiCachedBedsideFile{}
	}
	stamp := tuiJobsFileStamp{size: fi.Size(), mtime: fi.ModTime().UnixNano()}
	tuiJobsFileCache.mu.Lock()
	if entry, ok := tuiJobsFileCache.bedsideFiles[path]; ok && entry.stamp == stamp {
		tuiJobsFileCache.mu.Unlock()
		return entry
	}
	tuiJobsFileCache.mu.Unlock()

	recs, err := readBedsideJobFile(path, 0)
	if err != nil {
		return tuiCachedBedsideFile{}
	}
	var minEnd, maxEnd int64
	if len(recs) > 0 {
		minEnd, maxEnd = recs[0].End, recs[0].End
		for i := 1; i < len(recs); i++ {
			if recs[i].End < minEnd {
				minEnd = recs[i].End
			}
			if recs[i].End > maxEnd {
				maxEnd = recs[i].End
			}
		}
	}
	entry := tuiCachedBedsideFile{stamp: stamp, minEnd: minEnd, maxEnd: maxEnd, records: recs}

	tuiJobsFileCache.mu.Lock()
	if tuiJobsFileCache.bedsideFiles == nil || len(tuiJobsFileCache.bedsideFiles) >= tuiJobsFileCacheMaxEntries {
		tuiJobsFileCache.bedsideFiles = make(map[string]tuiCachedBedsideFile)
	}
	tuiJobsFileCache.bedsideFiles[path] = entry
	tuiJobsFileCache.mu.Unlock()
	return entry
}

func loadBedsideJobRecordsCached(dir string, since float64) []BedsideJobRecord {
	if dir == "" {
		return nil
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return nil
	}
	minMonth := ""
	if since > 0 {
		minMonth = time.Unix(int64(since), 0).UTC().Format("2006-01")
	}
	paths, _ := filepath.Glob(filepath.Join(dir, "*.jsonl*"))
	sort.Strings(paths)
	var files []tuiCachedBedsideFile
	total := 0
	for _, p := range paths {
		base := filepath.Base(p)
		stem := strings.SplitN(base, ".", 2)[0]
		if !monthPattern.MatchString(stem) {
			continue
		}
		if minMonth != "" && stem < minMonth {
			continue
		}
		cf := readBedsideJobFileCached(p)
		if len(cf.records) == 0 || float64(cf.maxEnd) < since {
			continue
		}
		files = append(files, cf)
		total += len(cf.records)
	}
	// Fast path: single matching file where every record is within [since, +inf) —
	// return read-only slice directly with zero copy.
	if len(files) == 1 && float64(files[0].minEnd) >= since {
		return files[0].records
	}
	if total == 0 {
		return nil
	}
	out := make([]BedsideJobRecord, 0, total)
	for _, cf := range files {
		if float64(cf.minEnd) >= since {
			out = append(out, cf.records...)
			continue
		}
		for _, rec := range cf.records {
			if float64(rec.End) >= since {
				out = append(out, rec)
			}
		}
	}
	return out
}

func loadCoordCachedJobsForTUI(since float64) []tuiCachedCoordJob {
	if !isDefaultReadJobsFn() || !isDefaultReadHistoryFn() {
		records := loadCoordJobRecords(since)
		out := make([]tuiCachedCoordJob, 0, len(records))
		for _, r := range records {
			out = append(out, tuiCachedCoordJob{
				endTime: numOr(r, "t", 0),
				summary: jobViewSummaryFromRecordRaw(r),
				present: coordRecordPresenceMask(r),
			})
		}
		return out
	}

	dir := filepath.Join(filepath.Dir(StateFile), "jobs")
	month := time.Unix(int64(math.Max(since, 0)), 0).UTC().Format("2006-01")
	paths, _ := filepath.Glob(filepath.Join(dir, "*.jsonl*"))
	sort.Strings(paths)

	var files []tuiCachedCoordFile
	total := 0
	for _, p := range paths {
		name := strings.SplitN(filepath.Base(p), ".", 2)[0]
		if !monthPattern.MatchString(name) || name < month {
			continue
		}
		cf := readCoordJobFileCached(p)
		if len(cf.jobs) == 0 || cf.maxEnd < since {
			continue
		}
		files = append(files, cf)
		total += len(cf.jobs)
	}
	histAll := loadCoordHistoryJobsCached(since)
	hasHist := len(histAll) > 0
	// Fast path: single matching file, all jobs >= since, no history fallback jobs —
	// return read-only slice directly with zero copy and zero map allocation.
	if !hasHist && len(files) == 1 && files[0].minEnd >= since {
		return files[0].jobs
	}

	out := make([]tuiCachedCoordJob, 0, total)
	var seen map[string]bool
	if hasHist {
		seen = make(map[string]bool, total)
	}
	for _, cf := range files {
		if cf.minEnd >= since && !hasHist {
			out = append(out, cf.jobs...)
			continue
		}
		for _, j := range cf.jobs {
			if j.endTime >= since {
				out = append(out, j)
				if seen != nil {
					seen[j.summary.ID] = true
				}
			}
		}
	}
	if hasHist {
		for _, j := range histAll {
			if j.endTime >= since && !seen[j.summary.ID] {
				out = append(out, j)
			}
		}
	}
	return out
}

// applyBedsideDirectFallback fills any remaining zero/missing fields on s from b
// without overlay rounding, matching jobViewSummaryFromRecord's post-overlay stage.
func applyBedsideDirectFallback(s *TuiJobSummary, b *BedsideJobRecord) {
	if b == nil {
		return
	}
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

// enrichJobSummaryFromBedside applies bedside telemetry directly onto a coord
// TuiJobSummary without allocating intermediate map[string]any records.
func enrichJobSummaryFromBedside(s *TuiJobSummary, b *BedsideJobRecord, present coordJobPresenceMask) {
	if b == nil {
		return
	}
	// First apply the mergeBedsideJobs overlay semantics (rounded values for keys
	// absent from the coord record).
	wall := float64(b.Wall)
	if wall <= 0 && b.End > b.Start && b.Start > 0 {
		wall = float64(b.End - b.Start)
	}
	if present&coordHasEW == 0 && b.EWh > 0 {
		s.EnergyTotalWh = round(b.EWh, 3)
	}
	if present&coordHasEWC == 0 && b.ECPUWh > 0 {
		s.EnergyCPUWh = round(b.ECPUWh, 3)
	}
	if present&coordHasEWG == 0 && b.EGPUWh > 0 {
		s.EnergyGPUWh = round(b.EGPUWh, 3)
	}
	if present&coordHasWA == 0 && b.EWh > 0 && wall > 0 {
		s.WattsAvg = round(b.EWh*3600.0/wall, 1)
	}
	if present&coordHasCost == 0 && b.Cost != nil && *b.Cost > 0 {
		s.CostUSD = round(*b.Cost, 4)
	}
	if present&coordHasCur == 0 && b.Cost != nil && *b.Cost > 0 && b.Currency != "" {
		s.Currency = b.Currency
	}
	if present&coordHasGM == 0 && b.VRAMPeak != nil && *b.VRAMPeak > 0 {
		s.VRAMPeakBytes = *b.VRAMPeak
	}
	if present&coordHasGU == 0 && b.SMAvg != nil && *b.SMAvg > 0 {
		s.GPUSMAvg = jobViewFirstPositive(round(*b.SMAvg, 1), s.GPUSMAvg)
	}
	if present&coordHasRB == 0 && b.IOR > 0 {
		s.IOReadBytes = b.IOR
	}
	if present&coordHasWB == 0 && b.IOW > 0 {
		s.IOWriteBytes = b.IOW
	}
	if present&coordHasPS == 0 && (b.PSICPUS != nil || b.PSIMemS != nil || b.PSIIOS != nil) {
		if b.PSICPUS != nil {
			s.PSICPUS = round(*b.PSICPUS, 1)
		}
		if b.PSIMemS != nil {
			s.PSIMemS = round(*b.PSIMemS, 1)
		}
		if b.PSIIOS != nil {
			s.PSIIOS = round(*b.PSIIOS, 1)
		}
		s.HasPSI = true
	}

	applyBedsideDirectFallback(s, b)
}

func finalizeJobSummary(s *TuiJobSummary, b *BedsideJobRecord) {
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
	if s.CostUSD > 0 {
		s.PowerCostUSD = s.CostUSD
	}
	if s.CoresMax > 0 && s.CoresP95 > s.CoresMax {
		s.CoresP95 = s.CoresMax
	}
	s.HasGPU = s.GPUSMAvg > 0 || s.VRAMPeakBytes > 0 || s.EnergyGPUWh > 0 ||
		(b != nil && (b.SMAvg != nil || b.VRAMPeak != nil || (b.GPUActiveS != nil && *b.GPUActiveS > 0)))
}

// jobViewSummaryFromBedside builds a TuiJobSummary directly from a bedside-only
// BedsideJobRecord with identical field values and rounding as
// jobViewSummaryFromRecord(bedsideJobToCoordRecord(b), &b), without allocating
// any intermediate map[string]any.
func jobViewSummaryFromBedside(b *BedsideJobRecord) TuiJobSummary {
	wall := float64(b.Wall)
	if wall <= 0 && b.End > b.Start && b.Start > 0 {
		wall = float64(b.End - b.Start)
	}
	s := TuiJobSummary{
		ID:          b.LeaseID(),
		Unit:        b.Unit,
		Label:       b.Label,
		Agent:       b.As,
		State:       "DONE",
		Active:      false,
		StartTS:     b.Start,
		EndTS:       b.End,
		WallSec:     wall,
		ResCores:    b.ResCores,
		ResMemBytes: int64(math.Round(b.ResMem)),
		CoresP95:    b.CoresP95,
		MemAvgBytes: b.MemAvg,
	}
	if b.Repo != "" {
		s.Repo = repoLabel(b.Repo)
	}
	if b.CPUUserS > 0 || b.CPUSysS > 0 {
		s.CPUUserS = round(b.CPUUserS, 1)
		s.CPUSysS = round(b.CPUSysS, 1)
	}
	if b.CoresAvg > 0 {
		s.CoresAvg = round(b.CoresAvg, 2)
	}
	if b.CoresMax > 0 {
		s.CoresMax = round(b.CoresMax, 2)
	}
	if b.MemPeak > 0 {
		s.MemPeakBytes = b.MemPeak
	}
	if b.IOR > 0 {
		s.IOReadBytes = b.IOR
	}
	if b.IOW > 0 {
		s.IOWriteBytes = b.IOW
	}
	if b.PSICPUS != nil || b.PSIMemS != nil || b.PSIIOS != nil {
		if b.PSICPUS != nil {
			s.PSICPUS = round(*b.PSICPUS, 1)
		}
		if b.PSIMemS != nil {
			s.PSIMemS = round(*b.PSIMemS, 1)
		}
		if b.PSIIOS != nil {
			s.PSIIOS = round(*b.PSIIOS, 1)
		}
		s.HasPSI = true
	}
	if b.VRAMPeak != nil && *b.VRAMPeak > 0 {
		s.VRAMPeakBytes = *b.VRAMPeak
	}
	if b.SMAvg != nil && *b.SMAvg > 0 {
		s.GPUSMAvg = round(*b.SMAvg, 1)
	}
	if b.EWh > 0 {
		s.EnergyTotalWh = round(b.EWh, 3)
		if wall > 0 {
			s.WattsAvg = round(b.EWh*3600.0/wall, 1)
		}
	}
	if b.ECPUWh > 0 {
		s.EnergyCPUWh = round(b.ECPUWh, 3)
	}
	if b.EGPUWh > 0 {
		s.EnergyGPUWh = round(b.EGPUWh, 3)
	}
	if b.Cost != nil && *b.Cost > 0 {
		s.CostUSD = round(*b.Cost, 4)
		if b.Currency != "" {
			s.Currency = b.Currency
		}
	}
	applyBedsideDirectFallback(&s, b)
	finalizeJobSummary(&s, b)
	return s
}

func LoadRecentJobsForTUI(sinceSec float64, limit int, bedsideDir string, now int64) []TuiJobSummary {
	jobs, _ := LoadRecentJobsForTUIWithTotals(sinceSec, limit, bedsideDir, now)
	return jobs
}

func LoadRecentJobsForTUIWithTotals(sinceSec float64, limit int, bedsideDir string, now int64) ([]TuiJobSummary, TuiPowerTotals) {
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

	coordJobs := loadCoordCachedJobsForTUI(since)
	bdir := defaultBedsideJobsDir(bedsideDir)
	bedRecs := loadBedsideJobRecordsCached(bdir, since)

	var bedsideByID map[string]int
	if len(bedRecs) > 0 {
		bedsideByID = make(map[string]int, len(bedRecs))
		for i := range bedRecs {
			if id := bedRecs[i].LeaseID(); id != "" {
				if _, exists := bedsideByID[id]; !exists {
					bedsideByID[id] = i
				}
			}
		}
	}

	localHost := shortFleetHost(LocalHostLabel())
	out := make([]TuiJobSummary, 0, len(coordJobs)+len(bedRecs))
	var seenCoordID map[string]bool
	if len(bedRecs) > 0 && len(coordJobs) > 0 {
		seenCoordID = make(map[string]bool, len(coordJobs))
	}
	for _, cj := range coordJobs {
		summary := cj.summary
		var bPtr *BedsideJobRecord
		if summary.ID != "" {
			if seenCoordID != nil {
				seenCoordID[summary.ID] = true
			}
			if bedsideByID != nil {
				if idx, ok := bedsideByID[summary.ID]; ok {
					bPtr = &bedRecs[idx]
					enrichJobSummaryFromBedside(&summary, bPtr, cj.present)
				}
			}
		}
		finalizeJobSummary(&summary, bPtr)
		if summary.Host == "" {
			summary.Host = localHost
		}
		out = append(out, summary)
	}
	if len(bedRecs) > 0 {
		seenBedside := make(map[string]bool, len(bedRecs))
		for i := range bedRecs {
			b := &bedRecs[i]
			id := b.LeaseID()
			if id != "" {
				if seenBedside[id] {
					continue
				}
				seenBedside[id] = true
				if seenCoordID[id] {
					continue
				}
			}
			summary := jobViewSummaryFromBedside(b)
			if summary.Host == "" {
				summary.Host = localHost
			}
			out = append(out, summary)
		}
	}

	// Compute full-window power totals BEFORE truncating recentJobs for display.
	totals := summarizeJobsPowerTotals(out, localHost)

	jobSummaryMoreRecent := func(a, b *TuiJobSummary, idxA, idxB int) bool {
		if a.EndTS != b.EndTS {
			return a.EndTS > b.EndTS
		}
		if a.StartTS != b.StartTS {
			return a.StartTS > b.StartTS
		}
		if a.ID != b.ID {
			return a.ID > b.ID
		}
		return idxA < idxB
	}

	// When limit << len(out), select top-K indices via a small min-heap instead of
	// sorting thousands of ~280-byte TuiJobSummary structs.
	if limit > 0 && len(out) > limit*4 {
		heap := make([]int, 0, limit)
		siftUp := func(i int) {
			for i > 0 {
				p := (i - 1) / 2
				// Min-heap root is the LEAST recent element among the top-K so far.
				if !jobSummaryMoreRecent(&out[heap[i]], &out[heap[p]], heap[i], heap[p]) {
					heap[i], heap[p] = heap[p], heap[i]
					i = p
				} else {
					break
				}
			}
		}
		siftDown := func(i int) {
			n := len(heap)
			for {
				l := 2*i + 1
				if l >= n {
					break
				}
				minChild := l
				if r := l + 1; r < n && !jobSummaryMoreRecent(&out[heap[r]], &out[heap[l]], heap[r], heap[l]) {
					minChild = r
				}
				if !jobSummaryMoreRecent(&out[heap[minChild]], &out[heap[i]], heap[minChild], heap[i]) {
					heap[i], heap[minChild] = heap[minChild], heap[i]
					i = minChild
				} else {
					break
				}
			}
		}
		for i := range out {
			if len(heap) < limit {
				heap = append(heap, i)
				siftUp(len(heap) - 1)
			} else if jobSummaryMoreRecent(&out[i], &out[heap[0]], i, heap[0]) {
				heap[0] = i
				siftDown(0)
			}
		}
		sort.Slice(heap, func(i, j int) bool {
			return jobSummaryMoreRecent(&out[heap[i]], &out[heap[j]], heap[i], heap[j])
		})
		top := make([]TuiJobSummary, len(heap))
		for i, idx := range heap {
			top[i] = out[idx]
		}
		return top, totals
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
	return out, totals
}

func jobViewSummaryFromRecordRaw(r map[string]any) TuiJobSummary {
	s := TuiJobSummary{
		ID:            str(r["id"]),
		Host:          shortFleetHost(str(r["host"])),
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
	s.State = jobViewClassifyState(r)
	return s
}

func jobViewSummaryFromRecord(r map[string]any, b *BedsideJobRecord) TuiJobSummary {
	s := jobViewSummaryFromRecordRaw(r)
	applyBedsideDirectFallback(&s, b)
	finalizeJobSummary(&s, b)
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
		Host:          shortFleetHost(str(lease["host"])),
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
		PowerCostUSD:  jobViewFirstPositive(numOr(lease, "power_cost_usd", 0), numOr(lease, "cost_usd", 0)),
		Currency:      str(lease["currency"]),
		GPUSMAvg:      gpuAvg,
		VRAMPeakBytes: vramBytes,
		HasGPU:        gpuAvg > 0 || gpuPeak > 0 || vramBytes > 0,
	}
	if s.CostUSD <= 0 && s.PowerCostUSD > 0 {
		s.CostUSD = s.PowerCostUSD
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
	return FetchJobTimeSeriesWithPeers(ctx, job, targetCols, hostCores, hostMemBytes, nil)
}

// FetchJobTimeSeriesWithPeers queries local or remote (encrypted+authenticated
// `ssh ... bedside connect --stdio`) bedside Protocol 4 history over
// [job.StartTS, job.EndTS+1], using knownPeers for short-host -> SSH target
// resolution and an in-memory TTL cache for instant round-trip navigation.
func FetchJobTimeSeriesWithPeers(ctx context.Context, job TuiJobSummary, targetCols int, hostCores float64, hostMemBytes int64, knownPeers []string) TuiJobSeries {
	s, _ := fetchJobTimeSeriesInternal(ctx, job, targetCols, hostCores, hostMemBytes, knownPeers, false)
	return s
}

// tryCachedRemoteJobTimeSeries serves a remote job's telemetry strictly from
// the in-memory cache with a single lookup and is guaranteed never to dial SSH.
func tryCachedRemoteJobTimeSeries(job TuiJobSummary, targetCols int, hostCores float64, hostMemBytes int64) (TuiJobSeries, bool) {
	if job.Host == "" || isLocalFleetTarget(job.Host) {
		return TuiJobSeries{}, false
	}
	return fetchJobTimeSeriesInternal(context.Background(), job, targetCols, hostCores, hostMemBytes, nil, true)
}

func fetchJobTimeSeriesInternal(ctx context.Context, job TuiJobSummary, targetCols int, hostCores float64, hostMemBytes int64, knownPeers []string, cacheOnly bool) (TuiJobSeries, bool) {
	_ = hostMemBytes // reserved for future host-memory ceiling normalization
	out := TuiJobSeries{
		JobID:  job.ID,
		Host:   shortFleetHost(job.Host),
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

	metrics := []string{"cpu", "mem.used", "p.wall", "p.pkg", "p.cpu", "g0.u", "g0.pw", "g0.mem"}

	var hist *BedsideHistory
	var remoteInfo BedsideInfo
	var err error
	isRemote := job.Host != "" && !isLocalFleetTarget(job.Host)
	if isRemote {
		if cachedHist, cachedInfo, cachedTarget, ok := remoteBedsideCacheGet(job.Host, "job", job.ID, startTS, endTS, job.Active); ok {
			hist = cachedHist
			remoteInfo = cachedInfo
			out.SSHTarget = cachedTarget
		} else {
			if cacheOnly {
				return TuiJobSeries{}, false
			}
			if cachedTarget, cachedErr, ok := remoteBedsideErrCacheGet(job.Host, "job"); ok {
				out.SSHTarget = cachedTarget
				out.Err = cachedErr.Error()
				return out, false
			}
			sshTarget, rerr := resolveRemoteBedsideSSHTarget(job.Host, knownPeers)
			if rerr != nil {
				out.Err = rerr.Error()
				return out, false
			}
			out.SSHTarget = sshTarget
			callerCtx := ctx
			if ctx == nil {
				ctx = context.Background()
			}
			if _, hasDeadline := ctx.Deadline(); !hasDeadline {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, remoteBedsideFetchTimeout)
				defer cancel()
			}
			hist, remoteInfo, err = remoteBedsideHistoryQueryFn(ctx, sshTarget, startTS, endTS+1, step, metrics)
			if err != nil {
				if callerCtx == nil || callerCtx.Err() == nil {
					remoteBedsideErrCachePut(job.Host, "job", sshTarget, err)
				}
				out.Err = err.Error()
				return out, false
			}
			if hist != nil {
				remoteBedsideCachePut(job.Host, "job", job.ID, startTS, endTS, job.Active, hist, remoteInfo, sshTarget)
			}
		}
		// Prefer authoritative core count announced by the remote bedside daemon.
		if remoteInfo.Cores > 0 {
			hostCores = float64(remoteInfo.Cores)
		}
	} else {
		if cacheOnly {
			return TuiJobSeries{}, false
		}
		if ctx == nil {
			ctx = context.Background()
		}
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
		}
		hist, err = jobViewHistoryQueryFn(ctx, "", startTS, endTS+1, step, metrics)
		if err != nil {
			out.Err = err.Error()
			return out, false
		}
	}
	if hist == nil {
		out.Err = "empty history response"
		return out, false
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

	// Power: prefer p.wall -> p.pkg -> p.cpu -> g0.pw -> any remote GPU power series.
	// Prefer the first metric in priority order with positive readings, falling
	// back to the first valid metric if all readings are zero.
	powerCandidates := []string{"p.wall", "p.pkg", "p.cpu", "g0.pw"}
	for _, pw := range remoteInfo.GPUPowerSeries {
		if pw != "" && !contains(powerCandidates, pw) {
			powerCandidates = append(powerCandidates, pw)
		}
	}
	var fallbackPower []float64
	var fallbackPowerMetric string
	for _, metric := range powerCandidates {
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

	return out, true
}

// TuiJobViewState holds interactive UI state for RenderFullScreenJobViewWithState.
type TuiJobViewState struct {
	Cursor        int  // selected index in BuildJobAssocRows
	Scroll        int  // vertical scroll offset in Associated Sessions panel
	ScrubCol      int  // -1 = inactive; 0..plotWidth-1 = active synchronized timeline crosshair
	ScrubPinned   bool // true when pinned via [/] or left-click
	Privacy       int  // 0 = off, 1 = names/ids/hosts/repos, 2 = also costs/jobIDs
	LinkedLoading bool // true while linked sessions are still loading
	LinkedErr     string
	redactor      *tuiPrivacyRedactor
	cache         *tuiJobViewCache
}

// DefaultJobViewState returns a fresh interactive state for opening a job view.
func DefaultJobViewState() TuiJobViewState {
	return TuiJobViewState{
		ScrubCol: -1,
	}
}

// TuiJobViewLayout records 0-based rendered hit zones within the Job View frame
// for smooth mouse hover/click on graphs and Associated Sessions & Subagents.
type TuiJobViewLayout struct {
	GraphTopRow   int
	GraphBotRow   int
	GraphWidth    int
	AssocStartRow int
	AssocStartIdx int
	AssocVisCount int
	AssocRowMap   []int // visible row offset -> row index in BuildJobAssocRows
}

// TuiJobAssocRow is one selectable row in the Job View's Associated Sessions &
// Subagents tree (Depth 0 = root session, Depth 1 = matched subagent).
type TuiJobAssocRow struct {
	Kind          string // "session" or "subagent"
	Session       LinkedSession
	Subagent      *LinkedSubagent
	MatchKind     string // "direct" or "overlap"
	Depth         int    // 0 = session, 1 = nested subagent
	IsLastSibling bool
	ParentIsLast  bool
}

// TuiJobInspectPoint holds synchronized telemetry readings at a scrubbed
// timeline column across CPU, Memory, Power, and optional GPU graphs.
type TuiJobInspectPoint struct {
	Col       int
	Timestamp int64
	CPU       float64
	CPUIsPct  bool
	HasCPU    bool
	MemBytes  float64
	HasMem    bool
	PowerW    float64
	HasPower  bool
	GPUPct    float64
	HasGPU    bool
}

// JobViewStepScrub moves the Job View timeline crosshair left/right by delta
// columns (1 column per press for delta = ±1, matching smooth mouse hover).
func JobViewStepScrub(state *TuiJobViewState, plotWidth, delta int) {
	if state == nil || plotWidth <= 0 {
		return
	}
	if state.ScrubCol < 0 || state.ScrubCol >= plotWidth {
		if delta < 0 {
			state.ScrubCol = plotWidth - 1
		} else {
			state.ScrubCol = 0
		}
	} else {
		state.ScrubCol += delta
		if state.ScrubCol < 0 {
			state.ScrubCol = 0
		} else if state.ScrubCol >= plotWidth {
			state.ScrubCol = plotWidth - 1
		}
	}
	state.ScrubPinned = true
}

// JobInspectAtCol samples synchronized CPU / Memory / Power / GPU readings at
// 0-based timeline column col in [0, plotWidth-1].
func JobInspectAtCol(job TuiJobSummary, series *TuiJobSeries, col, plotWidth int) TuiJobInspectPoint {
	pt := TuiJobInspectPoint{Col: col}
	if series == nil || plotWidth <= 0 || col < 0 || col >= plotWidth {
		return pt
	}
	startTS := series.StartTS
	endTS := series.EndTS
	if startTS <= 0 {
		startTS = job.StartTS
	}
	if endTS <= 0 {
		endTS = job.EndTS
	}
	if endTS < startTS {
		endTS = startTS
	}
	frac := 0.0
	if plotWidth > 1 {
		frac = float64(col) / float64(plotWidth-1)
	}
	if startTS > 0 {
		pt.Timestamp = startTS + int64(math.Round(frac*float64(max(int64(0), endTS-startTS))))
	}
	if v, ok := sampleSeriesAtCol(series.CPUCores, col, plotWidth); ok {
		pt.CPU = v
		pt.CPUIsPct = series.CPUIsPct
		pt.HasCPU = true
	}
	if v, ok := sampleSeriesAtCol(series.MemBytes, col, plotWidth); ok {
		pt.MemBytes = v
		pt.HasMem = true
	}
	if v, ok := sampleSeriesAtCol(series.PowerW, col, plotWidth); ok {
		pt.PowerW = v
		pt.HasPower = true
	}
	if v, ok := sampleSeriesAtCol(series.GPUPct, col, plotWidth); ok {
		pt.GPUPct = v
		pt.HasGPU = true
	}
	return pt
}

// BuildJobAssocRows flattens matched sessions and their nested subagents into
// an ordered hierarchical tree list for the Job View's Associated Sessions pane.
func BuildJobAssocRows(linked []TuiJobLinkedSession) []TuiJobAssocRow {
	if len(linked) == 0 {
		return nil
	}
	rows := make([]TuiJobAssocRow, 0, len(linked)*2)
	for i, ls := range linked {
		isLastSess := i == len(linked)-1
		rows = append(rows, TuiJobAssocRow{
			Kind:          "session",
			Session:       ls.Session,
			MatchKind:     ls.MatchKind,
			Depth:         0,
			IsLastSibling: isLastSess,
		})
		for j, sub := range ls.Subagents {
			subCopy := sub.Subagent
			subCopy.Usage = cloneTokenUsage(sub.Subagent.Usage)
			rows = append(rows, TuiJobAssocRow{
				Kind:          "subagent",
				Session:       ls.Session,
				Subagent:      &subCopy,
				MatchKind:     sub.MatchKind,
				Depth:         1,
				IsLastSibling: j == len(ls.Subagents)-1,
				ParentIsLast:  isLastSess,
			})
		}
	}
	return rows
}

type jobAssocSessionKey struct {
	host           string
	kind           string
	session        string
	repo           string
	cwd            string
	branch         string
	model          string
	title          string
	firstTS        int64
	lastTS         int64
	ownUsage       TokenUsage
	subagentCount  int
	subagentUsage  TokenUsage
	totalUsage     TokenUsage
	subagentsLen   int
	subagentsPtr   *LinkedSubagent
	coordJobCount  int
	coordCoreSec   uint64
	coordOOMs      int
	coordEnergyWh  uint64
	coordPowerCost uint64
	coordCurrency  string
	coordJobsLen   int
	coordJobsPtr   *LinkedCoordJob
	linkedPRsLen   int
	linkedPRsPtr   *string
}

func makeJobAssocSessionKey(s LinkedSession) jobAssocSessionKey {
	subagentsLen := -1
	if s.Subagents != nil {
		subagentsLen = len(s.Subagents)
	}
	coordJobsLen := -1
	if s.CoordJobs != nil {
		coordJobsLen = len(s.CoordJobs)
	}
	linkedPRsLen := -1
	if s.LinkedPRs != nil {
		linkedPRsLen = len(s.LinkedPRs)
	}
	k := jobAssocSessionKey{
		host:           s.Host,
		kind:           s.Kind,
		session:        s.Session,
		repo:           s.Repo,
		cwd:            s.Cwd,
		branch:         s.Branch,
		model:          s.Model,
		title:          s.Title,
		firstTS:        s.FirstTS,
		lastTS:         s.LastTS,
		ownUsage:       s.OwnUsage,
		subagentCount:  s.SubagentCount,
		subagentUsage:  s.SubagentUsage,
		totalUsage:     s.TotalUsage,
		subagentsLen:   subagentsLen,
		coordJobCount:  s.CoordJobCount,
		coordCoreSec:   math.Float64bits(s.CoordCoreSec),
		coordOOMs:      s.CoordOOMs,
		coordEnergyWh:  math.Float64bits(s.CoordEnergyWh),
		coordPowerCost: math.Float64bits(s.CoordPowerCost),
		coordCurrency:  s.CoordCurrency,
		coordJobsLen:   coordJobsLen,
		linkedPRsLen:   linkedPRsLen,
	}
	if len(s.Subagents) > 0 {
		k.subagentsPtr = &s.Subagents[0]
	}
	if len(s.CoordJobs) > 0 {
		k.coordJobsPtr = &s.CoordJobs[0]
	}
	if len(s.LinkedPRs) > 0 {
		k.linkedPRsPtr = &s.LinkedPRs[0]
	}
	return k
}

func redactJobAssocRows(rows []TuiJobAssocRow, r *tuiPrivacyRedactor) []TuiJobAssocRow {
	if r == nil || r.level <= 0 || len(rows) == 0 {
		return rows
	}
	out := make([]TuiJobAssocRow, len(rows))
	var redactedBySession map[jobAssocSessionKey]LinkedSession
	var lastKey jobAssocSessionKey
	var lastRedacted LinkedSession
	hasLast := false
	for i, row := range rows {
		key := makeJobAssocSessionKey(row.Session)
		if hasLast && key == lastKey {
			row.Session = lastRedacted
		} else if cached, ok := redactedBySession[key]; ok {
			row.Session = cached
			lastKey = key
			lastRedacted = cached
			hasLast = true
		} else {
			redacted := RedactLinkedSession(row.Session, r)
			if redactedBySession == nil {
				redactedBySession = make(map[jobAssocSessionKey]LinkedSession, 4)
			}
			redactedBySession[key] = redacted
			row.Session = redacted
			lastKey = key
			lastRedacted = redacted
			hasLast = true
		}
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

func redactJobSeries(series *TuiJobSeries, r *tuiPrivacyRedactor) *TuiJobSeries {
	if series == nil || r == nil || r.level <= 0 {
		return series
	}
	cp := *series
	rawHost := cp.Host
	rawTarget := cp.SSHTarget
	if cp.Host != "" {
		cp.Host = r.host(cp.Host)
	}
	if cp.SSHTarget != "" {
		cp.SSHTarget = r.host(cp.SSHTarget)
	}
	if cp.Err != "" {
		cp.Err = scrubRemoteHostInError(cp.Err, rawHost, rawTarget, cp.Host, r)
	}
	if r.level >= 2 && cp.JobID != "" {
		cp.JobID = strings.ToUpper(r.alias("j", cp.JobID))
	}
	return &cp
}

type jobDataKey struct {
	id            string
	host          string
	label         string
	unit          string
	agent         string
	repo          string
	state         string
	active        bool
	startTS       int64
	endTS         int64
	wallSec       float64
	resCores      float64
	resMem        int64
	coresAvg      float64
	coresMax      float64
	memPeak       int64
	energyTotalWh float64
	costUSD       float64
	powerCostUSD  float64
	currency      string
	hasPSI        bool
	hasGPU        bool
}

func makeJobDataKey(job TuiJobSummary) jobDataKey {
	return jobDataKey{
		id:            job.ID,
		host:          job.Host,
		label:         job.Label,
		unit:          job.Unit,
		agent:         job.Agent,
		repo:          job.Repo,
		state:         job.State,
		active:        job.Active,
		startTS:       job.StartTS,
		endTS:         job.EndTS,
		wallSec:       job.WallSec,
		resCores:      job.ResCores,
		resMem:        job.ResMemBytes,
		coresAvg:      job.CoresAvg,
		coresMax:      job.CoresMax,
		memPeak:       job.MemPeakBytes,
		energyTotalWh: job.EnergyTotalWh,
		costUSD:       job.CostUSD,
		powerCostUSD:  job.PowerCostUSD,
		currency:      job.Currency,
		hasPSI:        job.HasPSI,
		hasGPU:        job.HasGPU,
	}
}

type jobSeriesKey struct {
	ptr     *TuiJobSeries
	loaded  bool
	errStr  string
	startTS int64
	endTS   int64
	cpuLen  int
	memLen  int
	pwrLen  int
	gpuLen  int
	cpuMax  float64
	memMax  float64
	pwrMax  float64
	gpuMax  float64
	cpuPct  bool
}

func makeJobSeriesKey(series *TuiJobSeries) jobSeriesKey {
	if series == nil {
		return jobSeriesKey{}
	}
	return jobSeriesKey{
		ptr:     series,
		loaded:  series.Loaded,
		errStr:  series.Err,
		startTS: series.StartTS,
		endTS:   series.EndTS,
		cpuLen:  len(series.CPUCores),
		memLen:  len(series.MemBytes),
		pwrLen:  len(series.PowerW),
		gpuLen:  len(series.GPUPct),
		cpuMax:  series.CPUMax,
		memMax:  series.MemMaxBytes,
		pwrMax:  series.PowerMaxW,
		gpuMax:  series.GPUMaxPct,
		cpuPct:  series.CPUIsPct,
	}
}

type jobAssocLookupKey struct {
	jobID       string
	jobHost     string
	jobRepo     string
	jobAgent    string
	startTS     int64
	endTS       int64
	linkedGen   uint64
	sessCount   int
	firstSessID string
	lastSessID  string
}

type jobLinkedSliceKey struct {
	count      int
	firstSess  string
	lastSess   string
	firstMatch string
	lastMatch  string
	totalSubs  int
}

func makeJobLinkedSliceKey(linked []TuiJobLinkedSession) jobLinkedSliceKey {
	k := jobLinkedSliceKey{count: len(linked)}
	if len(linked) > 0 {
		k.firstSess = linked[0].Session.Session
		k.firstMatch = linked[0].MatchKind
		k.lastSess = linked[len(linked)-1].Session.Session
		k.lastMatch = linked[len(linked)-1].MatchKind
		for _, ls := range linked {
			k.totalSubs += len(ls.Subagents)
		}
	}
	return k
}

type jobRedactedCacheKey struct {
	job       jobDataKey
	series    jobSeriesKey
	linked    jobLinkedSliceKey
	lookupVer uint64
	host      string
	linkedErr string
	privacy   int
	redactor  *tuiPrivacyRedactor
}

type jobMidCacheKey struct {
	redactedVer     uint64
	width           int
	midH            int
	palColor        bool
	privacy         int
	showReadoutSlot bool
	displayHost     string
	isRemote        bool
}

type jobHeaderFooterKey struct {
	redactedVer   uint64
	width         int
	height        int
	showAssoc     bool
	linkedLoading bool
	linkedErr     string
	palColor      bool
	privacy       int
}

type jobAssocPanelKey struct {
	redactedVer   uint64
	width         int
	assocH        int
	palColor      bool
	privacy       int
	linkedLoading bool
	linkedErr     string
	cursor        int
	scroll        int
}

type jobCachedPanel struct {
	ruleLine  string
	grid      *tuiBrailleGrid
	idleLines []string
	gH        int
}

type tuiJobViewCache struct {
	// Sub-cache A: FindSessionsForJob + BuildJobAssocRows (O(1) on Up/Down & scrub).
	lookupOK     bool
	lookupKey    jobAssocLookupKey
	lookupVer    uint64
	lookupLinked []TuiJobLinkedSession
	lookupRows   []TuiJobAssocRow

	// Sub-cache A2: redacted job/series/assocRows.
	redactedOK  bool
	redactedKey jobRedactedCacheKey
	rHost       string
	rJob        TuiJobSummary
	rSeries     *TuiJobSeries
	rAssocRows  []TuiJobAssocRow
	rLinkedErr  string
	redactedVer uint64

	// Sub-cache B0: pre-fitted header & footer + budget calculations.
	hfOK        bool
	hfKey       jobHeaderFooterKey
	headerLines []string
	footerLines []string
	assocH      int
	midH        int
	shortFooter bool

	// Sub-cache B1: precomputed Braille grids for CPU/Mem/Power/GPU panels.
	midOK          bool
	midKey         jobMidCacheKey
	midVer         uint64
	midStatic      bool
	midStaticLines []string
	midPanels      []jobCachedPanel
	midHintLine    string
	midGraphTopRel int
	midGraphBotRel int
	midShowReadout bool

	// Sub-cache B2: last stamped middle lines (reused in 0 us on Up/Down).
	lastMidOK     bool
	lastMidVer    uint64
	lastMidCol    int
	lastMidPinned bool
	lastMidLines  []string

	// Sub-cache C: pre-fitted Associated Sessions panel (reused in 0 us on scrub).
	assocPanelOK     bool
	assocPanelKey    jobAssocPanelKey
	assocPanelLines  []string
	assocPanelStart  int
	assocPanelVis    int
	assocPanelRowMap []int
	assocPanelFirst  int
	assocPanelCursor int
	assocPanelScroll int
}

func (c *tuiJobViewCache) getAssocForModel(job TuiJobSummary, sessions []LinkedSession, linkedGen uint64) ([]TuiJobLinkedSession, []TuiJobAssocRow) {
	k := jobAssocLookupKey{
		jobID:     job.ID,
		jobHost:   job.Host,
		jobRepo:   job.Repo,
		jobAgent:  job.Agent,
		startTS:   job.StartTS,
		endTS:     job.EndTS,
		linkedGen: linkedGen,
		sessCount: len(sessions),
	}
	if n := len(sessions); n > 0 {
		k.firstSessID = sessions[0].Session
		k.lastSessID = sessions[n-1].Session
	}
	if c.lookupOK && c.lookupKey == k {
		return c.lookupLinked, c.lookupRows
	}
	linked := FindSessionsForJob(job, sessions)
	rows := BuildJobAssocRows(linked)
	c.lookupOK = true
	c.lookupKey = k
	c.lookupVer++
	c.lookupLinked = linked
	c.lookupRows = rows
	c.redactedOK = false
	return linked, rows
}

func (c *tuiJobViewCache) getRedacted(job TuiJobSummary, series *TuiJobSeries, linked []TuiJobLinkedSession, prebuiltRows []TuiJobAssocRow, lookupVer uint64, host string, linkedErr string, privacy int, redactor *tuiPrivacyRedactor) (string, TuiJobSummary, *TuiJobSeries, []TuiJobAssocRow, string, uint64) {
	rk := jobRedactedCacheKey{
		job:       makeJobDataKey(job),
		series:    makeJobSeriesKey(series),
		linked:    makeJobLinkedSliceKey(linked),
		lookupVer: lookupVer,
		host:      host,
		linkedErr: linkedErr,
		privacy:   privacy,
		redactor:  redactor,
	}
	if c.redactedOK && c.redactedKey == rk {
		return c.rHost, c.rJob, c.rSeries, c.rAssocRows, c.rLinkedErr, c.redactedVer
	}
	assocRows := prebuiltRows
	if assocRows == nil && len(linked) > 0 {
		assocRows = BuildJobAssocRows(linked)
	}
	outHost := host
	outJob := job
	outSeries := series
	outRows := assocRows
	outLinkedErr := linkedErr
	if privacy > 0 {
		r := redactor
		if r == nil {
			r = newTuiPrivacyRedactor(privacy)
		}
		if outHost != "" {
			outHost = r.host(outHost)
		}
		outJob = r.redactJob(outJob)
		outSeries = redactJobSeries(outSeries, r)
		outRows = redactJobAssocRows(outRows, r)
		if outLinkedErr != "" {
			outLinkedErr = r.scrubText(outLinkedErr)
		}
	}
	c.redactedOK = true
	c.redactedKey = rk
	c.rHost = outHost
	c.rJob = outJob
	c.rSeries = outSeries
	c.rAssocRows = outRows
	c.rLinkedErr = outLinkedErr
	c.redactedVer++
	return outHost, outJob, outSeries, outRows, outLinkedErr, c.redactedVer
}

func (c *tuiJobViewCache) getHeaderFooter(job TuiJobSummary, assocCount int, host string, width, height int, showAssoc, linkedLoading bool, linkedErr string, pal tuiPalette, privacy int, redactedVer uint64) (header, footer []string, assocH, midH int, shortFooter bool) {
	hfk := jobHeaderFooterKey{
		redactedVer:   redactedVer,
		width:         width,
		height:        height,
		showAssoc:     showAssoc,
		linkedLoading: linkedLoading,
		linkedErr:     linkedErr,
		palColor:      pal.color,
		privacy:       privacy,
	}
	if c.hfOK && c.hfKey == hfk {
		return c.headerLines, c.footerLines, c.assocH, c.midH, c.shortFooter
	}
	rawHeader := jobViewRenderHeader(job, host, width, pal)
	hdr := make([]string, len(rawHeader))
	for i, l := range rawHeader {
		hdr[i] = sessionFitFinalizeLine(l, width, privacy)
	}
	if height <= len(hdr) {
		c.hfOK = true
		c.hfKey = hfk
		c.headerLines = hdr
		c.footerLines = nil
		c.assocH = 0
		c.midH = 0
		c.shortFooter = true
		return hdr, nil, 0, 0, true
	}
	remAfterHeader := height - len(hdr)
	aH := 0
	if showAssoc {
		if assocCount > 0 {
			maxAssoc := remAfterHeader - 9
			if remAfterHeader < 14 {
				maxAssoc = max(0, remAfterHeader-5)
			}
			want := assocCount + 2
			if linkedLoading || linkedErr != "" {
				want++
			}
			if width >= 76 && want >= 4 {
				want++
			}
			capH := max(5, remAfterHeader*32/100)
			if height < 26 {
				capH = max(4, remAfterHeader*28/100)
			}
			aH = min(want, min(capH, maxAssoc))
			if aH < 3 {
				aH = 0
			}
		} else if remAfterHeader >= 13 {
			aH = 1
		}
	}
	availForGraphAndFooter := remAfterHeader - aH
	maxFooter := availForGraphAndFooter - 6
	if maxFooter < 3 {
		maxFooter = max(1, availForGraphAndFooter-2)
	}
	rawFooter := jobViewRenderFooter(job, width, maxFooter, pal)
	ftr := make([]string, len(rawFooter))
	for i, l := range rawFooter {
		ftr[i] = sessionFitFinalizeLine(l, width, privacy)
	}
	short := availForGraphAndFooter < len(ftr)+1
	mH := 0
	if !short {
		mH = availForGraphAndFooter - len(ftr)
	}
	c.hfOK = true
	c.hfKey = hfk
	c.headerLines = hdr
	c.footerLines = ftr
	c.assocH = aH
	c.midH = mH
	c.shortFooter = short
	return hdr, ftr, aH, mH, short
}

func (c *tuiJobViewCache) renderMiddle(job TuiJobSummary, series *TuiJobSeries, displayHost string, isRemote bool, width, midH int, cursorCol int, scrubPinned, reserveReadout bool, pal tuiPalette, privacy int, redactedVer uint64) ([]string, int, int) {
	if midH <= 0 {
		return nil, -1, -1
	}
	showReadoutSlot := (reserveReadout || (cursorCol >= 0 && cursorCol < width)) && midH >= 3
	mk := jobMidCacheKey{
		redactedVer:     redactedVer,
		width:           width,
		midH:            midH,
		palColor:        pal.color,
		privacy:         privacy,
		showReadoutSlot: showReadoutSlot,
		displayHost:     displayHost,
		isRemote:        isRemote,
	}
	if !c.midOK || c.midKey != mk {
		c.rebuildMidCache(job, series, displayHost, isRemote, width, midH, showReadoutSlot, pal, privacy, mk)
	}
	if c.midStatic {
		return c.midStaticLines, -1, -1
	}
	if c.lastMidOK && c.lastMidVer == c.midVer && c.lastMidCol == cursorCol && c.lastMidPinned == scrubPinned {
		return c.lastMidLines, c.midGraphTopRel, c.midGraphBotRel
	}

	out := make([]string, 0, midH)
	for _, p := range c.midPanels {
		out = append(out, p.ruleLine)
		var graphLines []string
		if cursorCol >= 0 && cursorCol < width {
			graphLines = p.grid.RenderWithCursor(cursorCol)
		} else {
			graphLines = p.idleLines
		}
		out = append(out, graphLines...)
	}
	if c.midShowReadout {
		if cursorCol >= 0 && cursorCol < width {
			pt := JobInspectAtCol(job, series, cursorCol, width)
			out = append(out, sessionFitFinalizeLine(jobViewFormatInspectLine(pt, scrubPinned, width < 76, pal), width, privacy))
		} else {
			out = append(out, c.midHintLine)
		}
	}
	if len(out) < midH {
		blank := strings.Repeat(" ", width)
		for len(out) < midH {
			out = append(out, blank)
		}
	}
	if len(out) > midH {
		out = out[:midH]
	}

	c.lastMidOK = true
	c.lastMidVer = c.midVer
	c.lastMidCol = cursorCol
	c.lastMidPinned = scrubPinned
	c.lastMidLines = out
	return out, c.midGraphTopRel, c.midGraphBotRel
}

func (c *tuiJobViewCache) rebuildMidCache(job TuiJobSummary, series *TuiJobSeries, displayHost string, isRemote bool, width, midH int, showReadoutSlot bool, pal tuiPalette, privacy int, mk jobMidCacheKey) {
	c.midOK = true
	c.midKey = mk
	c.midVer++
	c.lastMidOK = false
	c.midPanels = nil
	c.midStaticLines = nil
	c.midHintLine = ""
	c.midGraphTopRel = -1
	c.midGraphBotRel = -1
	c.midShowReadout = showReadoutSlot

	if series == nil || !series.Loaded {
		c.midStatic = true
		lines := make([]string, midH)
		msgRow := midH / 2
		loadingText := "Loading time-series telemetry from bedside..."
		if isRemote {
			h := strings.TrimSpace(displayHost)
			if h == "" {
				h = "remote host"
			}
			loadingText = fmt.Sprintf("Loading remote bedside telemetry from %s...", h)
		}
		msg := pal.dim + loadingText + pal.reset
		pad := max(0, (width-tuiVisibleWidth(msg))/2)
		blank := strings.Repeat(" ", width)
		for i := 0; i < midH; i++ {
			if i == msgRow {
				lines[i] = sessionFitFinalizeLine(strings.Repeat(" ", pad)+msg, width, privacy)
			} else {
				lines[i] = blank
			}
		}
		c.midStaticLines = lines
		return
	}

	var specs []jobViewGraphSpec
	if series.Err == "" {
		if len(series.CPUCores) > 0 {
			if series.CPUIsPct {
				top := jobNiceTopFn(math.Max(series.CPUMax, 1))
				if series.CPUMax <= 100 && top > 100 {
					top = 100
				}
				specs = append(specs, jobViewGraphSpec{
					title:   "cpu %",
					right:   fmt.Sprintf("max %.1f%% · top %s%%", series.CPUMax, jobViewFmtAxisNum(top)),
					values:  series.CPUCores,
					top:     top,
					grad:    jobViewGradCPU,
					tuiGrad: tuiGradCPU,
				})
			} else {
				rawMax := math.Max(series.CPUMax, job.ResCores)
				top := jobNiceTopFn(math.Max(rawMax, 0.5))
				right := fmt.Sprintf("max %.2f · top %s", series.CPUMax, jobViewFmtAxisNum(top))
				if job.ResCores > 0 {
					right = fmt.Sprintf("max %.2f · reserved %.1f · top %s", series.CPUMax, job.ResCores, jobViewFmtAxisNum(top))
				}
				specs = append(specs, jobViewGraphSpec{
					title:   "cpu cores",
					right:   right,
					values:  series.CPUCores,
					top:     top,
					grad:    jobViewGradCPU,
					tuiGrad: tuiGradCPU,
				})
			}
		}
		if len(series.MemBytes) > 0 {
			topBytes := jobViewNiceTopBytes(series.MemMaxBytes)
			specs = append(specs, jobViewGraphSpec{
				title:   "memory",
				right:   fmt.Sprintf("peak %s · top %s", jobViewFmtBytesFloat(series.MemMaxBytes), jobViewFmtBytesFloat(topBytes)),
				values:  series.MemBytes,
				top:     topBytes,
				grad:    jobViewGradMem,
				tuiGrad: tuiGradMem,
			})
		}
		if len(series.PowerW) > 0 {
			topW := jobNiceTopFn(math.Max(series.PowerMaxW, 1))
			right := fmt.Sprintf("max %.1fW · top %s", series.PowerMaxW, jobViewFmtAxisNum(topW))
			if job.EnergyTotalWh > 0 {
				right = fmt.Sprintf("max %.1fW · %.2fWh · top %s", series.PowerMaxW, job.EnergyTotalWh, jobViewFmtAxisNum(topW))
			}
			specs = append(specs, jobViewGraphSpec{
				title:   "power W",
				right:   right,
				values:  series.PowerW,
				top:     topW,
				grad:    jobViewGradPower,
				tuiGrad: tuiGradPower,
			})
		}
		if len(series.GPUPct) > 0 && (len(series.PowerW) == 0 || midH >= 16) {
			topG := jobNiceTopFn(math.Max(series.GPUMaxPct, 1))
			if series.GPUMaxPct <= 100 && topG > 100 {
				topG = 100
			}
			specs = append(specs, jobViewGraphSpec{
				title:   "gpu %",
				right:   fmt.Sprintf("max %.1f%% · top %s%%", series.GPUMaxPct, jobViewFmtAxisNum(topG)),
				values:  series.GPUPct,
				top:     topG,
				grad:    jobViewGradGPU,
				tuiGrad: tuiGradGPU,
			})
		}
	}

	if len(specs) == 0 {
		c.midStatic = true
		raw := jobViewRenderFallbackPanel(job, series.Err, displayHost, isRemote, width, midH, pal)
		fitted := make([]string, len(raw))
		for i, l := range raw {
			fitted[i] = sessionFitFinalizeLine(l, width, privacy)
		}
		c.midStaticLines = fitted
		return
	}

	c.midStatic = false
	availGraphH := midH
	if showReadoutSlot {
		availGraphH--
	}
	maxPanels := max(1, availGraphH/2)
	if len(specs) > maxPanels {
		specs = specs[:maxPanels]
	}
	n := len(specs)
	graphRowsTotal := availGraphH - n
	if graphRowsTotal < n {
		graphRowsTotal = n
	}
	baseH := graphRowsTotal / n
	extra := graphRowsTotal % n

	rowCount := 0
	for i, sp := range specs {
		gH := baseH
		if i < extra {
			gH++
		}
		ruleLine := sessionFitFinalizeLine(jobSectionRuleFn(sp.title, sp.right, width, pal), width, privacy)
		rowCount++
		if c.midGraphTopRel < 0 {
			c.midGraphTopRel = rowCount
		}
		grid := buildBrailleGrid(sp.values, sp.top, width, gH, sp.tuiGrad, pal.color)
		rawIdle := jobBrailleRenderFn(sp.values, sp.top, width, gH, sp.grad, pal)
		idleFitted := make([]string, gH)
		blank := strings.Repeat(" ", width)
		for r := 0; r < gH; r++ {
			if r < len(rawIdle) {
				idleFitted[r] = tuiFit(rawIdle[r], width)
			} else {
				idleFitted[r] = blank
			}
		}
		c.midPanels = append(c.midPanels, jobCachedPanel{
			ruleLine:  ruleLine,
			grid:      grid,
			idleLines: idleFitted,
			gH:        gH,
		})
		rowCount += gH
		c.midGraphBotRel = rowCount - 1
	}
	if showReadoutSlot {
		hint := " hover graph or press [/] to scrub cpu · mem · power"
		if width < 76 {
			hint = " hover or [/] scrub"
		}
		c.midHintLine = sessionFitFinalizeLine(pal.dim+hint+pal.reset, width, privacy)
	}
	if c.midGraphBotRel >= midH {
		c.midGraphBotRel = midH - 1
	}
}

func (c *tuiJobViewCache) renderAssocPanel(rows []TuiJobAssocRow, width, assocH int, st *TuiJobViewState, pal tuiPalette, redactedVer uint64) ([]string, int, int, []int, int) {
	ak := jobAssocPanelKey{
		redactedVer:   redactedVer,
		width:         width,
		assocH:        assocH,
		palColor:      pal.color,
		privacy:       st.Privacy,
		linkedLoading: st.LinkedLoading,
		linkedErr:     st.LinkedErr,
		cursor:        st.Cursor,
		scroll:        st.Scroll,
	}
	if c.assocPanelOK && c.assocPanelKey == ak {
		st.Cursor = c.assocPanelCursor
		st.Scroll = c.assocPanelScroll
		return c.assocPanelLines, c.assocPanelStart, c.assocPanelVis, c.assocPanelRowMap, c.assocPanelFirst
	}
	var rawLines []string
	var startIdx, visCount, firstRel int
	var rowMap []int
	if assocH == 1 && len(rows) == 0 {
		switch {
		case st.LinkedLoading:
			rawLines = []string{tuiSectionRule("associated sessions", "loading linked sessions...", width, pal.color)}
		case st.LinkedErr != "":
			rawLines = []string{tuiSectionRule("associated sessions", "error: "+truncateRunes(st.LinkedErr, max(12, width-32)), width, pal.color)}
		default:
			rawLines = []string{tuiSectionRule("associated sessions", "none matched in window", width, pal.color)}
		}
	} else {
		rawLines, startIdx, visCount, rowMap, firstRel = jobViewRenderAssocPanel(rows, width, assocH, st, pal)
	}
	fitted := make([]string, len(rawLines))
	for i, l := range rawLines {
		fitted[i] = sessionFitFinalizeLine(l, width, st.Privacy)
	}
	c.assocPanelOK = true
	c.assocPanelKey = ak
	c.assocPanelLines = fitted
	c.assocPanelStart = startIdx
	c.assocPanelVis = visCount
	c.assocPanelRowMap = rowMap
	c.assocPanelFirst = firstRel
	c.assocPanelCursor = st.Cursor
	c.assocPanelScroll = st.Scroll
	return fitted, startIdx, visCount, rowMap, firstRel
}

// RenderFullScreenJobView renders a bedside-style full-screen job detail and
// stacked Braille telemetry graph view, returning exact height lines each
// fitted to exact width visible cells.
func RenderFullScreenJobView(job TuiJobSummary, series *TuiJobSeries, host string, width, height int, pal tuiPalette) []string {
	return RenderFullScreenJobViewWithState(job, series, nil, host, width, height, nil, pal, nil)
}

// RenderFullScreenJobViewWithState renders the full-screen job telemetry view
// with optional synchronized crosshair scrubbing and the interactive scrollable
// Associated Sessions & Subagents panel.
func RenderFullScreenJobViewWithState(job TuiJobSummary, series *TuiJobSeries, linkedSessions []TuiJobLinkedSession, host string, width, height int, state *TuiJobViewState, pal tuiPalette, layout *TuiJobViewLayout) []string {
	if height <= 0 {
		return nil
	}
	if width <= 0 {
		width = 40
	}

	st := DefaultJobViewState()
	hasState := state != nil
	if hasState {
		st = *state
	}
	cache := st.cache
	if cache == nil {
		cache = &tuiJobViewCache{}
	}

	// Determine remote status BEFORE privacy redaction so host-1 aliases
	// never confuse local vs remote loading/error messaging.
	// Only job.Host marks a remote fleet job; the host arg is the local display label.
	isRemote := job.Host != "" && !isLocalFleetTarget(job.Host)

	var prebuiltRows []TuiJobAssocRow
	var lookupVer uint64
	if cache.lookupOK && len(linkedSessions) == len(cache.lookupLinked) {
		if len(linkedSessions) == 0 || (linkedSessions[0].Session.Session == cache.lookupLinked[0].Session.Session &&
			linkedSessions[len(linkedSessions)-1].Session.Session == cache.lookupLinked[len(cache.lookupLinked)-1].Session.Session) {
			prebuiltRows = cache.lookupRows
			lookupVer = cache.lookupVer
		}
	}

	rHost, rJob, rSeries, assocRows, rLinkedErr, redactedVer := cache.getRedacted(job, series, linkedSessions, prebuiltRows, lookupVer, host, st.LinkedErr, st.Privacy, st.redactor)
	st.LinkedErr = rLinkedErr
	displayHost := firstNonEmpty(rJob.Host, rHost)
	showAssoc := hasState || len(assocRows) > 0

	if layout != nil {
		*layout = TuiJobViewLayout{
			GraphTopRow:   -1,
			GraphBotRow:   -1,
			GraphWidth:    width,
			AssocStartRow: -1,
		}
	}

	padHeight := func(lines []string) []string {
		if len(lines) > height {
			return lines[:height]
		}
		if len(lines) < height {
			blank := strings.Repeat(" ", width)
			for len(lines) < height {
				lines = append(lines, blank)
			}
		}
		return lines
	}

	header, footer, assocH, midH, shortFooter := cache.getHeaderFooter(rJob, len(assocRows), rHost, width, height, showAssoc, st.LinkedLoading, st.LinkedErr, pal, st.Privacy, redactedVer)
	if height <= len(header) {
		out := make([]string, height)
		copy(out, header[:height])
		return out
	}
	if shortFooter {
		out := make([]string, 0, height)
		out = append(out, header...)
		rem := height - len(out)
		for i := 0; i < rem && i < len(footer); i++ {
			out = append(out, footer[i])
		}
		return padHeight(out)
	}

	cursorCol := -1
	if hasState && st.ScrubCol >= 0 && st.ScrubCol < width {
		cursorCol = st.ScrubCol
	}
	mid, gTopRel, gBotRel := cache.renderMiddle(rJob, rSeries, displayHost, isRemote, width, midH, cursorCol, st.ScrubPinned, hasState, pal, st.Privacy, redactedVer)

	lines := make([]string, 0, height)
	lines = append(lines, header...)
	if layout != nil && gTopRel >= 0 && gBotRel >= gTopRel {
		layout.GraphTopRow = len(lines) + gTopRel
		layout.GraphBotRow = len(lines) + gBotRel
		layout.GraphWidth = width
	}
	lines = append(lines, mid...)
	lines = append(lines, footer...)

	if assocH > 0 {
		assocBaseRow := len(lines)
		aLines, startIdx, visCount, rowMap, firstRel := cache.renderAssocPanel(assocRows, width, assocH, &st, pal, redactedVer)
		lines = append(lines, aLines...)
		if !(assocH == 1 && len(assocRows) == 0) {
			if layout != nil {
				layout.AssocStartRow = assocBaseRow + firstRel
				layout.AssocStartIdx = startIdx
				layout.AssocVisCount = visCount
				layout.AssocRowMap = rowMap
			}
			if state != nil {
				state.Cursor = st.Cursor
				state.Scroll = st.Scroll
			}
		}
	}
	if state != nil && st.ScrubCol >= width {
		state.ScrubCol = width - 1
	}

	return padHeight(lines)
}

func jobViewRenderHeader(job TuiJobSummary, host string, width int, pal tuiPalette) []string {
	hostName := strings.TrimSpace(firstNonEmpty(job.Host, host))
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

	// Line 2 (muted): [host · ] <id> · <unit> · agent <agent> · repo <repo>
	var meta2 []string
	if job.Host != "" && width < 72 {
		meta2 = append(meta2, "host "+hostName)
	}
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
	title   string
	right   string
	values  []float64
	top     float64
	grad    []jobViewGradStop
	tuiGrad tuiGrad
}

func jobViewFormatInspectLine(pt TuiJobInspectPoint, pinned bool, compact bool, pal tuiPalette) string {
	clock := "-"
	if pt.Timestamp > 0 {
		clock = time.Unix(pt.Timestamp, 0).Format("15:04:05")
	}
	var segs []string
	if pt.HasCPU {
		var s string
		if pt.CPUIsPct {
			s = fmt.Sprintf("cpu %.1f%%", pt.CPU)
		} else if compact {
			s = fmt.Sprintf("%.2fc", pt.CPU)
		} else {
			s = fmt.Sprintf("cpu %.2fc", pt.CPU)
		}
		if pal.color {
			segs = append(segs, pal.green+s+pal.reset)
		} else {
			segs = append(segs, s)
		}
	}
	if pt.HasMem {
		mStr := jobViewFmtBytesFloat(pt.MemBytes)
		if !compact {
			mStr = "mem " + mStr
		}
		if pal.color {
			segs = append(segs, pal.magenta+mStr+pal.reset)
		} else {
			segs = append(segs, mStr)
		}
	}
	if pt.HasPower {
		pStr := fmt.Sprintf("%.1fW", pt.PowerW)
		if !compact {
			pStr = "pwr " + pStr
		}
		if pal.color {
			segs = append(segs, pal.cyan+pStr+pal.reset)
		} else {
			segs = append(segs, pStr)
		}
	}
	if pt.HasGPU {
		gStr := fmt.Sprintf("gpu %.0f%%", pt.GPUPct)
		if pal.color {
			segs = append(segs, pal.yellow+gStr+pal.reset)
		} else {
			segs = append(segs, gStr)
		}
	}
	if len(segs) == 0 {
		segs = append(segs, "no samples")
	}
	pinHint := ""
	if pinned && !compact {
		pinHint = pal.dim + "  (Esc:clear)" + pal.reset
	}
	sep := pal.dim + " · " + pal.reset
	if compact {
		sep = pal.dim + " " + pal.reset
	}
	return pal.accent + "◆ " + clock + pal.reset + sep + strings.Join(segs, sep) + pinHint
}

func jobViewRenderAssocPanel(rows []TuiJobAssocRow, width, boxH int, st *TuiJobViewState, pal tuiPalette) (lines []string, startIdx, visCount int, rowMap []int, firstItemRel int) {
	compact := width < 76
	innerW := max(10, width-2)
	bodyCap := max(1, boxH-2)

	n := len(rows)
	if n == 0 {
		st.Cursor = 0
		st.Scroll = 0
	} else {
		st.Cursor = jobViewClampInt(st.Cursor, 0, n-1)
	}

	var body []string
	firstItemRel = 1
	if n > 0 && bodyCap >= 2 {
		if st.LinkedLoading {
			body = append(body, " "+pal.yellow+"Refreshing associated sessions..."+pal.reset)
			firstItemRel++
		} else if st.LinkedErr != "" {
			body = append(body, " "+pal.red+"Stale · error: "+truncateRunes(st.LinkedErr, max(12, innerW-17))+pal.reset)
			firstItemRel++
		}
	}
	if !compact && n > 0 && bodyCap-len(body) >= 2 {
		body = append(body, jobViewAssocHeader(innerW, pal))
		firstItemRel++
	}
	itemCap := max(1, bodyCap-len(body))

	if n == 0 {
		switch {
		case st.LinkedLoading:
			body = append(body, " "+pal.yellow+"Loading associated sessions..."+pal.reset)
		case st.LinkedErr != "":
			body = append(body, " "+pal.red+"Error: "+truncateRunes(st.LinkedErr, max(12, innerW-9))+pal.reset)
		default:
			body = append(body, " "+pal.dim+"No associated sessions matched in window."+pal.reset)
		}
	} else {
		if st.Scroll < 0 {
			st.Scroll = 0
		}
		maxScroll := max(0, n-itemCap)
		if st.Scroll > maxScroll {
			st.Scroll = maxScroll
		}
		if st.Cursor < st.Scroll {
			st.Scroll = st.Cursor
		}
		if st.Cursor >= st.Scroll+itemCap {
			st.Scroll = st.Cursor - itemCap + 1
		}
		startIdx = st.Scroll
		endIdx := min(n, startIdx+itemCap)
		for i := startIdx; i < endIdx; i++ {
			body = append(body, jobViewFormatAssocRow(rows[i], i == st.Cursor, innerW, st.Privacy, pal))
			rowMap = append(rowMap, i)
		}
		visCount = endIdx - startIdx
	}

	for len(body) < bodyCap {
		body = append(body, "")
	}
	if len(body) > bodyCap {
		body = body[:bodyCap]
	}

	title := "Associated Sessions & Subagents"
	if compact {
		title = "Assoc Sessions"
	}
	var rightNote string
	if n == 0 {
		switch {
		case st.LinkedLoading:
			rightNote = "loading..."
		case st.LinkedErr != "":
			rightNote = "error"
		default:
			rightNote = "0 matched"
		}
	} else {
		endShown := min(n, startIdx+max(1, visCount))
		rangeStr := fmt.Sprintf("%d-%d/%d", startIdx+1, endShown, n)
		statusPrefix := ""
		if st.LinkedLoading {
			statusPrefix = "cached · loading… · "
		} else if st.LinkedErr != "" {
			statusPrefix = "stale · err · "
		}
		if width >= 100 {
			rightNote = statusPrefix + rangeStr + " · j/k:select · Enter→Session"
		} else {
			rightNote = statusPrefix + rangeStr
		}
	}

	lines = tuiBox(title, rightNote, body, width, pal)
	return lines, startIdx, visCount, rowMap, firstItemRel
}

func jobViewAssocHeader(innerW int, pal tuiPalette) string {
	// Fixed: lead(1)+match(9)+1+tokens(8)+1+cost(8) = 28, optional action(12)
	showAction := innerW >= 104
	actW := 0
	if showAction {
		actW = 12
	}
	rem := max(20, innerW-30-actW)
	nodeW := min(32, max(16, rem*45/100))
	modelW := max(8, rem-nodeW-1)
	hdr := fmt.Sprintf(" %-*s %-*s %-9s %8s %8s", nodeW, "SESSION / SUBAGENT", modelW, "REPO / MODEL", "MATCH", "TOKENS", "TOK_COST")
	if showAction {
		hdr += "  ACTION"
	}
	return pal.bold + hdr + pal.reset
}

func jobViewFormatAssocRow(row TuiJobAssocRow, sel bool, innerW int, privacy int, pal tuiPalette) string {
	compact := innerW < 74
	matchTag := "[overlap]"
	matchShort := "[ovl]"
	matchClr := pal.dim
	if row.MatchKind == "direct" {
		matchTag = "[direct]"
		matchShort = "[dir]"
		matchClr = pal.green
	}

	var conn string
	if row.Depth == 0 {
		if row.IsLastSibling {
			conn = "└─ "
		} else {
			conn = "├─ "
		}
	} else {
		guide := "│ "
		if row.ParentIsLast {
			guide = "  "
		}
		if row.IsLastSibling {
			conn = guide + "└─ "
		} else {
			conn = guide + "├─ "
		}
	}

	if compact {
		if row.Kind == "session" {
			kind := firstNonEmpty(row.Session.Kind, "agent")
			repo := firstNonEmpty(row.Session.Repo, "-")
			tokStr := humanTokens(row.Session.TotalUsage.Total())
			costStr := sessionViewFmtCost(row.Session.TotalUsage.Cost, privacy)
			name := kind + "/" + repo
			if len(row.Session.Subagents) > 0 {
				name = fmt.Sprintf("%s(%ds)", name, len(row.Session.Subagents))
			}
			nameW := max(6, innerW-25)
			if pal.color {
				line := fmt.Sprintf(" %s%s%s%s%-*s%s %s%-5s%s %6s %s%6s%s",
					pal.dim, conn, pal.reset,
					pal.cyan, nameW, truncateRunes(name, nameW), pal.reset,
					matchClr, matchShort, pal.reset,
					tokStr, pal.yellow, costStr, pal.reset)
				return tuiSelectRow(line, sel, pal)
			}
			line := fmt.Sprintf(" %s%-*s %-5s %6s %6s",
				conn, nameW, truncateRunes(name, nameW), matchShort, tokStr, costStr)
			return tuiSelectRow(line, sel, pal)
		}
		sub := LinkedSubagent{}
		if row.Subagent != nil {
			sub = *row.Subagent
		}
		tokStr := humanTokens(sub.Usage.Total())
		costStr := sessionViewFmtCost(sub.Usage.Cost, privacy)
		idW := max(6, innerW-27)
		if pal.color {
			line := fmt.Sprintf(" %s%s%s%s%-*s%s %s%-5s%s %6s %s%6s%s",
				pal.dim, conn, pal.reset,
				pal.cyan, idW, truncateRunes(sub.Session, idW), pal.reset,
				matchClr, matchShort, pal.reset,
				tokStr, pal.yellow, costStr, pal.reset)
			return tuiSelectRow(line, sel, pal)
		}
		line := fmt.Sprintf(" %s%-*s %-5s %6s %6s",
			conn, idW, truncateRunes(sub.Session, idW), matchShort, tokStr, costStr)
		return tuiSelectRow(line, sel, pal)
	}

	// Wide row matching jobViewAssocHeader.
	showAction := innerW >= 104
	actW := 0
	if showAction {
		actW = 12
	}
	rem := max(20, innerW-30-actW)
	nodeW := min(32, max(16, rem*45/100))
	modelW := max(8, rem-nodeW-1)

	var nodeLabel, infoLabel, tokStr, costStr, actionText string
	if row.Kind == "session" {
		kind := firstNonEmpty(row.Session.Kind, "agent")
		sid := firstNonEmpty(row.Session.Session, "-")
		nodeLabel = kind + " " + sid
		repo := firstNonEmpty(row.Session.Repo, "-")
		if row.Session.Model != "" {
			infoLabel = repo + " · " + row.Session.Model
		} else {
			infoLabel = repo
		}
		tokStr = humanTokens(row.Session.TotalUsage.Total())
		costStr = sessionViewFmtCost(row.Session.TotalUsage.Cost, privacy)
		actionText = "Enter→Sess"
	} else {
		sub := LinkedSubagent{}
		if row.Subagent != nil {
			sub = *row.Subagent
		}
		nodeLabel = firstNonEmpty(sub.Session, "subagent")
		infoLabel = firstNonEmpty(sub.Model, "-")
		tokStr = humanTokens(sub.Usage.Total())
		costStr = sessionViewFmtCost(sub.Usage.Cost, privacy)
		actionText = "Enter→Sub"
	}

	connW := utf8.RuneCountInString(conn)
	labelCap := max(4, nodeW-connW)
	labelClip := truncateRunes(nodeLabel, labelCap)
	padW := max(0, nodeW-connW-utf8.RuneCountInString(labelClip))

	var nodeStyled string
	if pal.color {
		clr := pal.bold
		if row.Kind == "subagent" {
			clr = pal.cyan
		}
		nodeStyled = pal.dim + conn + pal.reset + clr + labelClip + pal.reset + strings.Repeat(" ", padW)
	} else {
		nodeStyled = conn + labelClip + strings.Repeat(" ", padW)
	}

	matchStyled := fmt.Sprintf("%-9s", matchTag)
	if pal.color {
		matchStyled = matchClr + matchStyled + pal.reset
	}
	costStyled := fmt.Sprintf("%8s", costStr)
	if pal.color && costStr != "-" {
		costStyled = pal.yellow + costStyled + pal.reset
	}
	line := fmt.Sprintf(" %s %-*s %s %8s %s",
		nodeStyled,
		modelW, truncateRunes(infoLabel, modelW),
		matchStyled, tokStr, costStyled)
	if showAction {
		line += "  " + pal.dim + actionText + pal.reset
	}
	return tuiSelectRow(line, sel, pal)
}

// ---------------------------------------------------------------- tuiModel Job View wiring

func (m *tuiModel) ensureJobViewCache() *tuiJobViewCache {
	if m.jobViewCache == nil {
		m.jobViewCache = &tuiJobViewCache{}
	}
	return m.jobViewCache
}

func (m *tuiModel) jobViewAssocSessions() []TuiJobLinkedSession {
	linked, _ := m.ensureJobViewCache().getAssocForModel(m.jobViewJob, m.snap.linked.Sessions, m.effectiveLinkedGen())
	return linked
}

func (m *tuiModel) jobViewAssocRows() []TuiJobAssocRow {
	_, rows := m.ensureJobViewCache().getAssocForModel(m.jobViewJob, m.snap.linked.Sessions, m.effectiveLinkedGen())
	return rows
}

func (m *tuiModel) moveJobAssocCursor(delta int) {
	rows := m.jobViewAssocRows()
	if len(rows) == 0 {
		m.jobViewState.Cursor = 0
		m.jobViewState.Scroll = 0
		return
	}
	c := m.jobViewState.Cursor + delta
	if c < 0 {
		c = 0
	}
	if c >= len(rows) {
		c = len(rows) - 1
	}
	m.jobViewState.Cursor = c
}

func (m *tuiModel) activateJobAssocRow() {
	rows := m.jobViewAssocRows()
	if len(rows) == 0 {
		return
	}
	idx := jobViewClampInt(m.jobViewState.Cursor, 0, len(rows)-1)
	row := rows[idx]
	focusSubID := ""
	if row.Kind == "subagent" && row.Subagent != nil {
		focusSubID = row.Subagent.Session
	}
	m.jumpJobToSession(row.Session, focusSubID)
}

func (m *tuiModel) handleJobViewKey(ev tuiKeyEvent) (requery bool, refresh bool, forceQuota bool) {
	plotW := m.jobViewLayout.GraphWidth
	if plotW <= 0 {
		plotW = max(40, m.layout.lastWidth)
	}
	switch ev.kind {
	case keyEsc:
		m.jobGraphMouse.reset()
		if m.jobViewState.ScrubPinned || m.jobViewState.ScrubCol >= 0 {
			m.jobViewState.ScrubPinned = false
			m.jobViewState.ScrubCol = -1
			m.notice = ""
			return false, false, false
		}
		m.popNavFrame()
		return false, false, false
	case keyBackspace:
		m.jobGraphMouse.reset()
		m.popNavFrame()
		return false, false, false
	case keyMouse:
		if dir, isWheel := tuiMouseWheelDir(ev.mouseBtn); isWheel {
			if dir != 0 {
				m.moveJobAssocCursor(dir)
			}
			return false, false, false
		}
		var gBounds tuiGraphBounds
		if m.jobViewSeries != nil && m.jobViewSeries.Loaded && m.jobViewSeries.Err == "" &&
			m.jobViewLayout.GraphTopRow >= 0 && m.jobViewLayout.GraphWidth > 0 {
			gBounds = tuiGraphBounds{
				topRow:       m.jobViewTopRow + m.jobViewLayout.GraphTopRow,
				botRow:       m.jobViewTopRow + m.jobViewLayout.GraphBotRow,
				plotStartCol: 1,
				plotWidth:    m.jobViewLayout.GraphWidth,
			}
		}
		if m.jobGraphMouse.handleMouse(ev, gBounds, &m.jobViewState.ScrubCol, &m.jobViewState.ScrubPinned) {
			return false, false, false
		}
		if ev.mouseRelease || tuiIsPureMouseMotion(ev) {
			return false, false, false
		}
		switch ev.mouseBtn & 3 {
		case 2: // right click
			return m.handleJobViewKey(tuiKeyEvent{kind: keyEsc})
		case 0: // left click outside graph
			if m.layout.lastHeight > 0 && ev.mouseRow == m.layout.lastHeight {
				m.popNavFrame()
				return false, false, false
			}
			if m.jobViewLayout.AssocStartRow >= 0 {
				relRow := ev.mouseRow - (m.jobViewTopRow + m.jobViewLayout.AssocStartRow)
				if relRow >= 0 && relRow < len(m.jobViewLayout.AssocRowMap) {
					if itemIdx := m.jobViewLayout.AssocRowMap[relRow]; itemIdx >= 0 {
						if itemIdx == m.jobViewState.Cursor {
							m.activateJobAssocRow()
						} else {
							m.jobViewState.Cursor = itemIdx
						}
					}
				}
			}
		}
		return false, false, false
	case keyUp:
		m.moveJobAssocCursor(-1)
	case keyDown:
		m.moveJobAssocCursor(1)
	case keyPgUp, keyCtrlU:
		m.moveJobAssocCursor(-10)
	case keyPgDn, keyCtrlD:
		m.moveJobAssocCursor(10)
	case keyHome:
		m.jobViewState.Cursor = 0
		m.jobViewState.Scroll = 0
	case keyEnd:
		m.moveJobAssocCursor(100000)
	case keyEnter:
		m.activateJobAssocRow()
	case keyChar:
		switch ev.ch {
		case 'q', 'Q':
			m.quit = true
		case 'j':
			m.moveJobAssocCursor(1)
		case 'k':
			m.moveJobAssocCursor(-1)
		case 'J':
			m.moveJobAssocCursor(5)
		case 'K':
			m.moveJobAssocCursor(-5)
		case 'G':
			m.moveJobAssocCursor(100000)
		case ' ':
			m.activateJobAssocRow()
		case '[', ',':
			if m.jobViewSeries != nil && m.jobViewSeries.Loaded && m.jobViewSeries.Err == "" {
				m.jobGraphMouse.reset()
				JobViewStepScrub(&m.jobViewState, plotW, -1)
			}
		case ']', '.':
			if m.jobViewSeries != nil && m.jobViewSeries.Loaded && m.jobViewSeries.Err == "" {
				m.jobGraphMouse.reset()
				JobViewStepScrub(&m.jobViewState, plotW, 1)
			}
		case 'p':
			m.privacy = (m.privacy + 1) % 3
			m.notice = "privacy: " + tuiPrivacyLabel(m.privacy)
		case 'r':
			invalidateRemoteBedsideCache(m.jobViewJob.Host, "job", m.jobViewJob.ID)
			m.jobGraphMouse.reset()
			m.jobViewSeries = nil
			m.jobViewNeedsFetch = true
			m.notice = "reloading job telemetry..."
		}
	}
	return false, false, false
}

func jobViewRenderFallbackPanel(job TuiJobSummary, errMsg string, displayHost string, isRemote bool, width, midH int, pal tuiPalette) []string {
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
	pwrCost := jobViewPowerCost(job)
	if job.EnergyTotalWh > 0 || job.WattsAvg > 0 || pwrCost > 0 {
		amber := jobViewAmberColor(pal)
		var eParts []string
		if job.WattsAvg > 0 {
			eParts = append(eParts, fmt.Sprintf("avg %.1fW", job.WattsAvg))
		}
		if job.EnergyTotalWh > 0 {
			eParts = append(eParts, fmt.Sprintf("total %.2fWh", job.EnergyTotalWh))
		}
		if pwrCost > 0 {
			eParts = append(eParts, "power cost "+formatEnergyCost(pwrCost, job.Currency))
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

	// Honest explanation note at bottom of fallback panel: distinguish
	// remote-host local-only info, real bedside errors (red), and true empty.
	noteReason := strings.TrimSpace(errMsg)
	var styledNote string
	switch {
	case isRemote && noteReason != "":
		h := strings.TrimSpace(displayHost)
		if h == "" {
			h = "remote host"
		}
		styledNote = " " + pal.red + fmt.Sprintf("remote bedside telemetry unavailable on %s (%s)", h, noteReason) + pal.reset
	case isRemote:
		h := strings.TrimSpace(displayHost)
		if h == "" {
			h = "remote host"
		}
		styledNote = " " + pal.dim + fmt.Sprintf("no remote bedside time-series buckets in window on %s", h) + pal.reset
	case noteReason != "":
		styledNote = " " + pal.red + "bedside error: " + noteReason + pal.reset
	default:
		styledNote = " " + pal.dim + "no bedside time-series buckets in window" + pal.reset
	}
	noteLines := tuiWrapLine(styledNote, max(10, width), " ")
	if len(noteLines) == 0 {
		noteLines = []string{styledNote}
	}

	// Reserve room for all wrapped diagnostic lines before truncating summary rows
	// (keeping at least the top summary rule when midH >= 2).
	maxNoteRows := midH
	if midH >= 2 {
		maxNoteRows = midH - 1
	}
	if len(noteLines) > maxNoteRows {
		noteLines = noteLines[:maxNoteRows]
	}
	maxSummaryRows := midH - len(noteLines)
	if len(rows) > maxSummaryRows {
		rows = rows[:max(0, maxSummaryRows)]
	}
	if len(rows) > 0 && len(rows)+len(noteLines) < midH {
		rows = append(rows, "")
	}
	rows = append(rows, noteLines...)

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

	// Line 3 (warm amber #f6c453): energy cpu 3.32Wh · gpu 0.00Wh · total 3.32Wh · power cost $0.0018
	var energyParts []string
	energyStyle := pal.dim
	pwrCost := jobViewPowerCost(job)
	if job.EnergyTotalWh > 0 || job.EnergyCPUWh > 0 || job.EnergyGPUWh > 0 || pwrCost > 0 {
		eCPU := job.EnergyCPUWh
		if eCPU == 0 && job.EnergyGPUWh == 0 && job.EnergyTotalWh > 0 {
			eCPU = job.EnergyTotalWh
		}
		energyParts = append(energyParts,
			fmt.Sprintf("energy cpu %.2fWh", eCPU),
			fmt.Sprintf("gpu %.2fWh", job.EnergyGPUWh),
			fmt.Sprintf("total %.2fWh", job.EnergyTotalWh),
		)
		if pwrCost > 0 {
			energyParts = append(energyParts, "power cost "+formatEnergyCost(pwrCost, job.Currency))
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

func jobViewPowerCost(job TuiJobSummary) float64 {
	if job.PowerCostUSD > 0 {
		return job.PowerCostUSD
	}
	if job.CostUSD > 0 {
		return job.CostUSD
	}
	return 0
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
