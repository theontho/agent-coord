package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// -- Helpers for Wave 2 bad-condition tests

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

func Test10WHW2_AlertsStormNoEvictionCascade(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.clock.freeze(1_700_000_000)
	f.setBusy(6) // busy machine -> no idle-with-queue alert, pure MaxAlerts+5 long-wait storm
	f.c.memoryOnly = true
	holder := f.ask(1, m("agent", "holder", "locks", []any{"vm"}))
	waiters := make([]map[string]any, MaxAlerts+5)
	for i := range waiters {
		waiters[i] = f.ask(1, m("agent", fmt.Sprintf("w%d", i), "label", "job", "locks", []any{"vm"}))
	}
	f.c.memoryOnly = false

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

	// Run 3 more ticks: ZERO repeated raises, ZERO inbox floods, ZERO evictions!
	for tick := 2; tick <= 4; tick++ {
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

	// Resolve all waiters -> all 100 active alerts clear cleanly, 0 stale suppressed keys!
	f.c.memoryOnly = true
	for _, w := range waiters {
		f.release(w)
	}
	f.release(holder)
	f.c.memoryOnly = false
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
	f.c.memoryOnly = true
	holder := f.ask(1, m("agent", "holder", "scoped", true, "locks", []any{"vm"}))
	waiters := make([]map[string]any, MaxAlerts+5)
	for i := range waiters {
		waiters[i] = f.ask(1, m("agent", fmt.Sprintf("w%d", i), "label", "job", "locks", []any{"vm"}))
	}
	f.c.memoryOnly = false
	f.clock.advance(AlertLongWait + 60)
	f.c.Tick()
	assertEq(t, len(f.c.State.Alerts), MaxAlerts)

	// Genuine critical pressure alert during an overflow storm must NEVER be dropped or evict live alerts.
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

	// Resolve ONLY the first 100 waiters: all remaining 5 must promote immediately on the next Tick()!
	f.c.memoryOnly = true
	for i := range MaxAlerts {
		f.release(waiters[i])
	}
	f.c.memoryOnly = false
	f.clock.advance(2)
	f.c.Tick()
	assertEq(t, len(f.c.State.Alerts), 5)
	for i := MaxAlerts; i < len(waiters); i++ {
		id := str(waiters[i]["id"])
		if f.c.findAlert(alertLongWait, id) < 0 {
			t.Fatalf("suppressed waiter %s was not promoted after capacity freed", id)
		}
	}
	if got := len(alertEvents(f.fixture, "alert", alertLongWait)); got != len(waiters) {
		t.Fatalf("total long-wait alert events = %d, want %d", got, len(waiters))
	}
	// Extra tick must not re-fire any promoted alert.
	f.clock.advance(2)
	f.c.Tick()
	assertEq(t, len(alertEvents(f.fixture, "alert", alertLongWait)), len(waiters))

	f.c.memoryOnly = true
	for i := MaxAlerts; i < len(waiters); i++ {
		f.release(waiters[i])
	}
	f.release(holder)
	f.c.memoryOnly = false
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
	payload := makeRealisticJobsJSONL(20)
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
	if len(recs) != 21 {
		t.Fatalf("merged record count = %d, want 21", len(recs))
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
