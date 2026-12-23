package main

// Pure-stdlib client for bedside daemon Protocol 4 (docs/PROTOCOL.md).
//
// Connects to the local bedside Unix socket (Linux/macOS) or named pipe
// (Windows) with zero external dependencies, subscribes to 1 Hz live samples
// (D + L frames) in a background goroutine, and provides on-demand per-PID
// process queries (p -> P) and history queries (c -> C) over a lightweight
// dedicated request connection.
//
// When bedside is absent or stopped, the client backs off silently without
// slowing down or logging noise in agent-coord.

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	bedsideProtoVersion = uint32(4)
	bedsideMaxRequest   = uint32(1 << 20)  // 1 MiB
	bedsideMaxResponse  = uint32(16 << 20) // 16 MiB
	bedsideMaxBuckets   = uint32(200_000)
	bedsideMaxPIDs      = 256
	bedsideNone         = int32(math.MinInt32)
	bedsideStaleAfter   = 10 * time.Second
)

const (
	bedsideReqHello     byte = 'a'
	bedsideReqInfo      byte = 'i'
	bedsideReqSubscribe byte = 's'
	bedsideReqQuery     byte = 'c'
	bedsideReqProcs     byte = 'p'

	bedsideRespChallenge byte = 'A'
	bedsideRespInfo      byte = 'I'
	bedsideRespDirectory byte = 'D'
	bedsideRespLive      byte = 'L'
	bedsideRespCompact   byte = 'C'
	bedsideRespProcs     byte = 'P'
	bedsideRespEvents    byte = 'H'
	bedsideRespErr       byte = 'E'
)

type bedsideConn interface {
	io.ReadWriteCloser
	SetDeadline(t time.Time) error
}

// BedsideSource abstracts bedside live telemetry, per-PID process queries, and
// historical series queries so tests can inject fakes or use the real daemon.
type BedsideSource interface {
	LiveSnapshot() (BedsideLiveSnapshot, bool)
	QueryProcs(ctx context.Context, pids []int) ([]BedsideProc, error)
	QueryHistory(ctx context.Context, start, end int64, step uint32, metrics []string) (*BedsideHistory, error)
	Close() error
}

// BedsideInfo holds the host description parsed from a bedside `I` frame.
type BedsideInfo struct {
	Host           string
	OS             string
	Cores          int
	PricePerKWh    float64
	HasPrice       bool
	Currency       string
	BaselineWatts  float64
	PSUEfficiency  float64
	GPUPowerSeries []string
	ServesProcs    bool
	Interval       float64
	Raw            map[string]string
}

// BedsideLiveSnapshot is the latest live power/CPU telemetry from bedside.
type BedsideLiveSnapshot struct {
	SampleTS    time.Time
	SampleMS    int64
	Connected   bool
	CPUPct      float64
	HasCPU      bool
	Cores       int
	PkgW        float64
	HasPkgW     bool
	GPUW        float64
	HasGPUW     bool
	WallW       float64
	HasWallW    bool
	PricePerKWh float64
	HasPrice    bool
	Currency    string
}

// Stale reports whether the snapshot is missing or older than 10 s relative to now.
func (s BedsideLiveSnapshot) Stale(now time.Time) bool {
	if !s.Connected || s.SampleTS.IsZero() {
		return true
	}
	return now.Sub(s.SampleTS) > bedsideStaleAfter
}

// BedsideProc is one process row decoded from a bedside `P` answer.
type BedsideProc struct {
	PID         int
	User        string
	CPUPct      *float64
	MemBytes    *int64
	ReadRate    *float64
	WriteRate   *float64
	Watts       *float64
	Name        string
	ReadTotal   *int64
	WriteTotal  *int64
	GPUPct      *float64
	Energy12hJ  *float64
	GPUMemBytes *int64 // optional col 25 (gpu_mem bytes)
}

// BedsideHistoryBucket is one decoded bucket in real units from a `C` frame.
type BedsideHistoryBucket struct {
	Valid bool    `json:"valid"`
	N     int32   `json:"n,omitempty"`
	Min   float64 `json:"min,omitempty"`
	Avg   float64 `json:"avg,omitempty"`
	Max   float64 `json:"max,omitempty"`
}

// BedsideHistorySeries is one series in a decoded `C` history response.
type BedsideHistorySeries struct {
	Name    string                 `json:"name"`
	Scale   uint32                 `json:"scale"`
	Buckets []BedsideHistoryBucket `json:"buckets"`
}

// BedsideHistory is a decoded `C` response to a history query (`c`).
type BedsideHistory struct {
	Start  int64                  `json:"start"`
	Step   uint32                 `json:"step"`
	NB     uint32                 `json:"nb"`
	Tier   string                 `json:"tier"`
	Series []BedsideHistorySeries `json:"series"`
}

type bedsideDirEntry struct {
	Name  string
	Scale uint32
}

// BedsideClient maintains a background Protocol 4 live subscription to bedside
// and a separate persistent request connection for `p` and `c` RPCs.
type BedsideClient struct {
	addr string
	dial func(ctx context.Context, addr string) (bedsideConn, error)

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	snapMu sync.RWMutex
	snap   BedsideLiveSnapshot
	info   BedsideInfo

	reqMu   sync.Mutex
	reqConn bedsideConn

	subMu   sync.Mutex
	subConn bedsideConn

	// Backoff bounds (tests may lower them).
	backoffMin time.Duration
	backoffMax time.Duration
}

// newBedsideClient creates and starts a background Protocol 4 client.
// Passing an empty addr uses the platform default local socket/pipe.
func newBedsideClient(addr string) *BedsideClient {
	return newBedsideClientWithConfig(addr, dialBedsideLocal, 2*time.Second, 30*time.Second)
}

func newBedsideClientWithConfig(addr string, dial func(ctx context.Context, addr string) (bedsideConn, error), backoffMin, backoffMax time.Duration) *BedsideClient {
	if dial == nil {
		dial = dialBedsideLocal
	}
	if backoffMin <= 0 {
		backoffMin = 2 * time.Second
	}
	if backoffMax < backoffMin {
		backoffMax = backoffMin
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := &BedsideClient{
		addr:       addr,
		dial:       dial,
		ctx:        ctx,
		cancel:     cancel,
		done:       make(chan struct{}),
		backoffMin: backoffMin,
		backoffMax: backoffMax,
	}
	go func() {
		defer func() { _ = recover() }()
		c.runLive()
	}()
	return c
}

// LiveSnapshot returns the most recent bedside live telemetry snapshot.
// The second return value is false when not connected or no sample has arrived.
func (c *BedsideClient) LiveSnapshot() (BedsideLiveSnapshot, bool) {
	c.snapMu.RLock()
	s := c.snap
	c.snapMu.RUnlock()
	if !s.Connected || s.SampleTS.IsZero() {
		return BedsideLiveSnapshot{}, false
	}
	return s, true
}

// Info returns the most recent parsed BedsideInfo.
func (c *BedsideClient) Info() (BedsideInfo, bool) {
	c.snapMu.RLock()
	info := c.info
	ok := c.snap.Connected || len(info.Raw) > 0
	c.snapMu.RUnlock()
	return info, ok
}

// Close stops the background subscription and closes any open connections.
func (c *BedsideClient) Close() error {
	c.cancel()
	c.subMu.Lock()
	if c.subConn != nil {
		_ = c.subConn.Close()
	}
	c.subMu.Unlock()

	c.reqMu.Lock()
	if c.reqConn != nil {
		_ = c.reqConn.Close()
		c.reqConn = nil
	}
	c.reqMu.Unlock()

	select {
	case <-c.done:
	case <-time.After(2 * time.Second):
	}
	return nil
}

func (c *BedsideClient) runLive() {
	defer close(c.done)
	backoff := c.backoffMin
	if backoff <= 0 {
		backoff = 2 * time.Second
	}
	maxBackoff := c.backoffMax
	if maxBackoff < backoff {
		maxBackoff = 30 * time.Second
	}
	for {
		if c.ctx.Err() != nil {
			return
		}
		hadSample := c.subscribeOnce()
		c.snapMu.Lock()
		c.snap.Connected = false
		c.snapMu.Unlock()
		if hadSample {
			backoff = c.backoffMin
		}
		if c.ctx.Err() != nil {
			return
		}
		t := time.NewTimer(backoff)
		select {
		case <-c.ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

func (c *BedsideClient) subscribeOnce() bool {
	dialCtx, cancel := context.WithTimeout(c.ctx, 3*time.Second)
	conn, err := c.dial(dialCtx, c.addr)
	cancel()
	if err != nil {
		return false
	}
	c.subMu.Lock()
	c.subConn = conn
	c.subMu.Unlock()
	defer func() {
		_ = conn.Close()
		c.subMu.Lock()
		if c.subConn == conn {
			c.subConn = nil
		}
		c.subMu.Unlock()
	}()

	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if err := bedsideHandshake(conn); err != nil {
		return false
	}
	if err := writeBedsideFrame(conn, bedsideReqInfo, nil); err != nil {
		return false
	}
	ty, payload, err := readBedsideFrame(conn)
	if err != nil || ty != bedsideRespInfo {
		return false
	}
	info := parseBedsideInfo(payload)
	c.snapMu.Lock()
	c.info = info
	c.snapMu.Unlock()

	if err := writeBedsideFrame(conn, bedsideReqSubscribe, nil); err != nil {
		return false
	}

	var dir []bedsideDirEntry
	dirIdx := map[string]int{}
	hadSample := false
	for {
		if c.ctx.Err() != nil {
			return hadSample
		}
		// Live samples arrive every 1-2s; give generous read deadline to detect dead peers.
		_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
		ty, payload, err := readBedsideFrame(conn)
		if err != nil {
			return hadSample
		}
		switch ty {
		case bedsideRespDirectory:
			entries, _, err := decodeBedsideDirectory(payload)
			if err != nil {
				return hadSample
			}
			dir = entries
			dirIdx = make(map[string]int, len(dir))
			for i, e := range dir {
				dirIdx[e.Name] = i
			}
		case bedsideRespLive:
			tMS, vals, err := decodeBedsideLive(payload)
			if err != nil {
				return hadSample
			}
			snap := buildBedsideSnapshot(info, dir, dirIdx, tMS, vals)
			c.snapMu.Lock()
			c.snap = snap
			c.snapMu.Unlock()
			hadSample = true
		case bedsideRespEvents:
			// Ignore unexpected event frames cleanly.
		case bedsideRespErr:
			return hadSample
		default:
			// Ignore unknown frames within version 4.
		}
	}
}

func (c *BedsideClient) request(ctx context.Context, reqType byte, reqPayload []byte) (byte, []byte, error) {
	c.reqMu.Lock()
	defer c.reqMu.Unlock()

	// Try existing connection once, then reconnect lazily on I/O failure.
	for attempt := 0; attempt < 2; attempt++ {
		if err := ctx.Err(); err != nil {
			return 0, nil, err
		}
		if c.reqConn == nil {
			conn, err := c.dial(ctx, c.addr)
			if err != nil {
				return 0, nil, err
			}
			deadline := time.Now().Add(3 * time.Second)
			if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
				deadline = d
			}
			_ = conn.SetDeadline(deadline)
			if err := bedsideHandshake(conn); err != nil {
				_ = conn.Close()
				return 0, nil, err
			}
			c.reqConn = conn
		}
		deadline := time.Now().Add(5 * time.Second)
		if d, ok := ctx.Deadline(); ok {
			deadline = d
		}
		_ = c.reqConn.SetDeadline(deadline)
		if err := writeBedsideFrame(c.reqConn, reqType, reqPayload); err != nil {
			_ = c.reqConn.Close()
			c.reqConn = nil
			continue
		}
		ty, payload, err := readBedsideFrame(c.reqConn)
		if err != nil {
			_ = c.reqConn.Close()
			c.reqConn = nil
			continue
		}
		if ty == bedsideRespErr {
			return ty, payload, fmt.Errorf("bedside error: %s", strings.TrimSpace(string(payload)))
		}
		return ty, payload, nil
	}
	return 0, nil, errors.New("bedside request failed after reconnect")
}

// QueryProcs sends a Protocol 4 `p` by-PID request (capped at 256 PIDs) and
// returns the parsed process rows.
func (c *BedsideClient) QueryProcs(ctx context.Context, pids []int) ([]BedsideProc, error) {
	filtered := make([]uint32, 0, min(len(pids), bedsideMaxPIDs))
	seen := make(map[int]bool, len(pids))
	for _, pid := range pids {
		if pid <= 0 || seen[pid] {
			continue
		}
		seen[pid] = true
		filtered = append(filtered, uint32(pid))
		if len(filtered) >= bedsideMaxPIDs {
			break
		}
	}
	if len(filtered) == 0 {
		return nil, nil
	}
	payload := encodeBedsideProcsReq(0, uint16(len(filtered)), filtered)
	ty, resp, err := c.request(ctx, bedsideReqProcs, payload)
	if err != nil {
		return nil, err
	}
	if ty != bedsideRespProcs {
		return nil, fmt.Errorf("bedside procs: unexpected frame %q", ty)
	}
	return parseBedsideProcs(resp)
}

// QueryHistory sends a Protocol 4 `c` history query for [start, end) at bucket
// width step (seconds) for the given series names, and decodes the `C` answer.
func (c *BedsideClient) QueryHistory(ctx context.Context, start, end int64, step uint32, metrics []string) (*BedsideHistory, error) {
	if end <= start {
		return nil, fmt.Errorf("bedside history: invalid range [%d, %d)", start, end)
	}
	if step == 0 {
		step = 1
	}
	payload := encodeBedsideQueryReq(start, end, step, metrics)
	ty, resp, err := c.request(ctx, bedsideReqQuery, payload)
	if err != nil {
		return nil, err
	}
	if ty != bedsideRespCompact {
		return nil, fmt.Errorf("bedside history: unexpected frame %q", ty)
	}
	return decodeBedsideHistory(resp)
}

// QueryBedsideHistoryOnce opens a short-lived local Protocol 4 connection to
// fetch host metrics for a completed job window [start, end).
func QueryBedsideHistoryOnce(ctx context.Context, socketPath string, start, end int64, step uint32, metrics []string) (*BedsideHistory, error) {
	conn, err := dialBedsideLocal(ctx, socketPath)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	deadline := time.Now().Add(5 * time.Second)
	if d, ok := ctx.Deadline(); ok {
		deadline = d
	}
	_ = conn.SetDeadline(deadline)
	if err := bedsideHandshake(conn); err != nil {
		return nil, err
	}
	if step == 0 {
		step = 1
	}
	if err := writeBedsideFrame(conn, bedsideReqQuery, encodeBedsideQueryReq(start, end, step, metrics)); err != nil {
		return nil, err
	}
	ty, resp, err := readBedsideFrame(conn)
	if err != nil {
		return nil, err
	}
	if ty == bedsideRespErr {
		return nil, fmt.Errorf("bedside error: %s", strings.TrimSpace(string(resp)))
	}
	if ty != bedsideRespCompact {
		return nil, fmt.Errorf("bedside history: unexpected frame %q", ty)
	}
	return decodeBedsideHistory(resp)
}

// ---------------------------------------------------------------- wire codecs

func writeBedsideFrame(w io.Writer, ty byte, payload []byte) error {
	frameLen := uint32(1 + len(payload))
	if frameLen > bedsideMaxRequest {
		return fmt.Errorf("bedside request frame too large: %d", frameLen)
	}
	buf := make([]byte, 5+len(payload))
	binary.LittleEndian.PutUint32(buf[0:4], frameLen)
	buf[4] = ty
	copy(buf[5:], payload)
	_, err := w.Write(buf)
	return err
}

func readBedsideFrame(r io.Reader) (byte, []byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	frameLen := binary.LittleEndian.Uint32(hdr[:])
	if frameLen == 0 || frameLen > bedsideMaxResponse {
		return 0, nil, fmt.Errorf("bedside invalid frame length: %d", frameLen)
	}
	buf := make([]byte, frameLen)
	if _, err := io.ReadFull(r, buf); err != nil {
		return 0, nil, err
	}
	return buf[0], buf[1:], nil
}

func bedsideHandshake(conn bedsideConn) error {
	var ver [4]byte
	binary.LittleEndian.PutUint32(ver[:], bedsideProtoVersion)
	if err := writeBedsideFrame(conn, bedsideReqHello, ver[:]); err != nil {
		return err
	}
	ty, payload, err := readBedsideFrame(conn)
	if err != nil {
		return err
	}
	if ty == bedsideRespErr {
		return fmt.Errorf("bedside hello rejected: %s", strings.TrimSpace(string(payload)))
	}
	if ty != bedsideRespChallenge {
		return fmt.Errorf("bedside hello: unexpected frame %q", ty)
	}
	if len(payload) < 5 {
		if len(payload) >= 1 && payload[0] < 4 {
			return fmt.Errorf("bedside daemon speaks protocol 3; upgrade bedside to 0.4+")
		}
		return errors.New("bedside hello: truncated challenge")
	}
	srvVer := binary.LittleEndian.Uint32(payload[0:4])
	if srvVer != bedsideProtoVersion {
		return fmt.Errorf("bedside protocol mismatch: daemon=%d client=%d", srvVer, bedsideProtoVersion)
	}
	mode := payload[4]
	if mode != 0 {
		return fmt.Errorf("bedside local socket requested auth mode %d", mode)
	}
	return nil
}

func parseBedsideInfo(payload []byte) BedsideInfo {
	info := BedsideInfo{
		Currency:      "$",
		BaselineWatts: 30.0,
		PSUEfficiency: 0.9,
		Interval:      1.0,
		Raw:           map[string]string{},
	}
	seenGPUPower := map[string]bool{}
	for _, line := range strings.Split(string(payload), "\n") {
		line = strings.TrimSuffix(line, "\r")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		info.Raw[k] = v
		switch k {
		case "host":
			info.Host = v
		case "os":
			info.OS = v
		case "cores":
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
				info.Cores = n
			}
		case "price_per_kwh":
			if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f >= 0 {
				info.PricePerKWh = f
				info.HasPrice = true
			}
		case "currency":
			if strings.TrimSpace(v) != "" {
				info.Currency = strings.TrimSpace(v)
			}
		case "baseline_watts":
			if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f >= 0 {
				info.BaselineWatts = f
			}
		case "psu_efficiency":
			if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f > 0 && f <= 1 {
				info.PSUEfficiency = f
			}
		case "procs":
			if strings.TrimSpace(v) != "" {
				info.ServesProcs = true
			}
		case "interval":
			if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f > 0 {
				info.Interval = f
			}
		default:
			if strings.HasPrefix(k, "gpu_series.") {
				// vendor,usage,mem,memt,power,temp
				parts := strings.Split(v, ",")
				if len(parts) >= 5 {
					pw := strings.TrimSpace(parts[4])
					if pw != "" && !seenGPUPower[pw] {
						seenGPUPower[pw] = true
						info.GPUPowerSeries = append(info.GPUPowerSeries, pw)
					}
				}
			}
		}
	}
	return info
}

func decodeBedsideDirectory(payload []byte) ([]bedsideDirEntry, uint32, error) {
	if len(payload) < 6 {
		return nil, 0, errors.New("bedside directory: truncated header")
	}
	gen := binary.LittleEndian.Uint32(payload[0:4])
	n := int(binary.LittleEndian.Uint16(payload[4:6]))
	pos := 6
	entries := make([]bedsideDirEntry, 0, n)
	for i := 0; i < n; i++ {
		if pos+2 > len(payload) {
			return nil, 0, errors.New("bedside directory: truncated name length")
		}
		nameLen := int(binary.LittleEndian.Uint16(payload[pos : pos+2]))
		pos += 2
		if pos+nameLen+4 > len(payload) {
			return nil, 0, errors.New("bedside directory: truncated entry")
		}
		name := string(payload[pos : pos+nameLen])
		pos += nameLen
		scale := binary.LittleEndian.Uint32(payload[pos : pos+4])
		pos += 4
		if scale == 0 {
			scale = 1
		}
		entries = append(entries, bedsideDirEntry{Name: name, Scale: scale})
	}
	return entries, gen, nil
}

func decodeBedsideLive(payload []byte) (int64, []int32, error) {
	if len(payload) < 10 {
		return 0, nil, errors.New("bedside live: truncated header")
	}
	tMS := int64(binary.LittleEndian.Uint64(payload[0:8]))
	n := int(binary.LittleEndian.Uint16(payload[8:10]))
	if 10+n*4 != len(payload) {
		return 0, nil, fmt.Errorf("bedside live: payload length mismatch (%d vs %d)", len(payload), 10+n*4)
	}
	vals := make([]int32, n)
	pos := 10
	for i := 0; i < n; i++ {
		vals[i] = int32(binary.LittleEndian.Uint32(payload[pos : pos+4]))
		pos += 4
	}
	return tMS, vals, nil
}

func isBedsideGPUPowerSeries(name string) bool {
	if name == "p.gpu" || name == "p.apu.gfx" {
		return true
	}
	if len(name) >= 5 && strings.HasSuffix(name, ".pw") {
		switch name[0] {
		case 'g', 'a', 'i':
			digits := name[1 : len(name)-3]
			if len(digits) > 0 {
				for i := 0; i < len(digits); i++ {
					if digits[i] < '0' || digits[i] > '9' {
						return false
					}
				}
				return true
			}
		}
	}
	return false
}

func buildBedsideSnapshot(info BedsideInfo, dir []bedsideDirEntry, dirIdx map[string]int, tMS int64, vals []int32) BedsideLiveSnapshot {
	ts := time.Now()
	if tMS > 0 {
		ts = time.UnixMilli(tMS)
	}
	snap := BedsideLiveSnapshot{
		SampleTS:    ts,
		SampleMS:    tMS,
		Connected:   true,
		Cores:       info.Cores,
		PricePerKWh: info.PricePerKWh,
		HasPrice:    info.HasPrice,
		Currency:    info.Currency,
	}
	get := func(name string) (float64, bool) {
		idx, ok := dirIdx[name]
		if !ok || idx < 0 || idx >= len(vals) || idx >= len(dir) {
			return 0, false
		}
		v := vals[idx]
		if v == bedsideNone {
			return 0, false
		}
		scale := dir[idx].Scale
		if scale == 0 {
			scale = 1
		}
		return float64(v) / float64(scale), true
	}
	if v, ok := get("cpu"); ok {
		snap.CPUPct = v
		snap.HasCPU = true
	}
	for _, name := range []string{"p.pkg", "p.cpu", "p.apu", "p.module"} {
		if v, ok := get(name); ok {
			snap.PkgW = v
			snap.HasPkgW = true
			break
		}
	}
	// Sum GPU power series: prefer explicit gpu_series.<p> names from INFO,
	// falling back to scanning directory for gN.pw / aN.pw / iN.pw / p.gpu.
	gpuNames := info.GPUPowerSeries
	if len(gpuNames) == 0 {
		for _, e := range dir {
			if isBedsideGPUPowerSeries(e.Name) {
				gpuNames = append(gpuNames, e.Name)
			}
		}
	}
	seenGPU := map[string]bool{}
	for _, name := range gpuNames {
		if seenGPU[name] {
			continue
		}
		seenGPU[name] = true
		if v, ok := get(name); ok {
			snap.GPUW += v
			snap.HasGPUW = true
		}
	}
	if v, ok := get("p.wall"); ok {
		snap.WallW = v
		snap.HasWallW = true
	} else if v, ok := get("p.sys"); ok {
		snap.WallW = v
		snap.HasWallW = true
	} else if snap.HasPkgW || snap.HasGPUW {
		parts := snap.PkgW + snap.GPUW
		if v, ok := get("p.ane"); ok {
			parts += v
		}
		if v, ok := get("p.dram"); ok {
			parts += v
		}
		eff := info.PSUEfficiency
		if eff <= 0 {
			eff = 0.9
		}
		snap.WallW = (parts + info.BaselineWatts) / eff
		snap.HasWallW = true
	}
	return snap
}

func encodeBedsideProcsReq(sortKey byte, maxRows uint16, pids []uint32) []byte {
	buf := make([]byte, 5+len(pids)*4)
	buf[0] = sortKey
	binary.LittleEndian.PutUint16(buf[1:3], maxRows)
	binary.LittleEndian.PutUint16(buf[3:5], uint16(len(pids)))
	pos := 5
	for _, pid := range pids {
		binary.LittleEndian.PutUint32(buf[pos:pos+4], pid)
		pos += 4
	}
	return buf
}

func parseBedsideProcs(payload []byte) ([]BedsideProc, error) {
	lines := strings.Split(string(payload), "\n")
	i := 0
	for i < len(lines) {
		line := strings.TrimSuffix(lines[i], "\r")
		i++
		if line == "" {
			break
		}
	}
	parseOptFloat := func(s string) *float64 {
		s = strings.TrimSpace(s)
		if s == "" || s == "-" {
			return nil
		}
		v, err := strconv.ParseFloat(s, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return nil
		}
		return &v
	}
	parseOptInt64 := func(s string) *int64 {
		s = strings.TrimSpace(s)
		if s == "" || s == "-" {
			return nil
		}
		if v, err := strconv.ParseInt(s, 10, 64); err == nil && v >= 0 {
			return &v
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f >= 0 && f < 9e18 {
			v := int64(f)
			return &v
		}
		return nil
	}
	var out []BedsideProc
	for ; i < len(lines); i++ {
		line := strings.TrimSuffix(lines[i], "\r")
		if line == "" {
			continue
		}
		cols := strings.Split(line, "\t")
		if len(cols) < 25 {
			continue
		}
		pid, err := strconv.Atoi(strings.TrimSpace(cols[0]))
		if err != nil || pid <= 0 {
			continue
		}
		p := BedsideProc{
			PID:        pid,
			CPUPct:     parseOptFloat(cols[2]),
			MemBytes:   parseOptInt64(cols[3]),
			ReadRate:   parseOptFloat(cols[4]),
			WriteRate:  parseOptFloat(cols[5]),
			Watts:      parseOptFloat(cols[8]),
			ReadTotal:  parseOptInt64(cols[15]),
			WriteTotal: parseOptInt64(cols[16]),
			GPUPct:     parseOptFloat(cols[19]),
			Energy12hJ: parseOptFloat(cols[20]),
		}
		if cols[1] != "-" {
			p.User = cols[1]
		}
		if cols[9] != "-" {
			p.Name = cols[9]
		}
		if len(cols) >= 26 {
			p.GPUMemBytes = parseOptInt64(cols[25])
		}
		out = append(out, p)
	}
	return out, nil
}

func encodeBedsideQueryReq(start, end int64, step uint32, metrics []string) []byte {
	size := 8 + 8 + 4 + 2
	for _, m := range metrics {
		size += 2 + len(m)
	}
	buf := make([]byte, 0, size)
	buf = binary.LittleEndian.AppendUint64(buf, uint64(start))
	buf = binary.LittleEndian.AppendUint64(buf, uint64(end))
	buf = binary.LittleEndian.AppendUint32(buf, step)
	buf = binary.LittleEndian.AppendUint16(buf, uint16(len(metrics)))
	for _, m := range metrics {
		if len(m) > 65535 {
			m = m[:65535]
		}
		buf = binary.LittleEndian.AppendUint16(buf, uint16(len(m)))
		buf = append(buf, m...)
	}
	return buf
}

type byteReader struct {
	b   []byte
	pos int
}

func (r *byteReader) rest() int { return len(r.b) - r.pos }

func (r *byteReader) take(n int) ([]byte, error) {
	if n < 0 || r.pos+n > len(r.b) {
		return nil, io.ErrUnexpectedEOF
	}
	s := r.b[r.pos : r.pos+n]
	r.pos += n
	return s, nil
}

func (r *byteReader) u16le() (uint16, error) {
	s, err := r.take(2)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint16(s), nil
}

func (r *byteReader) u32le() (uint32, error) {
	s, err := r.take(4)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(s), nil
}

func (r *byteReader) i64le() (int64, error) {
	s, err := r.take(8)
	if err != nil {
		return 0, err
	}
	return int64(binary.LittleEndian.Uint64(s)), nil
}

func (r *byteReader) str16() (string, error) {
	n, err := r.u16le()
	if err != nil {
		return "", err
	}
	s, err := r.take(int(n))
	if err != nil {
		return "", err
	}
	return string(s), nil
}

func (r *byteReader) varint() (uint64, error) {
	var out uint64
	var shift uint
	for i := 0; i < 10; i++ {
		if r.pos >= len(r.b) {
			return 0, io.ErrUnexpectedEOF
		}
		b := r.b[r.pos]
		r.pos++
		if i == 9 && b > 1 {
			return 0, errors.New("varint overflow")
		}
		out |= uint64(b&0x7f) << shift
		if b&0x80 == 0 {
			return out, nil
		}
		shift += 7
	}
	return 0, errors.New("varint too long")
}

func (r *byteReader) svarint() (int64, error) {
	u, err := r.varint()
	if err != nil {
		return 0, err
	}
	return int64(u>>1) ^ -int64(u&1), nil
}

func decodeBedsideHistory(payload []byte) (*BedsideHistory, error) {
	r := &byteReader{b: payload}
	start, err := r.i64le()
	if err != nil {
		return nil, err
	}
	step, err := r.u32le()
	if err != nil {
		return nil, err
	}
	nb, err := r.u32le()
	if err != nil {
		return nil, err
	}
	if nb > bedsideMaxBuckets {
		return nil, fmt.Errorf("bedside history: too many buckets (%d)", nb)
	}
	tier, err := r.str16()
	if err != nil {
		return nil, err
	}
	ns, err := r.u16le()
	if err != nil {
		return nil, err
	}
	if uint64(ns)*uint64(nb) > uint64(bedsideMaxResponse)/16 {
		return nil, errors.New("bedside history: bucket count exceeds frame bound")
	}
	series := make([]BedsideHistorySeries, 0, ns)
	nbInt := int(nb)
	for sIdx := 0; sIdx < int(ns); sIdx++ {
		name, err := r.str16()
		if err != nil {
			return nil, err
		}
		scale, err := r.u32le()
		if err != nil {
			return nil, err
		}
		bodyLen, err := r.u32le()
		if err != nil {
			return nil, err
		}
		body, err := r.take(int(bodyLen))
		if err != nil {
			return nil, err
		}
		scaleF := float64(scale)
		if scaleF == 0 {
			scaleF = 1
		}
		br := &byteReader{b: body}
		buckets := make([]BedsideHistoryBucket, 0, nbInt)
		var prev int64
		for len(buckets) < nbInt {
			gap, err := br.varint()
			if err != nil {
				return nil, err
			}
			if gap > uint64(nbInt-len(buckets)) {
				return nil, errors.New("bedside history: gap exceeds bucket count")
			}
			for g := uint64(0); g < gap; g++ {
				buckets = append(buckets, BedsideHistoryBucket{})
			}
			if len(buckets) == nbInt {
				break
			}
			n, err := br.varint()
			if err != nil || n == 0 || n > math.MaxInt32 {
				return nil, errors.New("bedside history: invalid bucket sample count")
			}
			dAvg, err := br.svarint()
			if err != nil {
				return nil, err
			}
			avg := prev + dAvg
			if avg < math.MinInt32 || avg > math.MaxInt32 {
				return nil, errors.New("bedside history: avg out of i32 range")
			}
			dMin, err := br.svarint()
			if err != nil {
				return nil, err
			}
			minV := avg - dMin
			if minV < math.MinInt32 || minV > math.MaxInt32 {
				return nil, errors.New("bedside history: min out of i32 range")
			}
			dMax, err := br.svarint()
			if err != nil {
				return nil, err
			}
			maxV := avg + dMax
			if maxV < math.MinInt32 || maxV > math.MaxInt32 {
				return nil, errors.New("bedside history: max out of i32 range")
			}
			prev = avg
			buckets = append(buckets, BedsideHistoryBucket{
				Valid: true,
				N:     int32(n),
				Min:   float64(minV) / scaleF,
				Avg:   float64(avg) / scaleF,
				Max:   float64(maxV) / scaleF,
			})
		}
		if br.rest() != 0 {
			return nil, errors.New("bedside history: trailing bytes in series body")
		}
		series = append(series, BedsideHistorySeries{
			Name:    name,
			Scale:   scale,
			Buckets: buckets,
		})
	}
	return &BedsideHistory{
		Start:  start,
		Step:   step,
		NB:     nb,
		Tier:   tier,
		Series: series,
	}, nil
}
