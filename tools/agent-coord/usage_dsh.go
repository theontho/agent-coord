package main

// Incremental usage tracker for DeepSeek Harness (`dsh`).
//
// Reads only session logs and profile config dsh already writes locally under
// $DSH_HOME (default ~/.dsh):
//   - $DSH_HOME/sessions/<project>/<session>/session[.vN].jsonl[.zstd]
//   - $DSH_HOME/profiles/*/cordis[.patch].yml (baseURL only, never secrets)
//
// Credential files (.credentials.yaml, .env) are never opened here.

import (
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/klauspost/compress/zstd"
)

const (
	dshKind              = "dsh"
	dshMaxLogBytes       = 64 * 1024 * 1024 // cap per log so corrupt/hostile zstd frames cannot OOM
	dshUnsettledQuietSec = 30
)

var dshLogNameRE = regexp.MustCompile(`^session(?:\.v([1-9][0-9]*))?\.jsonl(\.zstd)?$`)

// dshHomeDir resolves the DeepSeek Harness state directory (~/.dsh or $DSH_HOME).
func dshHomeDir(homeDirPath, override string, useHostEnv bool) string {
	if s := strings.TrimSpace(override); s != "" {
		return expandUser(s)
	}
	if useHostEnv {
		if v := strings.TrimSpace(os.Getenv("DSH_HOME")); v != "" {
			return expandUser(v)
		}
	}
	if homeDirPath == "" {
		homeDirPath = homeDir()
	}
	return filepath.Join(homeDirPath, ".dsh")
}

func (u *UsageTracker) dshHome() string {
	return dshHomeDir(u.opts.HomeDir, u.opts.DSHDir, true)
}

type dshLogCandidate struct {
	path    string
	version int
	zstd    bool
	mtimeNS int64
}

// discoverDSHSessionLogs finds the newest log generation in each session dir.
func discoverDSHSessionLogs(sessionsRoot string) []string {
	info, err := os.Stat(sessionsRoot)
	if err != nil || !info.IsDir() {
		return nil
	}
	newest := map[string]dshLogCandidate{}
	_ = filepath.WalkDir(sessionsRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		m := dshLogNameRE.FindStringSubmatch(d.Name())
		if m == nil {
			return nil
		}
		fi, ferr := os.Stat(path)
		if ferr != nil || !fi.Mode().IsRegular() {
			return nil
		}
		ver := 0
		if m[1] != "" {
			ver, _ = strconv.Atoi(m[1])
		}
		cand := dshLogCandidate{
			path:    path,
			version: ver,
			zstd:    m[2] == ".zstd",
			mtimeNS: fi.ModTime().UnixNano(),
		}
		dir := filepath.Dir(path)
		cur, exists := newest[dir]
		if !exists ||
			cand.version > cur.version ||
			(cand.version == cur.version && cand.zstd && !cur.zstd) ||
			(cand.version == cur.version && cand.zstd == cur.zstd && cand.mtimeNS > cur.mtimeNS) {
			newest[dir] = cand
		}
		return nil
	})
	paths := make([]string, 0, len(newest))
	for _, cand := range newest {
		paths = append(paths, cand.path)
	}
	sort.Strings(paths)
	return paths
}

// transferDSHGenerationLocked moves state from an older session log file in
// the same directory when dsh migrates session.jsonl -> session.v4.jsonl.zstd.
func (u *UsageTracker) transferDSHGenerationLocked(newPath string) {
	if u.state.Files[newPath] != nil {
		return
	}
	newDir := filepath.Dir(newPath)
	keys := make([]string, 0, len(u.state.Files))
	for k := range u.state.Files {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, p := range keys {
		tf := u.state.Files[p]
		if tf == nil || tf.Kind != dshKind || filepath.Dir(p) != newDir {
			continue
		}
		copiedCtx := cloneParseCtx(tf.Ctx)
		copiedCtx.DSHIncremental = false
		copiedCtx.DSHHeaderDone = false
		copiedCtx.DSHSeeded = false
		copiedCtx.DSHSeedDone = false
		copiedCtx.DSHCurProvider = ""
		copiedCtx.DSHCurModel = ""
		copiedCtx.DSHSafeSkip = 0
		u.state.Files[newPath] = &TrackedFile{
			Kind: dshKind,
			Ctx:  copiedCtx,
		}
		delete(u.state.Files, p)
		u.dirty = true
		return
	}
}

func dshProviderFromBaseURL(rawURL string) string {
	s := strings.TrimSpace(rawURL)
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	switch host {
	case "openrouter.ai", "api.openrouter.ai":
		return "openrouter"
	case "api.deepseek.com":
		return "deepseek"
	case "api.anthropic.com":
		return "anthropic"
	case "api.openai.com":
		return "openai"
	case "generativelanguage.googleapis.com":
		return "google"
	case "api.x.ai":
		return "xai"
	case "api.z.ai", "open.bigmodel.cn":
		return "zhipu"
	case "api.minimax.io", "api.minimaxi.com":
		return "minimax"
	case "api.moonshot.ai", "api.moonshot.cn", "api.kimi.com", "api.kimi.ai":
		return "moonshot"
	case "api.groq.com":
		return "groq"
	case "api.mistral.ai":
		return "mistral"
	case "api.fireworks.ai":
		return "fireworks"
	case "api.together.xyz":
		return "together"
	case "api.githubcopilot.com":
		return "github-copilot"
	case "opencode.ai":
		return "opencode"
	default:
		return ""
	}
}

type dshYAMLFrame struct {
	indent int
	key    string
}

// parseDSHCordisProviders extracts custom provider baseURL mappings from a
// cordis.yml or cordis.patch.yml file without reading secret fields.
func parseDSHCordisProviders(data []byte, out map[string]string) {
	var stack []dshYAMLFrame
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimRight(raw, "\r")
		trimmed := strings.TrimLeft(line, " \t")
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(line) - len(trimmed)
		if strings.HasPrefix(trimmed, "-") {
			afterDash := trimmed[1:]
			if afterDash != "" && afterDash[0] != ' ' && afterDash[0] != '\t' {
				continue
			}
			for len(stack) > 0 && stack[len(stack)-1].indent >= indent {
				stack = stack[:len(stack)-1]
			}
			afterTrim := strings.TrimLeft(afterDash, " \t")
			if afterTrim == "" || strings.HasPrefix(afterTrim, "#") {
				continue
			}
			indent += 1 + (len(afterDash) - len(afterTrim))
			trimmed = afterTrim
		}

		key, val, ok := strings.Cut(trimmed, ":")
		if !ok {
			continue
		}
		if val != "" && val[0] != ' ' && val[0] != '\t' {
			continue
		}
		key = strings.Trim(strings.TrimSpace(key), `"'`)
		if key == "" {
			continue
		}
		if idx := strings.Index(val, " #"); idx >= 0 {
			val = val[:idx]
		}
		val = strings.TrimSpace(val)

		for len(stack) > 0 && stack[len(stack)-1].indent >= indent {
			stack = stack[:len(stack)-1]
		}
		if val == "" {
			stack = append(stack, dshYAMLFrame{indent: indent, key: key})
			continue
		}

		lk := strings.ToLower(key)
		if (lk == "baseurl" || lk == "base_url") && len(stack) >= 2 && stack[len(stack)-2].key == "providers" {
			provID := normalizeProvider(stack[len(stack)-1].key)
			if provID == "" {
				continue
			}
			unquoted := strings.Trim(val, `"'`)
			if mapped := dshProviderFromBaseURL(unquoted); mapped != "" {
				out[provID] = mapped
			}
		}
	}
}

// loadDSHCustomProviders scans $DSH_HOME/profiles/*/cordis[.patch].yml for
// custom llm-pi-ai provider baseURL routes.
func loadDSHCustomProviders(dshHome string) map[string]string {
	out := map[string]string{}
	profilesDir := filepath.Join(dshHome, "profiles")
	entries, err := os.ReadDir(profilesDir)
	if err != nil {
		return out
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for _, name := range names {
		for _, fname := range []string{"cordis.yml", "cordis.patch.yml"} {
			data, err := os.ReadFile(filepath.Join(profilesDir, name, fname))
			if err == nil {
				parseDSHCordisProviders(data, out)
			}
		}
	}
	return out
}

func normalizeDSHProvider(raw string, custom map[string]string) string {
	p := normalizeProvider(raw)
	if p == "" {
		return ""
	}
	switch p {
	case "deepseek-official", "deepseek-account", "deepseek":
		return "deepseek"
	}
	if mapped := custom[p]; mapped != "" {
		return mapped
	}
	switch {
	case p == "openrouter" || strings.HasPrefix(p, "openrouter-") || strings.HasPrefix(p, "openrouter_"):
		return "openrouter"
	case strings.HasPrefix(p, "deepseek-") || strings.HasPrefix(p, "deepseek_"):
		return "deepseek"
	default:
		return p
	}
}

// scanZstdCompleteFrames finds the byte bounds [start, end) of every complete
// RFC 8878 zstd frame (standard or skippable) from the start of raw, stopping
// cleanly before any torn/incomplete trailing frame.
type zstdFrameSpan struct {
	start int
	end   int
}

func scanZstdCompleteFrames(raw []byte) []zstdFrameSpan {
	var spans []zstdFrameSpan
	pos := 0
	for pos < len(raw) {
		var hdr zstd.Header
		if err := hdr.Decode(raw[pos:]); err != nil {
			break
		}
		if hdr.Skippable {
			end := pos + hdr.HeaderSize + int(hdr.SkippableSize)
			if hdr.HeaderSize <= 0 || end < pos || end > len(raw) {
				break
			}
			spans = append(spans, zstdFrameSpan{start: pos, end: end})
			pos = end
			continue
		}
		if hdr.HeaderSize <= 0 {
			break
		}
		bpos := pos + hdr.HeaderSize
		valid := true
		for {
			if bpos+3 > len(raw) {
				valid = false
				break
			}
			bh := uint32(raw[bpos]) | uint32(raw[bpos+1])<<8 | uint32(raw[bpos+2])<<16
			last := (bh & 1) == 1
			btype := (bh >> 1) & 3
			bsize := int(bh >> 3)
			bpos += 3
			switch btype {
			case 0, 2: // Raw or Compressed block
				bpos += bsize
			case 1: // RLE block (single repeated byte on wire)
				bpos += 1
			default: // Reserved block type
				valid = false
			}
			if !valid || bpos > len(raw) {
				valid = false
				break
			}
			if last {
				break
			}
		}
		if !valid {
			break
		}
		if hdr.HasCheckSum {
			bpos += 4
			if bpos > len(raw) {
				break
			}
		}
		spans = append(spans, zstdFrameSpan{start: pos, end: bpos})
		pos = bpos
	}
	return spans
}

type dshRawFrame struct {
	startOff       int64
	endOff         int64
	lines          [][]byte
	hasPendingTail bool
}

// readDSHFramesFromOffset reads complete JSONL lines (and exact frame/line byte
// offsets relative to the file start) starting at startOffset. Returns ok=false
// if reading fails or exceeds dshMaxLogBytes.
func readDSHFramesFromOffset(path string, startOffset int64) ([]dshRawFrame, bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()

	if startOffset > 0 {
		if _, err := f.Seek(startOffset, io.SeekStart); err != nil {
			return nil, false
		}
	}

	raw, err := io.ReadAll(io.LimitReader(f, dshMaxLogBytes+1))
	if err != nil || len(raw) > dshMaxLogBytes {
		return nil, false
	}
	if len(raw) == 0 {
		return nil, true
	}

	if !strings.HasSuffix(path, ".zstd") {
		lastNL := bytes.LastIndexByte(raw, '\n')
		if lastNL < 0 {
			return nil, true
		}
		complete := raw[:lastNL]
		lines := bytes.Split(complete, []byte("\n"))
		return []dshRawFrame{{
			startOff: startOffset,
			endOff:   startOffset + int64(lastNL+1),
			lines:    lines,
		}}, true
	}

	spans := scanZstdCompleteFrames(raw)
	if len(spans) == 0 {
		return nil, true
	}
	dec, err := zstd.NewReader(nil, zstd.WithDecoderMaxMemory(dshMaxLogBytes), zstd.WithDecoderConcurrency(1))
	if err != nil {
		return nil, false
	}
	defer dec.Close()

	frames := make([]dshRawFrame, 0, len(spans))
	var pending []byte
	totalDecoded := 0
	chunk := make([]byte, 32*1024)
	for _, sp := range spans {
		if err := dec.Reset(bytes.NewReader(raw[sp.start:sp.end])); err != nil {
			break
		}
		var buf bytes.Buffer
		if len(pending) > 0 {
			buf.Write(pending)
		}
		frameFailed := false
		for {
			n, rerr := dec.Read(chunk)
			if n > 0 {
				totalDecoded += n
				if totalDecoded > dshMaxLogBytes {
					return nil, false
				}
				buf.Write(chunk[:n])
			}
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				frameFailed = true
				break
			}
		}
		if frameFailed && buf.Len() == 0 {
			break
		}
		data := buf.Bytes()
		var lines [][]byte
		hasTail := false
		if len(data) > 0 {
			lastNL := bytes.LastIndexByte(data, '\n')
			if lastNL < 0 {
				pending = append([]byte(nil), data...)
				hasTail = true
			} else {
				if lastNL > 0 {
					lines = bytes.Split(data[:lastNL], []byte("\n"))
				}
				if lastNL+1 < len(data) {
					pending = append([]byte(nil), data[lastNL+1:]...)
					hasTail = true
				} else {
					pending = nil
				}
			}
		}
		frames = append(frames, dshRawFrame{
			startOff:       startOffset + int64(sp.start),
			endOff:         startOffset + int64(sp.end),
			lines:          lines,
			hasPendingTail: hasTail,
		})
		if frameFailed {
			break
		}
	}
	return frames, true
}

// readDSHLogLines reads and (when .zstd) decompresses complete JSONL records
// from a dsh session log, dropping any unfinished trailing line or torn frame.
func readDSHLogLines(path string) ([][]byte, bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()

	var data []byte
	if strings.HasSuffix(path, ".zstd") {
		dec, err := zstd.NewReader(f, zstd.WithDecoderMaxMemory(dshMaxLogBytes), zstd.WithDecoderConcurrency(1))
		if err != nil {
			return nil, false
		}
		defer dec.Close()
		var buf bytes.Buffer
		chunk := make([]byte, 32*1024)
		for {
			n, rerr := dec.Read(chunk)
			if n > 0 {
				if buf.Len()+n > dshMaxLogBytes {
					return nil, false
				}
				buf.Write(chunk[:n])
			}
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				// Keep the valid decompressed prefix before a torn trailing frame.
				break
			}
		}
		data = buf.Bytes()
	} else {
		raw, err := io.ReadAll(io.LimitReader(f, dshMaxLogBytes+1))
		if err != nil || len(raw) > dshMaxLogBytes {
			return nil, false
		}
		data = raw
	}

	rawLines := bytes.Split(data, []byte("\n"))
	if len(rawLines) <= 1 {
		return nil, true
	}
	return rawLines[:len(rawLines)-1], true
}

type dshEvent struct {
	kind string
	ts   int64
	data map[string]any
}

type dshSlotKey struct {
	turn  int64
	step  int64
	valid bool
}

type dshAttemptSlot struct {
	counted  bool
	ts       int64
	provider string
	model    string
	genID    string
	usage    TokenUsage
	settled  bool
}

func dshUsageMap(kind string, data map[string]any) map[string]any {
	if kind == "assistant/message" {
		if u, ok := data["usage"].(map[string]any); ok {
			return u
		}
	}
	stream, ok := data["stream"].([]any)
	if !ok {
		return nil
	}
	for i := len(stream) - 1; i >= 0; i-- {
		rec, ok := stream[i].(map[string]any)
		if !ok || strAt(rec, "type") != "chunk" {
			continue
		}
		ch, ok := rec["chunk"].(map[string]any)
		if !ok || strAt(ch, "type") != "usage" {
			continue
		}
		if u, ok := ch["usage"].(map[string]any); ok {
			return u
		}
	}
	return nil
}

type dshParsedLog struct {
	slots     []dshAttemptSlot
	emitLimit int
}

func parseDSHLogSlots(lines [][]byte, path string, customProviders map[string]string, mtimeUnix, now int64, ctx *ParseCtx) (dshParsedLog, bool) {
	if len(lines) == 0 {
		return dshParsedLog{}, false
	}
	var hdr map[string]any
	if json.Unmarshal(bytes.TrimSpace(lines[0]), &hdr) != nil || strAt(hdr, "type") != "session" {
		return dshParsedLog{}, false
	}

	sid := firstNonEmptyTrimmed(strAt(hdr, "id"), filepath.Base(filepath.Dir(path)))
	setNonEmpty(&ctx.Session, sid)
	setNonEmpty(&ctx.Cwd, strAt(hdr, "cwd"))

	isSeeded, _ := hdr["isSeeded"].(bool)
	origin := strings.ToLower(strings.TrimSpace(strAt(hdr, "origin")))
	parentSess := strings.TrimSpace(strAt(hdr, "parentSession"))
	depth := intAt(hdr, "delegationDepth")
	if (origin == "subagent" || depth > 0) && parentSess != "" {
		ctx.Sub = true
		setNonEmpty(&ctx.ParentSession, parentSess)
	}
	if hdrTS := parseUsageTime(hdr["createdAt"]); hdrTS > 0 {
		updateSpan(ctx, hdrTS)
	}

	events := make([]dshEvent, 0, len(lines)-1)
	for _, raw := range lines[1:] {
		raw = bytes.TrimSpace(raw)
		if len(raw) < 2 || raw[0] != '{' {
			continue
		}
		var obj map[string]any
		if json.Unmarshal(raw, &obj) != nil {
			continue
		}
		d, _ := obj["data"].(map[string]any)
		events = append(events, dshEvent{
			kind: strAt(obj, "type"),
			ts:   parseUsageTime(obj["time"]),
			data: d,
		})
	}

	startIdx := 0
	if isSeeded {
		for i, ev := range events {
			if ev.kind == "session/end-seed" {
				if inherited, _ := ev.data["inherited"].(bool); inherited {
					startIdx = i + 1
				}
			}
		}
	}

	var curProvider, curModel string
	var slots []dshAttemptSlot
	var lastKey dshSlotKey
	turnOpen := false

	for i, ev := range events {
		switch ev.kind {
		case "session/title":
			setNonEmpty(&ctx.Title, strings.TrimSpace(strAt(ev.data, "title")))
		case "subagent/descriptor":
			if ctx.Title == "" {
				setNonEmpty(&ctx.Title, strings.TrimSpace(strAt(ev.data, "label")))
			}
		case "model/selection":
			if p := strings.TrimSpace(strAt(ev.data, "provider")); p != "" {
				curProvider = p
			}
			if m := strings.TrimSpace(strAt(ev.data, "model")); m != "" {
				curModel = m
			}
		case "request/header":
			if p := strings.TrimSpace(strAt(ev.data, "header", "config", "provider")); p != "" {
				curProvider = p
			}
			if m := strings.TrimSpace(strAt(ev.data, "header", "config", "model")); m != "" {
				curModel = m
			}
		case "turn/start":
			turnOpen = true
			updateSpan(ctx, ev.ts)
		case "turn/end":
			turnOpen = false
			lastKey.valid = false
			updateSpan(ctx, ev.ts)
		case "step/end":
			lastKey.valid = false
		case "llm/retry-started":
			turn, step := intAt(ev.data, "turn"), intAt(ev.data, "step")
			if lastKey.valid && lastKey.turn == turn && lastKey.step == step {
				lastKey.valid = false
			}
		case "assistant/message", "assistant/attempt":
			uMap := dshUsageMap(ev.kind, ev.data)
			if uMap == nil {
				continue
			}
			us := TokenUsage{
				Input:      intAt(uMap, "inputTokens"),
				Output:     intAt(uMap, "outputTokens"),
				CacheRead:  intAt(uMap, "cacheReadTokens"),
				CacheWrite: intAt(uMap, "cacheWriteTokens"),
				Reasoning:  intAt(uMap, "reasoningTokens"),
			}
			normProv := normalizeDSHProvider(curProvider, customProviders)
			var genID string
			if ev.kind == "assistant/message" && normProv == "openrouter" {
				if id := strings.TrimSpace(strAt(ev.data, "message", "source", "replayState", "response", "responseId")); strings.HasPrefix(id, "gen-") {
					genID = id
				}
			}
			turn, step := intAt(ev.data, "turn"), intAt(ev.data, "step")
			slot := dshAttemptSlot{
				counted:  i >= startIdx,
				ts:       ev.ts,
				provider: normProv,
				model:    curModel,
				genID:    genID,
				usage:    us,
				settled:  ev.kind == "assistant/message",
			}
			if lastKey.valid && lastKey.turn == turn && lastKey.step == step && len(slots) > 0 {
				slots[len(slots)-1] = slot
			} else {
				slots = append(slots, slot)
			}
			lastKey = dshSlotKey{turn: turn, step: step, valid: true}
		}
	}

	ctx.TurnOpen = turnOpen
	if normProv := normalizeDSHProvider(curProvider, customProviders); normProv != "" {
		setNonEmpty(&ctx.Provider, normProv)
	}
	setNonEmpty(&ctx.Model, curModel)

	emitLimit := len(slots)
	if emitLimit > 0 && !slots[emitLimit-1].settled && lastKey.valid && now-mtimeUnix < dshUnsettledQuietSec {
		emitLimit--
	}
	return dshParsedLog{slots: slots, emitLimit: emitLimit}, true
}

func emitDSHParsedLog(parsed dshParsedLog, fallbackTS int64, ctx *ParseCtx, prices *PriceTable, genCache *OpenRouterGenCache, out *ParseOut) {
	prev := int(ctx.Seq)
	if prev < 0 {
		prev = 0
	}
	if parsed.emitLimit < prev {
		ctx.Seq = int64(parsed.emitLimit)
		return
	}
	for i := prev; i < parsed.emitLimit; i++ {
		s := parsed.slots[i]
		ctx.Seq = int64(i + 1)
		if !s.counted || s.usage.Total() == 0 {
			continue
		}
		us := s.usage
		if s.genID != "" && genCache != nil {
			if rec, ok := genCache.Entries[s.genID]; ok {
				us.Cost = optCost(rec.TotalCost, true)
			}
		}
		if us.Cost == nil {
			prices.setEstimateWithProvider(&us, s.provider, s.model, PriceExtra{})
		}
		ts := s.ts
		if ts == 0 {
			ts = fallbackTS
		}
		emitUsageWithProvider(ctx, out, ts, s.provider, s.model, us)
	}
}

func parseDSHLogLines(lines [][]byte, path string, customProviders map[string]string, fallbackTS, mtimeUnix, now int64, ctx *ParseCtx, prices *PriceTable, out *ParseOut) bool {
	parsed, ok := parseDSHLogSlots(lines, path, customProviders, mtimeUnix, now, ctx)
	if !ok {
		return false
	}
	emitDSHParsedLog(parsed, fallbackTS, ctx, prices, nil, out)
	return true
}

type pendingDSHFile struct {
	path        string
	size        int64
	mtimeNS     int64
	mtimeUnix   int64
	nextOffset  int64
	skipSlots   int
	tf          *TrackedFile
	ctx         ParseCtx
	parsed      dshParsedLog
	incremental bool
}

func applyDSHHeaderLine(line []byte, path string, ctx *ParseCtx) bool {
	var hdr map[string]any
	if json.Unmarshal(bytes.TrimSpace(line), &hdr) != nil || strAt(hdr, "type") != "session" {
		return false
	}
	sid := firstNonEmptyTrimmed(strAt(hdr, "id"), filepath.Base(filepath.Dir(path)))
	setNonEmpty(&ctx.Session, sid)
	setNonEmpty(&ctx.Cwd, strAt(hdr, "cwd"))

	isSeeded, _ := hdr["isSeeded"].(bool)
	ctx.DSHSeeded = isSeeded
	ctx.DSHSeedDone = !isSeeded

	origin := strings.ToLower(strings.TrimSpace(strAt(hdr, "origin")))
	parentSess := strings.TrimSpace(strAt(hdr, "parentSession"))
	depth := intAt(hdr, "delegationDepth")
	if (origin == "subagent" || depth > 0) && parentSess != "" {
		ctx.Sub = true
		setNonEmpty(&ctx.ParentSession, parentSess)
	}
	if hdrTS := parseUsageTime(hdr["createdAt"]); hdrTS > 0 {
		updateSpan(ctx, hdrTS)
	}
	ctx.DSHHeaderDone = true
	return true
}

func parseDSHFramesIncremental(frames []dshRawFrame, startOffset int64, path string, customProviders map[string]string, mtimeUnix, now int64, ctx *ParseCtx) (parsed dshParsedLog, nextOffset int64, nextCtx ParseCtx, ok bool) {
	if len(frames) == 0 {
		return dshParsedLog{}, startOffset, cloneParseCtx(*ctx), true
	}

	var slots []dshAttemptSlot
	var lastKey dshSlotKey
	hasTrailingUnsettled := func() bool {
		return len(slots) > 0 && !slots[len(slots)-1].settled && lastKey.valid && now-mtimeUnix < dshUnsettledQuietSec
	}

	safeOffset := startOffset
	safeSlotCount := 0
	safeCtx := cloneParseCtx(*ctx)

	curProv := ctx.DSHCurProvider
	curModel := ctx.DSHCurModel
	turnOpen := ctx.TurnOpen
	headerDone := ctx.DSHHeaderDone

	for _, fr := range frames {
		for _, raw := range fr.lines {
			trimmed := bytes.TrimSpace(raw)
			if len(trimmed) < 2 || trimmed[0] != '{' {
				continue
			}
			if !headerDone {
				if applyDSHHeaderLine(trimmed, path, ctx) {
					headerDone = true
					continue
				}
				return dshParsedLog{}, 0, ParseCtx{}, false
			}
			var obj map[string]any
			if json.Unmarshal(trimmed, &obj) != nil {
				continue
			}
			kind := strAt(obj, "type")
			ts := parseUsageTime(obj["time"])
			data, _ := obj["data"].(map[string]any)

			switch kind {
			case "session/end-seed":
				if inherited, _ := data["inherited"].(bool); inherited {
					slots = slots[:0]
					lastKey.valid = false
					ctx.DSHSeedDone = true
				}
			case "session/title":
				setNonEmpty(&ctx.Title, strings.TrimSpace(strAt(data, "title")))
			case "subagent/descriptor":
				if ctx.Title == "" {
					setNonEmpty(&ctx.Title, strings.TrimSpace(strAt(data, "label")))
				}
			case "model/selection":
				if p := strings.TrimSpace(strAt(data, "provider")); p != "" {
					curProv = p
				}
				if m := strings.TrimSpace(strAt(data, "model")); m != "" {
					curModel = m
				}
			case "request/header":
				if p := strings.TrimSpace(strAt(data, "header", "config", "provider")); p != "" {
					curProv = p
				}
				if m := strings.TrimSpace(strAt(data, "header", "config", "model")); m != "" {
					curModel = m
				}
			case "turn/start":
				turnOpen = true
				updateSpan(ctx, ts)
			case "turn/end":
				turnOpen = false
				lastKey.valid = false
				updateSpan(ctx, ts)
			case "step/end":
				lastKey.valid = false
			case "llm/retry-started":
				turn, step := intAt(data, "turn"), intAt(data, "step")
				if lastKey.valid && lastKey.turn == turn && lastKey.step == step {
					lastKey.valid = false
				}
			case "assistant/message", "assistant/attempt":
				uMap := dshUsageMap(kind, data)
				if uMap == nil {
					continue
				}
				us := TokenUsage{
					Input:      intAt(uMap, "inputTokens"),
					Output:     intAt(uMap, "outputTokens"),
					CacheRead:  intAt(uMap, "cacheReadTokens"),
					CacheWrite: intAt(uMap, "cacheWriteTokens"),
					Reasoning:  intAt(uMap, "reasoningTokens"),
				}
				normProv := normalizeDSHProvider(curProv, customProviders)
				var genID string
				if kind == "assistant/message" && normProv == "openrouter" {
					if id := strings.TrimSpace(strAt(data, "message", "source", "replayState", "response", "responseId")); strings.HasPrefix(id, "gen-") {
						genID = id
					}
				}
				turn, step := intAt(data, "turn"), intAt(data, "step")
				slot := dshAttemptSlot{
					counted:  true,
					ts:       ts,
					provider: normProv,
					model:    curModel,
					genID:    genID,
					usage:    us,
					settled:  kind == "assistant/message",
				}
				if lastKey.valid && lastKey.turn == turn && lastKey.step == step && len(slots) > 0 {
					slots[len(slots)-1] = slot
				} else {
					slots = append(slots, slot)
				}
				lastKey = dshSlotKey{turn: turn, step: step, valid: true}
			}
		}
		if !headerDone {
			continue
		}
		ctx.TurnOpen = turnOpen
		ctx.DSHCurProvider = curProv
		ctx.DSHCurModel = curModel
		if normProv := normalizeDSHProvider(curProv, customProviders); normProv != "" {
			setNonEmpty(&ctx.Provider, normProv)
		}
		setNonEmpty(&ctx.Model, curModel)
		ctx.DSHIncremental = true

		// Hold offset before any trailing unsettled attempt (or pending seed / partial line)
		// until settled or quiet timeout elapses so zero slots are duplicated or lost.
		waitingSeed := ctx.DSHSeeded && !ctx.DSHSeedDone && now-mtimeUnix < dshUnsettledQuietSec
		if !hasTrailingUnsettled() && !waitingSeed && !fr.hasPendingTail {
			safeOffset = fr.endOff
			safeSlotCount = len(slots)
			safeCtx = cloneParseCtx(*ctx)
		}
	}

	if !headerDone {
		return dshParsedLog{}, 0, ParseCtx{}, false
	}

	// If the trailing frame ended with an unsettled attempt within the quiet
	// window (or an unfinished line), emit any already-settled slots up to
	// len(slots)-1 while holding offset at safeOffset and recording how many
	// slots past safeOffset were already emitted in DSHSafeSkip.
	emitLimit := len(slots)
	trailingUnsettled := hasTrailingUnsettled()
	if trailingUnsettled {
		emitLimit = len(slots) - 1
	} else if frTrailingPending(frames) {
		emitLimit = safeSlotCount
	}
	if trailingUnsettled || frTrailingPending(frames) {
		extraEmitted := max(0, emitLimit-safeSlotCount)
		safeCtx.DSHSafeSkip = int64(extraEmitted)
		safeCtx.DSHIncremental = true
		slots = slots[:emitLimit]
		return dshParsedLog{slots: slots, emitLimit: emitLimit}, safeOffset, safeCtx, true
	}

	lastFr := frames[len(frames)-1]
	safeOffset = lastFr.endOff
	safeCtx = cloneParseCtx(*ctx)
	safeCtx.DSHSafeSkip = 0
	return dshParsedLog{slots: slots, emitLimit: emitLimit}, safeOffset, safeCtx, true
}

func frTrailingPending(frames []dshRawFrame) bool {
	return len(frames) > 0 && frames[len(frames)-1].hasPendingTail
}

func emitDSHParsedSlotsFrom(parsed dshParsedLog, startSlot int, fallbackTS int64, ctx *ParseCtx, prices *PriceTable, genCache *OpenRouterGenCache, out *ParseOut) {
	if startSlot < 0 {
		startSlot = 0
	}
	for i := startSlot; i < parsed.emitLimit; i++ {
		s := parsed.slots[i]
		ctx.Seq++
		if !s.counted || s.usage.Total() == 0 {
			continue
		}
		us := s.usage
		if s.genID != "" && genCache != nil {
			if rec, ok := genCache.Entries[s.genID]; ok {
				us.Cost = optCost(rec.TotalCost, true)
			}
		}
		if us.Cost == nil {
			prices.setEstimateWithProvider(&us, s.provider, s.model, PriceExtra{})
		}
		ts := s.ts
		if ts == 0 {
			ts = fallbackTS
		}
		emitUsageWithProvider(ctx, out, ts, s.provider, s.model, us)
	}
}

func (u *UsageTracker) scanDSHLocked(cutoff, now int64) {
	u.ensureLoaded()
	home := u.dshHome()
	logs := discoverDSHSessionLogs(filepath.Join(home, "sessions"))
	if len(logs) == 0 {
		return
	}
	customProviders := loadDSHCustomProviders(home)
	genCachePath := openRouterGenCachePathForState(u.opts.StatePath)
	genCache := readOpenRouterGenCache(genCachePath)

	var pending []pendingDSHFile
	for _, path := range logs {
		info, err := os.Stat(path)
		if err != nil || info.IsDir() {
			continue
		}
		u.transferDSHGenerationLocked(path)
		size := info.Size()
		mtimeNS := info.ModTime().UnixNano()
		mtimeUnix := info.ModTime().Unix()
		tf := u.state.Files[path]
		if tf == nil && mtimeUnix < cutoff {
			continue
		}
		if tf != nil && tf.Size == size && tf.MtimeNS == mtimeNS {
			continue
		}

		var startOff int64
		var skipSlots int
		var ctx ParseCtx
		if tf != nil {
			ctx = cloneParseCtx(tf.Ctx)
			if size < tf.Offset {
				startOff = 0
				ctx.Seq = 0
				ctx.DSHIncremental = false
				ctx.DSHHeaderDone = false
				ctx.DSHSeeded = false
				ctx.DSHSeedDone = false
				ctx.DSHCurProvider = ""
				ctx.DSHCurModel = ""
				ctx.DSHSafeSkip = 0
			} else if tf.Ctx.DSHIncremental {
				startOff = tf.Offset
				skipSlots = int(tf.Ctx.DSHSafeSkip)
			} else {
				// Upgrade legacy entry (DSHIncremental == false) from offset 0 without
				// double-counting slots already recorded in tf.Ctx.Seq.
				startOff = 0
				skipSlots = int(tf.Ctx.Seq)
				ctx.DSHHeaderDone = false
				ctx.DSHSeeded = false
				ctx.DSHSeedDone = false
				ctx.DSHCurProvider = ""
				ctx.DSHCurModel = ""
				ctx.DSHSafeSkip = 0
			}
		}

		frames, ok := readDSHFramesFromOffset(path, startOff)
		if !ok {
			continue
		}
		if len(frames) == 0 {
			// No new complete frames/lines yet (e.g. torn trailing frame),
			// but refresh Size/MtimeNS if tracked so identical bytes aren't rechecked repeatedly.
			if tf != nil {
				tf.Size = size
				tf.MtimeNS = mtimeNS
				u.dirty = true
			}
			continue
		}
		parsed, nextOff, nextCtx, ok := parseDSHFramesIncremental(frames, startOff, path, customProviders, mtimeUnix, now, &ctx)
		if !ok {
			continue
		}
		if parsed.emitLimit < skipSlots {
			// File shrank slots relative to Seq; avoid negative slice bounds.
			nextCtx.Seq = max(0, nextCtx.Seq-int64(skipSlots-parsed.emitLimit))
			skipSlots = parsed.emitLimit
		}
		pending = append(pending, pendingDSHFile{
			path:        path,
			size:        size,
			mtimeNS:     mtimeNS,
			mtimeUnix:   mtimeUnix,
			nextOffset:  nextOff,
			skipSlots:   skipSlots,
			tf:          tf,
			ctx:         nextCtx,
			parsed:      parsed,
			incremental: true,
		})
	}
	if len(pending) == 0 {
		return
	}

	if u.opts.AllowNetPriceRefresh {
		// Resolve newest pending OpenRouter generation IDs first (bounded per scan).
		order := make([]int, len(pending))
		for i := range order {
			order[i] = i
		}
		sort.Slice(order, func(i, j int) bool {
			return pending[order[i]].mtimeNS > pending[order[j]].mtimeNS
		})
		var reqs []openRouterGenReq
		for _, idx := range order {
			p := &pending[idx]
			start := max(0, p.skipSlots)
			for j := p.parsed.emitLimit - 1; j >= start; j-- {
				s := p.parsed.slots[j]
				if s.counted && s.genID != "" {
					if _, ok := genCache.Entries[s.genID]; !ok {
						reqs = append(reqs, openRouterGenReq{id: s.genID, requestedModel: s.model})
						if len(reqs) >= openRouterGenMaxPerScan {
							break
						}
					}
				}
			}
			if len(reqs) >= openRouterGenMaxPerScan {
				break
			}
		}
		if len(reqs) > 0 {
			if resolved := resolveOpenRouterGenerations(genCache, reqs, openRouterGenMaxPerScan, now); resolved > 0 {
				if genCachePath != "" {
					_ = writeOpenRouterGenCache(genCachePath, genCache, now)
				}
				if observed := deriveOpenRouterObservedRates(genCache, now); len(observed) > 0 && u.opts.CatalogPath != "" {
					if updateCatalogObservedRates(u.opts.CatalogPath, observed) {
						u.prices = loadPriceTableWithCatalog(u.opts.ConfigDir, u.opts.CatalogPath)
					}
				}
			}
		}
	}

	for i := range pending {
		p := &pending[i]
		var out ParseOut
		emitDSHParsedSlotsFrom(p.parsed, p.skipSlots, p.mtimeUnix, &p.ctx, u.prices, genCache, &out)
		tf := p.tf
		if tf == nil {
			tf = &TrackedFile{Kind: dshKind}
			u.state.Files[p.path] = tf
		}
		tf.Ctx = p.ctx
		tf.Offset = p.nextOffset
		tf.Size = p.size
		tf.MtimeNS = p.mtimeNS
		u.dirty = true

		repo := repoLabel(tf.Ctx.Cwd)
		for _, ev := range out.Events {
			ts := ev.TS
			if ts == 0 {
				ts = p.mtimeUnix
			}
			if ts >= cutoff {
				u.addBucketWithProviderLocked(ts, dshKind, ev.Provider, ev.Model, repo, ev.Usage)
			}
		}
	}
}

func collectRecentDSHOpenRouterGenIDs(dshHome string, limit int) []openRouterGenReq {
	if limit <= 0 || strings.TrimSpace(dshHome) == "" {
		return nil
	}
	logs := discoverDSHSessionLogs(filepath.Join(dshHome, "sessions"))
	if len(logs) == 0 {
		return nil
	}
	type logInfo struct {
		path    string
		mtimeNS int64
	}
	ranked := make([]logInfo, 0, len(logs))
	for _, p := range logs {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			ranked = append(ranked, logInfo{path: p, mtimeNS: fi.ModTime().UnixNano()})
		}
	}
	sort.Slice(ranked, func(i, j int) bool {
		return ranked[i].mtimeNS > ranked[j].mtimeNS
	})

	customProviders := loadDSHCustomProviders(dshHome)
	var reqs []openRouterGenReq
	seen := map[string]bool{}
	for _, item := range ranked {
		lines, ok := readDSHLogLines(item.path)
		if !ok {
			continue
		}
		var ctx ParseCtx
		parsed, ok := parseDSHLogSlots(lines, item.path, customProviders, 0, 0, &ctx)
		if !ok {
			continue
		}
		for j := parsed.emitLimit - 1; j >= 0; j-- {
			s := parsed.slots[j]
			if !s.counted || s.genID == "" || seen[s.genID] {
				continue
			}
			seen[s.genID] = true
			reqs = append(reqs, openRouterGenReq{id: s.genID, requestedModel: s.model})
			if len(reqs) >= limit {
				return reqs
			}
		}
	}
	return reqs
}
