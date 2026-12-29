package main

import (
	"bufio"
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestServeSpeaksOneJSONLinePerConnection(t *testing.T) {
	if windows {
		t.Skip("Unix socket")
	}
	dir := shortTempDir(t)
	sock := filepath.Join(dir, "sock")
	ctx, cancel := context.WithCancel(context.Background())
	ready, done := make(chan struct{}), make(chan error, 1)
	captureOutput(t)
	go func() {
		done <- serveContext(ctx, sock, filepath.Join(dir, "state.json"), Options{
			Measure: func() Sample { return Sample{Available: 64 * GiB} },
		}, ready)
	}()
	<-ready
	defer func() { cancel(); <-done }()
	if info, err := os.Stat(sock); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("socket: %v %v", info, err)
	}
	if _, err := rawCall(map[string]any{"op": "ping"}, sock); err != nil {
		t.Fatalf("ping: %v", err)
	}
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	conn.Write([]byte("not json\n"))
	line, _ := bufio.NewReader(conn).ReadString('\n')
	conn.Close()
	if !strings.Contains(line, `"error":"bad request:`) {
		t.Fatalf("reply: %q", line)
	}
}

func TestProfileOpWritesACPUProfileAndCountsRequests(t *testing.T) {
	setConst(t, &profileMinSeconds, 0.05)
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseHook := func() { releaseOnce.Do(func() { close(release) }) }
	setConst(t, &profileStartedHook, func() {
		close(started)
		<-release
	})
	c := newCoordinator(filepath.Join(t.TempDir(), "state.json"), Options{
		Measure:  func() Sample { return Sample{Available: 64 * GiB} },
		Capacity: func() (float64, int64) { return 8, 16 * GiB },
	})
	t.Cleanup(func() {
		c.signalWG.Wait()
		c.Flush()
	})
	var r map[string]any
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		r = answer([]byte(`{"op":"profile","seconds":0.05}`), c, "", func() {})
	}()
	defer func() {
		releaseHook()
		select {
		case <-finished:
		case <-time.After(3 * time.Second):
		}
	}()
	select {
	case <-started:
	case <-finished:
		t.Fatalf("profile exited before starting: %v", r)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for profile to start")
	}
	answer([]byte(`{"op":"ping","agent":"a"}`), c, "", func() {})
	answer([]byte(`{"op":"ping","agent":"a"}`), c, "", func() {})
	releaseHook()
	select {
	case <-finished:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for profile to finish")
	}
	info, err := os.Stat(str(r["path"]))
	if err != nil || info.Size() == 0 {
		t.Fatalf("profile %v: %v", r, err)
	}
	if counts, _ := r["requests"].(map[string]any); counts["ping"] != 2.0 {
		t.Fatalf("requests %v", r["requests"])
	}
	if r := answer([]byte(`{"op":"profile","seconds":0}`), c, "", func() {}); r["error"] == nil {
		t.Fatalf("seconds 0 accepted: %v", r)
	}
}

func TestHandleConnRejectsOversizedRequest(t *testing.T) {
	c := newCoordinator(filepath.Join(t.TempDir(), "state.json"), Options{
		Measure:  func() Sample { return Sample{Available: 64 * GiB} },
		Capacity: func() (float64, int64) { return 8, 16 * GiB },
	})
	t.Cleanup(func() {
		c.signalWG.Wait()
		c.Flush()
	})
	setConst(t, &maxIPCRequestBytes, int64(256))

	// Oversized request without newline must return a clean error without unbounded reads.
	client, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		handleConnWithHooks(server, c, "", func() {}, nil, nil)
	}()
	go func() {
		_, _ = client.Write([]byte(`{"op":"ping","pad":"` + strings.Repeat("a", 512)))
	}()
	line, err := bufio.NewReader(client).ReadString('\n')
	_ = client.Close()
	<-done
	if err != nil {
		t.Fatalf("read reply: %v", err)
	}
	if !strings.Contains(line, `"error":"bad request: request exceeds 256 bytes"`) {
		t.Fatalf("expected oversized error reply, got %q", line)
	}

	// Normal request within cap succeeds.
	client2, server2 := net.Pipe()
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		handleConnWithHooks(server2, c, "", func() {}, nil, nil)
	}()
	go func() {
		_, _ = client2.Write([]byte(`{"op":"ping"}` + "\n"))
	}()
	line2, err2 := bufio.NewReader(client2).ReadString('\n')
	_ = client2.Close()
	<-done2
	if err2 != nil || strings.Contains(line2, `"error"`) {
		t.Fatalf("valid request failed: err=%v reply=%q", err2, line2)
	}
}

func TestServeContextDrainsInFlightAndUnblocksIdleOnShutdown(t *testing.T) {
	if windows {
		t.Skip("Unix socket")
	}
	setConst(t, &profileMinSeconds, 0.05)
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseHook := func() { releaseOnce.Do(func() { close(release) }) }
	setConst(t, &profileStartedHook, func() {
		close(started)
		<-release
	})
	dir := shortTempDir(t)
	sock := filepath.Join(dir, "sock")
	ctx, cancel := context.WithCancel(context.Background())
	ready, done, exited := make(chan struct{}), make(chan error, 1), make(chan struct{})
	captureOutput(t)
	go func() {
		defer close(exited)
		done <- serveContext(ctx, sock, filepath.Join(dir, "state.json"), Options{
			Measure: func() Sample { return Sample{Available: 64 * GiB} },
		}, ready)
	}()
	defer func() {
		releaseHook()
		cancel()
		select {
		case <-exited:
		case <-time.After(3 * time.Second):
		}
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("serveContext exited before ready: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for server ready")
	}

	// 1. Open an idle half-open connection that never sends '\n'.
	idleConn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatalf("dial idle: %v", err)
	}
	defer idleConn.Close()
	// Ensure the accept loop has accepted and registered idleConn before proceeding.
	if _, err := rawCall(map[string]any{"op": "ping"}, sock); err != nil {
		t.Fatalf("ping after idle dial: %v", err)
	}

	// 2. Start a valid in-flight request (profile runs inside handleConn outside c.mu)
	//    and cancel ctx while it is executing. serveContext must wait for it to reply
	//    before returning, while immediately unblocking idleConn.
	inflightConn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatalf("dial inflight: %v", err)
	}
	defer inflightConn.Close()
	type readResult struct {
		line string
		err  error
	}
	replyCh := make(chan readResult, 1)
	go func() {
		line, err := bufio.NewReader(inflightConn).ReadString('\n')
		replyCh <- readResult{line, err}
	}()
	if _, err := inflightConn.Write([]byte(`{"op":"profile","seconds":0.05}` + "\n")); err != nil {
		t.Fatalf("write inflight: %v", err)
	}
	select {
	case <-started:
	case r := <-replyCh:
		t.Fatalf("profile failed before starting: err=%v line=%q", r.err, r.line)
	case err := <-done:
		t.Fatalf("serveContext exited before profile started: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for profile to start")
	}

	cancel()
	// Server must NOT exit while the in-flight profile request is still running.
	select {
	case err := <-done:
		t.Fatalf("serveContext exited before in-flight request finished (err=%v)", err)
	case <-time.After(40 * time.Millisecond):
	}
	releaseHook()

	// In-flight request finishes and receives its reply cleanly.
	select {
	case r := <-replyCh:
		if r.err != nil || !strings.Contains(r.line, `"path":`) {
			t.Fatalf("in-flight reply: err=%v line=%q", r.err, r.line)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for in-flight reply")
	}

	// Now serveContext must drain and exit promptly (NOT wait 5 minutes on idleConn).
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serveContext returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("serveContext hung waiting for idle connection on shutdown")
	}
}

func TestServeContextMemoryOnlyWritesNoFiles(t *testing.T) {
	sockDir := shortTempDir(t)
	stateDir := t.TempDir()
	sock := filepath.Join(sockDir, "sock")
	ctx, cancel := context.WithCancel(context.Background())
	ready, done, exited := make(chan struct{}), make(chan error, 1), make(chan struct{})
	captureOutput(t)
	go func() {
		defer close(exited)
		done <- serveContext(ctx, sock, filepath.Join(stateDir, "state.json"), Options{
			Measure:    func() Sample { return Sample{Available: 64 * GiB} },
			Capacity:   func() (float64, int64) { return 8, 16 * GiB },
			MemoryOnly: true,
		}, ready)
	}()
	defer func() {
		cancel()
		select {
		case <-exited:
		case <-time.After(3 * time.Second):
		}
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("serveContext exited before ready: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for server ready")
	}

	got, err := rawCall(map[string]any{
		"op": "acquire", "agent": "a", "label": "build", "cores": 1.0, "mem": float64(GiB), "pid": os.Getpid(),
	}, sock)
	if err != nil || got["state"] != "granted" {
		t.Fatalf("acquire: err=%v reply=%v", err, got)
	}
	if _, err := rawCall(map[string]any{"op": "send", "agent": "a", "to": "b", "text": "hi"}, sock); err != nil {
		t.Fatalf("send: %v", err)
	}
	if _, err := rawCall(map[string]any{
		"op": "release", "agent": "a", "id": got["id"], "pid": os.Getpid(),
	}, sock); err != nil {
		t.Fatalf("release: %v", err)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serveContext returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for MemoryOnly server shutdown")
	}

	entries, err := os.ReadDir(stateDir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", stateDir, err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("MemoryOnly server wrote files on shutdown: %v", names)
	}
}

func TestServeRefusesToHijackActiveUnixSocket(t *testing.T) {
	if windows {
		t.Skip("Unix socket")
	}
	dir := shortTempDir(t)
	sock := filepath.Join(dir, "sock")
	state1 := filepath.Join(dir, "state1", "state.json")
	state2 := filepath.Join(dir, "state2", "state.json")
	ctx, cancel := context.WithCancel(context.Background())
	ready, done := make(chan struct{}), make(chan error, 1)
	captureOutput(t)
	go func() {
		done <- serveContext(ctx, sock, state1, Options{
			Measure: func() Sample { return Sample{Available: 64 * GiB} },
		}, ready)
	}()
	<-ready
	defer func() { cancel(); <-done }()

	// A second server pointing at a different state dir must refuse to unlink
	// or hijack the live socket.
	err := serveContext(ctx, sock, state2, Options{
		Measure: func() Sample { return Sample{Available: 64 * GiB} },
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "already listening") {
		t.Fatalf("expected already-listening error, got %v", err)
	}
	// Original server must still be intact and answering requests.
	if _, err := rawCall(map[string]any{"op": "ping"}, sock); err != nil {
		t.Fatalf("original server broken after rejected hijack: %v", err)
	}
}

func TestRuntimeDirFollowsStateDirWhenUnset(t *testing.T) {
	t.Setenv("AGENT_COORD_RUNTIME_DIR", "")
	t.Setenv("AGENT_COORD_STATE_DIR", "/tmp/ac-trial-state")
	if got := runtimeDir(); got != "/tmp/ac-trial-state" {
		t.Fatalf("runtimeDir() = %q, want /tmp/ac-trial-state", got)
	}
	t.Setenv("AGENT_COORD_RUNTIME_DIR", "/tmp/ac-trial-run")
	if got := runtimeDir(); got != "/tmp/ac-trial-run" {
		t.Fatalf("runtimeDir() = %q, want /tmp/ac-trial-run", got)
	}
}

func TestEnvSizeParsesSizesAndDefaults(t *testing.T) {
	t.Setenv("AGENT_COORD_TEST_SIZE", "2G")
	assertEq(t, envSize("AGENT_COORD_TEST_SIZE", 4*GiB), 2*GiB)
	t.Setenv("AGENT_COORD_TEST_SIZE", "0")
	assertEq(t, envSize("AGENT_COORD_TEST_SIZE", 4*GiB), int64(0))
	t.Setenv("AGENT_COORD_TEST_SIZE", "bogus")
	assertEq(t, envSize("AGENT_COORD_TEST_SIZE", 4*GiB), 4*GiB)
}
