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

// claudeDesktopLimitSlots orders the 8 canonical Claude Desktop window names
// alphabetically so parsed outputs are already sorted without extra sorting.
var claudeDesktopLimitSlots = [8]string{
	"5h",
	"omelette-promotional",
	"weekly",
	"weekly-cowork",
	"weekly-oauth-apps",
	"weekly-omelette",
	"weekly-opus",
	"weekly-sonnet",
}

func claudeDesktopLimitSlot(code []byte) int {
	if len(code) != 2 {
		return -1
	}
	switch uint16(code[0])<<8 | uint16(code[1]) {
	case 'f'<<8 | 'h':
		return 0
	case 'o'<<8 | 'p':
		return 1
	case 's'<<8 | 'd':
		return 2
	case 'c'<<8 | 'w':
		return 3
	case 'o'<<8 | 'a':
		return 4
	case 'o'<<8 | 'm':
		return 5
	case 's'<<8 | 'o':
		return 6
	case 's'<<8 | 'n':
		return 7
	default:
		return -1
	}
}

type planUsageHistCacheEntry struct {
	path   string
	size   int64
	mtime  int64
	cutoff int64
	limits []LocalLimit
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
	for _, p := range discoverAgyDesktopFilesWithBase(u.opts.HomeDir, u.state.Files, u.filesBase) {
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

// transferAgyConversationWithIndexLocked hands off an already-tracked Antigravity
// conversation's cursor (Seq, Sum, metadata, LastIDs) when a mirror transcript
// appears at newPath (e.g. ~/.gemini/antigravity-cli/brain/<conv> after the
// conversation was first tracked from Desktop/IDE). Caller must hold u.mu.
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
	u.bumpStateRevLocked()
}

// discoverAgyDesktopFilesWithBase finds Antigravity Desktop and Antigravity IDE
// transcript_full.jsonl files while deduplicating by conversation UUID against
// already-tracked agy files (e.g. ~/.gemini/antigravity-cli/brain) and across
// mirrored antigravity / antigravity-ide brain directories.
func discoverAgyDesktopFilesWithBase(h string, tracked, base map[string]*TrackedFile) []string {
	if h == "" {
		return nil
	}
	roots := [2]string{
		filepath.Join(h, ".gemini", "antigravity", "brain", "*", ".system_generated", "logs", "transcript_full.jsonl"),
		filepath.Join(h, ".gemini", "antigravity-ide", "brain", "*", ".system_generated", "logs", "transcript_full.jsonl"),
	}
	var rootMatches [2][]string
	totalMatches := 0
	for i, glob := range roots {
		m, _ := filepath.Glob(glob)
		if len(m) > 0 {
			sort.Strings(m)
			rootMatches[i] = m
			totalMatches += len(m)
		}
	}
	if totalMatches == 0 {
		return nil
	}

	convOwner := map[string]string{}
	addTracked := func(m map[string]*TrackedFile) {
		for path, tf := range m {
			if tf == nil || tf.Kind != "agy" {
				continue
			}
			if id := agyConversationID(path); id != "" {
				convOwner[id] = filepath.Clean(path)
			}
		}
	}
	if len(base) > 0 {
		addTracked(base)
	}
	if len(tracked) > 0 {
		addTracked(tracked)
	}

	var out []string
	for _, matches := range rootMatches {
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

// readPlanHistoryFloat reads a JSON number or null from s without heap
// allocations in the common integer and decimal cases.
func readPlanHistoryFloat(s *jsonFilterScanner) (val float64, isNum bool, isNull bool) {
	s.skipWS()
	if s.i >= len(s.b) {
		s.failed = true
		return 0, false, false
	}
	if bytes.HasPrefix(s.b[s.i:], []byte("null")) {
		s.i += 4
		return 0, false, true
	}
	c := s.b[s.i]
	if c != '-' && (c < '0' || c > '9') {
		if !s.skipValue(0) {
			s.failed = true
		}
		return 0, false, false
	}
	start := s.i
	if !s.skipNumber() {
		s.failed = true
		return 0, false, false
	}
	raw := s.b[start:s.i]
	// Fast zero-alloc path for simple non-negative integers and decimals (e.g. "35", "12.5").
	if len(raw) <= 15 && raw[0] >= '0' && raw[0] <= '9' {
		var intPart int64
		var fracPart int64
		fracDiv := 1.0
		seenDot := false
		simple := true
		for _, ch := range raw {
			if ch >= '0' && ch <= '9' {
				if !seenDot {
					intPart = intPart*10 + int64(ch-'0')
				} else {
					fracPart = fracPart*10 + int64(ch-'0')
					fracDiv *= 10
				}
			} else if ch == '.' && !seenDot {
				seenDot = true
			} else {
				simple = false
				break
			}
		}
		if simple {
			if !seenDot {
				return float64(intPart), true, false
			}
			return float64(intPart) + float64(fracPart)/fracDiv, true, false
		}
	}
	// Fallback for negative numbers, scientific notation, or very long decimals.
	f, ok := parseFloatBytes(raw)
	if !ok {
		return 0, false, false
	}
	return f, true, false
}

func parseFloatBytes(raw []byte) (float64, bool) {
	var f float64
	if err := json.Unmarshal(raw, &f); err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

// parseClaudePlanUsageHistory parses Claude Desktop's plan-usage-history.json
// (v1 and v2 schemas) using a streaming zero-alloc scanner into a stack-backed
// [8]LocalLimit array and returns the latest LocalLimit per utilization window
// with timestamp >= cutoff, sorted by canonical window name.
func parseClaudePlanUsageHistory(data []byte, cutoff int64) []LocalLimit {
	var latest [8]LocalLimit
	var have [8]bool

	record := func(slot int, rawPct float64, ts int64) {
		if slot < 0 || slot >= 8 || math.IsNaN(rawPct) || math.IsInf(rawPct, 0) || rawPct < 0 {
			return
		}
		used := math.Min(100, math.Max(0, rawPct))
		if !have[slot] || ts >= latest[slot].TS {
			have[slot] = true
			latest[slot] = LocalLimit{
				Provider: "claude",
				Name:     claudeDesktopLimitSlots[slot],
				UsedPct:  used,
				RemPct:   math.Max(0, 100-used),
				TS:       ts,
			}
		}
	}

	s := jsonFilterScanner{b: data}
	s.skipWS()
	if s.i >= len(s.b) || s.b[s.i] != '{' {
		return nil
	}
	docInvalid := false
	ok := s.scanObject(0, func(key []byte, s *jsonFilterScanner) bool {
		if len(key) == 7 && string(key) == "samples" {
			s.skipWS()
			if s.i >= len(s.b) {
				s.failed = true
				return true
			}
			if bytes.HasPrefix(s.b[s.i:], []byte("null")) {
				s.i += 4
				return true
			}
			if s.b[s.i] != '[' {
				docInvalid = true
				if !s.skipValue(1) {
					s.failed = true
				}
				return true
			}
			s.i++ // consume '['
			s.skipWS()
			if s.i < len(s.b) && s.b[s.i] == ']' {
				s.i++
				return true
			}
			for {
				s.skipWS()
				if s.i >= len(s.b) {
					s.failed = true
					return true
				}
				if s.b[s.i] == '{' {
					var ts int64
					var hasU bool
					var uVals [8]float64
					var uSeen [8]bool
					var fhVal, sdVal float64
					var hasFH, hasSD bool
					sampleBad := false

					if !s.scanObject(2, func(sk []byte, s *jsonFilterScanner) bool {
						switch len(sk) {
						case 1:
							switch sk[0] {
							case 't':
								ts = s.readTimestamp()
								return true
							case 'u':
								s.skipWS()
								if s.i >= len(s.b) {
									s.failed = true
									return true
								}
								if bytes.HasPrefix(s.b[s.i:], []byte("null")) {
									s.i += 4
									return true
								}
								if s.b[s.i] != '{' {
									sampleBad = true
									if !s.skipValue(3) {
										s.failed = true
									}
									return true
								}
								s.scanObject(3, func(uk []byte, s *jsonFilterScanner) bool {
									v, isNum, isNull := readPlanHistoryFloat(s)
									if !isNum && !isNull {
										sampleBad = true
										return true
									}
									hasU = true
									if slot := claudeDesktopLimitSlot(uk); slot >= 0 {
										uVals[slot] = v
										uSeen[slot] = true
									}
									return true
								})
								return true
							}
						case 2:
							switch uint16(sk[0])<<8 | uint16(sk[1]) {
							case 'f'<<8 | 'h':
								v, isNum, isNull := readPlanHistoryFloat(s)
								if isNum {
									fhVal = v
									hasFH = true
								} else if !isNull {
									sampleBad = true
								}
								return true
							case 's'<<8 | 'd':
								v, isNum, isNull := readPlanHistoryFloat(s)
								if isNum {
									sdVal = v
									hasSD = true
								} else if !isNull {
									sampleBad = true
								}
								return true
							}
						}
						return false
					}) {
						return true
					}
					if !sampleBad && ts > 0 && ts >= cutoff {
						if hasU {
							for slot := 0; slot < 8; slot++ {
								if uSeen[slot] {
									record(slot, uVals[slot], ts)
								}
							}
						} else {
							if hasFH {
								record(0, fhVal, ts)
							}
							if hasSD {
								record(2, sdVal, ts)
							}
						}
					}
				} else {
					if !s.skipValue(2) {
						s.failed = true
						return true
					}
				}
				s.skipWS()
				if s.i >= len(s.b) {
					s.failed = true
					return true
				}
				if s.b[s.i] == ',' {
					s.i++
					continue
				}
				if s.b[s.i] == ']' {
					s.i++
					return true
				}
				s.failed = true
				return true
			}
		}
		return false
	})
	if !ok || s.failed || docInvalid {
		return nil
	}
	s.skipWS()
	if s.i != len(s.b) {
		return nil
	}

	count := 0
	for i := 0; i < 8; i++ {
		if have[i] {
			count++
		}
	}
	if count == 0 {
		return nil
	}
	out := make([]LocalLimit, 0, count)
	for i := 0; i < 8; i++ {
		if have[i] {
			out = append(out, latest[i])
		}
	}
	return out
}

func (u *UsageTracker) activePlanUsageHistCache() []planUsageHistCacheEntry {
	if u.planUsageHistUpdated || len(u.planUsageHistBase) == 0 {
		return u.planUsageHistCache
	}
	return u.planUsageHistBase
}

func (u *UsageTracker) ensureMutablePlanUsageHistCache() {
	if !u.planUsageHistUpdated && len(u.planUsageHistBase) > 0 {
		cp := make([]planUsageHistCacheEntry, len(u.planUsageHistBase))
		copy(cp, u.planUsageHistBase)
		u.planUsageHistCache = cp
	}
	u.planUsageHistUpdated = true
}

func (u *UsageTracker) scanClaudeDesktopLimitsLocked(claudeDirs []string, cutoff int64) {
	for _, dir := range claudeDirs {
		p := filepath.Join(dir, "plan-usage-history.json")
		info, err := os.Stat(p)
		if err != nil || info.IsDir() {
			// Evict stale cache entry if the file disappeared.
			cache := u.activePlanUsageHistCache()
			for i := range cache {
				if cache[i].path == p {
					u.ensureMutablePlanUsageHistCache()
					u.planUsageHistCache = append(u.planUsageHistCache[:i], u.planUsageHistCache[i+1:]...)
					break
				}
			}
			continue
		}

		size := info.Size()
		mtime := info.ModTime().UnixNano()
		cache := u.activePlanUsageHistCache()
		cachedIdx := -1
		for i := range cache {
			if cache[i].path == p {
				cachedIdx = i
				break
			}
		}

		var limits []LocalLimit
		if cachedIdx >= 0 && cache[cachedIdx].size == size && cache[cachedIdx].mtime == mtime && cutoff >= cache[cachedIdx].cutoff {
			limits = cache[cachedIdx].limits
		} else {
			if size > 0 {
				f, oerr := os.Open(p)
				if oerr != nil {
					continue
				}
				data, rerr := io.ReadAll(io.LimitReader(f, maxPlanUsageHistBytes))
				_ = f.Close()
				if rerr != nil {
					continue
				}
				if len(data) > 0 {
					limits = parseClaudePlanUsageHistory(data, cutoff)
				}
			}
			u.ensureMutablePlanUsageHistCache()
			entry := planUsageHistCacheEntry{
				path:   p,
				size:   size,
				mtime:  mtime,
				cutoff: cutoff,
				limits: limits,
			}
			if cachedIdx >= 0 {
				u.planUsageHistCache[cachedIdx] = entry
			} else {
				u.planUsageHistCache = append(u.planUsageHistCache, entry)
			}
		}

		for _, lim := range limits {
			if lim.TS < cutoff {
				continue
			}
			key := lim.Provider + "|" + lim.Name
			prev := u.readLimitLocked(key)
			if prev != nil && (lim.TS < prev.TS || (lim.TS == prev.TS && prev.UsedPct == lim.UsedPct && prev.RemPct == lim.RemPct)) {
				continue
			}
			u.recordLimitLocked(lim)
		}
	}
}
