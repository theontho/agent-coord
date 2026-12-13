package main

// The service under many concurrent clients (#25): waiting requests polling,
// running leases, lock churn, acquire/release churn and status, all over
// the real socket. TestServiceLoad prints latency percentiles and state
// writes per second; set AGENT_COORD_LOAD=1 to run it (and
// AGENT_COORD_LOAD_SECONDS to change its length).

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"
)

type loadResult struct {
	ops     map[string][]time.Duration
	errors  int
	writes  int64
	seconds float64
}

func (r *loadResult) percentile(op string, p float64) time.Duration {
	d := r.ops[op]
	if len(d) == 0 {
		return 0
	}
	return d[min(len(d)-1, int(p*float64(len(d))))]
}

// runLoad serves on a temp socket and runs, for the given time: waiters
// clients polling a queued request every pollEvery, running leases held
// throughout, lockers taking and freeing their own lock, churners
// acquiring and releasing small leases, and one status call per second.
func runLoad(t *testing.T, seconds float64, waiters, running, lockers, churners int, pollEvery time.Duration) *loadResult {
	t.Helper()
	dir := shortTempDir(t)
	sock := filepath.Join(dir, "sock")
	ctx, cancel := context.WithCancel(context.Background())
	ready, done := make(chan struct{}), make(chan error, 1)
	captureOutput(t)
	go func() {
		done <- serveContext(ctx, sock, filepath.Join(dir, "state.json"), Options{
			Measure:     func() Sample { return Sample{Available: 64 * GiB} },
			Capacity:    func() (float64, int64) { return 16, 64 * GiB },
			CPUSeconds:  func(int) (float64, bool) { return 0, false },
			ScopeMemory: func(int) (int64, *int64, bool) { return 0, nil, false },
			Footprint:   func(int) int64 { return GiB },
			ConfigFile:  filepath.Join(dir, "none.toml"),
		}, ready)
	}()
	<-ready
	defer func() { cancel(); <-done }()
	pid := float64(os.Getpid())
	call := func(req map[string]any) map[string]any {
		r, err := rawCall(req, sock)
		if err != nil {
			t.Fatalf("%v: %v", req["op"], err)
		}
		return r
	}
	acquire := func(agent string, cores float64) map[string]any {
		return call(map[string]any{"op": "acquire", "agent": agent, "pid": pid, "cores": cores,
			"mem": float64(GiB), "label": agent + " job", "exclusive": false, "locks": []any{},
			"cwd": "/src/" + agent})
	}
	for i := range running {
		if r := acquire(fmt.Sprintf("run%d", i), 1); r["state"] != "granted" {
			t.Fatalf("running lease %d: %v", i, r)
		}
	}
	ids := make([]string, waiters)
	for i := range waiters {
		r := acquire(fmt.Sprintf("wait%d", i), 16)
		if r["state"] != "waiting" {
			t.Fatalf("waiting request %d: %v", i, r)
		}
		ids[i] = str(r["id"])
	}

	var mu sync.Mutex
	res := &loadResult{ops: map[string][]time.Duration{}, seconds: seconds}
	timed := func(op string, req map[string]any) map[string]any {
		start := time.Now()
		r, err := rawCall(req, sock)
		took := time.Since(start)
		mu.Lock()
		defer mu.Unlock()
		res.ops[op] = append(res.ops[op], took)
		if err != nil || r["error"] != nil {
			res.errors++
		}
		return r
	}
	writes0 := stateWrites.Load()
	deadline := time.Now().Add(time.Duration(seconds * float64(time.Second)))
	var wg sync.WaitGroup
	started := 0
	loop := func(every time.Duration, body func()) {
		// Spread the clients over the period, as independent clients are.
		offset := time.Duration(started) * every / time.Duration(waiters+lockers+churners+1)
		started++
		wg.Add(1)
		go func() {
			defer wg.Done()
			time.Sleep(offset)
			for time.Now().Before(deadline) {
				next := time.Now().Add(every)
				body()
				time.Sleep(time.Until(next))
			}
		}()
	}
	for i := range waiters {
		loop(pollEvery, func() { timed("poll", map[string]any{"op": "poll", "id": ids[i]}) })
	}
	for i := range lockers {
		name, agent := fmt.Sprintf("res%d", i), fmt.Sprintf("locker%d", i)
		loop(pollEvery, func() {
			timed("lock", map[string]any{"op": "lock", "agent": agent, "name": name, "reason": "load"})
			timed("unlock", map[string]any{"op": "unlock", "agent": agent, "name": name})
		})
	}
	for i := range churners {
		agent := fmt.Sprintf("churn%d", i)
		loop(pollEvery, func() {
			r := timed("acquire", map[string]any{"op": "acquire", "agent": agent, "pid": pid, "cores": 1.0,
				"mem": float64(GiB), "label": agent + " job", "exclusive": false, "locks": []any{}})
			timed("release", map[string]any{"op": "release", "id": r["id"], "agent": agent})
		})
	}
	loop(time.Second, func() { timed("status", map[string]any{"op": "status"}) })
	wg.Wait()
	res.writes = stateWrites.Load() - writes0
	for op := range res.ops {
		slices.Sort(res.ops[op])
	}
	return res
}

func (r *loadResult) report(t *testing.T) {
	t.Helper()
	total := 0
	for _, op := range sortedKeys(r.ops) {
		total += len(r.ops[op])
		t.Logf("%-8s n=%-6d p50=%-10v p99=%-10v max=%v", op, len(r.ops[op]),
			r.percentile(op, 0.5).Round(time.Microsecond), r.percentile(op, 0.99).Round(time.Microsecond),
			r.percentile(op, 1).Round(time.Microsecond))
	}
	t.Logf("requests/s=%.0f state writes/s=%.1f errors=%d", float64(total)/r.seconds,
		float64(r.writes)/r.seconds, r.errors)
}

func loadSeconds() float64 {
	if v, err := strconv.ParseFloat(os.Getenv("AGENT_COORD_LOAD_SECONDS"), 64); err == nil && v > 0 {
		return v
	}
	return 10
}

// TestServiceLoad: the issue's scenario (50 waiting clients polling every
// Poll seconds, 10 running leases, 5 locks, status every second) and a
// stress run of 100 clients with no pause between requests.
func TestServiceLoad(t *testing.T) {
	if windows {
		t.Skip("Unix socket")
	}
	if os.Getenv("AGENT_COORD_LOAD") == "" {
		t.Skip("set AGENT_COORD_LOAD=1 to run the load test")
	}
	seconds := loadSeconds()
	t.Run("realistic", func(t *testing.T) {
		runLoad(t, seconds, 50, 10, 5, 5, time.Duration(Poll*float64(time.Second))).report(t)
	})
	t.Run("polling", func(t *testing.T) {
		runLoad(t, seconds, 50, 10, 0, 0, time.Duration(Poll*float64(time.Second))).report(t)
	})
	t.Run("stress", func(t *testing.T) {
		runLoad(t, seconds, 80, 10, 10, 10, 0).report(t)
	})
}
