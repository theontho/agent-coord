package meter

// Local usage history scanners for Grok Build Desktop, Amp, and Hermes Agent.
//
// All three scanners follow the same incremental, idempotent, zero-CGO
// conventions as usage.go / usage_parse.go:
//   - Only session logs / state DBs already written by each agent are read.
//   - Credential files (auth.json, secrets.json, etc.) are never opened.
//   - SQLite databases are queried strictly read-only via sqlite3RunFn.
//   - State persists inside UsageState (Files + OpenCode stat cache + Buckets)
//     with no UsageState schema change required.
//
// Supported paths:
//   grok (desktop) ~/.grok/agent-host/sessions/*/usage.json (+ meta.json)
//                  ~/.grok/agent-host-daemon/sessions/*/usage.json
//   amp            $AMP_DATA_DIR/threads/**/*.json (or $XDG_DATA_HOME/amp/threads,
//                  ~/.local/share/amp/threads/**/*.json)
//   hermes         $HERMES_HOME/state.db and $HERMES_HOME/profiles/*/state.db
//                  (defaulting to ~/.hermes/state.db)

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	extraAgentMaxTok    = int64(1_000_000_000_000_000)
	grokMaxTurnIDPrefix = "#tn:"
	hermesLookbackSec   = int64(300)
)

func grokMaxTurnFromLastIDs(ids []string) int64 {
	for _, id := range ids {
		if strings.HasPrefix(id, grokMaxTurnIDPrefix) {
			if n, err := strconv.ParseInt(strings.TrimPrefix(id, grokMaxTurnIDPrefix), 10, 64); err == nil && n > 0 {
				return n
			}
		}
	}
	return 0
}

func setGrokMaxTurnInLastIDs(ctx *ParseCtx, tn int64) {
	if tn <= 0 {
		return
	}
	if tn <= grokMaxTurnFromLastIDs(ctx.LastIDs) {
		return
	}
	marker := grokMaxTurnIDPrefix + strconv.FormatInt(tn, 10)
	for i, id := range ctx.LastIDs {
		if strings.HasPrefix(id, grokMaxTurnIDPrefix) {
			ctx.LastIDs[i] = marker
			return
		}
	}
	ctx.LastIDs = append(ctx.LastIDs, marker)
}

func recordGrokDesktopTurnID(ctx *ParseCtx, tid string) {
	var maxMarker string
	turnIDs := make([]string, 0, len(ctx.LastIDs)+1)
	for _, id := range ctx.LastIDs {
		if strings.HasPrefix(id, grokMaxTurnIDPrefix) {
			maxMarker = id
			continue
		}
		turnIDs = append(turnIDs, id)
	}
	turnIDs = append(turnIDs, tid)
	if len(turnIDs) > 32 {
		turnIDs = turnIDs[len(turnIDs)-32:]
	}
	if maxMarker != "" {
		turnIDs = append(turnIDs, maxMarker)
	}
	ctx.LastIDs = turnIDs
}

// grokCLISessionIDs returns candidate session IDs for a Grok CLI events.jsonl
// path by inspecting its sibling usage.json (if present) and parent directory name.
func grokCLISessionIDs(eventsPath string) []string {
	var ids []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s != "" && s != "." && !contains(ids, s) {
			ids = append(ids, s)
		}
	}
	if raw, err := os.ReadFile(filepath.Join(filepath.Dir(eventsPath), "usage.json")); err == nil {
		var doc struct {
			SessionID string `json:"sessionId"`
		}
		if json.Unmarshal(raw, &doc) == nil {
			add(doc.SessionID)
		}
	}
	add(filepath.Base(filepath.Dir(eventsPath)))
	return ids
}

func grokTrackedMaxTurnNumber(oldPath string, oldTF *TrackedFile) int64 {
	if oldTF == nil {
		return 0
	}
	// Grok Desktop tracks usage.json files directly and stores the consumed turns
	// array count in Ctx.Seq (because turnNumber can repeat with distinct turnIds).
	// Recover the highest consumed turnNumber from LastIDs (or by inspecting the
	// first Ctx.Seq entries in oldPath for states written before #tn: markers).
	if filepath.Base(oldPath) == "usage.json" {
		if tn := grokMaxTurnFromLastIDs(oldTF.Ctx.LastIDs); tn > 0 {
			return tn
		}
		if raw, err := os.ReadFile(oldPath); err == nil {
			var parsed grokDesktopUsageFile
			if json.Unmarshal(raw, &parsed) == nil {
				limit := int(oldTF.Ctx.Seq)
				if limit > len(parsed.Turns) {
					limit = len(parsed.Turns)
				}
				var maxTN int64
				for i := 0; i < limit; i++ {
					if parsed.Turns[i].TurnNumber > maxTN {
						maxTN = parsed.Turns[i].TurnNumber
					}
				}
				if maxTN > 0 {
					return maxTN
				}
			}
		}
		return oldTF.Ctx.Seq
	}
	return oldTF.Ctx.Seq
}

func buildGrokSessionIndex(files map[string]*TrackedFile) map[string]string {
	idx := make(map[string]string)
	for p, tf := range files {
		if tf == nil || tf.Kind != "grok" || tf.Ctx.Session == "" {
			continue
		}
		if prev, exists := idx[tf.Ctx.Session]; !exists || p < prev {
			idx[tf.Ctx.Session] = p
		}
	}
	return idx
}

// transferGrokSessionWithIndexLocked hands off counted-turn state when a Grok
// session previously tracked from Grok Build Desktop
// (~/.grok/agent-host*/sessions/*) later appears under Grok CLI
// (~/.grok/sessions/*/*/events.jsonl), preventing one-way double-counting while
// still picking up newer CLI turns. Caller must hold u.mu.
func (u *UsageTracker) transferGrokSessionWithIndexLocked(eventsPath string, idxPtr *map[string]string, alreadyStatted bool) {
	if u.state.Files[eventsPath] != nil {
		return
	}
	if !alreadyStatted {
		info, err := os.Stat(eventsPath)
		if err != nil || info.IsDir() {
			return
		}
	}
	cands := grokCLISessionIDs(eventsPath)
	if len(cands) == 0 {
		return
	}
	cleanNew := filepath.Clean(eventsPath)
	var oldPath string
	var oldTF *TrackedFile
	if idxPtr != nil {
		if *idxPtr == nil {
			*idxPtr = buildGrokSessionIndex(u.state.Files)
		}
		for _, cand := range cands {
			p, ok := (*idxPtr)[cand]
			if !ok {
				continue
			}
			if filepath.Clean(p) != cleanNew {
				if oldPath == "" || p < oldPath {
					oldPath = p
					oldTF = u.state.Files[p]
				}
			} else {
				for k, tf := range u.state.Files {
					if tf == nil || tf.Kind != "grok" || tf.Ctx.Session != cand || filepath.Clean(k) == cleanNew {
						continue
					}
					if oldPath == "" || k < oldPath {
						oldPath = k
						oldTF = tf
					}
				}
			}
		}
	} else {
		for k, tf := range u.state.Files {
			if tf == nil || tf.Kind != "grok" || tf.Ctx.Session == "" || filepath.Clean(k) == cleanNew {
				continue
			}
			if contains(cands, tf.Ctx.Session) && (oldPath == "" || k < oldPath) {
				oldPath = k
				oldTF = tf
			}
		}
	}
	if oldTF == nil {
		return
	}
	cliCtx := cloneParseCtx(oldTF.Ctx)
	cliCtx.Seq = grokTrackedMaxTurnNumber(oldPath, oldTF)
	cliCtx.LastIDs = nil
	u.state.Files[eventsPath] = &TrackedFile{
		Kind: "grok",
		Ctx:  cliCtx,
	}
	delete(u.state.Files, oldPath)
	if idxPtr != nil && *idxPtr != nil && oldTF.Ctx.Session != "" {
		(*idxPtr)[oldTF.Ctx.Session] = eventsPath
	}
	u.dirty = true
	u.bumpStateRevLocked()
}

func clampExtraTok(v int64) int64 {
	if v <= 0 {
		return 0
	}
	if v > extraAgentMaxTok {
		return extraAgentMaxTok
	}
	return v
}

// scanExtraAgentsLocked scans Grok Build Desktop, Amp, and Hermes local usage
// stores incrementally. Caller must hold u.mu.
func (u *UsageTracker) scanExtraAgentsLocked(cutoff int64) {
	u.ensureLoaded()
	u.scanGrokDesktopLocked(cutoff)
	u.scanAmpLocked(cutoff)
	u.scanHermesLocked(cutoff)
}

// ---------------------------------------------------------------- Grok Build Desktop

type grokDesktopMeta struct {
	SessionID      string   `json:"sessionId"`
	Title          string   `json:"title"`
	WorkspacePaths []string `json:"workspacePaths"`
	CreatedAtMs    int64    `json:"createdAtMs"`
	UpdatedAtMs    int64    `json:"updatedAtMs"`
}

type grokDesktopModelStats struct {
	InputTokens         int64    `json:"inputTokens"`
	OutputTokens        int64    `json:"outputTokens"`
	CachedReadTokens    int64    `json:"cachedReadTokens"`
	CacheCreationTokens int64    `json:"cacheCreationTokens"`
	ReasoningTokens     int64    `json:"reasoningTokens"`
	CostUsdTicks        *float64 `json:"costUsdTicks"`
}

type grokDesktopUsageTurn struct {
	TurnNumber          int64                            `json:"turnNumber"`
	TurnID              string                           `json:"turnId"`
	EndedAt             any                              `json:"endedAt"`
	InputTokens         int64                            `json:"inputTokens"`
	OutputTokens        int64                            `json:"outputTokens"`
	CachedReadTokens    int64                            `json:"cachedReadTokens"`
	CacheCreationTokens int64                            `json:"cacheCreationTokens"`
	ReasoningTokens     int64                            `json:"reasoningTokens"`
	CostUsdTicks        *float64                         `json:"costUsdTicks"`
	PrimaryModelID      string                           `json:"primaryModelId"`
	ModelUsage          map[string]grokDesktopModelStats `json:"modelUsage"`
}

type grokDesktopUsageFile struct {
	SessionID string                 `json:"sessionId"`
	UpdatedAt any                    `json:"updatedAt"`
	Turns     []grokDesktopUsageTurn `json:"turns"`
}

func (u *UsageTracker) grokDesktopUsagePaths() []string {
	h := u.opts.HomeDir
	globs := []string{
		filepath.Join(h, ".grok", "agent-host", "sessions", "*", "usage.json"),
		filepath.Join(h, ".grok", "agent-host-daemon", "sessions", "*", "usage.json"),
	}
	seen := map[string]bool{}
	var paths []string
	for _, g := range globs {
		matches, _ := filepath.Glob(g)
		for _, p := range matches {
			if !seen[p] {
				seen[p] = true
				paths = append(paths, p)
			}
		}
	}
	sort.Strings(paths)
	return paths
}

// scanGrokDesktopLocked incrementally scans Grok Build Desktop v2 agent-host
// session usage.json files and emits buckets under kind "grok".
func (u *UsageTracker) scanGrokDesktopLocked(cutoff int64) {
	u.ensureLoaded()
	paths := u.grokDesktopUsagePaths()
	if len(paths) == 0 {
		return
	}

	// Build a map of session IDs already accounted for by another tracked grok
	// file (e.g., Grok CLI ~/.grok/sessions/*/*/events.jsonl) so a session
	// present in both layouts is never double-counted.
	otherGrokSessions := map[string]string{} // sessionID -> tracked file path
	for p, tf := range u.state.Files {
		if tf == nil || tf.Kind != "grok" || tf.Ctx.Session == "" {
			continue
		}
		if tf.Ctx.Sum.Total() > 0 || (tf.Ctx.Sum.Cost != nil && *tf.Ctx.Sum.Cost > 0) {
			otherGrokSessions[tf.Ctx.Session] = p
		}
	}

	for _, usagePath := range paths {
		u.scanOneGrokDesktopFileLocked(usagePath, cutoff, otherGrokSessions)
	}
}

func (u *UsageTracker) scanOneGrokDesktopFileLocked(usagePath string, cutoff int64, otherGrokSessions map[string]string) {
	info, err := os.Stat(usagePath)
	if err != nil || info.IsDir() {
		return
	}
	size := info.Size()
	mtimeNS := info.ModTime().UnixNano()
	tf := u.state.Files[usagePath]
	if tf == nil && info.ModTime().Unix() < cutoff {
		return
	}

	sesDir := filepath.Dir(usagePath)
	metaPath := filepath.Join(sesDir, "meta.json")
	var metaSize, metaMtime int64
	if minfo, err := os.Stat(metaPath); err == nil && !minfo.IsDir() {
		metaSize = minfo.Size()
		metaMtime = minfo.ModTime().UnixNano()
	}

	if tf != nil && tf.Size == size && tf.MtimeNS == mtimeNS &&
		tf.AuxSize == metaSize && tf.AuxMtime == metaMtime {
		return
	}

	ctx := ParseCtx{}
	if tf != nil {
		ctx = cloneParseCtx(tf.Ctx)
	}
	// Session dir basename is the UUID fallback before reading JSON.
	if ctx.Session == "" {
		if base := filepath.Base(sesDir); base != "" && base != "." {
			ctx.Session = base
		}
	}

	var metaUpdatedTS int64
	if metaSize > 0 {
		if mdata, err := os.ReadFile(metaPath); err == nil {
			var meta grokDesktopMeta
			if json.Unmarshal(mdata, &meta) == nil {
				setNonEmpty(&ctx.Session, strings.TrimSpace(meta.SessionID))
				setNonEmpty(&ctx.Title, strings.TrimSpace(meta.Title))
				for _, wp := range meta.WorkspacePaths {
					if strings.TrimSpace(wp) != "" {
						setNonEmpty(&ctx.Cwd, strings.TrimSpace(wp))
						break
					}
				}
				if meta.UpdatedAtMs > 0 {
					metaUpdatedTS = meta.UpdatedAtMs / 1000
					updateSpan(&ctx, metaUpdatedTS)
				}
				if meta.CreatedAtMs > 0 {
					updateSpan(&ctx, meta.CreatedAtMs/1000)
				}
			}
		}
	}

	if ctx.Model == "" {
		if b, err := os.ReadFile(filepath.Join(sesDir, "grok-session-model")); err == nil && len(b) <= 256 {
			setNonEmpty(&ctx.Model, strings.TrimSpace(string(b)))
		}
	}
	if b, err := os.ReadFile(filepath.Join(sesDir, "grok-last-active-at")); err == nil && len(b) <= 128 {
		if ts := parseUsageTime(strings.TrimSpace(string(b))); ts > 0 {
			updateSpan(&ctx, ts)
		}
	}

	raw, err := os.ReadFile(usagePath)
	if err != nil {
		return
	}
	var parsed grokDesktopUsageFile
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return
	}
	setNonEmpty(&ctx.Session, strings.TrimSpace(parsed.SessionID))

	// Skip if another grok file already recorded usage for this exact session.
	if existingPath, dup := otherGrokSessions[ctx.Session]; dup && existingPath != usagePath {
		return
	}

	fallbackTS := parseUsageTime(parsed.UpdatedAt)
	if fallbackTS == 0 {
		fallbackTS = metaUpdatedTS
	}
	if fallbackTS == 0 {
		fallbackTS = info.ModTime().Unix()
	}

	var out ParseOut
	parseGrokDesktopUsage(&parsed, fallbackTS, &ctx, u.prices, &out)

	if tf == nil {
		tf = &TrackedFile{Kind: "grok"}
		u.state.Files[usagePath] = tf
	}
	tf.Ctx = ctx
	tf.Size = size
	tf.MtimeNS = mtimeNS
	tf.AuxSize = metaSize
	tf.AuxMtime = metaMtime
	u.dirty = true
	u.bumpStateRevLocked()

	repo := repoLabel(tf.Ctx.Cwd)
	for _, ev := range out.Events {
		ts := ev.TS
		if ts == 0 {
			ts = fallbackTS
		}
		if ts >= cutoff {
			u.addBucketLocked(ts, "grok", ev.Model, repo, ev.Usage)
		}
	}
	if ctx.Session != "" && (tf.Ctx.Sum.Total() > 0 || (tf.Ctx.Sum.Cost != nil && *tf.Ctx.Sum.Cost > 0)) {
		otherGrokSessions[ctx.Session] = usagePath
	}
}

// parseGrokDesktopUsage extracts new turns from Grok Build Desktop's usage.json.
//
// Unlike Grok CLI's usage.json, Grok Build Desktop can emit duplicate turnNumber
// values with distinct turnId values (for example a 0-token placeholder followed
// by a "usage:<uuid>" entry sharing the next turnNumber). Using ctx.Seq as the
// 0-based count of consumed turns array entries — plus a small ring buffer of
// seen turnIds in ctx.LastIDs — handles duplicate turnNumbers without dropping
// or double-counting turns.
func parseGrokDesktopUsage(file *grokDesktopUsageFile, fallbackTS int64, ctx *ParseCtx, prices *PriceTable, out *ParseOut) {
	total := len(file.Turns)
	start := int(ctx.Seq)
	if start < 0 {
		start = 0
	}
	if total < start {
		// File shrank/reset; clamp cursor without re-emitting earlier turns.
		ctx.Seq = int64(total)
		return
	}
	for i := start; i < total; i++ {
		ctx.Seq = int64(i + 1)
		t := file.Turns[i]
		setGrokMaxTurnInLastIDs(ctx, t.TurnNumber)
		tid := strings.TrimSpace(t.TurnID)
		if tid != "" {
			if contains(ctx.LastIDs, tid) {
				continue
			}
			recordGrokDesktopTurnID(ctx, tid)
		}

		ts := parseUsageTime(t.EndedAt)
		if ts == 0 {
			ts = fallbackTS
		}

		if len(t.ModelUsage) > 1 {
			models := make([]string, 0, len(t.ModelUsage))
			for m := range t.ModelUsage {
				models = append(models, m)
			}
			sort.Strings(models)
			turnAssigned := false
			for _, m := range models {
				ms := t.ModelUsage[m]
				us := normalizeGrokUsage(ms.InputTokens, ms.CachedReadTokens, ms.CacheCreationTokens, ms.OutputTokens, ms.ReasoningTokens, ms.CostUsdTicks, m, prices)
				if us.Total() == 0 && (us.Cost == nil || *us.Cost == 0) {
					continue
				}
				if !turnAssigned {
					us.Turns = 1
					turnAssigned = true
				}
				modelName := strings.TrimSpace(m)
				if modelName == "" {
					modelName = firstNonEmpty(strings.TrimSpace(t.PrimaryModelID), ctx.Model)
				}
				setNonEmpty(&ctx.Model, modelName)
				ctx.Sum.Add(us)
				updateSpan(ctx, ts)
				out.Events = append(out.Events, UsageEvent{TS: ts, Model: modelName, Usage: us})
			}
			continue
		}

		model := strings.TrimSpace(t.PrimaryModelID)
		if model == "" && len(t.ModelUsage) == 1 {
			for m := range t.ModelUsage {
				model = strings.TrimSpace(m)
			}
		}
		if model == "" {
			model = ctx.Model
		}
		costTicks := t.CostUsdTicks
		if costTicks == nil && len(t.ModelUsage) == 1 {
			for _, ms := range t.ModelUsage {
				if ms.CostUsdTicks != nil {
					costTicks = ms.CostUsdTicks
				}
			}
		}
		us := normalizeGrokUsage(t.InputTokens, t.CachedReadTokens, t.CacheCreationTokens, t.OutputTokens, t.ReasoningTokens, costTicks, model, prices)
		if us.Total() == 0 && (us.Cost == nil || *us.Cost == 0) {
			continue
		}
		us.Turns = 1
		setNonEmpty(&ctx.Model, model)
		ctx.Sum.Add(us)
		updateSpan(ctx, ts)
		out.Events = append(out.Events, UsageEvent{TS: ts, Model: ctx.Model, Usage: us})
	}
}

func normalizeGrokUsage(rawIn, cacheR, cacheW, outTok, reason int64, costTicks *float64, model string, prices *PriceTable) TokenUsage {
	rawIn = clampExtraTok(rawIn)
	cacheR = clampExtraTok(cacheR)
	us := TokenUsage{
		Input:      max(0, rawIn-cacheR),
		CacheRead:  cacheR,
		CacheWrite: clampExtraTok(cacheW),
		Output:     clampExtraTok(outTok),
		Reasoning:  clampExtraTok(reason),
	}
	if costTicks != nil {
		us.Cost = optCost(*costTicks/1e10, true)
	}
	if us.Cost == nil {
		prices.setEstimate(&us, model, PriceExtra{})
	}
	return us
}

// ---------------------------------------------------------------- Amp

type ampThread struct {
	ID          string          `json:"id"`
	Title       string          `json:"title"`
	Cwd         string          `json:"cwd"`
	Workspace   *ampWorkspace   `json:"workspace"`
	Env         *ampThreadEnv   `json:"env"`
	UsageLedger *ampUsageLedger `json:"usageLedger"`
	Messages    []ampMessage    `json:"messages"`
}

type ampWorkspace struct {
	RootPath string `json:"rootPath"`
}

type ampThreadEnv struct {
	Initial *ampEnvInitial `json:"initial"`
}

type ampEnvInitial struct {
	Trees []ampEnvTree `json:"trees"`
}

type ampEnvTree struct {
	URI string `json:"uri"`
}

type ampUsageLedger struct {
	Events *[]ampLedgerEvent `json:"events"`
}

type ampLedgerEvent struct {
	ID          string           `json:"id"`
	Timestamp   any              `json:"timestamp"`
	Model       string           `json:"model"`
	Tokens      *ampLedgerTokens `json:"tokens"`
	ToMessageID *int64           `json:"toMessageId"`
	Credits     *float64         `json:"credits"`
}

type ampLedgerTokens struct {
	Input  int64 `json:"input"`
	Output int64 `json:"output"`
	Total  int64 `json:"total"`
}

type ampMessage struct {
	Role      string           `json:"role"`
	MessageID any              `json:"messageId"`
	Timestamp any              `json:"timestamp"`
	Model     string           `json:"model"`
	Usage     *ampMessageUsage `json:"usage"`
}

type ampMessageUsage struct {
	InputTokens              int64    `json:"inputTokens"`
	OutputTokens             int64    `json:"outputTokens"`
	CacheCreationInputTokens int64    `json:"cacheCreationInputTokens"`
	CacheReadInputTokens     int64    `json:"cacheReadInputTokens"`
	ReasoningTokens          int64    `json:"reasoningTokens"`
	TotalTokens              int64    `json:"totalTokens"`
	Model                    string   `json:"model"`
	Timestamp                any      `json:"timestamp"`
	Credits                  *float64 `json:"credits"`
}

func (u *UsageTracker) ampDataDirs() []string {
	var raw []string
	if v := strings.TrimSpace(os.Getenv("AMP_DATA_DIR")); v != "" {
		for _, part := range filepath.SplitList(v) {
			if p := strings.TrimSpace(part); p != "" {
				raw = append(raw, expandUser(p))
			}
		}
	} else {
		if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
			raw = append(raw, filepath.Join(expandUser(xdg), "amp"))
		}
		raw = append(raw, filepath.Join(u.opts.HomeDir, ".local", "share", "amp"))
	}
	seen := map[string]bool{}
	var out []string
	for _, p := range raw {
		clean := filepath.Clean(p)
		if !seen[clean] {
			seen[clean] = true
			out = append(out, clean)
		}
	}
	return out
}

func (u *UsageTracker) ampThreadFiles() []string {
	seen := map[string]bool{}
	var files []string
	for _, dir := range u.ampDataDirs() {
		threadsDir := filepath.Join(dir, "threads")
		info, err := os.Stat(threadsDir)
		if err != nil || !info.IsDir() {
			continue
		}
		_ = filepath.WalkDir(threadsDir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				return nil
			}
			if strings.EqualFold(filepath.Ext(path), ".json") && !seen[path] {
				seen[path] = true
				files = append(files, path)
			}
			return nil
		})
	}
	sort.Strings(files)
	return files
}

// scanAmpLocked incrementally scans local Amp thread JSON files under
// $AMP_DATA_DIR/threads (or ~/.local/share/amp/threads). Recent Amp versions
// store threads remotely on ampcode.com by default, so when no local threads
// directory exists this is a fast no-op.
func (u *UsageTracker) scanAmpLocked(cutoff int64) {
	u.ensureLoaded()
	for _, path := range u.ampThreadFiles() {
		u.scanOneAmpThreadLocked(path, cutoff)
	}
}

func readOptJSONString(s *jsonFilterScanner) string {
	s.skipWS()
	if s.i >= len(s.b) {
		s.failed = true
		return ""
	}
	if s.b[s.i] != '"' {
		if s.i+4 <= len(s.b) && bytes.HasPrefix(s.b[s.i:], []byte("null")) {
			s.i += 4
			return ""
		}
		s.failed = true
		return ""
	}
	raw, escaped, isStr := s.readStringBytes()
	if !isStr || len(raw) == 0 {
		return ""
	}
	if !escaped {
		return string(raw)
	}
	var out string
	if err := json.Unmarshal(raw, &out); err != nil {
		s.failed = true
		return ""
	}
	return out
}

// parseAmpThreadFast scans an Amp thread JSON file using scanJSONObject,
// skipping multi-megabyte "content"/"toolCalls"/"result" blobs via SIMD
// skipString() with zero intermediate map allocations.
func parseAmpThreadFast(data []byte) (ampThread, bool) {
	var thread ampThread
	ok := scanJSONObject(data, func(key []byte, s *jsonFilterScanner) bool {
		switch string(key) {
		case "id":
			thread.ID = readOptJSONString(s)
			return true
		case "title":
			thread.Title = readOptJSONString(s)
			return true
		case "cwd":
			thread.Cwd = readOptJSONString(s)
			return true
		case "workspace":
			s.skipWS()
			if s.i+4 <= len(s.b) && bytes.HasPrefix(s.b[s.i:], []byte("null")) {
				s.i += 4
				return true
			}
			if s.i >= len(s.b) || s.b[s.i] != '{' {
				s.failed = true
				return true
			}
			var ws ampWorkspace
			if s.scanSubObject(1, func(wk []byte, wsS *jsonFilterScanner) bool {
				if bytes.Equal(wk, []byte("rootPath")) {
					ws.RootPath = readOptJSONString(wsS)
					return true
				}
				return false
			}) {
				thread.Workspace = &ws
			}
			return true
		case "env":
			s.skipWS()
			if s.i+4 <= len(s.b) && bytes.HasPrefix(s.b[s.i:], []byte("null")) {
				s.i += 4
				return true
			}
			if s.i >= len(s.b) || s.b[s.i] != '{' {
				s.failed = true
				return true
			}
			var env ampThreadEnv
			if s.scanSubObject(1, func(ek []byte, es *jsonFilterScanner) bool {
				if bytes.Equal(ek, []byte("initial")) {
					es.skipWS()
					if es.i+4 <= len(es.b) && bytes.HasPrefix(es.b[es.i:], []byte("null")) {
						es.i += 4
						return true
					}
					if es.i >= len(es.b) || es.b[es.i] != '{' {
						es.failed = true
						return true
					}
					var init ampEnvInitial
					if es.scanSubObject(2, func(ik []byte, is *jsonFilterScanner) bool {
						if bytes.Equal(ik, []byte("trees")) {
							is.skipWS()
							if is.i < len(is.b) && is.b[is.i] == '[' {
								init.Trees = make([]ampEnvTree, 0)
								is.scanJSONArray(3, func(ts *jsonFilterScanner) bool {
									ts.skipWS()
									if ts.i+4 <= len(ts.b) && bytes.HasPrefix(ts.b[ts.i:], []byte("null")) {
										ts.i += 4
										init.Trees = append(init.Trees, ampEnvTree{})
										return true
									}
									if ts.i >= len(ts.b) || ts.b[ts.i] != '{' {
										ts.failed = true
										return false
									}
									var tree ampEnvTree
									if ts.scanSubObject(4, func(tk []byte, ks *jsonFilterScanner) bool {
										if bytes.Equal(tk, []byte("uri")) {
											tree.URI = readOptJSONString(ks)
											return true
										}
										return false
									}) {
										init.Trees = append(init.Trees, tree)
									}
									return true
								})
								return true
							}
							if is.i+4 <= len(is.b) && bytes.HasPrefix(is.b[is.i:], []byte("null")) {
								is.i += 4
								return true
							}
							is.failed = true
							return true
						}
						return false
					}) {
						env.Initial = &init
					}
					return true
				}
				return false
			}) {
				thread.Env = &env
			}
			return true
		case "usageLedger":
			s.skipWS()
			if s.i+4 <= len(s.b) && bytes.HasPrefix(s.b[s.i:], []byte("null")) {
				s.i += 4
				return true
			}
			if s.i >= len(s.b) || s.b[s.i] != '{' {
				s.failed = true
				return true
			}
			var ul ampUsageLedger
			if s.scanSubObject(1, func(lk []byte, ls *jsonFilterScanner) bool {
				if bytes.Equal(lk, []byte("events")) {
					ls.skipWS()
					if ls.i < len(ls.b) && ls.b[ls.i] == '[' {
						events := make([]ampLedgerEvent, 0)
						if ls.scanJSONArray(2, func(es *jsonFilterScanner) bool {
							es.skipWS()
							if es.i+4 <= len(es.b) && bytes.HasPrefix(es.b[es.i:], []byte("null")) {
								es.i += 4
								events = append(events, ampLedgerEvent{})
								return true
							}
							if es.i >= len(es.b) || es.b[es.i] != '{' {
								es.failed = true
								return false
							}
							var ev ampLedgerEvent
							if es.scanSubObject(3, func(ek []byte, ks *jsonFilterScanner) bool {
								switch string(ek) {
								case "id":
									ev.ID = readOptJSONString(ks)
									return true
								case "timestamp":
									ev.Timestamp = ks.readAnyScalar()
									return true
								case "model":
									ev.Model = readOptJSONString(ks)
									return true
								case "tokens":
									ks.skipWS()
									if ks.i+4 <= len(ks.b) && bytes.HasPrefix(ks.b[ks.i:], []byte("null")) {
										ks.i += 4
										return true
									}
									if ks.i >= len(ks.b) || ks.b[ks.i] != '{' {
										ks.failed = true
										return true
									}
									var tok ampLedgerTokens
									if ks.scanSubObject(4, func(tk []byte, tks *jsonFilterScanner) bool {
										switch string(tk) {
										case "input":
											tok.Input = tks.readInt64()
											return true
										case "output":
											tok.Output = tks.readInt64()
											return true
										case "total":
											tok.Total = tks.readInt64()
											return true
										}
										return false
									}) {
										ev.Tokens = &tok
									}
									return true
								case "toMessageId":
									if f, isNum := ks.readFloat64(); isNum {
										v := int64(f)
										ev.ToMessageID = &v
									}
									return true
								case "credits":
									if f, isNum := ks.readFloat64(); isNum {
										v := f
										ev.Credits = &v
									}
									return true
								}
								return false
							}) {
								events = append(events, ev)
							}
							return true
						}) {
							ul.Events = &events
						}
						return true
					}
					if ls.i+4 <= len(ls.b) && bytes.HasPrefix(ls.b[ls.i:], []byte("null")) {
						ls.i += 4
						return true
					}
					ls.failed = true
					return true
				}
				return false
			}) {
				thread.UsageLedger = &ul
			}
			return true
		case "messages":
			s.skipWS()
			if s.i < len(s.b) && s.b[s.i] == '[' {
				thread.Messages = make([]ampMessage, 0)
				s.scanJSONArray(1, func(ms *jsonFilterScanner) bool {
					ms.skipWS()
					if ms.i+4 <= len(ms.b) && bytes.HasPrefix(ms.b[ms.i:], []byte("null")) {
						ms.i += 4
						thread.Messages = append(thread.Messages, ampMessage{})
						return true
					}
					if ms.i >= len(ms.b) || ms.b[ms.i] != '{' {
						ms.failed = true
						return false
					}
					var msg ampMessage
					if ms.scanSubObject(2, func(mk []byte, ks *jsonFilterScanner) bool {
						switch string(mk) {
						case "role":
							msg.Role = readOptJSONString(ks)
							return true
						case "messageId":
							msg.MessageID = ks.readAnyScalar()
							return true
						case "timestamp":
							msg.Timestamp = ks.readAnyScalar()
							return true
						case "model":
							msg.Model = readOptJSONString(ks)
							return true
						case "usage":
							ks.skipWS()
							if ks.i+4 <= len(ks.b) && bytes.HasPrefix(ks.b[ks.i:], []byte("null")) {
								ks.i += 4
								return true
							}
							if ks.i >= len(ks.b) || ks.b[ks.i] != '{' {
								ks.failed = true
								return true
							}
							var mu ampMessageUsage
							if ks.scanSubObject(3, func(uk []byte, us *jsonFilterScanner) bool {
								switch string(uk) {
								case "inputTokens":
									mu.InputTokens = us.readInt64()
									return true
								case "outputTokens":
									mu.OutputTokens = us.readInt64()
									return true
								case "cacheCreationInputTokens":
									mu.CacheCreationInputTokens = us.readInt64()
									return true
								case "cacheReadInputTokens":
									mu.CacheReadInputTokens = us.readInt64()
									return true
								case "reasoningTokens":
									mu.ReasoningTokens = us.readInt64()
									return true
								case "totalTokens":
									mu.TotalTokens = us.readInt64()
									return true
								case "model":
									mu.Model = readOptJSONString(us)
									return true
								case "timestamp":
									mu.Timestamp = us.readAnyScalar()
									return true
								case "credits":
									if f, isNum := us.readFloat64(); isNum {
										v := f
										mu.Credits = &v
									}
									return true
								}
								return false
							}) {
								msg.Usage = &mu
							}
							return true
						}
						return false
					}) {
						thread.Messages = append(thread.Messages, msg)
					}
					return true
				})
				return true
			}
			if s.i+4 <= len(s.b) && bytes.HasPrefix(s.b[s.i:], []byte("null")) {
				s.i += 4
				return true
			}
			s.failed = true
			return true
		}
		return false
	})
	return thread, ok
}

func (u *UsageTracker) scanOneAmpThreadLocked(path string, cutoff int64) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return
	}
	size := info.Size()
	mtimeNS := info.ModTime().UnixNano()
	tf := u.state.Files[path]
	if tf == nil && info.ModTime().Unix() < cutoff {
		return
	}
	if tf != nil && tf.Size == size && tf.MtimeNS == mtimeNS {
		return
	}

	raw, release, err := readFilePooled(path, size)
	if err != nil {
		return
	}
	defer release()
	thread, ok := parseAmpThreadFast(raw)
	if !ok {
		if err := json.Unmarshal(raw, &thread); err != nil {
			return
		}
	}

	ctx := ParseCtx{}
	if tf != nil {
		ctx = cloneParseCtx(tf.Ctx)
	}
	sid := strings.TrimSpace(thread.ID)
	if sid == "" {
		sid = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	}
	setNonEmpty(&ctx.Session, sid)
	setNonEmpty(&ctx.Title, strings.TrimSpace(thread.Title))
	setNonEmpty(&ctx.Cwd, ampThreadCwd(&thread))

	var out ParseOut
	parseAmpThread(&thread, info.ModTime().Unix(), &ctx, u.prices, &out)

	if tf == nil {
		tf = &TrackedFile{Kind: "amp"}
		u.state.Files[path] = tf
	}
	tf.Ctx = ctx
	tf.Size = size
	tf.MtimeNS = mtimeNS
	u.dirty = true
	u.bumpStateRevLocked()

	repo := repoLabel(tf.Ctx.Cwd)
	for _, ev := range out.Events {
		ts := ev.TS
		if ts == 0 {
			ts = info.ModTime().Unix()
		}
		if ts >= cutoff {
			u.addBucketLocked(ts, "amp", ev.Model, repo, ev.Usage)
		}
	}
}

func ampThreadCwd(t *ampThread) string {
	if s := strings.TrimSpace(t.Cwd); s != "" {
		return s
	}
	if t.Workspace != nil && strings.TrimSpace(t.Workspace.RootPath) != "" {
		return strings.TrimSpace(t.Workspace.RootPath)
	}
	if t.Env != nil && t.Env.Initial != nil {
		for _, tr := range t.Env.Initial.Trees {
			u := strings.TrimSpace(tr.URI)
			if u == "" {
				continue
			}
			if strings.HasPrefix(u, "file://") {
				if parsed, err := url.Parse(u); err == nil && parsed.Path != "" {
					return parsed.Path
				}
				return strings.TrimPrefix(u, "file://")
			}
			return u
		}
	}
	return ""
}

func ampNumericMessageID(v any) (int64, bool) {
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, false
		}
		return int64(x), true
	case int64:
		return x, true
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		if err == nil {
			return n, true
		}
	}
	return 0, false
}

func ampMessageIDString(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case float64:
		if !math.IsNaN(x) && !math.IsInf(x, 0) {
			return strconv.FormatInt(int64(x), 10)
		}
	}
	return ""
}

// parseAmpThread extracts new usage events from an Amp thread JSON document.
// When usageLedger.events is present (older format), ledger events are parsed
// exclusively and cache tokens are joined from assistant messages by
// toMessageId so calls are never double-counted. When usageLedger.events is
// absent (newer format), usage blocks on assistant messages are parsed instead.
func parseAmpThread(thread *ampThread, fallbackTS int64, ctx *ParseCtx, prices *PriceTable, out *ParseOut) {
	if thread.UsageLedger != nil && thread.UsageLedger.Events != nil {
		events := *thread.UsageLedger.Events
		cacheByMsg := map[int64][2]int64{} // msgID -> [cacheWrite, cacheRead]
		for _, msg := range thread.Messages {
			if !strings.EqualFold(strings.TrimSpace(msg.Role), "assistant") || msg.Usage == nil {
				continue
			}
			if id, ok := ampNumericMessageID(msg.MessageID); ok {
				cacheByMsg[id] = [2]int64{
					clampExtraTok(msg.Usage.CacheCreationInputTokens),
					clampExtraTok(msg.Usage.CacheReadInputTokens),
				}
			}
		}

		start := int(ctx.Seq)
		if start < 0 {
			start = 0
		}
		if len(events) < start {
			ctx.Seq = int64(len(events))
			return
		}
		for i := start; i < len(events); i++ {
			ctx.Seq = int64(i + 1)
			ev := events[i]
			if ev.Tokens == nil {
				continue
			}
			if eid := strings.TrimSpace(ev.ID); eid != "" {
				if contains(ctx.LastIDs, eid) {
					continue
				}
				ctx.LastIDs = append(ctx.LastIDs, eid)
				if len(ctx.LastIDs) > 32 {
					ctx.LastIDs = ctx.LastIDs[len(ctx.LastIDs)-32:]
				}
			}

			var cacheW, cacheR int64
			if ev.ToMessageID != nil {
				if pair, ok := cacheByMsg[*ev.ToMessageID]; ok {
					cacheW, cacheR = pair[0], pair[1]
				}
			}
			us := buildAmpTokenUsage(ev.Tokens.Input, ev.Tokens.Output, cacheR, cacheW, 0, ev.Tokens.Total, ev.Credits, strings.TrimSpace(ev.Model), prices)
			ts := parseUsageTime(ev.Timestamp)
			if ts == 0 {
				ts = fallbackTS
			}
			emitUsage(ctx, out, ts, strings.TrimSpace(ev.Model), us)
		}
		return
	}

	// Message-level usage format (no usageLedger.events).
	start := int(ctx.Seq)
	if start < 0 {
		start = 0
	}
	if len(thread.Messages) < start {
		ctx.Seq = int64(len(thread.Messages))
		return
	}
	for i := start; i < len(thread.Messages); i++ {
		ctx.Seq = int64(i + 1)
		msg := thread.Messages[i]
		if !strings.EqualFold(strings.TrimSpace(msg.Role), "assistant") || msg.Usage == nil {
			continue
		}
		if mid := ampMessageIDString(msg.MessageID); mid != "" {
			if contains(ctx.LastIDs, mid) {
				continue
			}
			ctx.LastIDs = append(ctx.LastIDs, mid)
			if len(ctx.LastIDs) > 32 {
				ctx.LastIDs = ctx.LastIDs[len(ctx.LastIDs)-32:]
			}
		}
		model := firstNonEmpty(strings.TrimSpace(msg.Usage.Model), strings.TrimSpace(msg.Model))
		us := buildAmpTokenUsage(
			msg.Usage.InputTokens,
			msg.Usage.OutputTokens,
			msg.Usage.CacheReadInputTokens,
			msg.Usage.CacheCreationInputTokens,
			msg.Usage.ReasoningTokens,
			msg.Usage.TotalTokens,
			msg.Usage.Credits,
			model,
			prices,
		)
		ts := parseUsageTime(msg.Usage.Timestamp)
		if ts == 0 {
			ts = parseUsageTime(msg.Timestamp)
		}
		if ts == 0 {
			ts = fallbackTS
		}
		emitUsage(ctx, out, ts, model, us)
	}
}

func buildAmpTokenUsage(inTok, outTok, cacheR, cacheW, reason, totalTok int64, credits *float64, model string, prices *PriceTable) TokenUsage {
	us := TokenUsage{
		Input:      clampExtraTok(inTok),
		Output:     clampExtraTok(outTok),
		CacheRead:  clampExtraTok(cacheR),
		CacheWrite: clampExtraTok(cacheW),
		Reasoning:  clampExtraTok(reason),
	}
	// If Amp recorded only an aggregate totalTokens without an input/output
	// breakdown, preserve the reported total rather than dropping the event.
	if us.Total() == 0 && totalTok > 0 {
		us.Input = clampExtraTok(totalTok)
	}
	// Amp credits are denominated 1:1 in USD ($1.00 per credit). When credits
	// are absent or 0 (e.g., BYOK / free tier), fall back to list-price
	// estimation from prices.toml.
	if credits != nil && *credits > 0 {
		us.Cost = optCost(*credits, true)
	}
	if us.Cost == nil {
		prices.setEstimate(&us, model, PriceExtra{})
	}
	return us
}

// ---------------------------------------------------------------- Hermes Agent (SQLite via sqlite3 CLI)

const hermesProbeSQL = "PRAGMA schema_version; SELECT m.name, p.name FROM sqlite_master m JOIN pragma_table_info(m.name) p " +
	"WHERE m.type = 'table' AND m.name IN ('sessions','session_model_usage');"

type hermesSchema struct {
	schemaVersion    int64
	hasSchemaVer     bool
	hasCacheRead     bool
	hasCacheWrite    bool
	hasReasoning     bool
	hasCwd           bool
	hasGitRepoRoot   bool
	hasGitBranch     bool
	hasTitle         bool
	hasParentSession bool
	hasEndedAt       bool
	hasLastActivity  bool
	hasAPICallCount  bool
	hasMessageCount  bool
	hasActualCost    bool
	hasEstimatedCost bool
	hasCostStatus    bool
	hasModelUsage    bool
	muHasCacheRead   bool
	muHasCacheWrite  bool
	muHasReasoning   bool
	muHasAPICalls    bool
	muHasActual      bool
	muHasEstimated   bool
	muHasCostStatus  bool
	muHasFirstSeen   bool
	muHasLastSeen    bool
}

type hermesUsageRow struct {
	SessionID     string
	Model         string
	Cwd           string
	Branch        string
	Title         string
	ParentSession string
	StartedTS     int64
	ActivityTS    int64
	Calls         int64
	Input         int64
	Output        int64
	CacheRead     int64
	CacheWrite    int64
	Reasoning     int64
	ActualCost    *float64
	EstimatedCost *float64
	CostStatus    string
}

func (u *UsageTracker) hermesStateDBs() []string {
	var roots []string
	if v := strings.TrimSpace(os.Getenv("HERMES_HOME")); v != "" {
		for _, part := range filepath.SplitList(v) {
			if p := strings.TrimSpace(part); p != "" {
				roots = append(roots, expandUser(p))
			}
		}
	} else {
		roots = append(roots, filepath.Join(u.opts.HomeDir, ".hermes"))
	}

	seen := map[string]bool{}
	var dbs []string
	addIfFile := func(p string) {
		clean := filepath.Clean(p)
		if seen[clean] {
			return
		}
		if info, err := os.Stat(clean); err == nil && !info.IsDir() {
			seen[clean] = true
			dbs = append(dbs, clean)
		}
	}
	for _, root := range roots {
		addIfFile(filepath.Join(root, "state.db"))
		matches, _ := filepath.Glob(filepath.Join(root, "profiles", "*", "state.db"))
		sort.Strings(matches)
		for _, m := range matches {
			addIfFile(m)
		}
	}
	sort.Strings(dbs)
	return dbs
}

func parseHermesSchemaVersion(rows [][]string) (int64, bool) {
	for _, r := range rows {
		if len(r) == 1 {
			if v, err := strconv.ParseInt(strings.TrimSpace(r[0]), 10, 64); err == nil && v >= 0 {
				return v, true
			}
		}
	}
	return 0, false
}

func probeHermesSchema(rows [][]string) *hermesSchema {
	has := func(table, col string) bool {
		for _, r := range rows {
			if len(r) == 2 && r[0] == table && r[1] == col {
				return true
			}
		}
		return false
	}
	if !has("sessions", "id") || !has("sessions", "started_at") ||
		!has("sessions", "model") || !has("sessions", "input_tokens") ||
		!has("sessions", "output_tokens") {
		return nil
	}
	schemaVer, hasSchemaVer := parseHermesSchemaVersion(rows)
	s := &hermesSchema{
		schemaVersion:    schemaVer,
		hasSchemaVer:     hasSchemaVer,
		hasCacheRead:     has("sessions", "cache_read_tokens"),
		hasCacheWrite:    has("sessions", "cache_write_tokens"),
		hasReasoning:     has("sessions", "reasoning_tokens"),
		hasCwd:           has("sessions", "cwd"),
		hasGitRepoRoot:   has("sessions", "git_repo_root"),
		hasGitBranch:     has("sessions", "git_branch"),
		hasTitle:         has("sessions", "title"),
		hasParentSession: has("sessions", "parent_session_id"),
		hasEndedAt:       has("sessions", "ended_at"),
		hasLastActivity:  has("sessions", "last_activity_at"),
		hasAPICallCount:  has("sessions", "api_call_count"),
		hasMessageCount:  has("sessions", "message_count"),
		hasActualCost:    has("sessions", "actual_cost_usd"),
		hasEstimatedCost: has("sessions", "estimated_cost_usd"),
		hasCostStatus:    has("sessions", "cost_status"),
	}
	if has("session_model_usage", "session_id") && has("session_model_usage", "model") &&
		has("session_model_usage", "input_tokens") && has("session_model_usage", "output_tokens") {
		s.hasModelUsage = true
		s.muHasCacheRead = has("session_model_usage", "cache_read_tokens")
		s.muHasCacheWrite = has("session_model_usage", "cache_write_tokens")
		s.muHasReasoning = has("session_model_usage", "reasoning_tokens")
		s.muHasAPICalls = has("session_model_usage", "api_call_count")
		s.muHasActual = has("session_model_usage", "actual_cost_usd")
		s.muHasEstimated = has("session_model_usage", "estimated_cost_usd")
		s.muHasCostStatus = has("session_model_usage", "cost_status")
		s.muHasFirstSeen = has("session_model_usage", "first_seen")
		s.muHasLastSeen = has("session_model_usage", "last_seen")
	}
	return s
}

func hermesCleanExpr(expr string) string {
	return fmt.Sprintf("replace(replace(COALESCE(%s,''),char(30),' '),char(31),' ')", expr)
}

func hermesEpochExpr(col string) string {
	return fmt.Sprintf("CASE WHEN %s IS NULL THEN NULL WHEN typeof(%s) IN ('integer','real') THEN %s ELSE CAST(strftime('%%s', %s) AS REAL) END", col, col, col, col)
}

func buildHermesQuerySQL(s *hermesSchema, cutoff int64) string {
	cwdExpr := "''"
	switch {
	case s.hasCwd && s.hasGitRepoRoot:
		cwdExpr = hermesCleanExpr("COALESCE(NULLIF(s.cwd,''), s.git_repo_root)")
	case s.hasCwd:
		cwdExpr = hermesCleanExpr("s.cwd")
	case s.hasGitRepoRoot:
		cwdExpr = hermesCleanExpr("s.git_repo_root")
	}
	branchExpr := "''"
	if s.hasGitBranch {
		branchExpr = hermesCleanExpr("s.git_branch")
	}
	titleExpr := "''"
	if s.hasTitle {
		titleExpr = hermesCleanExpr("s.title")
	}
	parentExpr := "''"
	if s.hasParentSession {
		parentExpr = hermesCleanExpr("s.parent_session_id")
	}
	startedExpr := hermesEpochExpr("s.started_at")
	var actParts []string
	if s.hasLastActivity {
		actParts = append(actParts, hermesEpochExpr("s.last_activity_at"))
	}
	if s.hasEndedAt {
		actParts = append(actParts, hermesEpochExpr("s.ended_at"))
	}
	actParts = append(actParts, startedExpr)
	sesActivityExpr := startedExpr
	if len(actParts) > 1 {
		sesActivityExpr = fmt.Sprintf("COALESCE(%s)", strings.Join(actParts, ", "))
	}

	colOrZero := func(ok bool, expr string) string {
		if ok {
			return fmt.Sprintf("COALESCE(%s, 0)", expr)
		}
		return "0"
	}
	colOrNull := func(ok bool, expr string) string {
		if ok {
			return expr
		}
		return "NULL"
	}

	sesCallsExpr := "0"
	switch {
	case s.hasAPICallCount && s.hasMessageCount:
		sesCallsExpr = "CASE WHEN COALESCE(s.api_call_count,0) > 0 THEN s.api_call_count ELSE COALESCE(s.message_count,0) END"
	case s.hasAPICallCount:
		sesCallsExpr = "COALESCE(s.api_call_count,0)"
	case s.hasMessageCount:
		sesCallsExpr = "COALESCE(s.message_count,0)"
	}
	sesStatusExpr := "''"
	if s.hasCostStatus {
		sesStatusExpr = hermesCleanExpr("s.cost_status")
	}

	// Build index-friendly timestamp filter for sessions: in SQLite type order
	// (NULL < INTEGER/REAL < TEXT), `col >= cutoff` uses B-tree indexes on
	// numeric timestamps while also passing TEXT ISO timestamps to the exact
	// hermesEpochExpr check. Using UNION ALL + SELECT DISTINCT (rather than
	// UNION) prevents SQLite from choosing a full PRIMARY KEY scan for MERGE.
	var activeSesSQL string
	if s.hasLastActivity {
		activeSesSQL = fmt.Sprintf(
			"SELECT id FROM sessions s WHERE s.last_activity_at >= %d AND %s >= %d "+
				"UNION ALL "+
				"SELECT id FROM sessions s WHERE s.last_activity_at IS NULL AND %s >= %d",
			cutoff, sesActivityExpr, cutoff,
			sesActivityExpr, cutoff,
		)
	} else {
		activeSesSQL = fmt.Sprintf("SELECT id FROM sessions s WHERE %s >= %d", sesActivityExpr, cutoff)
	}

	if !s.hasModelUsage {
		sesWhere := fmt.Sprintf("TRIM(COALESCE(s.model,'')) != '' AND %s >= %d", sesActivityExpr, cutoff)
		if s.hasLastActivity {
			sesWhere = fmt.Sprintf("TRIM(COALESCE(s.model,'')) != '' AND (s.last_activity_at >= %d OR s.last_activity_at IS NULL) AND %s >= %d", cutoff, sesActivityExpr, cutoff)
		} else if !s.hasEndedAt {
			sesWhere = fmt.Sprintf("TRIM(COALESCE(s.model,'')) != '' AND s.started_at >= %d AND %s >= %d", cutoff, sesActivityExpr, cutoff)
		}
		sessionsSelect := fmt.Sprintf(
			"SELECT 'H', %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s FROM sessions s WHERE %s",
			hermesCleanExpr("s.id"),
			hermesCleanExpr("s.model"),
			cwdExpr,
			branchExpr,
			titleExpr,
			parentExpr,
			startedExpr,
			sesActivityExpr,
			sesCallsExpr,
			colOrZero(true, "s.input_tokens"),
			colOrZero(true, "s.output_tokens"),
			colOrZero(s.hasCacheRead, "s.cache_read_tokens"),
			colOrZero(s.hasCacheWrite, "s.cache_write_tokens"),
			colOrZero(s.hasReasoning, "s.reasoning_tokens"),
			colOrNull(s.hasActualCost, "s.actual_cost_usd"),
			colOrNull(s.hasEstimatedCost, "s.estimated_cost_usd"),
			sesStatusExpr,
			sesWhere,
		)
		return sessionsSelect + " ORDER BY 9, 2, 3;"
	}

	sessionsSelect := fmt.Sprintf(
		"SELECT 'H', %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s "+
			"FROM active_s a CROSS JOIN sessions s ON s.id = a.id "+
			"LEFT JOIN (SELECT DISTINCT u.session_id FROM active_s a2 CROSS JOIN session_model_usage u ON u.session_id = a2.id) u ON u.session_id = s.id "+
			"WHERE TRIM(COALESCE(s.model,'')) != '' AND u.session_id IS NULL",
		hermesCleanExpr("s.id"),
		hermesCleanExpr("s.model"),
		cwdExpr,
		branchExpr,
		titleExpr,
		parentExpr,
		startedExpr,
		sesActivityExpr,
		sesCallsExpr,
		colOrZero(true, "s.input_tokens"),
		colOrZero(true, "s.output_tokens"),
		colOrZero(s.hasCacheRead, "s.cache_read_tokens"),
		colOrZero(s.hasCacheWrite, "s.cache_write_tokens"),
		colOrZero(s.hasReasoning, "s.reasoning_tokens"),
		colOrNull(s.hasActualCost, "s.actual_cost_usd"),
		colOrNull(s.hasEstimatedCost, "s.estimated_cost_usd"),
		sesStatusExpr,
	)

	muStartExpr := startedExpr
	if s.muHasFirstSeen {
		muStartExpr = fmt.Sprintf("COALESCE(MIN(%s), %s)", hermesEpochExpr("u.first_seen"), startedExpr)
	}
	muActExpr := sesActivityExpr
	if s.muHasLastSeen {
		muActExpr = fmt.Sprintf("COALESCE(MAX(%s), %s)", hermesEpochExpr("u.last_seen"), sesActivityExpr)
	}
	muCallsExpr := "0"
	if s.muHasAPICalls {
		muCallsExpr = "SUM(COALESCE(u.api_call_count, 0))"
	}
	muCacheR := "0"
	if s.muHasCacheRead {
		muCacheR = "SUM(COALESCE(u.cache_read_tokens, 0))"
	}
	muCacheW := "0"
	if s.muHasCacheWrite {
		muCacheW = "SUM(COALESCE(u.cache_write_tokens, 0))"
	}
	muReason := "0"
	if s.muHasReasoning {
		muReason = "SUM(COALESCE(u.reasoning_tokens, 0))"
	}
	var rowCostWhens []string
	if s.muHasActual {
		if s.muHasCostStatus {
			rowCostWhens = append(rowCostWhens,
				"WHEN u.cost_status IN ('actual','included') THEN COALESCE(u.actual_cost_usd, 0)",
				"WHEN u.actual_cost_usd > 0 THEN u.actual_cost_usd",
			)
		} else {
			rowCostWhens = append(rowCostWhens,
				"WHEN u.actual_cost_usd > 0 THEN u.actual_cost_usd",
			)
		}
	}
	if s.muHasEstimated {
		if s.muHasCostStatus {
			rowCostWhens = append(rowCostWhens,
				"WHEN u.cost_status = 'estimated' THEN COALESCE(u.estimated_cost_usd, 0)",
				"WHEN u.estimated_cost_usd > 0 THEN u.estimated_cost_usd",
			)
		} else {
			rowCostWhens = append(rowCostWhens,
				"WHEN u.estimated_cost_usd > 0 THEN u.estimated_cost_usd",
			)
		}
	}
	muActual := "NULL"
	muEst := "NULL"
	if len(rowCostWhens) > 0 {
		resolvedCostExpr := "CASE " + strings.Join(rowCostWhens, " ") + " ELSE NULL END"
		if s.muHasActual {
			hasActualCond := "u.actual_cost_usd > 0"
			if s.muHasCostStatus {
				hasActualCond = "u.cost_status IN ('actual','included') OR u.actual_cost_usd > 0"
			}
			muActual = fmt.Sprintf("CASE WHEN MAX(CASE WHEN %s THEN 1 ELSE 0 END) = 1 THEN SUM(%s) ELSE NULL END", hasActualCond, resolvedCostExpr)
			if s.muHasEstimated {
				muEst = fmt.Sprintf("CASE WHEN MAX(CASE WHEN %s THEN 1 ELSE 0 END) = 0 THEN SUM(%s) ELSE NULL END", hasActualCond, resolvedCostExpr)
			}
		} else if s.muHasEstimated {
			muEst = fmt.Sprintf("SUM(%s)", resolvedCostExpr)
		}
	}
	muStatus := "''"
	if s.muHasCostStatus {
		muStatus = "CASE WHEN MAX(CASE WHEN u.cost_status = 'actual' THEN 3 WHEN u.cost_status = 'included' THEN 2 WHEN u.cost_status = 'estimated' THEN 1 ELSE 0 END) = 3 THEN 'actual' " +
			"WHEN MAX(CASE WHEN u.cost_status = 'actual' THEN 3 WHEN u.cost_status = 'included' THEN 2 WHEN u.cost_status = 'estimated' THEN 1 ELSE 0 END) = 2 THEN 'included' " +
			"WHEN MAX(CASE WHEN u.cost_status = 'actual' THEN 3 WHEN u.cost_status = 'included' THEN 2 WHEN u.cost_status = 'estimated' THEN 1 ELSE 0 END) = 1 THEN 'estimated' ELSE '' END"
	}

	activeMUSQL := "SELECT id FROM active_s"
	if s.muHasLastSeen {
		activeMUSQL = fmt.Sprintf(
			"SELECT DISTINCT id FROM (SELECT id FROM active_s UNION ALL SELECT session_id AS id FROM session_model_usage WHERE last_seen >= %d AND %s >= %d)",
			cutoff, hermesEpochExpr("last_seen"), cutoff,
		)
	}

	muSelect := fmt.Sprintf(
		"SELECT 'H', %s, %s, %s, %s, %s, %s, %s, %s, %s, SUM(COALESCE(u.input_tokens, 0)), SUM(COALESCE(u.output_tokens, 0)), %s, %s, %s, %s, %s, %s "+
			"FROM active_mu_s am CROSS JOIN session_model_usage u ON u.session_id = am.id JOIN sessions s ON s.id = am.id "+
			"WHERE TRIM(COALESCE(u.model,'')) != '' "+
			"GROUP BY u.session_id, u.model "+
			"HAVING %s >= %d",
		hermesCleanExpr("u.session_id"),
		hermesCleanExpr("u.model"),
		cwdExpr,
		branchExpr,
		titleExpr,
		parentExpr,
		muStartExpr,
		muActExpr,
		muCallsExpr,
		muCacheR,
		muCacheW,
		muReason,
		muActual,
		muEst,
		muStatus,
		muActExpr,
		cutoff,
	)

	return fmt.Sprintf(
		"WITH active_s AS (%s), active_mu_s AS (%s) %s UNION ALL %s ORDER BY 9, 2, 3;",
		activeSesSQL,
		activeMUSQL,
		muSelect,
		sessionsSelect,
	)
}

func parseHermesTS(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f > 0 {
		if f > 1e12 {
			return int64(f / 1000)
		}
		return int64(f)
	}
	if ts := parseUsageTime(s); ts > 0 {
		return ts
	}
	if t, err := time.Parse("2006-01-02 15:04:05", s); err == nil {
		return t.Unix()
	}
	return 0
}

func parseHermesRows(rows [][]string) []hermesUsageRow {
	parseTok := func(s string) int64 {
		s = strings.TrimSpace(s)
		if s == "" {
			return 0
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return clampExtraTok(n)
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f > 0 {
			return clampExtraTok(int64(f))
		}
		return 0
	}
	parseOptFloat := func(s string) *float64 {
		s = strings.TrimSpace(s)
		if s == "" {
			return nil
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > 1e12 {
			return nil
		}
		return &f
	}

	var out []hermesUsageRow
	for _, r := range rows {
		if len(r) != 18 || r[0] != "H" {
			continue
		}
		sid := strings.TrimSpace(r[1])
		model := strings.TrimSpace(r[2])
		if sid == "" || model == "" {
			continue
		}
		out = append(out, hermesUsageRow{
			SessionID:     sid,
			Model:         model,
			Cwd:           strings.TrimSpace(r[3]),
			Branch:        strings.TrimSpace(r[4]),
			Title:         strings.TrimSpace(r[5]),
			ParentSession: strings.TrimSpace(r[6]),
			StartedTS:     parseHermesTS(r[7]),
			ActivityTS:    parseHermesTS(r[8]),
			Calls:         parseTok(r[9]),
			Input:         parseTok(r[10]),
			Output:        parseTok(r[11]),
			CacheRead:     parseTok(r[12]),
			CacheWrite:    parseTok(r[13]),
			Reasoning:     parseTok(r[14]),
			ActualCost:    parseOptFloat(r[15]),
			EstimatedCost: parseOptFloat(r[16]),
			CostStatus:    strings.TrimSpace(r[17]),
		})
	}
	return out
}

// scanHermesLocked incrementally scans Hermes Agent SQLite state.db files
// (read-only via sqlite3RunFn) and diffs cumulative per-(session, model)
// counters so live growing sessions emit only token and cost deltas.
func (u *UsageTracker) scanHermesLocked(cutoff int64) {
	u.ensureLoaded()
	for _, dbPath := range u.hermesStateDBs() {
		u.scanOneHermesDBLocked(dbPath, cutoff)
	}
}

func (u *UsageTracker) scanOneHermesDBLocked(dbPath string, cutoff int64) {
	info, err := os.Stat(dbPath)
	if err != nil || info.IsDir() {
		return
	}
	var walSize, walMtime int64
	if wi, err := os.Stat(dbPath + "-wal"); err == nil {
		walSize, walMtime = wi.Size(), wi.ModTime().UnixNano()
	}

	// Store DB/WAL stat fingerprint under a distinct "hermes:" namespace in
	// u.state.OpenCode so liveSessionsLocked (which walks u.state.Files) never
	// mistakes a database stat entry for an active session.
	ocKey := "hermes:" + dbPath
	st := u.state.OpenCode[ocKey]
	if st != nil && st.DBSize == info.Size() && st.DBMtime == info.ModTime().UnixNano() &&
		st.WALSize == walSize && st.WALMtime == walMtime {
		return
	}

	if u.hermesSchemas == nil {
		u.hermesSchemas = map[string]*hermesSchema{}
	}
	schema := u.hermesSchemas[dbPath]
	cachedSchema := schema != nil
	if schema == nil {
		probeRaw, err := sqlite3RunFn(dbPath, hermesProbeSQL)
		if err != nil {
			return
		}
		schema = probeHermesSchema(splitSQLiteASCII(probeRaw))
		if schema == nil {
			return
		}
		u.hermesSchemas[dbPath] = schema
	}

	canUseIncrementalCutoff := schema.hasLastActivity && (!schema.hasModelUsage || schema.muHasLastSeen)
	queryCutoff := cutoff
	if canUseIncrementalCutoff && st != nil && st.CursorMS > 0 &&
		(!schema.hasSchemaVer || st.SchemaVersion == schema.schemaVersion) {
		if lb := st.CursorMS/1000 - hermesLookbackSec; lb > queryCutoff {
			queryCutoff = lb
		}
	}

	querySQL := "PRAGMA schema_version; " + buildHermesQuerySQL(schema, queryCutoff)
	rowsRaw, err := sqlite3RunFn(dbPath, querySQL)
	var splitRows [][]string
	schemaVerMismatch := false
	if err == nil {
		splitRows = splitSQLiteASCII(rowsRaw)
		if gotVer, hasGotVer := parseHermesSchemaVersion(splitRows); hasGotVer && schema.hasSchemaVer && gotVer != schema.schemaVersion {
			schemaVerMismatch = true
		}
	}
	if err != nil || schemaVerMismatch {
		if !cachedSchema && !schemaVerMismatch {
			return
		}
		// Schema changed (additive migration, dropped column, or schema_version bump):
		// invalidate cached schema, re-probe, and rescan from the retention cutoff so
		// newly added tables/columns (e.g. session_model_usage, cache/cost cols) backfill.
		u.hermesSchemas[dbPath] = nil
		probeRaw, perr := sqlite3RunFn(dbPath, hermesProbeSQL)
		if perr != nil {
			return
		}
		schema = probeHermesSchema(splitSQLiteASCII(probeRaw))
		if schema == nil {
			return
		}
		u.hermesSchemas[dbPath] = schema
		queryCutoff = cutoff
		rowsRaw, err = sqlite3RunFn(dbPath, "PRAGMA schema_version; "+buildHermesQuerySQL(schema, queryCutoff))
		if err != nil {
			return
		}
		splitRows = splitSQLiteASCII(rowsRaw)
	}
	rows := parseHermesRows(splitRows)

	var maxActivityTS int64
	for _, r := range rows {
		if r.ActivityTS > maxActivityTS {
			maxActivityTS = r.ActivityTS
		}
		if r.StartedTS > maxActivityTS {
			maxActivityTS = r.StartedTS
		}
		// Hermes stores fresh (non-cached) input_tokens and output_tokens
		// inclusive of reasoning_tokens (per NousResearch/hermes-agent
		// agent/usage_pricing.py CanonicalUsage).
		recCost, hasRecCost := hermesRecordedCost(r)
		if r.Input == 0 && r.Output == 0 && r.CacheRead == 0 && r.CacheWrite == 0 && (!hasRecCost || recCost == 0) {
			continue
		}

		fileKey := "hermes:" + dbPath + "#" + r.SessionID + "|" + r.Model
		tf := u.state.Files[fileKey]
		if tf == nil {
			tf = &TrackedFile{Kind: "hermes"}
			u.state.Files[fileKey] = tf
			u.bumpStateRevLocked()
		}
		setNonEmpty(&tf.Ctx.Session, r.SessionID)
		setNonEmpty(&tf.Ctx.Model, r.Model)
		setNonEmpty(&tf.Ctx.Cwd, r.Cwd)
		setNonEmpty(&tf.Ctx.Branch, r.Branch)
		setNonEmpty(&tf.Ctx.Title, r.Title)
		if r.ParentSession != "" {
			tf.Ctx.Sub = true
			setNonEmpty(&tf.Ctx.ParentSession, r.ParentSession)
		}
		updateSpan(&tf.Ctx, r.StartedTS)
		updateSpan(&tf.Ctx, r.ActivityTS)

		prev := tf.Ctx.Sum
		delta := TokenUsage{
			Input:      max(0, r.Input-prev.Input),
			Output:     max(0, r.Output-prev.Output),
			CacheRead:  max(0, r.CacheRead-prev.CacheRead),
			CacheWrite: max(0, r.CacheWrite-prev.CacheWrite),
			Reasoning:  max(0, r.Reasoning-prev.Reasoning),
		}
		dCalls := max(0, r.Calls-tf.Ctx.Seq)
		if dCalls > 0 {
			delta.Turns = dCalls
		} else if delta.Total() > 0 {
			delta.Turns = 1
		}

		if hasRecCost {
			prevCost := 0.0
			if prev.Cost != nil {
				prevCost = *prev.Cost
			}
			dCost := max(0.0, recCost-prevCost)
			if dCost > 0 || delta.Total() > 0 || prev.Cost == nil {
				delta.Cost = optCost(dCost, true)
			}
		} else if delta.Total() > 0 {
			u.prices.setEstimate(&delta, r.Model, PriceExtra{})
		}

		ts := r.ActivityTS
		if ts <= 0 {
			ts = r.StartedTS
		}
		if delta.Total() > 0 || (delta.Cost != nil && *delta.Cost > 0) {
			if ts >= cutoff {
				u.addBucketLocked(ts, "hermes", r.Model, repoLabel(tf.Ctx.Cwd), delta)
			}
			tf.Ctx.Sum.Add(delta)
			u.dirty = true
			u.bumpStateRevLocked()
		} else if hasRecCost && tf.Ctx.Sum.Cost == nil {
			// Record $0.00 included/actual cost on initial observation without
			// emitting a zero-token bucket.
			tf.Ctx.Sum.Cost = optCost(recCost, true)
			u.dirty = true
			u.bumpStateRevLocked()
		}
		if r.Calls > tf.Ctx.Seq {
			tf.Ctx.Seq = r.Calls
			u.dirty = true
			u.bumpStateRevLocked()
		}
	}

	if st == nil {
		st = &OpenCodeState{}
		u.state.OpenCode[ocKey] = st
	}
	if schema.hasSchemaVer {
		st.SchemaVersion = schema.schemaVersion
	}
	if maxActivityTS*1000 > st.CursorMS {
		st.CursorMS = maxActivityTS * 1000
	}
	st.DBSize = info.Size()
	st.DBMtime = info.ModTime().UnixNano()
	st.WALSize = walSize
	st.WALMtime = walMtime
	u.dirty = true
}

func hermesRecordedCost(r hermesUsageRow) (float64, bool) {
	if r.ActualCost != nil && (*r.ActualCost > 0 || r.CostStatus == "actual" || r.CostStatus == "included") {
		return *r.ActualCost, true
	}
	if r.EstimatedCost != nil && (*r.EstimatedCost > 0 || r.CostStatus == "estimated") {
		return *r.EstimatedCost, true
	}
	return 0, false
}
