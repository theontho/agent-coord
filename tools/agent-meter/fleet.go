package meter

// Multi-machine fleet aggregation for agent-coord.
//
// Collects status, token/cost usage (grouped, 30-day daily sparklines, and
// per-repo totals), live sessions, and cached quotas across local and remote
// SSH peers in parallel. Each remote host is queried with a single batched SSH
// invocation bounded by a 6s per-host context timeout so an offline machine
// never stalls the CLI or TUI.

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	// DefaultFleetTimeout bounds each remote host's batched SSH probe.
	DefaultFleetTimeout = 6 * time.Second
	// fleetWaitTimeout is how long to wait for a whole snapshot, covering both
	// a remembered multi-boot sibling check and instant failover to its sibling.
	fleetWaitTimeout = DefaultFleetTimeout*2 + 4*time.Second
	// DefaultFleetCacheTTL is the default in-memory TTL for FleetCache.
	DefaultFleetCacheTTL = 30 * time.Second
	// DefaultFleetRollupTTL is the in-memory TTL for per-host UsageRollups
	// cached in FleetCache (allowing instant view/window/filter reslicing with
	// zero SSH round-trips).
	DefaultFleetRollupTTL = 5 * time.Minute
	// DefaultPeerQuotaPullTimeout bounds fast cached-only peer quota pulls.
	DefaultPeerQuotaPullTimeout = 2500 * time.Millisecond
	// fleetQuotaResetToleranceSec is the max difference in ResetsAt timestamps
	// considered to represent the same shared subscription window across hosts.
	fleetQuotaResetToleranceSec = 120
	// fleetDailyWindowSec is the rolling window used for fleet daily sparklines.
	fleetDailyWindowSec = 30 * 86400.0
	// maxFleetCacheEntries bounds in-memory resliced/fetched snapshot cache size.
	maxFleetCacheEntries = 64
)

// FleetConfig holds optional [fleet] settings from config.toml.
type FleetConfig struct {
	Hosts        []string
	IncludeLocal bool
	ShareQuotas  *bool  // nil -> default true when remote fleet hosts are configured
	QuotaHost    string // optional preferred primary probe host (empty = auto)
}

var (
	// defaultFleetConfigFile snapshots ConfigFile at init so fleetConfigPath
	// can detect test overrides via setConst(t, &ConfigFile, ...).
	defaultFleetConfigFile = ConfigFile

	// fleetStragglerGrace is what a host gets after its probe was told to stop.
	fleetStragglerGrace = time.Second

	// fleetSSHRunFn executes a command on a remote SSH host. Replaceable in tests.
	fleetSSHRunFn = defaultFleetSSHRun
	// fleetHostnameFn returns the local hostname. Replaceable in tests.
	fleetHostnameFn = defaultFleetHostname
	// fleetLocalCollectFn collects the local host's fleet slice. Replaceable in tests.
	fleetLocalCollectFn = collectLocalFleetHost
	// fleetPeerQuotasFn pulls cached-only quotas from remote peers in parallel.
	// Replaceable in tests.
	fleetPeerQuotasFn = defaultPullFleetPeerQuotas
	// fleetPeerMemNowFn returns current wall time for peer quota memory cache.
	fleetPeerMemNowFn = time.Now

	fleetHostnameCacheMu  sync.RWMutex
	fleetHostnameCached   string
	fleetHostnameCachedOK bool

	fleetConfigHostsMu    sync.RWMutex
	fleetConfigHostsCache fleetConfigHostsCacheEntry

	fleetPeerQuotaMemMu sync.RWMutex
	fleetPeerQuotaMem   = map[string]fleetPeerQuotaMemEntry{}

	fleetPowerShellPeerMu sync.RWMutex
	fleetPowerShellPeers  = map[string]bool{}
)

type fleetPeerQuotaMemEntry struct {
	host      string
	quotas    []AccountQuota
	fetchedAt time.Time
}

type fleetConfigHostsCacheEntry struct {
	path         string
	valid        bool
	modTimeNano  int64
	size         int64
	specs        []FleetHostSpec
	includeLocal bool
	shareQuotas  *bool
	quotaHost    string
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

func resetFleetPeerQuotaMemCache() {
	fleetPeerQuotaMemMu.Lock()
	fleetPeerQuotaMem = map[string]fleetPeerQuotaMemEntry{}
	fleetPeerQuotaMemMu.Unlock()
}

func recordFleetPeerQuotas(entries []fleetHostQuotas) {
	if len(entries) == 0 {
		return
	}
	now := fleetPeerMemNowFn()
	fleetPeerQuotaMemMu.Lock()
	if fleetPeerQuotaMem == nil {
		fleetPeerQuotaMem = map[string]fleetPeerQuotaMemEntry{}
	}
	for _, e := range entries {
		if e.local || strings.TrimSpace(e.host) == "" {
			continue
		}
		direct := filterDirectQuotas(e.quotas)
		cloned := make([]AccountQuota, len(direct))
		for i, q := range direct {
			cloned[i] = cloneAccountQuota(q)
		}
		key := strings.ToLower(strings.TrimSpace(e.host))
		fleetPeerQuotaMem[key] = fleetPeerQuotaMemEntry{
			host:      e.host,
			quotas:    cloned,
			fetchedAt: now,
		}
	}
	fleetPeerQuotaMemMu.Unlock()
}

func loadFleetConfig(config *ElasticConfig, path string, raw any) {
	table, ok := raw.(map[string]any)
	if !ok {
		config.Errors = append(config.Errors, fmt.Sprintf("%s: fleet must be a table ([fleet]); ignored", path))
		return
	}
	fc := FleetConfig{IncludeLocal: true}
	for _, key := range sortedKeys(table) {
		val := table[key]
		switch key {
		case "hosts", "peers":
			list, ok := stringList(val)
			if !ok {
				config.Errors = append(config.Errors, fmt.Sprintf("%s: fleet.%s must be a list of host strings; ignored", path, key))
				continue
			}
			fc.Hosts = append(fc.Hosts, list...)
		case "include_local":
			b, ok := val.(bool)
			if !ok {
				config.Errors = append(config.Errors, fmt.Sprintf("%s: fleet.include_local must be true or false; ignored", path))
				continue
			}
			fc.IncludeLocal = b
		case "share_quotas", "quota_sharing":
			b, ok := val.(bool)
			if !ok {
				config.Errors = append(config.Errors, fmt.Sprintf("%s: fleet.%s must be true or false; ignored", path, key))
				continue
			}
			v := b
			fc.ShareQuotas = &v
		case "quota_host":
			s, ok := val.(string)
			if !ok {
				config.Errors = append(config.Errors, fmt.Sprintf("%s: fleet.quota_host must be a host string; ignored", path))
				continue
			}
			fc.QuotaHost = strings.TrimSpace(s)
		default:
			config.Errors = append(config.Errors, fmt.Sprintf("%s: unknown setting fleet.%s", path, key))
		}
	}
	config.Fleet = fc
}

// FleetHostSummary summarizes reachability, capacity, sessions, and usage for
// one machine in the fleet.
type FleetHostSummary struct {
	Host            string             `json:"host"`
	Profile         string             `json:"profile,omitempty"`
	Target          string             `json:"target,omitempty"`
	Machine         string             `json:"machine,omitempty"`
	Disconnected    bool               `json:"disconnected,omitempty"`
	Standby         bool               `json:"standby,omitempty"`
	StandbyFor      string             `json:"standby_for,omitempty"`
	QuietOffline    bool               `json:"quiet_offline,omitempty"`
	Local           bool               `json:"local,omitempty"`
	Online          bool               `json:"online"`
	Error           string             `json:"error,omitempty"`
	LatencyMS       int64              `json:"latency_ms"`
	ActiveSessions  int                `json:"active_sessions"`
	WorkingSessions int                `json:"working_sessions"`
	TotalTokens     int64              `json:"total_tokens"`
	TotalTurns      int64              `json:"total_turns"`
	TotalCost       *float64           `json:"total_cost,omitempty"`
	CapacityCores   float64            `json:"capacity_cores,omitempty"`
	FreeCores       float64            `json:"free_cores,omitempty"`
	CapacityMem     int64              `json:"capacity_mem,omitempty"`
	FreeMem         int64              `json:"free_mem,omitempty"`
	LeasesCount     int                `json:"leases_count,omitempty"`
	QueueCount      int                `json:"queue_count,omitempty"`
	LocksCount      int                `json:"locks_count,omitempty"`
	OrgCredits      []OrgCreditAccount `json:"org_credits,omitempty"`
	LinkedSessions  []LinkedSession    `json:"linked_sessions,omitempty"`
	RecentJobs      []TuiJobSummary    `json:"recent_jobs,omitempty"`
	UnreadMessages  int                `json:"unread_messages,omitempty"`
	ActiveAlerts    int                `json:"active_alerts,omitempty"`
	InboxMessages   []TuiInboxMessage  `json:"inbox_messages,omitempty"`
	Alerts          []TuiAlertItem     `json:"alerts,omitempty"`
	InboxErr        string             `json:"inbox_err,omitempty"`
	AlertsErr       string             `json:"alerts_err,omitempty"`
	FetchedAt       int64              `json:"fetched_at"`
}

// FleetLiveSession associates a live coding-agent session with its host.
type FleetLiveSession struct {
	LiveAgentSession
	Host string `json:"host"`
}

// FleetSnapshot is the merged multi-machine view across all discovered hosts.
type FleetSnapshot struct {
	FetchedAt     int64                  `json:"fetched_at"`
	SinceSec      float64                `json:"since_seconds"`
	By            string                 `json:"by"`
	AgentFilter   string                 `json:"agent_filter,omitempty"`
	Hosts         []FleetHostSummary     `json:"hosts"`
	Usage         UsageReport            `json:"usage"`
	Daily         []UsageRow             `json:"daily,omitempty"`
	ByRepo        []UsageRow             `json:"by_repo,omitempty"`
	Live          []FleetLiveSession     `json:"live,omitempty"`
	Quotas        []AccountQuota         `json:"quotas,omitempty"`
	OrgCredits    *OrgCreditReport       `json:"org_credits,omitempty"`
	Linked        LinkedUsageReport      `json:"linked,omitempty"`
	Leases        []map[string]any       `json:"leases,omitempty"`
	Queue         []map[string]any       `json:"queue,omitempty"`
	Locks         []map[string]any       `json:"locks,omitempty"`
	Ports         []TuiPortBlock         `json:"ports,omitempty"`
	DiskPools     []TuiDiskPool          `json:"disk_pools,omitempty"`
	DiskMounts    []TuiDiskMount         `json:"disk_mounts,omitempty"`
	Agents        []TuiRegisteredAgent   `json:"agents,omitempty"`
	RecentJobs    []TuiJobSummary        `json:"recent_jobs,omitempty"`
	JobsPower     *TuiPowerTotals        `json:"jobs_power,omitempty"`
	InboxMessages []TuiInboxMessage      `json:"inbox_messages,omitempty"`
	Alerts        []TuiAlertItem         `json:"alerts,omitempty"`
	InboxErr      string                 `json:"inbox_err,omitempty"`
	AlertsErr     string                 `json:"alerts_err,omitempty"`
	PerHostUsage  map[string]UsageReport `json:"per_host_usage,omitempty"`
	Rollups       map[string]UsageRollup `json:"rollups,omitempty"`
	allLive       []FleetLiveSession     // unfiltered live sessions across hosts for rollup reslicing
	allLinked     LinkedUsageReport      // unfiltered linked sessions/PRs across hosts for in-memory filtering
}

// FleetOptions configures CollectFleet and FleetCache lookups.
type FleetOptions struct {
	Hosts             []string      // optional pre-resolved host list
	ExplicitHosts     string        // raw comma-separated --hosts value
	SinceSec          float64       // usage window in seconds (default 7d)
	By                string        // grouping: agent, model, repo, day, host (default agent)
	AgentFilter       string        // optional agent kind filter
	Timeout           time.Duration // per-host timeout (default DefaultFleetTimeout)
	LocalScan         bool          // pass --local to remote agent-coord usage calls
	LocalTracker      *UsageTracker // optional tracker to reuse for local collection
	RequireWindowSync bool          // require linked sessions/jobs window to match SinceSec (bypass rollup reslice when window differs)
	Now               int64         // unix timestamp; 0 uses int64(nowFn())
}

// ---------------------------------------------------------------- host discovery

func fleetConfigPath() string {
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
func DiscoverFleetHosts(cfg *ElasticConfig, explicit string) []string {
	if strings.TrimSpace(explicit) != "" {
		parts := strings.Split(explicit, ",")
		return normalizeFleetHostList(parts, false)
	}
	if envHosts := strings.TrimSpace(os.Getenv("AGENT_COORD_FLEET_HOSTS")); envHosts != "" {
		parts := strings.Split(envHosts, ",")
		return normalizeFleetHostList(parts, true)
	}
	cfgHosts, includeLocal := readFleetHostsFromConfig(fleetConfigPath())
	if len(cfgHosts) == 0 && cfg != nil && len(cfg.Fleet.Hosts) > 0 {
		return normalizeFleetHostList(cfg.Fleet.Hosts, cfg.Fleet.IncludeLocal)
	}
	if len(cfgHosts) == 0 {
		return []string{"local"}
	}
	return normalizeFleetHostList(cfgHosts, includeLocal)
}

func readFleetHostsFromConfig(path string) ([]string, bool) {
	hosts, includeLocal, _, _ := readFleetConfigSettings(path)
	return hosts, includeLocal
}

func readFleetConfigSettings(path string) ([]string, bool, *bool, string) {
	specs, includeLocal, shareQuotas, quotaHost := readFleetConfigFull(path)
	if len(specs) == 0 {
		return nil, includeLocal, shareQuotas, quotaHost
	}
	hosts := make([]string, 0, len(specs))
	for _, s := range specs {
		hosts = append(hosts, s.Target)
	}
	return hosts, includeLocal, shareQuotas, quotaHost
}

func readFleetConfigFull(path string) ([]FleetHostSpec, bool, *bool, string) {
	includeLocal := true
	if path == "" {
		return nil, includeLocal, nil, ""
	}
	fi, err := os.Stat(path)
	if err != nil {
		return nil, includeLocal, nil, ""
	}
	modNano := fi.ModTime().UnixNano()
	size := fi.Size()

	fleetConfigHostsMu.RLock()
	if fleetConfigHostsCache.valid &&
		fleetConfigHostsCache.path == path &&
		fleetConfigHostsCache.modTimeNano == modNano &&
		fleetConfigHostsCache.size == size {
		specs := cloneFleetHostSpecs(fleetConfigHostsCache.specs)
		inc := fleetConfigHostsCache.includeLocal
		sq := fleetConfigHostsCache.shareQuotas
		qh := fleetConfigHostsCache.quotaHost
		fleetConfigHostsMu.RUnlock()
		return specs, inc, sq, qh
	}
	fleetConfigHostsMu.RUnlock()

	text, err := os.ReadFile(path)
	if err != nil {
		return nil, includeLocal, nil, ""
	}
	rawText := string(text)
	data, err := parseTOML(rawText)
	if err != nil || data == nil {
		return nil, includeLocal, nil, ""
	}
	var baseTargets []string
	var metaSpecs []FleetHostSpec
	var shareQuotas *bool
	var quotaHost string
	appendList := func(v any) {
		if list, ok := stringList(v); ok {
			baseTargets = append(baseTargets, list...)
		}
	}

	// [fleet] table: hosts / peers / include_local / share_quotas / quota_sharing / quota_host
	if raw, ok := data["fleet"]; ok {
		if tbl, ok := raw.(map[string]any); ok {
			if inc, ok := tbl["include_local"].(bool); ok {
				includeLocal = inc
			}
			if sq, ok := tbl["share_quotas"].(bool); ok {
				v := sq
				shareQuotas = &v
			} else if sq, ok := tbl["quota_sharing"].(bool); ok {
				v := sq
				shareQuotas = &v
			}
			if qh, ok := tbl["quota_host"].(string); ok {
				quotaHost = strings.TrimSpace(qh)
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
			metaSpecs = append(metaSpecs, parseHostsTableSpecs(x, rawText)...)
		}
	}

	// Optional top-level fleet_hosts = [...]
	if raw, ok := data["fleet_hosts"]; ok {
		appendList(raw)
	}

	specs := mergeFleetHostSpecs(baseTargets, metaSpecs, false)

	fleetConfigHostsMu.Lock()
	fleetConfigHostsCache = fleetConfigHostsCacheEntry{
		path:         path,
		valid:        true,
		modTimeNano:  modNano,
		size:         size,
		specs:        cloneFleetHostSpecs(specs),
		includeLocal: includeLocal,
		shareQuotas:  shareQuotas,
		quotaHost:    quotaHost,
	}
	fleetConfigHostsMu.Unlock()
	return specs, includeLocal, shareQuotas, quotaHost
}

// fleetShareQuotasEnabled reports whether peer-first quota cache sharing is enabled
// (defaults to true whenever remote fleet peers are configured).
func fleetShareQuotasEnabled(cfg *ElasticConfig) bool {
	if cfg != nil && cfg.Fleet.ShareQuotas != nil {
		return *cfg.Fleet.ShareQuotas
	}
	_, _, sq, _ := readFleetConfigSettings(fleetConfigPath())
	if sq != nil {
		return *sq
	}
	return true
}

// fleetQuotaHost returns the optional preferred primary probe host from [fleet] quota_host.
func fleetQuotaHost(cfg *ElasticConfig) string {
	if cfg != nil && strings.TrimSpace(cfg.Fleet.QuotaHost) != "" {
		return strings.TrimSpace(cfg.Fleet.QuotaHost)
	}
	_, _, _, qh := readFleetConfigSettings(fleetConfigPath())
	return strings.TrimSpace(qh)
}

// ---------------------------------------------------------------- SSH transport

func fleetSSHArgs(host string, args ...string) []string {
	opts := append([]string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=3"}, fleetSSHShareArgs()...)
	return append(append(opts, "--", host), args...)
}

// maxControlDir leaves room for the socket's name within the 104 bytes macOS
// allows for a socket path: "/", 40 hex digits and ssh's temporary suffix.
const maxControlDir = 104 - 1 - 40 - 18

// fleetSSHShareArgs make ssh keep the connection to a peer open for a minute
// and send the next command over it, so a refresh does not log in again.
// Falls back to a private per-UID short socket dir under /tmp when StateFile's
// ssh dir exceeds macOS's 104-byte sun_path budget, and always preserves
// ServerAliveInterval/ServerAliveCountMax keepalives.
func fleetSSHShareArgs() []string {
	keepalive := []string{"-o", "ServerAliveInterval=5", "-o", "ServerAliveCountMax=2"}
	if windows {
		return keepalive
	}
	dir := filepath.Join(filepath.Dir(StateFile), "ssh")
	if len(dir) > maxControlDir || strings.ContainsAny(dir, " %\"") || !ensurePrivateSSHControlDir(dir) {
		fallback := filepath.Join("/tmp", "ac-ssh-"+strconv.Itoa(os.Getuid()))
		if len(fallback) <= maxControlDir && !strings.ContainsAny(fallback, " %\"") && ensurePrivateSSHControlDir(fallback) {
			dir = fallback
		} else {
			return keepalive
		}
	}
	return append([]string{"-o", "ControlMaster=auto", "-o", "ControlPersist=60", "-o", "ControlPath=" + dir + "/%C"}, keepalive...)
}

func defaultFleetSSHRun(ctx context.Context, host string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "ssh", fleetSSHArgs(host, args...)...)
	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf
	// A process ssh started can keep the output open after ssh itself ended.
	cmd.WaitDelay = 500 * time.Millisecond
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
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
	case "provider", "model", "repo", "day", "host":
		return strings.ToLower(strings.TrimSpace(by))
	default:
		return "agent"
	}
}

func psNeedsBase64(s string) bool {
	if !utf8.ValidString(s) {
		return true
	}
	for _, r := range s {
		if r < 0x20 || r > 0x7e {
			return true
		}
	}
	return false
}

// psQuote formats s as a PowerShell expression evaluating to the exact string.
// Printable ASCII uses single quotes with ” escaping; any control character or
// non-ASCII rune (including Unicode curly single quotes \u2018-\u201B) uses
// Base64 UTF-8 decoding so PowerShell's tokenizer and SSH codepage handling
// cannot break out of or alter the string.
func psQuote(s string) string {
	if psNeedsBase64(s) {
		safe := strings.ToValidUTF8(s, "\ufffd")
		b64 := base64.StdEncoding.EncodeToString([]byte(safe))
		return "([System.Text.Encoding]::UTF8.GetString([System.Convert]::FromBase64String('" + b64 + "')))"
	}
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func encodePowerShellCommand(script string) string {
	units := utf16.Encode([]rune(script))
	b := make([]byte, 0, 2*len(units))
	for _, u := range units {
		b = append(b, byte(u), byte(u>>8))
	}
	return "powershell -NoProfile -NonInteractive -EncodedCommand " + base64.StdEncoding.EncodeToString(b)
}

// psRunCommandScript builds a PowerShell snippet that resolves the first
// available application in candidates and invokes it via ProcessStartInfo with
// Win32 CommandLineToArgvW argument quoting. Unlike `& exe @a`, this preserves
// empty arguments ("") and literal double quotes (") on Windows PowerShell 5.1.
func psRunCommandScript(candidates, args []string, notFoundErr string) string {
	quotedNames := make([]string, len(candidates))
	for i, c := range candidates {
		quotedNames[i] = psQuote(c)
	}
	quotedArgs := make([]string, len(args))
	for i, a := range args {
		quotedArgs[i] = psQuote(a)
	}
	return fmt.Sprintf(
		`$env:Path = "$HOME\.local\bin;$env:Path"; $a = @(%s); function _ac_q([string]$s) { if ($s -eq '') { return '""' }; if ($s -notmatch '[\s"]') { return $s }; '"' + ($s -replace '(\\*)"', '$1$1\"' -replace '(\\+)\z', '$1$1') + '"' }; $c = $null; foreach ($n in @(%s)) { $c = Get-Command $n -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1; if ($c) { break } }; if (-not $c) { Write-Error %s; exit 127 }; $p = New-Object System.Diagnostics.ProcessStartInfo; $p.FileName = $c.Source; $p.Arguments = (@($a) | ForEach-Object { _ac_q ([string]$_) }) -join ' '; $p.UseShellExecute = $false; $proc = [System.Diagnostics.Process]::Start($p); $proc.WaitForExit(); exit $proc.ExitCode`,
		strings.Join(quotedArgs, ", "),
		strings.Join(quotedNames, ", "),
		psQuote(notFoundErr),
	)
}

func isPowerShellFleetPeer(host string) bool {
	key := strings.ToLower(strings.TrimSpace(host))
	if key == "" {
		return false
	}
	fleetPowerShellPeerMu.RLock()
	ok := fleetPowerShellPeers[key]
	fleetPowerShellPeerMu.RUnlock()
	return ok
}

func setPowerShellFleetPeer(host string, isPS bool) {
	key := strings.ToLower(strings.TrimSpace(host))
	if key == "" {
		return
	}
	fleetPowerShellPeerMu.Lock()
	if isPS {
		fleetPowerShellPeers[key] = true
	} else {
		delete(fleetPowerShellPeers, key)
	}
	fleetPowerShellPeerMu.Unlock()
}

func resetPowerShellFleetPeers() {
	fleetPowerShellPeerMu.Lock()
	fleetPowerShellPeers = map[string]bool{}
	fleetPowerShellPeerMu.Unlock()
}

func isPowerShellSyntaxError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "At line:1 char:") ||
		strings.Contains(msg, "ParserError") ||
		strings.Contains(msg, "The term 'PATH=") ||
		strings.Contains(msg, "'PATH' is not recognized") ||
		strings.Contains(msg, "is not recognized as the name of a cmdlet")
}

func isPOSIXSyntaxErrorOnPS(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "syntax error near unexpected token") ||
		strings.Contains(msg, "command not found") ||
		strings.Contains(msg, ": not found")
}

func buildFleetRemotePowerShellScript(sinceSec float64, by, agentFilter string, localScan bool) string {
	q := newFleetQuery(sinceSec, by, agentFilter, localScan)
	args := []string{"fleet-export"}
	if localScan {
		args = append(args, "--local")
	}
	if q.agent != "" {
		args = append(args, "--agent", q.agent)
	}
	args = append(args, "--since", q.since, "--by", q.by)
	return psRunCommandScript([]string{"agent-top", "agent-coord"}, args, "agent-top/agent-coord not found")
}

func runFleetPeerScript(ctx context.Context, host, posixScript, psScript string) ([]byte, error) {
	usePS := isPowerShellFleetPeer(host)
	script := posixScript
	if usePS {
		script = psScript
	}
	raw, err := fleetSSHRunFn(ctx, host, script)
	if err != nil && len(bytes.TrimSpace(raw)) == 0 && ctx.Err() == nil {
		if !usePS && isPowerShellSyntaxError(err) {
			setPowerShellFleetPeer(host, true)
			raw, err = fleetSSHRunFn(ctx, host, psScript)
		} else if usePS && isPOSIXSyntaxErrorOnPS(err) {
			setPowerShellFleetPeer(host, false)
			raw, err = fleetSSHRunFn(ctx, host, posixScript)
		}
	}
	return raw, err
}

// buildFleetRemoteScript is the one command a refresh runs on a peer. Peers
// without "fleet-export" get the same from their separate subcommands. Either
// way every section is written as soon as it is known, so that a peer cut off
// by the timeout has delivered something.
func buildFleetRemoteScript(sinceSec float64, by, agentFilter string, localScan bool) string {
	q := newFleetQuery(sinceSec, by, agentFilter, localScan)
	var sb strings.Builder
	sb.WriteString(`PATH="$HOME/.local/bin:$PATH"; `)
	fmt.Fprintf(&sb, `if command -v agent-top >/dev/null 2>&1; then agent-top fleet-export%s --since %s --by %s 2>/dev/null && exit 0; fi; `, q.filterArgs, sshQuote(q.since), sshQuote(q.by))
	sb.WriteString(`command -v agent-coord >/dev/null 2>&1 || { echo "agent-top/agent-coord not found" >&2; exit 127; }; `)
	fmt.Fprintf(&sb, `agent-coord fleet-export%s --since %s --by %s 2>/dev/null && exit 0; `, q.filterArgs, sshQuote(q.since), sshQuote(q.by))
	sb.WriteString(`_ac_j() { _o=$("$@" 2>/dev/null); case "$_o" in \{*|\[*) printf '%s' "$_o" ;; *) printf 'null' ;; esac; }; `)
	sb.WriteString(`_ac_ndj() { _o=$("$@" 2>/dev/null) || { printf 'null'; return; }; case "$_o" in \[*) printf '%s' "$_o"; return ;; esac; [ -z "$_o" ] && { printf '[]'; return; }; printf '['; _f=1; printf '%s\n' "$_o" | while IFS= read -r _l; do case "$_l" in \{*) [ "$_f" = 0 ] && printf ','; printf '%s' "$_l"; _f=0 ;; esac; done; printf ']'; }; `)
	section := func(key, cmd string) {
		fmt.Fprintf(&sb, `printf ',"%s":'; %s; `, key, cmd)
	}
	sb.WriteString(`printf '{"status":'; _ac_j agent-coord status --json; `)
	section("inbox", `_ac_j agent-coord inbox --peek --everyone --all --json`)
	section("alerts", `_ac_ndj agent-coord alerts --since `+sshQuote(q.since)+` --json`)
	section("quotas", `_ac_j agent-coord quota --cached --json`)
	section("credits", `_ac_j agent-coord credits --cached --json`)
	fmt.Fprintf(&sb, `rl=$(_ac_j agent-coord usage%s --rollup --json); `, q.localArg)
	section("rollup", `printf '%s' "$rl"`)
	usage := func(sections []fleetUsageSection) {
		had := map[string]string{} // report -> variable holding it
		for _, u := range sections {
			v := map[string]string{"usage": "us", "daily": "dy", "repos": "rp"}[u.key]
			report := strings.Replace(u.args, " --live", "", 1)
			if have := had[report]; have != "" {
				fmt.Fprintf(&sb, `%s="$%s"; `, v, have)
			} else {
				fmt.Fprintf(&sb, `%s=$(_ac_j agent-coord %s --json); `, v, u.args)
				had[report] = v
			}
			section(u.key, `printf '%s' "$`+v+`"`)
		}
	}
	sb.WriteString(`if [ "$rl" != "null" ]; then `)
	usage(q.usageSections(true))
	sb.WriteString(`else `)
	usage(q.usageSections(false))
	sb.WriteString(`fi; `)
	section("jobs", `_ac_j agent-coord jobs --since `+sshQuote(q.since)+` --top 40 --json`)
	fmt.Fprintf(&sb, `ls=$(_ac_j agent-coord usage%s --sessions --since %s --limit 60 --json); [ "$ls" = "null" ] && ls=$(_ac_j agent-coord usage%s --sessions --since %s --json); `,
		q.localArg, sshQuote(q.since), q.localArg, sshQuote(q.since))
	section("linked", `printf '%s' "$ls"`)
	sb.WriteString(`printf '}\n'`)
	return sb.String()
}

// fleetQuery is what one host is asked for.
type fleetQuery struct {
	sinceSec   float64
	since, by  string
	agent      string
	localArg   string // " --local" to scan without the peer's service
	filterArgs string // localArg and the agent filter, quoted for a shell
}

func newFleetQuery(sinceSec float64, by, agentFilter string, localScan bool) fleetQuery {
	q := fleetQuery{sinceSec: sinceSec, since: formatFleetDurationArg(sinceSec), by: normalizeFleetBy(by), agent: strings.TrimSpace(agentFilter)}
	if q.by == "host" {
		q.by = "agent"
	}
	if localScan {
		q.localArg = " --local"
	}
	q.filterArgs = q.localArg
	if q.agent != "" {
		q.filterArgs += " --agent " + sshQuote(q.agent)
	}
	return q
}

type fleetUsageSection struct{ key, args string }

// usageSections lists the usage reports a host has to add to its rollup, which
// answers everything from a day up, or to send instead of one.
func (q fleetQuery) usageSections(hasRollup bool) []fleetUsageSection {
	if hasRollup && (q.sinceSec <= 0 || q.sinceSec >= 86400) {
		return []fleetUsageSection{{"usage", "usage" + q.localArg + " --live --since 24h --by agent"}}
	}
	report := func(live, since, by string) string {
		return "usage" + q.filterArgs + live + " --since " + sshQuote(since) + " --by " + sshQuote(by)
	}
	out := []fleetUsageSection{{"usage", report(" --live", q.since, q.by)}}
	if !hasRollup {
		out = append(out, fleetUsageSection{"daily", report("", formatFleetDurationArg(fleetDailyWindowSec), "day")})
	}
	return append(out, fleetUsageSection{"repos", report("", q.since, "repo")})
}

// ---------------------------------------------------------------- per-host collection

type fleetRemotePayload struct {
	Status  map[string]any  `json:"status"`
	Rollup  *UsageRollup    `json:"rollup,omitempty"`
	Usage   *UsageReport    `json:"usage"`
	Daily   json.RawMessage `json:"daily"`
	Repos   json.RawMessage `json:"repos"`
	Quotas  json.RawMessage `json:"quotas"`
	Credits json.RawMessage `json:"credits,omitempty"`
	Linked  json.RawMessage `json:"linked,omitempty"`
	Jobs    json.RawMessage `json:"jobs,omitempty"`
	Inbox   json.RawMessage `json:"inbox,omitempty"`
	Alerts  json.RawMessage `json:"alerts,omitempty"`
	Agents  json.RawMessage `json:"agents,omitempty"`

	partial bool // cut off before the end
}

type fleetHostQuotas struct {
	host   string
	local  bool
	quotas []AccountQuota
}

type fleetHostOrgCredits struct {
	host    string
	local   bool
	credits []OrgCreditAccount
}

type fleetHostResult struct {
	summary       FleetHostSummary
	usage         *UsageReport
	rollup        *UsageRollup
	daily         []UsageRow
	repos         []UsageRow
	live          []FleetLiveSession
	allLive       []FleetLiveSession
	quotas        []AccountQuota
	orgCredits    []OrgCreditAccount
	linked        LinkedUsageReport
	leases        []map[string]any
	queue         []map[string]any
	locks         []map[string]any
	ports         []TuiPortBlock
	diskPools     []TuiDiskPool
	diskMounts    []TuiDiskMount
	agents        []TuiRegisteredAgent
	recentJobs    []TuiJobSummary
	jobsPower     TuiPowerTotals
	inboxMessages []TuiInboxMessage
	alerts        []TuiAlertItem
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
	idx := bytes.Index(trimmed, []byte(`{"status":`))
	if idx >= 0 {
		if err := json.Unmarshal(trimmed[idx:], &payload); err == nil {
			return &payload, nil
		}
	}
	if start, end := bytes.IndexByte(trimmed, '{'), bytes.LastIndexByte(trimmed, '}'); start >= 0 && end > start {
		if err := json.Unmarshal(trimmed[start:end+1], &payload); err == nil {
			return &payload, nil
		}
	}
	if idx >= 0 {
		if cut := completeSections(trimmed[idx:]); cut != nil {
			payload = fleetRemotePayload{}
			if err := json.Unmarshal(cut, &payload); err == nil {
				payload.partial = true
				return &payload, nil
			}
		}
	}
	return nil, errors.New("invalid JSON payload from remote host")
}

// completeSections returns the JSON object raw starts with, up to the last
// member that arrived whole, or nil if none did.
func completeSections(raw []byte) []byte {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if _, err := dec.Token(); err != nil {
		return nil
	}
	end := int64(0)
	for dec.More() {
		if _, err := dec.Token(); err != nil {
			break
		}
		var v json.RawMessage
		if dec.Decode(&v) != nil {
			break
		}
		end = dec.InputOffset()
	}
	if end == 0 {
		return nil
	}
	return append(slices.Clone(raw[:end]), '}')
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

func parseOrgCreditsJSON(raw json.RawMessage, hostLabel string) []OrgCreditAccount {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	short := shortFleetHost(hostLabel)
	var accounts []OrgCreditAccount
	if trimmed[0] == '[' {
		if json.Unmarshal(trimmed, &accounts) != nil {
			return nil
		}
	} else {
		var rep OrgCreditReport
		if json.Unmarshal(trimmed, &rep) != nil {
			return nil
		}
		accounts = rep.Accounts
	}
	for i := range accounts {
		if strings.TrimSpace(accounts[i].Host) == "" {
			accounts[i].Host = short
		} else {
			accounts[i].Host = shortFleetHost(accounts[i].Host)
		}
	}
	return accounts
}

func tagLinkedUsageHost(rep LinkedUsageReport, hostLabel string) LinkedUsageReport {
	short := shortFleetHost(hostLabel)
	if len(rep.Sessions) > 0 {
		out := make([]LinkedSession, len(rep.Sessions))
		for i, s := range rep.Sessions {
			if strings.TrimSpace(s.Host) == "" {
				s.Host = short
			} else {
				s.Host = shortFleetHost(s.Host)
			}
			if len(s.CoordJobs) > 0 {
				jobs := make([]LinkedCoordJob, len(s.CoordJobs))
				for j, cj := range s.CoordJobs {
					if strings.TrimSpace(cj.Host) == "" {
						cj.Host = s.Host
					} else {
						cj.Host = shortFleetHost(cj.Host)
					}
					jobs[j] = cj
				}
				s.CoordJobs = jobs
			}
			out[i] = s
		}
		rep.Sessions = out
	}
	return rep
}

func parseLinkedUsageJSON(raw json.RawMessage, hostLabel string) LinkedUsageReport {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return LinkedUsageReport{}
	}
	var rep LinkedUsageReport
	if trimmed[0] == '[' {
		var sessions []LinkedSession
		if json.Unmarshal(trimmed, &sessions) == nil {
			rep.Sessions = sessions
		}
	} else if json.Unmarshal(trimmed, &rep) != nil {
		return LinkedUsageReport{}
	}
	return tagLinkedUsageHost(rep, hostLabel)
}

func parseFleetJobsJSONWithTotals(raw json.RawMessage, hostLabel string) ([]TuiJobSummary, TuiPowerTotals) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, TuiPowerTotals{}
	}
	short := shortFleetHost(hostLabel)
	var records []map[string]any
	var winWh float64
	var winCostByCur map[string]float64
	hasWinTotals := false
	if trimmed[0] == '[' {
		if json.Unmarshal(trimmed, &records) != nil {
			return nil, TuiPowerTotals{}
		}
	} else {
		var wrapper struct {
			Jobs             []map[string]any   `json:"jobs"`
			WindowEnergyWh   float64            `json:"window_energy_wh"`
			WindowPowerByCur map[string]float64 `json:"window_power_cost_by_currency"`
			WindowJobsTotal  int                `json:"window_jobs_total"`
		}
		if json.Unmarshal(trimmed, &wrapper) != nil {
			return nil, TuiPowerTotals{}
		}
		records = wrapper.Jobs
		if wrapper.WindowJobsTotal > 0 || wrapper.WindowEnergyWh > 0 || len(wrapper.WindowPowerByCur) > 0 {
			hasWinTotals = true
			winWh = wrapper.WindowEnergyWh
			winCostByCur = wrapper.WindowPowerByCur
		}
	}
	if len(records) == 0 && !hasWinTotals {
		return nil, TuiPowerTotals{}
	}
	out := make([]TuiJobSummary, 0, len(records))
	for _, rec := range records {
		if rec == nil {
			continue
		}
		summary := jobViewSummaryFromRecord(rec, nil)
		if summary.Host == "" {
			summary.Host = short
		}
		out = append(out, summary)
	}
	totals := summarizeJobsPowerTotals(out, "")
	if hasWinTotals {
		totals.TotalWh = winWh
		totals.ByCurrency = nil
		if len(winCostByCur) > 0 {
			totals.ByCurrency = make(map[string]float64, len(winCostByCur))
			for cur, v := range winCostByCur {
				if v > 0 {
					totals.ByCurrency[firstNonEmpty(strings.TrimSpace(cur), "$")] += v
				}
			}
		}
		totals.LocalUnpricedWh = 0
	}
	return out, totals
}

func cloneStatusItemWithHost(src map[string]any, hostLabel string) map[string]any {
	cp := make(map[string]any, len(src)+1)
	for k, v := range src {
		cp[k] = v
	}
	if strings.TrimSpace(str(cp["host"])) == "" {
		cp["host"] = shortFleetHost(hostLabel)
	} else {
		cp["host"] = shortFleetHost(str(cp["host"]))
	}
	return cp
}

func extractHostStatusItems(status map[string]any, hostLabel string) (leases, queue, locks []map[string]any) {
	if status == nil {
		return nil, nil, nil
	}
	for _, l := range tuiMapSlice(status, "leases") {
		leases = append(leases, cloneStatusItemWithHost(l, hostLabel))
	}
	for _, q := range tuiMapSlice(status, "queue") {
		queue = append(queue, cloneStatusItemWithHost(q, hostLabel))
	}
	for _, lk := range tuiLocks(status) {
		locks = append(locks, cloneStatusItemWithHost(lk, hostLabel))
	}
	return leases, queue, locks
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

func filterLiveSessionsByAgent(sessions []LiveAgentSession, agentFilter string) []LiveAgentSession {
	fa := strings.ToLower(strings.TrimSpace(agentFilter))
	if fa == "" || fa == "all" || len(sessions) == 0 {
		return append([]LiveAgentSession(nil), sessions...)
	}
	var out []LiveAgentSession
	for _, s := range sessions {
		if strings.EqualFold(s.Kind, fa) {
			out = append(out, s)
		}
	}
	return out
}

func filterFleetLiveSessionsByAgent(sessions []FleetLiveSession, agentFilter string) []FleetLiveSession {
	fa := strings.ToLower(strings.TrimSpace(agentFilter))
	if fa == "" || fa == "all" || len(sessions) == 0 {
		return append([]FleetLiveSession(nil), sessions...)
	}
	var out []FleetLiveSession
	for _, s := range sessions {
		if strings.EqualFold(s.Kind, fa) {
			out = append(out, s)
		}
	}
	return out
}

func tagHostLiveSessions(hostLabel string, sessions []LiveAgentSession) []FleetLiveSession {
	if len(sessions) == 0 {
		return nil
	}
	out := make([]FleetLiveSession, len(sessions))
	for i, s := range sessions {
		out[i] = FleetLiveSession{LiveAgentSession: s, Host: hostLabel}
	}
	return out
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

	var localSt map[string]any
	var localStErr error
	if st, err := callFn(map[string]any{"op": "status"}, "", 0); err == nil && st != nil && st["error"] == nil {
		localSt = st
		populateSummaryFromStatus(&res.summary, st)
		res.leases, res.queue, res.locks = extractHostStatusItems(st, hostLabel)
		shortH := shortFleetHost(hostLabel)
		res.ports = extractStatusPorts(st, shortH)
		res.diskPools = extractStatusDiskPools(st, shortH)
		res.diskMounts = extractStatusDiskMounts(st, shortH)
		if ags, aerr := tuiFetchAgentsFn(); aerr == "" && len(ags) > 0 {
			for i := range ags {
				if ags[i].Host == "" {
					ags[i].Host = shortH
				}
			}
			res.agents = ags
		}
		res.summary.LeasesCount = len(res.leases)
		res.summary.QueueCount = len(res.queue)
		res.summary.LocksCount = len(res.locks)
	} else {
		localStErr = err
	}

	tr := opts.LocalTracker
	if tr == nil {
		tr = newUsageTracker(UsageOptions{AllowNetPriceRefresh: true})
	}
	tr.Scan(now)
	rl := tr.Rollup(hostLabel, now)
	res.rollup = &rl
	localQueryBy := queryBy
	if localQueryBy == "host" {
		localQueryBy = "agent"
	}
	rep := tr.Query(sinceSec, localQueryBy, opts.AgentFilter, true, now)
	res.usage = &rep
	res.live = populateSummaryFromUsage(&res.summary, hostLabel, &rep)
	if strings.TrimSpace(opts.AgentFilter) == "" {
		res.allLive = res.live
	} else {
		res.allLive = tagHostLiveSessions(hostLabel, tr.LiveSessions(now, ""))
	}

	if localQueryBy == "day" && int64(math.Round(sinceSec)) == int64(fleetDailyWindowSec) {
		res.daily = append([]UsageRow(nil), rep.Rows...)
	} else {
		res.daily = tr.Query(fleetDailyWindowSec, "day", opts.AgentFilter, false, now).Rows
	}
	if localQueryBy == "repo" {
		res.repos = append([]UsageRow(nil), rep.Rows...)
	} else {
		res.repos = tr.Query(sinceSec, "repo", opts.AgentFilter, false, now).Rows
	}

	jobsDir := filepath.Join(filepath.Dir(StateFile), "jobs")
	var prDirs []string
	var bedsideDir string
	if cfg != nil {
		prDirs = cfg.PRCoordDirs
		bedsideDir = cfg.BedsideDir
	}
	res.linked = tagLinkedUsageHost(tr.BuildLinkedReport(sinceSec, "", jobsDir, prDirs, now), hostLabel)
	res.summary.LinkedSessions = res.linked.Sessions

	res.recentJobs, res.jobsPower = LoadRecentJobsForTUIWithTotals(sinceSec, 50, bedsideDir, now)
	shortLocal := shortFleetHost(hostLabel)
	for i := range res.recentJobs {
		if res.recentJobs[i].Host == "" {
			res.recentJobs[i].Host = shortLocal
		}
	}
	res.summary.RecentJobs = res.recentJobs

	qRep := collectQuotas(cfg, "", false, true, nil, now)
	for _, q := range qRep.Accounts {
		if q.FetchedAt == 0 && q.Status == "unavailable" {
			continue
		}
		if q.Host == "" && !strings.Contains(q.Source, "@") {
			q.Host = shortLocal
		}
		res.quotas = append(res.quotas, q)
	}

	if credRep := CachedOrgCreditsSummary(""); credRep != nil && len(credRep.Accounts) > 0 {
		accts := make([]OrgCreditAccount, len(credRep.Accounts))
		for i, a := range credRep.Accounts {
			if a.Host == "" {
				a.Host = shortLocal
			}
			accts[i] = a
		}
		res.orgCredits = accts
		res.summary.OrgCredits = accts
	}

	var localMsgs []TuiInboxMessage
	var localInboxErr string
	var localAlerts []TuiAlertItem
	var localAlertsErr string
	if localSt == nil && localStErr != nil && strings.Contains(localStErr.Error(), "isn't reachable") {
		// Daemon is absent/unreachable: skip redundant retry=2 inbox IPC while
		// still surfacing historical alerts from disk.
		localInboxErr = localStErr.Error()
		localAlertsErr = localStErr.Error()
		cutoff := float64(now) - sinceSec
		if now <= 0 {
			cutoff = nowFn() - sinceSec
		}
		localAlerts = combineActiveAndHistoryAlerts(nil, loadLocalAlertHistoryCached(cutoff, shortLocal))
	} else {
		localMsgs, localInboxErr, localAlerts, localAlertsErr = collectLocalInboxAndAlerts(sinceSec, localSt, now)
	}
	res.inboxMessages = localMsgs
	res.summary.InboxMessages = localMsgs
	res.summary.InboxErr = localInboxErr
	for _, msg := range localMsgs {
		if !msg.Read {
			res.summary.UnreadMessages++
		}
	}
	res.alerts = localAlerts
	res.summary.Alerts = localAlerts
	res.summary.AlertsErr = localAlertsErr
	for _, al := range localAlerts {
		if al.Active {
			res.summary.ActiveAlerts++
		}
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
	raw, err := runFleetPeerScript(
		hostCtx,
		host,
		buildFleetRemoteScript(sinceSec, opts.By, opts.AgentFilter, opts.LocalScan),
		buildFleetRemotePowerShellScript(sinceSec, opts.By, opts.AgentFilter, opts.LocalScan),
	)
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
	rawQuotas := parseQuotasJSON(payload.Quotas)
	quotas := filterDirectQuotas(rawQuotas)
	orgCredits := parseOrgCreditsJSON(payload.Credits, host)
	linkedRep := parseLinkedUsageJSON(payload.Linked, host)
	recentJobs, jobsPower := parseFleetJobsJSONWithTotals(payload.Jobs, host)
	inboxMsgs, inboxErr := parseFleetInboxJSONWithErr(payload.Inbox, host)
	alertItems, alertsErr := parseFleetAlertsJSONWithErr(payload.Alerts, payload.Status, host)
	hasRollup := payload.Rollup != nil && payload.Rollup.Version == usageRollupVersion

	hasAny := payload.Status != nil || hasRollup || payload.Usage != nil || len(dailyRows) > 0 || len(repoRows) > 0 || len(rawQuotas) > 0 || len(orgCredits) > 0 || len(linkedRep.Sessions) > 0 || len(recentJobs) > 0 || len(inboxMsgs) > 0 || len(alertItems) > 0
	if !hasAny {
		if err != nil {
			res.summary.Error = err.Error()
		} else {
			res.summary.Error = "no data returned from agent-coord"
		}
		return res
	}

	res.summary.Online = true
	if payload.partial {
		res.summary.Error = "partial data"
		if err != nil {
			res.summary.Error += " (" + err.Error() + ")"
		}
	}
	populateSummaryFromStatus(&res.summary, payload.Status)
	res.leases, res.queue, res.locks = extractHostStatusItems(payload.Status, host)
	shortH := shortFleetHost(host)
	res.ports = extractStatusPorts(payload.Status, shortH)
	res.diskPools = extractStatusDiskPools(payload.Status, shortH)
	res.diskMounts = extractStatusDiskMounts(payload.Status, shortH)
	if len(payload.Agents) > 0 {
		var agResp struct {
			Agents []map[string]any `json:"agents"`
		}
		if json.Unmarshal(payload.Agents, &agResp) == nil && len(agResp.Agents) > 0 {
			res.agents = parseAgentsFromStatusList(agResp.Agents, shortH)
		}
	}
	res.summary.LeasesCount = len(res.leases)
	res.summary.QueueCount = len(res.queue)
	res.summary.LocksCount = len(res.locks)
	if hasRollup {
		rl := *payload.Rollup
		if strings.TrimSpace(rl.Host) == "" {
			rl.Host = host
		}
		res.rollup = &rl
		res.daily = QueryRollup([]UsageRollup{rl}, fleetDailyWindowSec, "day", opts.AgentFilter, now).Rows
		if sinceSec >= 86400 {
			queryBy := normalizeFleetBy(opts.By)
			rep := QueryRollup([]UsageRollup{rl}, sinceSec, queryBy, opts.AgentFilter, now)
			if payload.Usage != nil && len(payload.Usage.Live) > 0 {
				res.allLive = tagHostLiveSessions(host, payload.Usage.Live)
				rep.Live = filterLiveSessionsByAgent(payload.Usage.Live, opts.AgentFilter)
			}
			res.usage = &rep
			res.live = populateSummaryFromUsage(&res.summary, host, &rep)
			res.repos = QueryRollup([]UsageRollup{rl}, sinceSec, "repo", opts.AgentFilter, now).Rows
		} else {
			if payload.Usage != nil {
				res.usage = payload.Usage
				res.live = populateSummaryFromUsage(&res.summary, host, payload.Usage)
				if strings.TrimSpace(opts.AgentFilter) == "" {
					res.allLive = res.live
				}
			}
			res.repos = repoRows
		}
	} else {
		if payload.Usage != nil {
			res.usage = payload.Usage
			res.live = populateSummaryFromUsage(&res.summary, host, payload.Usage)
			if strings.TrimSpace(opts.AgentFilter) == "" {
				res.allLive = res.live
			}
		}
		res.daily = dailyRows
		res.repos = repoRows
	}
	res.quotas = quotas
	res.orgCredits = orgCredits
	res.summary.OrgCredits = orgCredits
	res.linked = linkedRep
	res.summary.LinkedSessions = linkedRep.Sessions
	res.recentJobs = recentJobs
	res.jobsPower = jobsPower
	res.summary.RecentJobs = recentJobs
	res.inboxMessages = inboxMsgs
	res.summary.InboxMessages = inboxMsgs
	res.summary.InboxErr = inboxErr
	for _, msg := range inboxMsgs {
		if !msg.Read {
			res.summary.UnreadMessages++
		}
	}
	res.alerts = alertItems
	res.summary.Alerts = alertItems
	res.summary.AlertsErr = alertsErr
	for _, al := range alertItems {
		if al.Active {
			res.summary.ActiveAlerts++
		}
	}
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

func sortedHostSet(set map[string]struct{}) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for h := range set {
		out = append(out, h)
	}
	sort.Strings(out)
	return out
}

// MergeFleetUsageRows combines usage rows across hosts by Key, summing all
// token, turn, and cost counters and preserving Unpriced flags and contributing Hosts.
// When sortByKey is true (e.g. daily sparklines), rows sort chronologically by
// Key ascending; otherwise rows sort by Total descending, then Key ascending.
func MergeFleetUsageRows(rowSets [][]UsageRow, sortByKey bool) []UsageRow {
	type mergedRowAcc struct {
		row     UsageRow
		hostSet map[string]struct{}
	}
	capHint := 0
	for _, set := range rowSets {
		if len(set) > capHint {
			capHint = len(set)
		}
	}
	merged := make(map[string]*mergedRowAcc, capHint)
	normCache := map[string]string{}
	normHost := func(h string) string {
		if s, ok := normCache[h]; ok {
			return s
		}
		s := shortFleetHost(h)
		normCache[h] = s
		return s
	}
	for _, set := range rowSets {
		for _, r := range set {
			rowTotal := r.Total
			if rowTotal == 0 {
				rowTotal = r.Input + r.Output + r.CacheRead + r.CacheWrite
			}
			acc := merged[r.Key]
			if acc == nil {
				acc = &mergedRowAcc{row: UsageRow{Key: r.Key}}
				merged[r.Key] = acc
			}
			acc.row.Input += r.Input
			acc.row.Output += r.Output
			acc.row.CacheRead += r.CacheRead
			acc.row.CacheWrite += r.CacheWrite
			acc.row.Reasoning += r.Reasoning
			acc.row.Total += rowTotal
			acc.row.Turns += r.Turns
			addCostPtr(&acc.row.Cost, r.Cost)
			if r.Unpriced || (r.Cost == nil && rowTotal > 0) {
				acc.row.Unpriced = true
			}
			if len(r.Hosts) > 0 {
				if acc.hostSet == nil {
					acc.hostSet = make(map[string]struct{}, len(r.Hosts))
				}
				for _, h := range r.Hosts {
					if sh := normHost(h); sh != "" {
						acc.hostSet[sh] = struct{}{}
					}
				}
			}
		}
	}
	out := make([]UsageRow, 0, len(merged))
	for _, acc := range merged {
		if acc.row.Cost != nil {
			c := *acc.row.Cost
			acc.row.TokenCostUSD = &c
		}
		acc.row.Hosts = sortedHostSet(acc.hostSet)
		out = append(out, acc.row)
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

	type mergedRowAcc struct {
		row     UsageRow
		hostSet map[string]struct{}
	}
	capHint := len(hosts)
	if queryBy != "host" {
		for _, h := range hosts {
			if n := len(perHost[h].Rows); n > capHint {
				capHint = n
			}
		}
	}
	merged := make(map[string]*mergedRowAcc, capHint)
	totalsHostSet := make(map[string]struct{}, len(hosts))
	normCache := make(map[string]string, len(hosts))
	normHost := func(h string) string {
		if s, ok := normCache[h]; ok {
			return s
		}
		s := shortFleetHost(h)
		normCache[h] = s
		return s
	}

	unpricedModelSet := map[string]bool{}
	anyTotalsUnpriced := false

	mergeRow := func(r UsageRow, extraHost string) {
		rowTotal := r.Total
		if rowTotal == 0 {
			rowTotal = r.Input + r.Output + r.CacheRead + r.CacheWrite
		}
		acc := merged[r.Key]
		if acc == nil {
			acc = &mergedRowAcc{row: UsageRow{Key: r.Key}}
			merged[r.Key] = acc
		}
		acc.row.Input += r.Input
		acc.row.Output += r.Output
		acc.row.CacheRead += r.CacheRead
		acc.row.CacheWrite += r.CacheWrite
		acc.row.Reasoning += r.Reasoning
		acc.row.Total += rowTotal
		acc.row.Turns += r.Turns
		addCostPtr(&acc.row.Cost, r.Cost)
		if r.Unpriced || (r.Cost == nil && rowTotal > 0) {
			acc.row.Unpriced = true
		}
		if len(r.Hosts) > 0 || extraHost != "" {
			if acc.hostSet == nil {
				acc.hostSet = make(map[string]struct{}, 4)
			}
			for _, rh := range r.Hosts {
				if sh := normHost(rh); sh != "" {
					acc.hostSet[sh] = struct{}{}
					totalsHostSet[sh] = struct{}{}
				}
			}
			if extraHost != "" {
				acc.hostSet[extraHost] = struct{}{}
				totalsHostSet[extraHost] = struct{}{}
			}
		}
	}

	for _, h := range hosts {
		rep := perHost[h]
		shortH := normHost(h)
		if queryBy == "host" {
			t := rep.Totals
			if t.Total == 0 && t.Turns == 0 {
				for _, r := range rep.Rows {
					rt := r.Total
					if rt == 0 {
						rt = r.Input + r.Output + r.CacheRead + r.CacheWrite
					}
					t.Input += r.Input
					t.Output += r.Output
					t.CacheRead += r.CacheRead
					t.CacheWrite += r.CacheWrite
					t.Reasoning += r.Reasoning
					t.Total += rt
					t.Turns += r.Turns
					addCostPtr(&t.Cost, r.Cost)
					if r.Unpriced || (r.Cost == nil && rt > 0) {
						t.Unpriced = true
					}
				}
			}
			if t.Total > 0 || t.Turns > 0 {
				t.Key = shortH
				if t.Key == "" {
					t.Key = "local"
				}
				t.Hosts = nil
				mergeRow(t, t.Key)
			}
		} else {
			for _, r := range rep.Rows {
				mergeRow(r, shortH)
			}
		}
		if rep.Totals.Unpriced {
			anyTotalsUnpriced = true
		}
		for _, m := range rep.UnpricedModels {
			if m = strings.TrimSpace(m); m != "" {
				unpricedModelSet[m] = true
			}
		}
	}

	rows := make([]UsageRow, 0, len(merged))
	for _, acc := range merged {
		if acc.row.Cost != nil {
			c := *acc.row.Cost
			acc.row.TokenCostUSD = &c
		}
		acc.row.Hosts = sortedHostSet(acc.hostSet)
		rows = append(rows, acc.row)
	}
	if queryBy == "day" {
		sort.Slice(rows, func(i, j int) bool { return rows[i].Key < rows[j].Key })
	} else {
		sort.Slice(rows, func(i, j int) bool {
			if rows[i].Total != rows[j].Total {
				return rows[i].Total > rows[j].Total
			}
			return rows[i].Key < rows[j].Key
		})
	}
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
	if totals.Cost != nil {
		c := *totals.Cost
		totals.TokenCostUSD = &c
	}
	totals.Hosts = sortedHostSet(totalsHostSet)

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
	for i, known := range SupportedQuotaProviders {
		if p == known {
			return i
		}
	}
	return len(SupportedQuotaProviders)
}

// shortFleetHost normalizes SSH specs like "mac@lin-omarchy.taile584c3.ts.net"
// to a crisp display label ("lin-omarchy") without mutating connection targets.
func shortFleetHost(host string) string {
	h := strings.TrimSpace(host)
	if idx := strings.LastIndexByte(h, '@'); idx >= 0 && idx+1 < len(h) {
		h = h[idx+1:]
	}
	dot := strings.IndexByte(h, '.')
	if dot <= 0 {
		return h
	}
	if isIPAddress(h) {
		return h
	}
	return h[:dot]
}

// isLocalFleetTarget reports whether host (including SSH specs like
// "user@host.tailnet.ts.net" or FQDNs) refers to the current machine.
func isLocalFleetTarget(host string) bool {
	if IsLocalFleetHost(host) {
		return true
	}
	short := shortFleetHost(host)
	return short != "" && IsLocalFleetHost(short)
}

// fleetHostsMatch reports whether two host specs refer to the same machine
// (comparing full normalized name and short hostname).
func fleetHostsMatch(a, b string) bool {
	na := strings.ToLower(strings.TrimSpace(a))
	nb := strings.ToLower(strings.TrimSpace(b))
	if na == "" || nb == "" {
		return false
	}
	if na == nb {
		return true
	}
	sa := strings.ToLower(shortFleetHost(na))
	sb := strings.ToLower(shortFleetHost(nb))
	return sa != "" && sa == sb
}

// tagQuotaSourceHost annotates a quota Source with "@<shortHost>" unless it
// already carries a peer host provenance tag.
func tagQuotaSourceHost(src, host string) string {
	short := shortFleetHost(host)
	if short == "" {
		return src
	}
	if idx := strings.LastIndex(src, "@"); idx >= 0 {
		// Already tagged with an origin host.
		return src
	}
	if src == "" {
		return "@" + short
	}
	return src + "@" + short
}

// quotaSourceHost returns the peer host suffix after the last "@" in src,
// or "" if src does not carry a peer host provenance tag.
func quotaSourceHost(src string) string {
	idx := strings.LastIndex(src, "@")
	if idx < 0 || idx+1 >= len(src) {
		return ""
	}
	return strings.TrimSpace(src[idx+1:])
}

// isPeerBorrowedQuota reports whether a quota snapshot was adopted from another
// peer (its Source carries an "@<host>" provenance suffix) rather than directly
// observed by the host reporting it.
func isPeerBorrowedQuota(q AccountQuota) bool {
	return quotaSourceHost(q.Source) != ""
}

// filterDirectQuotas removes peer-borrowed quota entries (Source containing
// "@<peer>") so a host never re-exports borrowed snapshots as its own quotas.
func filterDirectQuotas(quotas []AccountQuota) []AccountQuota {
	if len(quotas) == 0 {
		return nil
	}
	out := make([]AccountQuota, 0, len(quotas))
	for _, q := range quotas {
		if isPeerBorrowedQuota(q) {
			continue
		}
		out = append(out, q)
	}
	return out
}

// markQuotaSourceCached transitions a quota Source to "cached" while preserving
// any "@<peer>" host suffix so peer provenance is never lost across cache reads.
func markQuotaSourceCached(src string) string {
	if idx := strings.LastIndex(src, "@"); idx >= 0 {
		return "cached" + src[idx:]
	}
	return "cached"
}

type fleetQuotaWinner struct {
	quota   AccountQuota
	host    string
	local   bool
	quality int
	prov    string
	acct    string
	name    string
}

func fleetQuotaWinnerBetter(cand, cur fleetQuotaWinner) bool {
	if cand.quality != cur.quality {
		return cand.quality > cur.quality
	}
	if cand.quota.FetchedAt != cur.quota.FetchedAt {
		return cand.quota.FetchedAt > cur.quota.FetchedAt
	}
	candDirect := !isPeerBorrowedQuota(cand.quota)
	curDirect := !isPeerBorrowedQuota(cur.quota)
	if candDirect != curDirect {
		return candDirect
	}
	candHasAcct := cand.acct != ""
	curHasAcct := cur.acct != ""
	if candHasAcct != curHasAcct {
		return candHasAcct
	}
	if cand.local != cur.local {
		return cand.local
	}
	return cand.host < cur.host
}

type quotaWindowFingerprint struct {
	group       string
	name        string
	unlimited   bool
	windowSec   int64
	resetsAt    int64
	hasLimitUSD bool
	limitUSD    float64
}

func effectiveQuotaWindowSec(w QuotaWindow) int64 {
	if w.WindowSec > 0 {
		return w.WindowSec
	}
	return inferQuotaWindowSec(w.Name)
}

func isShortRollingQuotaWindow(name string, winSec int64) bool {
	if winSec > 0 {
		return winSec < 86400
	}
	s := strings.ToLower(strings.TrimSpace(name))
	if i := strings.IndexByte(s, ' '); i > 0 {
		s = s[:i]
	}
	return s == "session" || strings.HasSuffix(s, "/session")
}

func isLongAnchorQuotaWindow(winSec int64) bool {
	return winSec >= 86400
}

func normalizeQuotaWindowFingerprints(wins []QuotaWindow) []quotaWindowFingerprint {
	out := make([]quotaWindowFingerprint, len(wins))
	for i, w := range wins {
		fp := quotaWindowFingerprint{
			group:     strings.ToLower(strings.TrimSpace(w.Group)),
			name:      strings.ToLower(strings.TrimSpace(w.Name)),
			unlimited: w.Unlimited,
			windowSec: effectiveQuotaWindowSec(w),
			resetsAt:  w.ResetsAt,
		}
		if w.LimitUSD != nil && *w.LimitUSD > 0 {
			fp.hasLimitUSD = true
			fp.limitUSD = *w.LimitUSD
		}
		out[i] = fp
	}
	slices.SortFunc(out, func(a, b quotaWindowFingerprint) int {
		if c := strings.Compare(a.group, b.group); c != 0 {
			return c
		}
		if c := strings.Compare(a.name, b.name); c != 0 {
			return c
		}
		if a.unlimited != b.unlimited {
			if a.unlimited {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.resetsAt, b.resetsAt)
	})
	return out
}

// quotaSubFingerprint caches normalized provider, plan, window fingerprints,
// and payable limit for fast zero-map cross-host subscription comparisons.
type quotaSubFingerprint struct {
	prov          string
	plan          string
	windows       []quotaWindowFingerprint
	dupKey        bool
	hasPayableLim bool
	payableLimit  float64
}

func buildQuotaSubFingerprint(q AccountQuota) quotaSubFingerprint {
	prov := strings.ToLower(strings.TrimSpace(q.Provider))
	if prov == "" {
		prov = strings.ToLower(strings.TrimSpace(q.Name))
	}
	fp := quotaSubFingerprint{
		prov: prov,
		plan: strings.ToLower(strings.TrimSpace(q.Plan)),
	}
	if len(q.Windows) > 0 {
		fp.windows = normalizeQuotaWindowFingerprints(q.Windows)
		for i := 1; i < len(fp.windows); i++ {
			if fp.windows[i].group == fp.windows[i-1].group && fp.windows[i].name == fp.windows[i-1].name {
				fp.dupKey = true
				break
			}
		}
	}
	if q.Payable != nil && q.Payable.LimitUSD != nil && *q.Payable.LimitUSD > 0 {
		fp.hasPayableLim = true
		fp.payableLimit = *q.Payable.LimitUSD
	}
	return fp
}

func sameQuotaWindowPair(wa, wb quotaWindowFingerprint) (matchedEvidence, matchedLong, shortMismatch, ok bool) {
	if wa.unlimited != wb.unlimited {
		return false, false, false, false
	}
	if wa.unlimited && wb.unlimited {
		return true, false, false, true
	}
	winSec := wa.windowSec
	if wb.windowSec > winSec {
		winSec = wb.windowSec
	}
	isShort := isShortRollingQuotaWindow(wa.name, winSec)
	isLong := isLongAnchorQuotaWindow(winSec)
	if wa.resetsAt > 0 && wb.resetsAt > 0 {
		diff := wa.resetsAt - wb.resetsAt
		if diff < 0 {
			diff = -diff
		}
		if diff <= fleetQuotaResetToleranceSec {
			return true, isLong, false, true
		}
		if isShort {
			return false, false, true, true
		}
		return false, false, false, false
	}
	if wa.resetsAt == 0 && wb.resetsAt == 0 {
		if wa.hasLimitUSD && wb.hasLimitUSD {
			if math.Abs(wa.limitUSD-wb.limitUSD) <= 0.01 {
				return true, false, false, true
			}
			return false, false, false, false
		}
		return false, false, false, true
	}
	if isShort {
		return false, false, true, true
	}
	return false, false, false, false
}

func sameQuotaSubscriptionFP(a, b *quotaSubFingerprint) bool {
	if a.prov == "" || a.prov != b.prov {
		return false
	}
	if a.plan != b.plan {
		return false
	}
	fa, fb := a.windows, b.windows
	if len(fa) == 0 || len(fb) == 0 {
		return false
	}

	hasEvidence := false
	longMatched := 0
	shortMismatch := false

	if a.dupKey || b.dupKey {
		if len(fa) != len(fb) {
			return false
		}
		for i := range fa {
			if fa[i].group != fb[i].group || fa[i].name != fb[i].name {
				return false
			}
			ev, lm, sm, ok := sameQuotaWindowPair(fa[i], fb[i])
			if !ok {
				return false
			}
			if ev {
				hasEvidence = true
			}
			if lm {
				longMatched++
			}
			if sm {
				shortMismatch = true
			}
		}
	} else {
		// Both fa and fb are strictly sorted by (group, name): two-pointer merge scan.
		i, j := 0, 0
		for i < len(fa) && j < len(fb) {
			wa, wb := fa[i], fb[j]
			c := strings.Compare(wa.group, wb.group)
			if c == 0 {
				c = strings.Compare(wa.name, wb.name)
			}
			if c == 0 {
				ev, lm, sm, ok := sameQuotaWindowPair(wa, wb)
				if !ok {
					return false
				}
				if ev {
					hasEvidence = true
				}
				if lm {
					longMatched++
				}
				if sm {
					shortMismatch = true
				}
				i++
				j++
			} else if c < 0 {
				if isShortRollingQuotaWindow(wa.name, wa.windowSec) && !wa.unlimited {
					shortMismatch = true
					i++
					continue
				}
				return false
			} else {
				if isShortRollingQuotaWindow(wb.name, wb.windowSec) && !wb.unlimited {
					shortMismatch = true
					j++
					continue
				}
				return false
			}
		}
		for ; i < len(fa); i++ {
			wa := fa[i]
			if isShortRollingQuotaWindow(wa.name, wa.windowSec) && !wa.unlimited {
				shortMismatch = true
				continue
			}
			return false
		}
		for ; j < len(fb); j++ {
			wb := fb[j]
			if isShortRollingQuotaWindow(wb.name, wb.windowSec) && !wb.unlimited {
				shortMismatch = true
				continue
			}
			return false
		}
	}

	if shortMismatch {
		return longMatched > 0
	}
	if a.hasPayableLim && b.hasPayableLim {
		if math.Abs(a.payableLimit-b.payableLimit) > 0.01 {
			return false
		}
		hasEvidence = true
	}
	return hasEvidence
}

// MergeFleetQuotas deduplicates account quotas across hosts:
//   - Drops remote cross-host peer-borrowed echoes (e.g. a remote peer returning
//     "cached@<other-host>" that it adopted from elsewhere).
//   - Default-named entries (Name == "" || Name == Provider) with wins==0
//     non-healthy status (info/unavailable/error) are suppressed whenever ANY
//     host has a healthy wins>0 quota for that provider, even if the wins==0
//     entry has a non-empty Account.
//   - Known non-empty Account: deduplicates by (Provider, Account), preferring
//     highest quality (non-error with windows), freshest FetchedAt, and direct
//     observations over peer-borrowed snapshots.
//   - Default unnamed empty-Account entries deduplicate same-subscription entries
//     whose Plan and window fingerprints match (including across short rolling
//     window rollovers when long anchor windows match within ±120s).
//   - Distinct plans, distinct long anchor ResetsAt timestamps, distinct healthy
//     known accounts, and explicitly named configured accounts (Name != Provider)
//     remain separate.
//
// Remote winners have their Source annotated with "@<host>".
func fleetQuotaOriginHostRaw(w fleetQuotaWinner) string {
	if orig := quotaSourceHost(w.quota.Source); orig != "" {
		if h := shortFleetHost(orig); h != "" {
			return h
		}
	}
	if h := shortFleetHost(w.quota.Host); h != "" {
		return h
	}
	return shortFleetHost(w.host)
}

func fleetQuotaOriginHost(w fleetQuotaWinner) string {
	return strings.ToLower(fleetQuotaOriginHostRaw(w))
}

func MergeFleetQuotas(byHost []fleetHostQuotas) []AccountQuota {
	type candEntry struct {
		winner        fleetQuotaWinner
		isDefaultName bool
	}

	providerHasHealthy := map[string]bool{}
	totalIn := 0
	for _, entry := range byHost {
		totalIn += len(entry.quotas)
	}
	all := make([]candEntry, 0, totalIn)

	for _, entry := range byHost {
		for _, q := range entry.quotas {
			// Drop remote peer-borrowed echoes (e.g. a peer re-exporting
			// "cached@<other-host>" adopted earlier from another machine).
			// Preserves already-tagged entries grouped under their own origin host
			// (such as from tuiMergeFleetAndLocalQuotas).
			if !entry.local && isPeerBorrowedQuota(q) {
				if orig := quotaSourceHost(q.Source); orig != "" && !fleetHostsMatch(orig, entry.host) {
					continue
				}
			}
			prov := strings.ToLower(strings.TrimSpace(q.Provider))
			if prov == "" {
				prov = strings.ToLower(strings.TrimSpace(q.Name))
			}
			acct := strings.ToLower(strings.TrimSpace(q.Account))
			name := strings.ToLower(strings.TrimSpace(q.Name))
			qual := fleetQuotaQuality(q)
			isDef := name == "" || name == prov
			if qual == 3 {
				providerHasHealthy[prov] = true
			}
			all = append(all, candEntry{
				winner: fleetQuotaWinner{
					quota:   q,
					host:    entry.host,
					local:   entry.local,
					quality: qual,
					prov:    prov,
					acct:    acct,
					name:    name,
				},
				isDefaultName: isDef,
			})
		}
	}
	if len(all) == 0 {
		return nil
	}

	var acctPass, namedPass, unnamedPass []candEntry
	for _, c := range all {
		// Suppress inferior default-named wins==0 noise (info/unavailable/error)
		// whenever any host has a healthy wins>0 quota for that provider, even
		// when the wins==0 entry carries a local Account identifier. Explicitly
		// configured custom accounts (Name != Provider) are preserved.
		if c.isDefaultName && len(c.winner.quota.Windows) == 0 && c.winner.quality < 3 && providerHasHealthy[c.winner.prov] {
			continue
		}
		switch {
		case c.winner.acct != "":
			acctPass = append(acctPass, c)
		case !c.isDefaultName:
			namedPass = append(namedPass, c)
		default:
			unnamedPass = append(unnamedPass, c)
		}
	}

	// Pass A: known non-empty Account -> deduplicate by (provider, account).
	type acctKey struct {
		provider string
		account  string
	}
	acctIdx := map[acctKey]int{}
	var acctWinners []fleetQuotaWinner
	for _, c := range acctPass {
		k := acctKey{provider: c.winner.prov, account: c.winner.acct}
		if idx, ok := acctIdx[k]; ok {
			if fleetQuotaWinnerBetter(c.winner, acctWinners[idx]) {
				acctWinners[idx] = c.winner
			}
		} else {
			acctIdx[k] = len(acctWinners)
			acctWinners = append(acctWinners, c.winner)
		}
	}

	// Pass B: explicitly named configured accounts with empty Account stay separate
	// per originating host (using @origin when forwarded/peer-adopted so a forwarded
	// copy and its origin collapse cleanly while distinct host-local accounts stay separate).
	type hostTargetKey struct {
		provider   string
		originHost string
		name       string
	}
	namedIdx := map[hostTargetKey]int{}
	var namedWinners []fleetQuotaWinner
	for _, c := range namedPass {
		k := hostTargetKey{
			provider:   c.winner.prov,
			originHost: fleetQuotaOriginHost(c.winner),
			name:       c.winner.name,
		}
		if idx, ok := namedIdx[k]; ok {
			if fleetQuotaWinnerBetter(c.winner, namedWinners[idx]) {
				namedWinners[idx] = c.winner
			}
		} else {
			namedIdx[k] = len(namedWinners)
			namedWinners = append(namedWinners, c.winner)
		}
	}

	// Pass C1: reconcile multiple observations of the same (provider, originHost, name)
	// target by quality and freshness before cross-host subscription matching (so a
	// rolled-over anonymous window on the same host never leaves stale duplicates).
	unnamedHostIdx := map[hostTargetKey]int{}
	var reconciledUnnamed []candEntry
	for _, c := range unnamedPass {
		k := hostTargetKey{
			provider:   c.winner.prov,
			originHost: fleetQuotaOriginHost(c.winner),
			name:       c.winner.name,
		}
		if idx, ok := unnamedHostIdx[k]; ok {
			if fleetQuotaWinnerBetter(c.winner, reconciledUnnamed[idx].winner) {
				reconciledUnnamed[idx] = c
			}
		} else {
			unnamedHostIdx[k] = len(reconciledUnnamed)
			reconciledUnnamed = append(reconciledUnnamed, c)
		}
	}

	// Pass C2: default unnamed empty-Account entries -> deduplicate same-subscription
	// entries across hosts (first checking existing known-account winners for the
	// same provider during rolling upgrades, then existing unnamed winners).
	// Precompute fingerprints once and bucket by (provider, plan) so matching
	// avoids redundant window sorting, map allocation, and cross-provider scans.
	var unnamedWinners []fleetQuotaWinner
	if len(reconciledUnnamed) > 0 {
		type provPlanKey struct {
			prov string
			plan string
		}
		type emptyStubKey struct {
			prov   string
			plan   string
			status string
			note   string
			errMsg string
		}
		type indexedFP struct {
			idx int
			fp  quotaSubFingerprint
		}

		// Index known-account winners with windows by (provider, plan) only for
		// providers present among unnamed windowed candidates.
		neededProvs := map[string]bool{}
		for _, c := range reconciledUnnamed {
			if len(c.winner.quota.Windows) > 0 {
				neededProvs[c.winner.prov] = true
			}
		}
		var acctBuckets map[provPlanKey][]indexedFP
		if len(neededProvs) > 0 && len(acctWinners) > 0 {
			acctBuckets = make(map[provPlanKey][]indexedFP, len(neededProvs))
			for i := range acctWinners {
				if !neededProvs[acctWinners[i].prov] || len(acctWinners[i].quota.Windows) == 0 {
					continue
				}
				fp := buildQuotaSubFingerprint(acctWinners[i].quota)
				bk := provPlanKey{prov: acctWinners[i].prov, plan: fp.plan}
				acctBuckets[bk] = append(acctBuckets[bk], indexedFP{idx: i, fp: fp})
			}
		}
		unnamedBuckets := make(map[provPlanKey][]indexedFP, len(neededProvs))
		emptyStubIdx := map[emptyStubKey]int{}

		for _, c := range reconciledUnnamed {
			if len(c.winner.quota.Windows) == 0 {
				ek := emptyStubKey{
					prov:   c.winner.prov,
					plan:   strings.ToLower(strings.TrimSpace(c.winner.quota.Plan)),
					status: strings.ToLower(strings.TrimSpace(c.winner.quota.Status)),
					note:   strings.TrimSpace(c.winner.quota.Note),
					errMsg: strings.TrimSpace(c.winner.quota.Error),
				}
				if idx, ok := emptyStubIdx[ek]; ok {
					if fleetQuotaWinnerBetter(c.winner, unnamedWinners[idx]) {
						unnamedWinners[idx] = c.winner
					}
				} else {
					emptyStubIdx[ek] = len(unnamedWinners)
					unnamedWinners = append(unnamedWinners, c.winner)
				}
				continue
			}

			fp := buildQuotaSubFingerprint(c.winner.quota)
			bk := provPlanKey{prov: c.winner.prov, plan: fp.plan}
			matched := false
			if bucket := acctBuckets[bk]; len(bucket) > 0 {
				for bi := range bucket {
					if sameQuotaSubscriptionFP(&fp, &bucket[bi].fp) {
						matched = true
						idx := bucket[bi].idx
						if fleetQuotaWinnerBetter(c.winner, acctWinners[idx]) {
							prevAcct := acctWinners[idx].quota.Account
							w := c.winner
							if strings.TrimSpace(w.quota.Account) == "" {
								w.quota.Account = prevAcct
								w.acct = acctWinners[idx].acct
							}
							acctWinners[idx] = w
							bucket[bi].fp = fp
						}
						break
					}
				}
			}
			if matched {
				continue
			}
			if bucket := unnamedBuckets[bk]; len(bucket) > 0 {
				for bi := range bucket {
					if sameQuotaSubscriptionFP(&fp, &bucket[bi].fp) {
						matched = true
						idx := bucket[bi].idx
						if fleetQuotaWinnerBetter(c.winner, unnamedWinners[idx]) {
							unnamedWinners[idx] = c.winner
							bucket[bi].fp = fp
						}
						break
					}
				}
			}
			if !matched {
				idx := len(unnamedWinners)
				unnamedWinners = append(unnamedWinners, c.winner)
				unnamedBuckets[bk] = append(unnamedBuckets[bk], indexedFP{idx: idx, fp: fp})
			}
		}
	}

	total := len(acctWinners) + len(namedWinners) + len(unnamedWinners)
	if total == 0 {
		return nil
	}
	out := make([]AccountQuota, 0, total)
	appendWinner := func(w fleetQuotaWinner) {
		q := cloneAccountQuota(w.quota)
		q.Host = fleetQuotaOriginHostRaw(w)
		if !w.local && w.host != "" {
			q.Source = tagQuotaSourceHost(q.Source, w.host)
		}
		out = append(out, q)
	}
	for _, w := range acctWinners {
		appendWinner(w)
	}
	for _, w := range namedWinners {
		appendWinner(w)
	}
	for _, w := range unnamedWinners {
		appendWinner(w)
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
		if out[i].Plan != out[j].Plan {
			return out[i].Plan < out[j].Plan
		}
		return out[i].Source < out[j].Source
	})
	return out
}

func fleetOrgCreditQuality(a OrgCreditAccount) int {
	switch strings.ToLower(strings.TrimSpace(a.Status)) {
	case "ok":
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(a.Source)), "cached") {
			return 4
		}
		return 5
	case "info":
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(a.Source)), "cached") {
			return 2
		}
		return 3
	default:
		if a.FetchedAt > 0 {
			return 1
		}
		return 0
	}
}

// MergeFleetOrgCredits deduplicates org credit accounts across fleet hosts by
// (Provider, Name, Org), preferring higher-quality / live / fresher readings
// and preserving each winner's originating Host.
func MergeFleetOrgCredits(byHost []fleetHostOrgCredits) *OrgCreditReport {
	type creditKey struct {
		provider string
		name     string
		org      string
	}
	type creditWinner struct {
		acct    OrgCreditAccount
		host    string
		local   bool
		quality int
	}
	winners := map[creditKey]creditWinner{}
	for _, entry := range byHost {
		for _, a := range entry.credits {
			cp := cloneOrgCreditAccount(&a)
			origin := shortFleetHost(firstNonEmpty(cp.Host, entry.host))
			cp.Host = origin
			k := creditKey{
				provider: strings.ToLower(strings.TrimSpace(cp.Provider)),
				name:     strings.ToLower(strings.TrimSpace(cp.Name)),
				org:      strings.ToLower(strings.TrimSpace(cp.Org)),
			}
			cand := creditWinner{
				acct:    cp,
				host:    origin,
				local:   entry.local,
				quality: fleetOrgCreditQuality(cp),
			}
			if cur, ok := winners[k]; ok {
				better := false
				switch {
				case cand.quality != cur.quality:
					better = cand.quality > cur.quality
				case cand.acct.FetchedAt != cur.acct.FetchedAt:
					better = cand.acct.FetchedAt > cur.acct.FetchedAt
				case cand.local != cur.local:
					better = cand.local
				default:
					better = cand.host < cur.host
				}
				if better {
					winners[k] = cand
				}
			} else {
				winners[k] = cand
			}
		}
	}
	if len(winners) == 0 {
		return nil
	}
	rep := &OrgCreditReport{
		Accounts: make([]OrgCreditAccount, 0, len(winners)),
	}
	for _, w := range winners {
		rep.Accounts = append(rep.Accounts, w.acct)
		if w.acct.FetchedAt > rep.FetchedAt {
			rep.FetchedAt = w.acct.FetchedAt
		}
		rep.TotalUsedUSD += w.acct.UsedUSD
		rep.TotalRemUSD += w.acct.RemainingUSD
	}
	sort.Slice(rep.Accounts, func(i, j int) bool {
		pi, pj := fleetProviderOrder(rep.Accounts[i].Provider), fleetProviderOrder(rep.Accounts[j].Provider)
		if pi != pj {
			return pi < pj
		}
		if rep.Accounts[i].Provider != rep.Accounts[j].Provider {
			return rep.Accounts[i].Provider < rep.Accounts[j].Provider
		}
		if rep.Accounts[i].Name != rep.Accounts[j].Name {
			return rep.Accounts[i].Name < rep.Accounts[j].Name
		}
		if rep.Accounts[i].Org != rep.Accounts[j].Org {
			return rep.Accounts[i].Org < rep.Accounts[j].Org
		}
		return rep.Accounts[i].Host < rep.Accounts[j].Host
	})
	return rep
}

const maxFleetLinkedSessions = 150

// MergeFleetLinkedReports merges LinkedUsageReports from multiple hosts,
// preserving each session's Host, optionally filtering by agentFilter, and
// combining PR metrics across hosts.
func MergeFleetLinkedReports(reports []LinkedUsageReport, sinceSec float64, agentFilter string) LinkedUsageReport {
	return mergeFleetLinkedReports(reports, sinceSec, agentFilter, maxFleetLinkedSessions)
}

func ensureSortedUniqueStrings(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	if len(s) == 1 {
		return s
	}
	for i := 1; i < len(s); i++ {
		if s[i-1] >= s[i] {
			slices.Sort(s)
			return slices.Compact(s)
		}
	}
	return s
}

func mergeFleetLinkedReports(reports []LinkedUsageReport, sinceSec float64, agentFilter string, maxSessions int) LinkedUsageReport {
	fa := strings.ToLower(strings.TrimSpace(agentFilter))
	if fa == "all" {
		fa = ""
	}
	totalSess := 0
	totalPRs := 0
	for i := range reports {
		totalSess += len(reports[i].Sessions)
		totalPRs += len(reports[i].PRs)
	}

	type sessRef struct {
		repIdx  int32
		sessIdx int32
		total   int64
	}
	var refs []sessRef
	if totalSess > 0 {
		capRefs := totalSess
		if fa != "" {
			capRefs = min(totalSess, 256)
		}
		refs = make([]sessRef, 0, capRefs)
	}

	type prMergeAcc struct {
		pr           LinkedPR
		agentSeen    map[string]struct{}
		sessSeen     map[string]struct{}
		agentsMerged bool
		sessMerged   bool
		mixedCur     bool
	}

	initPRCap := min(totalPRs, 256)
	prMap := make(map[string]*prMergeAcc, initPRCap)
	var prMeta map[string]*prMergeAcc
	if fa != "" {
		prMeta = make(map[string]*prMergeAcc, initPRCap)
	}

	mergePRMeta := func(acc *prMergeAcc, p *LinkedPR) {
		dst := &acc.pr
		if dst.Project == "" {
			dst.Project = p.Project
		}
		if dst.Number == 0 {
			dst.Number = p.Number
		}
		if dst.Title == "" {
			dst.Title = p.Title
		}
		if dst.Stage == "" {
			dst.Stage = p.Stage
		}
		dst.PRCoordCerts += p.PRCoordCerts
		dst.PRCoordRuns += p.PRCoordRuns
		if acc.agentSeen == nil {
			acc.agentSeen = make(map[string]struct{}, len(dst.Agents)+len(p.Agents))
			dedup := dst.Agents[:0]
			for _, ag := range dst.Agents {
				if _, ok := acc.agentSeen[ag]; !ok {
					acc.agentSeen[ag] = struct{}{}
					dedup = append(dedup, ag)
				}
			}
			dst.Agents = dedup
		}
		for _, ag := range p.Agents {
			if _, ok := acc.agentSeen[ag]; !ok {
				acc.agentSeen[ag] = struct{}{}
				dst.Agents = append(dst.Agents, ag)
			}
		}
		acc.agentsMerged = true
	}

	addPRPowerCost := func(acc *prMergeAcc, cost float64, cur string) {
		if cost <= 0 {
			return
		}
		pCur := firstNonEmpty(strings.TrimSpace(cur), "$")
		if acc.mixedCur {
			return
		}
		dst := &acc.pr
		if dst.CoordPowerCost == 0 && dst.CoordCurrency == "" {
			dst.CoordPowerCost = cost
			dst.CoordCurrency = pCur
		} else if dst.CoordCurrency == pCur {
			dst.CoordPowerCost += cost
		} else {
			// Mixed currencies across fleet hosts: never sum incompatible currencies.
			acc.mixedCur = true
			dst.CoordPowerCost = 0
			dst.CoordCurrency = ""
		}
	}

	for rIdx := range reports {
		rep := &reports[rIdx]
		if fa == "" {
			for sIdx := range rep.Sessions {
				refs = append(refs, sessRef{
					repIdx:  int32(rIdx),
					sessIdx: int32(sIdx),
					total:   rep.Sessions[sIdx].TotalUsage.Total(),
				})
			}
		} else {
			for sIdx := range rep.Sessions {
				if strings.EqualFold(rep.Sessions[sIdx].Kind, fa) {
					refs = append(refs, sessRef{
						repIdx:  int32(rIdx),
						sessIdx: int32(sIdx),
						total:   rep.Sessions[sIdx].TotalUsage.Total(),
					})
				}
			}
		}
		for pIdx := range rep.PRs {
			p := &rep.PRs[pIdx]
			if fa != "" {
				// Record PR metadata only; filtered PR membership & totals are derived
				// directly from matching coding-agent sessions below (since LinkedPR.Agents
				// stores pr-coord worktree names, not coding-agent kinds).
				meta := prMeta[p.Key]
				if meta == nil {
					prMeta[p.Key] = &prMergeAcc{
						pr: LinkedPR{
							Key:          p.Key,
							Project:      p.Project,
							Number:       p.Number,
							Title:        p.Title,
							Stage:        p.Stage,
							PRCoordCerts: p.PRCoordCerts,
							PRCoordRuns:  p.PRCoordRuns,
							Agents:       append([]string(nil), p.Agents...),
						},
					}
				} else {
					mergePRMeta(meta, p)
				}
				continue
			}
			acc := prMap[p.Key]
			if acc == nil {
				cp := *p
				if cp.CoordPowerCost > 0 {
					cp.CoordCurrency = firstNonEmpty(strings.TrimSpace(cp.CoordCurrency), "$")
				}
				cp.Usage = cloneTokenUsage(p.Usage)
				cp.Agents = append([]string(nil), p.Agents...)
				cp.LinkedSessions = append([]string(nil), p.LinkedSessions...)
				prMap[p.Key] = &prMergeAcc{pr: cp}
				continue
			}
			mergePRMeta(acc, p)
			dst := &acc.pr
			dst.SessionCount += p.SessionCount
			dst.SubagentCount += p.SubagentCount
			dst.Usage.Input += p.Usage.Input
			dst.Usage.Output += p.Usage.Output
			dst.Usage.CacheRead += p.Usage.CacheRead
			dst.Usage.CacheWrite += p.Usage.CacheWrite
			dst.Usage.Reasoning += p.Usage.Reasoning
			dst.Usage.Turns += p.Usage.Turns
			addCostPtr(&dst.Usage.Cost, p.Usage.Cost)
			dst.CoordJobCount += p.CoordJobCount
			dst.CoordCoreSec += p.CoordCoreSec
			dst.CoordOOMs += p.CoordOOMs
			if p.CoordEnergyWh > 0 {
				dst.CoordEnergyWh += p.CoordEnergyWh
			}
			addPRPowerCost(acc, p.CoordPowerCost, p.CoordCurrency)
			if acc.sessSeen == nil {
				acc.sessSeen = make(map[string]struct{}, len(dst.LinkedSessions)+len(p.LinkedSessions))
				dedup := dst.LinkedSessions[:0]
				for _, sid := range dst.LinkedSessions {
					if _, ok := acc.sessSeen[sid]; !ok {
						acc.sessSeen[sid] = struct{}{}
						dedup = append(dedup, sid)
					}
				}
				dst.LinkedSessions = dedup
			}
			for _, sid := range p.LinkedSessions {
				if _, ok := acc.sessSeen[sid]; !ok {
					acc.sessSeen[sid] = struct{}{}
					dst.LinkedSessions = append(dst.LinkedSessions, sid)
				}
			}
			acc.sessMerged = true
		}
	}

	if fa != "" {
		// Derive PR membership, usage, subagent, and job metrics from the
		// filtered sessions matching agentFilter.
		for i := range refs {
			s := &reports[refs[i].repIdx].Sessions[refs[i].sessIdx]
			if len(s.LinkedPRs) == 0 {
				continue
			}
			sid := s.Kind + ":" + s.Session
			for _, prKey := range s.LinkedPRs {
				acc := prMap[prKey]
				if acc == nil {
					if meta, ok := prMeta[prKey]; ok {
						cp := meta.pr
						cp.Agents = append([]string(nil), meta.pr.Agents...)
						acc = &prMergeAcc{
							pr:           cp,
							agentsMerged: meta.agentsMerged,
							sessSeen:     make(map[string]struct{}, 8),
							sessMerged:   true,
						}
					} else {
						acc = &prMergeAcc{
							pr:         LinkedPR{Key: prKey},
							sessSeen:   make(map[string]struct{}, 8),
							sessMerged: true,
						}
					}
					prMap[prKey] = acc
				}
				dst := &acc.pr
				dst.SessionCount++
				dst.SubagentCount += s.SubagentCount
				dst.Usage.Input += s.TotalUsage.Input
				dst.Usage.Output += s.TotalUsage.Output
				dst.Usage.CacheRead += s.TotalUsage.CacheRead
				dst.Usage.CacheWrite += s.TotalUsage.CacheWrite
				dst.Usage.Reasoning += s.TotalUsage.Reasoning
				dst.Usage.Turns += s.TotalUsage.Turns
				addCostPtr(&dst.Usage.Cost, s.TotalUsage.Cost)
				dst.CoordJobCount += s.CoordJobCount
				dst.CoordCoreSec += s.CoordCoreSec
				dst.CoordOOMs += s.CoordOOMs
				if s.CoordEnergyWh > 0 {
					dst.CoordEnergyWh += s.CoordEnergyWh
				}
				addPRPowerCost(acc, s.CoordPowerCost, s.CoordCurrency)
				if _, exists := acc.sessSeen[sid]; !exists {
					acc.sessSeen[sid] = struct{}{}
					dst.LinkedSessions = append(dst.LinkedSessions, sid)
				}
			}
		}
	}

	var sessions []LinkedSession
	if len(refs) > 0 {
		if len(refs) > 1 {
			// Sort compact 16-byte sessRef indices with slices.SortFunc instead of
			// copying/swapping large LinkedSession structs; breaking ties by
			// (repIdx, sessIdx) preserves exact sort.SliceStable order.
			slices.SortFunc(refs, func(a, b sessRef) int {
				sa := &reports[a.repIdx].Sessions[a.sessIdx]
				sb := &reports[b.repIdx].Sessions[b.sessIdx]
				if sa.LastTS != sb.LastTS {
					if sa.LastTS > sb.LastTS {
						return -1
					}
					return 1
				}
				if a.total != b.total {
					if a.total > b.total {
						return -1
					}
					return 1
				}
				if c := strings.Compare(sa.Host, sb.Host); c != 0 {
					return c
				}
				if c := strings.Compare(sa.Session, sb.Session); c != 0 {
					return c
				}
				if a.repIdx != b.repIdx {
					return cmp.Compare(a.repIdx, b.repIdx)
				}
				return cmp.Compare(a.sessIdx, b.sessIdx)
			})
		}
		outN := len(refs)
		if maxSessions > 0 && outN > maxSessions {
			outN = maxSessions
		}
		sessions = make([]LinkedSession, outN)
		for i := 0; i < outN; i++ {
			sessions[i] = reports[refs[i].repIdx].Sessions[refs[i].sessIdx]
		}
	}

	prAccs := make([]*prMergeAcc, 0, len(prMap))
	for _, acc := range prMap {
		if acc.agentsMerged {
			slices.Sort(acc.pr.Agents)
		} else {
			acc.pr.Agents = ensureSortedUniqueStrings(acc.pr.Agents)
		}
		if acc.sessMerged {
			slices.Sort(acc.pr.LinkedSessions)
		} else {
			acc.pr.LinkedSessions = ensureSortedUniqueStrings(acc.pr.LinkedSessions)
		}
		prAccs = append(prAccs, acc)
	}
	slices.SortFunc(prAccs, func(a, b *prMergeAcc) int {
		ta, tb := a.pr.Usage.Total(), b.pr.Usage.Total()
		if ta != tb {
			if ta > tb {
				return -1
			}
			return 1
		}
		return strings.Compare(a.pr.Key, b.pr.Key)
	})
	prs := make([]LinkedPR, len(prAccs))
	for i, acc := range prAccs {
		prs[i] = acc.pr
	}
	return LinkedUsageReport{
		SinceSec: sinceSec,
		Sessions: sessions,
		PRs:      prs,
	}
}

// MergeFleetRecentJobs merges and sorts recent jobs from all fleet hosts newest-first.
func MergeFleetRecentJobs(jobSets [][]TuiJobSummary, limit int) []TuiJobSummary {
	var out []TuiJobSummary
	for _, set := range jobSets {
		out = append(out, set...)
	}
	if len(out) == 0 {
		return nil
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].EndTS != out[j].EndTS {
			return out[i].EndTS > out[j].EndTS
		}
		if out[i].StartTS != out[j].StartTS {
			return out[i].StartTS > out[j].StartTS
		}
		if out[i].Host != out[j].Host {
			return out[i].Host < out[j].Host
		}
		return out[i].ID > out[j].ID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// ---------------------------------------------------------------- peer quota pull

const fleetPeerQuotaScript = `PATH="$HOME/.local/bin:$PATH"; if command -v agent-quota >/dev/null 2>&1; then agent-quota --cached --json; elif command -v agent-coord >/dev/null 2>&1; then agent-coord quota --cached --json; else exit 127; fi`
const fleetPeerQuotaPowerShellScript = `$env:Path = "$HOME\.local\bin;$env:Path"; if (Get-Command agent-quota -ErrorAction SilentlyContinue) { & agent-quota --cached --json } elseif (Get-Command agent-coord -ErrorAction SilentlyContinue) { & agent-coord quota --cached --json } else { exit 127 }`

func parsePeerQuotasOutput(raw []byte) []AccountQuota {
	if qs := parseQuotasJSON(raw); len(qs) > 0 {
		return qs
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	// Tolerate noisy shell login banners by scanning for JSON object or array.
	if start, end := bytes.IndexByte(trimmed, '{'), bytes.LastIndexByte(trimmed, '}'); start >= 0 && end > start {
		if qs := parseQuotasJSON(trimmed[start : end+1]); len(qs) > 0 {
			return qs
		}
	}
	if start, end := bytes.IndexByte(trimmed, '['), bytes.LastIndexByte(trimmed, ']'); start >= 0 && end > start {
		if qs := parseQuotasJSON(trimmed[start : end+1]); len(qs) > 0 {
			return qs
		}
	}
	return nil
}

func isDefaultFleetPeerQuotasFn() bool {
	return reflect.ValueOf(fleetPeerQuotasFn).Pointer() == reflect.ValueOf(defaultPullFleetPeerQuotas).Pointer()
}

type peerQuotaStreamResult struct {
	host string
	hq   fleetHostQuotas
	ok   bool
}

const fleetQuotaHostHeadStartGrace = 150 * time.Millisecond

func pullOnePeerQuota(parentCtx context.Context, host string, timeout time.Duration, earlyCancelled *atomic.Bool) (fleetHostQuotas, bool) {
	hostCtx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()
	raw, err := runFleetPeerScript(hostCtx, host, fleetPeerQuotaScript, fleetPeerQuotaPowerShellScript)
	if err != nil && len(bytes.TrimSpace(raw)) == 0 {
		// Record offline failure only for genuine errors or per-host timeouts,
		// NOT when cancelled early because all targets were already satisfied.
		if parentCtx.Err() == nil && (earlyCancelled == nil || !earlyCancelled.Load()) {
			recordFleetOfflineFailure(host, err.Error())
		}
		return fleetHostQuotas{}, false
	}
	clearFleetOfflineBackoff(host)
	qs := filterDirectQuotas(parsePeerQuotasOutput(raw))
	return fleetHostQuotas{
		host:   host,
		local:  false,
		quotas: qs,
	}, true
}

func defaultPullFleetPeerQuotas(ctx context.Context, peers []string, timeout time.Duration) []fleetHostQuotas {
	if len(peers) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = DefaultPeerQuotaPullTimeout
	}
	results := make([]fleetHostQuotas, len(peers))
	var wg sync.WaitGroup
	for i, peer := range peers {
		wg.Add(1)
		go func(idx int, host string) {
			defer restoreTerminalOnPanic()
			defer wg.Done()
			if hq, ok := pullOnePeerQuota(ctx, host, timeout, nil); ok {
				results[idx] = hq
			}
		}(i, peer)
	}
	wg.Wait()

	var out []fleetHostQuotas
	for _, r := range results {
		if r.host != "" {
			out = append(out, r)
		}
	}
	return out
}

// resolveFleetPeerQuotaTargets splits configured remote peers into warm
// in-memory cached entries and peers that need an SSH pull.
func resolveFleetPeerQuotaTargets(cfg *ElasticConfig) (warm []fleetHostQuotas, missing []string, quotaHost string) {
	specs := DiscoverFleetHostSpecs(cfg, "")
	quotaHost = fleetQuotaHost(cfg)

	localMachines := map[string]bool{}
	for _, s := range specs {
		if s.Local {
			if mk := fleetHostGroupKey(s.Machine); mk != "" {
				localMachines[mk] = true
			}
		}
	}
	machineHasActive := map[string]string{}
	for _, s := range specs {
		if s.Local || s.Disconnected {
			continue
		}
		mk := fleetHostGroupKey(s.Machine)
		if mk == "" || localMachines[mk] {
			continue
		}
		if active := getActiveMachineSibling(s.Machine); active != "" && fleetTargetMatchesSpec(active, s) {
			machineHasActive[mk] = s.Target
		}
	}

	var remotePeers []string
	seen := map[string]bool{}
	for _, s := range specs {
		h := strings.TrimSpace(s.Target)
		if h == "" || s.Local || isLocalFleetTarget(h) || s.Disconnected {
			continue
		}
		if skip, _ := checkFleetOfflineBackoff(h); skip {
			continue
		}
		if mk := fleetHostGroupKey(s.Machine); mk != "" {
			if localMachines[mk] {
				continue
			}
			if activeTarget, ok := machineHasActive[mk]; ok && !strings.EqualFold(activeTarget, h) {
				continue
			}
		}
		key := strings.ToLower(h)
		if seen[key] {
			continue
		}
		seen[key] = true
		remotePeers = append(remotePeers, h)
	}
	if quotaHost != "" && !isLocalFleetTarget(quotaHost) {
		ineligible := false
		if skip, _ := checkFleetOfflineBackoff(quotaHost); skip {
			ineligible = true
		}
		for _, s := range specs {
			if !fleetTargetMatchesSpec(quotaHost, s) {
				continue
			}
			if s.Disconnected || s.Local {
				ineligible = true
				break
			}
			if skip, _ := checkFleetOfflineBackoff(s.Target); skip {
				ineligible = true
				break
			}
			if mk := fleetHostGroupKey(s.Machine); mk != "" {
				if localMachines[mk] {
					ineligible = true
					break
				}
				if activeTarget, ok := machineHasActive[mk]; ok && !strings.EqualFold(activeTarget, s.Target) {
					ineligible = true
					break
				}
			}
		}
		if !ineligible {
			matchedIdx := -1
			for i, h := range remotePeers {
				if fleetHostsMatch(h, quotaHost) {
					matchedIdx = i
					break
				}
			}
			if matchedIdx > 0 {
				matched := remotePeers[matchedIdx]
				copy(remotePeers[1:matchedIdx+1], remotePeers[0:matchedIdx])
				remotePeers[0] = matched
			} else if matchedIdx < 0 {
				remotePeers = append([]string{quotaHost}, remotePeers...)
			}
		}
	}
	if len(remotePeers) == 0 {
		return nil, nil, quotaHost
	}

	nowWall := fleetPeerMemNowFn()
	fleetPeerQuotaMemMu.RLock()
	for _, h := range remotePeers {
		key := strings.ToLower(h)
		entry, ok := fleetPeerQuotaMem[key]
		if !ok || nowWall.Sub(entry.fetchedAt) >= DefaultFleetCacheTTL {
			ok = false
			for _, cand := range fleetPeerQuotaMem {
				if nowWall.Sub(cand.fetchedAt) < DefaultFleetCacheTTL && fleetHostsMatch(cand.host, h) {
					entry = cand
					ok = true
					break
				}
			}
		}
		if ok {
			cloned := make([]AccountQuota, len(entry.quotas))
			for i, q := range entry.quotas {
				cloned[i] = cloneAccountQuota(q)
			}
			warm = append(warm, fleetHostQuotas{host: entry.host, local: false, quotas: cloned})
		} else {
			missing = append(missing, h)
		}
	}
	fleetPeerQuotaMemMu.RUnlock()
	return warm, missing, quotaHost
}

// collectFleetPeerQuotas returns cached quotas from configured remote fleet
// peers, preferring warm in-memory FleetCache/peer-cache results before issuing
// a bounded parallel cached-only SSH pull (zero upstream provider API calls).
func collectFleetPeerQuotas(cfg *ElasticConfig) []fleetHostQuotas {
	warm, missing, _ := resolveFleetPeerQuotaTargets(cfg)
	if len(missing) == 0 {
		return warm
	}
	pulled := fleetPeerQuotasFn(context.Background(), missing, DefaultPeerQuotaPullTimeout)
	if len(pulled) > 0 {
		recordFleetPeerQuotas(pulled)
		warm = append(warm, pulled...)
	}
	return warm
}

// collectFleetPeerQuotasStreaming pulls peer quotas while streaming each peer's
// response over a channel. As soon as allSatisfied(peers) returns true (after
// an optional short head-start grace if a configured quota_host is still in
// flight), remaining peer SSH contexts are cancelled immediately without
// waiting for hung peers or falsely flagging cancelled peers as offline.
func collectFleetPeerQuotasStreaming(cfg *ElasticConfig, allSatisfied func(peers []fleetHostQuotas) bool) []fleetHostQuotas {
	warm, missing, quotaHost := resolveFleetPeerQuotaTargets(cfg)
	if len(missing) == 0 {
		return warm
	}
	quotaHostPending := false
	if quotaHost != "" {
		for _, h := range missing {
			if fleetHostsMatch(h, quotaHost) {
				quotaHostPending = true
				break
			}
		}
	}
	if len(warm) > 0 && !quotaHostPending && allSatisfied != nil && allSatisfied(warm) {
		return warm
	}
	if !isDefaultFleetPeerQuotasFn() || allSatisfied == nil {
		pulled := fleetPeerQuotasFn(context.Background(), missing, DefaultPeerQuotaPullTimeout)
		if len(pulled) > 0 {
			recordFleetPeerQuotas(pulled)
			warm = append(warm, pulled...)
		}
		return warm
	}

	pullCtx, pullCancel := context.WithCancel(context.Background())
	defer pullCancel()
	var earlyCancelled atomic.Bool
	ch := make(chan peerQuotaStreamResult, len(missing))
	for _, peer := range missing {
		go func(host string) {
			defer restoreTerminalOnPanic()
			hq, ok := pullOnePeerQuota(pullCtx, host, DefaultPeerQuotaPullTimeout, &earlyCancelled)
			ch <- peerQuotaStreamResult{host: host, hq: hq, ok: ok}
		}(peer)
	}

	peers := append([]fleetHostQuotas(nil), warm...)
	var graceTimer *time.Timer
	var graceC <-chan time.Time
	defer func() {
		if graceTimer != nil {
			graceTimer.Stop()
		}
	}()

	satisfied := len(peers) > 0 && allSatisfied(peers)
	if satisfied && quotaHostPending {
		graceTimer = time.NewTimer(fleetQuotaHostHeadStartGrace)
		graceC = graceTimer.C
	}

	remaining := len(missing)
	for remaining > 0 {
		select {
		case msg := <-ch:
			remaining--
			if quotaHostPending && fleetHostsMatch(msg.host, quotaHost) {
				quotaHostPending = false
			}
			if msg.ok && msg.hq.host != "" {
				recordFleetPeerQuotas([]fleetHostQuotas{msg.hq})
				peers = append(peers, msg.hq)
				if !satisfied && allSatisfied(peers) {
					satisfied = true
				}
			}
			if satisfied {
				if !quotaHostPending {
					if remaining > 0 {
						earlyCancelled.Store(true)
						pullCancel()
					}
					return peers
				}
				if graceTimer == nil {
					graceTimer = time.NewTimer(fleetQuotaHostHeadStartGrace)
					graceC = graceTimer.C
				}
			}
		case <-graceC:
			earlyCancelled.Store(true)
			pullCancel()
			return peers
		}
	}
	return peers
}

// ---------------------------------------------------------------- collector

func resolveFleetCollectSpecs(cfg *ElasticConfig, opts FleetOptions) []FleetHostSpec {
	if len(opts.Hosts) == 0 {
		return DiscoverFleetHostSpecs(cfg, opts.ExplicitHosts)
	}
	cfgSpecs, _, _, _ := readFleetConfigFull(fleetConfigPath())
	explicitOverride := strings.TrimSpace(opts.ExplicitHosts) != ""
	raw := normalizeFleetHostList(opts.Hosts, false)
	return enrichExplicitSpecs(raw, cfgSpecs, !explicitOverride)
}

func annotateFleetResultSpec(res fleetHostResult, spec FleetHostSpec) fleetHostResult {
	if spec.Local {
		res.summary.Local = true
		if res.summary.Host == "" {
			res.summary.Host = LocalHostLabel()
		}
	} else if res.summary.Host == "" {
		res.summary.Host = spec.Target
	}
	if spec.Name != "" {
		res.summary.Profile = spec.Name
	}
	res.summary.Target = spec.Target
	res.summary.Machine = spec.Machine
	return res
}

func makeStandbyFleetResult(spec FleetHostSpec, activeLabel string, now int64) fleetHostResult {
	host := spec.Target
	if spec.Local {
		host = LocalHostLabel()
	}
	return fleetHostResult{
		summary: FleetHostSummary{
			Host:       host,
			Profile:    spec.Name,
			Target:     spec.Target,
			Machine:    spec.Machine,
			Local:      spec.Local,
			Online:     false,
			Standby:    true,
			StandbyFor: activeLabel,
			FetchedAt:  now,
		},
	}
}

func makeDisconnectedFleetResult(spec FleetHostSpec, now int64) fleetHostResult {
	return fleetHostResult{
		summary: FleetHostSummary{
			Host:         spec.Target,
			Profile:      spec.Name,
			Target:       spec.Target,
			Machine:      spec.Machine,
			Disconnected: true,
			Online:       false,
			FetchedAt:    now,
		},
	}
}

// collectMultiBootMachineGroup probes a group of >=2 non-disconnected OS
// profiles sharing a physical `machine` ID with zero wasted standby dials and
// instant failover when the remembered active OS drops.
func collectMultiBootMachineGroup(
	ctx context.Context,
	cfg *ElasticConfig,
	opts FleetOptions,
	now int64,
	machine string,
	specs []FleetHostSpec,
	idxs []int,
	collectLocal func(context.Context, *ElasticConfig, FleetOptions, int64) fleetHostResult,
) map[int]fleetHostResult {
	out := make(map[int]fleetHostResult, len(idxs))
	if len(idxs) == 0 {
		return out
	}

	// Case 1: local is one of the OS profiles on this machine. Collect local
	// and mark all remote siblings standby with zero SSH dials.
	for _, idx := range idxs {
		if specs[idx].Local {
			localRes := annotateFleetResultSpec(collectLocal(ctx, cfg, opts, now), specs[idx])
			out[idx] = localRes
			activeLbl := fleetHostDisplayName(localRes.summary)
			rememberActiveMachineSibling(machine, "local")
			for _, other := range idxs {
				if other == idx {
					continue
				}
				out[other] = makeStandbyFleetResult(specs[other], activeLbl, now)
			}
			return out
		}
	}

	// Case 2: all members are remote. If we remember an active sibling from a
	// previous probe, try it alone first for zero-dial standby; if it fails,
	// immediately fail over to the remaining siblings in parallel.
	rememberedIdx := -1
	if active := getActiveMachineSibling(machine); active != "" {
		for _, idx := range idxs {
			if fleetTargetMatchesSpec(active, specs[idx]) {
				rememberedIdx = idx
				break
			}
		}
	}
	var toProbe []int
	explicitOverride := strings.TrimSpace(opts.ExplicitHosts) != ""
	if rememberedIdx >= 0 {
		phase1Timeout := opts.Timeout
		if phase1Timeout <= 0 {
			phase1Timeout = DefaultFleetTimeout
		}
		if phase1Timeout > 4*time.Second {
			phase1Timeout = 4 * time.Second
		}
		phase1Ctx, phase1Cancel := context.WithTimeout(ctx, phase1Timeout)
		res := annotateFleetResultSpec(collectRemoteFleetHost(phase1Ctx, specs[rememberedIdx].Target, opts, now), specs[rememberedIdx])
		phase1Cancel()
		if res.summary.Online {
			clearFleetOfflineBackoff(specs[rememberedIdx].Target)
			out[rememberedIdx] = res
			activeLbl := fleetHostDisplayName(res.summary)
			rememberActiveMachineSibling(machine, specs[rememberedIdx].Target)
			for _, other := range idxs {
				if other == rememberedIdx {
					continue
				}
				clearFleetOfflineBackoff(specs[other].Target)
				out[other] = makeStandbyFleetResult(specs[other], activeLbl, now)
			}
			return out
		}
		// Remembered OS went offline (e.g. rebooted into another OS): clear it
		// and fail over immediately to the other siblings (bypassing backoff).
		clearActiveMachineSibling(machine)
		out[rememberedIdx] = res
		for _, other := range idxs {
			if other != rememberedIdx {
				toProbe = append(toProbe, other)
			}
		}
	} else {
		// When no active sibling is remembered and ALL non-disconnected siblings
		// are inside offline backoff, skip dialing the powered-off machine.
		if !explicitOverride {
			allBackedOff := true
			cachedErrs := make(map[int]string, len(idxs))
			for _, idx := range idxs {
				skip, lastErr := checkFleetOfflineBackoff(specs[idx].Target)
				if !skip {
					allBackedOff = false
					break
				}
				cachedErrs[idx] = lastErr
			}
			if allBackedOff {
				for _, idx := range idxs {
					out[idx] = annotateFleetResultSpec(fleetHostResult{
						summary: FleetHostSummary{
							Host:         specs[idx].Target,
							FetchedAt:    now,
							Error:        cachedErrs[idx],
							QuietOffline: isFleetLongOffline(specs[idx].Target),
						},
					}, specs[idx])
				}
				return out
			}
		}
		toProbe = append(toProbe, idxs...)
	}

	if len(toProbe) == 0 {
		return out
	}

	// Case 3: probe candidate siblings in parallel; as soon as one comes back
	// online, cancel the remaining siblings' SSH contexts so we don't wait out
	// offline ConnectTimeout delays.
	groupCtx, groupCancel := context.WithCancel(ctx)
	defer groupCancel()
	type indexedRes struct {
		idx int
		res fleetHostResult
	}
	ch := make(chan indexedRes, len(toProbe))
	for _, idx := range toProbe {
		spec := specs[idx]
		go func(i int, sp FleetHostSpec) {
			defer restoreTerminalOnPanic()
			r := annotateFleetResultSpec(collectRemoteFleetHost(groupCtx, sp.Target, opts, now), sp)
			ch <- indexedRes{idx: i, res: r}
		}(idx, spec)
	}

	winnerIdx := -1
	winnerLabel := ""
	received := 0
	for received < len(toProbe) {
		select {
		case item := <-ch:
			received++
			out[item.idx] = item.res
			if item.res.summary.Online && winnerIdx < 0 {
				winnerIdx = item.idx
				winnerLabel = fleetHostDisplayName(item.res.summary)
				rememberActiveMachineSibling(machine, specs[item.idx].Target)
				groupCancel()
			}
		case <-ctx.Done():
			for _, idx := range toProbe {
				if _, ok := out[idx]; !ok {
					out[idx] = annotateFleetResultSpec(fleetHostResult{
						summary: FleetHostSummary{Host: specs[idx].Target, FetchedAt: now, Error: "timed out"},
					}, specs[idx])
				}
			}
			received = len(toProbe)
		}
	}

	if winnerIdx >= 0 {
		clearFleetOfflineBackoff(specs[winnerIdx].Target)
		for _, idx := range idxs {
			if idx == winnerIdx {
				continue
			}
			clearFleetOfflineBackoff(specs[idx].Target)
			if cur, ok := out[idx]; ok && cur.summary.Online {
				continue
			}
			out[idx] = makeStandbyFleetResult(specs[idx], winnerLabel, now)
		}
	} else if ctx.Err() == nil {
		// Entire multi-boot machine is unreachable: back off all probed siblings.
		for _, idx := range idxs {
			if cur, ok := out[idx]; ok && !cur.summary.Online {
				recordFleetOfflineFailure(specs[idx].Target, cur.summary.Error)
				if !explicitOverride && isFleetLongOffline(specs[idx].Target) {
					cur.summary.QuietOffline = true
					out[idx] = cur
				}
			}
		}
	}
	return out
}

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

	specs := resolveFleetCollectSpecs(cfg, opts)
	collectLocal := fleetLocalCollectFn
	results := make([]fleetHostResult, len(specs))

	// Partition non-disconnected multi-boot machine groups (>=2 active specs)
	// vs standalone hosts vs manually disconnected hosts.
	machineActiveIdxs := map[string][]int{}
	for i, sp := range specs {
		if sp.Disconnected {
			continue
		}
		if mk := fleetHostGroupKey(sp.Machine); mk != "" {
			machineActiveIdxs[mk] = append(machineActiveIdxs[mk], i)
		}
	}
	inMultiBootGroup := make([]bool, len(specs))
	var multiBootOrder []string
	for _, sp := range specs {
		if sp.Disconnected {
			continue
		}
		mk := fleetHostGroupKey(sp.Machine)
		if mk != "" && len(machineActiveIdxs[mk]) >= 2 {
			if !inMultiBootGroup[machineActiveIdxs[mk][0]] {
				multiBootOrder = append(multiBootOrder, mk)
				for _, idx := range machineActiveIdxs[mk] {
					inMultiBootGroup[idx] = true
				}
			}
		}
	}

	explicitOverride := strings.TrimSpace(opts.ExplicitHosts) != ""
	pending := make([]chan fleetHostResult, len(specs))
	for i, sp := range specs {
		if sp.Disconnected {
			results[i] = makeDisconnectedFleetResult(sp, now)
			continue
		}
		if inMultiBootGroup[i] {
			continue
		}
		if !sp.Local && !explicitOverride {
			if skip, lastErr := checkFleetOfflineBackoff(sp.Target); skip {
				results[i] = annotateFleetResultSpec(fleetHostResult{
					summary: FleetHostSummary{
						Host:         sp.Target,
						FetchedAt:    now,
						Error:        lastErr,
						QuietOffline: isFleetLongOffline(sp.Target),
					},
				}, sp)
				continue
			}
		}
		pending[i] = make(chan fleetHostResult, 1)
		go func(ch chan<- fleetHostResult, spec FleetHostSpec) {
			defer restoreTerminalOnPanic()
			var r fleetHostResult
			if spec.Local {
				r = collectLocal(ctx, cfg, opts, now)
			} else {
				r = collectRemoteFleetHost(ctx, spec.Target, opts, now)
				if r.summary.Online {
					clearFleetOfflineBackoff(spec.Target)
				} else if ctx.Err() == nil {
					recordFleetOfflineFailure(spec.Target, r.summary.Error)
					if !explicitOverride && isFleetLongOffline(spec.Target) {
						r.summary.QuietOffline = true
					}
				}
			}
			ch <- annotateFleetResultSpec(r, spec)
		}(pending[i], sp)
	}

	groupChs := make([]chan map[int]fleetHostResult, len(multiBootOrder))
	for gi, mk := range multiBootOrder {
		idxs := machineActiveIdxs[mk]
		machineName := specs[idxs[0]].Machine
		groupChs[gi] = make(chan map[int]fleetHostResult, 1)
		go func(ch chan<- map[int]fleetHostResult, mName string, memberIdxs []int) {
			defer restoreTerminalOnPanic()
			ch <- collectMultiBootMachineGroup(ctx, cfg, opts, now, mName, specs, memberIdxs, collectLocal)
		}(groupChs[gi], machineName, idxs)
	}

	// Allocate ONE shared straggler grace deadline after ctx.Done() fires so
	// N slow hosts share one grace window instead of N serial grace waits.
	var graceOnce sync.Once
	var graceTimer *time.Timer
	graceDone := make(chan struct{})
	startGrace := func() <-chan struct{} {
		graceOnce.Do(func() {
			graceTimer = time.AfterFunc(fleetStragglerGrace, func() {
				close(graceDone)
			})
		})
		return graceDone
	}
	defer func() {
		if graceTimer != nil {
			graceTimer.Stop()
		}
	}()

	for i, ch := range pending {
		if ch == nil {
			continue
		}
		select {
		case results[i] = <-ch:
			continue
		default:
		}
		select {
		case results[i] = <-ch:
			continue
		case <-ctx.Done():
		}
		select {
		case results[i] = <-ch:
			continue
		default:
		}
		// Remote probes end with ctx; reading this machine's logs may not.
		select {
		case results[i] = <-ch:
		case <-startGrace():
			select {
			case results[i] = <-ch:
			default:
				results[i] = annotateFleetResultSpec(fleetHostResult{
					summary: FleetHostSummary{Host: specs[i].Target, FetchedAt: now, Error: "timed out"},
				}, specs[i])
			}
		}
	}
	for gi, ch := range groupChs {
		select {
		case grpRes := <-ch:
			for idx, r := range grpRes {
				results[idx] = r
			}
			continue
		default:
		}
		select {
		case grpRes := <-ch:
			for idx, r := range grpRes {
				results[idx] = r
			}
		case <-ctx.Done():
			select {
			case grpRes := <-ch:
				for idx, r := range grpRes {
					results[idx] = r
				}
				continue
			default:
			}
			select {
			case grpRes := <-ch:
				for idx, r := range grpRes {
					results[idx] = r
				}
			case <-startGrace():
				select {
				case grpRes := <-ch:
					for idx, r := range grpRes {
						results[idx] = r
					}
				default:
					for _, idx := range machineActiveIdxs[multiBootOrder[gi]] {
						results[idx] = annotateFleetResultSpec(fleetHostResult{
							summary: FleetHostSummary{Host: specs[idx].Target, FetchedAt: now, Error: "timed out"},
						}, specs[idx])
					}
				}
			}
		}
	}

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
	var unfilteredLive []FleetLiveSession
	hasUnfilteredLive := true
	var quotaSets []fleetHostQuotas
	var remotePeerQuotas []fleetHostQuotas
	var orgCreditSets []fleetHostOrgCredits
	var linkedSets []LinkedUsageReport
	var recentJobSets [][]TuiJobSummary
	var fleetJobsPower TuiPowerTotals
	hasFleetJobsPower := false
	var inboxSets [][]TuiInboxMessage
	var alertSets [][]TuiAlertItem
	var inboxErrs []string
	var alertErrs []string
	var allLeases []map[string]any
	var allQueue []map[string]any
	var allLocks []map[string]any
	var allPorts []TuiPortBlock
	var allDiskPools []TuiDiskPool
	var allDiskMounts []TuiDiskMount
	var allAgents []TuiRegisteredAgent

	for _, r := range results {
		snap.Hosts = append(snap.Hosts, r.summary)
		if !r.summary.Online {
			if !r.summary.Local && r.summary.Host != "" {
				remotePeerQuotas = append(remotePeerQuotas, fleetHostQuotas{
					host:   r.summary.Host,
					local:  false,
					quotas: nil,
				})
			}
			continue
		}
		if r.usage != nil {
			snap.PerHostUsage[r.summary.Host] = *r.usage
		}
		if r.rollup != nil {
			if snap.Rollups == nil {
				snap.Rollups = map[string]UsageRollup{}
			}
			snap.Rollups[r.summary.Host] = *r.rollup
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
		if len(r.allLive) > 0 {
			unfilteredLive = append(unfilteredLive, r.allLive...)
		} else if len(r.live) > 0 {
			hasUnfilteredLive = false
		}
		if !r.summary.Local && r.summary.Host != "" {
			remotePeerQuotas = append(remotePeerQuotas, fleetHostQuotas{
				host:   r.summary.Host,
				local:  false,
				quotas: r.quotas,
			})
		}
		if len(r.quotas) > 0 {
			quotaSets = append(quotaSets, fleetHostQuotas{
				host:   r.summary.Host,
				local:  r.summary.Local,
				quotas: r.quotas,
			})
		}
		if len(r.orgCredits) > 0 {
			orgCreditSets = append(orgCreditSets, fleetHostOrgCredits{
				host:    r.summary.Host,
				local:   r.summary.Local,
				credits: r.orgCredits,
			})
		}
		if len(r.linked.Sessions) > 0 || len(r.linked.PRs) > 0 {
			linkedSets = append(linkedSets, r.linked)
		}
		if len(r.leases) > 0 {
			allLeases = append(allLeases, r.leases...)
		}
		if len(r.queue) > 0 {
			allQueue = append(allQueue, r.queue...)
		}
		if len(r.locks) > 0 {
			allLocks = append(allLocks, r.locks...)
		}
		if len(r.ports) > 0 {
			allPorts = append(allPorts, r.ports...)
		}
		if len(r.diskPools) > 0 {
			allDiskPools = append(allDiskPools, r.diskPools...)
		}
		if len(r.diskMounts) > 0 {
			allDiskMounts = append(allDiskMounts, r.diskMounts...)
		}
		if len(r.agents) > 0 {
			allAgents = append(allAgents, r.agents...)
		}
		if len(r.recentJobs) > 0 {
			recentJobSets = append(recentJobSets, r.recentJobs)
		}
		if r.jobsPower.TotalWh > 0 || len(r.jobsPower.ByCurrency) > 0 || len(r.jobsPower.SeenJobKeys) > 0 {
			mergeTuiPowerTotals(&fleetJobsPower, r.jobsPower, r.summary.Local)
			hasFleetJobsPower = true
		}
		if len(r.inboxMessages) > 0 {
			inboxSets = append(inboxSets, r.inboxMessages)
		}
		if r.summary.InboxErr != "" {
			hl := firstNonEmpty(shortFleetHost(r.summary.Host), r.summary.Host)
			inboxErrs = append(inboxErrs, hl+": "+r.summary.InboxErr)
		}
		if len(r.alerts) > 0 {
			alertSets = append(alertSets, r.alerts)
		}
		if r.summary.AlertsErr != "" {
			hl := firstNonEmpty(shortFleetHost(r.summary.Host), r.summary.Host)
			alertErrs = append(alertErrs, hl+": "+r.summary.AlertsErr)
		}
	}
	if len(remotePeerQuotas) > 0 {
		recordFleetPeerQuotas(remotePeerQuotas)
	}

	snap.Usage = MergeFleetUsage(snap.PerHostUsage, sinceSec, queryBy, opts.AgentFilter, now)
	snap.Daily = MergeFleetUsageRows(dailySets, true)
	snap.ByRepo = MergeFleetUsageRows(repoSets, false)
	snap.Live = MergeFleetLive(allLive)
	if hasUnfilteredLive {
		snap.allLive = MergeFleetLive(unfilteredLive)
	} else if strings.TrimSpace(opts.AgentFilter) == "" {
		snap.allLive = snap.Live
	}
	if len(snap.Live) > 0 {
		plain := make([]LiveAgentSession, len(snap.Live))
		for i, ls := range snap.Live {
			plain[i] = ls.LiveAgentSession
		}
		snap.Usage.Live = plain
	}
	snap.Quotas = MergeFleetQuotas(quotaSets)
	snap.OrgCredits = MergeFleetOrgCredits(orgCreditSets)
	// Preserve untruncated allLinked for agent filtering & cache reslicing;
	// apply the display session cap only after selecting the requested agent.
	snap.allLinked = mergeFleetLinkedReports(linkedSets, sinceSec, "", 0)
	linkedFilter := strings.ToLower(strings.TrimSpace(opts.AgentFilter))
	if linkedFilter == "all" {
		linkedFilter = ""
	}
	if linkedFilter == "" {
		linkedSess := snap.allLinked.Sessions
		if maxFleetLinkedSessions > 0 && len(linkedSess) > maxFleetLinkedSessions {
			linkedSess = linkedSess[:maxFleetLinkedSessions:maxFleetLinkedSessions]
		}
		snap.Linked = LinkedUsageReport{
			SinceSec: snap.allLinked.SinceSec,
			Sessions: linkedSess,
			PRs:      snap.allLinked.PRs,
		}
	} else {
		snap.Linked = mergeFleetLinkedReports([]LinkedUsageReport{snap.allLinked}, sinceSec, linkedFilter, maxFleetLinkedSessions)
	}
	snap.Leases = allLeases
	snap.Queue = allQueue
	snap.Locks = allLocks
	snap.Ports = allPorts
	snap.DiskPools = allDiskPools
	snap.DiskMounts = allDiskMounts
	snap.Agents = allAgents
	snap.RecentJobs = MergeFleetRecentJobs(recentJobSets, 100)
	if hasFleetJobsPower {
		snap.JobsPower = &fleetJobsPower
	}
	snap.InboxMessages = MergeFleetInboxMessages(inboxSets, 200)
	snap.Alerts = MergeFleetAlerts(alertSets, 200)
	if len(inboxErrs) > 0 {
		snap.InboxErr = strings.Join(inboxErrs, "; ")
	}
	if len(alertErrs) > 0 {
		snap.AlertsErr = strings.Join(alertErrs, "; ")
	}
	return snap
}

// ---------------------------------------------------------------- TTL cache

type fleetCacheEntry struct {
	snap      FleetSnapshot
	fetchedAt time.Time
}

type fleetRollupEntry struct {
	rollup    UsageRollup
	fetchedAt time.Time
	stale     bool
}

type fleetFlight struct {
	done    chan struct{}
	snap    FleetSnapshot
	gen     uint64
	cancel  context.CancelFunc
	waiters int
	hosts   string
}

// FleetCache is a thread-safe in-memory TTL cache around CollectFleet with
// per-key singleflight deduplication, expired-entry eviction, and a 5-minute
// per-host UsageRollup cache (with stale-while-revalidate and optional disk
// persistence in fleet-rollup-cache.json) so TUI navigation never stampedes
// SSH probes.
type FleetCache struct {
	mu              sync.Mutex
	ttl             time.Duration
	rollupTTL       time.Duration
	now             func() time.Time
	gen             uint64
	entries         map[string]fleetCacheEntry
	baseSnaps       map[string]fleetCacheEntry
	rollups         map[string]fleetRollupEntry
	inflight        map[string]*fleetFlight
	persistRollups  bool
	rollupCachePath string
}

// NewFleetCache constructs a FleetCache with the given snapshot TTL (default 30s)
// and a 5-minute per-host UsageRollup TTL.
func NewFleetCache(ttl time.Duration) *FleetCache {
	if ttl <= 0 {
		ttl = DefaultFleetCacheTTL
	}
	return &FleetCache{
		ttl:       ttl,
		rollupTTL: DefaultFleetRollupTTL,
		now:       time.Now,
		entries:   map[string]fleetCacheEntry{},
		baseSnaps: map[string]fleetCacheEntry{},
		rollups:   map[string]fleetRollupEntry{},
		inflight:  map[string]*fleetFlight{},
	}
}

// EnableRollupDiskCache enables loading and persisting per-host UsageRollups
// in path (defaulting to <stateDir>/fleet-rollup-cache.json).
func (c *FleetCache) EnableRollupDiskCache(path string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.persistRollups = true
	c.rollupCachePath = path
	c.mu.Unlock()
}

// LoadRollupsFromDisk populates the in-memory rollup map from disk as stale
// entries (for instant stale-while-revalidate startup rendering) and returns a
// copy of all known host rollups.
func (c *FleetCache) LoadRollupsFromDisk() map[string]UsageRollup {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	path := c.rollupCachePath
	c.mu.Unlock()

	if cached, ok := LoadFleetRollupCache(path); ok && len(cached.Hosts) > 0 {
		c.mu.Lock()
		if c.rollups == nil {
			c.rollups = map[string]fleetRollupEntry{}
		}
		maxAgeSec := int64(fleetRollupMaxStaleAge.Seconds())
		for host, r := range cached.Hosts {
			if r.Version != usageRollupVersion {
				continue
			}
			if cached.UpdatedAt > 0 && r.GeneratedAt > 0 && cached.UpdatedAt-r.GeneratedAt > maxAgeSec {
				continue
			}
			if prev, exists := c.rollups[host]; !exists || r.GeneratedAt > prev.rollup.GeneratedAt {
				c.rollups[host] = fleetRollupEntry{
					rollup:    r,
					fetchedAt: time.Unix(r.GeneratedAt, 0),
					stale:     true,
				}
			}
		}
		c.mu.Unlock()
	}
	return c.Rollups()
}

// Rollups returns a snapshot copy of all cached per-host UsageRollups (both
// fresh and stale-while-revalidate entries) for instant in-memory querying.
func (c *FleetCache) Rollups() map[string]UsageRollup {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.rollups) == 0 {
		return nil
	}
	out := make(map[string]UsageRollup, len(c.rollups))
	for k, e := range c.rollups {
		out[k] = e.rollup
	}
	return out
}

// RollupsFresh reports whether this host set has already been synced with
// fresh rollups within the rollup TTL (5 minutes by default), avoiding
// redundant SSH probes when a peer is offline or already cached.
func (c *FleetCache) RollupsFresh(hosts []string, localScan bool) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	ttl := c.rollupTTL
	if ttl <= 0 {
		ttl = DefaultFleetRollupTTL
	}
	normHosts := normalizeFleetHostList(hosts, false)
	specs := resolveFleetCollectSpecs(nil, FleetOptions{Hosts: normHosts})
	hostsKey := fleetHostsBaseKey(fleetSpecsKeySignature(specs), localScan)
	if base, ok := c.baseSnaps[hostsKey]; ok && now.Sub(base.fetchedAt) < ttl {
		allOnlineHaveRollup := true
		for _, h := range base.snap.Hosts {
			if !h.Online {
				continue
			}
			entry, found := c.lookupRollupEntryLocked(h.Host)
			if !found || entry.stale || now.Sub(entry.fetchedAt) >= ttl {
				allOnlineHaveRollup = false
				break
			}
		}
		if allOnlineHaveRollup {
			return true
		}
	}
	hasRemote := false
	for _, h := range normHosts {
		if strings.TrimSpace(h) == "" || isLocalFleetTarget(h) {
			continue
		}
		hasRemote = true
		entry, ok := c.lookupRollupEntryLocked(h)
		if !ok || entry.stale || now.Sub(entry.fetchedAt) >= ttl {
			return false
		}
	}
	return hasRemote
}

func (c *FleetCache) lookupRollupEntryLocked(host string) (fleetRollupEntry, bool) {
	if len(c.rollups) == 0 {
		return fleetRollupEntry{}, false
	}
	if e, ok := c.rollups[host]; ok && e.rollup.Version == usageRollupVersion {
		return e, true
	}
	for k, e := range c.rollups {
		if e.rollup.Version != usageRollupVersion {
			continue
		}
		if fleetHostsMatch(k, host) {
			return e, true
		}
	}
	return fleetRollupEntry{}, false
}

// TTL returns the configured cache lifetime.
func fleetSpecsKeySignature(specs []FleetHostSpec) string {
	parts := make([]string, len(specs))
	for i, s := range specs {
		p := s.Target
		if s.Machine != "" {
			p += "#m=" + strings.ToLower(s.Machine)
		}
		if s.Disconnected {
			p += "#disc"
		}
		parts[i] = p
	}
	return strings.Join(parts, ",")
}

func fleetSpecsHasMultiBoot(specs []FleetHostSpec) bool {
	counts := map[string]int{}
	for _, s := range specs {
		if s.Disconnected {
			continue
		}
		if mk := fleetHostGroupKey(s.Machine); mk != "" {
			counts[mk]++
			if counts[mk] >= 2 {
				return true
			}
		}
	}
	return false
}

func fleetCacheKeyAndHosts(cfg *ElasticConfig, opts FleetOptions) (string, []string, string, bool) {
	specs := resolveFleetCollectSpecs(cfg, opts)
	hosts := make([]string, len(specs))
	for i, s := range specs {
		hosts[i] = s.Target
	}
	sig := fleetSpecsKeySignature(specs)
	sinceSec := opts.SinceSec
	if sinceSec <= 0 {
		sinceSec = 7 * 86400
	}
	key := fmt.Sprintf("%s|%d|%s|%s|%v",
		sig,
		int64(math.Round(sinceSec)),
		normalizeFleetBy(opts.By),
		strings.ToLower(strings.TrimSpace(opts.AgentFilter)),
		opts.LocalScan,
	)
	return key, hosts, sig, fleetSpecsHasMultiBoot(specs)
}

func fleetHostsBaseKey(sig string, localScan bool) string {
	return fmt.Sprintf("%s|%v", sig, localScan)
}

func fleetCacheKey(cfg *ElasticConfig, opts FleetOptions) string {
	key, _, _, _ := fleetCacheKeyAndHosts(cfg, opts)
	return key
}

func (c *FleetCache) evictExpiredLocked(now time.Time) {
	for k, e := range c.entries {
		if now.Sub(e.fetchedAt) >= c.ttl {
			delete(c.entries, k)
		}
	}
	rTTL := c.rollupTTL
	if rTTL <= 0 {
		rTTL = DefaultFleetRollupTTL
	}
	for k, e := range c.baseSnaps {
		if now.Sub(e.fetchedAt) >= rTTL {
			delete(c.baseSnaps, k)
		}
	}
}

type resliceUsageAcc struct {
	input       int64
	output      int64
	cacheRead   int64
	cacheWrite  int64
	reasoning   int64
	turns       int64
	cost        float64
	hasCost     bool
	unpriced    bool
	lastHostIdx int
	hosts       []string
}

func (a *resliceUsageAcc) add(row *UsageRollupRow, hostIdx int, hostLabel string) {
	if hostLabel != "" && a.lastHostIdx != hostIdx {
		a.lastHostIdx = hostIdx
		if !slices.Contains(a.hosts, hostLabel) {
			a.hosts = append(a.hosts, hostLabel)
		}
	}
	a.input += row.Input
	a.output += row.Output
	a.cacheRead += row.CacheRead
	a.cacheWrite += row.CacheWrite
	a.reasoning += row.Reasoning
	a.turns += row.Turns
	if row.HasCost && !math.IsNaN(row.Cost) && !math.IsInf(row.Cost, 0) {
		a.cost += row.Cost
		a.hasCost = true
	}
	if row.Unpriced || (!row.HasCost && row.Total() > 0) {
		a.unpriced = true
	}
}

func (a *resliceUsageAcc) merge(src *resliceUsageAcc, hostIdx int, hostLabel string) {
	if hostLabel != "" && a.lastHostIdx != hostIdx {
		a.lastHostIdx = hostIdx
		if !slices.Contains(a.hosts, hostLabel) {
			a.hosts = append(a.hosts, hostLabel)
		}
	}
	a.input += src.input
	a.output += src.output
	a.cacheRead += src.cacheRead
	a.cacheWrite += src.cacheWrite
	a.reasoning += src.reasoning
	a.turns += src.turns
	if src.hasCost {
		a.cost += src.cost
		a.hasCost = true
	}
	if src.unpriced {
		a.unpriced = true
	}
}

func (a *resliceUsageAcc) toUsageRow(key string) UsageRow {
	var costPtr, tokCostPtr *float64
	if a.hasCost {
		c := a.cost
		c2 := a.cost
		costPtr = &c
		tokCostPtr = &c2
	}
	var hosts []string
	if len(a.hosts) > 0 {
		hosts = make([]string, len(a.hosts))
		copy(hosts, a.hosts)
		if len(hosts) > 1 {
			slices.Sort(hosts)
		}
	}
	return UsageRow{
		Key:          key,
		Input:        a.input,
		Output:       a.output,
		CacheRead:    a.cacheRead,
		CacheWrite:   a.cacheWrite,
		Reasoning:    a.reasoning,
		Total:        a.input + a.output + a.cacheRead + a.cacheWrite,
		Turns:        a.turns,
		Cost:         costPtr,
		TokenCostUSD: tokCostPtr,
		Unpriced:     a.unpriced,
		Hosts:        hosts,
	}
}

func finalizeResliceRows(groups map[string]*resliceUsageAcc, by string) []UsageRow {
	rows := make([]UsageRow, 0, len(groups))
	for k, a := range groups {
		rows = append(rows, a.toUsageRow(k))
	}
	if by == "day" {
		slices.SortFunc(rows, func(a, b UsageRow) int {
			return strings.Compare(a.Key, b.Key)
		})
	} else {
		slices.SortFunc(rows, func(a, b UsageRow) int {
			if a.Total != b.Total {
				if a.Total > b.Total {
					return -1
				}
				return 1
			}
			return strings.Compare(a.Key, b.Key)
		})
	}
	return rows
}

func resliceFleetSnapshotFromRollups(base FleetSnapshot, hostRollups map[string]UsageRollup, opts FleetOptions, now int64) FleetSnapshot {
	if now <= 0 {
		now = time.Now().Unix()
	}
	sinceSec := opts.SinceSec
	if sinceSec <= 0 {
		sinceSec = 7 * 86400
	}
	queryBy := normalizeFleetBy(opts.By)
	filterAgent := strings.ToLower(strings.TrimSpace(opts.AgentFilter))
	if filterAgent == "all" {
		filterAgent = ""
	}

	baseLive := base.allLive
	if len(baseLive) == 0 && strings.TrimSpace(base.AgentFilter) == "" {
		baseLive = base.Live
	}
	filteredLive := filterFleetLiveSessionsByAgent(baseLive, opts.AgentFilter)

	baseLinked := base.allLinked
	if len(baseLinked.Sessions) == 0 && len(baseLinked.PRs) == 0 && strings.TrimSpace(base.AgentFilter) == "" {
		baseLinked = base.Linked
	}
	baseWin := int64(math.Round(base.SinceSec))
	reqWin := int64(math.Round(sinceSec))
	var filteredLinked LinkedUsageReport
	var reslicedJobs []TuiJobSummary
	var reslicedJobsPower *TuiPowerTotals
	switch {
	case baseWin == reqWin || baseWin <= 0:
		filteredLinked = mergeFleetLinkedReports([]LinkedUsageReport{baseLinked}, sinceSec, opts.AgentFilter, maxFleetLinkedSessions)
		reslicedJobs = append([]TuiJobSummary(nil), base.RecentJobs...)
		reslicedJobsPower = cloneTuiPowerTotals(base.JobsPower)
	case reqWin < baseWin:
		// Narrowing window: filter cached sessions and jobs to [now-sinceSec, now]
		// so out-of-window entries never leak.
		cutoff := now - reqWin
		var keptSess []LinkedSession
		for _, s := range baseLinked.Sessions {
			if s.LastTS >= cutoff {
				keptSess = append(keptSess, s)
			}
		}
		narrowed := LinkedUsageReport{SinceSec: sinceSec, Sessions: keptSess, PRs: baseLinked.PRs}
		if opts.AgentFilter != "" {
			filteredLinked = mergeFleetLinkedReports([]LinkedUsageReport{narrowed}, sinceSec, opts.AgentFilter, maxFleetLinkedSessions)
		} else {
			// Rebuild PR totals from kept sessions only so narrowed windows don't retain stale PRs.
			narrowedNoPR := LinkedUsageReport{SinceSec: sinceSec, Sessions: keptSess}
			filteredLinked = mergeFleetLinkedReports([]LinkedUsageReport{narrowedNoPR}, sinceSec, "", maxFleetLinkedSessions)
		}
		for _, j := range base.RecentJobs {
			if j.EndTS >= cutoff || j.StartTS >= cutoff {
				reslicedJobs = append(reslicedJobs, j)
			}
		}
	default:
		// Widening window: base snapshot did not collect older linked sessions/jobs.
		filteredLinked = LinkedUsageReport{SinceSec: base.SinceSec}
		reslicedJobs = nil
	}

	snap := FleetSnapshot{
		FetchedAt:     base.FetchedAt,
		SinceSec:      sinceSec,
		By:            queryBy,
		AgentFilter:   strings.TrimSpace(opts.AgentFilter),
		Hosts:         make([]FleetHostSummary, len(base.Hosts)),
		Live:          filteredLive,
		allLive:       baseLive,
		Quotas:        append([]AccountQuota(nil), base.Quotas...),
		OrgCredits:    base.OrgCredits,
		Linked:        filteredLinked,
		allLinked:     baseLinked,
		Leases:        append([]map[string]any(nil), base.Leases...),
		Queue:         append([]map[string]any(nil), base.Queue...),
		Locks:         append([]map[string]any(nil), base.Locks...),
		RecentJobs:    reslicedJobs,
		JobsPower:     reslicedJobsPower,
		InboxMessages: append([]TuiInboxMessage(nil), base.InboxMessages...),
		Alerts:        append([]TuiAlertItem(nil), base.Alerts...),
		InboxErr:      base.InboxErr,
		AlertsErr:     base.AlertsErr,
		PerHostUsage:  make(map[string]UsageReport, len(base.Hosts)),
		Rollups:       make(map[string]UsageRollup, len(hostRollups)),
	}
	for k, r := range hostRollups {
		snap.Rollups[k] = r
	}

	activeByHost := map[string]int{}
	workingByHost := map[string]int{}
	for _, ls := range filteredLive {
		switch ls.State {
		case "working":
			workingByHost[ls.Host]++
			activeByHost[ls.Host]++
		case "idle", "active":
			activeByHost[ls.Host]++
		}
	}

	days := usageWindowDays(sinceSec)
	use24h := days == 0
	todayStr := localDayStart(now, 0).Format("2006-01-02")
	var startDate string
	if !use24h {
		startDate = localDayStart(now, 1-days).Format("2006-01-02")
	}
	dailyStartDate := localDayStart(now, 1-usageWindowDays(fleetDailyWindowSec)).Format("2006-01-02")

	// Single-pass host & fleet aggregation across all online host rollups:
	// builds PerHostUsage, fleet Usage, fleet Daily (30d), and fleet ByRepo
	// without scanning rollup rows four separate times.
	fleetGroups := make(map[string]*resliceUsageAcc, 16)
	fleetTotals := resliceUsageAcc{lastHostIdx: -1}
	fleetUnpriced := map[string]bool{}
	var fleetScannedAt int64

	fleetDailyGroups := make(map[string]*resliceUsageAcc, 32)
	needRepoGroups := queryBy != "repo"
	var fleetRepoGroups map[string]*resliceUsageAcc
	if needRepoGroups {
		fleetRepoGroups = make(map[string]*resliceUsageAcc, 16)
	}

	addToGroup := func(groups map[string]*resliceUsageAcc, key string, row *UsageRollupRow, hostIdx int, hostLabel string) {
		g := groups[key]
		if g == nil {
			g = &resliceUsageAcc{lastHostIdx: -1}
			groups[key] = g
		}
		g.add(row, hostIdx, hostLabel)
	}

	minDate := startDate
	if !use24h && dailyStartDate < minDate {
		minDate = dailyStartDate
	}

	hostIdx := 0
	for i, h := range base.Hosts {
		hs := h
		if hs.Online {
			hs.ActiveSessions = activeByHost[hs.Host]
			hs.WorkingSessions = workingByHost[hs.Host]
			if r, ok := hostRollups[hs.Host]; ok {
				if r.GeneratedAt > fleetScannedAt {
					fleetScannedAt = r.GeneratedAt
				}
				hostLabel := shortFleetHost(r.Host)
				hostGroups := make(map[string]*resliceUsageAcc, 16)
				hostTotals := resliceUsageAcc{lastHostIdx: -1}
				hostHasRows := false
				hostUnpriced := map[string]bool{}

				addMainRow := func(row *UsageRollupRow) {
					hostHasRows = true
					key := rollupGroupKey(hostLabel, *row, queryBy, todayStr)
					addToGroup(hostGroups, key, row, hostIdx, hostLabel)
					hostTotals.add(row, hostIdx, hostLabel)
					if needRepoGroups {
						addToGroup(fleetRepoGroups, row.Repo, row, hostIdx, hostLabel)
					}
					if (row.Unpriced || (!row.HasCost && row.Total() > 0)) && row.Model != "" && row.Model != "unknown" {
						hostUnpriced[row.Model] = true
						fleetUnpriced[row.Model] = true
					}
				}
				addDailyRow := func(row *UsageRollupRow) {
					dayKey := row.Day
					if dayKey == "" {
						dayKey = todayStr
					}
					addToGroup(fleetDailyGroups, dayKey, row, hostIdx, hostLabel)
				}

				if use24h {
					for j := range r.Last24h {
						row := &r.Last24h[j]
						if filterAgent != "" && !strings.EqualFold(row.Kind, filterAgent) {
							continue
						}
						addMainRow(row)
					}
					for j := range r.Daily {
						row := &r.Daily[j]
						if row.Day < dailyStartDate {
							continue
						}
						if filterAgent != "" && !strings.EqualFold(row.Kind, filterAgent) {
							continue
						}
						addDailyRow(row)
					}
				} else {
					for j := range r.Daily {
						row := &r.Daily[j]
						if row.Day < minDate {
							continue
						}
						if filterAgent != "" && !strings.EqualFold(row.Kind, filterAgent) {
							continue
						}
						if row.Day >= startDate {
							addMainRow(row)
						}
						if row.Day >= dailyStartDate {
							addDailyRow(row)
						}
					}
				}

				// Fold per-host grouped accumulators into fleet accumulators once per
				// unique key instead of once per rollup row.
				if hostHasRows {
					fleetTotals.merge(&hostTotals, hostIdx, hostLabel)
					for k, hg := range hostGroups {
						fg := fleetGroups[k]
						if fg == nil {
							fg = &resliceUsageAcc{lastHostIdx: -1}
							fleetGroups[k] = fg
						}
						fg.merge(hg, hostIdx, hostLabel)
					}
				}

				unpricedList := make([]string, 0, len(hostUnpriced))
				for m := range hostUnpriced {
					unpricedList = append(unpricedList, m)
				}
				if len(unpricedList) > 1 {
					slices.Sort(unpricedList)
				}
				perTotals := hostTotals.toUsageRow("total")
				perRep := UsageReport{
					SinceSec:       sinceSec,
					By:             queryBy,
					AgentFilter:    filterAgent,
					Rows:           finalizeResliceRows(hostGroups, queryBy),
					Totals:         perTotals,
					UnpricedModels: unpricedList,
					ScannedAt:      r.GeneratedAt,
				}
				hs.TotalTokens = perTotals.Total
				hs.TotalTurns = perTotals.Turns
				hs.TotalCost = nil
				if perTotals.Cost != nil {
					cv := *perTotals.Cost
					hs.TotalCost = &cv
				}
				snap.PerHostUsage[hs.Host] = perRep
				hostIdx++
			}
		}
		snap.Hosts[i] = hs
	}

	fleetUnpricedList := make([]string, 0, len(fleetUnpriced))
	for m := range fleetUnpriced {
		fleetUnpricedList = append(fleetUnpricedList, m)
	}
	if len(fleetUnpricedList) > 1 {
		slices.Sort(fleetUnpricedList)
	}
	snap.Usage = UsageReport{
		SinceSec:       sinceSec,
		By:             queryBy,
		AgentFilter:    filterAgent,
		Rows:           finalizeResliceRows(fleetGroups, queryBy),
		Totals:         fleetTotals.toUsageRow("total"),
		UnpricedModels: fleetUnpricedList,
		ScannedAt:      fleetScannedAt,
	}
	if len(snap.Live) > 0 {
		plain := make([]LiveAgentSession, len(snap.Live))
		for i, ls := range snap.Live {
			plain[i] = ls.LiveAgentSession
		}
		snap.Usage.Live = plain
	}
	snap.Daily = finalizeResliceRows(fleetDailyGroups, "day")
	if needRepoGroups {
		snap.ByRepo = finalizeResliceRows(fleetRepoGroups, "repo")
	} else {
		snap.ByRepo = finalizeResliceRows(fleetGroups, "repo")
	}
	return snap
}

func (c *FleetCache) putEntryLocked(key string, snap FleetSnapshot, fetchedAt, now time.Time) {
	if c.entries == nil {
		c.entries = map[string]fleetCacheEntry{}
	}
	if _, exists := c.entries[key]; !exists && len(c.entries) >= maxFleetCacheEntries {
		c.evictExpiredLocked(now)
		for len(c.entries) >= maxFleetCacheEntries {
			var oldestKey string
			var oldestTime time.Time
			first := true
			for k, e := range c.entries {
				if first || e.fetchedAt.Before(oldestTime) {
					oldestKey = k
					oldestTime = e.fetchedAt
					first = false
				}
			}
			if first {
				break
			}
			delete(c.entries, oldestKey)
		}
	}
	c.entries[key] = fleetCacheEntry{snap: snap, fetchedAt: fetchedAt}
}

func (c *FleetCache) tryResliceFromRollupsLocked(hostsKey string, opts FleetOptions, now time.Time) (FleetSnapshot, time.Time, bool) {
	sinceSec := opts.SinceSec
	if sinceSec <= 0 {
		sinceSec = 7 * 86400
	}
	// Rollups store daily rows + rolling 24h; sub-24h windows (e.g. 2h) need exact bucket queries.
	if sinceSec < 86400 {
		return FleetSnapshot{}, time.Time{}, false
	}
	rTTL := c.rollupTTL
	if rTTL <= 0 {
		rTTL = DefaultFleetRollupTTL
	}
	// Keep baseSnaps metadata (host status, live sessions, quotas) fresh within
	// c.ttl so periodic refreshes never reuse stale activity past snapshot TTL.
	// Per-host remote rollups remain cached in c.rollups for c.rollupTTL (5m).
	base, ok := c.baseSnaps[hostsKey]
	if !ok || now.Sub(base.fetchedAt) >= c.ttl {
		return FleetSnapshot{}, time.Time{}, false
	}
	if opts.RequireWindowSync && int64(math.Round(base.snap.SinceSec)) != int64(math.Round(sinceSec)) {
		return FleetSnapshot{}, time.Time{}, false
	}
	// If base was captured with an AgentFilter and lacks unfiltered allLive,
	// avoid reslicing to a different AgentFilter that could miss other agents' live sessions.
	reqAgent := strings.ToLower(strings.TrimSpace(opts.AgentFilter))
	baseAgent := strings.ToLower(strings.TrimSpace(base.snap.AgentFilter))
	if baseAgent != "" && len(base.snap.allLive) == 0 && reqAgent != baseAgent {
		return FleetSnapshot{}, time.Time{}, false
	}
	nowUnix := opts.Now
	if nowUnix <= 0 {
		nowUnix = now.Unix()
	}
	onlineCount := 0
	hostRollups := make(map[string]UsageRollup, len(base.snap.Hosts))
	for _, h := range base.snap.Hosts {
		if !h.Online {
			continue
		}
		onlineCount++
		if h.Local && opts.LocalTracker != nil {
			hostRollups[h.Host] = opts.LocalTracker.Rollup(h.Host, nowUnix)
			continue
		}
		entry, found := c.lookupRollupEntryLocked(h.Host)
		if !found || entry.stale || now.Sub(entry.fetchedAt) >= rTTL {
			return FleetSnapshot{}, time.Time{}, false
		}
		hostRollups[h.Host] = entry.rollup
	}
	if onlineCount == 0 {
		return FleetSnapshot{}, time.Time{}, false
	}
	return resliceFleetSnapshotFromRollups(base.snap, hostRollups, opts, nowUnix), base.fetchedAt, true
}

// Peek returns a cached snapshot if present and still fresh, without blocking
// on network or SSH I/O.
func (c *FleetCache) Peek(cfg *ElasticConfig, opts FleetOptions) (FleetSnapshot, bool) {
	if c == nil {
		return FleetSnapshot{}, false
	}
	key, _, sig, _ := fleetCacheKeyAndHosts(cfg, opts)
	hostsKey := fleetHostsBaseKey(sig, opts.LocalScan)
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if entry, ok := c.entries[key]; ok {
		if now.Sub(entry.fetchedAt) < c.ttl {
			if !opts.RequireWindowSync || entry.snap.Linked.SinceSec == 0 ||
				int64(math.Round(entry.snap.Linked.SinceSec)) == int64(math.Round(entry.snap.SinceSec)) {
				return entry.snap, true
			}
		} else {
			delete(c.entries, key)
		}
	}
	if snap, baseFetchedAt, ok := c.tryResliceFromRollupsLocked(hostsKey, opts, now); ok {
		c.putEntryLocked(key, snap, baseFetchedAt, now)
		return snap, true
	}
	return FleetSnapshot{}, false
}

// Get returns a fresh cached FleetSnapshot or collects a new one on cache miss,
// deduplicating concurrent misses for the same key via singleflight. When fresh
// per-host UsageRollups are cached, any new (By, SinceSec, AgentFilter) view is
// resliced in-memory in < 1ms with zero SSH calls.
func (c *FleetCache) Get(ctx context.Context, cfg *ElasticConfig, opts FleetOptions) FleetSnapshot {
	if c == nil {
		return CollectFleet(ctx, cfg, opts)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	key, hosts, sig, hasMultiBoot := fleetCacheKeyAndHosts(cfg, opts)
	hostsKey := fleetHostsBaseKey(sig, opts.LocalScan)
	c.mu.Lock()
	now := c.now()
	if entry, ok := c.entries[key]; ok {
		if now.Sub(entry.fetchedAt) < c.ttl {
			if !opts.RequireWindowSync || entry.snap.Linked.SinceSec == 0 ||
				int64(math.Round(entry.snap.Linked.SinceSec)) == int64(math.Round(entry.snap.SinceSec)) {
				snap := entry.snap
				c.mu.Unlock()
				return snap
			}
		} else {
			delete(c.entries, key)
		}
	}
	if snap, baseFetchedAt, ok := c.tryResliceFromRollupsLocked(hostsKey, opts, now); ok {
		c.putEntryLocked(key, snap, baseFetchedAt, now)
		c.mu.Unlock()
		return snap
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
		return c.waitFlight(ctx, f)
	}

	startGen := c.gen
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultFleetTimeout
	}
	flightBudget := timeout + 2*time.Second
	if hasMultiBoot {
		flightBudget = timeout*2 + 2*time.Second
	}
	flightCtx, flightCancel := context.WithTimeout(context.Background(), flightBudget)
	f := &fleetFlight{
		done:    make(chan struct{}),
		gen:     startGen,
		cancel:  flightCancel,
		waiters: 1,
		hosts:   hostsKey,
	}
	// One flight nobody waits for may run on; the next one replaces it.
	for k, old := range c.inflight {
		if old.hosts == hostsKey && old.waiters == 0 {
			old.cancel()
			delete(c.inflight, k)
		}
	}
	c.inflight[key] = f
	c.mu.Unlock()

	callOpts := opts
	callOpts.Hosts = hosts
	go func() {
		defer restoreTerminalOnPanic()
		defer flightCancel()
		snap := CollectFleet(flightCtx, cfg, callOpts)
		f.snap = snap

		var diskCache *FleetRollupCacheFile
		var diskPath string

		c.mu.Lock()
		if cur, ok := c.inflight[key]; ok && cur == f {
			delete(c.inflight, key)
		}
		if c.gen == startGen && !errors.Is(flightCtx.Err(), context.Canceled) {
			nowDone := c.now()
			c.evictExpiredLocked(nowDone)
			c.putEntryLocked(key, snap, nowDone, nowDone)
			if len(snap.Rollups) > 0 {
				if c.rollups == nil {
					c.rollups = map[string]fleetRollupEntry{}
				}
				if c.baseSnaps == nil {
					c.baseSnaps = map[string]fleetCacheEntry{}
				}
				for h, r := range snap.Rollups {
					c.rollups[h] = fleetRollupEntry{
						rollup:    r,
						fetchedAt: nowDone,
						stale:     false,
					}
				}
				adHocExplicit := strings.TrimSpace(opts.ExplicitHosts) != ""
				maxStaleSec := int64(fleetRollupMaxStaleAge.Seconds())
				for h, e := range c.rollups {
					if e.rollup.GeneratedAt > 0 && nowDone.Unix()-e.rollup.GeneratedAt > maxStaleSec {
						delete(c.rollups, h)
						continue
					}
					if !adHocExplicit && len(hosts) > 0 && !fleetRollupMatchesConfiguredHost(h, hosts, snap.Hosts) {
						delete(c.rollups, h)
					}
				}
				// Preserve unfiltered allLive if an existing fresh base had it and
				// this snapshot came from a filtered sub-24h query.
				baseSnap := snap
				if len(baseSnap.allLive) == 0 && strings.TrimSpace(baseSnap.AgentFilter) != "" {
					if prev, ok := c.baseSnaps[hostsKey]; ok && len(prev.snap.allLive) > 0 {
						baseSnap.allLive = prev.snap.allLive
					}
				}
				if len(baseSnap.allLinked.Sessions) == 0 && len(baseSnap.allLinked.PRs) == 0 {
					if prev, ok := c.baseSnaps[hostsKey]; ok &&
						int64(math.Round(prev.snap.SinceSec)) == int64(math.Round(baseSnap.SinceSec)) &&
						(len(prev.snap.allLinked.Sessions) > 0 || len(prev.snap.allLinked.PRs) > 0) {
						baseSnap.allLinked = prev.snap.allLinked
					}
				}
				c.baseSnaps[hostsKey] = fleetCacheEntry{snap: baseSnap, fetchedAt: nowDone}
				if c.persistRollups {
					hostsCopy := make(map[string]UsageRollup, len(c.rollups))
					for h, e := range c.rollups {
						hostsCopy[h] = e.rollup
					}
					diskPath = c.rollupCachePath
					diskCache = &FleetRollupCacheFile{
						Version:   fleetRollupCacheVersion,
						UpdatedAt: nowDone.Unix(),
						Hosts:     hostsCopy,
					}
				}
			}
		}
		c.mu.Unlock()
		if diskCache != nil {
			_ = SaveFleetRollupCache(diskPath, *diskCache)
		}
		close(f.done)
	}()

	return c.waitFlight(ctx, f)
}

const fleetRollupMaxStaleAge = 7 * 24 * time.Hour

func fleetRollupMatchesConfiguredHost(cachedHost string, configuredHosts []string, snapHosts []FleetHostSummary) bool {
	localHost := LocalHostLabel()
	for _, h := range configuredHosts {
		if fleetHostsMatch(cachedHost, h) {
			return true
		}
		if isLocalFleetTarget(h) && fleetHostsMatch(cachedHost, localHost) {
			return true
		}
	}
	for _, sh := range snapHosts {
		if fleetHostsMatch(cachedHost, sh.Host) {
			return true
		}
	}
	return false
}

// waitFlight returns f's snapshot, or an empty one when ctx ends first. The
// flight has its own deadline and goes on without waiters: its answer is
// cached, and a repeated request joins it.
func (c *FleetCache) waitFlight(ctx context.Context, f *fleetFlight) FleetSnapshot {
	select {
	case <-f.done:
		return f.snap
	case <-ctx.Done():
		c.mu.Lock()
		f.waiters--
		c.mu.Unlock()
		return FleetSnapshot{}
	}
}

// Invalidate clears all cached snapshots and marks cached rollups stale so the
// next Get forces fresh SSH fetches while keeping stale rollups readable for
// stale-while-revalidate UI rendering.
func (c *FleetCache) Invalidate() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.gen++
	c.entries = map[string]fleetCacheEntry{}
	c.baseSnaps = map[string]fleetCacheEntry{}
	c.inflight = map[string]*fleetFlight{}
	for k, e := range c.rollups {
		e.stale = true
		c.rollups[k] = e
	}
	c.mu.Unlock()
	resetFleetPeerQuotaMemCache()
}

// ---------------------------------------------------------------- formatting & CLI

// FormatFleetHostStrip formats a compact single-line host summary strip such as:
//
//	mahyar-pro-14 — 2 │ lin-big-omarchy — 0 │ lin-omarchy — 1
//
// Unexpectedly offline hosts appear as "<host> — off". Multi-boot standby
// siblings and manually disconnected hosts fold cleanly into a trailing compact
// note (e.g. "(1 standby, 1 disc)") so they never clutter active hosts. When
// maxW > 0, the output is fitted within maxW runes, collapsing trailing hosts
// into "│ +N" when needed.
func FormatFleetHostStrip(snap FleetSnapshot, maxW int) string {
	return formatFleetHostStrip(snap, maxW, true)
}

// FormatFleetHostStripActiveOnly formats only active and unexpectedly-offline
// hosts (omitting the trailing standby/disconnected count), for contexts like
// the TUI Overview where a dedicated Standby/Off strip sits right below.
func FormatFleetHostStripActiveOnly(snap FleetSnapshot, maxW int) string {
	return formatFleetHostStrip(snap, maxW, false)
}

func formatFleetHostStrip(snap FleetSnapshot, maxW int, includeFolded bool) string {
	if len(snap.Hosts) == 0 {
		return ""
	}
	var segs []string
	standbyCount := 0
	quietOffCount := 0
	discCount := 0
	for _, h := range snap.Hosts {
		if h.Disconnected {
			discCount++
			continue
		}
		if h.Standby {
			standbyCount++
			continue
		}
		if !h.Online && h.QuietOffline {
			quietOffCount++
			continue
		}
		lbl := fleetHostDisplayName(h)
		if h.Online {
			segs = append(segs, fmt.Sprintf("%s — %d", lbl, h.ActiveSessions))
		} else {
			segs = append(segs, fmt.Sprintf("%s — off", lbl))
		}
	}
	if includeFolded && (standbyCount > 0 || quietOffCount > 0 || discCount > 0) {
		var folded []string
		if standbyCount > 0 {
			folded = append(folded, fmt.Sprintf("%d standby", standbyCount))
		}
		if quietOffCount > 0 {
			folded = append(folded, fmt.Sprintf("%d off", quietOffCount))
		}
		if discCount > 0 {
			folded = append(folded, fmt.Sprintf("%d disc", discCount))
		}
		segs = append(segs, "("+strings.Join(folded, ", ")+")")
	}
	if len(segs) == 0 {
		return ""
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
	onlineCount, expectedCount, standbyCount, discCount := 0, 0, 0, 0
	for _, h := range snap.Hosts {
		switch {
		case h.Disconnected:
			discCount++
		case h.Standby:
			standbyCount++
		default:
			expectedCount++
			if h.Online {
				onlineCount++
			}
		}
	}
	if strip := FormatFleetHostStrip(snap, 0); strip != "" {
		hdr := fmt.Sprintf("fleet (%d/%d online", onlineCount, expectedCount)
		if standbyCount > 0 {
			hdr += fmt.Sprintf(", %d standby", standbyCount)
		}
		if discCount > 0 {
			hdr += fmt.Sprintf(", %d disc", discCount)
		}
		fmt.Fprintf(&sb, "%s): %s\n", hdr, strip)
	}
	if len(snap.Hosts) > 0 {
		clustered := clusterFleetHostSummaries(snap.Hosts)
		fmt.Fprintf(&sb, "%-28s %-7s %4s %9s %7s %9s %9s %13s %7s\n",
			"HOST", "STATUS", "SESS", "TOTAL", "TURNS", "TOK_COST", "CORES", "MEM", "LATENCY")
		for _, ch := range clustered {
			h := ch.Summary
			name := fleetHostDisplayName(h)
			if ch.Connector != "" {
				name = ch.Connector + " " + name
			}
			if ch.IsLead && ch.MachineTag != "" {
				name += fmt.Sprintf(" [%s]", ch.MachineTag)
			}
			if h.Local {
				name += " *"
			}
			if h.Disconnected {
				fmt.Fprintf(&sb, "%-28s %-7s %4s %9s %7s %9s %9s %13s %7s\n",
					truncateRunes(name, 28), "disc", "-", "-", "-", "-", "-", "-", "-")
				continue
			}
			if h.Standby {
				line := fmt.Sprintf("%-28s %-7s %4s %9s %7s %9s %9s %13s %7s",
					truncateRunes(name, 28), "standby", "-", "-", "-", "-", "-", "-", "-")
				if h.StandbyFor != "" {
					line += "  (" + h.StandbyFor + " online)"
				}
				sb.WriteString(line + "\n")
				continue
			}
			lat := fmt.Sprintf("%dms", h.LatencyMS)
			if !h.Online {
				line := fmt.Sprintf("%-28s %-7s %4s %9s %7s %9s %9s %13s %7s",
					truncateRunes(name, 28), "offline", "-", "-", "-", "-", "-", "-", lat)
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
			fmt.Fprintf(&sb, "%-28s %-7s %4d %9s %7d %9s %9s %13s %7s\n",
				truncateRunes(name, 28), "online", h.ActiveSessions,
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
		strings.ToUpper(rep.By), "INPUT", "OUTPUT", "CACHE_R", "CACHE_W", "TOTAL", "TURNS", "TOK_COST")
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
