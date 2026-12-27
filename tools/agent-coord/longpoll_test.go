package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A waiting poll answers when the request starts, not at the next poll.
func TestAPollWaitsForTheGrant(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan struct{})
	served := make(chan error, 1)
	sock := filepath.Join(dir, "endpoint")
	if !windows {
		short, err := os.MkdirTemp("/tmp", "ac-*") // socket paths are limited to ~100 bytes
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(short) })
		sock = filepath.Join(short, "s")
	}
	go func() {
		served <- serveContext(ctx, sock, filepath.Join(dir, "state.json"), Options{
			Measure:    func() Sample { return Sample{Available: 64 * GiB} },
			Capacity:   func() (float64, int64) { return 2, 16 * GiB },
			CPUSeconds: func(int) (float64, bool) { return 0, false },
		}, ready)
	}()
	<-ready
	call := func(kv ...any) map[string]any {
		t.Helper()
		r, err := rawCall(m(kv...), sock)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	pid := float64(getpid())
	first := call("op", "acquire", "agent", "a", "pid", pid, "cores", 2.0, "mem", 1.0, "label", "x")
	second := call("op", "acquire", "agent", "b", "pid", pid, "cores", 2.0, "mem", 1.0, "label", "y")
	assertEq(t, second["state"], any("waiting"))

	if r := call("op", "poll", "id", second["id"], "wait", 0.05); r["state"] != "waiting" || !truthy(r["long_poll"]) {
		t.Fatalf("after the wait: %v", r)
	}
	got := make(chan map[string]any, 1)
	began := time.Now()
	go func() {
		r, _ := rawCall(m("op", "poll", "id", second["id"], "wait", 15.0), sock)
		got <- r
	}()
	time.Sleep(50 * time.Millisecond)
	call("op", "release", "id", first["id"], "agent", "a")
	if r := <-got; r["state"] != "granted" || time.Since(began) > 10*time.Second {
		t.Fatalf("%v after %v", r, time.Since(began))
	}

	// A stopping service answers its waiting polls instead of holding them.
	third := call("op", "acquire", "agent", "c", "pid", pid, "cores", 2.0, "mem", 1.0, "label", "z")
	go func() { _, _ = rawCall(m("op", "poll", "id", third["id"], "wait", 15.0), sock) }()
	time.Sleep(50 * time.Millisecond)
	began = time.Now()
	cancel()
	<-served
	if took := time.Since(began); took > 10*time.Second {
		t.Fatalf("stopping took %v", took)
	}
}
