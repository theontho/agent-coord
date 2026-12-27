package meter

// Incremental token, cost, and local plan-limit tracking for Desktop IDE / App
// coding-agent surfaces not already covered by CLI session directories:
//
//  1. Claude Desktop (~/Library/Application Support/Claude, ~/.config/Claude,
//     %APPDATA%\Claude):
//     - Cowork (local-agent-mode-sessions/<acct>/<org>/[agent/]<session>/):
//       parses embedded .claude/projects/*/*.jsonl (and subagents/*.jsonl)
//       plus audit.jsonl (which wraps Claude SDK events with _audit_timestamp).
//       Uses the same message.id/requestId SeenResponses dedup key as Claude
//       Code CLI so overlapping responses across ~/.claude/projects, Cowork
//       .claude/projects, and audit.jsonl are never double-counted.
//     - plan-usage-history.json (v1 & v2): extracts the latest local Claude
//       subscription utilization windows (5h, weekly, weekly-sonnet, etc.)
//       into UsageState.Limits without polluting tracked session files.
//     - Note: Claude Desktop's Code tab (claude-code-sessions/*.json) only
//       stores metadata pointers whose actual JSONL transcripts already live in
//       ~/.claude/projects/ (already scanned by UsageTracker).
//
//  2. Antigravity Desktop / IDE (~/.gemini/antigravity/brain and
//     ~/.gemini/antigravity-ide/brain):
//     - Discovers transcript_full.jsonl files if/when present under either
//       desktop brain directory, deduplicating by conversation UUID against
//       ~/.gemini/antigravity-cli/brain and between antigravity /
//       antigravity-ide (which mirror conversation directories).
//     - Note: conversations/*.pb and implicit/*.pb are encrypted binary blobs
//       (~7.96 bits/byte entropy, no plaintext protobuf), overview.txt logs
//       record no token counts, and state.vscdb holds only summaries/model
//       capabilities — none of those are parsed or fabricated.
//
//  3. Codex Desktop (~/Library/Application Support/Codex):
//     - Contains only Chromium/Electron browser caches; all native Codex
//       Desktop sessions (originator="Codex Desktop") already write standard
//       rollout JSONL files to ~/.codex/sessions/YYYY/MM/DD/rollout-*.jsonl
//       (covered by UsageTracker), and ~/.codex/state_5.sqlite /
//       thread_history_1.sqlite index those exact same rollout files. Not
//       re-scanned here to avoid double-counting.
//
// Wiring into UsageTracker.Scan (usage.go):
//   Call u.scanDesktopAppsLocked(cutoff) right after step 2 (file + OpenCode
//   scanning) and before step 3 (pruning & saveLocked).

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	maxDesktopMetaBytes   = 256 * 1024
	maxPlanUsageHistBytes = 4 * 1024 * 1024
)

// claudeDesktopLimitNames maps Claude Desktop plan-usage-history.json short
// window codes (from Claude.app) to canonical agent-coord quota window names.
var claudeDesktopLimitNames = map[string]string{
	"fh": "5h",
	"sd": "weekly",
	"sn": "weekly-sonnet",
	"so": "weekly-opus",
	"cw": "weekly-cowork",
	"oa": "weekly-oauth-apps",
	"om": "weekly-omelette",
	"op": "omelette-promotional",
}

type desktopScanTask struct {
	fileScanTask
	isCowork      bool
	isCoworkAudit bool
}

// scanDesktopAppsLocked incrementally scans Desktop IDE / App session logs and
// local plan-usage snapshots not covered by CLI logPatterns. Caller must hold
// u.mu.
func (u *UsageTracker) scanDesktopAppsLocked(cutoff int64) {
	u.ensureLoaded()

	claudeDirs := desktopClaudeDataDirs(u.opts.HomeDir)

	var tasks []desktopScanTask
	seenPaths := map[string]bool{}

	// 1. Claude Desktop Cowork: scan .claude/projects transcripts BEFORE
	//    audit.jsonl so richer project transcripts win SeenResponses dedup.
	projFiles, auditFiles := discoverClaudeCoworkFiles(claudeDirs)
	for _, p := range projFiles {
		cp := filepath.Clean(p)
		if seenPaths[cp] {
			continue
		}
		seenPaths[cp] = true
		if task, ok := u.prepareFileTaskLocked("claude", p, cutoff); ok {
			tasks = append(tasks, desktopScanTask{fileScanTask: task, isCowork: true})
		}
	}
	for _, p := range auditFiles {
		cp := filepath.Clean(p)
		if seenPaths[cp] {
			continue
		}
		seenPaths[cp] = true
		if task, ok := u.prepareFileTaskLocked("claude", p, cutoff); ok {
			tasks = append(tasks, desktopScanTask{fileScanTask: task, isCowork: true, isCoworkAudit: true})
		}
	}

	// 2. Antigravity Desktop / IDE transcript_full.jsonl (deduped by
	//    conversation UUID across antigravity-cli, antigravity, antigravity-ide).
	for _, p := range discoverAgyDesktopFiles(u.opts.HomeDir, u.state.Files) {
		if task, ok := u.prepareFileTaskLocked("agy", p, cutoff); ok {
			tasks = append(tasks, desktopScanTask{fileScanTask: task})
		}
	}

	// 3. Execute changed desktop log tasks (preserving deterministic order so
	//    Cowork .claude/projects always merge ahead of audit.jsonl).
	if len(tasks) == 1 {
		br := bufio.NewReaderSize(nil, scanBufSize)
		var scratch []byte
		res := executeDesktopScanTask(tasks[0], u.prices, &u.state.Seen, br, &scratch)
		u.applyFileScanResultLocked(res, cutoff)
	} else if len(tasks) > 1 {
		results := make([]fileScanResult, len(tasks))
		workers := min(len(tasks), max(2, runtime.NumCPU()))
		var next atomic.Int64
		var wg sync.WaitGroup
		wg.Add(workers)
		for w := 0; w < workers; w++ {
			go func() {
				defer restoreTerminalOnPanic()
				defer wg.Done()
				br := bufio.NewReaderSize(nil, scanBufSize)
				var scratch []byte
				for {
					idx := int(next.Add(1) - 1)
					if idx >= len(tasks) {
						return
					}
					results[idx] = executeDesktopScanTask(tasks[idx], u.prices, nil, br, &scratch)
				}
			}()
		}
		wg.Wait()
		for _, res := range results {
			u.applyFileScanResultLocked(res, cutoff)
		}
	}

	// 4. Claude Desktop local plan-usage-history.json (subscription utilization
	//    windows into UsageState.Limits).
	u.scanClaudeDesktopLimitsLocked(claudeDirs, cutoff)
}

func executeDesktopScanTask(task desktopScanTask, prices *PriceTable, seen *SeenResponses, br *bufio.Reader, scratch *[]byte) fileScanResult {
	var res fileScanResult
	if task.isCoworkAudit {
		res = executeClaudeAuditScanTask(task.fileScanTask, prices, seen, br, scratch)
	} else {
		res = executeFileScanTask(task.fileScanTask, prices, seen, br, scratch)
	}
	if task.isCowork {
		enrichClaudeCoworkMeta(task.path, &res.ctx)
	}
	return res
}

// ---------------------------------------------------------------- discovery

// desktopClaudeDataDirs returns existing Claude Desktop userData directories
// for the given homeDir across macOS, Linux, and Windows layouts. Environment
// overrides (XDG_CONFIG_HOME, APPDATA) are consulted only when homeDir matches
// the process user's home so unit tests with temp HomeDir remain hermetic.
func desktopClaudeDataDirs(h string) []string {
	if h == "" {
		return nil
	}
	candidates := []string{
		filepath.Join(h, "Library", "Application Support", "Claude"),
		filepath.Join(h, ".config", "Claude"),
		filepath.Join(h, "AppData", "Roaming", "Claude"),
	}
	if filepath.Clean(h) == filepath.Clean(homeDir()) {
		if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
			candidates = append(candidates, filepath.Join(expandUser(xdg), "Claude"))
		}
		if appData := strings.TrimSpace(os.Getenv("APPDATA")); appData != "" {
			candidates = append(candidates, filepath.Join(expandUser(appData), "Claude"))
		}
	}
	seen := map[string]bool{}
	var out []string
	for _, dir := range candidates {
		clean := filepath.Clean(dir)
		if seen[clean] {
			continue
		}
		seen[clean] = true
		if info, err := os.Stat(clean); err == nil && info.IsDir() {
			out = append(out, clean)
		}
	}
	return out
}

// discoverClaudeCoworkFiles finds Claude Desktop Cowork session JSONL files
// under <dataDir>/local-agent-mode-sessions/<acct>/<org>/[agent/]<session>/,
// returning (.claude/projects JSONLs, audit.jsonl files) in deterministic order.
// Symlinks and skills-plugin directories are skipped.
func discoverClaudeCoworkFiles(claudeDirs []string) (projectJSONLs []string, auditJSONLs []string) {
	readNonSymlinkDirs := func(dir string) []string {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil
		}
		var out []string
		for _, e := range entries {
			name := e.Name()
			if name == "" || strings.HasPrefix(name, ".") || name == "skills-plugin" || name == "cowork_plugins" {
				continue
			}
			if e.Type()&os.ModeSymlink != 0 || !e.IsDir() {
				continue
			}
			out = append(out, filepath.Join(dir, name))
		}
		sort.Strings(out)
		return out
	}

	var sessionDirs []string
	for _, base := range claudeDirs {
		root := filepath.Join(base, "local-agent-mode-sessions")
		for _, acctDir := range readNonSymlinkDirs(root) {
			for _, orgDir := range readNonSymlinkDirs(acctDir) {
				for _, child := range readNonSymlinkDirs(orgDir) {
					if filepath.Base(child) == "agent" {
						sessionDirs = append(sessionDirs, readNonSymlinkDirs(child)...)
					} else {
						sessionDirs = append(sessionDirs, child)
					}
				}
			}
		}
	}
	sort.Strings(sessionDirs)

	for _, sdir := range sessionDirs {
		// Embedded .claude/projects/<project>/*.jsonl and subagents/*.jsonl
		projRoot := filepath.Join(sdir, ".claude", "projects")
		if info, err := os.Lstat(projRoot); err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
			for _, pdir := range readNonSymlinkDirs(projRoot) {
				entries, err := os.ReadDir(pdir)
				if err != nil {
					continue
				}
				sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
				for _, e := range entries {
					if e.Type()&os.ModeSymlink != 0 {
						continue
					}
					full := filepath.Join(pdir, e.Name())
					if !e.IsDir() && strings.HasSuffix(e.Name(), ".jsonl") {
						projectJSONLs = append(projectJSONLs, full)
					} else if e.IsDir() {
						subDir := filepath.Join(full, "subagents")
						if si, err := os.Lstat(subDir); err == nil && si.IsDir() && si.Mode()&os.ModeSymlink == 0 {
							subEntries, _ := os.ReadDir(subDir)
							sort.Slice(subEntries, func(i, j int) bool { return subEntries[i].Name() < subEntries[j].Name() })
							for _, se := range subEntries {
								if se.Type()&os.ModeSymlink == 0 && !se.IsDir() && strings.HasSuffix(se.Name(), ".jsonl") {
									projectJSONLs = append(projectJSONLs, filepath.Join(subDir, se.Name()))
								}
							}
						}
					}
				}
			}
		}

		// Session-level audit.jsonl
		auditPath := filepath.Join(sdir, "audit.jsonl")
		if info, err := os.Lstat(auditPath); err == nil && !info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
			auditJSONLs = append(auditJSONLs, auditPath)
		}
	}
	return projectJSONLs, auditJSONLs
}

// agyConversationID extracts <conv> from .../brain/<conv>/.system_generated/logs/transcript_full.jsonl.
func agyConversationID(path string) string {
	logsDir := filepath.Dir(path)
	if filepath.Base(logsDir) != "logs" {
		return ""
	}
	sysDir := filepath.Dir(logsDir)
	if filepath.Base(sysDir) != ".system_generated" {
		return ""
	}
	convDir := filepath.Dir(sysDir)
	if filepath.Base(filepath.Dir(convDir)) != "brain" {
		return ""
	}
	id := filepath.Base(convDir)
	if id == "" || id == "." || id == string(filepath.Separator) {
		return ""
	}
	return id
}

func buildAgyConvIndex(files map[string]*TrackedFile) map[string]string {
	idx := make(map[string]string)
	for p, tf := range files {
		if tf == nil || tf.Kind != "agy" {
			continue
		}
		if id := agyConversationID(p); id != "" {
			if prev, exists := idx[id]; !exists || p < prev {
				idx[id] = p
			}
		}
	}
	return idx
}

// transferAgyConversationLocked hands off an already-tracked Antigravity
// conversation's cursor (Seq, Sum, metadata, LastIDs) when a mirror transcript
// appears at newPath (e.g. ~/.gemini/antigravity-cli/brain/<conv> after the
// conversation was first tracked from Desktop/IDE). Caller must hold u.mu.
func (u *UsageTracker) transferAgyConversationLocked(newPath string) {
	u.transferAgyConversationWithIndexLocked(newPath, nil, false)
}

func (u *UsageTracker) transferAgyConversationWithIndexLocked(newPath string, idxPtr *map[string]string, alreadyStatted bool) {
	if u.state.Files[newPath] != nil {
		return
	}
	if !alreadyStatted {
		info, err := os.Stat(newPath)
		if err != nil || info.IsDir() {
			return
		}
	}
	convID := agyConversationID(newPath)
	if convID == "" {
		return
	}
	cleanNew := filepath.Clean(newPath)
	var oldPath string
	var oldTF *TrackedFile
	if idxPtr != nil {
		if *idxPtr == nil {
			*idxPtr = buildAgyConvIndex(u.state.Files)
		}
		if p, ok := (*idxPtr)[convID]; ok {
			if filepath.Clean(p) != cleanNew {
				oldPath = p
				oldTF = u.state.Files[p]
			} else {
				// Rare: uncleaned duplicate key matched cleanNew; scan for smallest other match.
				for k, tf := range u.state.Files {
					if tf == nil || tf.Kind != "agy" || filepath.Clean(k) == cleanNew {
						continue
					}
					if agyConversationID(k) == convID && (oldPath == "" || k < oldPath) {
						oldPath = k
						oldTF = tf
					}
				}
			}
		}
	} else {
		for k, tf := range u.state.Files {
			if tf == nil || tf.Kind != "agy" || filepath.Clean(k) == cleanNew {
				continue
			}
			if agyConversationID(k) == convID && (oldPath == "" || k < oldPath) {
				oldPath = k
				oldTF = tf
			}
		}
	}
	if oldTF == nil {
		return
	}
	// Reset Offset/Size/MtimeNS to 0 so newPath is scanned from byte 0 while
	// preserving Ctx.Seq (step_index), Ctx.LastIDs, and any step-less replay
	// cursor so previously counted steps are skipped and only newer steps are added.
	transferred := cloneParseCtx(oldTF.Ctx)
	if totalNoStep := transferred.SubSeq[agyNoStepLinesKey] + transferred.SubSeq[agyNoStepSkipKey]; totalNoStep > 0 {
		transferred.SubSeq[agyNoStepSkipKey] = totalNoStep
		delete(transferred.SubSeq, agyNoStepLinesKey)
	}
	u.state.Files[newPath] = &TrackedFile{
		Kind: "agy",
		Ctx:  transferred,
	}
	delete(u.state.Files, oldPath)
	if idxPtr != nil && *idxPtr != nil {
		(*idxPtr)[convID] = newPath
	}
	u.dirty = true
}

// discoverAgyDesktopFiles finds Antigravity Desktop and Antigravity IDE
// transcript_full.jsonl files while deduplicating by conversation UUID against
// already-tracked agy files (e.g. ~/.gemini/antigravity-cli/brain) and across
// mirrored antigravity / antigravity-ide brain directories.
func discoverAgyDesktopFiles(h string, tracked map[string]*TrackedFile) []string {
	if h == "" {
		return nil
	}
	convOwner := map[string]string{}
	for path, tf := range tracked {
		if tf == nil || tf.Kind != "agy" {
			continue
		}
		if id := agyConversationID(path); id != "" {
			convOwner[id] = filepath.Clean(path)
		}
	}

	roots := []string{
		filepath.Join(h, ".gemini", "antigravity", "brain", "*", ".system_generated", "logs", "transcript_full.jsonl"),
		filepath.Join(h, ".gemini", "antigravity-ide", "brain", "*", ".system_generated", "logs", "transcript_full.jsonl"),
	}
	var out []string
	for _, glob := range roots {
		matches, _ := filepath.Glob(glob)
		sort.Strings(matches)
		for _, p := range matches {
			if info, err := os.Lstat(p); err != nil || info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				continue
			}
			clean := filepath.Clean(p)
			if id := agyConversationID(clean); id != "" {
				if owner, ok := convOwner[id]; ok && owner != clean {
					continue
				}
				convOwner[id] = clean
			}
			out = append(out, p)
		}
	}
	return out
}

// ---------------------------------------------------------------- Claude Cowork audit & metadata

func keepClaudeCoworkAuditJSON(depth int, key []byte) bool {
	switch depth {
	case 0:
		switch string(key) {
		case "type", "sessionId", "session_id", "cwd", "gitBranch", "isSidechain",
			"timestamp", "_audit_timestamp", "requestId", "request_id", "message",
			"customTitle", "aiTitle":
			return true
		}
		return false
	case 1:
		switch string(key) {
		case "id", "model", "stop_reason", "usage":
			return true
		}
		return false
	default:
		return true
	}
}

func executeClaudeAuditScanTask(task fileScanTask, prices *PriceTable, seen *SeenResponses, br *bufio.Reader, scratch *[]byte) fileScanResult {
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
						parseClaudeCoworkAuditLine(line, &ctx, seen, prices, &out)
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
	return fileScanResult{task: task, offset: offset, ctx: ctx, out: out}
}

// parseClaudeCoworkAuditLine parses one JSONL entry from Claude Desktop
// Cowork's audit.jsonl. Entries wrap Claude Code SDK events and add
// _audit_timestamp (and optionally _audit_hmac). Deduplication keys match
// parseClaudeLine ("<message.id>/<requestId>") so turns already parsed from
// .claude/projects are never double-counted.
func parseClaudeCoworkAuditLine(line []byte, ctx *ParseCtx, seen *SeenResponses, prices *PriceTable, out *ParseOut) {
	line = bytes.TrimSpace(line)
	if len(line) < 2 || line[0] != '{' {
		return
	}
	head := line
	if len(head) > 512 {
		head = head[:512]
	}
	if ty, ok := prefixType(line); ok {
		switch string(ty) {
		case "user":
			if bytes.Contains(head, []byte(`"message"`)) {
				ctx.TurnOpen = !bytes.Contains(line, []byte("[Request interrupted by user"))
			}
			return
		case "ai-title", "custom-title":
		case "assistant":
			if !bytes.Contains(line, []byte(`"usage"`)) {
				return
			}
		default:
			return
		}
	} else {
		if bytes.Contains(head, []byte(`"type":"user"`)) && bytes.Contains(head, []byte(`"message"`)) {
			ctx.TurnOpen = !bytes.Contains(line, []byte("[Request interrupted by user"))
			return
		}
		hasTitle := bytes.Contains(head, []byte(`"ai-title"`)) || bytes.Contains(head, []byte(`"custom-title"`))
		if !hasTitle && (!bytes.Contains(line, []byte(`"usage"`)) || !bytes.Contains(line, []byte(`"assistant"`))) {
			return
		}
	}

	v, ok := parseJSONFiltered(line, keepClaudeCoworkAuditJSON)
	if !ok {
		return
	}
	ty := strAt(v, "type")
	if ty == "ai-title" || ty == "custom-title" {
		t := strAt(v, "customTitle")
		if t == "" {
			t = strAt(v, "aiTitle")
		}
		setNonEmpty(&ctx.Title, t)
		return
	}
	if ty != "assistant" {
		return
	}
	sid := strAt(v, "sessionId")
	if sid == "" {
		sid = strAt(v, "session_id")
	}
	setNonEmpty(&ctx.Session, sid)
	setNonEmpty(&ctx.Cwd, strAt(v, "cwd"))
	setNonEmpty(&ctx.Branch, strAt(v, "gitBranch"))
	if b, ok := v["isSidechain"].(bool); ok && b {
		ctx.Sub = true
	}
	msg, ok := v["message"].(map[string]any)
	if !ok {
		return
	}
	switch strAt(msg, "stop_reason") {
	case "":
	case "tool_use":
		ctx.TurnOpen = true
	default:
		ctx.TurnOpen = false
	}
	uObj, ok := msg["usage"].(map[string]any)
	if !ok {
		return
	}
	ts := parseUsageTime(v["timestamp"])
	if ts == 0 {
		ts = parseUsageTime(v["_audit_timestamp"])
	}
	model := strAt(msg, "model")
	reqID := strAt(v, "requestId")
	if reqID == "" {
		reqID = strAt(v, "request_id")
	}
	key := strAt(msg, "id") + "/" + reqID
	deferredKey := ""
	if len(key) > 1 {
		if contains(ctx.LastIDs, key) {
			return
		}
		ctx.LastIDs = append(ctx.LastIDs, key)
		if len(ctx.LastIDs) > 8 {
			ctx.LastIDs = ctx.LastIDs[len(ctx.LastIDs)-8:]
		}
		if seen != nil {
			if !seen.First(key, ts) {
				return
			}
		} else {
			deferredKey = key
		}
	}
	us := TokenUsage{
		Input:      intAt(uObj, "input_tokens"),
		Output:     intAt(uObj, "output_tokens"),
		CacheRead:  intAt(uObj, "cache_read_input_tokens"),
		CacheWrite: intAt(uObj, "cache_creation_input_tokens"),
		Reasoning:  intAt(uObj, "output_tokens_details", "thinking_tokens"),
	}
	extra := PriceExtra{
		CacheWrite1h: min(intAt(uObj, "cache_creation", "ephemeral_1h_input_tokens"), us.CacheWrite),
		WebSearches:  intAt(uObj, "server_tool_use", "web_search_requests"),
		USOnly:       strAt(uObj, "inference_geo") == "us",
		Fast:         strAt(uObj, "speed") == "fast",
	}
	prices.setEstimate(&us, model, extra)
	if deferredKey != "" {
		if us.Total() == 0 && (us.Cost == nil || *us.Cost == 0) {
			return
		}
		if us.Turns == 0 {
			us.Turns = 1
		}
		setNonEmpty(&ctx.Model, model)
		out.Events = append(out.Events, UsageEvent{TS: ts, Model: ctx.Model, Usage: us, DedupeKey: deferredKey})
		return
	}
	emitUsage(ctx, out, ts, model, us)
}

// claudeCoworkMetaPath returns the sibling <session>.json metadata file path
// for a Cowork transcript or audit.jsonl path, or "" if not resolvable.
func claudeCoworkMetaPath(logPath string) string {
	dir := filepath.Dir(filepath.Clean(logPath))
	if filepath.Base(logPath) == "audit.jsonl" {
		if dir != "" && dir != "." && dir != string(filepath.Separator) {
			return dir + ".json"
		}
		return ""
	}
	cur := dir
	for i := 0; i < 6; i++ {
		if filepath.Base(cur) == ".claude" {
			parent := filepath.Dir(cur)
			if parent != "" && parent != "." && parent != string(filepath.Separator) {
				return parent + ".json"
			}
			return ""
		}
		next := filepath.Dir(cur)
		if next == cur {
			break
		}
		cur = next
	}
	return ""
}

func enrichClaudeCoworkMeta(logPath string, ctx *ParseCtx) {
	if ctx.Cwd != "" && ctx.Title != "" && ctx.Session != "" {
		return
	}
	metaPath := claudeCoworkMetaPath(logPath)
	if metaPath == "" {
		return
	}
	f, err := os.Open(metaPath)
	if err != nil {
		return
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxDesktopMetaBytes))
	if err != nil || len(data) == 0 {
		return
	}
	var meta struct {
		SessionID    string `json:"sessionId"`
		CLISessionID string `json:"cliSessionId"`
		Cwd          string `json:"cwd"`
		OriginCwd    string `json:"originCwd"`
		Title        string `json:"title"`
	}
	if json.Unmarshal(data, &meta) != nil {
		return
	}
	if ctx.Cwd == "" {
		if meta.Cwd != "" {
			setNonEmpty(&ctx.Cwd, meta.Cwd)
		} else {
			setNonEmpty(&ctx.Cwd, meta.OriginCwd)
		}
	}
	if ctx.Title == "" {
		setNonEmpty(&ctx.Title, meta.Title)
	}
	if ctx.Session == "" {
		if meta.CLISessionID != "" {
			setNonEmpty(&ctx.Session, meta.CLISessionID)
		} else {
			setNonEmpty(&ctx.Session, meta.SessionID)
		}
	}
}

// ---------------------------------------------------------------- Claude Desktop plan-usage-history.json

// parseClaudePlanUsageHistory parses Claude Desktop's plan-usage-history.json
// (v1 and v2 schemas) and returns the latest LocalLimit per utilization window
// with timestamp >= cutoff.
func parseClaudePlanUsageHistory(data []byte, cutoff int64) []LocalLimit {
	var doc struct {
		Version int               `json:"version"`
		Samples []json.RawMessage `json:"samples"`
	}
	if json.Unmarshal(data, &doc) != nil || len(doc.Samples) == 0 {
		return nil
	}

	latest := map[string]LocalLimit{}
	record := func(code string, rawPct float64, ts int64) {
		name, ok := claudeDesktopLimitNames[code]
		if !ok || math.IsNaN(rawPct) || math.IsInf(rawPct, 0) || rawPct < 0 {
			return
		}
		used := math.Min(100, math.Max(0, rawPct))
		prev, exists := latest[name]
		if !exists || ts >= prev.TS {
			latest[name] = LocalLimit{
				Provider: "claude",
				Name:     name,
				UsedPct:  used,
				RemPct:   math.Max(0, 100-used),
				TS:       ts,
			}
		}
	}

	for _, rawSample := range doc.Samples {
		var s struct {
			T  any                `json:"t"`
			U  map[string]float64 `json:"u"`
			FH *float64           `json:"fh"`
			SD *float64           `json:"sd"`
		}
		if json.Unmarshal(rawSample, &s) != nil {
			continue
		}
		ts := parseUsageTime(s.T)
		if ts <= 0 || ts < cutoff {
			continue
		}
		if len(s.U) > 0 {
			keys := make([]string, 0, len(s.U))
			for k := range s.U {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				record(k, s.U[k], ts)
			}
			continue
		}
		if s.FH != nil {
			record("fh", *s.FH, ts)
		}
		if s.SD != nil {
			record("sd", *s.SD, ts)
		}
	}

	if len(latest) == 0 {
		return nil
	}
	names := make([]string, 0, len(latest))
	for k := range latest {
		names = append(names, k)
	}
	sort.Strings(names)
	out := make([]LocalLimit, 0, len(names))
	for _, n := range names {
		out = append(out, latest[n])
	}
	return out
}

func (u *UsageTracker) scanClaudeDesktopLimitsLocked(claudeDirs []string, cutoff int64) {
	for _, dir := range claudeDirs {
		p := filepath.Join(dir, "plan-usage-history.json")
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		data, rerr := io.ReadAll(io.LimitReader(f, maxPlanUsageHistBytes))
		_ = f.Close()
		if rerr != nil || len(data) == 0 {
			continue
		}
		for _, lim := range parseClaudePlanUsageHistory(data, cutoff) {
			key := lim.Provider + "|" + lim.Name
			prev := u.state.Limits[key]
			if prev != nil && (lim.TS < prev.TS || (lim.TS == prev.TS && prev.UsedPct == lim.UsedPct && prev.RemPct == lim.RemPct)) {
				continue
			}
			u.recordLimitLocked(lim)
		}
	}
}
