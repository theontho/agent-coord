package meter

// Cursor IDE and cursor-agent CLI local usage & quota tracking.
//
// Supported local history sources (all read-only, strictly incremental, never
// fabricating token counts when local records omit them):
//   1. Cursor IDE SQLite state database (`state.vscdb`, kind="cursor"):
//      - macOS:   ~/Library/Application Support/Cursor/User/globalStorage/state.vscdb
//      - Linux:   $XDG_CONFIG_HOME/Cursor/User/globalStorage/state.vscdb
//                 (default ~/.config/Cursor/User/globalStorage/state.vscdb)
//      - Windows: %APPDATA%\Cursor\User\globalStorage\state.vscdb
//      Reads `cursorDiskKV` (`bubbleId:<composerId>:<bubbleId>` tokenCount /
//      tokenUsage / usage fields, plus `composerData:<composerId>` usageData
//      fallback when bubble-level usage is absent) and `composerHeaders` +
//      sibling `workspaceStorage/*/workspace.json` for repo attribution.
//   2. Local Cursor dashboard / Tokscale cache (kind="cursor"):
//      - ~/.config/tokscale/cursor-cache/usage.json (authoritative when present)
//      - ~/.config/tokscale/cursor-cache/usage*.csv (Cursor dashboard CSV exports)
//   3. Cursor Agent CLI (`cursor-agent`, kind="cursor-agent"):
//      - ~/.cursor/projects/*/agent-transcripts/*.jsonl and */*.jsonl
//      - ~/.cursor/chats/*/*/store.db (read-only SQLite blobs when JSON usage exists)
//
// Optional quota probe (`fetchCursorQuota`):
//   - Reads local plaintext JWT from ~/.config/cursor/auth.json (cursor-agent
//     login) or state.vscdb ItemTable `cursorAuth/accessToken` (never prompting
//     OS keychain for `cursor-safe-storage:` entries, never reading browser
//     cookies, and never printing/logging/caching tokens).
//   - Calls GET https://cursor.com/api/usage-summary via `quotaCursorAPI` when a
//     valid plaintext JWT is present; otherwise falls back to non-secret local
//     account metadata (`cursorAuth/cachedEmail`, `cursorAuth/stripeMembershipType`,
//     `molten/account-plan.json`).

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

// Test hook matching quotaClaudeAPI / quotaCodexOAuthAPI conventions.
var quotaCursorAPI = fetchCursorUsageSummary

// ---------------------------------------------------------------- discovery

func cursorStateDBPaths(home string) []string {
	if home == "" {
		home = homeDir()
	}
	useHostEnv := filepath.Clean(home) == filepath.Clean(homeDir())
	var cands []string
	// macOS
	cands = append(cands, filepath.Join(home, "Library", "Application Support", "Cursor", "User", "globalStorage", "state.vscdb"))
	// Linux / XDG
	if useHostEnv {
		if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
			cands = append(cands, filepath.Join(expandUser(xdg), "Cursor", "User", "globalStorage", "state.vscdb"))
		}
	}
	cands = append(cands, filepath.Join(home, ".config", "Cursor", "User", "globalStorage", "state.vscdb"))
	// Windows
	if useHostEnv {
		if appData := strings.TrimSpace(os.Getenv("APPDATA")); appData != "" {
			cands = append(cands, filepath.Join(appData, "Cursor", "User", "globalStorage", "state.vscdb"))
		}
	}
	cands = append(cands, filepath.Join(home, "AppData", "Roaming", "Cursor", "User", "globalStorage", "state.vscdb"))

	seen := map[string]bool{}
	var out []string
	for _, p := range cands {
		clean := filepath.Clean(p)
		if seen[clean] {
			continue
		}
		seen[clean] = true
		if info, err := os.Stat(clean); err == nil && !info.IsDir() {
			out = append(out, clean)
		}
	}
	sort.Strings(out)
	return out
}

func cursorTokscaleCacheDir(home string) string {
	if home == "" {
		home = homeDir()
	}
	if filepath.Clean(home) == filepath.Clean(homeDir()) {
		if dir := strings.TrimSpace(os.Getenv("TOKSCALE_CONFIG_DIR")); dir != "" {
			return filepath.Join(expandUser(dir), "cursor-cache")
		}
	}
	return filepath.Join(home, ".config", "tokscale", "cursor-cache")
}

func cursorAgentAuthPath(home string) string {
	if home == "" {
		home = homeDir()
	}
	if filepath.Clean(home) == filepath.Clean(homeDir()) {
		if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
			return filepath.Join(expandUser(xdg), "cursor", "auth.json")
		}
	}
	return filepath.Join(home, ".config", "cursor", "auth.json")
}

func cursorTranscriptFiles(home string) []string {
	if home == "" {
		home = homeDir()
	}
	pats := []string{
		filepath.Join(home, ".cursor", "projects", "*", "agent-transcripts", "*.jsonl"),
		filepath.Join(home, ".cursor", "projects", "*", "agent-transcripts", "*", "*.jsonl"),
	}
	seen := map[string]bool{}
	var files []string
	for _, pat := range pats {
		matches, _ := filepath.Glob(pat)
		for _, m := range matches {
			if !seen[m] {
				seen[m] = true
				files = append(files, m)
			}
		}
	}
	sort.Strings(files)
	return files
}

func cursorChatStoreDBs(home string) []string {
	if home == "" {
		home = homeDir()
	}
	matches, _ := filepath.Glob(filepath.Join(home, ".cursor", "chats", "*", "*", "store.db"))
	sort.Strings(matches)
	return matches
}

// ---------------------------------------------------------------- SQLite helpers

func cursorPathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// sqliteImmutableURI constructs a read-only SQLite URI with immutable=1 for
// WAL-mode databases whose -wal/-shm sidecars are absent.
func sqliteImmutableURI(dbPath string) string {
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		abs = dbPath
	}
	slashed := filepath.ToSlash(abs)
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	slashed = strings.ReplaceAll(slashed, "%", "%25")
	slashed = strings.ReplaceAll(slashed, "?", "%3F")
	slashed = strings.ReplaceAll(slashed, "#", "%23")
	return "file:" + slashed + "?mode=ro&immutable=1"
}

// runCursorSQLite runs sql read-only against dbPath via sqlite3RunFn. If the
// initial read fails and neither -wal nor -shm sidecars exist (an idle WAL DB
// whose sidecars were removed), it retries once with immutable=1 so live WAL
// writes are never bypassed.
func runCursorSQLite(dbPath, sql string) ([]byte, error) {
	out, err := sqlite3RunFn(dbPath, sql)
	if err == nil {
		return out, nil
	}
	if !cursorPathExists(dbPath+"-wal") && !cursorPathExists(dbPath+"-shm") {
		if out2, err2 := sqlite3RunFn(sqliteImmutableURI(dbPath), sql); err2 == nil {
			return out2, nil
		}
	}
	return nil, err
}

// ---------------------------------------------------------------- model pricing helper

// cursorAliasModel rewrites Cursor's dotted Claude aliases such as
// "claude-4.5-sonnet" or "claude-4.6-opus-thinking" into the canonical
// "claude-sonnet-4-5" / "claude-opus-4-6-thinking" form used by PriceTable.
func cursorAliasModel(model string) string {
	s := strings.ToLower(strings.TrimSpace(model))
	if !strings.HasPrefix(s, "claude-") {
		return model
	}
	rest := strings.TrimPrefix(s, "claude-")
	// Expect <major>[.<minor>|-<minor>]-<family>[-suffix]
	for _, fam := range []string{"-sonnet", "-opus", "-haiku", "-fable", "-mythos"} {
		idx := strings.Index(rest, fam)
		if idx <= 0 {
			continue
		}
		ver := rest[:idx]
		after := rest[idx+len(fam):]
		if after != "" && !strings.HasPrefix(after, "-") {
			continue
		}
		validVer := true
		hasDigit := false
		for i := 0; i < len(ver); i++ {
			c := ver[i]
			if c >= '0' && c <= '9' {
				hasDigit = true
			} else if c != '.' && c != '-' {
				validVer = false
				break
			}
		}
		if !validVer || !hasDigit {
			continue
		}
		ver = strings.ReplaceAll(ver, ".", "-")
		return "claude" + fam + "-" + ver + after
	}
	return model
}

// oldCursorEstimate is the estimate versions up to usage.json's first "est"
// fields made, when a model took the price of any listed prefix of its name.
func oldCursorEstimate(prices *PriceTable, model string, us TokenUsage) *float64 {
	if prices == nil {
		return nil
	}
	for _, m := range []string{model, cursorAliasModel(model)} {
		nm := normModelKey(m)
		var best *priceEntry
		for i, e := range prices.Models {
			if strings.HasPrefix(nm, e.model) && (best == nil || len(e.model) > len(best.model)) {
				best = &prices.Models[i]
			}
		}
		if best != nil {
			if c, ok := prices.Estimate(best.model, us, PriceExtra{}); ok {
				return &c
			}
		}
	}
	return nil
}

func setCursorEstimate(prices *PriceTable, model string, us *TokenUsage) {
	if _, ok := prices.entry(model); !ok {
		model = cursorAliasModel(model)
	}
	prices.setEstimate(us, model, PriceExtra{})
}

// ---------------------------------------------------------------- workspace & repo helpers

func cursorWorkspaceFolders(stateDBPath string) map[string]string {
	out := map[string]string{}
	userDir := filepath.Dir(filepath.Dir(stateDBPath)) // .../Cursor/User
	wsRoot := filepath.Join(userDir, "workspaceStorage")
	entries, err := os.ReadDir(wsRoot)
	if err != nil {
		return out
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(wsRoot, e.Name(), "workspace.json"))
		if err != nil {
			continue
		}
		var doc struct {
			Folder string `json:"folder"`
		}
		if json.Unmarshal(data, &doc) != nil {
			continue
		}
		folder := strings.TrimSpace(doc.Folder)
		if strings.HasPrefix(folder, "file://") {
			p := percentDecodePath(strings.TrimPrefix(folder, "file://"))
			if runtime.GOOS == "windows" && len(p) >= 3 && p[0] == '/' && p[2] == ':' {
				p = p[1:]
			}
			out[e.Name()] = p
		}
	}
	return out
}

func cursorProjectSlugRepo(slug string) string {
	slug = strings.TrimSpace(slug)
	if slug == "" || slug == "empty-window" {
		return "unknown"
	}
	// Cursor encodes project paths like "Users-mac-src-myrepo" or URL-encoded paths.
	if strings.Contains(slug, "%") {
		if dec := percentDecodePath(slug); dec != slug {
			return repoLabel(dec)
		}
	}
	return repoLabel(slug)
}

const cursorOverlapSlackSec = 300 // 5-minute clock/RPC slack when reconciling IDE DB vs dashboard cache

type cursorTimeSpan struct {
	minTS int64
	maxTS int64
}

// cursorSourceCoverage tracks time periods and conversations already accounted
// for by one Cursor source (IDE state.vscdb or dashboard/Tokscale cache) so
// overlapping requests across sources are never double-counted.
type cursorSourceCoverage struct {
	spans      []cursorTimeSpan
	convMinTS  map[string]int64
	convMaxTS  map[string]int64
	timestamps []int64 // sorted individual event timestamps
}

func (c *cursorSourceCoverage) addConvTS(convID string, ts int64) {
	if convID == "" || ts <= 0 {
		return
	}
	if c.convMinTS == nil {
		c.convMinTS = map[string]int64{}
		c.convMaxTS = map[string]int64{}
	}
	if prev, ok := c.convMinTS[convID]; !ok || ts < prev {
		c.convMinTS[convID] = ts
	}
	if prev, ok := c.convMaxTS[convID]; !ok || ts > prev {
		c.convMaxTS[convID] = ts
	}
}

func (c *cursorSourceCoverage) addSpan(minTS, maxTS int64) {
	if minTS <= 0 || maxTS <= 0 {
		return
	}
	if maxTS < minTS {
		minTS, maxTS = maxTS, minTS
	}
	c.spans = append(c.spans, cursorTimeSpan{minTS: minTS, maxTS: maxTS})
}

func (c *cursorSourceCoverage) covers(convID string, ts int64) bool {
	if c == nil || ts <= 0 {
		return false
	}
	if convID != "" {
		if maxTS, ok := c.convMaxTS[convID]; ok {
			minTS := c.convMinTS[convID]
			if minTS <= 0 {
				minTS = maxTS
			}
			if ts >= minTS-cursorOverlapSlackSec && ts <= maxTS+cursorOverlapSlackSec {
				return true
			}
		}
	}
	for _, sp := range c.spans {
		if ts >= sp.minTS-cursorOverlapSlackSec && ts <= sp.maxTS+cursorOverlapSlackSec {
			return true
		}
	}
	if len(c.timestamps) > 0 {
		lo := ts - cursorOverlapSlackSec
		hi := ts + cursorOverlapSlackSec
		idx := sort.Search(len(c.timestamps), func(i int) bool { return c.timestamps[i] >= lo })
		if idx < len(c.timestamps) && c.timestamps[idx] <= hi {
			return true
		}
	}
	return false
}

func (u *UsageTracker) buildCursorDBCoverageLocked(dbPaths []string) *cursorSourceCoverage {
	cov := &cursorSourceCoverage{}
	for _, dbPath := range dbPaths {
		st := u.state.OpenCode["cursor:"+dbPath]
		if st == nil || len(st.RecentIDs) == 0 {
			continue
		}
		for k, ts := range st.RecentIDs {
			if ts <= 0 {
				continue
			}
			switch {
			case strings.HasPrefix(k, "b:"):
				rest := strings.TrimPrefix(k, "b:")
				cid, _, _ := strings.Cut(rest, ":")
				cov.addConvTS(cid, ts)
				cov.timestamps = append(cov.timestamps, ts)
			case strings.HasPrefix(k, "c:"):
				cid := strings.TrimPrefix(k, "c:")
				cov.addConvTS(cid, ts)
				cov.timestamps = append(cov.timestamps, ts)
			case strings.HasPrefix(k, "cs:"):
				cid := strings.TrimPrefix(k, "cs:")
				cov.addConvTS(cid, ts)
			}
		}
	}
	sort.Slice(cov.timestamps, func(i, j int) bool { return cov.timestamps[i] < cov.timestamps[j] })
	return cov
}

// ---------------------------------------------------------------- main entry point

// scanCursorLocked incrementally scans all local Cursor IDE and cursor-agent
// history sources under u.opts.HomeDir and records buckets in u.state.
// Caller must hold u.mu and have called u.ensureLoaded().
func (u *UsageTracker) scanCursorLocked(cutoff int64) {
	home := u.opts.HomeDir
	if home == "" {
		home = homeDir()
	}

	stateDBs := cursorStateDBPaths(home)
	dbCov := u.buildCursorDBCoverageLocked(stateDBs)

	// 1. Local Cursor dashboard / Tokscale cache (kind = "cursor").
	//    Scanned before state.vscdb so the dashboard export is authoritative for
	//    its covered period when both sources exist, while skipping rows that
	//    overlap events already counted from state.vscdb on an earlier scan.
	cacheCov := u.scanCursorTokscaleCacheLocked(cursorTokscaleCacheDir(home), cutoff, dbCov)

	// 2. Cursor IDE state.vscdb databases (kind = "cursor").
	//    Skips events covered by the dashboard/Tokscale cache while counting
	//    IDE activity outside the cache's covered period.
	for _, dbPath := range stateDBs {
		u.scanCursorStateDBLocked(dbPath, cutoff, cacheCov)
	}

	// 3. Cursor Agent CLI JSONL transcripts (kind = "cursor-agent").
	for _, path := range cursorTranscriptFiles(home) {
		u.scanCursorTranscriptFileLocked(path, cutoff)
	}

	// 4. Cursor Agent CLI SQLite chat stores (~/.cursor/chats/*/*/store.db).
	for _, dbPath := range cursorChatStoreDBs(home) {
		u.scanCursorChatStoreLocked(dbPath, cutoff)
	}
}

// ---------------------------------------------------------------- 1. Cursor state.vscdb

const (
	cursorLookbackSec    = 24 * 3600
	cursorLookbackMS     = cursorLookbackSec * 1000
	cursorProbeTablesSQL = "SELECT name FROM sqlite_master WHERE type = 'table' AND name IN ('cursorDiskKV','composerHeaders');"
	cursorHeadersSQL     = "SELECT 'H', composerId, coalesce(workspaceId,''), coalesce(createdAt,0), coalesce(lastUpdatedAt,0) FROM composerHeaders;"
	cursorComposersSQL   = `SELECT 'C',
		substr(key, 14),
		replace(replace(coalesce(json_extract(CAST(value AS TEXT), '$.modelConfig.modelName'), ''), char(30), ' '), char(31), ' '),
		coalesce(json_extract(CAST(value AS TEXT), '$.createdAt'), 0),
		coalesce(json_extract(CAST(value AS TEXT), '$.lastUpdatedAt'), 0),
		replace(replace(coalesce(json_extract(CAST(value AS TEXT), '$.name'), ''), char(30), ' '), char(31), ' '),
		replace(replace(coalesce(json_extract(CAST(value AS TEXT), '$.usageData'), ''), char(30), ' '), char(31), ' '),
		replace(replace(coalesce(json_extract(CAST(value AS TEXT), '$.trackedGitRepos[0]'), json_extract(CAST(value AS TEXT), '$.context.folderSelections[0].uri.fsPath'), ''), char(30), ' '), char(31), ' ')
	FROM cursorDiskKV
	WHERE key >= 'composerData:' AND key < 'composerData;' AND json_valid(CAST(value AS TEXT));`
	cursorBubblesSQL = `WITH b AS (
		SELECT key, CAST(value AS TEXT) AS v
		FROM cursorDiskKV
		WHERE key >= 'bubbleId:' AND key < 'bubbleId;' AND json_valid(CAST(value AS TEXT))
	)
	SELECT 'B',
		b.key,
		coalesce(json_extract(b.v, '$.type'), 0),
		replace(replace(coalesce(json_extract(b.v, '$.modelInfo.modelName'), json_extract(b.v, '$.model'), ''), char(30), ' '), char(31), ' '),
		coalesce(json_extract(b.v, '$.createdAt'), json_extract(b.v, '$.timingInfo.clientEndTime'), json_extract(b.v, '$.timingInfo.clientRpcSendTime'), json_extract(b.v, '$.timingInfo.clientStartTime'), ''),
		coalesce(json_extract(b.v, '$.tokenCount.inputTokens'), json_extract(b.v, '$.tokenUsage.inputTokens'), json_extract(b.v, '$.usage.input_tokens'), 0),
		coalesce(json_extract(b.v, '$.tokenCount.outputTokens'), json_extract(b.v, '$.tokenUsage.outputTokens'), json_extract(b.v, '$.usage.output_tokens'), 0),
		coalesce(json_extract(b.v, '$.tokenCount.cacheReadTokens'), json_extract(b.v, '$.tokenUsage.cacheReadTokens'), json_extract(b.v, '$.usage.cache_read_input_tokens'), 0),
		coalesce(json_extract(b.v, '$.tokenCount.cacheWriteTokens'), json_extract(b.v, '$.tokenCount.cacheCreationTokens'), json_extract(b.v, '$.tokenUsage.cacheWriteTokens'), json_extract(b.v, '$.usage.cache_creation_input_tokens'), 0),
		coalesce(json_extract(b.v, '$.tokenCount.reasoningTokens'), json_extract(b.v, '$.tokenUsage.reasoningTokens'), 0),
		coalesce(json_extract(b.v, '$.tokenUsage.totalCents'), json_extract(b.v, '$.costInCents'), '')
	FROM b
	WHERE (
		coalesce(json_extract(b.v, '$.tokenCount.inputTokens'), 0) > 0 OR
		coalesce(json_extract(b.v, '$.tokenCount.outputTokens'), 0) > 0 OR
		coalesce(json_extract(b.v, '$.tokenCount.cacheReadTokens'), 0) > 0 OR
		coalesce(json_extract(b.v, '$.tokenCount.cacheWriteTokens'), 0) > 0 OR
		coalesce(json_extract(b.v, '$.tokenCount.cacheCreationTokens'), 0) > 0 OR
		coalesce(json_extract(b.v, '$.tokenUsage.inputTokens'), 0) > 0 OR
		coalesce(json_extract(b.v, '$.tokenUsage.outputTokens'), 0) > 0 OR
		coalesce(json_extract(b.v, '$.tokenUsage.cacheReadTokens'), 0) > 0 OR
		coalesce(json_extract(b.v, '$.tokenUsage.cacheWriteTokens'), 0) > 0 OR
		coalesce(json_extract(b.v, '$.tokenUsage.totalCents'), 0) > 0 OR
		coalesce(json_extract(b.v, '$.usage.input_tokens'), 0) > 0 OR
		coalesce(json_extract(b.v, '$.usage.output_tokens'), 0) > 0 OR
		coalesce(json_extract(b.v, '$.usage.cache_read_input_tokens'), 0) > 0 OR
		coalesce(json_extract(b.v, '$.usage.cache_creation_input_tokens'), 0) > 0 OR
		coalesce(json_extract(b.v, '$.costInCents'), 0) > 0
	);`
)

func buildCursorCombinedFullSQL() string {
	return "SELECT 'M', (SELECT count(*) FROM composerHeaders);\n" +
		cursorHeadersSQL + "\n" +
		cursorComposersSQL + "\n" +
		cursorBubblesSQL
}

func buildCursorCombinedIncrementalSQL(loMS int64) string {
	// Normalize both ms (>1e11) and sec timestamps in composerHeaders, treating
	// non-NULL 0 lastUpdatedAt as absent so createdAt is consulted, and always
	// including rows where both timestamps are 0/NULL so late-flushed or
	// unstamped composers are never skipped.
	tsExpr := "coalesce(NULLIF(NULLIF(lastUpdatedAt, 0), ''), NULLIF(createdAt, 0), 0)"
	activeCond := fmt.Sprintf("((CASE WHEN %s > 100000000000 THEN %s ELSE %s * 1000 END) >= %d OR %s = 0)", tsExpr, tsExpr, tsExpr, loMS, tsExpr)
	return fmt.Sprintf(
		"SELECT 'M', (SELECT count(*) FROM composerHeaders);\n"+
			"SELECT 'H', composerId, coalesce(workspaceId,''), coalesce(createdAt,0), coalesce(lastUpdatedAt,0) FROM composerHeaders WHERE %s;\n"+
			"WITH active AS (SELECT composerId FROM composerHeaders WHERE %s)\n"+
			"SELECT 'C', substr(k.key, 14),\n"+
			"  replace(replace(coalesce(json_extract(CAST(k.value AS TEXT), '$.modelConfig.modelName'), ''), char(30), ' '), char(31), ' '),\n"+
			"  coalesce(json_extract(CAST(k.value AS TEXT), '$.createdAt'), 0),\n"+
			"  coalesce(json_extract(CAST(k.value AS TEXT), '$.lastUpdatedAt'), 0),\n"+
			"  replace(replace(coalesce(json_extract(CAST(k.value AS TEXT), '$.name'), ''), char(30), ' '), char(31), ' '),\n"+
			"  replace(replace(coalesce(json_extract(CAST(k.value AS TEXT), '$.usageData'), ''), char(30), ' '), char(31), ' '),\n"+
			"  replace(replace(coalesce(json_extract(CAST(k.value AS TEXT), '$.trackedGitRepos[0]'), json_extract(CAST(k.value AS TEXT), '$.context.folderSelections[0].uri.fsPath'), ''), char(30), ' '), char(31), ' ')\n"+
			"FROM active a\n"+
			"JOIN cursorDiskKV k ON k.key = 'composerData:' || a.composerId\n"+
			"WHERE json_valid(CAST(k.value AS TEXT));\n"+
			"WITH active AS (SELECT composerId FROM composerHeaders WHERE %s),\n"+
			"b AS (\n"+
			"  SELECT k.key, CAST(k.value AS TEXT) AS v\n"+
			"  FROM active a\n"+
			"  JOIN cursorDiskKV k ON k.key >= 'bubbleId:' || a.composerId || ':' AND k.key < 'bubbleId:' || a.composerId || ';'\n"+
			"  WHERE json_valid(CAST(k.value AS TEXT))\n"+
			")\n"+
			"SELECT 'B',\n"+
			"  b.key,\n"+
			"  coalesce(json_extract(b.v, '$.type'), 0),\n"+
			"  replace(replace(coalesce(json_extract(b.v, '$.modelInfo.modelName'), json_extract(b.v, '$.model'), ''), char(30), ' '), char(31), ' '),\n"+
			"  coalesce(json_extract(b.v, '$.createdAt'), json_extract(b.v, '$.timingInfo.clientEndTime'), json_extract(b.v, '$.timingInfo.clientRpcSendTime'), json_extract(b.v, '$.timingInfo.clientStartTime'), ''),\n"+
			"  coalesce(json_extract(b.v, '$.tokenCount.inputTokens'), json_extract(b.v, '$.tokenUsage.inputTokens'), json_extract(b.v, '$.usage.input_tokens'), 0),\n"+
			"  coalesce(json_extract(b.v, '$.tokenCount.outputTokens'), json_extract(b.v, '$.tokenUsage.outputTokens'), json_extract(b.v, '$.usage.output_tokens'), 0),\n"+
			"  coalesce(json_extract(b.v, '$.tokenCount.cacheReadTokens'), json_extract(b.v, '$.tokenUsage.cacheReadTokens'), json_extract(b.v, '$.usage.cache_read_input_tokens'), 0),\n"+
			"  coalesce(json_extract(b.v, '$.tokenCount.cacheWriteTokens'), json_extract(b.v, '$.tokenCount.cacheCreationTokens'), json_extract(b.v, '$.tokenUsage.cacheWriteTokens'), json_extract(b.v, '$.usage.cache_creation_input_tokens'), 0),\n"+
			"  coalesce(json_extract(b.v, '$.tokenCount.reasoningTokens'), json_extract(b.v, '$.tokenUsage.reasoningTokens'), 0),\n"+
			"  coalesce(json_extract(b.v, '$.tokenUsage.totalCents'), json_extract(b.v, '$.costInCents'), '')\n"+
			"FROM b\n"+
			"WHERE (\n"+
			"  coalesce(json_extract(b.v, '$.tokenCount.inputTokens'), 0) > 0 OR\n"+
			"  coalesce(json_extract(b.v, '$.tokenCount.outputTokens'), 0) > 0 OR\n"+
			"  coalesce(json_extract(b.v, '$.tokenCount.cacheReadTokens'), 0) > 0 OR\n"+
			"  coalesce(json_extract(b.v, '$.tokenCount.cacheWriteTokens'), 0) > 0 OR\n"+
			"  coalesce(json_extract(b.v, '$.tokenCount.cacheCreationTokens'), 0) > 0 OR\n"+
			"  coalesce(json_extract(b.v, '$.tokenUsage.inputTokens'), 0) > 0 OR\n"+
			"  coalesce(json_extract(b.v, '$.tokenUsage.outputTokens'), 0) > 0 OR\n"+
			"  coalesce(json_extract(b.v, '$.tokenUsage.cacheReadTokens'), 0) > 0 OR\n"+
			"  coalesce(json_extract(b.v, '$.tokenUsage.cacheWriteTokens'), 0) > 0 OR\n"+
			"  coalesce(json_extract(b.v, '$.tokenUsage.totalCents'), 0) > 0 OR\n"+
			"  coalesce(json_extract(b.v, '$.usage.input_tokens'), 0) > 0 OR\n"+
			"  coalesce(json_extract(b.v, '$.usage.output_tokens'), 0) > 0 OR\n"+
			"  coalesce(json_extract(b.v, '$.usage.cache_read_input_tokens'), 0) > 0 OR\n"+
			"  coalesce(json_extract(b.v, '$.usage.cache_creation_input_tokens'), 0) > 0 OR\n"+
			"  coalesce(json_extract(b.v, '$.costInCents'), 0) > 0\n"+
			");",
		activeCond, activeCond, activeCond,
	)
}

type cursorComposerMeta struct {
	ID            string
	WorkspaceID   string
	Model         string
	Cwd           string
	Title         string
	CreatedTS     int64
	LastUpdatedTS int64
	UsageDataJSON string
}

type cursorUsageDataEntry struct {
	CostInCents      float64 `json:"costInCents"`
	Amount           int64   `json:"amount"`
	InputTokens      int64   `json:"inputTokens"`
	OutputTokens     int64   `json:"outputTokens"`
	CacheReadTokens  int64   `json:"cacheReadTokens"`
	CacheWriteTokens int64   `json:"cacheWriteTokens"`
}

func parseSQLiteInt64(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return max(0, min(n, 1_000_000_000_000_000))
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f > 0 {
		return min(int64(f), 1_000_000_000_000_000)
	}
	return 0
}

func parseSQLiteOptFloat(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
		return 0, false
	}
	return f, true
}

func (u *UsageTracker) scanCursorStateDBLocked(dbPath string, cutoff int64, cacheCov *cursorSourceCoverage) {
	info, err := os.Stat(dbPath)
	if err != nil || info.IsDir() {
		return
	}
	var walSize, walMtime int64
	if wi, err := os.Stat(dbPath + "-wal"); err == nil {
		walSize, walMtime = wi.Size(), wi.ModTime().UnixNano()
	}
	stateKey := "cursor:" + dbPath
	st := u.state.OpenCode[stateKey]
	if st != nil && st.DBSize == info.Size() && st.DBMtime == info.ModTime().UnixNano() &&
		st.WALSize == walSize && st.WALMtime == walMtime {
		return
	}

	// Run table check + headers + composers + bubbles in a single sqlite3
	// subprocess. When st.CursorMS > 0, filter active composers via
	// composerHeaders.lastUpdatedAt and range-scan ONLY their bubbles using
	// cursorDiskKV's unique key B-tree index; fall back to full scan when
	// composerHeaders is absent or empty.
	incremental := st != nil && st.CursorMS > 0
	var combinedSQL string
	if incremental {
		loMS := st.CursorMS - cursorLookbackMS
		if loMS < 0 {
			loMS = 0
		}
		combinedSQL = buildCursorCombinedIncrementalSQL(loMS)
	} else {
		combinedSQL = buildCursorCombinedFullSQL()
	}

	hasPopulatedHeaders := false
	raw, qerr := runCursorSQLite(dbPath, combinedSQL)
	var rows [][]string
	if qerr == nil {
		rows = splitSQLiteASCII(raw)
		headerCount := int64(-1)
		for _, r := range rows {
			if len(r) >= 2 && r[0] == "M" {
				headerCount = parseSQLiteInt64(r[1])
				break
			}
		}
		if headerCount > 0 {
			hasPopulatedHeaders = true
		} else if incremental {
			// composerHeaders exists but is empty -> fall back to full cursorDiskKV scan.
			incremental = false
			raw, qerr = runCursorSQLite(dbPath, cursorComposersSQL+"\n"+cursorBubblesSQL)
			if qerr != nil {
				return
			}
			rows = splitSQLiteASCII(raw)
		}
	} else {
		// composerHeaders table missing (or cursorDiskKV missing): try cursorDiskKV-only single subprocess.
		incremental = false
		raw, qerr = runCursorSQLite(dbPath, cursorComposersSQL+"\n"+cursorBubblesSQL)
		if qerr != nil {
			return
		}
		rows = splitSQLiteASCII(raw)
	}

	if st == nil {
		st = &OpenCodeState{RecentIDs: map[string]int64{}}
		u.state.OpenCode[stateKey] = st
	}
	if st.RecentIDs == nil {
		st.RecentIDs = map[string]int64{}
	}

	wsFolders := cursorWorkspaceFolders(dbPath)
	composers := map[string]*cursorComposerMeta{}
	getComposer := func(id string) *cursorComposerMeta {
		c := composers[id]
		if c == nil {
			c = &cursorComposerMeta{ID: id}
			composers[id] = c
		}
		return c
	}

	var bubbleRows [][]string
	for _, r := range rows {
		if len(r) == 0 {
			continue
		}
		switch r[0] {
		case "H":
			if len(r) < 5 {
				continue
			}
			id := strings.TrimSpace(r[1])
			if id == "" {
				continue
			}
			c := getComposer(id)
			c.WorkspaceID = strings.TrimSpace(r[2])
			if ts := parseUsageTime(r[3]); ts > 0 {
				c.CreatedTS = ts
			}
			if ts := parseUsageTime(r[4]); ts > 0 {
				c.LastUpdatedTS = ts
				if ts*1000 > st.CursorMS {
					st.CursorMS = ts * 1000
				}
			}
		case "C":
			if len(r) < 8 {
				continue
			}
			id := strings.TrimSpace(r[1])
			if id == "" {
				continue
			}
			c := getComposer(id)
			if m := strings.TrimSpace(r[2]); m != "" && m != "default" {
				c.Model = m
			}
			if ts := parseUsageTime(r[3]); ts > 0 && c.CreatedTS == 0 {
				c.CreatedTS = ts
			}
			if ts := parseUsageTime(r[4]); ts > 0 && ts > c.LastUpdatedTS {
				c.LastUpdatedTS = ts
			}
			if title := strings.TrimSpace(r[5]); title != "" {
				c.Title = title
			}
			if ud := strings.TrimSpace(r[6]); ud != "" && ud != "{}" {
				c.UsageDataJSON = ud
			}
			if cwd := strings.TrimSpace(r[7]); cwd != "" {
				c.Cwd = cwd
			}
		case "B":
			if len(r) >= 11 {
				bubbleRows = append(bubbleRows, r)
			}
		}
	}

	composerRepo := func(cid string) string {
		c := composers[cid]
		if c == nil {
			return "unknown"
		}
		if c.Cwd != "" {
			return repoLabel(c.Cwd)
		}
		if c.WorkspaceID != "" {
			if folder, ok := wsFolders[c.WorkspaceID]; ok && folder != "" {
				return repoLabel(folder)
			}
		}
		return "unknown"
	}

	// Track composers that have bubble-level token/cost records so we never
	// double-count composerData.usageData for those same composers.
	composerHasBubbleUsage := map[string]bool{}

	for _, r := range bubbleRows {
		key := strings.TrimSpace(r[1])
		if !strings.HasPrefix(key, "bubbleId:") {
			continue
		}
		rest := strings.TrimPrefix(key, "bubbleId:")
		composerID, _, _ := strings.Cut(rest, ":")
		if composerID == "" {
			continue
		}
		// type=1 is user prompt; skip unless it unexpectedly carries cost/output.
		btype := parseSQLiteInt64(r[2])
		inTok := parseSQLiteInt64(r[5])
		outTok := parseSQLiteInt64(r[6])
		cacheR := parseSQLiteInt64(r[7])
		cacheW := parseSQLiteInt64(r[8])
		reason := parseSQLiteInt64(r[9])
		cents, hasCents := parseSQLiteOptFloat(r[10])
		if btype == 1 && outTok == 0 && (!hasCents || cents == 0) {
			continue
		}
		us := TokenUsage{
			Input:      inTok,
			Output:     outTok,
			CacheRead:  cacheR,
			CacheWrite: cacheW,
			Reasoning:  reason,
			Turns:      1,
		}
		if hasCents && cents > 0 {
			us.Cost = optCost(cents/100.0, true)
		}
		if us.Total() == 0 && (us.Cost == nil || *us.Cost == 0) {
			continue
		}
		composerHasBubbleUsage[composerID] = true

		dedupeKey := "b:" + rest
		suppKey := "s:" + rest
		if _, done := st.RecentIDs[dedupeKey]; done {
			continue
		}
		if _, supp := st.RecentIDs[suppKey]; supp {
			continue
		}
		ts := parseUsageTime(r[4])
		if ts == 0 {
			if c := composers[composerID]; c != nil {
				if c.LastUpdatedTS > 0 {
					ts = c.LastUpdatedTS
				} else {
					ts = c.CreatedTS
				}
			}
		}
		if ts == 0 {
			ts = info.ModTime().Unix()
		}
		// If older bubble keys ("b:"/"s:") were already pruned below bprune,
		// consult the durable per-composer watermark ("bw:") so reopening an old
		// composer never recounts already-counted historical bubbles.
		if bprune := st.RecentIDs["bprune"]; bprune > 0 {
			if bw := st.RecentIDs["bw:"+composerID]; bw > 0 && ts > 0 && ts <= bw && ts < bprune {
				continue
			}
		}
		model := strings.TrimSpace(r[3])
		if model == "" || model == "default" {
			if c := composers[composerID]; c != nil && c.Model != "" {
				model = c.Model
			}
		}
		if us.Cost == nil {
			setCursorEstimate(u.prices, model, &us)
		}
		if ts > st.RecentIDs["bw:"+composerID] {
			st.RecentIDs["bw:"+composerID] = ts
		}
		if cacheCov != nil && cacheCov.covers(composerID, ts) {
			st.RecentIDs[suppKey] = ts
			continue
		}
		st.RecentIDs[dedupeKey] = ts
		if hasPopulatedHeaders {
			if prev := st.RecentIDs["c:"+composerID]; ts > prev {
				st.RecentIDs["c:"+composerID] = ts
			}
			if prev := st.RecentIDs["cs:"+composerID]; prev == 0 || ts < prev {
				st.RecentIDs["cs:"+composerID] = ts
			}
		}
		if ts*1000 > st.CursorMS {
			st.CursorMS = ts * 1000
		}
		if ts >= cutoff {
			u.addBucketLocked(ts, "cursor", model, composerRepo(composerID), us)
		}
	}

	// Fallback: composerData.usageData for composers whose bubbles did not log
	// token counts. usageData is cumulative per (composer, model), so we track
	// last-seen totals in st.RecentIDs under "u:" keys and emit only deltas.
	activeUsageKeys := map[string]bool{}
	composerIDs := make([]string, 0, len(composers))
	for cid := range composers {
		composerIDs = append(composerIDs, cid)
	}
	sort.Strings(composerIDs)
	for _, cid := range composerIDs {
		c := composers[cid]
		if c.UsageDataJSON == "" || composerHasBubbleUsage[cid] {
			continue
		}
		var ud map[string]cursorUsageDataEntry
		if json.Unmarshal([]byte(c.UsageDataJSON), &ud) != nil || len(ud) == 0 {
			continue
		}
		ts := c.LastUpdatedTS
		if ts == 0 {
			ts = c.CreatedTS
		}
		if ts == 0 {
			ts = info.ModTime().Unix()
		}
		models := make([]string, 0, len(ud))
		for m := range ud {
			models = append(models, m)
		}
		sort.Strings(models)
		for _, model := range models {
			entry := ud[model]
			pfx := "u:" + cid + "|" + model + "|"
			curCostMC := int64(0)
			if entry.CostInCents > 0 && !math.IsNaN(entry.CostInCents) && !math.IsInf(entry.CostInCents, 0) {
				curCostMC = int64(math.Round(entry.CostInCents * 1000)) // millicents ($0.00001)
			}
			delta := func(suffix string, cur int64) int64 {
				k := pfx + suffix
				activeUsageKeys[k] = true
				prev := st.RecentIDs[k]
				if cur <= prev {
					return 0
				}
				st.RecentIDs[k] = cur
				return cur - prev
			}
			dIn := delta("in", max(0, entry.InputTokens))
			dOut := delta("out", max(0, entry.OutputTokens))
			dCR := delta("cr", max(0, entry.CacheReadTokens))
			dCW := delta("cw", max(0, entry.CacheWriteTokens))
			dTurns := delta("turns", max(0, entry.Amount))
			dCostMC := delta("cost", curCostMC)

			us := TokenUsage{
				Input:      dIn,
				Output:     dOut,
				CacheRead:  dCR,
				CacheWrite: dCW,
				Turns:      dTurns,
			}
			if dCostMC > 0 {
				us.Cost = optCost(float64(dCostMC)/100000.0, true)
			}
			if us.Total() == 0 && (us.Cost == nil || *us.Cost == 0) {
				continue
			}
			if us.Turns == 0 {
				us.Turns = 1
			}
			if us.Cost == nil {
				setCursorEstimate(u.prices, model, &us)
			}
			if cacheCov != nil && cacheCov.covers(cid, ts) {
				continue
			}
			if prev := st.RecentIDs["c:"+cid]; ts > prev {
				st.RecentIDs["c:"+cid] = ts
			}
			if c.CreatedTS > 0 {
				if prev := st.RecentIDs["cs:"+cid]; prev == 0 || c.CreatedTS < prev {
					st.RecentIDs["cs:"+cid] = c.CreatedTS
				}
			}
			if ts*1000 > st.CursorMS {
				st.CursorMS = ts * 1000
			}
			if ts >= cutoff {
				u.addBucketLocked(ts, "cursor", model, composerRepo(cid), us)
			}
		}
	}

	// Prune expired bubble keys and stale composer usageData keys.
	// When composerHeaders is populated, incremental scans only re-query
	// composers within cursorLookbackSec, so bound bubble keys ("b:", "s:")
	// to 2*cursorLookbackSec (48h) while retaining per-composer watermarks
	// ("bw:") for full retention so reopening an old composer never recounts
	// historical bubbles.
	bubbleCutoff := cutoff
	if hasPopulatedHeaders && st.CursorMS > 0 {
		if lb := st.CursorMS/1000 - 2*cursorLookbackSec; lb > bubbleCutoff {
			bubbleCutoff = lb
		}
	}
	prunedBubbles := false
	for k, v := range st.RecentIDs {
		if strings.HasPrefix(k, "b:") || strings.HasPrefix(k, "s:") {
			if v > 0 && v < bubbleCutoff {
				if cid, _, ok := strings.Cut(k[2:], ":"); ok && cid != "" && v > st.RecentIDs["bw:"+cid] {
					st.RecentIDs["bw:"+cid] = v
				}
				delete(st.RecentIDs, k)
				prunedBubbles = true
			}
		} else if (strings.HasPrefix(k, "c:") || strings.HasPrefix(k, "bw:")) && v > 0 && v < cutoff {
			delete(st.RecentIDs, k)
		} else if !incremental && strings.HasPrefix(k, "u:") && !activeUsageKeys[k] {
			delete(st.RecentIDs, k)
		}
	}
	if prunedBubbles && bubbleCutoff > st.RecentIDs["bprune"] {
		st.RecentIDs["bprune"] = bubbleCutoff
	}
	for k := range st.RecentIDs {
		if strings.HasPrefix(k, "cs:") {
			cid := strings.TrimPrefix(k, "cs:")
			if _, ok := st.RecentIDs["c:"+cid]; !ok {
				delete(st.RecentIDs, k)
			}
		}
	}
	st.DBSize = info.Size()
	st.DBMtime = info.ModTime().UnixNano()
	st.WALSize = walSize
	st.WALMtime = walMtime
	u.dirty = true
}

// ---------------------------------------------------------------- 2. Local Tokscale / CSV cache

type cursorCacheRow struct {
	DedupeKey string
	OldKey    string // key of the same row in older usage.json files
	ConvID    string
	TS        int64
	Model     string
	Usage     TokenUsage
}

func (u *UsageTracker) scanCursorTokscaleCacheLocked(cacheDir string, cutoff int64, dbCov *cursorSourceCoverage) *cursorSourceCoverage {
	if cacheDir == "" {
		return nil
	}
	cov := &cursorSourceCoverage{}
	jsonPath := filepath.Join(cacheDir, "usage.json")
	if info, err := os.Stat(jsonPath); err == nil && !info.IsDir() {
		// Authoritative JSON cache present: scan only usage.json (never combine with CSVs).
		u.scanCursorCacheFileLocked(jsonPath, "cursor-cache:"+jsonPath, info, cutoff, dbCov, cov, parseCursorUsageJSONFile)
		return cov
	}
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		return cov
	}
	var csvPaths []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasPrefix(name, "usage") && strings.HasSuffix(name, ".csv") && !strings.HasPrefix(name, "usage.backup") {
			csvPaths = append(csvPaths, filepath.Join(cacheDir, name))
		}
	}
	sort.Strings(csvPaths)
	// Share counted-event dedup state across all usage*.csv exports in cacheDir
	// while keeping each file's size/mtime fingerprint separate.
	sharedCSVKey := "cursor-cache-csv:" + filepath.Clean(cacheDir)
	for _, p := range csvPaths {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			u.scanCursorCacheFileLocked(p, sharedCSVKey, info, cutoff, dbCov, cov, parseCursorUsageCSVFile)
		}
	}
	return cov
}

func collectCursorCacheFileCoverage(st *OpenCodeState, cov *cursorSourceCoverage) {
	if st == nil || cov == nil || len(st.RecentIDs) == 0 {
		return
	}
	spanMin := st.RecentIDs["span_min"]
	spanMax := st.RecentIDs["span_max"]
	if spanMin > 0 && spanMax > 0 {
		cov.addSpan(spanMin, spanMax)
	}
	for k, ts := range st.RecentIDs {
		if ts <= 0 {
			continue
		}
		switch {
		case strings.HasPrefix(k, "conv:"):
			cov.addConvTS(strings.TrimPrefix(k, "conv:"), ts)
		case strings.HasPrefix(k, "cmin:"):
			cov.addConvTS(strings.TrimPrefix(k, "cmin:"), ts)
		}
	}
}

func (u *UsageTracker) scanCursorCacheFileLocked(
	path, dedupeStateKey string,
	info os.FileInfo,
	cutoff int64,
	dbCov, cacheCov *cursorSourceCoverage,
	parser func([]byte, *PriceTable) []cursorCacheRow,
) {
	stateKey := "cursor-cache:" + path
	st := u.state.OpenCode[stateKey]
	if st != nil && st.DBSize == info.Size() && st.DBMtime == info.ModTime().UnixNano() {
		// Unchanged file: still surface its persisted covered time span / conversations
		// so state.vscdb scanning knows this period is covered by the cache.
		collectCursorCacheFileCoverage(st, cacheCov)
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	if st == nil {
		st = &OpenCodeState{RecentIDs: map[string]int64{}}
		u.state.OpenCode[stateKey] = st
	}
	if st.RecentIDs == nil {
		st.RecentIDs = map[string]int64{}
	}
	dedupeSt := st
	if dedupeStateKey != "" && dedupeStateKey != stateKey {
		dedupeSt = u.state.OpenCode[dedupeStateKey]
		if dedupeSt == nil {
			dedupeSt = &OpenCodeState{RecentIDs: map[string]int64{}}
			u.state.OpenCode[dedupeStateKey] = dedupeSt
		}
		if dedupeSt.RecentIDs == nil {
			dedupeSt.RecentIDs = map[string]int64{}
		}
		// Migrate any legacy per-file CSV dedup keys into the shared CSV dedup map.
		for k, ts := range st.RecentIDs {
			if strings.HasPrefix(k, "csv:") {
				if _, exists := dedupeSt.RecentIDs[k]; !exists {
					dedupeSt.RecentIDs[k] = ts
				}
				delete(st.RecentIDs, k)
			}
		}
	}

	rows := parser(data, u.prices)
	var spanMin, spanMax int64
	for _, r := range rows {
		if r.TS > 0 {
			if spanMin == 0 || r.TS < spanMin {
				spanMin = r.TS
			}
			if r.TS > spanMax {
				spanMax = r.TS
			}
		}
		if r.ConvID != "" && r.TS > 0 {
			if prev := st.RecentIDs["conv:"+r.ConvID]; r.TS > prev {
				st.RecentIDs["conv:"+r.ConvID] = r.TS
			}
			if prev := st.RecentIDs["cmin:"+r.ConvID]; prev == 0 || r.TS < prev {
				st.RecentIDs["cmin:"+r.ConvID] = r.TS
			}
		}
		_, done := dedupeSt.RecentIDs[r.DedupeKey]
		if !done && r.OldKey != "" {
			_, done = dedupeSt.RecentIDs[r.OldKey]
		}
		dedupeSt.RecentIDs[r.DedupeKey] = r.TS
		if done {
			continue
		}
		if r.TS*1000 > dedupeSt.CursorMS {
			dedupeSt.CursorMS = r.TS * 1000
		}
		if dbCov != nil && dbCov.covers(r.ConvID, r.TS) {
			continue
		}
		if r.TS >= cutoff {
			u.addBucketLocked(r.TS, "cursor", r.Model, "unknown", r.Usage)
		}
	}
	if spanMin > 0 && spanMax > 0 {
		st.RecentIDs["span_min"] = spanMin
		st.RecentIDs["span_max"] = spanMax
	} else {
		delete(st.RecentIDs, "span_min")
		delete(st.RecentIDs, "span_max")
	}
	for k, ts := range dedupeSt.RecentIDs {
		if k == "span_min" || k == "span_max" || strings.HasPrefix(k, "conv:") || strings.HasPrefix(k, "cmin:") {
			continue
		}
		if ts > 0 && ts < cutoff {
			delete(dedupeSt.RecentIDs, k)
		}
	}
	for k, ts := range st.RecentIDs {
		if strings.HasPrefix(k, "conv:") && ts > 0 && ts < cutoff {
			cid := strings.TrimPrefix(k, "conv:")
			delete(st.RecentIDs, k)
			delete(st.RecentIDs, "cmin:"+cid)
		}
	}
	collectCursorCacheFileCoverage(st, cacheCov)
	st.DBSize = info.Size()
	st.DBMtime = info.ModTime().UnixNano()
	u.dirty = true
}

func parseFlexibleInt(v any) int64 {
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || x <= 0 {
			return 0
		}
		return min(int64(x), 1_000_000_000_000_000)
	case string:
		return parseSQLiteInt64(x)
	}
	return 0
}

func parseFlexibleFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || x < 0 {
			return 0, false
		}
		return x, true
	case string:
		s := strings.TrimPrefix(strings.TrimSpace(x), "$")
		return parseSQLiteOptFloat(s)
	}
	return 0, false
}

// parseCursorUsageJSONFile decodes Tokscale / Cursor dashboard usage.json files
// (`{"usageEventsDisplay": [...]}` in either object or compact tuple form).
func parseCursorUsageJSONFile(data []byte, prices *PriceTable) []cursorCacheRow {
	var doc struct {
		Rows []json.RawMessage `json:"usageEventsDisplay"`
	}
	if json.Unmarshal(data, &doc) != nil || len(doc.Rows) == 0 {
		return nil
	}
	type parsedRow struct {
		id     string
		convID string
		ts     int64
		model  string
		usage  TokenUsage
		rank   float64
	}
	var parsed []parsedRow
	for _, raw := range doc.Rows {
		raw = bytes.TrimSpace(raw)
		if len(raw) == 0 {
			continue
		}
		var pr parsedRow
		var chargedCents float64
		var hasCharged bool
		if raw[0] == '{' {
			var obj map[string]any
			if json.Unmarshal(raw, &obj) != nil {
				continue
			}
			pr.id = strings.TrimSpace(strAt(obj, "usageEventId"))
			pr.convID = strings.TrimSpace(strAt(obj, "conversationId"))
			pr.ts = parseUsageTime(obj["timestamp"])
			pr.model = strings.TrimSpace(strAt(obj, "model"))
			chargedCents, hasCharged = parseFlexibleFloat(obj["chargedCents"])
			if tu, ok := obj["tokenUsage"].(map[string]any); ok {
				pr.usage = TokenUsage{
					Input:      parseFlexibleInt(tu["inputTokens"]),
					Output:     parseFlexibleInt(tu["outputTokens"]),
					CacheRead:  parseFlexibleInt(tu["cacheReadTokens"]),
					CacheWrite: parseFlexibleInt(tu["cacheWriteTokens"]),
					Turns:      1,
				}
				if tc, ok := parseFlexibleFloat(tu["totalCents"]); ok {
					pr.usage.Cost = optCost(tc/100.0, true)
					pr.rank = tc
				}
			}
		} else if raw[0] == '[' {
			// Compact tuple: [conversationId, timestamp, model, chargedCents, [in, out, read, write, totalCents]]
			var arr []any
			if json.Unmarshal(raw, &arr) != nil || len(arr) < 3 {
				continue
			}
			if s, ok := arr[0].(string); ok {
				pr.convID = strings.TrimSpace(s)
			}
			pr.ts = parseUsageTime(arr[1])
			if s, ok := arr[2].(string); ok {
				pr.model = strings.TrimSpace(s)
			}
			if len(arr) >= 4 {
				chargedCents, hasCharged = parseFlexibleFloat(arr[3])
			}
			if len(arr) >= 5 {
				switch tu := arr[4].(type) {
				case map[string]any:
					pr.usage = TokenUsage{
						Input:      parseFlexibleInt(tu["inputTokens"]),
						Output:     parseFlexibleInt(tu["outputTokens"]),
						CacheRead:  parseFlexibleInt(tu["cacheReadTokens"]),
						CacheWrite: parseFlexibleInt(tu["cacheWriteTokens"]),
						Turns:      1,
					}
					if tc, ok := parseFlexibleFloat(tu["totalCents"]); ok {
						pr.usage.Cost = optCost(tc/100.0, true)
						pr.rank = tc
					}
				case []any:
					if len(tu) >= 4 {
						pr.usage = TokenUsage{
							Input:      parseFlexibleInt(tu[0]),
							Output:     parseFlexibleInt(tu[1]),
							CacheRead:  parseFlexibleInt(tu[2]),
							CacheWrite: parseFlexibleInt(tu[3]),
							Turns:      1,
						}
					}
					if len(tu) >= 5 {
						if tc, ok := parseFlexibleFloat(tu[4]); ok {
							pr.usage.Cost = optCost(tc/100.0, true)
							pr.rank = tc
						}
					}
				}
			}
		}
		if pr.ts <= 0 || pr.model == "" {
			continue
		}
		if pr.usage.Cost == nil {
			if hasCharged && chargedCents > 0 {
				pr.usage.Cost = optCost(chargedCents/100.0, true)
			} else if pr.usage.Total() > 0 {
				setCursorEstimate(prices, pr.model, &pr.usage)
			}
		}
		if pr.rank == 0 && hasCharged {
			pr.rank = chargedCents
		}
		if pr.usage.Total() == 0 && (pr.usage.Cost == nil || *pr.usage.Cost == 0) {
			continue
		}
		if pr.usage.Turns == 0 {
			pr.usage.Turns = 1
		}
		parsed = append(parsed, pr)
	}

	// Deduplicate rows with the same usageEventId (keeping highest tokens/cost),
	// mirroring CodexBar's CursorLocalJSONReader.
	byID := map[string]int{}
	keep := make([]bool, len(parsed))
	for i := range parsed {
		keep[i] = true
		id := parsed[i].id
		if id == "" {
			continue
		}
		if prev, exists := byID[id]; exists {
			curTot := parsed[i].usage.Total()
			prevTot := parsed[prev].usage.Total()
			if curTot > prevTot || (curTot == prevTot && parsed[i].rank > parsed[prev].rank) {
				keep[prev] = false
				byID[id] = i
			} else {
				keep[i] = false
			}
		} else {
			byID[id] = i
		}
	}

	occ := map[string]int{}
	var out []cursorCacheRow
	for i, pr := range parsed {
		if !keep[i] {
			continue
		}
		var key, oldKey string
		if pr.id != "" {
			key = "id:" + pr.id
		} else {
			rowKey := func(prefix string, cost *float64) string {
				costMC := int64(0)
				if cost != nil {
					costMC = int64(math.Round(*cost * 100000))
				}
				sig := fmt.Sprintf("%s%s|%d|%s|%d|%d|%d|%d|%d", prefix,
					pr.convID, pr.ts, pr.model,
					pr.usage.Input, pr.usage.Output, pr.usage.CacheRead, pr.usage.CacheWrite, costMC)
				occ[sig]++
				return fnvKey(fmt.Sprintf("%s#%d", strings.TrimPrefix(sig, prefix), occ[sig]))
			}
			// An estimate changes with the price table, so it is not part of the
			// key. Rows counted before that have one with the family's price.
			if pr.usage.Est == nil {
				key = "h:" + rowKey("", pr.usage.Cost)
			} else {
				key = "r:" + rowKey("r:", nil)
				oldKey = "h:" + rowKey("", oldCursorEstimate(prices, pr.model, pr.usage))
			}
		}
		out = append(out, cursorCacheRow{
			DedupeKey: key,
			OldKey:    oldKey,
			ConvID:    pr.convID,
			TS:        pr.ts,
			Model:     pr.model,
			Usage:     pr.usage,
		})
	}
	return out
}

// parseCursorUsageCSVFile decodes Cursor dashboard CSV exports (standard,
// cloud-agent, and legacy layouts).
func parseCursorUsageCSVFile(data []byte, prices *PriceTable) []cursorCacheRow {
	r := csv.NewReader(bytes.NewReader(data))
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	header, err := r.Read()
	if err != nil || len(header) < 6 {
		return nil
	}
	colDate, colModel, colInW, colInWo, colRead, colOut, colCost := -1, -1, -1, -1, -1, -1, -1
	for i, raw := range header {
		h := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(raw, "\ufeff")))
		switch {
		case h == "date":
			colDate = i
		case h == "model":
			colModel = i
		case strings.Contains(h, "w/ cache write") || strings.Contains(h, "with cache write"):
			colInW = i
		case strings.Contains(h, "w/o cache write") || strings.Contains(h, "without cache write"):
			colInWo = i
		case h == "cache read":
			colRead = i
		case h == "output tokens" || h == "output":
			colOut = i
		case h == "cost" || strings.HasPrefix(h, "cost ("):
			colCost = i
		}
	}
	if colDate < 0 || colModel < 0 || colInWo < 0 || colOut < 0 {
		return nil
	}
	colAt := func(rec []string, idx int) string {
		if idx < 0 || idx >= len(rec) {
			return ""
		}
		return strings.TrimSpace(rec[idx])
	}
	occ := map[string]int{}
	var out []cursorCacheRow
	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil || len(rec) == 0 {
			continue
		}
		ts := parseUsageTime(colAt(rec, colDate))
		model := colAt(rec, colModel)
		if ts <= 0 || model == "" {
			continue
		}
		inW := parseSQLiteInt64(strings.ReplaceAll(colAt(rec, colInW), ",", ""))
		inWo := parseSQLiteInt64(strings.ReplaceAll(colAt(rec, colInWo), ",", ""))
		cacheR := parseSQLiteInt64(strings.ReplaceAll(colAt(rec, colRead), ",", ""))
		outTok := parseSQLiteInt64(strings.ReplaceAll(colAt(rec, colOut), ",", ""))
		cacheW := int64(0)
		if inW > inWo {
			cacheW = inW - inWo
		}
		us := TokenUsage{
			Input:      inWo,
			Output:     outTok,
			CacheRead:  cacheR,
			CacheWrite: cacheW,
			Turns:      1,
		}
		if colCost >= 0 {
			cs := strings.TrimPrefix(colAt(rec, colCost), "$")
			if c, ok := parseSQLiteOptFloat(cs); ok {
				us.Cost = optCost(c, true)
			}
		}
		if us.Total() == 0 && (us.Cost == nil || *us.Cost == 0) {
			continue
		}
		if us.Cost == nil {
			setCursorEstimate(prices, model, &us)
		}
		sig := fmt.Sprintf("%d|%s|%d|%d|%d|%d", ts, model, us.Input, us.Output, us.CacheRead, us.CacheWrite)
		occ[sig]++
		out = append(out, cursorCacheRow{
			DedupeKey: "csv:" + fnvKey(fmt.Sprintf("%s#%d", sig, occ[sig])),
			TS:        ts,
			Model:     model,
			Usage:     us,
		})
	}
	return out
}

// ---------------------------------------------------------------- 3. cursor-agent JSONL transcripts

func (u *UsageTracker) scanCursorTranscriptFileLocked(path string, cutoff int64) {
	task, ok := u.prepareFileTaskLocked("cursor-agent", path, cutoff)
	if !ok {
		return
	}
	ctx := task.ctx
	offset := task.offset
	if task.size < offset {
		offset = 0
		ctx = ParseCtx{}
	}
	// Infer session ID and project slug from path:
	// ~/.cursor/projects/<project>/agent-transcripts/<session>.jsonl
	// or ~/.cursor/projects/<project>/agent-transcripts/<session>/<session>.jsonl
	if ctx.Session == "" {
		base := strings.TrimSuffix(filepath.Base(path), ".jsonl")
		if base != "" {
			ctx.Session = base
		}
	}
	if ctx.Cwd == "" {
		dir := filepath.Dir(path)
		if filepath.Base(dir) != "agent-transcripts" {
			dir = filepath.Dir(dir)
		}
		if filepath.Base(dir) == "agent-transcripts" {
			proj := filepath.Base(filepath.Dir(dir))
			if slug := cursorProjectSlugRepo(proj); slug != "" && slug != "unknown" {
				ctx.Cwd = slug
			}
		}
	}

	var out ParseOut
	if task.size > offset {
		f, err := os.Open(task.path)
		if err == nil {
			if _, err := f.Seek(offset, io.SeekStart); err == nil {
				br := getScanBufReader()
				br.Reset(f)
				var scratch []byte
				consumed := offset
				for {
					line, complete, rerr := readLineReuse(br, &scratch)
					if complete {
						consumed += int64(len(line))
						parseCursorAgentLine(line, &ctx, &u.state.Seen, u.prices, &out)
					} else if rerr == io.EOF {
						break
					}
					if rerr != nil {
						break
					}
				}
				putScanBufReader(br)
				offset = consumed
			}
			_ = f.Close()
		}
	}
	u.applyFileScanResultLocked(fileScanResult{task: task, offset: offset, ctx: ctx, out: out}, cutoff)
}

func scanCursorFlexInt(s *jsonFilterScanner) int64 {
	s.skipWS()
	if s.i >= len(s.b) {
		s.failed = true
		return 0
	}
	if s.b[s.i] == '"' {
		return parseSQLiteInt64(scanReadString(s))
	}
	return s.readInt64()
}

func scanCursorFlexFloat(s *jsonFilterScanner) (float64, bool) {
	s.skipWS()
	if s.i >= len(s.b) {
		s.failed = true
		return 0, false
	}
	if s.b[s.i] == '"' {
		str := strings.TrimPrefix(strings.TrimSpace(scanReadString(s)), "$")
		return parseSQLiteOptFloat(str)
	}
	f, ok := s.readFloat64()
	if !ok || f < 0 {
		return 0, false
	}
	return f, true
}

type cursorScannedUsage struct {
	input, inputSnake                 int64
	output, outputSnake               int64
	cacheR, cacheRSnake, cacheRAnth   int64
	cacheW, cacheWSnake, cacheWCreate int64
	cacheWAnth                        int64
	reason, reasonSnake               int64
	thought, thinking                 int64
	totalCents                        float64
	hasTotalCents                     bool
	costInCents                       float64
	hasCostInCents                    bool
	costUsd                           float64
	hasCostUsd                        bool
	cost                              float64
	hasCost                           bool
	present                           bool
}

func (u *cursorScannedUsage) toTokenUsage() TokenUsage {
	us := TokenUsage{
		Input:      firstPositiveInt64(u.input, u.inputSnake),
		Output:     firstPositiveInt64(u.output, u.outputSnake),
		CacheRead:  firstPositiveInt64(u.cacheR, u.cacheRSnake, u.cacheRAnth),
		CacheWrite: firstPositiveInt64(u.cacheW, u.cacheWSnake, u.cacheWCreate, u.cacheWAnth),
		Reasoning:  firstPositiveInt64(u.reason, u.reasonSnake, u.thought, u.thinking),
		Turns:      1,
	}
	switch {
	case u.hasTotalCents && u.totalCents > 0:
		us.Cost = optCost(u.totalCents/100.0, true)
	case u.hasCostInCents && u.costInCents > 0:
		us.Cost = optCost(u.costInCents/100.0, true)
	case u.hasCostUsd && u.costUsd > 0:
		us.Cost = optCost(u.costUsd, true)
	case u.hasCost && u.cost > 0:
		us.Cost = optCost(u.cost, true)
	}
	return us
}

func scanCursorUsageField(key []byte, s *jsonFilterScanner, u *cursorScannedUsage) bool {
	switch string(key) {
	case "inputTokens":
		u.input = scanCursorFlexInt(s)
		u.present = true
		return true
	case "input_tokens":
		u.inputSnake = scanCursorFlexInt(s)
		u.present = true
		return true
	case "outputTokens":
		u.output = scanCursorFlexInt(s)
		u.present = true
		return true
	case "output_tokens":
		u.outputSnake = scanCursorFlexInt(s)
		u.present = true
		return true
	case "cacheReadTokens":
		u.cacheR = scanCursorFlexInt(s)
		return true
	case "cache_read_tokens":
		u.cacheRSnake = scanCursorFlexInt(s)
		return true
	case "cache_read_input_tokens":
		u.cacheRAnth = scanCursorFlexInt(s)
		return true
	case "cacheWriteTokens":
		u.cacheW = scanCursorFlexInt(s)
		return true
	case "cache_write_tokens":
		u.cacheWSnake = scanCursorFlexInt(s)
		return true
	case "cacheCreationTokens":
		u.cacheWCreate = scanCursorFlexInt(s)
		return true
	case "cache_creation_input_tokens":
		u.cacheWAnth = scanCursorFlexInt(s)
		return true
	case "reasoningTokens":
		u.reason = scanCursorFlexInt(s)
		return true
	case "reasoning_tokens":
		u.reasonSnake = scanCursorFlexInt(s)
		return true
	case "thoughtTokens":
		u.thought = scanCursorFlexInt(s)
		return true
	case "thinking_tokens":
		u.thinking = scanCursorFlexInt(s)
		return true
	case "totalCents":
		u.totalCents, u.hasTotalCents = scanCursorFlexFloat(s)
		return true
	case "costInCents":
		u.costInCents, u.hasCostInCents = scanCursorFlexFloat(s)
		return true
	case "costUsd":
		u.costUsd, u.hasCostUsd = scanCursorFlexFloat(s)
		return true
	case "cost":
		u.cost, u.hasCost = scanCursorFlexFloat(s)
		return true
	default:
		return false
	}
}

func scanCursorUsageObj(s *jsonFilterScanner, depth int) (cursorScannedUsage, bool) {
	var u cursorScannedUsage
	ok := s.scanSubObject(depth, func(k []byte, s *jsonFilterScanner) bool {
		return scanCursorUsageField(k, s, &u)
	})
	return u, ok
}

// parseCursorAgentLine parses one JSONL line from a Cursor Agent transcript
// using zero-map streaming scanning so multi-megabyte content blobs are skipped
// at raw byte speed. Never fabricates token counts: only emits a UsageEvent
// when real token counts or cost fields are present on the line.
func parseCursorAgentLine(line []byte, ctx *ParseCtx, seen *SeenResponses, prices *PriceTable, out *ParseOut) {
	line = bytes.TrimSpace(line)
	if len(line) < 2 || line[0] != '{' {
		return
	}

	var (
		sessionID, convSnake, convCamel string
		cwd, workspace, title           string
		role, typ                       string
		stopReason, msgStopReason       string
		tsTimestamp, tsCreatedAt, tsSnk int64
		modelTop, msgModel, infoModel   string
		genSnake, genCamel, reqID, mID  string

		// Usage candidates ranked in exact priority order matching extractCursorUsageMap:
		// 0: tokenUsage, 1: token_usage, 2: tokenCount, 3: usage, 4: message.usage, 5: message.tokenUsage
		usageSlots [6]cursorScannedUsage
		usageHas   [6]bool
		topUsage   cursorScannedUsage
	)

	ok := scanJSONObject(line, func(k []byte, s *jsonFilterScanner) bool {
		switch string(k) {
		case "sessionId":
			sessionID = scanReadString(s)
			return true
		case "conversation_id":
			convSnake = scanReadString(s)
			return true
		case "conversationId":
			convCamel = scanReadString(s)
			return true
		case "cwd":
			cwd = scanReadString(s)
			return true
		case "workspace":
			workspace = scanReadString(s)
			return true
		case "title":
			title = scanReadString(s)
			return true
		case "role":
			role = scanReadString(s)
			return true
		case "type":
			typ = scanReadString(s)
			return true
		case "stop_reason":
			stopReason = scanReadString(s)
			return true
		case "timestamp":
			tsTimestamp = s.readTimestamp()
			return true
		case "createdAt":
			tsCreatedAt = s.readTimestamp()
			return true
		case "created_at":
			tsSnk = s.readTimestamp()
			return true
		case "model":
			modelTop = scanReadString(s)
			return true
		case "modelInfo":
			s.scanSubObject(1, func(mk []byte, s *jsonFilterScanner) bool {
				if string(mk) == "modelName" {
					infoModel = scanReadString(s)
					return true
				}
				return false
			})
			return true
		case "generation_id":
			genSnake = scanReadString(s)
			return true
		case "generationId":
			genCamel = scanReadString(s)
			return true
		case "requestId":
			reqID = scanReadString(s)
			return true
		case "tokenUsage":
			if u, ok := scanCursorUsageObj(s, 1); ok {
				usageSlots[0], usageHas[0] = u, true
			}
			return true
		case "token_usage":
			if u, ok := scanCursorUsageObj(s, 1); ok {
				usageSlots[1], usageHas[1] = u, true
			}
			return true
		case "tokenCount":
			if u, ok := scanCursorUsageObj(s, 1); ok {
				usageSlots[2], usageHas[2] = u, true
			}
			return true
		case "usage":
			if u, ok := scanCursorUsageObj(s, 1); ok {
				usageSlots[3], usageHas[3] = u, true
			}
			return true
		case "message":
			s.scanSubObject(1, func(mk []byte, s *jsonFilterScanner) bool {
				switch string(mk) {
				case "id":
					mID = scanReadString(s)
					return true
				case "model":
					msgModel = scanReadString(s)
					return true
				case "stop_reason":
					msgStopReason = scanReadString(s)
					return true
				case "usage":
					if u, ok := scanCursorUsageObj(s, 2); ok {
						usageSlots[4], usageHas[4] = u, true
					}
					return true
				case "tokenUsage":
					if u, ok := scanCursorUsageObj(s, 2); ok {
						usageSlots[5], usageHas[5] = u, true
					}
					return true
				default:
					return false
				}
			})
			return true
		default:
			return scanCursorUsageField(k, s, &topUsage)
		}
	})
	if !ok {
		return
	}

	setNonEmpty(&ctx.Session, firstNonEmpty(sessionID, firstNonEmpty(convSnake, convCamel)))
	setNonEmpty(&ctx.Cwd, firstNonEmpty(cwd, workspace))
	setNonEmpty(&ctx.Title, title)

	r := strings.ToLower(strings.TrimSpace(role))
	if r == "" {
		r = strings.ToLower(strings.TrimSpace(typ))
	}
	switch r {
	case "user":
		ctx.TurnOpen = true
	case "assistant":
		stop := stopReason
		if stop == "" {
			stop = msgStopReason
		}
		if stop == "tool_use" || stop == "tool_calls" {
			ctx.TurnOpen = true
		} else if stop != "" {
			ctx.TurnOpen = false
		}
	}

	ts := tsTimestamp
	if ts == 0 {
		ts = tsCreatedAt
	}
	if ts == 0 {
		ts = tsSnk
	}
	updateSpan(ctx, ts)

	model := firstNonEmpty(modelTop, firstNonEmpty(msgModel, infoModel))
	setNonEmpty(&ctx.Model, model)

	var picked *cursorScannedUsage
	for i := range usageHas {
		if usageHas[i] {
			picked = &usageSlots[i]
			break
		}
	}
	if picked == nil && topUsage.present {
		picked = &topUsage
	}
	if picked == nil {
		return
	}
	us := picked.toTokenUsage()
	if us.Total() == 0 && (us.Cost == nil || *us.Cost == 0) {
		return
	}

	dedupeID := firstNonEmpty(genSnake, firstNonEmpty(genCamel, firstNonEmpty(reqID, mID)))
	if dedupeID != "" {
		key := "cursor-agent:" + ctx.Session + "/" + dedupeID
		if contains(ctx.LastIDs, key) {
			return
		}
		ctx.LastIDs = append(ctx.LastIDs, key)
		if len(ctx.LastIDs) > 8 {
			ctx.LastIDs = ctx.LastIDs[len(ctx.LastIDs)-8:]
		}
		if seen != nil && !seen.First(key, ts) {
			return
		}
	}

	if us.Cost == nil {
		setCursorEstimate(prices, firstNonEmpty(model, ctx.Model), &us)
	}
	emitUsage(ctx, out, ts, model, us)
}

func extractCursorUsageMap(v map[string]any) map[string]any {
	for _, path := range [][]string{
		{"tokenUsage"},
		{"token_usage"},
		{"tokenCount"},
		{"usage"},
		{"message", "usage"},
		{"message", "tokenUsage"},
	} {
		if m, ok := mapAt(v, path...).(map[string]any); ok {
			return m
		}
	}
	if v["input_tokens"] != nil || v["output_tokens"] != nil || v["inputTokens"] != nil || v["outputTokens"] != nil {
		return v
	}
	return nil
}

func parseCursorUsageObj(uObj map[string]any) TokenUsage {
	firstInt := func(keys ...string) int64 {
		for _, k := range keys {
			if n := parseFlexibleInt(uObj[k]); n > 0 {
				return n
			}
		}
		return 0
	}
	us := TokenUsage{
		Input:      firstInt("inputTokens", "input_tokens"),
		Output:     firstInt("outputTokens", "output_tokens"),
		CacheRead:  firstInt("cacheReadTokens", "cache_read_tokens", "cache_read_input_tokens"),
		CacheWrite: firstInt("cacheWriteTokens", "cache_write_tokens", "cacheCreationTokens", "cache_creation_input_tokens"),
		Reasoning:  firstInt("reasoningTokens", "reasoning_tokens", "thoughtTokens", "thinking_tokens"),
		Turns:      1,
	}
	if c, ok := parseFlexibleFloat(uObj["totalCents"]); ok && c > 0 {
		us.Cost = optCost(c/100.0, true)
	} else if c, ok := parseFlexibleFloat(uObj["costInCents"]); ok && c > 0 {
		us.Cost = optCost(c/100.0, true)
	} else if c, ok := parseFlexibleFloat(uObj["costUsd"]); ok && c > 0 {
		us.Cost = optCost(c, true)
	} else if c, ok := parseFlexibleFloat(uObj["cost"]); ok && c > 0 {
		us.Cost = optCost(c, true)
	}
	return us
}

// ---------------------------------------------------------------- 4. cursor-agent store.db

const (
	cursorStoreProbeSQL = "SELECT name FROM sqlite_master WHERE type = 'table' AND name IN ('meta','blobs');"
	cursorStoreMetaSQL  = "SELECT value FROM meta WHERE key = '0' LIMIT 1;"
	cursorStoreBlobsSQL = `SELECT id, replace(replace(CAST(data AS TEXT), char(30), ' '), char(31), ' ') FROM blobs
		WHERE json_valid(CAST(data AS TEXT)) AND (
			instr(CAST(data AS TEXT), 'inputTokens') > 0 OR
			instr(CAST(data AS TEXT), 'input_tokens') > 0 OR
			instr(CAST(data AS TEXT), 'outputTokens') > 0 OR
			instr(CAST(data AS TEXT), 'output_tokens') > 0 OR
			instr(CAST(data AS TEXT), 'totalCents') > 0
		);`
)

func (u *UsageTracker) scanCursorChatStoreLocked(dbPath string, cutoff int64) {
	info, err := os.Stat(dbPath)
	if err != nil || info.IsDir() {
		return
	}
	var walSize, walMtime int64
	if wi, err := os.Stat(dbPath + "-wal"); err == nil {
		walSize, walMtime = wi.Size(), wi.ModTime().UnixNano()
	}
	stateKey := "cursor-agent:" + dbPath
	st := u.state.OpenCode[stateKey]
	if st != nil && st.DBSize == info.Size() && st.DBMtime == info.ModTime().UnixNano() &&
		st.WALSize == walSize && st.WALMtime == walMtime {
		return
	}
	probeRaw, err := runCursorSQLite(dbPath, cursorStoreProbeSQL)
	if err != nil {
		return
	}
	hasMeta, hasBlobs := false, false
	for _, r := range splitSQLiteASCII(probeRaw) {
		if len(r) == 0 {
			continue
		}
		switch strings.TrimSpace(r[0]) {
		case "meta":
			hasMeta = true
		case "blobs":
			hasBlobs = true
		}
	}
	if !hasBlobs {
		return
	}
	if st == nil {
		st = &OpenCodeState{RecentIDs: map[string]int64{}}
		u.state.OpenCode[stateKey] = st
	}
	if st.RecentIDs == nil {
		st.RecentIDs = map[string]int64{}
	}

	var defaultModel, defaultCwd string
	var defaultTS int64
	if hasMeta {
		if raw, err := runCursorSQLite(dbPath, cursorStoreMetaSQL); err == nil {
			for _, r := range splitSQLiteASCII(raw) {
				if len(r) == 0 {
					continue
				}
				metaText := strings.TrimSpace(r[0])
				var metaBytes []byte
				if strings.HasPrefix(metaText, "{") {
					metaBytes = []byte(metaText)
				} else if decoded, derr := hex.DecodeString(metaText); derr == nil {
					metaBytes = decoded
				}
				var m map[string]any
				if len(metaBytes) > 0 && json.Unmarshal(metaBytes, &m) == nil {
					defaultModel = firstNonEmpty(strAt(m, "lastUsedModel"), strAt(m, "model"))
					defaultCwd = firstNonEmpty(strAt(m, "cwd"), strAt(m, "workspacePath"))
					defaultTS = parseUsageTime(m["createdAt"])
				}
			}
		}
	}

	if raw, err := runCursorSQLite(dbPath, cursorStoreBlobsSQL); err == nil {
		for _, r := range splitSQLiteASCII(raw) {
			if len(r) < 2 {
				continue
			}
			blobID := strings.TrimSpace(r[0])
			if blobID == "" {
				continue
			}
			if _, done := st.RecentIDs[blobID]; done {
				continue
			}
			var v map[string]any
			if json.Unmarshal([]byte(r[1]), &v) != nil {
				continue
			}
			uObj := extractCursorUsageMap(v)
			if uObj == nil {
				continue
			}
			us := parseCursorUsageObj(uObj)
			if us.Total() == 0 && (us.Cost == nil || *us.Cost == 0) {
				continue
			}
			model := firstNonEmpty(strAt(v, "model"), firstNonEmpty(strAt(v, "message", "model"), defaultModel))
			if us.Cost == nil {
				setCursorEstimate(u.prices, model, &us)
			}
			ts := parseUsageTime(v["timestamp"])
			if ts == 0 {
				ts = parseUsageTime(v["createdAt"])
			}
			if ts == 0 {
				ts = defaultTS
			}
			if ts == 0 {
				ts = info.ModTime().Unix()
			}
			st.RecentIDs[blobID] = ts
			if ts >= cutoff {
				u.addBucketLocked(ts, "cursor-agent", model, repoLabel(defaultCwd), us)
			}
		}
	}

	for k, ts := range st.RecentIDs {
		if ts > 0 && ts < cutoff {
			delete(st.RecentIDs, k)
		}
	}
	st.DBSize = info.Size()
	st.DBMtime = info.ModTime().UnixNano()
	st.WALSize = walSize
	st.WALMtime = walMtime
	u.dirty = true
}

// ---------------------------------------------------------------- optional quota

type cursorLocalAuthInfo struct {
	Email              string
	Plan               string
	SubscriptionStatus string
	UserID             string
	AccessToken        string // NEVER printed, logged, or persisted
	TokenEncrypted     bool
	TokenExpired       bool
}

func parseCursorJWTPayload(token string) (userID, email string, exp int64, ok bool) {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) < 2 {
		return "", "", 0, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", "", 0, false
	}
	var payload struct {
		Sub   string  `json:"sub"`
		Email string  `json:"email"`
		Exp   float64 `json:"exp"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return "", "", 0, false
	}
	sub := strings.TrimSpace(payload.Sub)
	if i := strings.LastIndexByte(sub, '|'); i >= 0 {
		sub = sub[i+1:]
	}
	if sub == "" {
		return "", "", 0, false
	}
	for i := 0; i < len(sub); i++ {
		c := sub[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-') {
			return "", "", 0, false
		}
	}
	return sub, strings.TrimSpace(payload.Email), int64(payload.Exp), true
}

// readCursorLocalAuth reads non-secret local account metadata and any local
// plaintext JWT (never triggering OS Keychain prompts or reading browser
// cookies, and never logging/printing tokens).
func readCursorLocalAuth(home string, now int64) cursorLocalAuthInfo {
	if home == "" {
		home = homeDir()
	}
	var info cursorLocalAuthInfo

	tryToken := func(tok string) {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			return
		}
		if strings.HasPrefix(tok, "cursor-safe-storage:") {
			info.TokenEncrypted = true
			return
		}
		uid, email, exp, ok := parseCursorJWTPayload(tok)
		if !ok {
			return
		}
		if info.Email == "" && email != "" {
			info.Email = email
		}
		if exp > 0 && exp <= now+60 {
			info.TokenExpired = true
			return
		}
		if info.AccessToken == "" {
			info.UserID = uid
			info.AccessToken = tok
		}
	}

	// 1. cursor-agent CLI auth file (~/.config/cursor/auth.json).
	if data, err := os.ReadFile(cursorAgentAuthPath(home)); err == nil {
		var doc struct {
			AccessToken string `json:"accessToken"`
		}
		if json.Unmarshal(data, &doc) == nil {
			tryToken(doc.AccessToken)
		}
	}

	// 2. Cursor IDE state.vscdb ItemTable metadata + optional plaintext token.
	const authSQL = "SELECT key, CAST(value AS TEXT) FROM ItemTable WHERE key IN (" +
		"'cursorAuth/cachedEmail','cursorAuth/stripeMembershipType','cursorAuth/stripeSubscriptionStatus','cursorAuth/accessToken');"
	for _, dbPath := range cursorStateDBPaths(home) {
		raw, err := runCursorSQLite(dbPath, authSQL)
		if err != nil {
			continue
		}
		for _, r := range splitSQLiteASCII(raw) {
			if len(r) < 2 {
				continue
			}
			k := strings.TrimSpace(r[0])
			v := strings.TrimSpace(r[1])
			switch k {
			case "cursorAuth/cachedEmail":
				if info.Email == "" {
					info.Email = v
				}
			case "cursorAuth/stripeMembershipType":
				if info.Plan == "" {
					info.Plan = v
				}
			case "cursorAuth/stripeSubscriptionStatus":
				if info.SubscriptionStatus == "" {
					info.SubscriptionStatus = v
				}
			case "cursorAuth/accessToken":
				tryToken(v)
			}
		}
		// Optional fallback for plan from sibling molten/account-plan.json.
		if info.Plan == "" {
			cursorRoot := filepath.Dir(filepath.Dir(filepath.Dir(dbPath)))
			if pdata, err := os.ReadFile(filepath.Join(cursorRoot, "molten", "account-plan.json")); err == nil {
				var mp struct {
					Type string `json:"type"`
				}
				if json.Unmarshal(pdata, &mp) == nil && strings.TrimSpace(mp.Type) != "" {
					info.Plan = strings.TrimSpace(mp.Type)
				}
			}
		}
	}
	return info
}

var cursorUsageSummaryEndpoint = "https://cursor.com/api/usage-summary"

func fetchCursorUsageSummary(userID, token string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), quotaProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cursorUsageSummaryEndpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Cookie", fmt.Sprintf("WorkosCursorSessionToken=%s%%3A%%3A%s", userID, token))
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "agent-coord")
	resp, err := authHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return body, nil
}

// parseCursorUsageSummaryJSON decodes Cursor's /api/usage-summary payload into
// AccountQuota windows and payable/on-demand metadata.
func parseCursorUsageSummaryJSON(raw []byte, q *AccountQuota) bool {
	type centsBlock struct {
		Enabled          *bool    `json:"enabled"`
		Used             *float64 `json:"used"`
		Limit            *float64 `json:"limit"`
		Remaining        *float64 `json:"remaining"`
		AutoPercentUsed  *float64 `json:"autoPercentUsed"`
		APIPercentUsed   *float64 `json:"apiPercentUsed"`
		TotalPercentUsed *float64 `json:"totalPercentUsed"`
	}
	var doc struct {
		BillingCycleStart string `json:"billingCycleStart"`
		BillingCycleEnd   string `json:"billingCycleEnd"`
		MembershipType    string `json:"membershipType"`
		IndividualUsage   *struct {
			Plan     *centsBlock `json:"plan"`
			OnDemand *centsBlock `json:"onDemand"`
			Overall  *centsBlock `json:"overall"`
		} `json:"individualUsage"`
		TeamUsage *struct {
			OnDemand *centsBlock `json:"onDemand"`
			Pooled   *centsBlock `json:"pooled"`
		} `json:"teamUsage"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return false
	}
	if doc.MembershipType != "" {
		q.Plan = doc.MembershipType
	}
	startTS := parseUsageTime(doc.BillingCycleStart)
	endTS := parseUsageTime(doc.BillingCycleEnd)
	winSec := int64(30 * 86400)
	if startTS > 0 && endTS > startTS {
		winSec = endTS - startTS
	}

	var planPct *float64
	var planDetail string
	var autoPct, apiPct *float64

	if doc.IndividualUsage != nil && doc.IndividualUsage.Plan != nil {
		p := doc.IndividualUsage.Plan
		if p.AutoPercentUsed != nil {
			v := clamp(*p.AutoPercentUsed, 0, 100)
			autoPct = &v
		}
		if p.APIPercentUsed != nil {
			v := clamp(*p.APIPercentUsed, 0, 100)
			apiPct = &v
		}
		switch {
		case p.TotalPercentUsed != nil:
			v := clamp(*p.TotalPercentUsed, 0, 100)
			planPct = &v
		case p.Used != nil && p.Limit != nil && *p.Limit > 0:
			v := clamp((*p.Used / *p.Limit)*100.0, 0, 100)
			planPct = &v
		case autoPct != nil && apiPct != nil:
			v := clamp((*autoPct+*apiPct)/2.0, 0, 100)
			planPct = &v
		case apiPct != nil:
			planPct = apiPct
		case autoPct != nil:
			planPct = autoPct
		}
		if p.Used != nil && p.Limit != nil && *p.Limit > 0 {
			planDetail = fmt.Sprintf("$%.2f / $%.2f", *p.Used/100.0, *p.Limit/100.0)
		}
	}
	if planPct == nil && doc.IndividualUsage != nil && doc.IndividualUsage.Overall != nil {
		o := doc.IndividualUsage.Overall
		if o.Used != nil && o.Limit != nil && *o.Limit > 0 {
			v := clamp((*o.Used / *o.Limit)*100.0, 0, 100)
			planPct = &v
			planDetail = fmt.Sprintf("$%.2f / $%.2f", *o.Used/100.0, *o.Limit/100.0)
		}
	}
	if planPct == nil && doc.TeamUsage != nil && doc.TeamUsage.Pooled != nil {
		t := doc.TeamUsage.Pooled
		if t.Used != nil && t.Limit != nil && *t.Limit > 0 {
			v := clamp((*t.Used / *t.Limit)*100.0, 0, 100)
			planPct = &v
			planDetail = fmt.Sprintf("team pool $%.2f / $%.2f", *t.Used/100.0, *t.Limit/100.0)
		}
	}

	if planPct != nil {
		used := round(*planPct, 1)
		q.Windows = append(q.Windows, QuotaWindow{
			Name:      "monthly",
			Remaining: round(100-used, 1),
			Used:      used,
			WindowSec: winSec,
			ResetsAt:  endTS,
			ResetText: doc.BillingCycleEnd,
			Detail:    planDetail,
		})
	}
	if autoPct != nil {
		used := round(*autoPct, 1)
		q.Windows = append(q.Windows, QuotaWindow{
			Group:     "auto",
			Name:      "monthly",
			Remaining: round(100-used, 1),
			Used:      used,
			WindowSec: winSec,
			ResetsAt:  endTS,
			ResetText: doc.BillingCycleEnd,
		})
	}
	if apiPct != nil {
		used := round(*apiPct, 1)
		q.Windows = append(q.Windows, QuotaWindow{
			Group:     "api",
			Name:      "monthly",
			Remaining: round(100-used, 1),
			Used:      used,
			WindowSec: winSec,
			ResetsAt:  endTS,
			ResetText: doc.BillingCycleEnd,
		})
	}

	var od *centsBlock
	if doc.IndividualUsage != nil && doc.IndividualUsage.OnDemand != nil {
		od = doc.IndividualUsage.OnDemand
	} else if doc.TeamUsage != nil && doc.TeamUsage.OnDemand != nil {
		od = doc.TeamUsage.OnDemand
	}
	if od != nil && (od.Enabled != nil || od.Used != nil || od.Limit != nil) {
		enabled := od.Enabled == nil || *od.Enabled
		usedUSD := 0.0
		if od.Used != nil && *od.Used > 0 {
			usedUSD = round(*od.Used/100.0, 2)
		}
		p := &QuotaPayable{
			Enabled:  enabled,
			Mode:     "off",
			Currency: "USD",
			UsedUSD:  usedUSD,
		}
		if enabled {
			if od.Limit != nil && *od.Limit > 0 {
				lim := round(*od.Limit/100.0, 2)
				p.LimitUSD = &lim
				p.Mode = "capped"
				p.SpendLimitReached = usedUSD >= lim
				p.Summary = fmt.Sprintf("on-demand $%.2f / $%.2f", usedUSD, lim)
			} else {
				p.Mode = "unlimited"
				p.Summary = fmt.Sprintf("on-demand $%.2f used", usedUSD)
			}
		} else {
			p.Summary = "on-demand off"
		}
		q.Payable = p
	}
	return len(q.Windows) > 0 || q.Plan != ""
}

// fetchCursorQuota probes Cursor's subscription quota using local non-browser
// credentials (plaintext JWT from cursor-agent auth.json or state.vscdb), and
// falls back cleanly to local non-secret state.vscdb metadata when the desktop
// token is OS-encrypted or live API access is unavailable.
func fetchCursorQuota(name string, cfg *QuotaAccountConfig, now int64) AccountQuota {
	q := AccountQuota{Name: name, Provider: "cursor", Source: "local-auth", FetchedAt: now}
	home := homeDir()
	if cfg != nil && cfg.ConfigDir != "" {
		home = cfg.ConfigDir
	}
	auth := readCursorLocalAuth(home, now)
	if auth.Email != "" {
		q.Account = auth.Email
	}
	if auth.Plan != "" {
		q.Plan = auth.Plan
	}

	if auth.AccessToken != "" && auth.UserID != "" && quotaCursorAPI != nil {
		body, err := quotaCursorAPI(auth.UserID, auth.AccessToken)
		if err == nil && parseCursorUsageSummaryJSON(body, &q) {
			classifyQuota(&q)
			return q
		}
		if err != nil {
			q.Note = fmt.Sprintf("live cursor usage-summary failed: %v", err)
		}
	}

	if auth.Email != "" || auth.Plan != "" {
		q.Source = "local-state"
		if q.Note == "" {
			switch {
			case auth.TokenEncrypted:
				q.Note = "local Cursor token is OS-encrypted; live quota requires plaintext cursor-agent auth"
			case auth.TokenExpired:
				q.Note = "local Cursor access token expired"
			default:
				q.Note = "local Cursor account metadata only (no plaintext access token)"
			}
		}
		if auth.SubscriptionStatus != "" {
			q.Note += " (subscription: " + auth.SubscriptionStatus + ")"
		}
		classifyQuota(&q)
		return q
	}

	q.Error = "cursor auth not found"
	classifyQuota(&q)
	return q
}
