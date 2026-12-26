package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
)

// Records here are JSON objects decoded into map[string]any: numbers are
// float64, so "is an integer" means "an integral number".

// numOr is m[key] as a number, else def.
func numOr(m map[string]any, key string, def float64) float64 {
	if f, ok := num(m[key]); ok {
		return f
	}
	return def
}

func str(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		return g(x)
	}
	return fmt.Sprint(v)
}

func has(m map[string]any, key string) bool {
	_, ok := m[key]
	return ok
}

// historyFiles lists the history and its rotated files, oldest first.
func historyFiles(path string) []string {
	if path == "" {
		path = HistoryFile
	}
	var out []string
	for n := HistoryKeep; n >= 1; n-- {
		for _, ext := range []string{".zst", ".gz", ""} {
			cand := fmt.Sprintf("%s.%d%s", path, n, ext)
			if _, err := os.Stat(cand); err == nil {
				out = append(out, cand)
				break
			}
		}
	}
	if _, err := os.Stat(path); err == nil {
		out = append(out, path)
	}
	return out
}

type historyReadCloser struct {
	io.Reader
	closers []func() error
}

func (h *historyReadCloser) Close() error {
	var firstErr error
	for _, fn := range h.closers {
		if err := fn(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func openHistoryFile(name string) (io.ReadCloser, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	switch {
	case strings.HasSuffix(name, ".zst"), strings.HasSuffix(name, ".zstd"):
		dec, err := zstd.NewReader(f, zstd.WithDecoderConcurrency(1))
		if err != nil {
			f.Close()
			return nil, err
		}
		return &historyReadCloser{
			Reader:  dec,
			closers: []func() error{func() error { dec.Close(); return nil }, f.Close},
		}, nil
	case strings.HasSuffix(name, ".gz"):
		gz, err := gzip.NewReader(f)
		if err != nil {
			f.Close()
			return nil, err
		}
		return &historyReadCloser{
			Reader:  gz,
			closers: []func() error{gz.Close, f.Close},
		}, nil
	default:
		return f, nil
	}
}

// readHistory returns the events at or after since, oldest first.
func readHistory(since float64, path string) []map[string]any {
	var events []map[string]any
	eachHistory(since, path, func(e map[string]any) { events = append(events, e) })
	return events
}

// eachHistory calls fn with each event at or after since, oldest first,
// reading one line at a time: the service rebuilds what it learned from the
// whole history without holding it in memory. Lines that do not parse are
// skipped.
func eachHistory(since float64, path string, fn func(map[string]any)) {
	eachHistoryFiltered(since, path, nil, fn)
}

// eachHistoryFiltered calls fn with each event at or after since whose raw
// JSON line contains at least one substring in wantAny (or all lines when
// wantAny is empty). Rotated files whose mtime is older than since are skipped
// when nowFn tracks wall clock.
func eachHistoryFiltered(since float64, path string, wantAny [][]byte, fn func(map[string]any)) {
	activePath := path
	if activePath == "" {
		activePath = HistoryFile
	}
	useMtimeSkip := since > 0 && math.Abs(nowFn()-float64(time.Now().Unix())) < 300
	for _, name := range historyFiles(path) {
		if useMtimeSkip && name != activePath {
			if fi, err := os.Stat(name); err == nil && float64(fi.ModTime().Unix())+60 < since {
				continue
			}
		}
		rc, err := openHistoryFile(name)
		if err != nil {
			continue
		}
		r := bufio.NewReaderSize(rc, 64*1024)
		for {
			line, err := r.ReadBytes('\n')
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				want := len(wantAny) == 0
				for _, sub := range wantAny {
					if bytes.Contains(trimmed, sub) {
						want = true
						break
					}
				}
				if want {
					var event map[string]any
					if json.Unmarshal(trimmed, &event) == nil && event != nil && numOr(event, "time", 0) >= since {
						fn(event)
					}
				}
			}
			if err != nil {
				break
			}
		}
		rc.Close()
	}
}

// peaks: per label starting with prefix, the measured peaks of its last runs
// (ended leases with a memory sample, newest last), and the sizes the
// learned estimators (sizing.go) suggest from them: --mem from successful
// runs' peaks and memory-kill bumps, --cores from the learned CPU claim
// (5 runs), --disk per mount from measured disk growth.
func peaks(events []map[string]any, prefix string, last int) map[string]map[string]any {
	runs := map[string][]map[string]any{}
	for _, e := range events {
		if e["event"] == "ended" && (has(e, "mem_peak") || has(e, "disk_peak") || truthy(e["oom_kill"]) ||
			e["why"] == "memory-cap" || e["why"] == "oom") &&
			!truthy(e["reserve"]) && strings.HasPrefix(str(e["label"]), prefix) {
			label := str(e["label"])
			runs[label] = append(runs[label], e)
		}
	}
	out := map[string]map[string]any{}
	for label, ended := range runs {
		ended = lastN(ended, last) // 0 keeps all
		if len(ended) == 0 {
			continue
		}
		var mem, cores, scope []float64
		var memSamples, cpuSamples []sizeSample
		diskSamples := map[string][]sizeSample{}
		ok, bumps := 0, 0
		for _, e := range ended {
			if has(e, "mem_peak") {
				mem = append(mem, numOr(e, "mem_peak", 0))
			}
			if f, has := num(e["cores_peak"]); has {
				cores = append(cores, f)
			}
			if f, has := num(e["mem_peak_scope"]); has {
				scope = append(scope, f)
			}
			if sample, has := endedMemSample(e); has {
				memSamples = append(memSamples, sample)
				if sample.Bump {
					bumps++
				}
			}
			if !endedOK(e) {
				continue
			}
			ok++
			if sample, has := endedCPUSample(e); has {
				cpuSamples = append(cpuSamples, sample)
			}
			for mount, sample := range endedDiskSamples(e) {
				diskSamples[mount] = append(diskSamples[mount], sample)
			}
		}
		lastRun := ended[len(ended)-1]
		row := map[string]any{
			"runs": len(ended), "ok": ok, "mem_samples": len(memSamples), "oom_bumps": bumps,
			"mem_asked_last": lastRun["mem"],
			"last_time":      lastRun["time"],
		}
		if len(mem) > 0 {
			row["mem_peak_max"], row["mem_peak_last"] = maxOf(mem), mem[len(mem)-1]
		}
		if est, ok := estimateSize(memSamples, PeakSizingMargin); ok {
			row["suggest_mem"], row["confidence_factor"] = est.Value, round(est.Factor, 3)
		}
		if len(cores) > 0 {
			row["cores_peak_max"] = maxOf(cores)
		}
		if claim, ok := cpuEstimate(cpuSamples, CPULearnRuns); ok {
			row["suggest_cores"] = math.Ceil(claim*2) / 2
		}
		if len(scope) > 0 {
			row["mem_peak_scope_max"] = maxOf(scope)
		}
		if len(diskSamples) > 0 {
			disk := map[string]any{}
			for mount, samples := range diskSamples {
				if est, ok := estimateSize(samples, PeakSizingMargin); ok {
					disk[mount] = est.Value
				}
			}
			row["suggest_disk"] = disk
		}
		out[label] = row
	}
	return out
}

// recordMemSample is the memory sample a job record teaches (as
// endedMemSample for history events): its sampled peak after a successful
// run, a bump after a memory kill.
func recordMemSample(r map[string]any) (sizeSample, bool) {
	if truthy(r["rs"]) || truthy(r["hold"]) {
		return sizeSample{}, false
	}
	at := numOr(r, "t", 0)
	mu := numOr(r, "mu", 0)
	x, hasX := num(r["x"])
	sigkill := numOr(r, "sg", 0) == 9 || (hasX && x == 137)
	failed := truthy(r["sg"]) || (hasX && x != 0) || truthy(r["why"])
	if size, killed := memoryKill(str(r["why"]), numOr(r, "ok", 0), sigkill, failed, mu, numOr(r, "m", 0)); killed {
		return sizeSample{V: oomBump(size), T: at, Bump: true}, true
	}
	if hasX && x == 0 && !truthy(r["why"]) && has(r, "mu") {
		return sizeSample{V: mu, T: at}, true
	}
	return sizeSample{}, false
}

func maxOf(values []float64) float64 {
	best := math.Inf(-1)
	for _, v := range values {
		best = math.Max(best, v)
	}
	return best
}

func sum(values []float64) float64 {
	total := 0.0
	for _, v := range values {
		total += v
	}
	return total
}

// readJobs returns job records that ended at or after since, oldest file first.
func readJobs(since float64, dir string) []map[string]any {
	if dir == "" {
		dir = filepath.Join(filepath.Dir(StateFile), "jobs")
	}
	month := time.Unix(int64(math.Max(since, 0)), 0).UTC().Format("2006-01")
	paths, _ := filepath.Glob(filepath.Join(dir, "*.jsonl*"))
	sort.Strings(paths)
	var records []map[string]any
	for _, path := range paths {
		name := strings.SplitN(filepath.Base(path), ".", 2)[0]
		if !monthPattern.MatchString(name) || name < month {
			continue
		}
		records = append(records, readJobFile(path, since)...)
	}
	return records
}

func readJobFile(path string, since float64) []map[string]any {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var r io.Reader = f
	if strings.HasSuffix(path, ".gz") {
		gz, err := gzip.NewReader(f)
		if err != nil {
			return nil
		}
		defer gz.Close()
		r = gz
	}
	var records []map[string]any
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		var record map[string]any
		if json.Unmarshal(scanner.Bytes(), &record) != nil || record == nil {
			continue
		}
		if numOr(record, "t", 0) >= since {
			records = append(records, record)
		}
	}
	return records
}

// orderedTotals sums values per key, remembering first-seen order so
// max-by-value picks the first of equal totals.
type orderedTotals struct {
	keys   []string
	values map[string]float64
}

func newTotals() *orderedTotals { return &orderedTotals{values: map[string]float64{}} }

func (o *orderedTotals) add(key string, v float64) {
	if _, ok := o.values[key]; !ok {
		o.keys = append(o.keys, key)
	}
	o.values[key] += v
}

func (o *orderedTotals) filterAtLeast(min float64) *orderedTotals {
	out := newTotals()
	for _, k := range o.keys {
		if o.values[k] >= min {
			out.add(k, o.values[k])
		}
	}
	return out
}

func (o *orderedTotals) argmax() string {
	best, bestKey := math.Inf(-1), ""
	for _, k := range o.keys {
		if o.values[k] > best {
			best, bestKey = o.values[k], k
		}
	}
	return bestKey
}

// jobsFromHistory rebuilds job records from history events (leases that
// ended before job telemetry, or with it off): no cgroup counters, but wait
// reasons, requested sizes, exit codes and the sampled peaks.
func jobsFromHistory(events []map[string]any) []map[string]any {
	type mark struct {
		t    float64
		kind string
	}
	kinds := map[string][]mark{}
	for _, e := range events {
		if e["event"] == "waiting" && truthy(e["id"]) {
			id := str(e["id"])
			kinds[id] = append(kinds[id], mark{numOr(e, "time", 0), waitKind(str(e["kind"]))})
		}
	}
	var records []map[string]any
	for _, e := range events {
		if e["event"] != "ended" || !has(e, "id") {
			continue
		}
		get := func(key string, def any) any {
			if v, ok := e[key]; ok {
				return v
			}
			return def
		}
		rec := map[string]any{"v": 0, "id": e["id"], "t": get("time", 0.0), "as": get("agent", ""),
			"lb": get("label", ""), "c": get("cores", 0.0), "m": get("mem", 0.0),
			"w": get("wait", 0.0), "r": get("run", 0.0)}
		for _, kv := range [][2]string{{"io", "io"}, {"reserve", "rs"}, {"held", "hold"}} {
			if truthy(e[kv[0]]) {
				rec[kv[1]] = 1
			}
		}
		if truthy(e["exclusive"]) {
			rec["ex"] = e["exclusive"]
		}
		if truthy(e["locks"]) {
			rec["lk"] = e["locks"]
		}
		if code, ok := e["code"]; ok {
			rec["x"] = code
			if truthy(e["signal"]) {
				rec["sg"] = e["signal"]
			} else if c, ok := num(code); ok && isInt(code) {
				if _, crash := CrashSignals[int(c)-128]; crash {
					rec["sg"] = int(c) - 128
				}
			}
		}
		for _, kv := range [][2]string{
			{"mem_peak", "mu"}, {"mem_peak_scope", "mp"}, {"cores_peak", "cps"},
			{"energy_wh", "ew"}, {"watts_avg", "wa"}, {"cost_usd", "cost"}, {"currency", "cur"},
			{"gpu_pct_avg", "gu"}, {"gpu_pct_peak", "gx"},
			{"io_read_bytes", "rb"}, {"io_write_bytes", "wb"},
		} {
			if v, ok := e[kv[0]]; ok {
				rec[kv[1]] = v
			}
		}
		if v, ok := num(e["peak_vram_mib"]); ok && v > 0 {
			rec["gm"] = v * float64(MiB)
		}
		t, _ := num(rec["t"])
		r, _ := num(rec["r"])
		w, _ := num(rec["w"])
		start := t - r - w
		var spans []mark
		for _, m := range kinds[str(e["id"])] {
			if start-1 <= m.t && m.t <= t-r+1 {
				spans = append(spans, m)
			}
		}
		if len(spans) > 0 && w > 0 {
			granted := t - r
			marks := append([]mark{{start, "line"}}, spans...)
			marks = append(marks, mark{granted, ""})
			total := newTotals()
			for i := 0; i+1 < len(marks); i++ {
				total.add(marks[i].kind, math.Max(0, marks[i+1].t-marks[i].t))
			}
			if total = total.filterAtLeast(0.05); len(total.keys) > 0 {
				rec["wk"] = total.argmax()
			}
		} else if w >= 1 {
			rec["wk"] = "line"
		}
		records = append(records, rec)
	}
	return records
}

func quantile(values []float64, q float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	return sorted[int(math.Max(0, math.Ceil(q*float64(len(sorted)))-1))]
}

func roundUp(value, step float64) float64 {
	return math.Ceil(value/step-1e-9) * step
}

// optional is a nullable number in a report row (JSON null).
func optional(v float64, ok bool) any {
	if !ok {
		return nil
	}
	return v
}

// summarizeJobs: per group (label, as or repo): counts, waits, run times,
// reserved vs used cores and memory, OOM kills and crash signals, CPU
// efficiency and a suggested --cores/--mem. Sorted by total queue wait.
func summarizeJobs(records []map[string]any, by string) []map[string]any {
	key := map[string]string{"label": "lb", "as": "as", "repo": "repo"}[by]
	if key == "" {
		key = "lb"
	}
	var order []string
	groups := map[string][]map[string]any{}
	for _, r := range records {
		name := "?"
		if truthy(r[key]) {
			name = str(r[key])
		}
		if _, ok := groups[name]; !ok {
			order = append(order, name)
		}
		groups[name] = append(groups[name], r)
	}
	peakOf := func(r map[string]any) float64 {
		if v, ok := num(r["cp"]); ok {
			return v
		}
		return numOr(r, "cps", 0)
	}
	var rows []map[string]any
	for _, name := range order {
		rs := groups[name]
		n := float64(len(rs))
		var measured []map[string]any
		var peakCores, avgCores, memPeaks, reqCores, reqMem, runs, waits []float64
		for _, r := range rs {
			// Reserved leases hold capacity for others: their use says nothing.
			if (has(r, "cp") || has(r, "cps")) && !truthy(r["rs"]) {
				measured = append(measured, r)
				peakCores = append(peakCores, peakOf(r))
			}
			if v, ok := num(r["ca"]); ok {
				avgCores = append(avgCores, math.Max(0, v))
			}
			if v, ok := num(r["mu"]); ok && has(r, "mu") && !truthy(r["rs"]) {
				memPeaks = append(memPeaks, v)
			}
			reqCores = append(reqCores, numOr(r, "c", 0))
			reqMem = append(reqMem, numOr(r, "m", 0))
			runs = append(runs, numOr(r, "r", 0))
			waits = append(waits, numOr(r, "w", 0))
		}
		kinds := newTotals()
		for _, r := range rs {
			if wq, ok := r["wq"].(map[string]any); ok && len(wq) > 0 {
				keys := make([]string, 0, len(wq))
				for k := range wq {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				for _, k := range keys {
					v, _ := num(wq[k])
					kinds.add(k, v)
				}
			} else if truthy(r["wk"]) {
				kinds.add(str(r["wk"]), numOr(r, "w", 0))
			}
		}
		oom, killed, failed := 0.0, 0, 0
		signals := map[string]any{}
		reservedCoreSeconds, usedCoreSeconds := 0.0, 0.0
		for _, r := range rs {
			oom += numOr(r, "ok", 0)
			x, hasX := num(r["x"])
			if truthy(r["ok"]) || (hasX && x == 137 && !has(r, "ok")) {
				killed++
			}
			if truthy(r["sg"]) {
				sg, _ := num(r["sg"])
				label, ok := CrashSignals[int(sg)]
				if !ok {
					label = str(r["sg"])
				}
				count, _ := num(signals[label])
				signals[label] = int(count) + 1
			}
			if r["x"] != nil && !(hasX && x == 0) {
				failed++
			}
			if ca, ok := num(r["ca"]); ok {
				reservedCoreSeconds += numOr(r, "c", 0) * numOr(r, "r", 0)
				usedCoreSeconds += math.Max(0, ca) * numOr(r, "r", 0)
			}
		}
		var efficiency any
		if reservedCoreSeconds > 0 {
			efficiency = round(usedCoreSeconds/reservedCoreSeconds, 2)
		} else if len(measured) > 0 {
			asked := 0.0
			for _, r := range measured {
				asked += numOr(r, "c", 0)
			}
			efficiency = round(sum(peakCores)/math.Max(asked, 1e-9), 2)
		}
		byReason := map[string]any{}
		for _, k := range kinds.keys {
			byReason[k] = round(kinds.values[k], 1)
		}
		row := map[string]any{
			"group": name, "jobs": len(rs), "wait_total_s": round(sum(waits), 1),
			"wait_avg_s": round(sum(waits)/n, 1), "wait_p90_s": round(quantile(waits, 0.9), 1),
			"wait_by_reason_s": byReason,
			"run_avg_s":        round(sum(runs)/n, 1), "run_total_s": round(sum(runs), 1),
			"cores_req_avg":  round(sum(reqCores)/n, 2),
			"cores_used_avg": optional(round(sum(avgCores)/float64(len(avgCores)), 2), len(avgCores) > 0),
			"cores_peak_avg": optional(round(sum(peakCores)/float64(len(peakCores)), 2), len(peakCores) > 0),
			"cores_peak_p90": optional(round(quantile(peakCores, 0.9), 2), len(peakCores) > 0),
			"mem_req_avg":    int64(sum(reqMem) / n),
			"mem_peak_p95":   optional(quantile(memPeaks, 0.95), len(memPeaks) > 0),
			"mem_peak_max":   optional(maxOf(memPeaks), len(memPeaks) > 0),
			"oom_kills":      oom, "killed": killed, "signals": signals,
			"failed":        failed,
			"efficiency":    efficiency,
			"measured_runs": len(measured),
		}
		var okPeaks, okCaps []float64
		for _, r := range measured {
			if x, ok := num(r["x"]); ok && x == 0 {
				okPeaks = append(okPeaks, peakOf(r))
				okCaps = append(okCaps, numOr(r, "c", 0))
			}
		}
		if len(okPeaks) >= 3 {
			cores := math.Max(CPULearnFloor, roundUp(quantile(okPeaks, 0.9)*(1+CPULearnMargin), 0.5))
			// A job at its cap may want more, but its runs cannot show it.
			row["suggest_cores"] = math.Min(cores, maxOf(okCaps))
		}
		// --mem from the learned estimator (sizing.go): successful runs'
		// peaks and memory-kill bumps, oldest first.
		var memSamples []sizeSample
		var unusedByteSeconds, reservedByteSeconds float64
		for _, r := range rs {
			if sample, ok := recordMemSample(r); ok {
				memSamples = append(memSamples, sample)
			}
			if mu, ok := num(r["mu"]); ok && !truthy(r["rs"]) {
				size, run := numOr(r, "m", 0), numOr(r, "r", 0)
				reservedByteSeconds += size * run
				unusedByteSeconds += math.Max(0, size-mu) * run
			}
		}
		if est, ok := estimateSize(memSamples, PeakSizingMargin); ok {
			row["suggest_mem"] = int64(est.Value)
		}
		// Memory reserved but never used: (requested - sampled peak) x run time.
		if reservedByteSeconds > 0 {
			row["mem_unused_gib_h"] = round(unusedByteSeconds/float64(GiB)/3600, 2)
			row["mem_unused_frac"] = round(unusedByteSeconds/reservedByteSeconds, 2)
		}
		// Power, energy, cost, GPU/VRAM, and I/O telemetry totals (omitted when absent).
		var totalWh, totalCost, wattsSum, gpuSum, ioRead, ioWrite float64
		var wattsN, gpuN int
		var vramMax float64
		currency := ""
		for _, r := range rs {
			if v, ok := num(r["ew"]); ok && v > 0 {
				totalWh += v
			}
			if v, ok := num(r["wa"]); ok && v > 0 {
				wattsSum += v
				wattsN++
			}
			if v, ok := num(r["cost"]); ok && v > 0 {
				totalCost += v
				if currency == "" {
					currency = str(r["cur"])
				}
			}
			if v, ok := num(r["gm"]); ok && v > vramMax {
				vramMax = v
			}
			if v, ok := num(r["gu"]); ok && v > 0 {
				gpuSum += v
				gpuN++
			}
			if v, ok := num(r["rb"]); ok && v > 0 {
				ioRead += v
			}
			if v, ok := num(r["wb"]); ok && v > 0 {
				ioWrite += v
			}
		}
		if totalWh > 0 {
			row["energy_wh_total"] = round(totalWh, 3)
		}
		if wattsN > 0 {
			row["watts_avg"] = round(wattsSum/float64(wattsN), 1)
		}
		if totalCost > 0 {
			rounded := round(totalCost, 4)
			row["cost_total"] = rounded
			row["power_cost_total"] = rounded
			if currency != "" {
				row["currency"] = currency
			}
		}
		if vramMax > 0 {
			row["vram_peak_max"] = int64(vramMax)
		}
		if gpuN > 0 {
			row["gpu_pct_avg"] = round(gpuSum/float64(gpuN), 1)
		}
		if ioRead > 0 {
			row["io_read_total"] = int64(ioRead)
		}
		if ioWrite > 0 {
			row["io_write_total"] = int64(ioWrite)
		}
		rows = append(rows, row)
	}
	sort.SliceStable(rows, func(i, j int) bool {
		wi, wj := rows[i]["wait_total_s"].(float64), rows[j]["wait_total_s"].(float64)
		if wi != wj {
			return wi > wj
		}
		return rows[i]["run_total_s"].(float64) > rows[j]["run_total_s"].(float64)
	})
	return rows
}

// minutes is "" for nil, else seconds as "N.Nm".
func minutes(v any) string {
	f, ok := num(v)
	if !ok {
		return ""
	}
	return fmt.Sprintf("%.1fm", f/60)
}

// commas formats v rounded to a whole number with thousands separators (1,234).
func commas(v float64) string {
	s := strconv.FormatFloat(math.Abs(v), 'f', 0, 64)
	var b strings.Builder
	if v < 0 && s != "0" {
		b.WriteByte('-')
	}
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	return b.String()
}

func rssOverLimit(peak, limit float64) string {
	return fmt.Sprintf("peak %s MiB RSS > %s MiB", commas(peak/float64(MiB)), commas(limit/float64(MiB)))
}
