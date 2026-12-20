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
		u.state.Files[newPath] = &TrackedFile{
			Kind: dshKind,
			Ctx:  cloneParseCtx(tf.Ctx),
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

func parseDSHLogLines(lines [][]byte, path string, customProviders map[string]string, fallbackTS, mtimeUnix, now int64, ctx *ParseCtx, prices *PriceTable, out *ParseOut) bool {
	if len(lines) == 0 {
		return false
	}
	var hdr map[string]any
	if json.Unmarshal(bytes.TrimSpace(lines[0]), &hdr) != nil || strAt(hdr, "type") != "session" {
		return false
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
			turn, step := intAt(ev.data, "turn"), intAt(ev.data, "step")
			slot := dshAttemptSlot{
				counted:  i >= startIdx,
				ts:       ev.ts,
				provider: normProv,
				model:    curModel,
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

	prev := int(ctx.Seq)
	if prev < 0 {
		prev = 0
	}
	if emitLimit < prev {
		ctx.Seq = int64(emitLimit)
		return true
	}
	for i := prev; i < emitLimit; i++ {
		s := slots[i]
		ctx.Seq = int64(i + 1)
		if !s.counted || s.usage.Total() == 0 {
			continue
		}
		us := s.usage
		prices.setEstimate(&us, s.model, PriceExtra{})
		ts := s.ts
		if ts == 0 {
			ts = fallbackTS
		}
		emitUsageWithProvider(ctx, out, ts, s.provider, s.model, us)
	}
	return true
}

func (u *UsageTracker) scanDSHLocked(cutoff, now int64) {
	u.ensureLoaded()
	home := u.dshHome()
	logs := discoverDSHSessionLogs(filepath.Join(home, "sessions"))
	if len(logs) == 0 {
		return
	}
	customProviders := loadDSHCustomProviders(home)
	for _, path := range logs {
		u.scanOneDSHLogLocked(path, customProviders, cutoff, now)
	}
}

func (u *UsageTracker) scanOneDSHLogLocked(path string, customProviders map[string]string, cutoff, now int64) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return
	}
	u.transferDSHGenerationLocked(path)
	size := info.Size()
	mtimeNS := info.ModTime().UnixNano()
	mtimeUnix := info.ModTime().Unix()
	tf := u.state.Files[path]
	if tf == nil && mtimeUnix < cutoff {
		return
	}
	if tf != nil && tf.Size == size && tf.MtimeNS == mtimeNS {
		return
	}

	lines, ok := readDSHLogLines(path)
	if !ok {
		return
	}
	var ctx ParseCtx
	if tf != nil {
		ctx = cloneParseCtx(tf.Ctx)
	}
	var out ParseOut
	if !parseDSHLogLines(lines, path, customProviders, mtimeUnix, mtimeUnix, now, &ctx, u.prices, &out) {
		return
	}
	if tf == nil {
		tf = &TrackedFile{Kind: dshKind}
		u.state.Files[path] = tf
	}
	tf.Ctx = ctx
	tf.Size = size
	tf.MtimeNS = mtimeNS
	u.dirty = true

	repo := repoLabel(tf.Ctx.Cwd)
	for _, ev := range out.Events {
		ts := ev.TS
		if ts == 0 {
			ts = mtimeUnix
		}
		if ts >= cutoff {
			u.addBucketWithProviderLocked(ts, dshKind, ev.Provider, ev.Model, repo, ev.Usage)
		}
	}
}
