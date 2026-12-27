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
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

func isStaleUnixSocketErr(err error) bool {
	return os.IsNotExist(err) || errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED)
}

type daemonPingReply struct {
	OK      bool   `json:"ok"`
	Service string `json:"service"`
	Version string `json:"version"`
}

type daemonErrorReply struct {
	Error string `json:"error"`
}

type daemonLimitsReply struct {
	Service string                `json:"service,omitempty"`
	Version string                `json:"version,omitempty"`
	Limits  map[string]LocalLimit `json:"limits"`
}

type daemonSessionsReply struct {
	Sessions []LiveAgentSession `json:"sessions"`
}

type daemonQuotaReply struct {
	Quota QuotaReport `json:"quota"`
}

type daemonCreditsReply struct {
	Credits OrgCreditReport `json:"credits"`
}

// daemonSingleflight deduplicates concurrent in-flight daemon probes sharing
// the same logical key so N simultaneous clients trigger 1 upstream probe.
var daemonSingleflightJoinHook func(key string)

type daemonSingleflight struct {
	mu    sync.Mutex
	calls map[string]*daemonFlightCall
}

type daemonFlightCall struct {
	done chan struct{}
	val  any
}

func (g *daemonSingleflight) Do(key string, fn func() any) any {
	g.mu.Lock()
	if g.calls == nil {
		g.calls = map[string]*daemonFlightCall{}
	}
	if c, ok := g.calls[key]; ok {
		g.mu.Unlock()
		if hook := daemonSingleflightJoinHook; hook != nil {
			hook(key)
		}
		<-c.done
		return c.val
	}
	c := &daemonFlightCall{done: make(chan struct{})}
	g.calls[key] = c
	g.mu.Unlock()

	defer func() {
		g.mu.Lock()
		delete(g.calls, key)
		g.mu.Unlock()
		close(c.done)
	}()
	c.val = fn()
	return c.val
}

type cachedConfigEntry struct {
	path    string
	exists  bool
	mtimeNS int64
	size    int64
	cfg     *ElasticConfig
}

var (
	daemonConfigCacheMu sync.RWMutex
	daemonConfigCache   = map[string]cachedConfigEntry{}
)

// loadConfigCached caches loadConfig(path) keyed by (path, mtime, size) so
// high-frequency daemon RPCs do not re-read and re-parse config.toml.
func loadConfigCached(path string) *ElasticConfig {
	if path == "" {
		return DefaultElasticConfig()
	}
	clean := filepath.Clean(path)
	info, err := os.Stat(clean)
	exists := err == nil && !info.IsDir()
	var mtimeNS, size int64
	if exists {
		mtimeNS = info.ModTime().UnixNano()
		size = info.Size()
	}

	daemonConfigCacheMu.RLock()
	ent, ok := daemonConfigCache[clean]
	daemonConfigCacheMu.RUnlock()
	if ok && ent.exists == exists && ent.mtimeNS == mtimeNS && ent.size == size && ent.cfg != nil {
		return ent.cfg
	}

	cfg := loadConfig(clean)
	daemonConfigCacheMu.Lock()
	if len(daemonConfigCache) >= 32 {
		daemonConfigCache = map[string]cachedConfigEntry{}
	}
	daemonConfigCache[clean] = cachedConfigEntry{
		path:    clean,
		exists:  exists,
		mtimeNS: mtimeNS,
		size:    size,
		cfg:     cfg,
	}
	daemonConfigCacheMu.Unlock()
	return cfg
}

var daemonNewline = []byte{'\n'}

func serveUnixJSON(ctx context.Context, sockPath string, handle func(map[string]any) map[string]any) error {
	return serveUnixJSONAny(ctx, sockPath, func(req map[string]any) any {
		return handle(req)
	})
}

func serveUnixJSONAny(ctx context.Context, sockPath string, handle func(map[string]any) any) error {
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
			line, err := bufio.NewReaderSize(io.LimitReader(c, 1<<20), 4096).ReadBytes('\n')
			var rep any
			if err != nil && len(line) == 0 {
				rep = daemonErrorReply{Error: fmt.Sprintf("bad request: %v", err)}
			} else {
				var req map[string]any
				if err := json.Unmarshal(line, &req); err != nil || req == nil {
					rep = daemonErrorReply{Error: "bad request: expected JSON object"}
				} else {
					rep = handle(req)
				}
			}
			var raw []byte
			switch v := rep.(type) {
			case json.RawMessage:
				raw = v
			case []byte:
				raw = v
			default:
				raw, err = marshal(rep)
				if err != nil {
					return
				}
			}
			if len(raw) > 0 {
				bufs := net.Buffers{raw, daemonNewline}
				_, _ = bufs.WriteTo(c)
			}
		}(conn)
	}
	wg.Wait()
	return nil
}

const serveMeterRollupCacheMaxAge = 15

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

	tr := newUsageTracker(UsageOptions{})
	var scanGen atomic.Uint64
	tr.Scan(int64(nowFn()))
	scanGen.Store(1)

	var rollupMu sync.RWMutex
	var cachedRollupRaw json.RawMessage
	var cachedRollupGen uint64
	var cachedRollupHost string
	var cachedRollupAt int64

	getRollupRaw := func(now int64) any {
		gen := scanGen.Load()
		host := LocalHostLabel()
		rollupMu.RLock()
		if len(cachedRollupRaw) > 0 && cachedRollupGen == gen && cachedRollupHost == host &&
			now >= cachedRollupAt && now-cachedRollupAt < serveMeterRollupCacheMaxAge {
			raw := cachedRollupRaw
			rollupMu.RUnlock()
			return raw
		}
		rollupMu.RUnlock()

		rl := tr.Rollup(host, now)
		raw, err := marshal(rl)
		if err != nil {
			return daemonErrorReply{Error: err.Error()}
		}
		rollupMu.Lock()
		// Only populate if no newer scan completed while we were building.
		if scanGen.Load() == gen {
			cachedRollupRaw = json.RawMessage(raw)
			cachedRollupGen = gen
			cachedRollupHost = host
			cachedRollupAt = now
		}
		rollupMu.Unlock()
		return json.RawMessage(raw)
	}

	var bgWG sync.WaitGroup
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				tr.Scan(int64(nowFn()))
				scanGen.Add(1)
			}
		}
	}()
	out("agent-meter: serving on %s", sock)
	err := serveUnixJSONAny(ctx, sock, func(req map[string]any) any {
		switch str(req["op"]) {
		case "ping", "status":
			return daemonPingReply{OK: true, Service: "agent-meter", Version: versionString()}
		case "limits":
			return daemonLimitsReply{Service: "agent-meter", Version: versionString(), Limits: tr.LocalLimits()}
		case "sessions":
			return daemonSessionsReply{Sessions: tr.LiveSessions(int64(nowFn()), str(req["agent"]))}
		case "usage", "export":
			since := numOr(req, "since", 7*86400)
			by := str(req["by"])
			if by == "" {
				by = "agent"
			}
			agent := firstNonEmpty(str(req["filter_agent"]), str(req["agent"]))
			now := int64(nowFn())
			if str(req["op"]) == "export" || truthy(req["rollup"]) {
				return getRollupRaw(now)
			}
			return tr.Query(since, by, agent, truthy(req["live"]), now)
		default:
			return daemonErrorReply{Error: fmt.Sprintf("unknown op %q", str(req["op"]))}
		}
	})
	bgWG.Wait()
	return err
}

const serveQuotaLocalScanCooldown = 30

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
	var lastScan int64
	loadLocalLimits := func(now int64) map[string]LocalLimit {
		trMu.Lock()
		defer trMu.Unlock()
		if tr == nil {
			tr = newUsageTracker(UsageOptions{})
		}
		if lastScan == 0 || now < lastScan || now-lastScan >= serveQuotaLocalScanCooldown {
			tr.Scan(now)
			lastScan = now
		}
		return tr.LocalLimits()
	}
	lazyLimitsLoader := func(now int64) func() map[string]LocalLimit {
		var once sync.Once
		var cached map[string]LocalLimit
		return func() map[string]LocalLimit {
			once.Do(func() {
				cached = loadLocalLimits(now)
			})
			return cached
		}
	}

	var flights daemonSingleflight

	runPass := func() {
		cfg := loadConfigCached(ConfigFile)
		now := int64(nowFn())
		if a.Refresh {
			_ = flights.Do("quota||false", func() any {
				return collectQuotasWithLimits(cfg, "", false, false, lazyLimitsLoader(now), now)
			})
		}
		daemonRecordQuotaHistoryPass(sDir, cfg, now)
	}
	var bgWG sync.WaitGroup
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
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
	err := serveUnixJSONAny(ctx, sock, func(req map[string]any) any {
		op := str(req["op"])
		switch op {
		case "ping", "status":
			return daemonPingReply{OK: true, Service: "agent-quota", Version: versionString()}
		case "quota":
			cfg := loadConfigCached(ConfigFile)
			now := int64(nowFn())
			prov := str(req["provider"])
			refresh := truthy(req["refresh"])
			cached := truthy(req["cached"])
			if cached {
				rep := collectQuotasWithLimits(cfg, prov, false, true, nil, now)
				return daemonQuotaReply{Quota: rep}
			}
			key := fmt.Sprintf("quota|%s|%t", strings.ToLower(strings.TrimSpace(prov)), refresh)
			rep := flights.Do(key, func() any {
				return collectQuotasWithLimits(cfg, prov, refresh, false, lazyLimitsLoader(now), now)
			}).(QuotaReport)
			return daemonQuotaReply{Quota: rep}
		case "credits":
			now := int64(nowFn())
			prov := str(req["provider"])
			days := int(numOr(req, "days", DefaultOrgCreditsDays))
			refresh := truthy(req["refresh"])
			cached := truthy(req["cached"])
			if cached {
				rep := CollectOrgCredits(OrgCreditOptions{
					ConfigPath:     ConfigFile,
					ProviderFilter: prov,
					PeriodDays:     days,
					Refresh:        false,
					CachedOnly:     true,
				}, now)
				return daemonCreditsReply{Credits: rep}
			}
			key := fmt.Sprintf("credits|%s|%d|%t", strings.ToLower(strings.TrimSpace(prov)), days, refresh)
			rep := flights.Do(key, func() any {
				return CollectOrgCredits(OrgCreditOptions{
					ConfigPath:     ConfigFile,
					ProviderFilter: prov,
					PeriodDays:     days,
					Refresh:        refresh,
					CachedOnly:     false,
				}, now)
			}).(OrgCreditReport)
			return daemonCreditsReply{Credits: rep}
		default:
			return daemonErrorReply{Error: fmt.Sprintf("unknown op %q", op)}
		}
	})
	bgWG.Wait()
	return err
}
