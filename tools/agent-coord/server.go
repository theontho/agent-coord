package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/pprof"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// maxIPCRequestBytes caps a single JSON RPC line read in handleConn so a
// runaway or malformed client without '\n' cannot allocate unbounded memory.
var maxIPCRequestBytes int64 = 4 << 20

// StateLockWait is how long a starting service waits for a stopping one.
var StateLockWait = 10 * time.Second

// serve answers requests until SIGTERM or SIGINT. On Windows socketPath is
// the endpoint file, and a second server for the same endpoint exits at once.
func serve(socketPath, stateFile string, opts Options) error {
	// A long-running service: keep the heap near what it uses (GOMEMLIMIT
	// overrides).
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(ServiceMemoryLimit)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	// The service resizes elastic leases' scopes itself, on its worker, and
	// reads the optional elastic-lease configuration.
	if opts.ConfigFile == "" {
		opts.ConfigFile = ConfigFile
	}
	if opts.Resize == nil {
		opts.Resize = resizeScope
		opts.ResizeAsync = true
		if hasScopes() {
			opts.SetProperty = setUnitProperty
			opts.Freeze = freezeUnit
		}
	}
	return serveContext(ctx, socketPath, stateFile, opts, nil)
}

// serveContext serves until ctx is done; ready (if any) is closed once the
// socket accepts requests.
//
// Requests are one JSON object per connection and line. They are decoded
// into map[string]any, so every number reaches Coordinator.Handle as a
// float64 (Handle converts where an integer is meant).
func serveContext(ctx context.Context, socketPath, stateFile string, opts Options, ready chan<- struct{}) error {
	if socketPath == "" {
		socketPath = SocketPath
	}
	if stateFile == "" {
		stateFile = StateFile
	}
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o700); err != nil {
		return fail("agent-coord: %v", err)
	}
	out := opts.Out
	if out == nil {
		out = stdout
	}
	var releaseInstance func()
	if windows {
		var ok bool
		if releaseInstance, ok = claimInstance(socketPath); !ok {
			fmt.Fprintf(out, "agent-coord: already serving %s\n", socketPath)
			return nil
		}
		defer releaseInstance()
	} else {
		// Before touching the socket: a second service must not take it over,
		// even if started with a different state directory.
		if !opts.MemoryOnly {
			release, ok := claimState(stateFile, StateLockWait)
			if !ok {
				return fail("agent-coord: another service is using %s", filepath.Dir(stateFile))
			}
			defer release()
		}
		if probe, err := net.DialTimeout("unix", socketPath, 500*time.Millisecond); err == nil {
			_ = probe.Close()
			return fail("agent-coord: another service is already listening on %s", socketPath)
		} else if !isStaleUnixSocketErr(err) {
			return fail("agent-coord: cannot probe %s (%v); refusing to replace it", socketPath, err)
		}
		_ = os.Remove(socketPath)
	}
	shared := linux && socketPath == SocketPath && stateFile == StateFile &&
		os.Getenv("AGENT_COORD_RUNTIME_DIR") == "" && os.Getenv("AGENT_COORD_STATE_DIR") == ""
	if shared && opts.CommandGuard == nil {
		opts.CommandGuard = newCommandGuard()
	}
	if shared && opts.AgentScopes == nil {
		opts.AgentScopes = agentScopeUsage // penalty tiers for the shared service's agents only
	}
	var ownedBedside *BedsideClient
	if opts.Bedside == nil && BedsideEnabled && envOn("AGENT_COORD_BEDSIDE", true) {
		ownedBedside = newBedsideClient("")
		opts.Bedside = ownedBedside
		defer ownedBedside.Close()
	}
	coordinator := newCoordinator(stateFile, opts)
	// Load what was learned now, not on the first request; a rebuild from the
	// history leaves garbage behind, so hand that memory back to the system.
	coordinator.mu.Lock()
	coordinator.loadSamples()
	coordinator.mu.Unlock()
	debug.FreeOSMemory()

	var listener net.Listener
	var err error
	if windows {
		listener, err = net.Listen("tcp", "127.0.0.1:0")
	} else {
		listener, err = net.Listen("unix", socketPath)
	}
	if err != nil {
		return fail("agent-coord: cannot listen on %s: %v", socketPath, err)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	token := ""
	if windows {
		buf := make([]byte, 16)
		_, _ = rand.Read(buf)
		token = hex.EncodeToString(buf)
		port := listener.Addr().(*net.TCPAddr).Port
		if err := writeEndpoint(socketPath, map[string]any{"port": port, "token": token, "pid": os.Getpid()}); err != nil {
			listener.Close()
			return fail("agent-coord: %v", err)
		}
		defer removeEndpoint(socketPath)
	} else {
		_ = os.Chmod(socketPath, 0o600)
	}

	// Measure before answering anyone: admission needs real numbers, and the
	// smoothed CPU starts from a real reading rather than zero.
	measureNow := opts.Measure
	if measureNow == nil {
		measureNow = func() Sample { return measureCtx(ctx, 1.0) }
		coordinator.mu.Lock()
		coordinator.measure = measureNow
		coordinator.mu.Unlock()
	}
	coordinator.Prime(measureNow())
	sweepLeaseFiles(filepath.Join(filepath.Dir(socketPath), "leases"))
	var resizerWG sync.WaitGroup
	if opts.ResizeAsync {
		resizerWG.Add(1)
		go func() {
			defer resizerWG.Done()
			coordinator.runResizer(ctx.Done())
		}()
	}
	coordinator.watchExits(ctx.Done())
	// From here on, writes are coalesced: the flusher writes what nobody
	// waits on within SaveCoalesce, and Flush writes the rest on the way out.
	coordinator.mu.Lock()
	coordinator.coalesce, coordinator.stopping = true, ctx.Done()
	coordinator.mu.Unlock()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { // the state flusher
		defer wg.Done()
		every := time.NewTicker(time.Duration(SaveCoalesce * float64(time.Second)))
		defer every.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-every.C:
				coordinator.flushState()
			}
		}
	}()
	go func() { // the ticker
		defer wg.Done()
		tickEvery := time.Duration(Tick * float64(time.Second))
		for {
			if ctx.Err() != nil {
				return
			}
			func() {
				defer func() {
					if r := recover(); r != nil {
						fmt.Fprintf(os.Stderr, "agent-coord: tick failed: %v\n", r)
					}
				}()
				coordinator.Tick()
			}()
			timer := time.NewTimer(tickEvery)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()
	var readingMu sync.Mutex
	readingConns := map[net.Conn]struct{}{}
	closing := false
	registerReading := func(c net.Conn) bool {
		readingMu.Lock()
		defer readingMu.Unlock()
		if closing {
			return false
		}
		readingConns[c] = struct{}{}
		return true
	}
	unregisterReading := func(c net.Conn) {
		readingMu.Lock()
		delete(readingConns, c)
		readingMu.Unlock()
	}

	go func() {
		<-ctx.Done()
		listener.Close()
		readingMu.Lock()
		closing = true
		for c := range readingConns {
			_ = c.SetReadDeadline(time.Now())
		}
		readingMu.Unlock()
	}()
	fmt.Fprintf(out, "agent-coord: serving on %s\n", socketPath)
	if ready != nil {
		close(ready)
	}
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				break
			}
			fmt.Fprintf(os.Stderr, "agent-coord: accept: %v\n", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		wg.Add(1)
		go func(c net.Conn) {
			defer wg.Done()
			handleConnWithHooks(c, coordinator, token, cancel, registerReading, unregisterReading)
		}(conn)
	}
	wg.Wait()
	resizerWG.Wait()
	coordinator.thawAll()
	coordinator.FinishJobs() // records of leases that just ended
	coordinator.Flush()
	if windows {
		fmt.Fprintln(out, "agent-coord: stopped")
	}
	return nil
}

// isStaleUnixSocketErr reports whether a unix socket dial error proves no live
// listener owns the path (missing path or refused connection). Transient errors
// such as EAGAIN on a full accept queue or EACCES must not trigger os.Remove.
func isStaleUnixSocketErr(err error) bool {
	return os.IsNotExist(err) || errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED)
}

func handleConn(conn net.Conn, coordinator *Coordinator, token string, shutdown func()) {
	handleConnWithHooks(conn, coordinator, token, shutdown, nil, nil)
}

func handleConnWithHooks(
	conn net.Conn,
	coordinator *Coordinator,
	token string,
	shutdown func(),
	registerReading func(net.Conn) bool,
	unregisterReading func(net.Conn),
) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Minute))
	if registerReading != nil {
		if !registerReading(conn) {
			return
		}
	}
	limit := maxIPCRequestBytes
	if limit <= 0 {
		limit = 4 << 20
	}
	line, err := bufio.NewReader(io.LimitReader(conn, limit+1)).ReadBytes('\n')
	if unregisterReading != nil {
		unregisterReading(conn)
	}
	var reply map[string]any
	if int64(len(line)) > limit {
		reply = map[string]any{"error": fmt.Sprintf("bad request: request exceeds %d bytes", limit)}
	} else if err != nil && len(line) == 0 {
		reply = map[string]any{"error": fmt.Sprintf("bad request: %v", err)}
	} else {
		reply = answerConn(conn, line, coordinator, token, shutdown)
	}
	data, err := marshal(reply)
	if err != nil {
		data, _ = marshal(map[string]any{"error": fmt.Sprintf("bad reply: %v", err)})
	}
	_, _ = conn.Write(append(data, '\n'))
}

func answer(line []byte, coordinator *Coordinator, token string, shutdown func()) (reply map[string]any) {
	return answerConn(nil, line, coordinator, token, shutdown)
}

func answerConn(conn net.Conn, line []byte, coordinator *Coordinator, token string, shutdown func()) (reply map[string]any) {
	var req map[string]any
	if err := json.Unmarshal(line, &req); err != nil {
		return map[string]any{"error": fmt.Sprintf("bad request: %v", err)}
	}
	if req == nil {
		return map[string]any{"error": "bad request: not an object"}
	}
	if windows {
		given := str(req["token"])
		delete(req, "token")
		if subtle.ConstantTimeCompare([]byte(given), []byte(token)) != 1 {
			return map[string]any{"error": "bad token (is another service using this endpoint?)"}
		}
		if req["op"] == "shutdown" {
			go shutdown()
			return map[string]any{"stopping": os.Getpid()}
		}
	}
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "agent-coord: request failed: %v\n", r)
			reply = map[string]any{"error": fmt.Sprintf("bad request: %v", r)}
		}
	}()
	op := str(req["op"])
	requests.count(op)
	if op == "profile" {
		return profile(coordinator, req)
	}
	if conn != nil && op == "poll" && numOr(req, "wait", 0) > 0 && truthy(req["cancel_on_close"]) {
		reqCtx, reqCancel := context.WithCancel(context.Background())
		watchDone := make(chan struct{})
		go func() {
			defer close(watchDone)
			var b [1]byte
			if _, err := conn.Read(b[:]); err != nil {
				reqCancel()
			}
		}()
		reply = coordinator.HandleContext(reqCtx, req)
		// Unblock the disconnect watcher before writing the reply.
		_ = conn.SetReadDeadline(time.Now())
		<-watchDone
		reqCancel()
		return reply
	}
	return coordinator.Handle(req)
}

// requests counts requests by op, for profile.
var requests = &opCounter{counts: map[string]int64{}}

// stateWrites counts state.json rewrites, for profile and the load test.
var stateWrites atomic.Int64

type opCounter struct {
	sync.Mutex
	counts map[string]int64
}

func (o *opCounter) count(op string) {
	o.Lock()
	o.counts[op]++
	o.Unlock()
}

func (o *opCounter) snapshot() map[string]int64 {
	o.Lock()
	defer o.Unlock()
	out := map[string]int64{}
	for k, v := range o.counts {
		out[k] = v
	}
	return out
}

// profileMinSeconds is the minimum CPU profile duration (var so tests can shorten it).
var profileMinSeconds = 1.0

// profileStartedHook, when non-nil, is called right after pprof.StartCPUProfile succeeds.
var profileStartedHook func()

// profile writes a CPU profile of the next "seconds" (1-300, default 30) to
// the state directory and returns its path with the requests by op that
// arrived meanwhile; with "kind":"heap", a heap profile (after a GC) at once
// with the service's memory. It runs outside the coordinator's lock.
func profile(c *Coordinator, req map[string]any) map[string]any {
	if req["kind"] == "heap" {
		runtime.GC()
		path := filepath.Join(filepath.Dir(c.stateFile), fmt.Sprintf("heap-%d.pprof", time.Now().Unix()))
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return map[string]any{"error": err.Error()}
		}
		defer f.Close()
		if err := pprof.WriteHeapProfile(f); err != nil {
			return map[string]any{"error": err.Error()}
		}
		return map[string]any{"path": path, "memory": serviceMemory()}
	}
	seconds := 30.0
	if v, ok := req["seconds"].(float64); ok {
		seconds = v
	}
	if seconds < profileMinSeconds || seconds > 300 {
		return map[string]any{"error": "seconds must be 1-300"}
	}
	path := filepath.Join(filepath.Dir(c.stateFile), fmt.Sprintf("cpu-%d.pprof", time.Now().Unix()))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	defer f.Close()
	if err := pprof.StartCPUProfile(f); err != nil {
		os.Remove(path)
		return map[string]any{"error": err.Error()}
	}
	before, writes := requests.snapshot(), stateWrites.Load()
	if profileStartedHook != nil {
		profileStartedHook()
	}
	time.Sleep(time.Duration(seconds * float64(time.Second)))
	pprof.StopCPUProfile()
	after := requests.snapshot()
	counts := map[string]any{}
	for op, n := range after {
		if d := n - before[op]; d > 0 && op != "profile" {
			counts[op] = float64(d)
		}
	}
	return map[string]any{"path": path, "seconds": seconds, "requests": counts,
		"state_writes": float64(stateWrites.Load() - writes)}
}

func writeEndpoint(path string, data map[string]any) error {
	payload, err := json.Marshal(data)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.Write(payload); err != nil {
		_ = f.Close()
		return err
	}
	if !windows {
		if err := f.Chmod(0o600); err != nil {
			_ = f.Close()
			return err
		}
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// removeEndpoint removes the endpoint file if it still names this process.
func removeEndpoint(path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var endpoint map[string]any
	if json.Unmarshal(data, &endpoint) != nil {
		return
	}
	if pid, ok := num(endpoint["pid"]); ok && int(pid) == os.Getpid() {
		_ = os.Remove(path)
	}
}
