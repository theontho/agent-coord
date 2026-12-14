//go:build !windows

package main

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func bedsideSocketCandidates(override string) []string {
	if v := strings.TrimSpace(override); v != "" {
		return []string{expandUser(v)}
	}
	if v := strings.TrimSpace(os.Getenv("BEDSIDE_SOCKET")); v != "" {
		return []string{expandUser(v)}
	}
	var out []string
	if run := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")); run != "" {
		out = append(out, filepath.Join(run, "bedside.sock"))
	}
	state := strings.TrimSpace(os.Getenv("XDG_STATE_HOME"))
	if state == "" {
		state = stateHome()
	}
	out = append(out, filepath.Join(state, "bedside", "sock"))
	return out
}

func defaultBedsideSocketPath() string {
	cands := bedsideSocketCandidates("")
	for _, p := range cands {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	if len(cands) > 0 {
		return cands[0]
	}
	return ""
}

func dialBedsideLocal(ctx context.Context, addr string) (bedsideConn, error) {
	cands := bedsideSocketCandidates(addr)
	var lastErr error
	dialer := net.Dialer{Timeout: 2 * time.Second}
	for _, p := range cands {
		conn, err := dialer.DialContext(ctx, "unix", p)
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = os.ErrNotExist
	}
	return nil, lastErr
}
