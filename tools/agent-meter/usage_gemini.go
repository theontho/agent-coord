package meter

// Local session history and token-usage tracking for Gemini CLI ("gemini",
// separate from Antigravity CLI "agy").
//
// Reads Gemini CLI chat session files written under:
//   - ~/.gemini/tmp/<project>/chats/session-*.jsonl          (modern append-only JSONL)
//   - ~/.gemini/tmp/<project>/chats/session-*.json           (legacy monolithic JSON)
//   - ~/.gemini/tmp/<project>/chats/<parentId>/*.jsonl|.json (subagent sessions)
//
// Respects $GEMINI_CLI_HOME when set (matching Gemini CLI's Storage.getGlobalGeminiDir).
// Resolves project directories and SHA-256 project hashes back to repository paths
// via <project>/.project_root, ~/.gemini/projects.json, and ~/.gemini/history/<project>/.project_root.
// Credential files are never opened here.

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

const geminiMaxLastIDs = 64

// geminiDir returns the global Gemini CLI directory (~/.gemini or $GEMINI_CLI_HOME/.gemini).
func geminiDir(home string) string {
	return geminiDirWithOverride(home, "")
}

func geminiDirWithOverride(home, override string) string {
	if s := strings.TrimSpace(override); s != "" {
		return normalizeGeminiDir(expandUser(s))
	}
	if v := strings.TrimSpace(os.Getenv("GEMINI_CLI_HOME")); v != "" {
		return normalizeGeminiDir(expandUser(v))
	}
	if home == "" {
		home = homeDir()
	}
	return filepath.Join(home, ".gemini")
}

// normalizeGeminiDir accepts either a parent home directory (where Gemini CLI
// stores state under <dir>/.gemini) or a direct .gemini directory itself.
func normalizeGeminiDir(p string) string {
	clean := filepath.Clean(p)
	if filepath.Base(clean) == ".gemini" {
		return clean
	}
	sub := filepath.Join(clean, ".gemini")
	if info, err := os.Stat(sub); err == nil && info.IsDir() {
		return sub
	}
	// If the directory directly holds Gemini CLI files, treat it as the gemini dir itself.
	for _, marker := range []string{"tmp", "projects.json", "oauth_creds.json", "settings.json"} {
		if _, err := os.Stat(filepath.Join(clean, marker)); err == nil {
			return clean
		}
	}
	return sub
}

func isHexSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// geminiProjectResolver maps Gemini CLI project slugs and legacy SHA-256 project
// hashes back to absolute repository paths.
type geminiProjectResolver struct {
	geminiDir  string
	slugToPath map[string]string
	hashToPath map[string]string
	rootCache  map[string]string
}

func newGeminiProjectResolver(gDir string) *geminiProjectResolver {
	r := &geminiProjectResolver{
		geminiDir:  gDir,
		slugToPath: map[string]string{},
		hashToPath: map[string]string{},
		rootCache:  map[string]string{},
	}
	data, err := os.ReadFile(filepath.Join(gDir, "projects.json"))
	if err != nil {
		return r
	}
	var doc struct {
		Projects map[string]string `json:"projects"`
	}
	if json.Unmarshal(data, &doc) != nil {
		return r
	}
	for absPath, slug := range doc.Projects {
		absPath = strings.TrimSpace(absPath)
		slug = strings.TrimSpace(slug)
		if absPath == "" {
			continue
		}
		if slug != "" {
			r.slugToPath[slug] = absPath
		}
		r.hashToPath[sha256Hex(absPath)] = absPath
		if slash := filepath.ToSlash(absPath); slash != absPath {
			r.hashToPath[sha256Hex(slash)] = absPath
		}
	}
	return r
}

func (r *geminiProjectResolver) readProjectRoot(sub, projectDir string) string {
	if projectDir == "" {
		return ""
	}
	key := sub + "/" + projectDir
	if cached, ok := r.rootCache[key]; ok {
		return cached
	}
	data, err := os.ReadFile(filepath.Join(r.geminiDir, sub, projectDir, ".project_root"))
	val := ""
	if err == nil {
		val = strings.TrimSpace(string(data))
	}
	r.rootCache[key] = val
	return val
}

func (r *geminiProjectResolver) resolve(projectDir, projectHash string, directories []string) string {
	if p := r.readProjectRoot("tmp", projectDir); p != "" {
		return p
	}
	if projectDir != "" {
		if p := r.slugToPath[projectDir]; p != "" {
			return p
		}
	}
	if projectHash != "" {
		if p := r.hashToPath[strings.ToLower(strings.TrimSpace(projectHash))]; p != "" {
			return p
		}
	}
	if projectDir != "" {
		if p := r.hashToPath[strings.ToLower(projectDir)]; p != "" {
			return p
		}
	}
	if p := r.readProjectRoot("history", projectDir); p != "" {
		return p
	}
	for _, d := range directories {
		if d = strings.TrimSpace(d); d != "" {
			return d
		}
	}
	if projectDir != "" && !isHexSHA256(projectDir) {
		return projectDir
	}
	return ""
}

type geminiSessionFile struct {
	path            string
	projectDir      string
	isJSONL         bool
	isSubagent      bool
	parentSessionID string
	info            os.FileInfo
}

func statDirEntryFileInfoFollow(parent string, e os.DirEntry) (os.FileInfo, bool) {
	if e.IsDir() {
		return nil, false
	}
	typ := e.Type()
	var info os.FileInfo
	var err error
	if typ&os.ModeSymlink == 0 && typ != 0 {
		if !typ.IsRegular() {
			return nil, false
		}
		info, err = e.Info()
	} else {
		info, err = os.Stat(filepath.Join(parent, e.Name()))
	}
	if err != nil || info.IsDir() {
		return nil, false
	}
	return info, true
}

func discoverGeminiSessionFiles(gDir string) []geminiSessionFile {
	tmpDir := filepath.Join(gDir, "tmp")
	projs, err := os.ReadDir(tmpDir)
	if err != nil || len(projs) == 0 {
		return nil
	}
	workers := min(6, max(2, runtime.NumCPU()/2))
	slots := make([][]geminiSessionFile, len(projs))
	parallelForBounded(len(projs), workers, func(i int) {
		p := projs[i]
		if !isDirEntryDirFollow(tmpDir, p) {
			return
		}
		projName := p.Name()
		chatsDir := filepath.Join(tmpDir, projName, "chats")
		entries, err := os.ReadDir(chatsDir)
		if err != nil {
			return
		}
		var out []geminiSessionFile
		for _, e := range entries {
			name := e.Name()
			if isDirEntryDirFollow(chatsDir, e) {
				// tmp/<project>/chats/<parentSessionId>/*.{jsonl,json}
				subDir := filepath.Join(chatsDir, name)
				subEntries, serr := os.ReadDir(subDir)
				if serr != nil {
					continue
				}
				for _, se := range subEntries {
					sname := se.Name()
					isJSONL := strings.HasSuffix(sname, ".jsonl")
					if !isJSONL && !strings.HasSuffix(sname, ".json") {
						continue
					}
					info, ok := statDirEntryFileInfoFollow(subDir, se)
					if !ok {
						continue
					}
					out = append(out, geminiSessionFile{
						path:            filepath.Join(subDir, sname),
						projectDir:      projName,
						isJSONL:         isJSONL,
						isSubagent:      true,
						parentSessionID: name,
						info:            info,
					})
				}
				continue
			}
			if !strings.HasPrefix(name, "session-") {
				continue
			}
			isJSONL := strings.HasSuffix(name, ".jsonl")
			if !isJSONL && !strings.HasSuffix(name, ".json") {
				continue
			}
			info, ok := statDirEntryFileInfoFollow(chatsDir, e)
			if !ok {
				continue
			}
			out = append(out, geminiSessionFile{
				path:       filepath.Join(chatsDir, name),
				projectDir: projName,
				isJSONL:    isJSONL,
				isSubagent: false,
				info:       info,
			})
		}
		slots[i] = out
	})
	total := 0
	for _, s := range slots {
		total += len(s)
	}
	if total == 0 {
		return nil
	}
	all := make([]geminiSessionFile, 0, total)
	for _, s := range slots {
		all = append(all, s...)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].path < all[j].path })
	return all
}

// parseGeminiTokens normalizes Gemini CLI's message.tokens fields into TokenUsage.
//
// In Gemini API / Gemini CLI:
//   - input    = promptTokenCount (includes cachedContentTokenCount)
//   - cached   = cachedContentTokenCount (subset of input)
//   - tool     = toolUsePromptTokenCount (additional prompt tokens for built-in tools)
//   - output   = candidatesTokenCount (excludes thoughtsTokenCount)
//   - thoughts = thoughtsTokenCount (billed at output rate; Reasoning is a subset of Output here)
//   - total    = promptTokenCount + candidatesTokenCount + thoughtsTokenCount + toolUsePromptTokenCount
//
// Resulting TokenUsage satisfies Total() = Input + Output + CacheRead == total.
func parseGeminiTokens(rawInput, rawOutput, cached, thoughts, tool, total int64, model string, prices *PriceTable) TokenUsage {
	cached = max(int64(0), cached)
	thoughts = max(int64(0), thoughts)
	tool = max(int64(0), tool)
	freshIn := max(int64(0), rawInput-cached) + tool
	outTok := max(int64(0), rawOutput) + thoughts
	us := TokenUsage{
		Input:     freshIn,
		Output:    outTok,
		CacheRead: cached,
		Reasoning: thoughts,
		Turns:     1,
	}
	if us.Total() == 0 && total > 0 {
		us.Input = total
	}
	if us.Total() > 0 {
		prices.setEstimate(&us, model, PriceExtra{})
	}
	return us
}

func geminiMessageDedupeKey(sessionID, path, msgID string, ts int64, model string, us TokenUsage) string {
	if msgID != "" {
		if sessionID != "" {
			return "gemini/" + sessionID + "/" + msgID
		}
		return "gemini/" + path + "/" + msgID
	}
	return "gemini/" + path + "/" + strconv.FormatInt(ts, 10) + "/" + model + "/" + strconv.FormatInt(us.Total(), 10)
}

func geminiToolStatusActive(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "scheduled", "validating", "executing", "awaiting_approval":
		return true
	}
	return false
}

func appendLastID(ids []string, key string, limit int) []string {
	ids = append(ids, key)
	if len(ids) > limit {
		ids = ids[len(ids)-limit:]
	}
	return ids
}

func keepGeminiLineJSON(depth int, key []byte) bool {
	switch depth {
	case 0:
		switch string(key) {
		case "sessionId", "projectHash", "startTime", "lastUpdated", "kind", "summary", "directories", "$set",
			"id", "timestamp", "type", "model", "tokens", "toolCalls":
			return true
		}
		return false
	case 1:
		switch string(key) {
		case "input", "output", "cached", "thoughts", "tool", "total",
			"sessionId", "projectHash", "startTime", "lastUpdated", "kind", "summary", "directories":
			return true
		}
		return false
	case 2:
		return string(key) == "status"
	default:
		return false
	}
}

type geminiLegacyTokens struct {
	Input    int64 `json:"input"`
	Output   int64 `json:"output"`
	Cached   int64 `json:"cached"`
	Thoughts int64 `json:"thoughts"`
	Tool     int64 `json:"tool"`
	Total    int64 `json:"total"`
}

type geminiLegacyToolCall struct {
	Status string `json:"status"`
}

type geminiLegacyMessage struct {
	ID        string                 `json:"id"`
	Timestamp string                 `json:"timestamp"`
	Type      string                 `json:"type"`
	Model     string                 `json:"model"`
	Tokens    *geminiLegacyTokens    `json:"tokens"`
	ToolCalls []geminiLegacyToolCall `json:"toolCalls"`
}

type geminiLegacySession struct {
	SessionID   string                `json:"sessionId"`
	ProjectHash string                `json:"projectHash"`
	StartTime   string                `json:"startTime"`
	LastUpdated string                `json:"lastUpdated"`
	Kind        string                `json:"kind"`
	Summary     string                `json:"summary"`
	Directories []string              `json:"directories"`
	Messages    []geminiLegacyMessage `json:"messages"`
}

// parseGeminiLegacySessionFast scans a monolithic legacy Gemini .json session
// file with scanJSONObject, skipping multi-megabyte "content", "thoughts",
// "args", and "result" blobs via SIMD skipString().
func parseGeminiLegacySessionFast(data []byte) (geminiLegacySession, bool) {
	var doc geminiLegacySession
	ok := scanJSONObject(data, func(key []byte, s *jsonFilterScanner) bool {
		switch string(key) {
		case "sessionId":
			doc.SessionID = readOptJSONString(s)
			return true
		case "projectHash":
			doc.ProjectHash = readOptJSONString(s)
			return true
		case "startTime":
			doc.StartTime = readOptJSONString(s)
			return true
		case "lastUpdated":
			doc.LastUpdated = readOptJSONString(s)
			return true
		case "kind":
			doc.Kind = readOptJSONString(s)
			return true
		case "summary":
			doc.Summary = readOptJSONString(s)
			return true
		case "directories":
			s.skipWS()
			if s.i < len(s.b) && s.b[s.i] == '[' {
				doc.Directories = make([]string, 0)
				s.scanJSONArray(1, func(ds *jsonFilterScanner) bool {
					doc.Directories = append(doc.Directories, readOptJSONString(ds))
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
		case "messages":
			s.skipWS()
			if s.i < len(s.b) && s.b[s.i] == '[' {
				doc.Messages = make([]geminiLegacyMessage, 0)
				s.scanJSONArray(1, func(ms *jsonFilterScanner) bool {
					ms.skipWS()
					if ms.i+4 <= len(ms.b) && bytes.HasPrefix(ms.b[ms.i:], []byte("null")) {
						ms.i += 4
						doc.Messages = append(doc.Messages, geminiLegacyMessage{})
						return true
					}
					if ms.i >= len(ms.b) || ms.b[ms.i] != '{' {
						ms.failed = true
						return false
					}
					var m geminiLegacyMessage
					if ms.scanSubObject(2, func(mk []byte, ks *jsonFilterScanner) bool {
						switch string(mk) {
						case "id":
							m.ID = readOptJSONString(ks)
							return true
						case "timestamp":
							m.Timestamp = readOptJSONString(ks)
							return true
						case "type":
							m.Type = readOptJSONString(ks)
							return true
						case "model":
							m.Model = readOptJSONString(ks)
							return true
						case "tokens":
							ks.skipWS()
							if ks.i+4 <= len(ks.b) && bytes.HasPrefix(ks.b[ks.i:], []byte("null")) {
								ks.i += 4
								return true
							}
							if ks.i >= len(ks.b) || ks.b[ks.i] != '{' {
								ks.failed = true
								return false
							}
							var tok geminiLegacyTokens
							if ks.scanSubObject(3, func(tk []byte, tks *jsonFilterScanner) bool {
								switch string(tk) {
								case "input":
									tok.Input = tks.readInt64()
									return true
								case "output":
									tok.Output = tks.readInt64()
									return true
								case "cached":
									tok.Cached = tks.readInt64()
									return true
								case "thoughts":
									tok.Thoughts = tks.readInt64()
									return true
								case "tool":
									tok.Tool = tks.readInt64()
									return true
								case "total":
									tok.Total = tks.readInt64()
									return true
								}
								return false
							}) {
								m.Tokens = &tok
							}
							return true
						case "toolCalls":
							ks.skipWS()
							if ks.i < len(ks.b) && ks.b[ks.i] == '[' {
								m.ToolCalls = make([]geminiLegacyToolCall, 0)
								ks.scanJSONArray(3, func(tcs *jsonFilterScanner) bool {
									tcs.skipWS()
									if tcs.i+4 <= len(tcs.b) && bytes.HasPrefix(tcs.b[tcs.i:], []byte("null")) {
										tcs.i += 4
										m.ToolCalls = append(m.ToolCalls, geminiLegacyToolCall{})
										return true
									}
									if tcs.i >= len(tcs.b) || tcs.b[tcs.i] != '{' {
										tcs.failed = true
										return false
									}
									var tc geminiLegacyToolCall
									if tcs.scanSubObject(4, func(tck []byte, tcS *jsonFilterScanner) bool {
										if bytes.Equal(tck, []byte("status")) {
											tc.Status = readOptJSONString(tcS)
											return true
										}
										return false
									}) {
										m.ToolCalls = append(m.ToolCalls, tc)
									}
									return true
								})
								return true
							}
							if ks.i+4 <= len(ks.b) && bytes.HasPrefix(ks.b[ks.i:], []byte("null")) {
								ks.i += 4
								return true
							}
							ks.failed = true
							return true
						}
						return false
					}) {
						doc.Messages = append(doc.Messages, m)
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
	return doc, ok
}

// collectLegacyJSONMsgIDs reads message IDs that were actually consumed and
// counted from a legacy .json session file before Gemini CLI migrated it to a
// sibling .jsonl file. Pending messages (tokens == nil), zero-token messages,
// and unconsumed messages at/after legacyTF.Ctx.Seq not recorded in LastIDs are
// excluded so their completed JSONL records are not lost on migration.
func collectLegacyJSONMsgIDs(jsonPath string, legacyTF *TrackedFile) map[string]bool {
	if legacyTF == nil {
		return nil
	}
	data, release, err := readFilePooled(jsonPath, legacyTF.Size)
	if err != nil {
		return nil
	}
	defer release()
	doc, ok := parseGeminiLegacySessionFast(data)
	if !ok {
		if json.Unmarshal(data, &doc) != nil {
			return nil
		}
	}
	if len(doc.Messages) == 0 {
		return nil
	}
	sessID := legacyTF.Ctx.Session
	if sessID == "" {
		sessID = doc.SessionID
	}
	consumed := int(legacyTF.Ctx.Seq)
	if consumed < 0 {
		consumed = 0
	}
	if consumed > len(doc.Messages) {
		consumed = len(doc.Messages)
	}
	lastSet := make(map[string]bool, len(legacyTF.Ctx.LastIDs))
	for _, id := range legacyTF.Ctx.LastIDs {
		lastSet[id] = true
	}
	out := make(map[string]bool, consumed)
	for i, m := range doc.Messages {
		if m.ID == "" || m.Type != "gemini" || m.Tokens == nil {
			continue
		}
		us := parseGeminiTokens(
			m.Tokens.Input,
			m.Tokens.Output,
			m.Tokens.Cached,
			m.Tokens.Thoughts,
			m.Tokens.Tool,
			m.Tokens.Total,
			"",
			nil,
		)
		if us.Total() == 0 {
			continue
		}
		if i < consumed {
			out[m.ID] = true
			continue
		}
		ts := parseUsageTime(m.Timestamp)
		key := geminiMessageDedupeKey(sessID, jsonPath, m.ID, ts, firstNonEmpty(m.Model, legacyTF.Ctx.Model), us)
		if lastSet[key] {
			out[m.ID] = true
		}
	}
	return out
}

// scanGeminiCLILocked incrementally scans Gemini CLI session logs under
// ~/.gemini/tmp/*/chats (and subagent subdirectories) and updates usage buckets
// and TrackedFile session state. Caller must hold u.mu.
func (u *UsageTracker) scanGeminiCLILocked(cutoff int64) {
	u.ensureLoaded()
	gDir := geminiDir(u.opts.HomeDir)
	files := discoverGeminiSessionFiles(gDir)
	if len(files) == 0 {
		return
	}

	// Build a set of .jsonl paths so legacy .json siblings migrated to .jsonl are skipped.
	jsonlExists := map[string]bool{}
	for _, sf := range files {
		if sf.isJSONL {
			jsonlExists[sf.path] = true
		}
	}

	var resolver *geminiProjectResolver
	getResolver := func() *geminiProjectResolver {
		if resolver == nil {
			resolver = newGeminiProjectResolver(gDir)
		}
		return resolver
	}

	br := bufio.NewReaderSize(nil, scanBufSize)
	var scratch []byte

	for _, sf := range files {
		if !sf.isJSONL && jsonlExists[sf.path+"l"] {
			// Gemini CLI migrates resumed .json sessions into <path>.jsonl and stops
			// updating the .json file; let the .jsonl scanner handle the session.
			continue
		}
		info := sf.info
		if info == nil {
			var err error
			info, err = os.Stat(sf.path)
			if err != nil || info.IsDir() {
				continue
			}
		}
		size := info.Size()
		mtimeNS := info.ModTime().UnixNano()
		tf := u.state.Files[sf.path]
		if tf == nil && info.ModTime().Unix() < cutoff {
			continue
		}
		if tf != nil && tf.Size == size && tf.MtimeNS == mtimeNS {
			continue
		}
		if sf.isJSONL {
			u.scanGeminiJSONLLocked(sf, info, tf, getResolver(), cutoff, br, &scratch)
		} else {
			u.scanGeminiLegacyJSONLocked(sf, info, tf, getResolver(), cutoff)
		}
	}
}

func (u *UsageTracker) scanGeminiJSONLLocked(
	sf geminiSessionFile,
	info os.FileInfo,
	tf *TrackedFile,
	resolver *geminiProjectResolver,
	cutoff int64,
	br *bufio.Reader,
	scratch *[]byte,
) {
	var ctx ParseCtx
	var offset int64
	var migratedIDs map[string]bool
	var migratedLegacyPath string
	if tf != nil {
		ctx = cloneParseCtx(tf.Ctx)
		offset = tf.Offset
		if info.Size() < offset {
			offset = 0
			ctx = ParseCtx{}
		}
	} else {
		// One-time migration guard: if a legacy .json sibling was previously tracked,
		// transfer its counted state and skip only its actually counted message IDs
		// when first reading the new .jsonl file.
		legacyPath := strings.TrimSuffix(sf.path, "l")
		if legacyTF := u.state.Files[legacyPath]; legacyTF != nil {
			migratedIDs = collectLegacyJSONMsgIDs(legacyPath, legacyTF)
			ctx = cloneParseCtx(legacyTF.Ctx)
			ctx.Seq = 0
			migratedLegacyPath = legacyPath
		}
	}

	if sf.isSubagent {
		ctx.Sub = true
		setNonEmpty(&ctx.ParentSession, sf.parentSessionID)
	}

	var projectHash string
	var directories []string
	var events []UsageEvent
	sawRecord := tf != nil || !sf.isSubagent

	if info.Size() > offset {
		f, err := os.Open(sf.path)
		if err != nil {
			return
		}
		if _, err := f.Seek(offset, io.SeekStart); err == nil {
			br.Reset(f)
			consumed := offset
			for {
				line, complete, rerr := readLineReuse(br, scratch)
				if complete {
					consumed += int64(len(line))
					if u.parseGeminiJSONLLine(line, sf, &ctx, &projectHash, &directories, migratedIDs, &events) {
						sawRecord = true
					}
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
	if !sawRecord {
		return
	}

	if ctx.Cwd == "" {
		setNonEmpty(&ctx.Cwd, resolver.resolve(sf.projectDir, projectHash, directories))
	}
	if ctx.Session == "" {
		base := strings.TrimSuffix(filepath.Base(sf.path), filepath.Ext(sf.path))
		setNonEmpty(&ctx.Session, base)
	}

	if tf == nil {
		tf = &TrackedFile{Kind: "gemini"}
		u.state.Files[sf.path] = tf
		if migratedLegacyPath != "" {
			delete(u.state.Files, migratedLegacyPath)
		}
	}
	tf.Kind = "gemini"
	tf.Offset = offset
	tf.Size = info.Size()
	tf.MtimeNS = info.ModTime().UnixNano()
	tf.Ctx = ctx
	u.dirty = true
	u.bumpStateRevLocked()

	repo := repoLabel(ctx.Cwd)
	for _, ev := range events {
		ts := ev.TS
		if ts == 0 {
			ts = info.ModTime().Unix()
		}
		if ts >= cutoff {
			u.addBucketLocked(ts, "gemini", ev.Model, repo, ev.Usage)
		}
	}
}

func (u *UsageTracker) parseGeminiJSONLLine(
	line []byte,
	sf geminiSessionFile,
	ctx *ParseCtx,
	projectHash *string,
	directories *[]string,
	migratedIDs map[string]bool,
	events *[]UsageEvent,
) bool {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) < 2 || trimmed[0] != '{' {
		return false
	}
	v, ok := parseJSONFiltered(trimmed, keepGeminiLineJSON)
	if !ok {
		return false
	}

	applyMeta := func(m map[string]any) {
		setNonEmpty(&ctx.Session, strAt(m, "sessionId"))
		setNonEmpty(&ctx.Title, strAt(m, "summary"))
		if ph := strAt(m, "projectHash"); ph != "" {
			*projectHash = ph
		}
		if strAt(m, "kind") == "subagent" {
			ctx.Sub = true
		}
		if dirs, ok := m["directories"].([]any); ok && len(dirs) > 0 {
			var parsed []string
			for _, item := range dirs {
				if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
					parsed = append(parsed, strings.TrimSpace(s))
				}
			}
			if len(parsed) > 0 {
				*directories = parsed
			}
		}
		if st := parseUsageTime(m["startTime"]); st > 0 {
			updateSpan(ctx, st)
		}
		if lu := parseUsageTime(m["lastUpdated"]); lu > 0 {
			updateSpan(ctx, lu)
		}
	}

	if setObj, ok := v["$set"].(map[string]any); ok {
		applyMeta(setObj)
		return true
	}
	if _, hasSession := v["sessionId"]; hasSession {
		if _, hasType := v["type"]; !hasType {
			applyMeta(v)
			return true
		}
	}

	msgType := strAt(v, "type")
	if msgType == "" {
		return false
	}
	ts := parseUsageTime(v["timestamp"])
	updateSpan(ctx, ts)

	switch msgType {
	case "user":
		ctx.TurnOpen = true
	case "error":
		ctx.TurnOpen = false
	case "gemini":
		model := strAt(v, "model")
		setNonEmpty(&ctx.Model, model)

		activeTool := false
		if tcs, ok := v["toolCalls"].([]any); ok {
			for _, rawTC := range tcs {
				if tc, ok := rawTC.(map[string]any); ok && geminiToolStatusActive(strAt(tc, "status")) {
					activeTool = true
					break
				}
			}
		}

		tokObj, hasTok := v["tokens"].(map[string]any)
		if activeTool || !hasTok {
			ctx.TurnOpen = true
		} else {
			ctx.TurnOpen = false
		}
		if !hasTok {
			return true
		}
		modelForPrice := firstNonEmpty(model, ctx.Model)
		us := parseGeminiTokens(
			intAt(tokObj, "input"),
			intAt(tokObj, "output"),
			intAt(tokObj, "cached"),
			intAt(tokObj, "thoughts"),
			intAt(tokObj, "tool"),
			intAt(tokObj, "total"),
			modelForPrice,
			u.prices,
		)
		if us.Total() == 0 {
			return true
		}
		msgID := strAt(v, "id")
		if msgID != "" && migratedIDs[msgID] {
			return true
		}
		key := geminiMessageDedupeKey(ctx.Session, sf.path, msgID, ts, modelForPrice, us)
		if contains(ctx.LastIDs, key) {
			return true
		}
		if !u.state.Seen.First(key, ts) {
			return true
		}
		ctx.LastIDs = appendLastID(ctx.LastIDs, key, geminiMaxLastIDs)
		ctx.Sum.Add(us)
		*events = append(*events, UsageEvent{TS: ts, Model: modelForPrice, Usage: us})
	}
	return true
}

func (u *UsageTracker) scanGeminiLegacyJSONLocked(
	sf geminiSessionFile,
	info os.FileInfo,
	tf *TrackedFile,
	resolver *geminiProjectResolver,
	cutoff int64,
) {
	var hint int64
	if info != nil {
		hint = info.Size()
	}
	data, release, err := readFilePooled(sf.path, hint)
	if err != nil {
		return
	}
	defer release()
	doc, ok := parseGeminiLegacySessionFast(data)
	if !ok {
		if err := json.Unmarshal(data, &doc); err != nil {
			return
		}
	}
	if doc.SessionID == "" && len(doc.Messages) == 0 {
		return
	}

	var ctx ParseCtx
	if tf != nil {
		ctx = cloneParseCtx(tf.Ctx)
	}
	setNonEmpty(&ctx.Session, doc.SessionID)
	setNonEmpty(&ctx.Title, doc.Summary)
	if sf.isSubagent || doc.Kind == "subagent" {
		ctx.Sub = true
		setNonEmpty(&ctx.ParentSession, sf.parentSessionID)
	}
	if ctx.Cwd == "" {
		setNonEmpty(&ctx.Cwd, resolver.resolve(sf.projectDir, doc.ProjectHash, doc.Directories))
	}
	if ctx.Session == "" {
		base := strings.TrimSuffix(filepath.Base(sf.path), filepath.Ext(sf.path))
		setNonEmpty(&ctx.Session, base)
	}
	if st := parseUsageTime(doc.StartTime); st > 0 {
		updateSpan(&ctx, st)
	}
	if lu := parseUsageTime(doc.LastUpdated); lu > 0 {
		updateSpan(&ctx, lu)
	}

	startIdx := int(ctx.Seq)
	if startIdx < 0 || startIdx > len(doc.Messages) {
		startIdx = 0
	}

	repo := repoLabel(ctx.Cwd)
	nextSeq := int64(startIdx)
	canAdvance := true

	for i := startIdx; i < len(doc.Messages); i++ {
		m := doc.Messages[i]
		ts := parseUsageTime(m.Timestamp)
		updateSpan(&ctx, ts)

		switch m.Type {
		case "user":
			ctx.TurnOpen = true
		case "error":
			ctx.TurnOpen = false
		case "gemini":
			setNonEmpty(&ctx.Model, m.Model)
			activeTool := false
			for _, tc := range m.ToolCalls {
				if geminiToolStatusActive(tc.Status) {
					activeTool = true
					break
				}
			}
			if m.Tokens == nil {
				ctx.TurnOpen = true
				canAdvance = false
				continue
			}
			ctx.TurnOpen = activeTool
			if activeTool {
				canAdvance = false
			}
			modelForPrice := firstNonEmpty(m.Model, ctx.Model)
			us := parseGeminiTokens(
				m.Tokens.Input,
				m.Tokens.Output,
				m.Tokens.Cached,
				m.Tokens.Thoughts,
				m.Tokens.Tool,
				m.Tokens.Total,
				modelForPrice,
				u.prices,
			)
			if us.Total() > 0 {
				key := geminiMessageDedupeKey(ctx.Session, sf.path, m.ID, ts, modelForPrice, us)
				if !contains(ctx.LastIDs, key) && u.state.Seen.First(key, ts) {
					ctx.LastIDs = appendLastID(ctx.LastIDs, key, geminiMaxLastIDs)
					ctx.Sum.Add(us)
					evTS := ts
					if evTS == 0 {
						evTS = info.ModTime().Unix()
					}
					if evTS >= cutoff {
						u.addBucketLocked(evTS, "gemini", modelForPrice, repo, us)
					}
				}
			}
		}
		if canAdvance {
			nextSeq = int64(i + 1)
		}
	}
	ctx.Seq = nextSeq

	if tf == nil {
		tf = &TrackedFile{Kind: "gemini"}
		u.state.Files[sf.path] = tf
	}
	tf.Kind = "gemini"
	tf.Size = info.Size()
	tf.MtimeNS = info.ModTime().UnixNano()
	tf.Ctx = ctx
	u.dirty = true
	u.bumpStateRevLocked()
}
