package main

import (
	"container/heap"
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strings"
)

// agent-coord replay: runs a history's jobs through the admission code again
// under a policy, on a simulated clock, and reports wait and stretch by run
// length, so that a policy can be judged before a machine runs on it.
//
// The model: each job arrives when it did, asks for what it asked, uses the
// CPU and memory it was measured at and needs the time it took; while jobs
// together use more than the machine has, all slow down alike. A job its
// agent asked for soon after another of its jobs ended arrives that much
// after that job ends in the simulation too: agents wait for results, and
// without this a slower policy would look far worse than it is. Load outside
// leases is what host.jsonl beside the file says, else --outside cores;
// disk and VMs are left out, and so is a shared job's gain from
// using idle cores, so compare policies with each other, not with the past.

// replayPolicies are what --policy takes.
var replayPolicies = map[string]func(c *Coordinator){
	"current":        func(*Coordinator) {},
	"fixed":          func(c *Coordinator) { c.config.ShareCPU = 0 },
	"short-pass":     func(c *Coordinator) { c.config.ShortPass = 1 },
	"shortest-first": func(c *Coordinator) { c.config.BackfillShortestFirst = 1 },
	"shared":         func(c *Coordinator) { c.config.ShareCPU = 1 },
}

// ReplayThink is the longest gap after an agent's previous job at which the
// next one is taken to have waited for it.
const ReplayThink = 20 * 60.0

// ReplayStep is the longest simulated time between two ticks: the service's
// own interval (its wait and its one-second measurement), since measured use
// is smoothed per tick.
var ReplayStep = Tick + 1

type replayJob struct {
	asked, run  float64
	cores, used float64 // asked for, and used while running
	mem         int64   // peak
	waited      float64 // recorded
	request     map[string]any

	after *replayJob // the job it followed, or nil
	gap   float64    // how long after it
	next  []*replayJob
	end   float64 // recorded

	pid     int
	id      string
	seq     uint64 // FIFO tie-breaker for simultaneous arrivals
	started float64
	left    float64 // run time still needed
	cpu     float64 // CPU seconds so far
	wait    float64
	took    float64
}

// arrivalHeap orders known arrivals by earliest asked time, breaking ties FIFO.
type arrivalHeap []*replayJob

func (h arrivalHeap) Len() int { return len(h) }
func (h arrivalHeap) Less(i, j int) bool {
	if h[i].asked != h[j].asked {
		return h[i].asked < h[j].asked
	}
	return h[i].seq < h[j].seq
}
func (h arrivalHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *arrivalHeap) Push(x any)   { *h = append(*h, x.(*replayJob)) }
func (h *arrivalHeap) Pop() any {
	old := *h
	n := len(old)
	j := old[n-1]
	old[n-1] = nil
	*h = old[:n-1]
	return j
}

// replayJobs are the jobs in a history that ran, in order of arrival;
// records are the same jobs' records, where known, for their mean CPU.
func replayJobs(events, records []map[string]any) []*replayJob {
	mean := map[string]float64{}
	for _, r := range records {
		if v, ok := num(r["ca"]); ok {
			mean[str(r["id"])] = math.Max(0, v)
		}
	}
	var jobs []*replayJob
	for _, e := range events {
		run := numOr(e, "run", 0)
		if e["event"] != "ended" || run <= 0 || truthy(e["reserve"]) || truthy(e["held"]) {
			continue
		}
		j := &replayJob{run: run, waited: numOr(e, "wait", 0), cores: numOr(e, "cores", 1), mem: int64(numOr(e, "mem_peak", 0))}
		j.asked = numOr(e, "time", 0) - run - j.waited
		j.used = math.Min(numOr(e, "cores_peak", j.cores), j.cores)
		if s, ok := num(e["cpu_s"]); ok {
			j.used = math.Min(s/run, j.cores)
		} else if v, ok := mean[str(e["id"])]; ok {
			j.used = math.Min(v, j.cores)
		}
		ask := numOr(e, "min_cores", j.cores)
		mem := numOr(e, "mem", float64(GiB))
		if j.mem == 0 {
			j.mem = int64(mem / 2)
		}
		isMachineExcl := e["exclusive"] == "machine" || e["exclusive"] == true
		j.request = map[string]any{"op": "acquire", "agent": e["agent"], "label": e["label"], "cores": ask, "mem": mem,
			"io": truthy(e["io"]), "exclusive": isMachineExcl, "locks": orEmptyAny(e["locks"]),
			"exclusive_locks": orEmptyAny(e["exclusive_locks"]), "headroom": numOr(e, "headroom", 0),
			"priority": e["priority"], "project": e["project"], "repo": e["project"], "client": ClientVersion, "scoped": true}
		if isMachineExcl {
			j.request["exclusive_locks"] = []any{} // implied; only old clients sent both
		}
		if e["expect_source"] == "explicit" {
			j.request["expect"] = e["expect"]
		}
		if high := numOr(e, "max_cores", 0); high > ask {
			j.request["max_cores"], j.request["resizable"] = high, true
		}
		j.end = j.asked + j.waited + j.run
		jobs = append(jobs, j)
	}
	sort.SliceStable(jobs, func(a, b int) bool { return jobs[a].asked < jobs[b].asked })
	byAgent := map[string][]*replayJob{}
	for _, j := range jobs {
		agent := str(j.request["agent"])
		for _, p := range byAgent[agent] {
			if p.end <= j.asked+1 && j.asked-p.end <= ReplayThink && (j.after == nil || p.end > j.after.end) {
				j.after, j.gap = p, math.Max(j.asked-p.end, 0)
			}
		}
		if j.after != nil {
			j.after.next = append(j.after.next, j)
		}
		byAgent[agent] = lastN(append(byAgent[agent], j), 50)
	}
	return jobs
}

func orEmptyAny(v any) any {
	if list, ok := v.([]any); ok {
		return list
	}
	return []any{}
}

// replay runs jobs under a policy on a machine of cores and mem, in dir
// (scratch), and fills in their wait and took. It returns how many never ran.
func replay(jobs []*replayJob, policy func(*Coordinator), cores float64, mem int64, outside func(at float64) float64, dir string) int {
	if len(jobs) == 0 {
		return 0
	}
	now := jobs[0].asked
	running := map[int]*replayJob{} // by fake PID
	off := false
	c := newCoordinator(filepath.Join(dir, "state.json"), Options{
		Measure: func() Sample {
			busy, used := outside(now), int64(0)
			for _, j := range running {
				busy += j.used
				used += j.mem
			}
			// Pressure as a crowd would show it: nothing until the cores are full.
			psi := clamp(100*(busy-cores)/cores, 0, 100)
			return Sample{Busy: math.Min(busy, cores), Available: max(mem+ReserveMem-used, 0), CPUPSI: &psi}
		},
		Capacity: func() (float64, int64) { return cores, mem },
		CPUSeconds: func(pid int) (float64, bool) {
			j, ok := running[pid]
			if !ok {
				return 0, false
			}
			return j.cpu, true
		},
		Footprint: func(pid int) int64 {
			if j, ok := running[pid]; ok {
				return j.mem
			}
			return 0
		},
		ScopeMemory: func(pid int) (int64, *int64, bool) {
			j, ok := running[pid]
			if !ok {
				return 0, nil, false
			}
			return j.mem, &j.mem, true
		},
		TreePIDs: func(pid int) []int { return []int{pid} }, LeaseCgroups: func(int, bool) map[string]bool { return nil },
		GPUSample: func() (float64, bool) { return 0, false }, DiskFree: func(string) int64 { return 1 << 50 },
		HistoryFile: filepath.Join(dir, "history.jsonl"), JobsDir: filepath.Join(dir, "jobs"), TmpRoot: filepath.Join(dir, "tmp"),
		JobTelemetry: &off, MemoryOnly: true, Now: func() float64 { return now }, Mono: func() float64 { return now },
	})
	c.stderr = func(string, ...any) {}
	c.alive = func(int) bool { return true }
	c.processStart = func(int) string { return "" }
	c.sliceCPU = func() map[string]float64 { return nil }
	c.findOutside = func() []outsideAgent { return nil }
	policy(c)

	waiting := map[string]*replayJob{}
	start := func() {
		for _, x := range c.State.Leases {
			if j := waiting[x.ID]; j != nil {
				delete(waiting, x.ID)
				j.started, j.wait = now, now-j.asked
				running[j.pid] = j
			}
		}
	}
	refused, pids := 0, 1_000_000
	var arrivalSeq uint64
	arrivals := make(arrivalHeap, 0, len(jobs)) // known arrivals, soonest first (FIFO ties)
	arrive := func(j *replayJob, at float64) {
		j.asked = at
		arrivalSeq++
		j.seq = arrivalSeq
		heap.Push(&arrivals, j)
	}
	ended := func(j *replayJob) {
		for _, n := range j.next {
			arrive(n, now+n.gap)
		}
	}
	for _, j := range jobs {
		if j.after == nil {
			arrivalSeq++
			j.seq = arrivalSeq
			arrivals = append(arrivals, j)
		}
	}
	heap.Init(&arrivals)
	for len(arrivals) > 0 || len(running) > 0 || len(waiting) > 0 {
		load := outside(now)
		for _, j := range running {
			load += j.used
		}
		rate := math.Min(1, cores/math.Max(load, 1e-9))
		// The next moment anything happens, at most a step away while
		// something runs or waits.
		at := now + ReplayStep
		if len(arrivals) > 0 {
			if len(running)+len(waiting) == 0 {
				at = arrivals[0].asked
			}
			at = math.Min(at, arrivals[0].asked)
		}
		for _, j := range running {
			at = math.Min(at, now+j.left/rate)
		}
		at = math.Max(at, now)
		for _, j := range running {
			j.left -= (at - now) * rate
			j.cpu += (at - now) * rate * j.used
		}
		now = at
		for _, pid := range sortedInts(running) {
			if j := running[pid]; j.left <= 1e-6 {
				j.took = now - j.started
				delete(running, pid)
				c.Handle(map[string]any{"op": "release", "id": j.id, "code": 0.0, "cpu_s": j.cpu})
				ended(j)
			}
		}
		for len(arrivals) > 0 && arrivals[0].asked <= now {
			j := heap.Pop(&arrivals).(*replayJob)
			pids++
			j.pid, j.left, j.cpu = pids, j.run, 0
			req := map[string]any{"pid": float64(j.pid)}
			for k, v := range j.request {
				req[k] = v
			}
			r := c.Handle(req)
			if j.id = str(r["id"]); j.id == "" {
				refused++ // more than this machine has
				j.took = -1
				ended(j)
				continue
			}
			waiting[j.id] = j
		}
		c.Tick()
		start()
		// A queue that cannot move without anything running never will.
		if len(running) == 0 && len(waiting) > 0 && len(arrivals) == 0 {
			if now-c.State.Queue[0].Asked > 86400 {
				never := refused
				var markUnrun func(j *replayJob)
				markUnrun = func(j *replayJob) {
					if j.took < 0 {
						return
					}
					j.took = -1
					never++
					for _, n := range j.next {
						markUnrun(n)
					}
				}
				for _, j := range waiting {
					markUnrun(j)
				}
				return never
			}
		}
	}
	return refused
}

// outsideLoad is the cores used outside leases at a time: from the host
// samples (hostsample.go) of the hour around it, else always.
func outsideLoad(samples []map[string]any, always float64) func(at float64) float64 {
	byHour := map[int][2]float64{}
	for _, e := range samples {
		hour := int(fv(e["time"]) / 3600)
		s := byHour[hour]
		byHour[hour] = [2]float64{s[0] + math.Max(fv(e["busy"])-fv(e["leased"]), 0), s[1] + 1}
	}
	return func(at float64) float64 {
		if s, ok := byHour[int(at/3600)]; ok {
			return s[0] / s[1]
		}
		return always
	}
}

func sortedInts(m map[int]*replayJob) []int {
	out := make([]int, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Ints(out)
	return out
}

func cmdReplay(a *Args) error {
	name := firstNonEmpty(a.Policy, "current")
	policy, ok := replayPolicies[name]
	if !ok {
		return &usageError{"agent-coord replay", fmt.Sprintf("argument --policy: invalid choice: '%s' (choose from %s)",
			name, strings.Join(sortedKeys(replayPolicies), ", "))}
	}
	since := 0.0
	path := expandUser(a.File)
	wantEnded := [][]byte{[]byte(`"ended"`)}
	var kept []map[string]any
	if a.Since != nil {
		if newest, ok := newestHistoryTime(path); ok {
			since = newest - *a.Since
			eachHistoryFilteredNoMtime(since, path, wantEnded, func(e map[string]any) {
				kept = append(kept, e)
			})
		} else {
			events := readHistoryNoMtime(0, path)
			if len(events) > 0 {
				since = fv(events[len(events)-1]["time"]) - *a.Since
				for _, e := range events {
					if fv(e["time"]) >= since {
						kept = append(kept, e)
					}
				}
			}
		}
	} else {
		eachHistoryFilteredNoMtime(0, path, wantEnded, func(e map[string]any) {
			kept = append(kept, e)
		})
	}
	jobs := replayJobs(kept, readHistoryNoMtime(0, filepath.Join(filepath.Dir(path), "jobs.jsonl")))
	if len(jobs) == 0 {
		return fail("agent-coord replay: no finished jobs in %s", a.File)
	}
	cores, mem := capacity()
	if a.Cores != nil {
		cores = *a.Cores
	}
	if a.Mem != nil {
		mem = *a.Mem
	}
	never := replay(jobs, policy, cores, mem,
		outsideLoad(readHistoryNoMtime(since, filepath.Join(filepath.Dir(path), "host.jsonl")), a.Outside), "")

	var recorded, replayed []map[string]any
	for _, j := range jobs {
		if j.took < 0 {
			continue
		}
		recorded = append(recorded, map[string]any{"as": j.request["agent"], "w": j.waited, "r": j.run})
		// Bands by the recorded run time, so both tables hold the same jobs.
		replayed = append(replayed, map[string]any{"as": j.request["agent"], "w": math.Max(j.wait+j.took-j.run, 0), "r": j.run})
	}
	before, _ := blockedTime(recorded)
	after, _ := blockedTime(replayed)
	if a.JSON {
		out("%s", marshalIndent(map[string]any{"policy": name, "cores": cores, "mem": mem, "jobs": len(jobs),
			"never_ran": never, "recorded": before, "replayed": after}))
		return nil
	}
	out("%d jobs on %s cores and %s, policy %s", len(jobs), g(cores), human(float64(mem)), name)
	out("%-12s %6s  %12s %12s  %12s %12s", "RAN", "JOBS", "DELAY_H then", "now", "STRETCH then", "now")
	for i, b := range before {
		out("%-12s %6d  %12.1f %12.1f  %12.1f %12.1f", b["band"], b["jobs"], b["wait_h"], after[i]["wait_h"], b["stretch"], after[i]["stretch"])
	}
	if never > 0 {
		out("%d job(s) never ran: they asked for more than this machine has", never)
	}
	return nil
}
