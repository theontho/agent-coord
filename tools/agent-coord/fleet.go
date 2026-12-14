package main

// Multi-machine fleet aggregation for agent-coord.
//
// Collects status, token/cost usage (grouped, 30-day daily sparklines, and
// per-repo totals), live sessions, and cached quotas across local and remote
// SSH peers in parallel. Each remote host is queried with a single batched SSH
// invocation bounded by a 6s per-host context timeout so an offline machine
// never stalls the CLI or TUI.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	// DefaultFleetTimeout bounds each remote host's batched SSH probe.
	DefaultFleetTimeout = 6 * time.Second
	// DefaultFleetCacheTTL is the default in-memory TTL for FleetCache.
	DefaultFleetCacheTTL = 30 * time.Second
	// fleetDailyWindowSec is the rolling window used for fleet daily sparklines.
	fleetDailyWindowSec = 30 * 86400.0
)

var (
	// defaultFleetConfigFile snapshots ConfigFile at init so fleetConfigPath
	// can detect test overrides via setConst(t, &ConfigFile, ...).
	defaultFleetConfigFile = ConfigFile

	// fleetSSHRunFn executes a command on a remote SSH host. Replaceable in tests.
	fleetSSHRunFn = defaultFleetSSHRun
	// fleetHostnameFn returns the local hostname. Replaceable in tests.
	fleetHostnameFn = defaultFleetHostname
	// fleetLocalCollectFn collects the local host's fleet slice. Replaceable in tests.
	fleetLocalCollectFn = collectLocalFleetHost

	fleetHostnameCacheMu  sync.RWMutex
	fleetHostnameCached   string
	fleetHostnameCachedOK bool

	fleetConfigHostsMu    sync.RWMutex
	fleetConfigHostsCache fleetConfigHostsCacheEntry
)

type fleetConfigHostsCacheEntry struct {
	path         string
	valid        bool
	modTimeNano  int64
	size         int64
	hosts        []string
	includeLocal bool
}

func defaultFleetHostname() (string, error) {
	fleetHostnameCacheMu.RLock()
	if fleetHostnameCachedOK {
		h := fleetHostnameCached
		fleetHostnameCacheMu.RUnlock()
		return h, nil
	}
	fleetHostnameCacheMu.RUnlock()

	h, err := os.Hostname()
	if err != nil {
		return "", err
	}
	fleetHostnameCacheMu.Lock()
	fleetHostnameCached = h
	fleetHostnameCachedOK = true
	fleetHostnameCacheMu.Unlock()
	return h, nil
}

func resetFleetHostnameCache() {
	fleetHostnameCacheMu.Lock()
	fleetHostnameCached = ""
	fleetHostnameCachedOK = false
	fleetHostnameCacheMu.Unlock()
}

func resetFleetConfigHostsCache() {
	fleetConfigHostsMu.Lock()
	fleetConfigHostsCache = fleetConfigHostsCacheEntry{}
	fleetConfigHostsMu.Unlock()
}

// FleetHostSummary summarizes reachability, capacity, sessions, and usage for
// one machine in the fleet.
type FleetHostSummary struct {
	Host            string   `json:"host"`
	Local           bool     `json:"local,omitempty"`
	Online          bool     `json:"online"`
	Error           string   `json:"error,omitempty"`
	LatencyMS       int64    `json:"latency_ms"`
	ActiveSessions  int      `json:"active_sessions"`
	WorkingSessions int      `json:"working_sessions"`
	TotalTokens     int64    `json:"total_tokens"`
	TotalTurns      int64    `json:"total_turns"`
	TotalCost       *float64 `json:"total_cost,omitempty"`
	CapacityCores   float64  `json:"capacity_cores,omitempty"`
	FreeCores       float64  `json:"free_cores,omitempty"`
	CapacityMem     int64    `json:"capacity_mem,omitempty"`
	FreeMem         int64    `json:"free_mem,omitempty"`
	FetchedAt       int64    `json:"fetched_at"`
}

// FleetLiveSession associates a live coding-agent session with its host.
type FleetLiveSession struct {
	LiveAgentSession
	Host string `json:"host"`
}

// FleetSnapshot is the merged multi-machine view across all discovered hosts.
type FleetSnapshot struct {
	FetchedAt    int64                  `json:"fetched_at"`
	SinceSec     float64                `json:"since_seconds"`
	By           string                 `json:"by"`
	AgentFilter  string                 `json:"agent_filter,omitempty"`
	Hosts        []FleetHostSummary     `json:"hosts"`
	Usage        UsageReport            `json:"usage"`
	Daily        []UsageRow             `json:"daily,omitempty"`
	ByRepo       []UsageRow             `json:"by_repo,omitempty"`
	Live         []FleetLiveSession     `json:"live,omitempty"`
	Quotas       []AccountQuota         `json:"quotas,omitempty"`
	PerHostUsage map[string]UsageReport `json:"per_host_usage,omitempty"`
}

// FleetOptions configures CollectFleet and FleetCache lookups.
type FleetOptions struct {
	Hosts         []string      // optional pre-resolved host list
	ExplicitHosts string        // raw comma-separated --hosts value
	SinceSec      float64       // usage window in seconds (default 7d)
	By            string        // grouping: agent, model, repo, day (default agent)
	AgentFilter   string        // optional agent kind filter
	Timeout       time.Duration // per-host timeout (default DefaultFleetTimeout)
	LocalScan     bool          // pass --local to remote agent-coord usage calls
	LocalTracker  *UsageTracker // optional tracker to reuse for local collection
	Now           int64         // unix timestamp; 0 uses int64(nowFn())
}

// ---------------------------------------------------------------- host discovery

func fleetConfigPath() string {
	if v := strings.TrimSpace(os.Getenv("AGENT_COORD_CONFIG")); v != "" {
		return v
	}
	if ConfigFile != "" && ConfigFile != defaultFleetConfigFile {
		return ConfigFile
	}
	return configFile()
}

// LocalHostLabel returns a concise human-readable name for the local machine.
func LocalHostLabel() string {
	h, err := fleetHostnameFn()
	if err != nil {
		return "local"
	}
	h = strings.TrimSpace(h)
	if h == "" {
		return "local"
	}
	if short, _, ok := strings.Cut(h, "."); ok && short != "" {
		return short
	}
	return h
}

// IsLocalFleetHost reports whether host refers to the current machine.
func IsLocalFleetHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return false
	}
	switch h {
	case "local", "localhost", "127.0.0.1", "::1":
		return true
	}
	localFull, err := fleetHostnameFn()
	if err != nil {
		return false
	}
	localFull = strings.ToLower(strings.TrimSpace(localFull))
	if localFull == "" {
		return false
	}
	if h == localFull {
		return true
	}
	if short, _, ok := strings.Cut(localFull, "."); ok && short != "" && h == short {
		return true
	}
	return false
}

// HasRemoteFleetHosts reports whether hosts contains at least one non-local SSH peer.
func HasRemoteFleetHosts(hosts []string) bool {
	for _, h := range hosts {
		if strings.TrimSpace(h) != "" && !IsLocalFleetHost(h) {
			return true
		}
	}
	return false
}

func normalizeFleetHostList(raw []string, ensureLocal bool) []string {
	var out []string
	seen := map[string]bool{}
	hasLocal := false
	for _, item := range raw {
		h := strings.TrimSpace(item)
		if h == "" {
			continue
		}
		if IsLocalFleetHost(h) {
			if !seen["local"] {
				seen["local"] = true
				hasLocal = true
				out = append(out, "local")
			}
			continue
		}
		key := strings.ToLower(h)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, h)
	}
	if ensureLocal && !hasLocal {
		out = append([]string{"local"}, out...)
	}
	return out
}

// DiscoverFleetHosts resolves the deduplicated list of fleet hosts.
//
// Precedence:
//  1. Explicit comma-separated --hosts value (preserves caller selection; local
//     aliases and current hostname normalize to "local").
//  2. AGENT_COORD_FLEET_HOSTS environment variable (comma-separated peers).
//  3. Configured hosts from config.toml:
//     - [fleet] hosts = [...] / peers = [...] (optional include_local = false)
//     - top-level hosts = [...] / fleet_hosts = [...]
//     - [hosts] hosts/peers/list = [...] or [hosts.<name>] tables
//
// When reading peer hosts from config or env, "local" is prepended unless
// already listed or explicitly disabled via [fleet] include_local = false.
// When no hosts are configured, returns []string{"local"}.
func DiscoverFleetHosts(_ *ElasticConfig, explicit string) []string {
	if strings.TrimSpace(explicit) != "" {
		parts := strings.Split(explicit, ",")
		return normalizeFleetHostList(parts, false)
	}
	if envHosts := strings.TrimSpace(os.Getenv("AGENT_COORD_FLEET_HOSTS")); envHosts != "" {
		parts := strings.Split(envHosts, ",")
		return normalizeFleetHostList(parts, true)
	}
	cfgHosts, includeLocal := readFleetHostsFromConfig(fleetConfigPath())
	if len(cfgHosts) == 0 {
		return []string{"local"}
	}
	return normalizeFleetHostList(cfgHosts, includeLocal)
}

func readFleetHostsFromConfig(path string) ([]string, bool) {
	includeLocal := true
	if path == "" {
		return nil, includeLocal
	}
	fi, err := os.Stat(path)
	if err != nil {
		return nil, includeLocal
	}
	modNano := fi.ModTime().UnixNano()
	size := fi.Size()

	fleetConfigHostsMu.RLock()
	if fleetConfigHostsCache.valid &&
		fleetConfigHostsCache.path == path &&
		fleetConfigHostsCache.modTimeNano == modNano &&
		fleetConfigHostsCache.size == size {
		hosts := fleetConfigHostsCache.hosts
		inc := fleetConfigHostsCache.includeLocal
		fleetConfigHostsMu.RUnlock()
		return hosts, inc
	}
	fleetConfigHostsMu.RUnlock()

	text, err := os.ReadFile(path)
	if err != nil {
		return nil, includeLocal
	}
	data, err := parseTOML(string(text))
	if err != nil || data == nil {
		return nil, includeLocal
	}
	var found []string
	appendList := func(v any) {
		if list, ok := stringList(v); ok {
			found = append(found, list...)
		}
	}

	// [fleet] table: hosts / peers / include_local
	if raw, ok := data["fleet"]; ok {
		if tbl, ok := raw.(map[string]any); ok {
			if inc, ok := tbl["include_local"].(bool); ok {
				includeLocal = inc
			}
			appendList(tbl["hosts"])
			appendList(tbl["peers"])
		}
	}

	// Top-level hosts = [...] or [hosts] table
	if raw, ok := data["hosts"]; ok {
		switch x := raw.(type) {
		case []any:
			appendList(x)
		case map[string]any:
			if inc, ok := x["include_local"].(bool); ok {
				includeLocal = inc
			}
			appendList(x["hosts"])
			appendList(x["peers"])
			appendList(x["list"])
			for _, name := range sortedKeys(x) {
				if name == "hosts" || name == "peers" || name == "list" || name == "include_local" {
					continue
				}
				entry, ok := x[name].(map[string]any)
				if !ok {
					continue
				}
				if enabled, ok := entry["enabled"].(bool); ok && !enabled {
					continue
				}
				target := name
				if sshTarget, ok := entry["ssh"].(string); ok && strings.TrimSpace(sshTarget) != "" {
					target = strings.TrimSpace(sshTarget)
				}
				found = append(found, target)
			}
		}
	}

	// Optional top-level fleet_hosts = [...]
	if raw, ok := data["fleet_hosts"]; ok {
		appendList(raw)
	}

	fleetConfigHostsMu.Lock()
	fleetConfigHostsCache = fleetConfigHostsCacheEntry{
		path:         path,
		valid:        true,
		modTimeNano:  modNano,
		size:         size,
		hosts:        found,
		includeLocal: includeLocal,
	}
	fleetConfigHostsMu.Unlock()
	return found, includeLocal
}

// ---------------------------------------------------------------- SSH transport

func defaultFleetSSHRun(ctx context.Context, host string, args ...string) ([]byte, error) {
	sshArgs := make([]string, 0, 5+len(args))
	sshArgs = append(sshArgs, "-o", "BatchMode=yes", "-o", "ConnectTimeout=3", host)
	sshArgs = append(sshArgs, args...)
	cmd := exec.CommandContext(ctx, "ssh", sshArgs...)
	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf
	err := cmd.Run()
	if err != nil {
		if ctx.Err() != nil {
			return stdoutBuf.Bytes(), ctx.Err()
		}
		errMsg := strings.TrimSpace(stderrBuf.String())
		if errMsg != "" {
			if first, _, ok := strings.Cut(errMsg, "\n"); ok {
				errMsg = strings.TrimSpace(first)
			}
			return stdoutBuf.Bytes(), errors.New(errMsg)
		}
		return stdoutBuf.Bytes(), err
	}
	return stdoutBuf.Bytes(), nil
}

func formatFleetDurationArg(sinceSec float64) string {
	secs := int64(math.Round(sinceSec))
	if secs <= 0 {
		return "7d"
	}
	if secs%86400 == 0 {
		return fmt.Sprintf("%dd", secs/86400)
	}
	if secs%3600 == 0 {
		return fmt.Sprintf("%dh", secs/3600)
	}
	return fmt.Sprintf("%ds", secs)
}

func normalizeFleetBy(by string) string {
	switch strings.ToLower(strings.TrimSpace(by)) {
	case "model", "repo", "day":
		return strings.ToLower(strings.TrimSpace(by))
	default:
		return "agent"
	}
}

func buildFleetRemoteScript(sinceSec float64, by, agentFilter string, localScan bool) string {
	queryBy := normalizeFleetBy(by)
	sinceArg := formatFleetDurationArg(sinceSec)
	dailyArg := formatFleetDurationArg(fleetDailyWindowSec)

	extraArgs := ""
	if localScan {
		extraArgs += " --local"
	}
	if fa := strings.TrimSpace(agentFilter); fa != "" {
		extraArgs += " --agent " + sshQuote(fa)
	}

	var sb strings.Builder
	sb.WriteString(`PATH="$HOME/.local/bin:$PATH"; `)
	sb.WriteString(`command -v agent-coord >/dev/null 2>&1 || { echo "agent-coord not found" >&2; exit 127; }; `)
	sb.WriteString(`_ac_j() { _o=$("$@" 2>/dev/null); case "$_o" in \{*|\[*) printf '%s' "$_o" ;; *) printf 'null' ;; esac; }; `)
	sb.WriteString(`st=$(_ac_j agent-coord status --json); `)
	fmt.Fprintf(&sb, `us=$(_ac_j agent-coord usage%s --live --since %s --by %s --json); `,
		extraArgs, sshQuote(sinceArg), sshQuote(queryBy))
	if queryBy == "day" && int64(math.Round(sinceSec)) == int64(fleetDailyWindowSec) {
		sb.WriteString(`dy="$us"; `)
	} else {
		fmt.Fprintf(&sb, `dy=$(_ac_j agent-coord usage%s --since %s --by day --json); `,
			extraArgs, sshQuote(dailyArg))
	}
	if queryBy == "repo" {
		sb.WriteString(`rp="$us"; `)
	} else {
		fmt.Fprintf(&sb, `rp=$(_ac_j agent-coord usage%s --since %s --by repo --json); `,
			extraArgs, sshQuote(sinceArg))
	}
	sb.WriteString(`qt=$(_ac_j agent-coord quota --cached --json); `)
	sb.WriteString(`printf '{"status":%s,"usage":%s,"daily":%s,"repos":%s,"quotas":%s}\n' "$st" "$us" "$dy" "$rp" "$qt"`)
	return sb.String()
}

// ---------------------------------------------------------------- per-host collection

type fleetRemotePayload struct {
	Status map[string]any  `json:"status"`
	Usage  *UsageReport    `json:"usage"`
	Daily  json.RawMessage `json:"daily"`
	Repos  json.RawMessage `json:"repos"`
	Quotas json.RawMessage `json:"quotas"`
}

type fleetHostQuotas struct {
	host   string
	local  bool
	quotas []AccountQuota
}

type fleetHostResult struct {
	summary FleetHostSummary
	usage   *UsageReport
	daily   []UsageRow
	repos   []UsageRow
	live    []FleetLiveSession
	quotas  []AccountQuota
}

func parseFleetRemotePayload(raw []byte) (*fleetRemotePayload, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("empty response")
	}
	var payload fleetRemotePayload
	if err := json.Unmarshal(trimmed, &payload); err == nil {
		return &payload, nil
	}
	// Tolerate noisy shell login banners by scanning for the JSON payload.
	if idx := bytes.Index(trimmed, []byte(`{"status":`)); idx >= 0 {
		if err := json.Unmarshal(trimmed[idx:], &payload); err == nil {
			return &payload, nil
		}
	}
	if start, end := bytes.IndexByte(trimmed, '{'), bytes.LastIndexByte(trimmed, '}'); start >= 0 && end > start {
		if err := json.Unmarshal(trimmed[start:end+1], &payload); err == nil {
			return &payload, nil
		}
	}
	return nil, errors.New("invalid JSON payload from remote host")
}

func parseUsageRowsJSON(raw json.RawMessage) []UsageRow {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] == '[' {
		var rows []UsageRow
		if json.Unmarshal(trimmed, &rows) == nil {
			return rows
		}
		return nil
	}
	var rep UsageReport
	if json.Unmarshal(trimmed, &rep) == nil {
		return rep.Rows
	}
	return nil
}

func parseQuotasJSON(raw json.RawMessage) []AccountQuota {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] == '[' {
		var accounts []AccountQuota
		if json.Unmarshal(trimmed, &accounts) == nil {
			return accounts
		}
		return nil
	}
	var rep QuotaReport
	if json.Unmarshal(trimmed, &rep) == nil {
		return rep.Accounts
	}
	return nil
}

func populateSummaryFromStatus(s *FleetHostSummary, status map[string]any) {
	if status == nil {
		return
	}
	if capMap, ok := status["capacity"].(map[string]any); ok {
		s.CapacityCores = fv(capMap["cores"])
		s.CapacityMem = int64(fv(capMap["mem"]))
	}
	if freeMap, ok := status["free"].(map[string]any); ok {
		s.FreeCores = fv(freeMap["cores"])
		s.FreeMem = int64(fv(freeMap["mem"]))
	}
}

func populateSummaryFromUsage(s *FleetHostSummary, hostLabel string, rep *UsageReport) []FleetLiveSession {
	if rep == nil {
		return nil
	}
	s.TotalTokens = rep.Totals.Total
	s.TotalTurns = rep.Totals.Turns
	if rep.Totals.Cost != nil {
		c := *rep.Totals.Cost
		s.TotalCost = &c
	}
	var live []FleetLiveSession
	for _, sess := range rep.Live {
		switch sess.State {
		case "working":
			s.WorkingSessions++
			s.ActiveSessions++
		case "idle", "active":
			s.ActiveSessions++
		}
		live = append(live, FleetLiveSession{
			LiveAgentSession: sess,
			Host:             hostLabel,
		})
	}
	return live
}

func collectLocalFleetHost(_ context.Context, cfg *ElasticConfig, opts FleetOptions, now int64) fleetHostResult {
	start := time.Now()
	hostLabel := LocalHostLabel()
	sinceSec := opts.SinceSec
	if sinceSec <= 0 {
		sinceSec = 7 * 86400
	}
	queryBy := normalizeFleetBy(opts.By)

	res := fleetHostResult{
		summary: FleetHostSummary{
			Host:      hostLabel,
			Local:     true,
			Online:    true,
			FetchedAt: now,
		},
	}

	if st, err := callFn(map[string]any{"op": "status"}, "", 2, false); err == nil && st != nil && st["error"] == nil {
		populateSummaryFromStatus(&res.summary, st)
	}

	tr := opts.LocalTracker
	if tr == nil {
		tr = newUsageTracker(UsageOptions{})
	}
	tr.Scan(now)
	rep := tr.Query(sinceSec, queryBy, opts.AgentFilter, true, now)
	res.usage = &rep
	res.live = populateSummaryFromUsage(&res.summary, hostLabel, &rep)

	if queryBy == "day" && int64(math.Round(sinceSec)) == int64(fleetDailyWindowSec) {
		res.daily = append([]UsageRow(nil), rep.Rows...)
	} else {
		res.daily = tr.Query(fleetDailyWindowSec, "day", opts.AgentFilter, false, now).Rows
	}
	if queryBy == "repo" {
		res.repos = append([]UsageRow(nil), rep.Rows...)
	} else {
		res.repos = tr.Query(sinceSec, "repo", opts.AgentFilter, false, now).Rows
	}

	qRep := collectQuotas(cfg, "", false, true, nil, now)
	for _, q := range qRep.Accounts {
		if q.FetchedAt == 0 && q.Status == "unavailable" {
			continue
		}
		res.quotas = append(res.quotas, q)
	}

	res.summary.LatencyMS = time.Since(start).Milliseconds()
	return res
}

func collectRemoteFleetHost(ctx context.Context, host string, opts FleetOptions, now int64) fleetHostResult {
	start := time.Now()
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultFleetTimeout
	}
	hostCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	sinceSec := opts.SinceSec
	if sinceSec <= 0 {
		sinceSec = 7 * 86400
	}
	script := buildFleetRemoteScript(sinceSec, opts.By, opts.AgentFilter, opts.LocalScan)
	raw, err := fleetSSHRunFn(hostCtx, host, script)
	latency := time.Since(start).Milliseconds()

	res := fleetHostResult{
		summary: FleetHostSummary{
			Host:      host,
			Local:     false,
			LatencyMS: latency,
			FetchedAt: now,
		},
	}

	payload, parseErr := parseFleetRemotePayload(raw)
	if parseErr != nil {
		if err != nil {
			res.summary.Error = err.Error()
		} else {
			res.summary.Error = parseErr.Error()
		}
		return res
	}

	dailyRows := parseUsageRowsJSON(payload.Daily)
	repoRows := parseUsageRowsJSON(payload.Repos)
	quotas := parseQuotasJSON(payload.Quotas)

	hasAny := payload.Status != nil || payload.Usage != nil || len(dailyRows) > 0 || len(repoRows) > 0 || len(quotas) > 0
	if !hasAny {
		if err != nil {
			res.summary.Error = err.Error()
		} else {
			res.summary.Error = "no data returned from agent-coord"
		}
		return res
	}

	res.summary.Online = true
	populateSummaryFromStatus(&res.summary, payload.Status)
	if payload.Usage != nil {
		res.usage = payload.Usage
		res.live = populateSummaryFromUsage(&res.summary, host, payload.Usage)
	}
	res.daily = dailyRows
	res.repos = repoRows
	res.quotas = quotas
	return res
}

// ---------------------------------------------------------------- merging

func addCostPtr(dst **float64, src *float64) {
	if src == nil {
		return
	}
	if *dst == nil {
		v := *src
		*dst = &v
		return
	}
	**dst += *src
}

// MergeFleetUsageRows combines usage rows across hosts by Key, summing all
// token, turn, and cost counters and preserving Unpriced flags.
// When sortByKey is true (e.g. daily sparklines), rows sort chronologically by
// Key ascending; otherwise rows sort by Total descending, then Key ascending.
func MergeFleetUsageRows(rowSets [][]UsageRow, sortByKey bool) []UsageRow {
	merged := map[string]*UsageRow{}
	for _, set := range rowSets {
		for _, r := range set {
			rowTotal := r.Total
			if rowTotal == 0 {
				rowTotal = r.Input + r.Output + r.CacheRead + r.CacheWrite
			}
			acc := merged[r.Key]
			if acc == nil {
				acc = &UsageRow{Key: r.Key}
				merged[r.Key] = acc
			}
			acc.Input += r.Input
			acc.Output += r.Output
			acc.CacheRead += r.CacheRead
			acc.CacheWrite += r.CacheWrite
			acc.Reasoning += r.Reasoning
			acc.Total += rowTotal
			acc.Turns += r.Turns
			addCostPtr(&acc.Cost, r.Cost)
			if r.Unpriced || (r.Cost == nil && rowTotal > 0) {
				acc.Unpriced = true
			}
		}
	}
	out := make([]UsageRow, 0, len(merged))
	for _, r := range merged {
		out = append(out, *r)
	}
	if sortByKey {
		sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	} else {
		sort.Slice(out, func(i, j int) bool {
			if out[i].Total != out[j].Total {
				return out[i].Total > out[j].Total
			}
			return out[i].Key < out[j].Key
		})
	}
	return out
}

// MergeFleetUsage merges per-host UsageReports into one fleet-wide UsageReport.
func MergeFleetUsage(perHost map[string]UsageReport, sinceSec float64, by, agentFilter string, fetchedAt int64) UsageReport {
	queryBy := normalizeFleetBy(by)
	hosts := sortedKeys(perHost)

	rowSets := make([][]UsageRow, 0, len(hosts))
	unpricedModelSet := map[string]bool{}
	anyTotalsUnpriced := false
	for _, h := range hosts {
		rep := perHost[h]
		rowSets = append(rowSets, rep.Rows)
		if rep.Totals.Unpriced {
			anyTotalsUnpriced = true
		}
		for _, m := range rep.UnpricedModels {
			if m = strings.TrimSpace(m); m != "" {
				unpricedModelSet[m] = true
			}
		}
	}

	rows := MergeFleetUsageRows(rowSets, queryBy == "day")
	totals := UsageRow{Key: "total", Unpriced: anyTotalsUnpriced}
	for _, r := range rows {
		totals.Input += r.Input
		totals.Output += r.Output
		totals.CacheRead += r.CacheRead
		totals.CacheWrite += r.CacheWrite
		totals.Reasoning += r.Reasoning
		totals.Total += r.Total
		totals.Turns += r.Turns
		addCostPtr(&totals.Cost, r.Cost)
		if r.Unpriced {
			totals.Unpriced = true
		}
	}

	unpricedModels := make([]string, 0, len(unpricedModelSet))
	for m := range unpricedModelSet {
		unpricedModels = append(unpricedModels, m)
	}
	sort.Strings(unpricedModels)

	return UsageReport{
		SinceSec:       sinceSec,
		By:             queryBy,
		AgentFilter:    strings.TrimSpace(agentFilter),
		Rows:           rows,
		Totals:         totals,
		UnpricedModels: unpricedModels,
		ScannedAt:      fetchedAt,
	}
}

func fleetLiveStateRank(state string) int {
	switch state {
	case "working":
		return 0
	case "idle", "active":
		return 1
	case "recent":
		return 2
	default:
		return 3
	}
}

// MergeFleetLive sorts live sessions across all hosts by state
// (working > idle > recent), then total tokens descending, then recency.
func MergeFleetLive(sessions []FleetLiveSession) []FleetLiveSession {
	if len(sessions) == 0 {
		return nil
	}
	out := make([]FleetLiveSession, len(sessions))
	copy(out, sessions)
	sort.Slice(out, func(i, j int) bool {
		ri, rj := fleetLiveStateRank(out[i].State), fleetLiveStateRank(out[j].State)
		if ri != rj {
			return ri < rj
		}
		ti, tj := out[i].Usage.Total(), out[j].Usage.Total()
		if ti != tj {
			return ti > tj
		}
		if out[i].LastTS != out[j].LastTS {
			return out[i].LastTS > out[j].LastTS
		}
		if out[i].Host != out[j].Host {
			return out[i].Host < out[j].Host
		}
		return out[i].Session < out[j].Session
	})
	return out
}

func fleetQuotaQuality(q AccountQuota) int {
	isErr := strings.TrimSpace(q.Error) != "" || q.Status == "unavailable"
	if !isErr {
		if len(q.Windows) > 0 {
			return 3
		}
		return 2
	}
	if q.FetchedAt > 0 {
		return 1
	}
	return 0
}

func cloneAccountQuota(q AccountQuota) AccountQuota {
	cp := q
	if len(q.Windows) > 0 {
		cp.Windows = append([]QuotaWindow(nil), q.Windows...)
	}
	if len(q.Breakdown) > 0 {
		cp.Breakdown = append([]QuotaBreakdown(nil), q.Breakdown...)
	}
	if q.Payable != nil {
		p := *q.Payable
		if q.Payable.LimitUSD != nil {
			v := *q.Payable.LimitUSD
			p.LimitUSD = &v
		}
		if q.Payable.ReserveUSD != nil {
			v := *q.Payable.ReserveUSD
			p.ReserveUSD = &v
		}
		cp.Payable = &p
	}
	if q.ResetCredits != nil {
		rc := *q.ResetCredits
		cp.ResetCredits = &rc
	}
	return cp
}

func fleetProviderOrder(provider string) int {
	p := strings.ToLower(strings.TrimSpace(provider))
	for i, known := range DefaultQuotaProviders {
		if p == known {
			return i
		}
	}
	return len(DefaultQuotaProviders)
}

// shortFleetHost normalizes SSH specs like "mac@lin-omarchy.taile584c3.ts.net"
// to a crisp display label ("lin-omarchy") without mutating connection targets.
func shortFleetHost(host string) string {
	h := strings.TrimSpace(host)
	if idx := strings.LastIndex(h, "@"); idx >= 0 && idx+1 < len(h) {
		h = h[idx+1:]
	}
	if idx := strings.IndexByte(h, '.'); idx > 0 {
		h = h[:idx]
	}
	return h
}

// MergeFleetQuotas deduplicates account quotas across hosts by (Provider, Account)
// when Account is known, preferring non-error entries with quota windows and the
// freshest FetchedAt. When Account is empty (e.g. providers whose probe cannot
// determine user identity), host and account name are retained so distinct hosts
// or configured accounts never collapse into one entry. Remote winners have their
// Source annotated with "@<host>".
func MergeFleetQuotas(byHost []fleetHostQuotas) []AccountQuota {
	type quotaKey struct {
		provider string
		account  string
		host     string
		name     string
		local    bool
	}
	type winner struct {
		quota   AccountQuota
		host    string
		local   bool
		quality int
	}
	best := map[quotaKey]winner{}
	for _, entry := range byHost {
		for _, q := range entry.quotas {
			prov := strings.ToLower(strings.TrimSpace(q.Provider))
			if prov == "" {
				prov = strings.ToLower(strings.TrimSpace(q.Name))
			}
			acct := strings.ToLower(strings.TrimSpace(q.Account))
			key := quotaKey{
				provider: prov,
				account:  acct,
			}
			if acct == "" {
				key.host = strings.ToLower(strings.TrimSpace(entry.host))
				key.name = strings.ToLower(strings.TrimSpace(q.Name))
				key.local = entry.local
			}
			qual := fleetQuotaQuality(q)
			cur, exists := best[key]
			better := !exists ||
				qual > cur.quality ||
				(qual == cur.quality && q.FetchedAt > cur.quota.FetchedAt) ||
				(qual == cur.quality && q.FetchedAt == cur.quota.FetchedAt && entry.local && !cur.local)
			if better {
				best[key] = winner{
					quota:   cloneAccountQuota(q),
					host:    entry.host,
					local:   entry.local,
					quality: qual,
				}
			}
		}
	}
	if len(best) == 0 {
		return nil
	}
	out := make([]AccountQuota, 0, len(best))
	for _, w := range best {
		q := w.quota
		if !w.local && w.host != "" {
			short := shortFleetHost(w.host)
			if q.Source == "" {
				q.Source = "@" + short
			} else if !strings.Contains(q.Source, "@") {
				q.Source = q.Source + "@" + short
			}
		}
		out = append(out, q)
	}
	sort.Slice(out, func(i, j int) bool {
		pi, pj := fleetProviderOrder(out[i].Provider), fleetProviderOrder(out[j].Provider)
		if pi != pj {
			return pi < pj
		}
		if out[i].Provider != out[j].Provider {
			return out[i].Provider < out[j].Provider
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		if out[i].Account != out[j].Account {
			return out[i].Account < out[j].Account
		}
		return out[i].Source < out[j].Source
	})
	return out
}

// ---------------------------------------------------------------- collector

// CollectFleet probes all configured (or explicit) hosts in parallel and merges
// their usage, daily sparklines, repo totals, live sessions, and quotas.
func CollectFleet(ctx context.Context, cfg *ElasticConfig, opts FleetOptions) FleetSnapshot {
	if ctx == nil {
		ctx = context.Background()
	}
	now := opts.Now
	if now <= 0 {
		now = int64(nowFn())
	}
	sinceSec := opts.SinceSec
	if sinceSec <= 0 {
		sinceSec = 7 * 86400
	}
	queryBy := normalizeFleetBy(opts.By)
	opts.SinceSec = sinceSec
	opts.By = queryBy

	hosts := opts.Hosts
	if len(hosts) == 0 {
		hosts = DiscoverFleetHosts(cfg, opts.ExplicitHosts)
	} else {
		hosts = normalizeFleetHostList(hosts, false)
	}

	results := make([]fleetHostResult, len(hosts))
	var wg sync.WaitGroup
	for i, host := range hosts {
		wg.Add(1)
		go func(idx int, h string) {
			defer wg.Done()
			if IsLocalFleetHost(h) {
				results[idx] = fleetLocalCollectFn(ctx, cfg, opts, now)
			} else {
				results[idx] = collectRemoteFleetHost(ctx, h, opts, now)
			}
		}(i, host)
	}
	wg.Wait()

	snap := FleetSnapshot{
		FetchedAt:    now,
		SinceSec:     sinceSec,
		By:           queryBy,
		AgentFilter:  strings.TrimSpace(opts.AgentFilter),
		Hosts:        make([]FleetHostSummary, 0, len(results)),
		PerHostUsage: map[string]UsageReport{},
	}

	var dailySets [][]UsageRow
	var repoSets [][]UsageRow
	var allLive []FleetLiveSession
	var quotaSets []fleetHostQuotas

	for _, r := range results {
		snap.Hosts = append(snap.Hosts, r.summary)
		if !r.summary.Online {
			continue
		}
		if r.usage != nil {
			snap.PerHostUsage[r.summary.Host] = *r.usage
		}
		if len(r.daily) > 0 {
			dailySets = append(dailySets, r.daily)
		}
		if len(r.repos) > 0 {
			repoSets = append(repoSets, r.repos)
		}
		if len(r.live) > 0 {
			allLive = append(allLive, r.live...)
		}
		if len(r.quotas) > 0 {
			quotaSets = append(quotaSets, fleetHostQuotas{
				host:   r.summary.Host,
				local:  r.summary.Local,
				quotas: r.quotas,
			})
		}
	}

	snap.Usage = MergeFleetUsage(snap.PerHostUsage, sinceSec, queryBy, opts.AgentFilter, now)
	snap.Daily = MergeFleetUsageRows(dailySets, true)
	snap.ByRepo = MergeFleetUsageRows(repoSets, false)
	snap.Live = MergeFleetLive(allLive)
	if len(snap.Live) > 0 {
		plain := make([]LiveAgentSession, len(snap.Live))
		for i, ls := range snap.Live {
			plain[i] = ls.LiveAgentSession
		}
		snap.Usage.Live = plain
	}
	snap.Quotas = MergeFleetQuotas(quotaSets)
	return snap
}

// ---------------------------------------------------------------- TTL cache

type fleetCacheEntry struct {
	snap      FleetSnapshot
	fetchedAt time.Time
}

type fleetFlight struct {
	done    chan struct{}
	snap    FleetSnapshot
	gen     uint64
	cancel  context.CancelFunc
	waiters int
}

// FleetCache is a thread-safe in-memory TTL cache around CollectFleet with
// per-key singleflight deduplication and expired-entry eviction so TUI
// navigation and concurrent callers never stampede SSH probes.
type FleetCache struct {
	mu       sync.Mutex
	ttl      time.Duration
	now      func() time.Time
	gen      uint64
	entries  map[string]fleetCacheEntry
	inflight map[string]*fleetFlight
}

// NewFleetCache constructs a FleetCache with the given TTL (default 30s).
func NewFleetCache(ttl time.Duration) *FleetCache {
	if ttl <= 0 {
		ttl = DefaultFleetCacheTTL
	}
	return &FleetCache{
		ttl:      ttl,
		now:      time.Now,
		entries:  map[string]fleetCacheEntry{},
		inflight: map[string]*fleetFlight{},
	}
}

// TTL returns the configured cache lifetime.
func (c *FleetCache) TTL() time.Duration {
	return c.ttl
}

func fleetCacheKeyAndHosts(cfg *ElasticConfig, opts FleetOptions) (string, []string) {
	hosts := opts.Hosts
	if len(hosts) == 0 {
		hosts = DiscoverFleetHosts(cfg, opts.ExplicitHosts)
	} else {
		hosts = normalizeFleetHostList(hosts, false)
	}
	sinceSec := opts.SinceSec
	if sinceSec <= 0 {
		sinceSec = 7 * 86400
	}
	key := fmt.Sprintf("%s|%d|%s|%s|%v",
		strings.Join(hosts, ","),
		int64(math.Round(sinceSec)),
		normalizeFleetBy(opts.By),
		strings.ToLower(strings.TrimSpace(opts.AgentFilter)),
		opts.LocalScan,
	)
	return key, hosts
}

func fleetCacheKey(cfg *ElasticConfig, opts FleetOptions) string {
	key, _ := fleetCacheKeyAndHosts(cfg, opts)
	return key
}

func (c *FleetCache) evictExpiredLocked(now time.Time) {
	for k, e := range c.entries {
		if now.Sub(e.fetchedAt) >= c.ttl {
			delete(c.entries, k)
		}
	}
}

// Peek returns a cached snapshot if present and still fresh, without blocking
// on network or SSH I/O.
func (c *FleetCache) Peek(cfg *ElasticConfig, opts FleetOptions) (FleetSnapshot, bool) {
	if c == nil {
		return FleetSnapshot{}, false
	}
	key := fleetCacheKey(cfg, opts)
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return FleetSnapshot{}, false
	}
	if c.now().Sub(entry.fetchedAt) >= c.ttl {
		delete(c.entries, key)
		return FleetSnapshot{}, false
	}
	return entry.snap, true
}

// Get returns a fresh cached FleetSnapshot or collects a new one on cache miss,
// deduplicating concurrent misses for the same key via singleflight.
func (c *FleetCache) Get(ctx context.Context, cfg *ElasticConfig, opts FleetOptions) FleetSnapshot {
	if c == nil {
		return CollectFleet(ctx, cfg, opts)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	key, hosts := fleetCacheKeyAndHosts(cfg, opts)
	c.mu.Lock()
	now := c.now()
	if entry, ok := c.entries[key]; ok {
		if now.Sub(entry.fetchedAt) < c.ttl {
			snap := entry.snap
			c.mu.Unlock()
			return snap
		}
		delete(c.entries, key)
	}
	if ctx.Err() != nil {
		c.mu.Unlock()
		return FleetSnapshot{}
	}
	if c.inflight == nil {
		c.inflight = map[string]*fleetFlight{}
	}
	if f, ok := c.inflight[key]; ok {
		f.waiters++
		c.mu.Unlock()
		return c.waitFlight(ctx, key, f)
	}

	startGen := c.gen
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultFleetTimeout
	}
	flightCtx, flightCancel := context.WithTimeout(context.Background(), timeout+2*time.Second)
	f := &fleetFlight{
		done:    make(chan struct{}),
		gen:     startGen,
		cancel:  flightCancel,
		waiters: 1,
	}
	c.inflight[key] = f
	c.mu.Unlock()

	callOpts := opts
	callOpts.Hosts = hosts
	go func() {
		defer flightCancel()
		snap := CollectFleet(flightCtx, cfg, callOpts)
		f.snap = snap

		c.mu.Lock()
		if cur, ok := c.inflight[key]; ok && cur == f {
			delete(c.inflight, key)
		}
		if c.gen == startGen && flightCtx.Err() == nil {
			nowDone := c.now()
			c.evictExpiredLocked(nowDone)
			c.entries[key] = fleetCacheEntry{snap: snap, fetchedAt: nowDone}
		}
		c.mu.Unlock()
		close(f.done)
	}()

	return c.waitFlight(ctx, key, f)
}

func (c *FleetCache) waitFlight(ctx context.Context, key string, f *fleetFlight) FleetSnapshot {
	select {
	case <-f.done:
		return f.snap
	case <-ctx.Done():
		c.mu.Lock()
		f.waiters--
		if f.waiters == 0 {
			if cur, ok := c.inflight[key]; ok && cur == f {
				delete(c.inflight, key)
			}
			f.cancel()
		}
		c.mu.Unlock()
		return FleetSnapshot{}
	}
}

// Invalidate clears all cached snapshots (e.g. on manual 'r' refresh in TUI).
func (c *FleetCache) Invalidate() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.gen++
	c.entries = map[string]fleetCacheEntry{}
	c.inflight = map[string]*fleetFlight{}
	c.mu.Unlock()
}

// ---------------------------------------------------------------- formatting & CLI

// FormatFleetHostStrip formats a compact single-line host summary strip such as:
//
//	mahyar-pro-14 — 2 │ lin-big-omarchy — 0 │ lin-omarchy — 1
//
// Offline hosts appear as "<host> — off". When maxW > 0, the output is fitted
// within maxW runes, collapsing trailing hosts into "│ +N" when needed.
func FormatFleetHostStrip(snap FleetSnapshot, maxW int) string {
	if len(snap.Hosts) == 0 {
		return ""
	}
	segs := make([]string, len(snap.Hosts))
	for i, h := range snap.Hosts {
		lbl := shortFleetHost(h.Host)
		if h.Online {
			segs[i] = fmt.Sprintf("%s — %d", lbl, h.ActiveSessions)
		} else {
			segs[i] = fmt.Sprintf("%s — off", lbl)
		}
	}
	const sep = " │ "
	full := strings.Join(segs, sep)
	if maxW <= 0 || utf8.RuneCountInString(full) <= maxW {
		return full
	}

	// Fit as many complete host segments as possible, appending " │ +N" for the rest.
	var built strings.Builder
	for i, seg := range segs {
		rem := len(segs) - (i + 1)
		suffix := ""
		if rem > 0 {
			suffix = fmt.Sprintf("%s+%d", sep, rem)
		}
		candidate := seg
		if i > 0 {
			candidate = built.String() + sep + seg
		}
		if utf8.RuneCountInString(candidate+suffix) <= maxW {
			built.Reset()
			built.WriteString(candidate)
			continue
		}
		if i == 0 {
			return truncateRunes(full, maxW)
		}
		more := fmt.Sprintf("%s+%d", sep, len(segs)-i)
		if utf8.RuneCountInString(built.String()+more) <= maxW {
			return built.String() + more
		}
		return truncateRunes(built.String(), maxW)
	}
	return built.String()
}

// FormatFleetUsageTable renders a human-readable fleet report containing the
// host strip, per-host capacity/usage overview, and merged usage table.
func FormatFleetUsageTable(snap FleetSnapshot) string {
	var sb strings.Builder
	onlineCount := 0
	for _, h := range snap.Hosts {
		if h.Online {
			onlineCount++
		}
	}
	if strip := FormatFleetHostStrip(snap, 0); strip != "" {
		fmt.Fprintf(&sb, "fleet (%d/%d online): %s\n", onlineCount, len(snap.Hosts), strip)
	}
	if len(snap.Hosts) > 0 {
		fmt.Fprintf(&sb, "%-24s %-7s %4s %9s %7s %9s %9s %13s %7s\n",
			"HOST", "STATUS", "SESS", "TOTAL", "TURNS", "EST_COST", "CORES", "MEM", "LATENCY")
		for _, h := range snap.Hosts {
			name := shortFleetHost(h.Host)
			if h.Local {
				name += " *"
			}
			lat := fmt.Sprintf("%dms", h.LatencyMS)
			if !h.Online {
				line := fmt.Sprintf("%-24s %-7s %4s %9s %7s %9s %9s %13s %7s",
					truncateRunes(name, 24), "offline", "-", "-", "-", "-", "-", "-", lat)
				if h.Error != "" {
					line += "  " + h.Error
				}
				sb.WriteString(line + "\n")
				continue
			}
			coresStr := "-"
			if h.CapacityCores > 0 {
				coresStr = fmt.Sprintf("%.1f/%.0fc", max(0.0, h.FreeCores), h.CapacityCores)
			}
			memStr := "-"
			if h.CapacityMem > 0 {
				memStr = fmt.Sprintf("%s/%s", human(float64(h.FreeMem)), human(float64(h.CapacityMem)))
			}
			fmt.Fprintf(&sb, "%-24s %-7s %4d %9s %7d %9s %9s %13s %7s\n",
				truncateRunes(name, 24), "online", h.ActiveSessions,
				humanTokens(h.TotalTokens), h.TotalTurns, humanCost(h.TotalCost, false),
				coresStr, memStr, lat)
		}
		sb.WriteByte('\n')
	}

	rep := snap.Usage
	if len(rep.Rows) == 0 {
		sb.WriteString("no agent token usage in that window\n")
		return sb.String()
	}
	fmt.Fprintf(&sb, "%-28s %8s %8s %9s %9s %9s %7s %9s\n",
		strings.ToUpper(rep.By), "INPUT", "OUTPUT", "CACHE_R", "CACHE_W", "TOTAL", "TURNS", "EST_COST")
	for _, r := range rep.Rows {
		fmt.Fprintf(&sb, "%-28s %8s %8s %9s %9s %9s %7d %9s\n",
			truncateRunes(r.Key, 28),
			humanTokens(r.Input), humanTokens(r.Output),
			humanTokens(r.CacheRead), humanTokens(r.CacheWrite),
			humanTokens(r.Total), r.Turns, humanCost(r.Cost, r.Unpriced))
	}
	t := rep.Totals
	fmt.Fprintf(&sb, "%-28s %8s %8s %9s %9s %9s %7d %9s\n",
		"TOTAL",
		humanTokens(t.Input), humanTokens(t.Output),
		humanTokens(t.CacheRead), humanTokens(t.CacheWrite),
		humanTokens(t.Total), t.Turns, humanCost(t.Cost, t.Unpriced))
	if len(rep.UnpricedModels) > 0 {
		fmt.Fprintf(&sb, "unpriced models (add to ~/.config/agent-coord/prices.toml): %s\n",
			strings.Join(rep.UnpricedModels, ", "))
	}
	return sb.String()
}

// cmdFleet handles "agent-coord fleet" / "agent-coord usage --hosts ..." CLI output.
func cmdFleet(a *Args) error {
	since := 7 * 86400.0
	if a.Since != nil {
		since = *a.Since
	}
	cfg := loadConfig(ConfigFile)
	snap := CollectFleet(context.Background(), cfg, FleetOptions{
		ExplicitHosts: a.Hosts,
		SinceSec:      since,
		By:            a.UsageBy,
		AgentFilter:   a.FilterAgent,
		LocalScan:     a.Local,
	})
	if a.JSON {
		out("%s", marshalIndent(snap))
		return nil
	}
	fmt.Fprint(stdout, FormatFleetUsageTable(snap))
	return nil
}
