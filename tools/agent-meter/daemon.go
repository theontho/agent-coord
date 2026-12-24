package meter

// Lightweight Unix-socket daemon modes for `agent-meter serve` and
// `agent-quota serve`, separating log indexing and passive quota history
// recording cleanly out of the compute scheduler (`agent-coord serve`).

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

func isStaleUnixSocketErr(err error) bool {
	return os.IsNotExist(err) || errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED)
}

func toMap(v any) map[string]any {
	raw, err := json.Marshal(v)
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil || out == nil {
		return map[string]any{"error": "encode failed"}
	}
	return out
}

func serveUnixJSON(ctx context.Context, sockPath string, handle func(map[string]any) map[string]any) error {
	if err := os.MkdirAll(filepath.Dir(sockPath), 0o700); err != nil {
		return err
	}
	if probe, err := net.DialTimeout("unix", sockPath, 500*time.Millisecond); err == nil {
		_ = probe.Close()
		return fmt.Errorf("another daemon is already listening on %s", sockPath)
	} else if !isStaleUnixSocketErr(err) {
		return fmt.Errorf("cannot probe %s (%v); refusing to replace it", sockPath, err)
	}
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return err
	}
	_ = os.Chmod(sockPath, 0o600)
	defer func() {
		_ = ln.Close()
		_ = os.Remove(sockPath)
	}()
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	var wg sync.WaitGroup
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				break
			}
			time.Sleep(100 * time.Millisecond)
			continue
		}
		wg.Add(1)
		go func(c net.Conn) {
			defer wg.Done()
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(30 * time.Second))
			line, err := bufio.NewReader(io.LimitReader(c, 1<<20)).ReadBytes('\n')
			var rep map[string]any
			if err != nil && len(line) == 0 {
				rep = map[string]any{"error": fmt.Sprintf("bad request: %v", err)}
			} else {
				var req map[string]any
				if err := json.Unmarshal(line, &req); err != nil || req == nil {
					rep = map[string]any{"error": "bad request: expected JSON object"}
				} else {
					rep = handle(req)
				}
			}
			if raw, err := marshal(rep); err == nil {
				_, _ = c.Write(append(raw, '\n'))
			}
		}(conn)
	}
	wg.Wait()
	return nil
}

func serveMeter(a *Args) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	sock := a.Socket
	if sock == "" {
		sock = meterSocketPath()
	}
	interval := time.Duration(usageScanInterval * float64(time.Second))
	if a.Interval != nil && *a.Interval >= 1 {
		interval = time.Duration(*a.Interval * float64(time.Second))
	}
	var mu sync.Mutex
	tr := newUsageTracker(UsageOptions{})
	tr.Scan(int64(nowFn()))
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				mu.Lock()
				tr.Scan(int64(nowFn()))
				mu.Unlock()
			}
		}
	}()
	out("agent-meter: serving on %s", sock)
	return serveUnixJSON(ctx, sock, func(req map[string]any) map[string]any {
		mu.Lock()
		defer mu.Unlock()
		switch str(req["op"]) {
		case "ping", "status":
			return map[string]any{"ok": true, "service": "agent-meter", "version": versionString()}
		case "limits":
			return map[string]any{"limits": tr.LocalLimits()}
		case "sessions":
			return map[string]any{"sessions": tr.LiveSessions(int64(nowFn()), str(req["agent"]))}
		case "usage", "export":
			since := numOr(req, "since", 7*86400)
			by := str(req["by"])
			if by == "" {
				by = "agent"
			}
			agent := firstNonEmpty(str(req["filter_agent"]), str(req["agent"]))
			if str(req["op"]) == "export" || truthy(req["rollup"]) {
				return toMap(tr.Rollup(LocalHostLabel(), int64(nowFn())))
			}
			return toMap(tr.Query(since, by, agent, truthy(req["live"]), int64(nowFn())))
		default:
			return map[string]any{"error": fmt.Sprintf("unknown op %q", str(req["op"]))}
		}
	})
}

func serveQuota(a *Args) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	sock := a.Socket
	if sock == "" {
		sock = quotaSocketPath()
	}
	interval := quotaHistoryDaemonInterval
	if a.Refresh && a.Interval == nil {
		interval = 15 * time.Minute
	}
	if a.Interval != nil && *a.Interval >= 5 {
		interval = time.Duration(*a.Interval * float64(time.Second))
	}
	sDir := filepath.Dir(StateFile)
	var trMu sync.Mutex
	var tr *UsageTracker
	loadLocalLimits := func(now int64) map[string]LocalLimit {
		trMu.Lock()
		defer trMu.Unlock()
		if tr == nil {
			tr = newUsageTracker(UsageOptions{})
		}
		tr.Scan(now)
		return tr.LocalLimits()
	}
	runPass := func() {
		cfg := loadConfig(ConfigFile)
		now := int64(nowFn())
		if a.Refresh {
			_ = collectQuotas(cfg, "", false, false, loadLocalLimits(now), now)
		}
		daemonRecordQuotaHistoryPass(sDir, cfg, now)
	}
	go func() {
		if a.Refresh {
			runPass()
		}
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				runPass()
			}
		}
	}()
	out("agent-quota: serving on %s", sock)
	return serveUnixJSON(ctx, sock, func(req map[string]any) map[string]any {
		cfg := loadConfig(ConfigFile)
		now := int64(nowFn())
		switch str(req["op"]) {
		case "ping", "status":
			return map[string]any{"ok": true, "service": "agent-quota", "version": versionString()}
		case "quota":
			var limits map[string]LocalLimit
			if !truthy(req["cached"]) {
				limits = loadLocalLimits(now)
			}
			rep := collectQuotas(cfg, str(req["provider"]), truthy(req["refresh"]), truthy(req["cached"]), limits, now)
			return map[string]any{"quota": rep}
		case "credits":
			days := int(numOr(req, "days", DefaultOrgCreditsDays))
			rep := CollectOrgCredits(OrgCreditOptions{
				ConfigPath:     ConfigFile,
				ProviderFilter: str(req["provider"]),
				PeriodDays:     days,
				Refresh:        truthy(req["refresh"]),
				CachedOnly:     truthy(req["cached"]),
			}, now)
			return map[string]any{"credits": rep}
		default:
			return map[string]any{"error": fmt.Sprintf("unknown op %q", str(req["op"]))}
		}
	})
}
