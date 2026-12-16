package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// outsidePrograms reach other machines or the user's accounts.
var outsidePrograms = []string{"ssh", "scp", "gh", "op", "curl"}

// stopLeaks makes what would reach outside this machine fail during tests,
// and returns the file that lists each attempt: many callers treat a failure
// as "offline" and the test would pass, slowly, or differently elsewhere.
// Tests that put fakes first in PATH, or install a fake transport, never get
// here.
func stopLeaks(dir string) string {
	log := filepath.Join(dir, "leaks")
	note := func(what string) {
		if f, err := os.OpenFile(log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
			fmt.Fprintln(f, what)
			f.Close()
		}
	}
	if t, ok := http.DefaultTransport.(*http.Transport); ok {
		dialer := &net.Dialer{Timeout: 5 * time.Second}
		t.Proxy = nil
		t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, _, _ := net.SplitHostPort(addr)
			if ip := net.ParseIP(host); host == "localhost" || (ip != nil && ip.IsLoopback()) {
				return dialer.DialContext(ctx, network, addr)
			}
			note("connect to " + addr)
			return nil, fmt.Errorf("test tried to connect to %s", addr)
		}
	}
	if !windows {
		bin := filepath.Join(dir, "leak-bin")
		if err := os.MkdirAll(bin, 0o700); err != nil {
			panic(err)
		}
		for _, name := range outsidePrograms {
			script := fmt.Sprintf("#!/bin/sh\necho \"run %s $*\" >>'%s'\nexit 99\n", name, log)
			if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil {
				panic(err)
			}
		}
		os.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	return log
}
