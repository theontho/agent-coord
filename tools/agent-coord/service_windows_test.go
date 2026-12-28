//go:build windows

package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The service and a client over the authenticated loopback endpoint.
func TestWindowsServiceAnswersClientsWithTheToken(t *testing.T) {
	dir := t.TempDir()
	endpoint := filepath.Join(dir, "endpoint")
	serve := func(ctx context.Context, ready chan struct{}) error {
		return serveContext(ctx, endpoint, filepath.Join(dir, "state.json"), Options{
			Measure:  func() Sample { return Sample{Available: 64 * GiB} },
			Capacity: func() (float64, int64) { return 8, 16 * GiB },
		}, ready)
	}
	out, _ := captureOutput(t)
	ctx, cancel := context.WithCancel(context.Background())
	ready, done := make(chan struct{}), make(chan error, 1)
	go func() { done <- serve(ctx, ready) }()
	defer cancel()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("serve: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("service did not start")
	}

	got, err := rawCall(m("op", "acquire", "agent", "a", "label", "build", "cores", 2, "mem", GiB, "pid", os.Getpid()), endpoint)
	if err != nil || got["state"] != "granted" {
		t.Fatalf("acquire: %v %v", got, err)
	}
	if got, err = rawCall(m("op", "release", "agent", "a", "id", got["id"], "pid", os.Getpid()), endpoint); err != nil || got["error"] != nil {
		t.Fatalf("release: %v %v", got, err)
	}

	// A second service leaves the endpoint to the first.
	before, _ := os.ReadFile(endpoint)
	if err := serve(context.Background(), make(chan struct{})); err != nil {
		t.Fatal(err)
	}
	assertContains(t, out.String(), "already serving")
	after, _ := os.ReadFile(endpoint)
	assertEq(t, string(after), string(before))

	// A client without the token is refused.
	var e map[string]any
	if err := json.Unmarshal(before, &e); err != nil {
		t.Fatal(err)
	}
	e["token"] = "wrong"
	data, _ := json.Marshal(e)
	other := filepath.Join(dir, "other")
	if err := os.WriteFile(other, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = rawCall(m("op", "ping"), other); err == nil {
		t.Fatal("a wrong token was accepted")
	}
	assertContains(t, err.Error(), "bad token")

	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(endpoint); !os.IsNotExist(err) {
		t.Fatalf("the endpoint file is left behind: %v", err)
	}
}

func TestWindowsCommandLineQuotes(t *testing.T) {
	assertEq(t, commandLine([]string{`C:\Program Files\agent-coord.exe`, "serve"}), `"C:\Program Files\agent-coord.exe" serve`)
}

// Concurrent clients hitting a stopped Windows service must coordinate via the
// named start/serve mutexes so only one serve instance starts and remains.
func TestWindowsConcurrentClientsStartSingleServe(t *testing.T) {
	dir := t.TempDir()
	endpoint := filepath.Join(dir, "endpoint.json")
	stateFile := filepath.Join(dir, "state.json")
	serviceLog := filepath.Join(dir, "service.log")
	setConst(t, &RuntimeDir, dir)
	setConst(t, &SocketPath, endpoint)
	setConst(t, &defaultSocket, endpoint)
	setConst(t, &StateFile, stateFile)
	setConst(t, &defaultStateFile, stateFile)
	setConst(t, &ServiceLog, serviceLog)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var spawns atomic.Int32
	var activeServes atomic.Int32
	var serveWG sync.WaitGroup
	setConst(t, &spawnServiceFn, func(cmd []string, cwd string, log *os.File) error {
		spawns.Add(1)
		serveWG.Add(1)
		go func() {
			defer serveWG.Done()
			activeServes.Add(1)
			defer activeServes.Add(-1)
			_ = serveContext(ctx, endpoint, stateFile, Options{
				Measure:  func() Sample { return Sample{Available: 64 * GiB} },
				Capacity: func() (float64, int64) { return 8, 16 * GiB },
				Out:      io.Discard,
			}, nil)
		}()
		return nil
	})

	const clients = 8
	startGate := make(chan struct{})
	var clientWG sync.WaitGroup
	errs := make(chan error, clients)
	for i := 0; i < clients; i++ {
		clientWG.Add(1)
		go func() {
			defer clientWG.Done()
			<-startGate
			reply, err := call(m("op", "ping"), "", 10, true)
			if err != nil {
				errs <- err
				return
			}
			if _, ok := num(reply["pid"]); !ok {
				errs <- fail("missing pid in ping reply: %v", reply)
			}
		}()
	}
	close(startGate)
	clientWG.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent client failed: %v", err)
	}
	if got := spawns.Load(); got != 1 {
		t.Fatalf("expected 1 spawned serve, got %d", got)
	}
	if got := activeServes.Load(); got != 1 {
		t.Fatalf("expected 1 active serve, got %d", got)
	}

	// Even a direct concurrent serveContext call for the same endpoint (with
	// different casing on Windows) exits immediately without taking over.
	upperEndpoint := filepath.Join(filepath.Dir(endpoint), "ENDPOINT.JSON")
	if err := serveContext(context.Background(), upperEndpoint, stateFile, Options{
		Measure:  func() Sample { return Sample{Available: 64 * GiB} },
		Capacity: func() (float64, int64) { return 8, 16 * GiB },
	}, nil); err != nil {
		t.Fatalf("duplicate serveContext returned error: %v", err)
	}
	if got := activeServes.Load(); got != 1 {
		t.Fatalf("expected 1 active serve after duplicate attempt, got %d", got)
	}

	cancel()
	serveWG.Wait()
}
