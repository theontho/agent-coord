//go:build !windows

package main

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeBedsideDaemon struct {
	sockPath string
	ln       net.Listener
	mu       sync.Mutex
	conns    map[net.Conn]bool
	closed   bool
	infoText string
	dir      []bedsideDirEntry
	liveVals []int32
	liveTS   int64
	procsAns string
	histAns  []byte
	errAns   string
	wg       sync.WaitGroup
}

func startFakeBedsideDaemon(t *testing.T, sockPath string) *fakeBedsideDaemon {
	t.Helper()
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix %s: %v", sockPath, err)
	}
	d := &fakeBedsideDaemon{
		sockPath: sockPath,
		ln:       ln,
		conns:    map[net.Conn]bool{},
		infoText: "host=testbox\nos=linux\ncores=16\nprice_per_kwh=0.25\ncurrency=$\nbaseline_watts=30\npsu_efficiency=0.9\nprocs=cpu,mem,disk,energy\ngpu.g0=RTX 4090\ngpu_series.g0=nvidia,g0.u,g0.mem,g0.memt,g0.pw,g0.t\n",
		dir: []bedsideDirEntry{
			{Name: "cpu", Scale: 10},
			{Name: "p.pkg", Scale: 10},
			{Name: "g0.pw", Scale: 10},
			{Name: "p.wall", Scale: 10},
		},
		liveVals: []int32{500, 650, 2100, bedsideNone}, // cpu=50.0%, p.pkg=65.0W, g0.pw=210.0W, p.wall=NONE
		liveTS:   time.Now().UnixMilli(),
	}
	d.wg.Add(1)
	go d.serve()
	t.Cleanup(func() { d.Close() })
	return d
}

func (d *fakeBedsideDaemon) Close() {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.closed = true
	for c := range d.conns {
		_ = c.Close()
	}
	d.mu.Unlock()
	_ = d.ln.Close()
	d.wg.Wait()
	_ = os.Remove(d.sockPath)
}

func (d *fakeBedsideDaemon) serve() {
	defer d.wg.Done()
	for {
		conn, err := d.ln.Accept()
		if err != nil {
			return
		}
		d.mu.Lock()
		if d.closed {
			d.mu.Unlock()
			_ = conn.Close()
			return
		}
		d.conns[conn] = true
		d.mu.Unlock()
		d.wg.Add(1)
		go func(c net.Conn) {
			defer d.wg.Done()
			defer func() {
				d.mu.Lock()
				delete(d.conns, c)
				d.mu.Unlock()
				_ = c.Close()
			}()
			d.handleConn(c)
		}(conn)
	}
}

func encodeDirPayload(gen uint32, entries []bedsideDirEntry) []byte {
	b := make([]byte, 0, 6+len(entries)*16)
	b = binary.LittleEndian.AppendUint32(b, gen)
	b = binary.LittleEndian.AppendUint16(b, uint16(len(entries)))
	for _, e := range entries {
		b = binary.LittleEndian.AppendUint16(b, uint16(len(e.Name)))
		b = append(b, e.Name...)
		b = binary.LittleEndian.AppendUint32(b, e.Scale)
	}
	return b
}

func encodeLivePayload(tMS int64, vals []int32) []byte {
	b := make([]byte, 0, 10+len(vals)*4)
	b = binary.LittleEndian.AppendUint64(b, uint64(tMS))
	b = binary.LittleEndian.AppendUint16(b, uint16(len(vals)))
	for _, v := range vals {
		b = binary.LittleEndian.AppendUint32(b, uint32(v))
	}
	return b
}

func (d *fakeBedsideDaemon) handleConn(c net.Conn) {
	helloDone := false
	for {
		ty, payload, err := readBedsideFrame(c)
		if err != nil {
			return
		}
		if !helloDone {
			if ty != bedsideReqHello || len(payload) != 4 || binary.LittleEndian.Uint32(payload) != 4 {
				_ = writeBedsideFrame(c, bedsideRespErr, []byte("Version 4: bad hello"))
				return
			}
			helloDone = true
			var ans [5]byte
			binary.LittleEndian.PutUint32(ans[0:4], 4)
			ans[4] = 0
			if err := writeBedsideFrame(c, bedsideRespChallenge, ans[:]); err != nil {
				return
			}
			continue
		}
		d.mu.Lock()
		infoText := d.infoText
		dir := append([]bedsideDirEntry(nil), d.dir...)
		liveVals := append([]int32(nil), d.liveVals...)
		liveTS := d.liveTS
		procsAns := d.procsAns
		histAns := append([]byte(nil), d.histAns...)
		errAns := d.errAns
		d.mu.Unlock()

		switch ty {
		case bedsideReqInfo:
			if err := writeBedsideFrame(c, bedsideRespInfo, []byte(infoText)); err != nil {
				return
			}
		case bedsideReqSubscribe:
			if err := writeBedsideFrame(c, bedsideRespDirectory, encodeDirPayload(1, dir)); err != nil {
				return
			}
			if liveTS == 0 {
				liveTS = time.Now().UnixMilli()
			}
			if err := writeBedsideFrame(c, bedsideRespLive, encodeLivePayload(liveTS, liveVals)); err != nil {
				return
			}
			// Keep sending periodic samples until peer closes.
			tick := time.NewTicker(50 * time.Millisecond)
			defer tick.Stop()
			for range tick.C {
				d.mu.Lock()
				vals := append([]int32(nil), d.liveVals...)
				ts := time.Now().UnixMilli()
				d.mu.Unlock()
				if err := writeBedsideFrame(c, bedsideRespLive, encodeLivePayload(ts, vals)); err != nil {
					return
				}
			}
		case bedsideReqProcs:
			if errAns != "" {
				_ = writeBedsideFrame(c, bedsideRespErr, []byte(errAns))
				continue
			}
			// Verify valid request layout: u8 key, u16 n, u16 count, count*u32
			if len(payload) < 5 {
				_ = writeBedsideFrame(c, bedsideRespErr, []byte("Corrupt"))
				continue
			}
			count := int(binary.LittleEndian.Uint16(payload[3:5]))
			if count > bedsideMaxPIDs || len(payload) != 5+count*4 {
				_ = writeBedsideFrame(c, bedsideRespErr, []byte("Corrupt"))
				continue
			}
			if err := writeBedsideFrame(c, bedsideRespProcs, []byte(procsAns)); err != nil {
				return
			}
		case bedsideReqQuery:
			if errAns != "" {
				_ = writeBedsideFrame(c, bedsideRespErr, []byte(errAns))
				continue
			}
			if err := writeBedsideFrame(c, bedsideRespCompact, histAns); err != nil {
				return
			}
		default:
			_ = writeBedsideFrame(c, bedsideRespErr, []byte("UnknownRequest"))
		}
	}
}

func waitForBedsideSnapshot(t *testing.T, cl *BedsideClient, timeout time.Duration) BedsideLiveSnapshot {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if snap, ok := cl.LiveSnapshot(); ok && snap.Connected {
			return snap
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("timed out waiting for bedside live snapshot")
	return BedsideLiveSnapshot{}
}

func shortSockPath(t *testing.T, name string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "bs-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, name)
}

func TestBedsideClientLiveSubscribeAndSnapshot(t *testing.T) {
	sock := shortSockPath(t, "b.sock")
	_ = startFakeBedsideDaemon(t, sock)

	cl := newBedsideClient(sock)
	t.Cleanup(func() { _ = cl.Close() })

	snap := waitForBedsideSnapshot(t, cl, 2*time.Second)
	if !snap.HasCPU || !near(snap.CPUPct, 50.0) {
		t.Fatalf("cpu: %+v", snap)
	}
	if snap.Cores != 16 {
		t.Fatalf("cores: got %d want 16", snap.Cores)
	}
	if !snap.HasPkgW || !near(snap.PkgW, 65.0) {
		t.Fatalf("pkg_w: %+v", snap)
	}
	if !snap.HasGPUW || !near(snap.GPUW, 210.0) {
		t.Fatalf("gpu_w: %+v", snap)
	}
	// p.wall was NONE -> estimated (65 + 210 + 30) / 0.9 = 338.888...
	if !snap.HasWallW || math.Abs(snap.WallW-(65+210+30)/0.9) > 1e-4 {
		t.Fatalf("wall_w estimated: %+v", snap)
	}
	if !snap.HasPrice || !near(snap.PricePerKWh, 0.25) || snap.Currency != "$" {
		t.Fatalf("price/currency: %+v", snap)
	}
	if snap.Stale(snap.SampleTS.Add(5 * time.Second)) {
		t.Fatal("5s snapshot should not be stale")
	}
	if !snap.Stale(snap.SampleTS.Add(11 * time.Second)) {
		t.Fatal("11s snapshot should be stale")
	}
}

func TestBedsideClientQueryProcs25And26Cols(t *testing.T) {
	sock := shortSockPath(t, "p.sock")
	d := startFakeBedsideDaemon(t, sock)
	// Row 1: 26 columns including col 25 gpu_mem = 2147483648 (2 GiB), col 19 gpu% = 62.5
	// Row 2: 25 columns (older bedside without col 25)
	// Row 3: 26 columns with col 25 = "-" (no VRAM)
	d.mu.Lock()
	d.procsAns = "sort=cpu\nkeys=cpu,mem,disk,energy,time\nenergy=est\nprocs=3\nunreadable=0\nwindow=2.00\ninterval=2\npids=3\n\n" +
		"101\tmac\t120.5\t1048576\t100\t200\t-\t-\t12.500\tpython3\tpython3 train.py\t1\tR\t8\t45.20\t4096\t8192\t-\t-\t62.5\t-\t-\t1800000000000\t101\t101\t2147483648\n" +
		"102\tmac\t50.0\t524288\t-\t-\t-\t-\t3.100\tworker\tworker\t101\tS\t2\t10.00\t-\t-\t-\t-\t10.0\t500\t-\t1800000000000\t101\t101\n" +
		"103\tmac\t1.0\t1024\t-\t-\t-\t-\t-\tsh\tsh\t1\tS\t1\t0.10\t-\t-\t-\t-\t-\t-\t-\t1800000000000\t103\t-\t-\n"
	d.mu.Unlock()

	cl := newBedsideClient(sock)
	t.Cleanup(func() { _ = cl.Close() })
	waitForBedsideSnapshot(t, cl, 2*time.Second)

	// Pass > 256 pids including duplicates to verify dedupe & 256 cap.
	pids := make([]int, 0, 270)
	pids = append(pids, 101, 102, 103, 101)
	for i := 200; i < 470; i++ {
		pids = append(pids, i)
	}
	procs, err := cl.QueryProcs(context.Background(), pids)
	if err != nil {
		t.Fatalf("QueryProcs: %v", err)
	}
	if len(procs) != 3 {
		t.Fatalf("got %d procs, want 3: %+v", len(procs), procs)
	}
	if procs[0].PID != 101 || procs[0].GPUPct == nil || !near(*procs[0].GPUPct, 62.5) ||
		procs[0].GPUMemBytes == nil || *procs[0].GPUMemBytes != 2*GiB ||
		procs[0].ReadTotal == nil || *procs[0].ReadTotal != 4096 ||
		procs[0].WriteTotal == nil || *procs[0].WriteTotal != 8192 {
		t.Fatalf("proc[0] mismatch: %+v", procs[0])
	}
	if procs[1].PID != 102 || procs[1].GPUPct == nil || !near(*procs[1].GPUPct, 10.0) || procs[1].GPUMemBytes != nil {
		t.Fatalf("proc[1] (25-col) mismatch: %+v", procs[1])
	}
	if procs[2].PID != 103 || procs[2].GPUPct != nil || procs[2].GPUMemBytes != nil {
		t.Fatalf("proc[2] ('-' gpu_mem) mismatch: %+v", procs[2])
	}
}

func TestBedsideClientQueryHistoryCompact(t *testing.T) {
	// Byte-for-byte test vector from bedside crates/bedside-proto/src/lib.rs
	// (history_frames_are_byte_for_byte_stable: start=1000, step=10, nb=8, tier="1m",
	// series=["cpu"(scale 10), "mem.used"(scale 1), "x"(scale 1)]).
	const vecHex = "5700000043e8030000000000000a000000080000000200316d030003006370750a0000000f00000001034e54340301b0ffffff0f00000208006d656d2e75736564010000000600000000010e000007010078010000000100000008"
	frameBytes, err := hex.DecodeString(vecHex)
	if err != nil {
		t.Fatal(err)
	}
	if frameBytes[4] != bedsideRespCompact {
		t.Fatalf("vector type: %q", frameBytes[4])
	}
	payload := frameBytes[5:]

	sock := shortSockPath(t, "h.sock")
	d := startFakeBedsideDaemon(t, sock)
	d.mu.Lock()
	d.histAns = payload
	d.mu.Unlock()

	cl := newBedsideClient(sock)
	t.Cleanup(func() { _ = cl.Close() })
	waitForBedsideSnapshot(t, cl, 2*time.Second)

	hist, err := cl.QueryHistory(context.Background(), 1000, 1080, 10, []string{"cpu", "mem.used", "x"})
	if err != nil {
		t.Fatalf("QueryHistory: %v", err)
	}
	if hist.Start != 1000 || hist.Step != 10 || hist.NB != 8 || hist.Tier != "1m" || len(hist.Series) != 3 {
		t.Fatalf("history header mismatch: %+v", hist)
	}
	cpu := hist.Series[0]
	if cpu.Name != "cpu" || cpu.Scale != 10 || len(cpu.Buckets) != 8 {
		t.Fatalf("cpu series: %+v", cpu)
	}
	if cpu.Buckets[0].Valid || !cpu.Buckets[1].Valid || cpu.Buckets[1].N != 3 ||
		!near(cpu.Buckets[1].Min, -0.3) || !near(cpu.Buckets[1].Avg, 3.9) || !near(cpu.Buckets[1].Max, 6.5) {
		t.Fatalf("cpu bucket[1] mismatch: %+v", cpu.Buckets[1])
	}
	if !cpu.Buckets[5].Valid || cpu.Buckets[5].N != 1 {
		t.Fatalf("cpu bucket[5] mismatch: %+v", cpu.Buckets[5])
	}
	mem := hist.Series[1]
	if !mem.Buckets[0].Valid || mem.Buckets[0].N != 1 || !near(mem.Buckets[0].Avg, 7.0) || mem.Buckets[1].Valid {
		t.Fatalf("mem.used buckets mismatch: %+v", mem.Buckets)
	}
	x := hist.Series[2]
	for i, b := range x.Buckets {
		if b.Valid {
			t.Fatalf("x bucket[%d] should be empty: %+v", i, b)
		}
	}

	// Verify server error frame handling.
	d.mu.Lock()
	d.errAns = "BadRange"
	d.mu.Unlock()
	if _, err := cl.QueryHistory(context.Background(), 1000, 1080, 10, []string{"cpu"}); err == nil {
		t.Fatal("expected error on E BadRange")
	}
}

func TestBedsideClientMissingSocketNoOpAndReconnect(t *testing.T) {
	sock := shortSockPath(t, "a.sock")
	cl := newBedsideClientWithConfig(sock, dialBedsideLocal, 30*time.Millisecond, 60*time.Millisecond)
	t.Cleanup(func() { _ = cl.Close() })

	// Absent socket -> LiveSnapshot returns false cleanly, no hang.
	if _, ok := cl.LiveSnapshot(); ok {
		t.Fatal("expected no snapshot when socket is absent")
	}
	if _, err := cl.QueryProcs(context.Background(), []int{123}); err == nil {
		t.Fatal("expected error querying absent socket")
	}

	// Start fake daemon at the socket path -> background subscriber connects automatically.
	d := startFakeBedsideDaemon(t, sock)
	snap := waitForBedsideSnapshot(t, cl, 3*time.Second)
	if !snap.HasPkgW || !near(snap.PkgW, 65.0) {
		t.Fatalf("unexpected snap after connect: %+v", snap)
	}

	// Restart daemon with updated package power -> client reconnects and picks up new value.
	d.Close()
	d2 := startFakeBedsideDaemon(t, sock)
	d2.mu.Lock()
	d2.liveVals = []int32{800, 1200, 500, 2000} // cpu=80%, pkg=120W, gpu=50W, wall=200W
	d2.mu.Unlock()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if s, ok := cl.LiveSnapshot(); ok && near(s.PkgW, 120.0) && near(s.WallW, 200.0) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	s, _ := cl.LiveSnapshot()
	t.Fatalf("did not observe updated snapshot after reconnect: %+v", s)
}

func TestBedsideClientFallbackGPUPowerSeries(t *testing.T) {
	// Daemon without gpu_series.* in INFO: client falls back to scanning directory for gN.pw / aN.pw / p.gpu.
	info := parseBedsideInfo([]byte("os=macos\ncores=10\n"))
	dir := []bedsideDirEntry{
		{Name: "cpu", Scale: 10},
		{Name: "p.cpu", Scale: 10},
		{Name: "p.gpu", Scale: 10},
		{Name: "p.sys", Scale: 10},
	}
	idx := map[string]int{"cpu": 0, "p.cpu": 1, "p.gpu": 2, "p.sys": 3}
	snap := buildBedsideSnapshot(info, dir, idx, time.Now().UnixMilli(), []int32{250, 145, 85, 310})
	if !snap.HasPkgW || !near(snap.PkgW, 14.5) || !snap.HasGPUW || !near(snap.GPUW, 8.5) || !snap.HasWallW || !near(snap.WallW, 31.0) {
		t.Fatalf("fallback snapshot mismatch: %+v", snap)
	}
	if fmt.Sprintf("%.1f", snap.CPUPct) != "25.0" {
		t.Fatalf("cpu: %v", snap.CPUPct)
	}
}

func TestCLIJobsOverlayViaProtocol4(t *testing.T) {
	const vecHex = "5700000043e8030000000000000a000000080000000200316d030003006370750a0000000f00000001034e54340301b0ffffff0f00000208006d656d2e75736564010000000600000000010e000007010078010000000100000008"
	frameBytes, err := hex.DecodeString(vecHex)
	if err != nil {
		t.Fatal(err)
	}
	sock := shortSockPath(t, "ov.sock")
	d := startFakeBedsideDaemon(t, sock)
	d.mu.Lock()
	d.histAns = frameBytes[5:]
	d.mu.Unlock()
	t.Setenv("BEDSIDE_SOCKET", sock)
	t.Setenv("AGENT_COORD_AS", "tester")

	now := float64(time.Now().Unix())
	oldJobs, oldHist := readJobsFn, readHistoryFn
	readJobsFn = func(float64, string) []map[string]any {
		return []map[string]any{reportRecord("train", map[string]any{"id": "L77", "t": now, "r": 80.0})}
	}
	readHistoryFn = func(float64, string) []map[string]any { return nil }
	t.Cleanup(func() { readJobsFn, readHistoryFn = oldJobs, oldHist })

	o, _ := captureOutput(t)
	if code := run([]string{"jobs", "--overlay", "L77"}); code != 0 {
		t.Fatalf("jobs --overlay exit %d", code)
	}
	if !strings.Contains(o.String(), "job L77") || !strings.Contains(o.String(), "cpu") || !strings.Contains(o.String(), "tier 1m") {
		t.Fatalf("overlay output unexpected:\n%s", o.String())
	}
}

func TestBedsideSubscribeCloseRace(t *testing.T) {
	dialStarted := make(chan struct{}, 1)
	var closed atomic.Bool

	client := newBedsideClientWithConfig("sock", func(ctx context.Context, addr string) (bedsideConn, error) {
		select {
		case dialStarted <- struct{}{}:
		default:
		}
		<-ctx.Done()
		c1, c2 := net.Pipe()
		_ = c2.Close()
		return &closeTrackConn{Conn: c1, closed: &closed}, nil
	}, time.Millisecond, 5*time.Millisecond)

	<-dialStarted
	closeDone := make(chan error, 1)
	go func() {
		closeDone <- client.Close()
	}()

	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close returned %v", err)
		}
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("Close timed out waiting for subscribeOnce")
	}
	if !closed.Load() {
		t.Fatal("dialed connection was not closed after Close cancelled context")
	}
}

type closeTrackConn struct {
	net.Conn
	closed *atomic.Bool
}

func (c *closeTrackConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}
