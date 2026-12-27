package meter

// Incremental coding-agent token & cost usage tracker (borrowing design ideas
// from bedside/src/agents). Reads only session logs each agent already writes,
// aggregates into 15-minute UTC buckets, and persists offsets + buckets in
// <stateDir>/usage.json so rescans only touch appended bytes.

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	usageStateVersion            = 3
	usageProviderBackfillVersion = 1
	usageBucketSec               = 900 // 15-minute UTC buckets
	usageRetentionDay            = 365
	usageScanInterval            = 30.0 // background service scan interval (seconds)
	usageActiveSec               = 300  // 5 min: active session
	usageWorkingSec              = 30   // 30 s: actively writing
	usageOpenSec                 = 1800 // 30 min: open turn still counts as working
)

// UsageOptions configures root paths for UsageTracker (tests inject temp dirs).
type UsageOptions struct {
	StatePath            string
	HomeDir              string
	ClaudeDir            string
	CodexDir             string
	OpenCodeDir          string
	DSHDir               string
	ConfigDir            string
	CatalogPath          string
	AllowNetPriceRefresh bool
	Retention            int // days; 0 uses usageRetentionDay
}

// TrackedFile holds incremental tailing state for one session log file.
type TrackedFile struct {
	Kind       string           `json:"kind"`
	Offset     int64            `json:"offset"`
	Size       int64            `json:"size"`
	MtimeNS    int64            `json:"mtime_ns"`
	AuxMtime   int64            `json:"aux_mtime,omitempty"` // grok usage.json mtime
	AuxSize    int64            `json:"aux_size,omitempty"`
	Ctx        ParseCtx         `json:"ctx"`
	VSCodeTail *vscodeTailState `json:"vscode_tail,omitempty"`
}

// OpenCodeState tracks incremental query state for one opencode.db file.
type OpenCodeState struct {
	CursorMS      int64            `json:"cursor_ms"`
	DBSize        int64            `json:"db_size"`
	DBMtime       int64            `json:"db_mtime"`
	WALSize       int64            `json:"wal_size"`
	WALMtime      int64            `json:"wal_mtime"`
	SchemaVersion int64            `json:"schema_version,omitempty"`
	RecentIDs     map[string]int64 `json:"recent_ids,omitempty"` // msgID -> completed_ms
}

// PendingOpenRouterCost tracks a DSH OpenRouter generation emitted with an
// estimated cost while its exact generation receipt lookup is still pending.
type PendingOpenRouterCost struct {
	GenID          string       `json:"gen_id"`
	TS             int64        `json:"ts"`
	FilePath       string       `json:"file_path,omitempty"`
	BucketKey      string       `json:"bucket_key"`
	Provider       string       `json:"provider"`
	Model          string       `json:"model"`
	RequestedModel string       `json:"requested_model,omitempty"`
	Part           EstimatePart `json:"part"`
	EstCost        *float64     `json:"est_cost,omitempty"`
}

// UsageBucket is one 15-minute UTC aggregate row.
type UsageBucket struct {
	TS       int64      `json:"ts"`
	Kind     string     `json:"kind"`
	Provider string     `json:"provider,omitempty"`
	Model    string     `json:"model"`
	Repo     string     `json:"repo"`
	Usage    TokenUsage `json:"usage"`
}

// UsageState is persisted to <stateDir>/usage.json.
type UsageState struct {
	Version           int                               `json:"version"`
	ProviderBackfill  int                               `json:"provider_backfill,omitempty"`
	ColdCutoff        int64                             `json:"cold_cutoff,omitempty"`
	ColdMinTS         int64                             `json:"cold_min_ts,omitempty"`
	Files             map[string]*TrackedFile           `json:"files"`
	Seen              SeenResponses                     `json:"seen"`
	OpenCode          map[string]*OpenCodeState         `json:"opencode,omitempty"`
	Buckets           map[string]*UsageBucket           `json:"buckets"`
	Limits            map[string]*LocalLimit            `json:"limits,omitempty"`
	PendingOpenRouter map[string]*PendingOpenRouterCost `json:"pending_openrouter,omitempty"`
	Prices            string                            `json:"prices,omitempty"` // id of the table the estimates were made with
}

// UsageRow is one grouped summary row returned by UsageTracker.Query.
type UsageRow struct {
	Key          string   `json:"key"`
	Input        int64    `json:"input"`
	Output       int64    `json:"output"`
	CacheRead    int64    `json:"cache_read"`
	CacheWrite   int64    `json:"cache_write"`
	Reasoning    int64    `json:"reasoning,omitempty"`
	Total        int64    `json:"total"`
	Turns        int64    `json:"turns"`
	Cost         *float64 `json:"cost,omitempty"`
	TokenCostUSD *float64 `json:"token_cost_usd,omitempty"`
	Unpriced     bool     `json:"unpriced,omitempty"`
	Hosts        []string `json:"hosts,omitempty"`
}

// LiveAgentSession describes a recently active coding-agent session.
type LiveAgentSession struct {
	Kind    string     `json:"kind"`
	Session string     `json:"session"`
	Repo    string     `json:"repo"`
	Branch  string     `json:"branch,omitempty"`
	Model   string     `json:"model,omitempty"`
	Title   string     `json:"title,omitempty"`
	State   string     `json:"state"` // "working", "idle", or "recent"
	LastTS  int64      `json:"last_ts"`
	Sub     bool       `json:"sub,omitempty"`
	BG      int        `json:"bg,omitempty"`
	Usage   TokenUsage `json:"usage"`
}

// UsageReport is the full JSON/text report for "agent-coord usage".
type UsageReport struct {
	SinceSec       float64            `json:"since_seconds"`
	By             string             `json:"by"`
	AgentFilter    string             `json:"agent_filter,omitempty"`
	Rows           []UsageRow         `json:"rows"`
	Totals         UsageRow           `json:"totals"`
	UnpricedModels []string           `json:"unpriced_models,omitempty"`
	Live           []LiveAgentSession `json:"live,omitempty"`
	ScannedAt      int64              `json:"scanned_at"`
}

type agyMetaCacheKey struct {
	histExists bool
	histSize   int64
	histMtime  int64
	dbExists   bool
	dbSize     int64
	dbMtime    int64
	walExists  bool
	walSize    int64
	walMtime   int64
}

// UsageTracker incrementally tails coding-agent logs and serves aggregated
// usage reports. Safe for concurrent access.
type UsageTracker struct {
	scanMu               sync.Mutex // serializes Scan() without blocking Query/analytics readers
	mu                   sync.Mutex // guards state, loaded, dirty, lastScan, schemas, agyMeta*
	opts                 UsageOptions
	prices               *PriceTable
	pricesInfo           os.FileInfo // prices.toml as last read
	catalogInfo          os.FileInfo // prices_catalog.json as last read
	pricesID             string
	state                *UsageState
	stateRev             uint64 // monotonic revision bumped on every state/Files/Buckets mutation under mu
	loaded               bool
	dirty                bool
	fileInfo             os.FileInfo // usage.json as last read or written; nil if missing
	coldPath             string      // active cold archive path (.bin.zst or legacy .json.zst)
	coldFileInfo         os.FileInfo // cold archive as last read or written; nil if missing
	coldCutoff           int64       // buckets with TS < coldCutoff live in cold archive
	coldMinTS            int64       // minimum bucket TS in cold archive
	coldLoaded           bool        // true once cold archive buckets are merged into u.state.Buckets
	coldDirty            bool
	coldBucketCount      int
	hotBuckets           map[string]*UsageBucket // buckets with TS >= coldCutoff when coldCutoff > 0
	coldRollup           coldRollupCache
	skipColdLoad         bool // internal guard for hot-only callers invoking external methods (e.g. sessions)
	isStage              bool // true for per-surface staging trackers in Scan()
	readOnly             bool // usage.json can't be read and must not be replaced
	lastScan             int64
	lastRollupAt         int64
	schemas              map[string]*openCodeSchema
	hermesSchemas        map[string]*hermesSchema
	agyMetaCached        bool
	agyMetaKey           agyMetaCacheKey
	agyMetaData          map[string]agyMetaEntry
	filesBase            map[string]*TrackedFile   // optional read-only base view for COW surface staging
	openCodeBase         map[string]*OpenCodeState // optional read-only base view for COW surface staging
	limitsBase           map[string]*LocalLimit    // optional read-only base view for COW surface staging
	planUsageHistCache   []planUsageHistCacheEntry // stat-cache for Claude Desktop plan-usage-history.json
	planUsageHistBase    []planUsageHistCacheEntry // read-only view for COW surface staging
	planUsageHistUpdated bool
}

func (u *UsageTracker) bumpStateRevLocked() {
	u.stateRev++
}

func newUsageTracker(opts UsageOptions) *UsageTracker {
	if opts.HomeDir == "" {
		opts.HomeDir = homeDir()
	}
	if opts.StatePath == "" {
		opts.StatePath = filepath.Join(meterStateDir(), "usage.json")
	}
	if opts.CatalogPath == "" && opts.StatePath != "" {
		opts.CatalogPath = filepath.Join(filepath.Dir(opts.StatePath), "prices_catalog.json")
	}
	if opts.Retention <= 0 {
		opts.Retention = usageRetentionDay
	}
	pricesInfo, catalogInfo := statPriceTableFiles(opts.ConfigDir, opts.CatalogPath)
	prices := loadPriceTableWithCatalog(opts.ConfigDir, opts.CatalogPath)
	return &UsageTracker{
		opts:          opts,
		prices:        prices,
		pricesInfo:    pricesInfo,
		catalogInfo:   catalogInfo,
		pricesID:      prices.id(),
		schemas:       map[string]*openCodeSchema{},
		hermesSchemas: map[string]*hermesSchema{},
	}
}

func emptyUsageState() *UsageState {
	return &UsageState{
		Version:  usageStateVersion,
		Files:    map[string]*TrackedFile{},
		Seen:     SeenResponses{Keys: map[string]int64{}},
		OpenCode: map[string]*OpenCodeState{},
		Buckets:  map[string]*UsageBucket{},
		Limits:   map[string]*LocalLimit{},
	}
}

func writeUsageStateAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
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
	if _, err := f.Write(data); err != nil {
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

type usageSavePlan struct {
	statePath     string
	stateData     []byte
	coldPath      string
	coldCachePath string
	coldData      []byte
	coldBuckets   map[string]*UsageBucket
	cutoff        int64
	minTS         int64
	saveCold      bool
}

func (u *UsageTracker) prepareUsageSaveLocked(now int64) (usageSavePlan, bool) {
	if !u.dirty || u.opts.StatePath == "" || u.readOnly {
		return usageSavePlan{}, false
	}
	if now <= 0 {
		now = u.lastScan
	}
	if now <= 0 {
		now = time.Now().Unix()
	}
	var desiredCutoff int64
	if now > usageColdAgeSec {
		desiredCutoff = ((now - usageColdAgeSec) / usageBucketSec) * usageBucketSec
	}
	targetCutoff := u.coldCutoff
	saveCold := u.coldDirty
	if !saveCold && u.coldCutoff > 0 && !u.coldLoaded {
		// Safety check: if any bucket in memory sits below coldCutoff, we must
		// merge with the cold archive before rewriting.
		for _, b := range u.state.Buckets {
			if b != nil && b.TS < u.coldCutoff {
				saveCold = true
				break
			}
		}
	}
	if desiredCutoff > 0 && (u.coldCutoff == 0 || desiredCutoff-u.coldCutoff >= usageColdRollIntervalSec) {
		inGap := false
		for _, b := range u.state.Buckets {
			if b != nil && b.TS < desiredCutoff && (u.coldCutoff == 0 || b.TS >= u.coldCutoff) {
				inGap = true
				break
			}
		}
		if inGap {
			targetCutoff = desiredCutoff
			saveCold = true
		}
	}

	// If we are about to rewrite the cold archive and cold buckets were lazily
	// skipped on startup, load them now so zero historical buckets are ever lost.
	if saveCold && !u.coldLoaded {
		u.ensureColdLoadedLocked()
		if u.readOnly {
			return usageSavePlan{}, false
		}
	}

	hotBuckets := u.state.Buckets
	var coldData []byte
	var coldBucketsToCache map[string]*UsageBucket
	coldMinTS := u.coldMinTS
	if targetCutoff > 0 {
		if !saveCold && u.coldFileInfo != nil && u.hotBucketsValidLocked() {
			// Fast hot-only save: cold archive is untouched, use indexed hot buckets directly!
			hotBuckets = u.activeHotBucketsLocked()
		} else {
			hotBuckets = make(map[string]*UsageBucket, min(len(u.state.Buckets), 1024))
			var coldBuckets map[string]*UsageBucket
			if saveCold || u.coldFileInfo == nil {
				coldBuckets = make(map[string]*UsageBucket)
				coldMinTS = 0
			}
			for k, b := range u.state.Buckets {
				if b == nil {
					continue
				}
				if b.TS < targetCutoff {
					if coldBuckets != nil {
						coldBuckets[k] = b
						if b.TS > 0 && (coldMinTS == 0 || b.TS < coldMinTS) {
							coldMinTS = b.TS
						}
					}
				} else {
					hotBuckets[k] = b
				}
			}
			if coldBuckets != nil && (len(coldBuckets) > 0 || u.coldFileInfo != nil) {
				encoded, err := encodeUsageColdState(coldBuckets)
				if err != nil {
					warnf("cold usage encode failed: %v", err)
					hotBuckets = u.state.Buckets
					saveCold = false
					targetCutoff = u.coldCutoff
					coldMinTS = u.coldMinTS
				} else {
					coldData = encoded
					coldBucketsToCache = coldBuckets
					saveCold = true
				}
			} else {
				saveCold = false
				if u.coldFileInfo == nil && len(hotBuckets) == len(u.state.Buckets) {
					targetCutoff = 0
					coldMinTS = 0
				}
			}
		}
	}

	hotState := *u.state
	hotState.Buckets = hotBuckets
	hotState.ColdCutoff = targetCutoff
	hotState.ColdMinTS = coldMinTS
	data, err := json.Marshal(&hotState)
	if err != nil {
		warnf("usage state marshal failed: %v", err)
		return usageSavePlan{}, false
	}
	return usageSavePlan{
		statePath:     u.opts.StatePath,
		stateData:     data,
		coldPath:      usageColdPathForState(u.opts.StatePath),
		coldCachePath: usageColdCachePathForState(u.opts.StatePath),
		coldData:      coldData,
		coldBuckets:   coldBucketsToCache,
		cutoff:        targetCutoff,
		minTS:         coldMinTS,
		saveCold:      saveCold,
	}, true
}

func writeUsageSavePlan(plan usageSavePlan) (hotInfo, coldInfo os.FileInfo, coldWritten bool, err error) {
	// Crash-safe write order: write canonical cold archive (usage-cold.json.zst)
	// BEFORE hot usage.json so hot keys still win on collision if a crash occurs
	// between writes. Afterward, refresh the optional binary cache stamped with
	// usage-cold.json.zst's exact (size, mtimeNS).
	if plan.saveCold && len(plan.coldData) > 0 && plan.coldPath != "" {
		if err = writeUsageStateAtomic(plan.coldPath, plan.coldData); err != nil {
			return nil, nil, false, err
		}
		coldWritten = true
		coldInfo, _ = os.Stat(plan.coldPath)
	}
	if err = writeUsageStateAtomic(plan.statePath, plan.stateData); err != nil {
		return nil, coldInfo, coldWritten, err
	}
	if coldWritten && coldInfo != nil && plan.coldCachePath != "" && plan.coldBuckets != nil {
		if cacheData, cerr := encodeUsageColdCache(plan.coldBuckets, coldInfo.Size(), coldInfo.ModTime().UnixNano()); cerr == nil {
			_ = writeUsageStateAtomic(plan.coldCachePath, cacheData)
		}
	}
	hotInfo, err = os.Stat(plan.statePath)
	return hotInfo, coldInfo, coldWritten, err
}

func (u *UsageTracker) saveLocked() {
	now := u.lastScan
	if now <= 0 {
		now = time.Now().Unix()
	}
	plan, ok := u.prepareUsageSaveLocked(now)
	if !ok {
		return
	}
	hotInfo, coldInfo, coldWritten, err := writeUsageSavePlan(plan)
	if coldWritten {
		u.coldPath = plan.coldPath
		u.coldFileInfo = coldInfo
		u.coldCutoff = plan.cutoff
		u.coldMinTS = plan.minTS
		u.coldDirty = false
		u.coldRollup.valid = false
		u.rebuildHotBucketIndexLocked()
	}
	if err != nil {
		warnf("usage state save failed: %v", err)
		return
	}
	u.dirty = false
	u.fileInfo = hotInfo
	rollup, sidecarToSave := u.buildRollupLocked(LocalHostLabel(), now)
	rollup.PricesID = firstNonEmpty(u.pricesID, u.state.Prices)
	if sidecarToSave != nil {
		saveColdRollupSidecar(u.opts.StatePath, *sidecarToSave)
	}
	if err := SaveUsageRollup(usageRollupPathForState(u.opts.StatePath), rollup); err == nil {
		u.lastRollupAt = now
	}
}

// ---------------------------------------------------------------- discovery

func (u *UsageTracker) resolveClaudeCodexDirs() (claudeDir, codexDir string) {
	h := u.opts.HomeDir
	claudeDir = u.opts.ClaudeDir
	if claudeDir == "" {
		if v := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); v != "" {
			claudeDir = expandUser(v)
		} else {
			claudeDir = filepath.Join(h, ".claude")
		}
	}
	codexDir = u.opts.CodexDir
	if codexDir == "" {
		if v := strings.TrimSpace(os.Getenv("CODEX_HOME")); v != "" {
			codexDir = expandUser(v)
		} else {
			codexDir = filepath.Join(h, ".codex")
		}
	}
	return claudeDir, codexDir
}

func (u *UsageTracker) openCodeDBs() []string {
	dir := u.opts.OpenCodeDir
	if dir == "" {
		if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
			dir = filepath.Join(expandUser(xdg), "opencode")
		} else {
			dir = filepath.Join(u.opts.HomeDir, ".local", "share", "opencode")
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var dbs []string
	for _, e := range entries {
		name := e.Name()
		if name == "opencode.db" || (strings.HasPrefix(name, "opencode-") && strings.HasSuffix(name, ".db")) {
			dbs = append(dbs, filepath.Join(dir, name))
		}
	}
	return dbs
}

func repoLabel(cwd string) string {
	cwd = strings.TrimSpace(cwd)
	if cwd == "" {
		return "unknown"
	}
	clean := filepath.Clean(cwd)
	base := filepath.Base(clean)
	if base == "" || base == "." || base == string(filepath.Separator) {
		return "unknown"
	}
	return base
}

func bucketKey(ts int64, kind, model, repo string) string {
	return bucketKeyWithProvider(ts, kind, "", model, repo)
}

func bucketKeyWithProvider(ts int64, kind, provider, model, repo string) string {
	var stack [160]byte
	b := strconv.AppendInt(stack[:0], ts, 10)
	b = append(b, '|')
	b = append(b, kind...)
	b = append(b, '|')
	if provider != "" {
		b = append(b, provider...)
		b = append(b, '|')
	}
	b = append(b, model...)
	b = append(b, '|')
	b = append(b, repo...)
	return string(b)
}

func (u *UsageTracker) addBucketLocked(ts int64, kind, model, repo string, us TokenUsage) {
	u.addBucketWithProviderLocked(ts, kind, "", model, repo, us)
}

func (u *UsageTracker) addBucketWithProviderLocked(ts int64, kind, provider, model, repo string, us TokenUsage) {
	_ = u.addBucketOwnedLocked(ts, kind, provider, model, repo, us, false)
}

func (u *UsageTracker) addBucketOwnedLocked(ts int64, kind, provider, model, repo string, us TokenUsage, takeEst bool) *UsageBucket {
	if ts <= 0 {
		return nil
	}
	bts := ts - (ts % usageBucketSec)
	if model == "" {
		model = "unknown"
	}
	if repo == "" {
		repo = "unknown"
	}
	provider = providerFor(kind, provider, model)
	if !u.coldLoaded && u.coldFileInfo != nil && (u.coldCutoff == 0 || bts < u.coldCutoff) {
		u.ensureColdLoadedLocked()
	}
	key := bucketKeyWithProvider(bts, kind, provider, model, repo)
	b := u.state.Buckets[key]
	if b == nil {
		b = &UsageBucket{TS: bts, Kind: kind, Provider: provider, Model: model, Repo: repo}
		u.state.Buckets[key] = b
		if u.coldCutoff > 0 {
			if bts < u.coldCutoff {
				u.coldBucketCount++
			} else if u.hotBuckets != nil {
				u.hotBuckets[key] = b
			}
		}
	}
	b.Usage.addOwned(us, takeEst)
	u.dirty = true
	u.bumpStateRevLocked()
	if u.coldCutoff > 0 && bts < u.coldCutoff {
		u.coldDirty = true
		u.coldRollup.valid = false
	}
	return b
}

func (u *UsageTracker) readLimitLocked(key string) *LocalLimit {
	if lim := u.state.Limits[key]; lim != nil {
		return lim
	}
	if u.limitsBase != nil {
		return u.limitsBase[key]
	}
	return nil
}

func (u *UsageTracker) readOpenCodeStateLocked(key string) *OpenCodeState {
	if st := u.state.OpenCode[key]; st != nil {
		return st
	}
	if u.openCodeBase != nil {
		return u.openCodeBase[key]
	}
	return nil
}

func (u *UsageTracker) editOpenCodeStateLocked(key string) *OpenCodeState {
	if st := u.state.OpenCode[key]; st != nil {
		if st.RecentIDs == nil {
			st.RecentIDs = map[string]int64{}
		}
		return st
	}
	if u.openCodeBase != nil {
		if base := u.openCodeBase[key]; base != nil {
			cp := cloneOpenCodeState(base)
			if cp.RecentIDs == nil {
				cp.RecentIDs = map[string]int64{}
			}
			u.state.OpenCode[key] = cp
			return cp
		}
	}
	st := &OpenCodeState{RecentIDs: map[string]int64{}}
	u.state.OpenCode[key] = st
	return st
}

func (u *UsageTracker) recordLimitLocked(lim LocalLimit) {
	if lim.Provider == "" || lim.Name == "" {
		return
	}
	key := lim.Provider + "|" + lim.Name
	prev := u.readLimitLocked(key)
	if prev == nil || lim.TS >= prev.TS {
		cp := lim
		u.state.Limits[key] = &cp
		u.dirty = true
	}
}

type fileScanTask struct {
	kind          string
	path          string
	size          int64
	mtimeNS       int64
	mtimeUnix     int64
	grokUsagePath string
	auxSize       int64
	auxMtime      int64
	offset        int64
	ctx           ParseCtx
}

type fileScanResult struct {
	task   fileScanTask
	offset int64
	ctx    ParseCtx
	out    ParseOut
}

const scanBufSize = 256 * 1024

var scanBufPool = sync.Pool{
	New: func() any {
		return bufio.NewReaderSize(nil, scanBufSize)
	},
}

func getScanBufReader() *bufio.Reader {
	return scanBufPool.Get().(*bufio.Reader)
}

func putScanBufReader(br *bufio.Reader) {
	br.Reset(nil)
	scanBufPool.Put(br)
}

// readLineReuse reads the next '\n'-terminated line from r with zero
// allocation whenever the line fits inside r's internal buffer.
func readLineReuse(r *bufio.Reader, scratch *[]byte) (line []byte, complete bool, err error) {
	frag, err := r.ReadSlice('\n')
	if err == nil {
		return frag, true, nil
	}
	if err != bufio.ErrBufferFull {
		return frag, len(frag) > 0 && frag[len(frag)-1] == '\n', err
	}
	buf := append((*scratch)[:0], frag...)
	for err == bufio.ErrBufferFull {
		frag, err = r.ReadSlice('\n')
		buf = append(buf, frag...)
	}
	*scratch = buf
	return buf, len(buf) > 0 && buf[len(buf)-1] == '\n', err
}

func cloneParseCtx(src ParseCtx) ParseCtx {
	cp := src
	if len(src.LastIDs) > 0 {
		cp.LastIDs = append([]string(nil), src.LastIDs...)
	}
	if len(src.ChildSessions) > 0 {
		cp.ChildSessions = append([]string(nil), src.ChildSessions...)
	}
	if len(src.SubSeq) > 0 {
		cp.SubSeq = make(map[string]int64, len(src.SubSeq))
		for k, v := range src.SubSeq {
			cp.SubSeq[k] = v
		}
	}
	return cp
}

func executeFileScanTask(task fileScanTask, prices *PriceTable, seen *SeenResponses, br *bufio.Reader, scratch *[]byte) fileScanResult {
	ctx := task.ctx
	offset := task.offset
	if task.size < offset {
		offset = 0
		ctx = ParseCtx{}
	}
	var out ParseOut
	if task.size > offset {
		f, err := os.Open(task.path)
		if err == nil {
			if _, err := f.Seek(offset, io.SeekStart); err == nil {
				br.Reset(f)
				consumed := offset
				for {
					line, complete, rerr := readLineReuse(br, scratch)
					if complete {
						consumed += int64(len(line))
						parseAgentLine(task.kind, line, &ctx, seen, prices, &out)
					} else if rerr == io.EOF {
						break
					}
					if rerr != nil {
						break
					}
				}
				offset = consumed
			}
			_ = f.Close()
		}
	}

	if task.kind == "grok" {
		if ctx.Cwd == "" {
			if parent := filepath.Base(filepath.Dir(filepath.Dir(task.path))); parent != "" && parent != "." {
				ctx.Cwd = percentDecodePath(parent)
			}
		}
		if ctx.Title == "" {
			if sdata, err := os.ReadFile(filepath.Join(filepath.Dir(task.path), "summary.json")); err == nil {
				var sv map[string]any
				if json.Unmarshal(sdata, &sv) == nil {
					setNonEmpty(&ctx.Title, strAt(sv, "generated_title"))
				}
			}
		}
		if task.grokUsagePath != "" {
			if udata, err := os.ReadFile(task.grokUsagePath); err == nil {
				parseGrokUsageJSON(udata, &ctx, &out)
			}
		}
	}

	// Agy: infer session ID from brain/<conversation>/...
	if task.kind == "agy" && ctx.Session == "" {
		convDir := filepath.Dir(filepath.Dir(filepath.Dir(task.path)))
		if base := filepath.Base(convDir); base != "" && base != "." {
			ctx.Session = base
		}
	}

	return fileScanResult{task: task, offset: offset, ctx: ctx, out: out}
}

func cloneTrackedFile(tf *TrackedFile) *TrackedFile {
	if tf == nil {
		return nil
	}
	cp := *tf
	cp.Ctx = cloneParseCtx(tf.Ctx)
	if cp.Ctx.Sum.Cost != nil {
		c := *cp.Ctx.Sum.Cost
		cp.Ctx.Sum.Cost = &c
	}
	if tf.VSCodeTail != nil {
		cp.VSCodeTail = cloneVSCodeTailState(tf.VSCodeTail)
	}
	return &cp
}

func cloneOpenCodeState(st *OpenCodeState) *OpenCodeState {
	if st == nil {
		return nil
	}
	cp := *st
	if len(st.RecentIDs) > 0 {
		cp.RecentIDs = make(map[string]int64, len(st.RecentIDs))
		for k, v := range st.RecentIDs {
			cp.RecentIDs[k] = v
		}
	} else if st.RecentIDs != nil {
		cp.RecentIDs = map[string]int64{}
	}
	return &cp
}

type discoveredLogFile struct {
	kind          string
	path          string
	size          int64
	mtimeNS       int64
	mtimeUnix     int64
	grokUsagePath string
	auxSize       int64
	auxMtime      int64
}

func isDirEntryDirFollow(parent string, e os.DirEntry) bool {
	if e.IsDir() {
		return true
	}
	if e.Type()&os.ModeSymlink != 0 || e.Type() == 0 {
		info, err := os.Stat(filepath.Join(parent, e.Name()))
		return err == nil && info.IsDir()
	}
	return false
}

func statDirEntryFollow(parent string, e os.DirEntry) (size, mtimeNS, mtimeUnix int64, ok bool) {
	if e.IsDir() {
		return 0, 0, 0, false
	}
	typ := e.Type()
	var info os.FileInfo
	var err error
	if typ&os.ModeSymlink == 0 && typ != 0 {
		if !typ.IsRegular() {
			return 0, 0, 0, false
		}
		info, err = e.Info()
	} else {
		info, err = os.Stat(filepath.Join(parent, e.Name()))
	}
	if err != nil || info.IsDir() {
		return 0, 0, 0, false
	}
	mt := info.ModTime()
	return info.Size(), mt.UnixNano(), mt.Unix(), true
}

// parallelForBounded executes fn(0..n-1) with bounded concurrency without
// blocking or starving across concurrent surfaces.
func parallelForBounded(n int, workers int, fn func(i int)) {
	if n < 4 || workers <= 1 {
		for i := 0; i < n; i++ {
			fn(i)
		}
		return
	}
	wCount := min(n, workers)
	var next atomic.Int64
	var wg sync.WaitGroup
	wg.Add(wCount - 1)
	for w := 1; w < wCount; w++ {
		go func() {
			defer restoreTerminalOnPanic()
			defer wg.Done()
			for {
				i := int(next.Add(1) - 1)
				if i >= n {
					return
				}
				fn(i)
			}
		}()
	}
	for {
		i := int(next.Add(1) - 1)
		if i >= n {
			break
		}
		fn(i)
	}
	wg.Wait()
}

func statLogFilePath(kind, path string) (discoveredLogFile, bool) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return discoveredLogFile{}, false
	}
	mt := info.ModTime()
	d := discoveredLogFile{
		kind:      kind,
		path:      path,
		size:      info.Size(),
		mtimeNS:   mt.UnixNano(),
		mtimeUnix: mt.Unix(),
	}
	if kind == "grok" {
		gp := filepath.Join(filepath.Dir(path), "usage.json")
		if ainfo, err := os.Stat(gp); err == nil {
			d.grokUsagePath = gp
			d.auxSize = ainfo.Size()
			d.auxMtime = ainfo.ModTime().UnixNano()
		}
	}
	return d, true
}

func scanJSONLDirFiles(kind, dir string) []discoveredLogFile {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var files []discoveredLogFile
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		if sz, mns, mu, ok := statDirEntryFollow(dir, e); ok {
			files = append(files, discoveredLogFile{
				kind:      kind,
				path:      filepath.Join(dir, e.Name()),
				size:      sz,
				mtimeNS:   mns,
				mtimeUnix: mu,
			})
		}
	}
	return files
}

func discoverLogFiles(homeDir, claudeDir, codexDir string) []discoveredLogFile {
	perSurfaceWorkers := min(6, max(2, runtime.NumCPU()/2))
	surfaceOut := make([][]discoveredLogFile, 7)

	var swg sync.WaitGroup
	swg.Add(7)

	// 1. Claude: <claudeDir>/projects/*/*.jsonl and */*/subagents/*.jsonl (+ ~/.config/claude)
	// Preserves strict parent-first ordering per root while parallelizing project/subagent reads.
	go func() {
		defer restoreTerminalOnPanic()
		defer swg.Done()
		claudeRoots := []string{filepath.Join(claudeDir, "projects")}
		if cfgProj := filepath.Join(homeDir, ".config", "claude", "projects"); filepath.Clean(cfgProj) != filepath.Clean(claudeRoots[0]) {
			claudeRoots = append(claudeRoots, cfgProj)
		}
		var out []discoveredLogFile
		for _, projRoot := range claudeRoots {
			projs, err := os.ReadDir(projRoot)
			if err != nil {
				continue
			}
			topSlots := make([][]discoveredLogFile, len(projs))
			subDirSlots := make([][]string, len(projs))
			parallelForBounded(len(projs), perSurfaceWorkers, func(i int) {
				p := projs[i]
				if !isDirEntryDirFollow(projRoot, p) {
					return
				}
				projDir := filepath.Join(projRoot, p.Name())
				entries, err := os.ReadDir(projDir)
				if err != nil {
					return
				}
				var tops []discoveredLogFile
				var subs []string
				for _, e := range entries {
					name := e.Name()
					if strings.HasSuffix(name, ".jsonl") {
						if sz, mns, mu, ok := statDirEntryFollow(projDir, e); ok {
							tops = append(tops, discoveredLogFile{
								kind:      "claude",
								path:      filepath.Join(projDir, name),
								size:      sz,
								mtimeNS:   mns,
								mtimeUnix: mu,
							})
							continue
						}
					}
					if isDirEntryDirFollow(projDir, e) {
						subs = append(subs, filepath.Join(projDir, name, "subagents"))
					}
				}
				topSlots[i] = tops
				subDirSlots[i] = subs
			})
			for _, tops := range topSlots {
				out = append(out, tops...)
			}
			var subagentDirs []string
			for _, subs := range subDirSlots {
				subagentDirs = append(subagentDirs, subs...)
			}
			subFileSlots := make([][]discoveredLogFile, len(subagentDirs))
			parallelForBounded(len(subagentDirs), perSurfaceWorkers, func(i int) {
				subFileSlots[i] = scanJSONLDirFiles("claude", subagentDirs[i])
			})
			for _, sfiles := range subFileSlots {
				out = append(out, sfiles...)
			}
		}
		surfaceOut[0] = out
	}()

	// 2. Codex: <codexDir>/sessions/*/*/*/rollout-*.jsonl
	// Older date directories are still walked so resumed sessions writing new
	// events into older YYYY/MM/DD directories are never skipped; file-mtime
	// and event-timestamp cutoffs filter obsolete data later.
	go func() {
		defer restoreTerminalOnPanic()
		defer swg.Done()
		codexSess := filepath.Join(codexDir, "sessions")
		years, err := os.ReadDir(codexSess)
		if err != nil {
			return
		}
		var dayDirs []string
		for _, y := range years {
			if !isDirEntryDirFollow(codexSess, y) {
				continue
			}
			yDir := filepath.Join(codexSess, y.Name())
			months, err := os.ReadDir(yDir)
			if err != nil {
				continue
			}
			for _, m := range months {
				if !isDirEntryDirFollow(yDir, m) {
					continue
				}
				mDir := filepath.Join(yDir, m.Name())
				days, err := os.ReadDir(mDir)
				if err != nil {
					continue
				}
				for _, d := range days {
					if !isDirEntryDirFollow(mDir, d) {
						continue
					}
					dayDirs = append(dayDirs, filepath.Join(mDir, d.Name()))
				}
			}
		}
		daySlots := make([][]discoveredLogFile, len(dayDirs))
		parallelForBounded(len(dayDirs), perSurfaceWorkers, func(i int) {
			dDir := dayDirs[i]
			files, err := os.ReadDir(dDir)
			if err != nil {
				return
			}
			var df []discoveredLogFile
			for _, f := range files {
				name := f.Name()
				if strings.HasPrefix(name, "rollout-") && strings.HasSuffix(name, ".jsonl") {
					if sz, mns, mu, ok := statDirEntryFollow(dDir, f); ok {
						df = append(df, discoveredLogFile{
							kind:      "codex",
							path:      filepath.Join(dDir, name),
							size:      sz,
							mtimeNS:   mns,
							mtimeUnix: mu,
						})
					}
				}
			}
			daySlots[i] = df
		})
		var out []discoveredLogFile
		for _, df := range daySlots {
			out = append(out, df...)
		}
		surfaceOut[1] = out
	}()

	// 3. Pi: ~/.pi/agent/sessions/*/*.jsonl
	go func() {
		defer restoreTerminalOnPanic()
		defer swg.Done()
		piSess := filepath.Join(homeDir, ".pi", "agent", "sessions")
		dirs, err := os.ReadDir(piSess)
		if err != nil {
			return
		}
		slots := make([][]discoveredLogFile, len(dirs))
		parallelForBounded(len(dirs), perSurfaceWorkers, func(i int) {
			if isDirEntryDirFollow(piSess, dirs[i]) {
				slots[i] = scanJSONLDirFiles("pi", filepath.Join(piSess, dirs[i].Name()))
			}
		})
		var out []discoveredLogFile
		for _, s := range slots {
			out = append(out, s...)
		}
		surfaceOut[2] = out
	}()

	// 4. OMP: ~/.omp/agent/sessions/*/*.jsonl and */*/*.jsonl (skipping remote-<host>/)
	go func() {
		defer restoreTerminalOnPanic()
		defer swg.Done()
		ompSess := filepath.Join(homeDir, ".omp", "agent", "sessions")
		dirs, err := os.ReadDir(ompSess)
		if err != nil {
			return
		}
		slots := make([][]discoveredLogFile, len(dirs))
		parallelForBounded(len(dirs), perSurfaceWorkers, func(i int) {
			d1 := dirs[i]
			if strings.HasPrefix(d1.Name(), "remote-") || !isDirEntryDirFollow(ompSess, d1) {
				return
			}
			dir1 := filepath.Join(ompSess, d1.Name())
			entries, err := os.ReadDir(dir1)
			if err != nil {
				return
			}
			var files []discoveredLogFile
			for _, e := range entries {
				name := e.Name()
				if strings.HasSuffix(name, ".jsonl") {
					if sz, mns, mu, ok := statDirEntryFollow(dir1, e); ok {
						files = append(files, discoveredLogFile{
							kind:      "pi",
							path:      filepath.Join(dir1, name),
							size:      sz,
							mtimeNS:   mns,
							mtimeUnix: mu,
						})
						continue
					}
				}
				if isDirEntryDirFollow(dir1, e) {
					files = append(files, scanJSONLDirFiles("pi", filepath.Join(dir1, name))...)
				}
			}
			slots[i] = files
		})
		var out []discoveredLogFile
		for _, s := range slots {
			out = append(out, s...)
		}
		surfaceOut[3] = out
	}()

	// 5. Copilot: ~/.copilot/session-state/*/events.jsonl
	go func() {
		defer restoreTerminalOnPanic()
		defer swg.Done()
		copRoot := filepath.Join(homeDir, ".copilot", "session-state")
		dirs, err := os.ReadDir(copRoot)
		if err != nil {
			return
		}
		slots := make([]discoveredLogFile, len(dirs))
		present := make([]bool, len(dirs))
		parallelForBounded(len(dirs), perSurfaceWorkers, func(i int) {
			d := dirs[i]
			if isDirEntryDirFollow(copRoot, d) {
				if df, ok := statLogFilePath("copilot", filepath.Join(copRoot, d.Name(), "events.jsonl")); ok {
					slots[i] = df
					present[i] = true
				}
			}
		})
		var out []discoveredLogFile
		for i, ok := range present {
			if ok {
				out = append(out, slots[i])
			}
		}
		surfaceOut[4] = out
	}()

	// 6. Agy: ~/.gemini/antigravity-cli/brain/*/.system_generated/logs/transcript_full.jsonl
	go func() {
		defer restoreTerminalOnPanic()
		defer swg.Done()
		agyRoot := filepath.Join(homeDir, ".gemini", "antigravity-cli", "brain")
		dirs, err := os.ReadDir(agyRoot)
		if err != nil {
			return
		}
		slots := make([]discoveredLogFile, len(dirs))
		present := make([]bool, len(dirs))
		parallelForBounded(len(dirs), perSurfaceWorkers, func(i int) {
			d := dirs[i]
			if isDirEntryDirFollow(agyRoot, d) {
				if df, ok := statLogFilePath("agy", filepath.Join(agyRoot, d.Name(), ".system_generated", "logs", "transcript_full.jsonl")); ok {
					slots[i] = df
					present[i] = true
				}
			}
		})
		var out []discoveredLogFile
		for i, ok := range present {
			if ok {
				out = append(out, slots[i])
			}
		}
		surfaceOut[5] = out
	}()

	// 7. Grok: ~/.grok/sessions/*/*/events.jsonl
	go func() {
		defer restoreTerminalOnPanic()
		defer swg.Done()
		grokRoot := filepath.Join(homeDir, ".grok", "sessions")
		d1s, err := os.ReadDir(grokRoot)
		if err != nil {
			return
		}
		slots := make([][]discoveredLogFile, len(d1s))
		parallelForBounded(len(d1s), perSurfaceWorkers, func(i int) {
			d1 := d1s[i]
			if !isDirEntryDirFollow(grokRoot, d1) {
				return
			}
			p1 := filepath.Join(grokRoot, d1.Name())
			d2s, err := os.ReadDir(p1)
			if err != nil {
				return
			}
			var files []discoveredLogFile
			for _, d2 := range d2s {
				if isDirEntryDirFollow(p1, d2) {
					if df, ok := statLogFilePath("grok", filepath.Join(p1, d2.Name(), "events.jsonl")); ok {
						files = append(files, df)
					}
				}
			}
			slots[i] = files
		})
		var out []discoveredLogFile
		for _, s := range slots {
			out = append(out, s...)
		}
		surfaceOut[6] = out
	}()

	swg.Wait()

	total := 0
	for _, s := range surfaceOut {
		total += len(s)
	}
	seenFiles := make(map[string]bool, total)
	out := make([]discoveredLogFile, 0, total)
	for _, s := range surfaceOut {
		for _, d := range s {
			if seenFiles[d.path] {
				continue
			}
			seenFiles[d.path] = true
			out = append(out, d)
		}
	}
	return out
}

type openCodeDBStat struct {
	dbPath   string
	dbSize   int64
	dbMtime  int64
	walSize  int64
	walMtime int64
}

func statOpenCodeDBs(dbs []string) []openCodeDBStat {
	var out []openCodeDBStat
	for _, dbPath := range dbs {
		info, err := os.Stat(dbPath)
		if err != nil || info.IsDir() {
			continue
		}
		var walSize, walMtime int64
		if wi, err := os.Stat(dbPath + "-wal"); err == nil {
			walSize, walMtime = wi.Size(), wi.ModTime().UnixNano()
		}
		out = append(out, openCodeDBStat{
			dbPath:   dbPath,
			dbSize:   info.Size(),
			dbMtime:  info.ModTime().UnixNano(),
			walSize:  walSize,
			walMtime: walMtime,
		})
	}
	return out
}

type openCodeScanJob struct {
	stat   openCodeDBStat
	schema *openCodeSchema
	st     *OpenCodeState
}

type openCodeScanResult struct {
	dbPath  string
	schema  *openCodeSchema
	st      *OpenCodeState
	buckets []struct {
		ts       int64
		provider string
		model    string
		repo     string
		usage    TokenUsage
	}
	updated bool
}

func executeOpenCodeScanJob(job openCodeScanJob, cutoff int64, prices *PriceTable) openCodeScanResult {
	res := openCodeScanResult{dbPath: job.stat.dbPath, schema: job.schema}
	schema := job.schema
	if schema == nil {
		raw, err := sqlite3RunFn(job.stat.dbPath, openCodeProbeSQL)
		if err != nil {
			return res
		}
		schema = probeOpenCodeSchema(splitSQLiteASCII(raw))
		if schema == nil {
			return res
		}
		res.schema = schema
	}
	st := job.st
	if st == nil {
		st = &OpenCodeState{RecentIDs: map[string]int64{}}
	}
	if st.RecentIDs == nil {
		st.RecentIDs = map[string]int64{}
	}
	loMS := max(cutoff*1000, st.CursorMS-openCodeLookbackMS)
	if st.CursorMS == 0 {
		loMS = cutoff * 1000
	}
	requireRole := !schema.typed
	sqlQuery := buildOpenCodeStreamSQL(schema, loMS)
	if err := runSQLite3Stream(job.stat.dbPath, sqlQuery, func(cols [][]byte) error {
		m, ok := parseOpenCodeStreamRow(cols, requireRole, loMS, prices)
		if !ok {
			return nil
		}
		if _, done := st.RecentIDs[m.ID]; done {
			return nil
		}
		st.RecentIDs[m.ID] = m.CompletedMS
		if m.CompletedMS > st.CursorMS {
			st.CursorMS = m.CompletedMS
		}
		ts := m.CompletedMS / 1000
		if ts >= cutoff {
			res.buckets = append(res.buckets, struct {
				ts       int64
				provider string
				model    string
				repo     string
				usage    TokenUsage
			}{ts: ts, provider: m.Provider, model: m.Model, repo: repoLabel(m.Cwd), usage: m.Usage})
		}
		return nil
	}); err != nil {
		return res
	}
	pruneBefore := st.CursorMS - 2*openCodeLookbackMS
	for id, ts := range st.RecentIDs {
		if ts < pruneBefore {
			delete(st.RecentIDs, id)
		}
	}
	st.DBSize = job.stat.dbSize
	st.DBMtime = job.stat.dbMtime
	st.WALSize = job.stat.walSize
	st.WALMtime = job.stat.walMtime
	res.st = st
	res.updated = true
	return res
}

type backfillBaseKey struct {
	ts    int64
	kind  string
	model string
	repo  string
}

type providerBackfillData struct {
	reparsed      map[backfillBaseKey]map[string]TokenUsage
	piCtxProvider map[string]string
	ocSchemas     map[string]*openCodeSchema
}

func collectProviderBackfill(
	piTargets []discoveredLogFile,
	ocStats []openCodeDBStat,
	ocSchemas map[string]*openCodeSchema,
	cutoff int64,
	prices *PriceTable,
) providerBackfillData {
	data := providerBackfillData{
		reparsed:      map[backfillBaseKey]map[string]TokenUsage{},
		piCtxProvider: map[string]string{},
		ocSchemas:     map[string]*openCodeSchema{},
	}
	add := func(ts int64, kind, provider, model, repo string, us TokenUsage) {
		if ts <= 0 {
			return
		}
		bts := ts - (ts % usageBucketSec)
		if model == "" {
			model = "unknown"
		}
		if repo == "" {
			repo = "unknown"
		}
		provider = providerFor(kind, provider, model)
		bk := backfillBaseKey{ts: bts, kind: kind, model: model, repo: repo}
		pm := data.reparsed[bk]
		if pm == nil {
			pm = map[string]TokenUsage{}
			data.reparsed[bk] = pm
		}
		cur := pm[provider]
		cur.Add(us)
		pm[provider] = cur
	}

	if len(piTargets) > 0 {
		br := getScanBufReader()
		var scratch []byte
		for _, d := range piTargets {
			task := fileScanTask{
				kind:      d.kind,
				path:      d.path,
				size:      d.size,
				mtimeNS:   d.mtimeNS,
				mtimeUnix: d.mtimeUnix,
			}
			res := executeFileScanTask(task, prices, nil, br, &scratch)
			if p := normalizeProvider(res.ctx.Provider); p != "" {
				data.piCtxProvider[d.path] = p
			}
			repo := repoLabel(res.ctx.Cwd)
			for _, ev := range res.out.Events {
				ts := ev.TS
				if ts == 0 {
					ts = d.mtimeUnix
				}
				if ts >= cutoff {
					add(ts, "pi", ev.Provider, ev.Model, repo, ev.Usage)
				}
			}
		}
		putScanBufReader(br)
	}

	for _, stInfo := range ocStats {
		res := executeOpenCodeScanJob(openCodeScanJob{
			stat:   stInfo,
			schema: ocSchemas[stInfo.dbPath],
		}, cutoff, prices)
		if res.schema != nil {
			data.ocSchemas[stInfo.dbPath] = res.schema
		}
		for _, b := range res.buckets {
			add(b.ts, "opencode", b.provider, b.model, b.repo, b.usage)
		}
	}

	return data
}

func (u *UsageTracker) applyProviderBackfillLocked(data providerBackfillData) {
	for dbPath, schema := range data.ocSchemas {
		if schema != nil {
			u.schemas[dbPath] = schema
		}
	}
	for path, p := range data.piCtxProvider {
		if tf := u.state.Files[path]; tf != nil && tf.Ctx.Provider == "" && p != "" {
			tf.Ctx.Provider = p
			u.bumpStateRevLocked()
		}
	}
	if len(data.reparsed) == 0 {
		return
	}
	u.bumpStateRevLocked()
	if u.coldCutoff > 0 {
		u.coldDirty = true
	}
	existingByBase := make(map[backfillBaseKey][]string, len(u.state.Buckets))
	for _, k := range sortedKeys(u.state.Buckets) {
		b := u.state.Buckets[k]
		if b == nil {
			continue
		}
		model := b.Model
		if model == "" {
			model = "unknown"
		}
		repo := b.Repo
		if repo == "" {
			repo = "unknown"
		}
		bk := backfillBaseKey{ts: b.TS, kind: b.Kind, model: model, repo: repo}
		existingByBase[bk] = append(existingByBase[bk], k)
	}
	for bk, provMap := range data.reparsed {
		var oldSum, newSum TokenUsage
		for _, k := range existingByBase[bk] {
			if b := u.state.Buckets[k]; b != nil {
				oldSum.Add(b.Usage)
				delete(u.state.Buckets, k)
			}
		}
		for _, prov := range sortedKeys(provMap) {
			us := provMap[prov]
			newSum.Add(us)
			u.addBucketWithProviderLocked(bk.ts, bk.kind, prov, bk.model, bk.repo, us)
		}
		if oldSum.Total() > newSum.Total() {
			rem := TokenUsage{
				Input:      max(0, oldSum.Input-newSum.Input),
				Output:     max(0, oldSum.Output-newSum.Output),
				CacheRead:  max(0, oldSum.CacheRead-newSum.CacheRead),
				CacheWrite: max(0, oldSum.CacheWrite-newSum.CacheWrite),
				Reasoning:  max(0, oldSum.Reasoning-newSum.Reasoning),
				Turns:      max(0, oldSum.Turns-newSum.Turns),
			}
			if oldSum.Cost != nil {
				newCost := 0.0
				if newSum.Cost != nil {
					newCost = *newSum.Cost
				}
				if diff := *oldSum.Cost - newCost; diff > 0 {
					rem.Cost = optCost(diff, true)
				}
			}
			if rem.Total() > 0 || (rem.Cost != nil && *rem.Cost > 0) {
				u.addBucketWithProviderLocked(bk.ts, bk.kind, "", bk.model, bk.repo, rem)
			}
		}
	}
}

type surfacePresence struct {
	vscode  bool
	gemini  bool
	cursor  bool
	extra   bool
	desktop bool
	dsh     bool
}

func dirOrFileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func (u *UsageTracker) probeSurfacePresence(home string) surfacePresence {
	var out surfacePresence

	var xdgConfig, appData string
	if realHome := homeDir(); home == "" || filepath.Clean(home) == filepath.Clean(realHome) {
		xdgConfig = os.Getenv("XDG_CONFIG_HOME")
		appData = os.Getenv("APPDATA")
	}
	for _, udir := range vscodeUserDirs(runtime.GOOS, home, xdgConfig, appData) {
		if dirOrFileExists(udir) {
			out.vscode = true
			break
		}
	}

	out.gemini = dirOrFileExists(filepath.Join(geminiDir(home), "tmp"))

	out.cursor = dirOrFileExists(filepath.Join(home, ".cursor")) ||
		dirOrFileExists(cursorTokscaleCacheDir(home)) ||
		len(cursorStateDBPaths(home)) > 0

	if dirOrFileExists(filepath.Join(home, ".grok", "agent-host", "sessions")) ||
		dirOrFileExists(filepath.Join(home, ".grok", "agent-host-daemon", "sessions")) {
		out.extra = true
	} else {
		for _, dir := range u.ampDataDirs() {
			if dirOrFileExists(filepath.Join(dir, "threads")) {
				out.extra = true
				break
			}
		}
		if !out.extra {
			if v := strings.TrimSpace(os.Getenv("HERMES_HOME")); v != "" {
				for _, part := range filepath.SplitList(v) {
					if p := strings.TrimSpace(part); p != "" && dirOrFileExists(expandUser(p)) {
						out.extra = true
						break
					}
				}
			} else if dirOrFileExists(filepath.Join(home, ".hermes")) {
				out.extra = true
			}
		}
	}

	out.desktop = len(desktopClaudeDataDirs(home)) > 0 ||
		dirOrFileExists(filepath.Join(home, ".gemini", "antigravity", "brain")) ||
		dirOrFileExists(filepath.Join(home, ".gemini", "antigravity-ide", "brain"))

	out.dsh = dirOrFileExists(filepath.Join(u.dshHome(), "sessions"))
	return out
}

type surfaceStage struct {
	tracker       *UsageTracker
	origFileKeys  map[string]struct{}
	includeLimits bool
}

func (u *UsageTracker) newSurfaceStageLocked(
	fileKinds func(kind string) bool,
	ocPrefix string,
	shareSeen bool,
	includeLimits bool,
) surfaceStage {
	st := emptyUsageState()
	st.Seen.Keys = nil
	if shareSeen {
		// Read-only view of u.state.Seen.Keys (safe while u.scanMu is held).
		st.Seen.base = u.state.Seen.Keys
	}
	var origKeys map[string]struct{}
	if fileKinds != nil {
		for path, tf := range u.state.Files {
			if tf != nil && fileKinds(tf.Kind) {
				st.Files[path] = cloneTrackedFile(tf)
				if origKeys == nil {
					origKeys = make(map[string]struct{}, 8)
				}
				origKeys[path] = struct{}{}
			}
		}
	}
	if ocPrefix != "" {
		for k, oc := range u.state.OpenCode {
			if strings.HasPrefix(k, ocPrefix) {
				st.OpenCode[k] = cloneOpenCodeState(oc)
			}
		}
	}
	if includeLimits {
		for k, lim := range u.state.Limits {
			if lim != nil {
				cp := *lim
				st.Limits[k] = &cp
			}
		}
	}
	var hermesSchemas map[string]*hermesSchema
	if ocPrefix == "hermes:" {
		hermesSchemas = make(map[string]*hermesSchema, len(u.hermesSchemas))
		for k, v := range u.hermesSchemas {
			hermesSchemas[k] = v
		}
	}
	if fileKinds != nil && fileKinds(dshKind) && len(u.state.PendingOpenRouter) > 0 {
		st.PendingOpenRouter = make(map[string]*PendingOpenRouterCost, len(u.state.PendingOpenRouter))
		for k, p := range u.state.PendingOpenRouter {
			if p == nil {
				continue
			}
			cp := *p
			if p.EstCost != nil {
				c := *p.EstCost
				cp.EstCost = &c
			}
			st.PendingOpenRouter[k] = &cp
		}
	}
	return surfaceStage{
		tracker: &UsageTracker{
			opts:          u.opts,
			prices:        u.prices,
			state:         st,
			loaded:        true,
			isStage:       true,
			schemas:       map[string]*openCodeSchema{},
			hermesSchemas: hermesSchemas,
		},
		origFileKeys:  origKeys,
		includeLimits: includeLimits,
	}
}

// newCOWSurfaceStageLocked creates an O(1) copy-on-write surface stage that
// reads parent Files/OpenCode/Seen/Limits/planUsageHist via read-only base
// views (immutable while u.scanMu is held during Phase 2b) and only clones
// entries that are actually mutated.
func (u *UsageTracker) newCOWSurfaceStageLocked(
	shareFiles bool,
	shareOpenCode bool,
	shareSeen bool,
	shareLimits bool,
	sharePlanHist bool,
) surfaceStage {
	st := emptyUsageState()
	st.Seen.Keys = nil
	tr := &UsageTracker{
		opts:    u.opts,
		prices:  u.prices,
		state:   st,
		loaded:  true,
		isStage: true,
		schemas: map[string]*openCodeSchema{},
	}
	if shareSeen {
		st.Seen.base = u.state.Seen.Keys
	}
	if shareFiles {
		tr.filesBase = u.state.Files
	}
	if shareOpenCode {
		tr.openCodeBase = u.state.OpenCode
	}
	if shareLimits {
		tr.limitsBase = u.state.Limits
	}
	if sharePlanHist {
		tr.planUsageHistBase = u.planUsageHistCache
	}
	return surfaceStage{
		tracker:       tr,
		includeLimits: shareLimits,
	}
}

func (u *UsageTracker) mergeSurfaceStageLocked(stage surfaceStage) {
	tr := stage.tracker
	if tr.hermesSchemas != nil {
		if u.hermesSchemas == nil {
			u.hermesSchemas = map[string]*hermesSchema{}
		}
		for k, v := range tr.hermesSchemas {
			if v == nil {
				delete(u.hermesSchemas, k)
			} else {
				u.hermesSchemas[k] = v
			}
		}
	}
	if tr.planUsageHistUpdated {
		u.planUsageHistCache = tr.planUsageHistCache
	}
	if !tr.dirty && len(tr.state.Seen.Keys) == 0 {
		return
	}
	for k := range stage.origFileKeys {
		if _, ok := tr.state.Files[k]; !ok {
			delete(u.state.Files, k)
		}
	}
	for k, tf := range tr.state.Files {
		u.state.Files[k] = tf
	}
	for k, oc := range tr.state.OpenCode {
		u.state.OpenCode[k] = oc
	}
	if len(tr.state.PendingOpenRouter) > 0 {
		if u.state.PendingOpenRouter == nil {
			u.state.PendingOpenRouter = make(map[string]*PendingOpenRouterCost, len(tr.state.PendingOpenRouter))
		}
		for k, p := range tr.state.PendingOpenRouter {
			if p != nil {
				u.state.PendingOpenRouter[k] = p
			}
		}
	}
	if !u.coldLoaded && u.coldFileInfo != nil && len(tr.state.Buckets) > 0 {
		needCold := u.coldCutoff == 0
		if !needCold {
			for _, b := range tr.state.Buckets {
				if b != nil && b.TS < u.coldCutoff {
					needCold = true
					break
				}
			}
		}
		if needCold {
			u.ensureColdLoadedLocked()
		}
	}
	for k, b := range tr.state.Buckets {
		if b == nil {
			continue
		}
		if existing := u.state.Buckets[k]; existing != nil {
			existing.Usage.addOwned(b.Usage, true)
		} else {
			u.state.Buckets[k] = b
			if u.coldCutoff > 0 {
				if b.TS < u.coldCutoff {
					u.coldBucketCount++
				} else if u.hotBuckets != nil {
					u.hotBuckets[k] = b
				}
			}
		}
		if u.coldCutoff > 0 && b.TS < u.coldCutoff {
			u.coldDirty = true
			u.coldRollup.valid = false
		}
	}
	if len(tr.state.Seen.Keys) > 0 {
		if u.state.Seen.Keys == nil {
			u.state.Seen.Keys = map[string]int64{}
		}
		for k, ts := range tr.state.Seen.Keys {
			if _, exists := u.state.Seen.Keys[k]; !exists {
				u.state.Seen.Keys[k] = ts
			}
		}
	}
	if stage.includeLimits {
		for _, lim := range tr.state.Limits {
			if lim != nil {
				u.recordLimitLocked(*lim)
			}
		}
	}
	if tr.dirty {
		u.dirty = true
	}
	if len(stage.origFileKeys) > 0 || len(tr.state.Files) > 0 || len(tr.state.Buckets) > 0 || tr.dirty {
		u.bumpStateRevLocked()
	}
}

// Scan incrementally reads new log data across all supported agents and updates
// buckets and local limit snapshots. Heavy filesystem, JSONL, SQLite, and disk
// save I/O executes outside u.mu so concurrent Query/analytics readers do not
// stall during scans.
func (u *UsageTracker) Scan(now int64) {
	u.scanMu.Lock()
	defer u.scanMu.Unlock()

	if now <= 0 {
		now = time.Now().Unix()
	}

	unlock, locked := lockUsageFile(u.opts.StatePath)
	defer unlock()
	if locked {
		u.syncWithFile()
	}

	// Phase 0: Snapshot scan configuration under a brief lock.
	u.mu.Lock()
	u.ensureHotLoaded()
	u.refreshPricesLocked()
	homeDir := u.opts.HomeDir
	retention := u.opts.Retention
	prices := u.prices
	claudeDir, codexDir := u.resolveClaudeCodexDirs()
	ocDBPaths := u.openCodeDBs()
	prevMetaCached := u.agyMetaCached
	prevMetaKey := u.agyMetaKey
	prevMetaData := u.agyMetaData
	u.mu.Unlock()

	cutoff := now - int64(retention)*86400

	// Phase 0b (outside u.mu): Load agy metadata only when history.jsonl or
	// conversation_summaries.db(+wal) changed, discover log files + OpenCode DBs,
	// and probe which optional surface directories exist on disk.
	curMetaKey := statAgyMetaKey(homeDir)
	agyMeta := prevMetaData
	agyMetaUpdated := false
	var discovered []discoveredLogFile
	var p0wg sync.WaitGroup
	p0wg.Add(1)
	go func() {
		defer restoreTerminalOnPanic()
		defer p0wg.Done()
		discovered = discoverLogFiles(homeDir, claudeDir, codexDir)
	}()
	if !prevMetaCached || curMetaKey != prevMetaKey {
		agyMetaUpdated = true
		p0wg.Add(1)
		go func() {
			defer restoreTerminalOnPanic()
			defer p0wg.Done()
			agyMeta = loadAgyMetadata(homeDir)
		}()
	}
	ocStats := statOpenCodeDBs(ocDBPaths)
	surfaces := u.probeSurfacePresence(homeDir)
	p0wg.Wait()

	// Phase 1 (brief lock): Prepare changed file tasks and OpenCode scan jobs.
	u.mu.Lock()
	if agyMetaUpdated {
		u.agyMetaCached = true
		u.agyMetaKey = curMetaKey
		u.agyMetaData = agyMeta
	}
	u.applyAgyMetadataLocked(agyMeta)

	needProviderBackfill := false
	markProviderBackfillDone := false
	if u.state.ProviderBackfill < usageProviderBackfillVersion {
		u.ensureColdLoadedLocked()
		for _, b := range u.state.Buckets {
			if b != nil && (b.Kind == "pi" || b.Kind == "opencode") && b.Provider == "" {
				needProviderBackfill = true
				break
			}
		}
		if !needProviderBackfill {
			for _, tf := range u.state.Files {
				if tf != nil && tf.Kind == "pi" && tf.Offset > 0 {
					needProviderBackfill = true
					break
				}
			}
		}
		if !needProviderBackfill {
			for _, st := range u.state.OpenCode {
				if st != nil && st.CursorMS > 0 {
					needProviderBackfill = true
					break
				}
			}
		}
		if !needProviderBackfill {
			markProviderBackfillDone = true
		}
	}

	var agyIndex, grokIndex map[string]string
	var tasks []fileScanTask
	for _, d := range discovered {
		tf := u.state.Files[d.path]
		if tf == nil && d.mtimeUnix < cutoff {
			continue
		}
		if tf == nil {
			switch d.kind {
			case "agy":
				u.transferAgyConversationWithIndexLocked(d.path, &agyIndex, true)
				tf = u.state.Files[d.path]
			case "grok":
				u.transferGrokSessionWithIndexLocked(d.path, &grokIndex, true)
				tf = u.state.Files[d.path]
			}
		}
		if tf != nil && tf.Size == d.size && tf.MtimeNS == d.mtimeNS &&
			(d.kind != "grok" || (tf.AuxSize == d.auxSize && tf.AuxMtime == d.auxMtime)) {
			continue
		}
		task := fileScanTask{
			kind:      d.kind,
			path:      d.path,
			size:      d.size,
			mtimeNS:   d.mtimeNS,
			mtimeUnix: d.mtimeUnix,
			auxSize:   d.auxSize,
			auxMtime:  d.auxMtime,
		}
		if d.kind == "grok" && d.grokUsagePath != "" && (tf == nil || tf.AuxSize != d.auxSize || tf.AuxMtime != d.auxMtime) {
			task.grokUsagePath = d.grokUsagePath
		}
		if tf != nil {
			task.offset = tf.Offset
			task.ctx = cloneParseCtx(tf.Ctx)
		}
		if d.kind == "agy" {
			applyAgyMetaToTask(agyMeta, d.path, &task.ctx)
		}
		tasks = append(tasks, task)
	}

	var ocJobs []openCodeScanJob
	for _, stInfo := range ocStats {
		st := u.state.OpenCode[stInfo.dbPath]
		if st != nil && st.DBSize == stInfo.dbSize && st.DBMtime == stInfo.dbMtime &&
			st.WALSize == stInfo.walSize && st.WALMtime == stInfo.walMtime {
			continue
		}
		ocJobs = append(ocJobs, openCodeScanJob{
			stat:   stInfo,
			schema: u.schemas[stInfo.dbPath],
			st:     cloneOpenCodeState(st),
		})
	}
	u.mu.Unlock()

	// Phase 2 (outside u.mu): Scan changed files (in parallel when >=2) while
	// running OpenCode SQLite queries on this goroutine.
	results := make([]fileScanResult, len(tasks))
	var ocResults []openCodeScanResult
	if len(tasks) <= 1 {
		if len(tasks) == 1 {
			br := getScanBufReader()
			var scratch []byte
			results[0] = executeFileScanTask(tasks[0], prices, nil, br, &scratch)
			putScanBufReader(br)
		}
		for _, job := range ocJobs {
			ocResults = append(ocResults, executeOpenCodeScanJob(job, cutoff, prices))
		}
	} else {
		workers := min(len(tasks), max(2, runtime.NumCPU()))
		var next atomic.Int64
		var wg sync.WaitGroup
		wg.Add(workers)
		for w := 0; w < workers; w++ {
			go func() {
				defer restoreTerminalOnPanic()
				defer wg.Done()
				br := getScanBufReader()
				defer putScanBufReader(br)
				var scratch []byte
				for {
					idx := int(next.Add(1) - 1)
					if idx >= len(tasks) {
						return
					}
					// Pass seen=nil so Claude cross-file dedup happens deterministically
					// during the ordered merge below with zero lock contention.
					results[idx] = executeFileScanTask(tasks[idx], prices, nil, br, &scratch)
				}
			}()
		}
		for _, job := range ocJobs {
			ocResults = append(ocResults, executeOpenCodeScanJob(job, cutoff, prices))
		}
		wg.Wait()
	}

	// Phase 2 merge + snapshot disjoint staging trackers for surface scanners.
	u.mu.Lock()
	for _, res := range results {
		u.applyFileScanResultLocked(res, cutoff)
	}
	for _, res := range ocResults {
		if res.schema != nil {
			u.schemas[res.dbPath] = res.schema
		}
		if res.updated {
			u.state.OpenCode[res.dbPath] = res.st
			for _, b := range res.buckets {
				u.addBucketWithProviderLocked(b.ts, "opencode", b.provider, b.model, b.repo, b.usage)
			}
			u.dirty = true
		}
	}

	var (
		hasVSCode, hasGemini, hasCursor, hasExtra, hasDesktop, hasDSH             bool
		stageVSCode, stageGemini, stageCursor, stageExtra, stageDesktop, stageDSH surfaceStage
	)
	hasVSCode = surfaces.vscode
	hasGemini = surfaces.gemini
	hasCursor = surfaces.cursor
	hasExtra = surfaces.extra
	hasDesktop = surfaces.desktop
	hasDSH = surfaces.dsh || len(u.state.PendingOpenRouter) > 0
	if hasVSCode {
		stageVSCode = u.newSurfaceStageLocked(func(k string) bool { return k == "vscode-copilot" }, "", false, false)
	}
	if hasGemini {
		stageGemini = u.newSurfaceStageLocked(func(k string) bool { return k == "gemini" }, "", true, false)
	}
	if hasCursor {
		stageCursor = u.newCOWSurfaceStageLocked(true, true, true, false, false)
	}
	if hasExtra {
		stageExtra = u.newSurfaceStageLocked(func(k string) bool { return k == "grok" || k == "amp" || k == "hermes" }, "hermes:", false, false)
	}
	if hasDesktop {
		stageDesktop = u.newCOWSurfaceStageLocked(true, false, true, true, true)
	}
	if hasDSH {
		stageDSH = u.newSurfaceStageLocked(func(k string) bool { return k == dshKind }, "", false, false)
	}
	u.mu.Unlock()

	// Phase 2b (outside u.mu): Run disjoint surface scanners in parallel.
	// SQLite-using surfaces (Cursor + Extra/Hermes) run sequentially on this
	// goroutine so sqlite3RunFn is never invoked concurrently across goroutines,
	// while file-only surfaces (VS Code, Gemini, Desktop, DSH) run in parallel.
	var swg sync.WaitGroup
	if hasVSCode {
		swg.Add(1)
		go func() {
			defer restoreTerminalOnPanic()
			defer swg.Done()
			stageVSCode.tracker.scanVSCodeCopilotLocked(cutoff)
		}()
	}
	if hasGemini {
		swg.Add(1)
		go func() {
			defer restoreTerminalOnPanic()
			defer swg.Done()
			stageGemini.tracker.scanGeminiCLILocked(cutoff)
		}()
	}
	if hasDesktop {
		swg.Add(1)
		go func() {
			defer restoreTerminalOnPanic()
			defer swg.Done()
			stageDesktop.tracker.scanDesktopAppsLocked(cutoff)
		}()
	}
	if hasDSH {
		swg.Add(1)
		go func() {
			defer restoreTerminalOnPanic()
			defer swg.Done()
			stageDSH.tracker.scanDSHLocked(cutoff, now)
		}()
	}
	if hasCursor {
		stageCursor.tracker.scanCursorLocked(cutoff)
	}
	if hasExtra {
		stageExtra.tracker.scanExtraAgentsLocked(cutoff)
	}
	swg.Wait()

	var backfill providerBackfillData
	if needProviderBackfill {
		var piTargets []discoveredLogFile
		u.mu.Lock()
		for _, d := range discovered {
			if d.kind == "pi" && (u.state.Files[d.path] != nil || d.mtimeUnix >= cutoff) {
				piTargets = append(piTargets, d)
			}
		}
		ocSchemas := make(map[string]*openCodeSchema, len(ocStats))
		for _, stInfo := range ocStats {
			ocSchemas[stInfo.dbPath] = u.schemas[stInfo.dbPath]
		}
		u.mu.Unlock()
		backfill = collectProviderBackfill(piTargets, ocStats, ocSchemas, cutoff, prices)
	}

	// Phase 3 (brief lock): Merge surface results in deterministic order, apply
	// agy metadata, apply one-time provider backfill, prune expired entries,
	// and prepare atomic state writes if dirty.
	var savePlan usageSavePlan
	wantSaveState := false
	var saveRollupPath string
	var saveRollup UsageRollup
	wantSaveRollup := false
	var saveColdRollup *coldRollupCache
	u.mu.Lock()
	if hasVSCode {
		u.mergeSurfaceStageLocked(stageVSCode)
	}
	if hasGemini {
		u.mergeSurfaceStageLocked(stageGemini)
	}
	if hasCursor {
		u.mergeSurfaceStageLocked(stageCursor)
	}
	if hasExtra {
		u.mergeSurfaceStageLocked(stageExtra)
	}
	if hasDesktop {
		u.mergeSurfaceStageLocked(stageDesktop)
	}
	if hasDSH {
		u.mergeSurfaceStageLocked(stageDSH)
	}

	u.applyAgyMetadataLocked(agyMeta)
	// Re-apply price catalog if stageDSH just calibrated empirical OpenRouter rates.
	u.refreshPricesLocked()
	// Reconcile any OpenRouter generation receipts that completed before/during this scan.
	u.reconcilePendingOpenRouterLocked(cutoff, now)
	if needProviderBackfill {
		u.applyProviderBackfillLocked(backfill)
		u.state.ProviderBackfill = usageProviderBackfillVersion
		u.dirty = true
	} else if markProviderBackfillDone && u.state.ProviderBackfill < usageProviderBackfillVersion {
		u.state.ProviderBackfill = usageProviderBackfillVersion
		if len(u.state.Buckets) > 0 || len(u.state.Files) > 0 || len(u.state.OpenCode) > 0 {
			u.dirty = true
		}
	}

	u.state.Seen.Prune(now - seenRetentionSec)
	if !u.coldLoaded && u.coldMinTS > 0 && u.coldMinTS < cutoff {
		// Cold archive contains buckets older than retention: load so they get pruned.
		u.ensureColdLoadedLocked()
	}
	hasUnpriced := false
	for k, b := range u.state.Buckets {
		if b.TS < cutoff {
			if u.coldCutoff > 0 && b.TS < u.coldCutoff {
				u.coldDirty = true
				u.coldRollup.valid = false
				if u.coldBucketCount > 0 {
					u.coldBucketCount--
				}
			} else if u.hotBuckets != nil {
				delete(u.hotBuckets, k)
			}
			delete(u.state.Buckets, k)
			u.dirty = true
			u.bumpStateRevLocked()
			continue
		}
		if b.Usage.Cost == nil && b.Usage.Total() > 0 {
			hasUnpriced = true
		}
	}
	// Prune stale tracked file entries beyond retention whose underlying file
	// no longer exists on disk (synthetic DB keys like "hermes:" are skipped).
	for path, tf := range u.state.Files {
		if tf == nil {
			delete(u.state.Files, path)
			u.dirty = true
			u.bumpStateRevLocked()
			continue
		}
		if strings.HasPrefix(path, "hermes:") {
			continue
		}
		lastTS := tf.Ctx.LastTS
		if mt := tf.MtimeNS / 1e9; mt > lastTS {
			lastTS = mt
		}
		if lastTS > 0 && lastTS < cutoff && tf.MtimeNS/1e9 < cutoff {
			if _, serr := os.Stat(path); errors.Is(serr, fs.ErrNotExist) {
				delete(u.state.Files, path)
				u.dirty = true
				u.bumpStateRevLocked()
			}
		}
	}
	allowNetRefresh := u.opts.AllowNetPriceRefresh
	catalogPath := u.opts.CatalogPath
	dshDir := u.dshHome()
	u.lastScan = now
	wasDirty := u.dirty
	mayWrite := u.opts.StatePath != "" && locked && !u.readOnly
	if u.dirty && mayWrite {
		if plan, ok := u.prepareUsageSaveLocked(now); ok {
			savePlan = plan
			wantSaveState = true
			u.dirty = false
			if plan.saveCold {
				u.coldDirty = false
			}
		}
	}
	if mayWrite && (wasDirty || u.lastRollupAt == 0 || now-u.lastRollupAt >= 60) {
		saveRollupPath = usageRollupPathForState(u.opts.StatePath)
		skipUnchangedRollup := false
		if !wasDirty && u.lastRollupAt == 0 {
			if r, ok := peekUsageRollupHeader(saveRollupPath); ok &&
				isRollupFreshOnDisk(saveRollupPath, u.opts.StatePath, r, now) &&
				now-r.GeneratedAt < 60 && r.GeneratedAt <= now+60 {
				skipUnchangedRollup = true
				u.lastRollupAt = r.GeneratedAt
			}
		}
		if !skipUnchangedRollup {
			saveRollup, saveColdRollup = u.buildRollupLocked(LocalHostLabel(), now)
			saveRollup.PricesID = firstNonEmpty(u.pricesID, u.state.Prices)
			wantSaveRollup = true
			u.lastRollupAt = now
		}
	}
	if u.readOnly {
		wantSaveState = false
		wantSaveRollup = false
		saveColdRollup = nil
	}
	u.mu.Unlock()

	// Phase 4 (outside u.mu): Atomic state and rollup writes on disk.
	if wantSaveState {
		hotInfo, coldInfo, coldWritten, err := writeUsageSavePlan(savePlan)
		u.mu.Lock()
		if coldWritten {
			u.coldPath = savePlan.coldPath
			u.coldFileInfo = coldInfo
			u.coldCutoff = savePlan.cutoff
			u.coldMinTS = savePlan.minTS
			u.coldRollup.valid = false
			u.rebuildHotBucketIndexLocked()
			// Never persist a sidecar computed against an older cold cutoff/archive.
			saveColdRollup = nil
			if coldInfo != nil && savePlan.cutoff > 0 && savePlan.coldBuckets != nil {
				tzLoc, tzName, tzOff, minOff, maxOff, winStart := currentColdRollupTZKey(now, savePlan.minTS, savePlan.cutoff)
				c := coldRollupCache{
					valid:       true,
					cutoff:      savePlan.cutoff,
					coldSize:    coldInfo.Size(),
					coldMtime:   coldInfo.ModTime().UnixNano(),
					tzLocation:  tzLoc,
					tzName:      tzName,
					tzOffset:    tzOff,
					coldMinOff:  minOff,
					coldMaxOff:  maxOff,
					windowStart: winStart,
					pricesID:    u.state.Prices,
					rows:        BuildColdRollupDaily(savePlan.coldBuckets, savePlan.cutoff, now),
				}
				u.coldRollup = c
				cp := c
				saveColdRollup = &cp
			}
		}
		if err != nil {
			warnf("usage state save failed: %v", err)
			u.dirty = true
			if savePlan.saveCold && !coldWritten {
				u.coldDirty = true
				saveColdRollup = nil
			}
		} else {
			u.fileInfo = hotInfo
		}
		u.mu.Unlock()
	}
	if saveColdRollup != nil && mayWrite {
		saveColdRollupSidecar(u.opts.StatePath, *saveColdRollup)
	}
	if wantSaveRollup {
		if err := SaveUsageRollup(saveRollupPath, saveRollup); err != nil {
			u.mu.Lock()
			u.lastRollupAt = 0
			u.mu.Unlock()
		}
	}
	if allowNetRefresh && catalogPath != "" {
		maybeRefreshPriceCatalogAsync(catalogPath, dshDir, hasUnpriced, now)
	}
}

type agyMetaEntry struct {
	Cwd    string
	Title  string
	Parent string
}

func statAgyMetaKey(homeDir string) agyMetaCacheKey {
	var key agyMetaCacheKey
	if homeDir == "" {
		return key
	}
	base := filepath.Join(homeDir, ".gemini", "antigravity-cli")
	if info, err := os.Stat(filepath.Join(base, "history.jsonl")); err == nil && !info.IsDir() {
		key.histExists = true
		key.histSize = info.Size()
		key.histMtime = info.ModTime().UnixNano()
	}
	dbPath := filepath.Join(base, "conversation_summaries.db")
	if info, err := os.Stat(dbPath); err == nil && !info.IsDir() {
		key.dbExists = true
		key.dbSize = info.Size()
		key.dbMtime = info.ModTime().UnixNano()
	}
	if info, err := os.Stat(dbPath + "-wal"); err == nil && !info.IsDir() {
		key.walExists = true
		key.walSize = info.Size()
		key.walMtime = info.ModTime().UnixNano()
	}
	return key
}

func loadAgyMetadata(homeDir string) map[string]agyMetaEntry {
	out := map[string]agyMetaEntry{}
	if homeDir == "" {
		return out
	}
	base := filepath.Join(homeDir, ".gemini", "antigravity-cli")

	// 1. Plaintext history.jsonl (conversationId + workspace).
	histPath := filepath.Join(base, "history.jsonl")
	if f, err := os.Open(histPath); err == nil {
		br := bufio.NewReaderSize(f, 64*1024)
		for {
			line, rerr := br.ReadBytes('\n')
			if len(line) > 0 {
				var row struct {
					ConversationID string `json:"conversationId"`
					Workspace      string `json:"workspace"`
				}
				if json.Unmarshal(line, &row) == nil && row.ConversationID != "" && row.Workspace != "" {
					e := out[row.ConversationID]
					if e.Cwd == "" {
						e.Cwd = row.Workspace
					}
					out[row.ConversationID] = e
				}
			}
			if rerr != nil {
				break
			}
		}
		f.Close()
	}

	// 2. SQLite conversation_summaries.db (workspace_uris, title, parent_conversation_id).
	//    sqlite3RunFn uses -ascii mode: columns separated by \x1f, rows by \x1e.
	dbPath := filepath.Join(base, "conversation_summaries.db")
	if _, err := os.Stat(dbPath); err == nil {
		const sql = `SELECT conversation_id, replace(replace(title, char(30), ' '), char(31), ' '), replace(replace(workspace_uris, char(30), ''), char(31), ''), parent_conversation_id FROM conversation_summaries;`
		raw, err := sqlite3RunFn(dbPath, sql)
		if err == nil && len(raw) > 0 {
			for _, rec := range strings.Split(string(raw), "\x1e") {
				if rec == "" {
					continue
				}
				cols := strings.Split(rec, "\x1f")
				if len(cols) < 4 {
					continue
				}
				id := strings.TrimSpace(cols[0])
				if id == "" {
					continue
				}
				title := strings.TrimSpace(cols[1])
				uris := strings.TrimSpace(cols[2])
				parent := strings.TrimSpace(cols[3])
				e := out[id]
				if title != "" && e.Title == "" {
					e.Title = title
				}
				if parent != "" && e.Parent == "" {
					e.Parent = parent
				}
				if ws := firstAgyWorkspaceURI(uris); ws != "" {
					e.Cwd = ws
				}
				out[id] = e
			}
		}
	}

	// 3. For subagents whose workspace is a temporary antigravity-cli worktree,
	//    inherit the root parent's workspace path so they group under the real repo.
	for id, e := range out {
		if e.Parent == "" {
			continue
		}
		if e.Cwd != "" && !strings.Contains(filepath.ToSlash(e.Cwd), "/antigravity-cli/worktrees/") {
			continue
		}
		cur := e.Parent
		for depth := 0; depth < 8 && cur != ""; depth++ {
			p, ok := out[cur]
			if !ok {
				break
			}
			if p.Cwd != "" && !strings.Contains(filepath.ToSlash(p.Cwd), "/antigravity-cli/worktrees/") {
				e.Cwd = p.Cwd
				out[id] = e
				break
			}
			cur = p.Parent
		}
	}
	return out
}

func firstAgyWorkspaceURI(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var uris []string
	if err := json.Unmarshal([]byte(raw), &uris); err != nil || len(uris) == 0 {
		return ""
	}
	for _, u := range uris {
		if p := decodeAgyFileURI(u); p != "" {
			return p
		}
	}
	return ""
}

func decodeAgyFileURI(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		return raw
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "file" {
		return ""
	}
	p, err := url.PathUnescape(parsed.Path)
	if err != nil {
		p = parsed.Path
	}
	// Strip leading "/" before Windows drive letters like "/C:/Users/...".
	if len(p) >= 3 && p[0] == '/' && p[2] == ':' {
		p = p[1:]
	}
	return p
}

func agySessionFromPath(path string) string {
	// .../.gemini/antigravity-cli/brain/<session>/.system_generated/logs/transcript_full.jsonl
	return filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(path))))
}

func applyAgyMetaToTask(meta map[string]agyMetaEntry, path string, ctx *ParseCtx) {
	if len(meta) == 0 {
		return
	}
	sess := ctx.Session
	if sess == "" {
		sess = agySessionFromPath(path)
	}
	e, ok := meta[sess]
	if !ok {
		return
	}
	if e.Cwd != "" && (ctx.Cwd == "" || strings.Contains(filepath.ToSlash(ctx.Cwd), "/antigravity-cli/worktrees/")) {
		ctx.Cwd = e.Cwd
	}
	if e.Title != "" && ctx.Title == "" {
		ctx.Title = e.Title
	}
	if e.Parent != "" && ctx.ParentSession == "" {
		ctx.ParentSession = e.Parent
		ctx.Sub = true
	}
}

func (u *UsageTracker) applyAgyMetadataLocked(meta map[string]agyMetaEntry) {
	if len(meta) == 0 {
		return
	}
	for path, tf := range u.state.Files {
		if tf == nil || tf.Kind != "agy" {
			continue
		}
		sess := tf.Ctx.Session
		if sess == "" {
			sess = agySessionFromPath(path)
		}
		e, ok := meta[sess]
		if !ok {
			continue
		}
		if e.Cwd != "" && (tf.Ctx.Cwd == "" || strings.Contains(filepath.ToSlash(tf.Ctx.Cwd), "/antigravity-cli/worktrees/")) && tf.Ctx.Cwd != e.Cwd {
			tf.Ctx.Cwd = e.Cwd
			u.dirty = true
			u.bumpStateRevLocked()
		}
		if e.Title != "" && tf.Ctx.Title == "" {
			tf.Ctx.Title = e.Title
			u.dirty = true
			u.bumpStateRevLocked()
		}
		if e.Parent != "" && tf.Ctx.ParentSession == "" {
			tf.Ctx.ParentSession = e.Parent
			tf.Ctx.Sub = true
			u.dirty = true
			u.bumpStateRevLocked()
		}
	}
}

func (u *UsageTracker) prepareFileTaskLocked(kind, path string, cutoff int64) (fileScanTask, bool) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return fileScanTask{}, false
	}
	size := info.Size()
	mtimeNS := info.ModTime().UnixNano()
	tf := u.state.Files[path]
	if tf == nil && u.filesBase != nil {
		tf = u.filesBase[path]
	}
	if tf == nil && info.ModTime().Unix() < cutoff {
		return fileScanTask{}, false
	}

	var auxSize, auxMtime int64
	grokUsagePath := ""
	if kind == "grok" {
		grokUsagePath = filepath.Join(filepath.Dir(path), "usage.json")
		if ainfo, err := os.Stat(grokUsagePath); err == nil {
			auxSize = ainfo.Size()
			auxMtime = ainfo.ModTime().UnixNano()
		}
	}
	if tf != nil && tf.Size == size && tf.MtimeNS == mtimeNS &&
		(kind != "grok" || (tf.AuxSize == auxSize && tf.AuxMtime == auxMtime)) {
		return fileScanTask{}, false
	}
	task := fileScanTask{
		kind:      kind,
		path:      path,
		size:      size,
		mtimeNS:   mtimeNS,
		mtimeUnix: info.ModTime().Unix(),
		auxSize:   auxSize,
		auxMtime:  auxMtime,
	}
	if kind == "grok" && (tf == nil || tf.AuxSize != auxSize || tf.AuxMtime != auxMtime) {
		task.grokUsagePath = grokUsagePath
	}
	if tf != nil {
		task.offset = tf.Offset
		task.ctx = cloneParseCtx(tf.Ctx)
	}
	return task, true
}

func (u *UsageTracker) applyFileScanResultLocked(res fileScanResult, cutoff int64) {
	task := res.task
	tf := u.state.Files[task.path]
	if tf == nil {
		tf = &TrackedFile{Kind: task.kind}
		u.state.Files[task.path] = tf
	}
	tf.Offset = res.offset
	tf.Ctx = res.ctx
	tf.Size = task.size
	tf.MtimeNS = task.mtimeNS
	if task.kind == "grok" {
		tf.AuxSize = task.auxSize
		tf.AuxMtime = task.auxMtime
	}
	u.dirty = true
	u.bumpStateRevLocked()

	repo := repoLabel(tf.Ctx.Cwd)
	sumOwned := res.out.sumOwned
	var (
		lastBTS    int64
		lastEvProv string
		lastModel  string
		lastBucket *UsageBucket
	)
	for _, ev := range res.out.Events {
		if ev.DedupeKey != "" {
			if !u.state.Seen.First(ev.DedupeKey, ev.TS) {
				continue
			}
			if !sumOwned {
				tf.Ctx.Sum = cloneTokenUsageWithEst(tf.Ctx.Sum)
				sumOwned = true
			}
			tf.Ctx.Sum.addOwned(ev.Usage, false)
			updateSpan(&tf.Ctx, ev.TS)
		}
		ts := ev.TS
		if ts == 0 {
			ts = task.mtimeUnix
		}
		if ts >= cutoff {
			bts := ts - (ts % usageBucketSec)
			model := ev.Model
			if model == "" {
				model = "unknown"
			}
			if lastBucket != nil && bts == lastBTS && ev.Provider == lastEvProv && model == lastModel {
				lastBucket.Usage.addOwned(ev.Usage, true)
				u.dirty = true
				if u.coldCutoff > 0 && bts < u.coldCutoff {
					u.coldDirty = true
					u.coldRollup.valid = false
				}
			} else {
				lastBucket = u.addBucketOwnedLocked(ts, task.kind, ev.Provider, model, repo, ev.Usage, true)
				lastBTS = bts
				lastEvProv = ev.Provider
				lastModel = model
			}
		}
	}
	for _, lim := range res.out.Limits {
		u.recordLimitLocked(lim)
	}
}

// LocalLimits returns a copy of the latest locally observed plan limits (e.g.
// Codex rate_limits, Copilot quotaSnapshots).
func (u *UsageTracker) LocalLimits() map[string]LocalLimit {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.ensureHotLoaded()
	out := map[string]LocalLimit{}
	for k, v := range u.state.Limits {
		if v != nil {
			out[k] = *v
		}
	}
	return out
}

// LiveSessions returns recently active coding-agent sessions matching
// filterAgent ("" for all), safe for concurrent callers.
func (u *UsageTracker) LiveSessions(now int64, filterAgent string) []LiveAgentSession {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.ensureHotLoaded()
	if now <= 0 {
		now = time.Now().Unix()
	}
	return u.liveSessionsLocked(now, strings.ToLower(strings.TrimSpace(filterAgent)))
}

// buildRollupLocked builds a UsageRollup using cached immutable cold daily rows
// when available so hot-only updates only iterate hot buckets (TS >= coldCutoff).
func (u *UsageTracker) buildRollupLocked(host string, now int64) (UsageRollup, *coldRollupCache) {
	if now <= 0 {
		now = time.Now().Unix()
	}
	if strings.TrimSpace(host) == "" {
		host = LocalHostLabel()
	}
	// Fast incremental path: when a cold cutoff exists strictly before the 24h
	// rolling window and cold buckets have not been modified.
	if u.coldCutoff > 0 && u.coldCutoff <= now-86400-usageBucketSec && !u.coldDirty && u.coldFileInfo != nil && u.hotBucketsValidLocked() {
		tzLoc, tzName, tzOff, minOff, maxOff, winStart := currentColdRollupTZKey(now, u.coldMinTS, u.coldCutoff)
		if u.coldRollup.matches(u.coldCutoff, u.coldFileInfo, u.state.Prices, tzLoc, tzName, tzOff, minOff, maxOff, winStart) {
			return BuildUsageRollupFromColdAndHot(u.coldRollup.rows, u.activeHotBucketsLocked(), host, now), nil
		}
		if !u.coldLoaded && u.opts.StatePath != "" {
			if sc, ok := loadColdRollupSidecar(u.opts.StatePath, u.coldCutoff, u.coldFileInfo, u.state.Prices, tzLoc, tzName, tzOff, minOff, maxOff, winStart); ok {
				u.coldRollup = sc
				return BuildUsageRollupFromColdAndHot(u.coldRollup.rows, u.activeHotBucketsLocked(), host, now), nil
			}
		}
		// Cache miss: load cold buckets, aggregate cold once, cache in memory + sidecar.
		u.ensureColdLoadedLocked()
		if u.hotBucketsValidLocked() && u.coldFileInfo != nil {
			coldRows := BuildColdRollupDaily(u.state.Buckets, u.coldCutoff, now)
			c := coldRollupCache{
				valid:       true,
				cutoff:      u.coldCutoff,
				coldSize:    u.coldFileInfo.Size(),
				coldMtime:   u.coldFileInfo.ModTime().UnixNano(),
				tzLocation:  tzLoc,
				tzName:      tzName,
				tzOffset:    tzOff,
				coldMinOff:  minOff,
				coldMaxOff:  maxOff,
				windowStart: winStart,
				pricesID:    u.state.Prices,
				rows:        coldRows,
			}
			u.coldRollup = c
			var sidecar *coldRollupCache
			if u.opts.StatePath != "" && !u.readOnly {
				cp := c
				sidecar = &cp
			}
			return BuildUsageRollupFromColdAndHot(coldRows, u.activeHotBucketsLocked(), host, now), sidecar
		}
	}
	u.ensureColdLoadedLocked()
	return BuildUsageRollup(u.state.Buckets, host, now), nil
}

// Rollup returns a compact 365-day + rolling-24h UsageRollup built from the
// tracker's loaded buckets (safe for concurrent callers).
func (u *UsageTracker) Rollup(host string, now int64) UsageRollup {
	u.mu.Lock()
	u.ensureHotLoaded()
	if now <= 0 {
		now = time.Now().Unix()
	}
	if strings.TrimSpace(host) == "" {
		host = LocalHostLabel()
	}
	rollup, sidecar := u.buildRollupLocked(host, now)
	statePath := u.opts.StatePath
	u.mu.Unlock()
	if sidecar != nil {
		saveColdRollupSidecar(statePath, *sidecar)
	}
	return rollup
}

// usageWindowDays is how many local calendar days, ending today, a usage
// window covers. Windows up to 24 h are 0: they roll with the clock. Longer
// ones are whole days everywhere, because rollups and the daily chart keep
// nothing finer, so a total does not depend on which of them supplied it.
func usageWindowDays(sinceSec float64) int {
	if sinceSec <= 86400 {
		return 0
	}
	return int(math.Ceil(sinceSec / 86400))
}

// localDayStart is local midnight at the start of now's day, offset by days.
func localDayStart(now int64, days int) time.Time {
	t := time.Unix(now, 0).Local()
	return time.Date(t.Year(), t.Month(), t.Day()+days, 0, 0, 0, 0, t.Location())
}

// usageWindow returns the bucket start times a window covers, from inclusive,
// to exclusive.
func usageWindow(sinceSec float64, now int64) (from, to int64) {
	if days := usageWindowDays(sinceSec); days > 0 {
		return localDayStart(now, 1-days).Unix(), localDayStart(now, 1).Unix()
	}
	return now - int64(sinceSec) - usageBucketSec + 1, math.MaxInt64
}

// Query aggregates tracked 15-minute UTC buckets for the given window and
// grouping ("agent", "provider", "model", "repo", or "day"). Windows over 24 h are whole
// local days, as in QueryRollup (see usageWindowDays).
func (u *UsageTracker) Query(sinceSec float64, by, filterAgent string, includeLive bool, now int64) UsageReport {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.ensureHotLoaded()
	if now <= 0 {
		now = time.Now().Unix()
	}
	if sinceSec <= 0 {
		sinceSec = 7 * 86400
	}
	if by == "" {
		by = "agent"
	}
	fromTS, toTS := usageWindow(sinceSec, now)
	if !u.coldLoaded && u.coldFileInfo != nil && (u.coldCutoff == 0 || fromTS < u.coldCutoff) {
		u.ensureColdLoadedLocked()
	}
	filterAgent = strings.ToLower(strings.TrimSpace(filterAgent))

	type acc struct {
		usage    TokenUsage
		unpriced bool
		present  bool
	}
	var totals acc
	unpricedModels := map[string]bool{}

	srcBuckets := u.state.Buckets
	if u.coldCutoff > 0 && fromTS >= u.coldCutoff && u.hotBucketsValidLocked() {
		srcBuckets = u.activeHotBucketsLocked()
	}

	var groups map[string]*acc
	var dayPoints []DailyPoint
	var dayBounds []int64
	var dayAcc []acc
	if by == "day" {
		wDays := usageWindowDays(sinceSec)
		if wDays <= 0 {
			wDays = 3 // covers any <=24h rolling window across local midnight + DST
		}
		dayPoints, dayBounds = makeContiguousDayWindow(wDays, now)
		dayAcc = make([]acc, len(dayPoints))
	} else {
		groups = map[string]*acc{}
	}

	addToAcc := func(g *acc, b *UsageBucket) {
		g.present = true
		us := b.Usage
		us.Est = nil // only the sum of the costs is wanted
		g.usage.Add(us)
		totals.usage.Add(us)
		if b.Usage.Cost == nil && b.Usage.Total() > 0 {
			g.unpriced = true
			totals.unpriced = true
			if b.Model != "" && b.Model != "unknown" {
				unpricedModels[b.Model] = true
			}
		}
	}

	for _, b := range srcBuckets {
		if b == nil || b.TS < fromTS || b.TS >= toTS {
			continue
		}
		if filterAgent != "" && b.Kind != filterAgent {
			continue
		}
		if by == "day" {
			if idx := dayIndexForTS(b.TS, dayBounds); idx >= 0 {
				addToAcc(&dayAcc[idx], b)
				continue
			}
			// Rare out-of-window future timestamp fallback.
			key := time.Unix(b.TS, 0).Local().Format("2006-01-02")
			if groups == nil {
				groups = map[string]*acc{}
			}
			g := groups[key]
			if g == nil {
				g = &acc{}
				groups[key] = g
			}
			addToAcc(g, b)
			continue
		}
		var key string
		switch by {
		case "model":
			key = b.Model
		case "provider":
			key = providerGroupKey(b.Kind, b.Provider, b.Model)
		case "repo":
			key = b.Repo
		default:
			key = b.Kind
		}
		g := groups[key]
		if g == nil {
			g = &acc{}
			groups[key] = g
		}
		addToAcc(g, b)
	}

	toRow := func(key string, a *acc) UsageRow {
		var tokCost *float64
		if a.usage.Cost != nil {
			c := *a.usage.Cost
			tokCost = &c
		}
		return UsageRow{
			Key:          key,
			Input:        a.usage.Input,
			Output:       a.usage.Output,
			CacheRead:    a.usage.CacheRead,
			CacheWrite:   a.usage.CacheWrite,
			Reasoning:    a.usage.Reasoning,
			Total:        a.usage.Total(),
			Turns:        a.usage.Turns,
			Cost:         a.usage.Cost,
			TokenCostUSD: tokCost,
			Unpriced:     a.unpriced,
		}
	}
	var rows []UsageRow
	if by == "day" {
		rows = make([]UsageRow, 0, len(dayPoints)+len(groups))
		for i := range dayAcc {
			if dayAcc[i].present {
				rows = append(rows, toRow(dayPoints[i].Date, &dayAcc[i]))
			}
		}
		if len(groups) > 0 {
			for k, a := range groups {
				rows = append(rows, toRow(k, a))
			}
			sort.Slice(rows, func(i, j int) bool { return rows[i].Key < rows[j].Key })
		}
	} else {
		rows = make([]UsageRow, 0, len(groups))
		for k, a := range groups {
			rows = append(rows, toRow(k, a))
		}
		sort.Slice(rows, func(i, j int) bool {
			if rows[i].Total != rows[j].Total {
				return rows[i].Total > rows[j].Total
			}
			return rows[i].Key < rows[j].Key
		})
	}
	unpriced := make([]string, 0, len(unpricedModels))
	for m := range unpricedModels {
		unpriced = append(unpriced, m)
	}
	sort.Strings(unpriced)

	rep := UsageReport{
		SinceSec:       sinceSec,
		By:             by,
		AgentFilter:    filterAgent,
		Rows:           rows,
		Totals:         toRow("total", &totals),
		UnpricedModels: unpriced,
		ScannedAt:      u.lastScan,
	}
	if includeLive {
		rep.Live = u.liveSessionsLocked(now, filterAgent)
	}
	return rep
}

func (u *UsageTracker) liveSessionsLocked(now int64, filterAgent string) []LiveAgentSession {
	var out []LiveAgentSession
	for _, tf := range u.state.Files {
		if filterAgent != "" && tf.Kind != filterAgent {
			continue
		}
		last := tf.Ctx.LastTS
		if mt := tf.MtimeNS / 1e9; mt > last {
			last = mt
		}
		if last == 0 {
			continue
		}
		age := now - last
		state := ""
		switch {
		case age <= usageWorkingSec || (tf.Ctx.TurnOpen && age <= usageOpenSec):
			state = "working"
		case age <= usageActiveSec:
			state = "idle"
		case age <= 3600:
			state = "recent"
		default:
			continue
		}
		out = append(out, LiveAgentSession{
			Kind:    tf.Kind,
			Session: tf.Ctx.Session,
			Repo:    repoLabel(tf.Ctx.Cwd),
			Branch:  tf.Ctx.Branch,
			Model:   tf.Ctx.Model,
			Title:   tf.Ctx.Title,
			State:   state,
			LastTS:  last,
			Sub:     tf.Ctx.Sub,
			BG:      tf.Ctx.BG,
			Usage:   cloneTokenUsage(tf.Ctx.Sum),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastTS > out[j].LastTS })
	return out
}

// ---------------------------------------------------------------- formatting & CLI

func humanTokens(n int64) string {
	switch {
	case n >= 1_000_000_000:
		return fmt.Sprintf("%.2fB", float64(n)/1e9)
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1_000:
		return fmt.Sprintf("%.1fK", float64(n)/1e3)
	default:
		return strconv.FormatInt(n, 10)
	}
}

func humanCost(c *float64, unpriced bool) string {
	if c == nil {
		if unpriced {
			return "-?"
		}
		return "-"
	}
	s := fmt.Sprintf("$%.2f", *c)
	if unpriced {
		s += "?"
	}
	return s
}

func cmdUsage(a *Args) error {
	if strings.TrimSpace(a.Hosts) != "" {
		if a.Sessions {
			return fail("agent-coord usage: --sessions is not supported with --hosts")
		}
		if a.UsageBy == "pr" {
			return fail("agent-coord usage: --by pr is not supported with --hosts (use agent, provider, model, repo, or day)")
		}
		if a.Storage {
			return fail("agent-coord usage: --storage is not supported with --hosts")
		}
		if a.Rollup {
			return fail("agent-coord usage: --rollup is not supported with --hosts")
		}
		if a.Bedside || a.BedsideCompare || a.BedsideDir != "" {
			return fail("agent-coord usage: --bedside flags are not supported with --hosts")
		}
		if a.Live {
			return fail("agent-coord usage: --live is not supported with --hosts")
		}
		return cmdFleet(a)
	}
	if a.Storage {
		rep := ScanAgentStorage("", 200000)
		if a.JSON {
			out("%s", marshalIndent(rep))
			return nil
		}
		out("%-18s %10s %8s  %s", "AGENT", "SIZE", "FILES", "PATHS")
		for _, e := range rep.Entries {
			out("%-18s %10s %8d  %s", e.Agent, FormatStorageBytes(e.Bytes), e.Files, strings.Join(e.Paths, ", "))
		}
		trunc := ""
		if rep.Truncated {
			trunc = " (walk limit reached)"
		}
		out("%-18s %10s %8d%s", "TOTAL", rep.HumanBytes, rep.TotalFiles, trunc)
		return nil
	}
	if a.Rollup {
		return cmdUsageRollup(a)
	}
	since := 7 * 86400.0
	if a.Since != nil {
		since = *a.Since
	}
	by := a.UsageBy
	if by == "" {
		by = "agent"
	}
	cfg := loadConfig(ConfigFile)
	now := int64(nowFn())

	if a.RefreshPrices {
		catalogPath := filepath.Join(meterStateDir(), "prices_catalog.json")
		if _, err := refreshPriceCatalog(catalogPath, dshHomeDir(homeDir(), "", true), now); err != nil {
			return fail("agent-coord usage --refresh-prices: %v", err)
		}
	}

	// Linked session-tree (--sessions) and PR attribution (--by pr) views.
	// BuildLinkedReport reads only u.state.Files (not buckets), so skip loading
	// cold buckets.
	if a.Sessions || by == "pr" {
		tr := newUsageTracker(UsageOptions{AllowNetPriceRefresh: true})
		tr.Scan(now)
		jobsDir := filepath.Join(filepath.Dir(StateFile), "jobs")
		tr.mu.Lock()
		tr.skipColdLoad = true
		tr.mu.Unlock()
		linked := tr.BuildLinkedReport(since, a.FilterAgent, jobsDir, cfg.PRCoordDirs, now)
		tr.mu.Lock()
		tr.skipColdLoad = false
		tr.mu.Unlock()
		if a.Limit > 0 && len(linked.Sessions) > a.Limit {
			linked.Sessions = linked.Sessions[:a.Limit]
		}
		if a.JSON {
			out("%s", marshalIndent(linked))
			return nil
		}
		if by == "pr" {
			printLinkedPRs(linked.PRs)
		} else {
			printLinkedSessions(linked.Sessions)
		}
		return nil
	}

	// Side-by-side comparison against bedside's dataset (--bedside-compare).
	if a.BedsideCompare {
		tr := newUsageTracker(UsageOptions{AllowNetPriceRefresh: true})
		tr.Scan(now)
		ownRep := tr.Query(since, "agent", a.FilterAgent, false, now)
		bdir := defaultBedsideAgentsDir(firstNonEmpty(a.BedsideDir, cfg.BedsideDir))
		ds, err := readBedsideDataset(bdir)
		if err != nil {
			return fail("agent-coord usage --bedside-compare: %v", err)
		}
		bedRep := queryBedsideBuckets(ds, since, "agent", a.FilterAgent, now)
		rows := compareBedsideReports(ownRep, bedRep)
		if a.JSON {
			out("%s", marshalIndent(map[string]any{"bedside": ds, "since_seconds": since, "rows": rows}))
			return nil
		}
		printBedsideCompare(ds, rows)
		return nil
	}

	// Merge bedside dataset (--bedside) into the report without double-counting.
	if a.Bedside || a.BedsideDir != "" {
		tr := newUsageTracker(UsageOptions{AllowNetPriceRefresh: true})
		tr.Scan(now)
		bdir := defaultBedsideAgentsDir(firstNonEmpty(a.BedsideDir, cfg.BedsideDir))
		ds, err := readBedsideDataset(bdir)
		if err != nil {
			return fail("agent-coord usage --bedside: %v", err)
		}
		tr.mu.Lock()
		tr.ensureColdLoadedLocked()
		merged := mergeBedsideBuckets(tr.state.Buckets, ds)
		tr.mu.Unlock()
		rep := tr.Query(since, by, a.FilterAgent, a.Live, now)
		if a.JSON {
			out("%s", marshalIndent(map[string]any{"report": rep, "bedside": ds, "merged_buckets": merged}))
			return nil
		}
		printUsageReport(&rep, false, a.Live)
		out("merged %d buckets from bedside dataset (%s; %d total, %d approx)", merged, ds.Dir, ds.BucketCount, ds.ApproxBuckets)
		return nil
	}

	var rep UsageReport
	if !a.Local && !a.RefreshPrices {
		// Try the running service first; fall back to direct local scan if unavailable.
		req := map[string]any{"op": "usage", "since": since, "by": by, "live": a.Live}
		if a.FilterAgent != "" {
			req["filter_agent"] = a.FilterAgent
		}
		if r, err := callFn(req, "", 0, false); err == nil && r["error"] == nil {
			if raw, err := json.Marshal(r); err == nil && json.Unmarshal(raw, &rep) == nil {
				printUsageReport(&rep, a.JSON, a.Live)
				return nil
			}
		}
	}
	tr := newUsageTracker(UsageOptions{AllowNetPriceRefresh: true})
	tr.Scan(now)
	if a.Live && !a.JSON {
		rep = UsageReport{
			SinceSec:    since,
			By:          by,
			AgentFilter: strings.ToLower(strings.TrimSpace(a.FilterAgent)),
			Live:        tr.LiveSessions(now, a.FilterAgent),
			ScannedAt:   now,
		}
	} else {
		rep = tr.Query(since, by, a.FilterAgent, a.Live, now)
	}
	printUsageReport(&rep, a.JSON, a.Live)
	return nil
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func printLinkedSessions(sessions []LinkedSession) {
	if len(sessions) == 0 {
		out("no linked agent sessions in that window")
		return
	}
	hasPower := false
	for _, s := range sessions {
		if s.CoordPowerCost > 0 || s.CoordEnergyWh > 0 {
			hasPower = true
			break
		}
	}
	if hasPower {
		out("%-8s %-18s %-20s %5s %9s %9s %9s %5s %8s  %s",
			"AGENT", "REPO", "MODEL", "SUBS", "TOTAL", "TOK_COST", "PWR_COST", "JOBS", "CORE_H", "PRS / SESSION")
	} else {
		out("%-8s %-18s %-20s %5s %9s %9s %5s %8s  %s",
			"AGENT", "REPO", "MODEL", "SUBS", "TOTAL", "TOK_COST", "JOBS", "CORE_H", "PRS / SESSION")
	}
	limit := min(len(sessions), 40)
	for _, s := range sessions[:limit] {
		extra := s.Session
		if len(extra) > 12 {
			extra = extra[:12]
		}
		if len(s.LinkedPRs) > 0 {
			extra = strings.Join(s.LinkedPRs, ",") + " (" + extra + ")"
		}
		jobsStr := "-"
		coreStr := "-"
		if s.CoordJobCount > 0 {
			jobsStr = strconv.Itoa(s.CoordJobCount)
			coreStr = fmt.Sprintf("%.2f", s.CoordCoreSec/3600)
			if s.CoordOOMs > 0 {
				jobsStr += fmt.Sprintf("(%do)", s.CoordOOMs)
			}
		}
		if hasPower {
			pwrStr := "-"
			if s.CoordPowerCost > 0 {
				pwrStr = formatEnergyCost(s.CoordPowerCost, s.CoordCurrency)
			} else if s.CoordEnergyWh > 0 {
				pwrStr = formatEnergyWhShort(s.CoordEnergyWh)
			}
			out("%-8s %-18s %-20s %5d %9s %9s %s %5s %8s  %s",
				s.Kind, truncateRunes(s.Repo, 18), truncateRunes(s.Model, 20),
				s.SubagentCount, humanTokens(s.TotalUsage.Total()), humanCost(s.TotalUsage.Cost, false),
				padLeftRunes(pwrStr, 9), jobsStr, coreStr, extra)
		} else {
			out("%-8s %-18s %-20s %5d %9s %9s %5s %8s  %s",
				s.Kind, truncateRunes(s.Repo, 18), truncateRunes(s.Model, 20),
				s.SubagentCount, humanTokens(s.TotalUsage.Total()), humanCost(s.TotalUsage.Cost, false),
				jobsStr, coreStr, extra)
		}
	}
	if len(sessions) > limit {
		out("... showing top %d of %d sessions (use --json for all)", limit, len(sessions))
	}
}

func printLinkedPRs(prs []LinkedPR) {
	if len(prs) == 0 {
		out("no linked PRs in that window (checked session branches, agent-coord jobs, and pr-coord state)")
		return
	}
	out("%-24s %-10s %4s %4s %9s %9s %5s %7s %5s  %s",
		"PR", "STAGE", "SES", "SUB", "TOKENS", "TOK_COST", "JOBS", "CORE_H", "CERTS", "TITLE")
	for _, p := range prs {
		stage := p.Stage
		if stage == "" {
			stage = "-"
		}
		out("%-24s %-10s %4d %4d %9s %9s %5d %7.2f %5d  %s",
			truncateRunes(p.Key, 24), truncateRunes(stage, 10),
			p.SessionCount, p.SubagentCount,
			humanTokens(p.Usage.Total()), humanCost(p.Usage.Cost, false),
			p.CoordJobCount, p.CoordCoreSec/3600, p.PRCoordCerts, truncateRunes(p.Title, 40))
	}
}

func printBedsideCompare(ds *BedsideDataset, rows []BedsideCompareRow) {
	out("bedside dataset: %s (files: %s, %d buckets, %d approx)",
		ds.Dir, strings.Join(ds.FilesRead, ","), ds.BucketCount, ds.ApproxBuckets)
	out("%-12s %11s %11s %8s %10s %10s", "AGENT", "AGENT_COORD", "BEDSIDE", "DELTA%", "AC_TOK$", "BS_TOK$")
	for _, r := range rows {
		delta := "-"
		if r.DeltaPct != nil {
			delta = fmt.Sprintf("%+.1f%%", *r.DeltaPct)
		}
		out("%-12s %11s %11s %8s %10s %10s",
			r.Agent, humanTokens(r.CoordTotal), humanTokens(r.BedsideTotal), delta,
			humanCost(r.CoordCost, false), humanCost(r.BedsideCost, false))
	}
}

func printUsageReport(rep *UsageReport, asJSON, liveOnly bool) {
	if asJSON {
		out("%s", marshalIndent(rep))
		return
	}
	if liveOnly {
		if len(rep.Live) == 0 {
			out("no recent agent sessions (last 1h)")
			return
		}
		out("%-10s %-8s %-20s %-24s %9s %9s %8s", "AGENT", "STATE", "REPO", "MODEL", "TOTAL", "OUTPUT", "TOK_COST")
		for _, s := range rep.Live {
			out("%-10s %-8s %-20s %-24s %9s %9s %8s",
				s.Kind, s.State, truncateRunes(s.Repo, 20), truncateRunes(s.Model, 24),
				humanTokens(s.Usage.Total()), humanTokens(s.Usage.Output), humanCost(s.Usage.Cost, false))
		}
		return
	}
	if len(rep.Rows) == 0 {
		out("no agent token usage in that window")
		return
	}
	out("%-28s %8s %8s %9s %9s %9s %7s %9s",
		strings.ToUpper(rep.By), "INPUT", "OUTPUT", "CACHE_R", "CACHE_W", "TOTAL", "TURNS", "TOK_COST")
	for _, r := range rep.Rows {
		out("%-28s %8s %8s %9s %9s %9s %7d %9s",
			truncateRunes(r.Key, 28),
			humanTokens(r.Input), humanTokens(r.Output),
			humanTokens(r.CacheRead), humanTokens(r.CacheWrite),
			humanTokens(r.Total), r.Turns, humanCost(r.Cost, r.Unpriced))
	}
	t := rep.Totals
	out("%-28s %8s %8s %9s %9s %9s %7d %9s",
		"TOTAL",
		humanTokens(t.Input), humanTokens(t.Output),
		humanTokens(t.CacheRead), humanTokens(t.CacheWrite),
		humanTokens(t.Total), t.Turns, humanCost(t.Cost, t.Unpriced))
	if len(rep.UnpricedModels) > 0 {
		out("unpriced models (add to ~/.config/agent-coord/prices.toml): %s", strings.Join(rep.UnpricedModels, ", "))
	}
}
