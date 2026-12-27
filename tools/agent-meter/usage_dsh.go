package meter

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
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
)

var (
	dshZstdDecPool = sync.Pool{
		New: func() any {
			dec, err := zstd.NewReader(nil, zstd.WithDecoderMaxMemory(dshMaxLogBytes), zstd.WithDecoderConcurrency(1))
			if err != nil {
				return nil
			}
			return dec
		},
	}
	dshChunkPool = sync.Pool{
		New: func() any {
			b := make([]byte, 32*1024)
			return &b
		},
	}
)

func getDSHZstdDecoder() (*zstd.Decoder, error) {
	if dec, ok := dshZstdDecPool.Get().(*zstd.Decoder); ok && dec != nil {
		return dec, nil
	}
	return zstd.NewReader(nil, zstd.WithDecoderMaxMemory(dshMaxLogBytes), zstd.WithDecoderConcurrency(1))
}

func putDSHZstdDecoder(dec *zstd.Decoder) {
	if dec == nil {
		return
	}
	_ = dec.Reset(nil)
	dshZstdDecPool.Put(dec)
}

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

func buildDSHDirIndex(files map[string]*TrackedFile) map[string]string {
	idx := make(map[string]string)
	for p, tf := range files {
		if tf == nil || tf.Kind != dshKind {
			continue
		}
		dir := filepath.Dir(p)
		if prev, exists := idx[dir]; !exists || p < prev {
			idx[dir] = p
		}
	}
	return idx
}

// transferDSHGenerationWithIndexLocked moves state from an older session log file
// in the same directory when dsh migrates session.jsonl -> session.v4.jsonl.zstd.
func (u *UsageTracker) transferDSHGenerationWithIndexLocked(newPath string, idxPtr *map[string]string) {
	if u.state.Files[newPath] != nil {
		return
	}
	newDir := filepath.Dir(newPath)
	var oldPath string
	var oldTF *TrackedFile
	if idxPtr != nil {
		if *idxPtr == nil {
			*idxPtr = buildDSHDirIndex(u.state.Files)
		}
		if p, ok := (*idxPtr)[newDir]; ok && p != newPath {
			oldPath = p
			oldTF = u.state.Files[p]
		}
	} else {
		for k, tf := range u.state.Files {
			if tf == nil || tf.Kind != dshKind || filepath.Dir(k) != newDir {
				continue
			}
			if oldPath == "" || k < oldPath {
				oldPath = k
				oldTF = tf
			}
		}
	}
	if oldTF == nil {
		return
	}
	copiedCtx := cloneParseCtx(oldTF.Ctx)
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
	delete(u.state.Files, oldPath)
	if idxPtr != nil && *idxPtr != nil {
		(*idxPtr)[newDir] = newPath
	}
	u.dirty = true
	u.bumpStateRevLocked()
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

	var raw []byte
	if fi, serr := f.Stat(); serr == nil && fi.Mode().IsRegular() {
		rem := fi.Size() - startOffset
		if rem <= 0 {
			return nil, true
		}
		if rem > dshMaxLogBytes {
			return nil, false
		}
		raw = make([]byte, rem)
		n, rerr := io.ReadFull(f, raw)
		if rerr != nil && rerr != io.EOF && rerr != io.ErrUnexpectedEOF {
			return nil, false
		}
		raw = raw[:n]
	} else {
		var rerr error
		raw, rerr = io.ReadAll(io.LimitReader(f, dshMaxLogBytes+1))
		if rerr != nil || len(raw) > dshMaxLogBytes {
			return nil, false
		}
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
	dec, err := getDSHZstdDecoder()
	if err != nil {
		return nil, false
	}
	defer putDSHZstdDecoder(dec)

	frames := make([]dshRawFrame, 0, len(spans))
	var pending []byte
	totalDecoded := 0
	chunkPtr := dshChunkPool.Get().(*[]byte)
	chunk := *chunkPtr
	defer dshChunkPool.Put(chunkPtr)
	var br bytes.Reader
	for _, sp := range spans {
		br.Reset(raw[sp.start:sp.end])
		if err := dec.Reset(&br); err != nil {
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

// readDSHLogBytesReuse reads and (when .zstd) decompresses a dsh session log
// into buf, reusing *dec and chunk across calls when provided. The returned
// slice aliases buf.Bytes() until the next call.
func readDSHLogBytesReuse(path string, dec **zstd.Decoder, buf *bytes.Buffer, chunk []byte) ([]byte, bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()

	if buf == nil {
		buf = &bytes.Buffer{}
	} else {
		buf.Reset()
	}

	if strings.HasSuffix(path, ".zstd") {
		var d *zstd.Decoder
		if dec != nil && *dec != nil {
			d = *dec
			if err := d.Reset(f); err != nil {
				return nil, false
			}
		} else {
			var cerr error
			d, cerr = getDSHZstdDecoder()
			if cerr != nil {
				return nil, false
			}
			if err := d.Reset(f); err != nil {
				putDSHZstdDecoder(d)
				return nil, false
			}
			if dec != nil {
				*dec = d
			} else {
				defer putDSHZstdDecoder(d)
			}
		}
		if len(chunk) == 0 {
			chunkPtr := dshChunkPool.Get().(*[]byte)
			chunk = *chunkPtr
			defer dshChunkPool.Put(chunkPtr)
		}
		for {
			n, rerr := d.Read(chunk)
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
		return buf.Bytes(), true
	}
	if fi, serr := f.Stat(); serr == nil {
		if fi.Size() > dshMaxLogBytes {
			return nil, false
		}
		if fi.Size() > 0 && int64(buf.Cap()) < fi.Size() {
			buf.Grow(int(fi.Size()))
		}
	}
	n, err := io.Copy(buf, io.LimitReader(f, dshMaxLogBytes+1))
	if err != nil || n > dshMaxLogBytes {
		return nil, false
	}
	return buf.Bytes(), true
}

// readDSHLogBytes reads and (when .zstd) decompresses a dsh session log into
// raw bytes, keeping any valid decompressed prefix before a torn trailing frame.
func readDSHLogBytes(path string) ([]byte, bool) {
	return readDSHLogBytesReuse(path, nil, nil, nil)
}

// readDSHLogLines reads and (when .zstd) decompresses complete JSONL records
// from a dsh session log, dropping any unfinished trailing line or torn frame.
func readDSHLogLines(path string) ([][]byte, bool) {
	data, ok := readDSHLogBytes(path)
	if !ok {
		return nil, false
	}
	rawLines := bytes.Split(data, []byte("\n"))
	if len(rawLines) <= 1 {
		return nil, true
	}
	return rawLines[:len(rawLines)-1], true
}

type dshFastEvent struct {
	kind      string
	ts        int64
	inherited bool
	title     string
	label     string
	provider  string
	model     string
	turn      int64
	step      int64
	hasUsage  bool
	usage     TokenUsage
	genID     string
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

func canonicalDSHEventKind(b []byte) string {
	switch string(b) {
	case "session/end-seed":
		return "session/end-seed"
	case "session/title":
		return "session/title"
	case "subagent/descriptor":
		return "subagent/descriptor"
	case "model/selection":
		return "model/selection"
	case "request/header":
		return "request/header"
	case "turn/start":
		return "turn/start"
	case "turn/end":
		return "turn/end"
	case "step/end":
		return "step/end"
	case "llm/retry-started":
		return "llm/retry-started"
	case "assistant/message":
		return "assistant/message"
	case "assistant/attempt":
		return "assistant/attempt"
	default:
		return ""
	}
}

func scanReadString(s *jsonFilterScanner) string {
	raw, escaped, isStr := s.readStringBytes()
	if !isStr || len(raw) == 0 {
		return ""
	}
	if !escaped {
		return string(raw)
	}
	var out string
	if json.Unmarshal(raw, &out) != nil {
		return ""
	}
	return out
}

func scanDSHUsageObj(s *jsonFilterScanner, depth int) (TokenUsage, bool) {
	var us TokenUsage
	ok := s.scanSubObject(depth, func(k []byte, s *jsonFilterScanner) bool {
		switch string(k) {
		case "inputTokens":
			us.Input = s.readInt64()
			return true
		case "outputTokens":
			us.Output = s.readInt64()
			return true
		case "cacheReadTokens":
			us.CacheRead = s.readInt64()
			return true
		case "cacheWriteTokens":
			us.CacheWrite = s.readInt64()
			return true
		case "reasoningTokens":
			us.Reasoning = s.readInt64()
			return true
		default:
			return false
		}
	})
	return us, ok
}

func scanDSHStreamUsage(s *jsonFilterScanner, depth int) (TokenUsage, bool) {
	s.skipWS()
	if s.i >= len(s.b) || s.b[s.i] != '[' {
		if !s.skipValue(depth) {
			s.failed = true
		}
		return TokenUsage{}, false
	}
	s.i++
	s.skipWS()
	if s.i < len(s.b) && s.b[s.i] == ']' {
		s.i++
		return TokenUsage{}, false
	}
	var lastUsage TokenUsage
	found := false
	for {
		s.skipWS()
		if s.i < len(s.b) && s.b[s.i] == '{' {
			isChunkRec := false
			var chunkUsage TokenUsage
			hasChunkUsage := false
			s.scanObject(depth+1, func(k []byte, s *jsonFilterScanner) bool {
				switch string(k) {
				case "type":
					isChunkRec = s.readStringEquals([]byte("chunk"))
					return true
				case "chunk":
					isUsageChunk := false
					var cu TokenUsage
					gotU := false
					s.scanSubObject(depth+2, func(ck []byte, s *jsonFilterScanner) bool {
						switch string(ck) {
						case "type":
							isUsageChunk = s.readStringEquals([]byte("usage"))
							return true
						case "usage":
							cu, gotU = scanDSHUsageObj(s, depth+3)
							return true
						default:
							return false
						}
					})
					if isUsageChunk && gotU {
						chunkUsage = cu
						hasChunkUsage = true
					}
					return true
				default:
					return false
				}
			})
			if isChunkRec && hasChunkUsage {
				lastUsage = chunkUsage
				found = true
			}
		} else {
			if !s.skipValue(depth + 1) {
				s.failed = true
				return TokenUsage{}, false
			}
		}
		if s.failed {
			return TokenUsage{}, false
		}
		s.skipWS()
		if s.i >= len(s.b) {
			s.failed = true
			return TokenUsage{}, false
		}
		if s.b[s.i] == ',' {
			s.i++
			continue
		}
		if s.b[s.i] == ']' {
			s.i++
			return lastUsage, found
		}
		s.failed = true
		return TokenUsage{}, false
	}
}

func scanDSHDataObject(s *jsonFilterScanner, depth int, kind string, ev *dshFastEvent) {
	var streamUsage TokenUsage
	hasStreamUsage := false
	s.scanSubObject(depth, func(k []byte, s *jsonFilterScanner) bool {
		switch kind {
		case "session/end-seed":
			if string(k) == "inherited" {
				ev.inherited = s.readBool()
				return true
			}
		case "session/title":
			if string(k) == "title" {
				ev.title = strings.TrimSpace(scanReadString(s))
				return true
			}
		case "subagent/descriptor":
			if string(k) == "label" {
				ev.label = strings.TrimSpace(scanReadString(s))
				return true
			}
		case "model/selection":
			switch string(k) {
			case "provider":
				ev.provider = strings.TrimSpace(scanReadString(s))
				return true
			case "model":
				ev.model = strings.TrimSpace(scanReadString(s))
				return true
			}
		case "request/header":
			if string(k) == "header" {
				s.scanSubObject(depth+1, func(hk []byte, s *jsonFilterScanner) bool {
					if string(hk) != "config" {
						return false
					}
					s.scanSubObject(depth+2, func(ck []byte, s *jsonFilterScanner) bool {
						switch string(ck) {
						case "provider":
							ev.provider = strings.TrimSpace(scanReadString(s))
							return true
						case "model":
							ev.model = strings.TrimSpace(scanReadString(s))
							return true
						default:
							return false
						}
					})
					return true
				})
				return true
			}
		case "llm/retry-started":
			switch string(k) {
			case "turn":
				ev.turn = s.readInt64()
				return true
			case "step":
				ev.step = s.readInt64()
				return true
			}
		case "assistant/message", "assistant/attempt":
			switch string(k) {
			case "turn":
				ev.turn = s.readInt64()
				return true
			case "step":
				ev.step = s.readInt64()
				return true
			case "usage":
				if kind == "assistant/message" {
					if us, ok := scanDSHUsageObj(s, depth+1); ok {
						ev.usage = us
						ev.hasUsage = true
					}
					return true
				}
			case "stream":
				if !ev.hasUsage {
					if us, ok := scanDSHStreamUsage(s, depth+1); ok {
						streamUsage = us
						hasStreamUsage = true
					}
					return true
				}
			case "message":
				if kind == "assistant/message" {
					s.scanSubObject(depth+1, func(mk []byte, s *jsonFilterScanner) bool {
						if string(mk) != "source" {
							return false
						}
						s.scanSubObject(depth+2, func(sk []byte, s *jsonFilterScanner) bool {
							if string(sk) != "replayState" {
								return false
							}
							s.scanSubObject(depth+3, func(rk []byte, s *jsonFilterScanner) bool {
								if string(rk) != "response" {
									return false
								}
								s.scanSubObject(depth+4, func(rsk []byte, s *jsonFilterScanner) bool {
									if string(rsk) != "responseId" {
										return false
									}
									if id := strings.TrimSpace(scanReadString(s)); strings.HasPrefix(id, "gen-") {
										ev.genID = id
									}
									return true
								})
								return true
							})
							return true
						})
						return true
					})
					return true
				}
			}
		}
		return false
	})
	if !ev.hasUsage && hasStreamUsage {
		ev.usage = streamUsage
		ev.hasUsage = true
	}
}

func parseDSHLineFast(trimmed []byte) (dshFastEvent, bool) {
	if len(trimmed) < 2 || trimmed[0] != '{' {
		return dshFastEvent{}, false
	}
	// Fast O(1) prefix prefilter when unescaped "type" is the first JSON key.
	if ty, ok := prefixType(trimmed); ok && bytes.IndexByte(ty, '\\') < 0 {
		if canonicalDSHEventKind(ty) == "" {
			return dshFastEvent{}, false
		}
	}

	var ev dshFastEvent
	seenType := false
	dataStart, dataEnd := -1, -1

	ok := scanJSONObject(trimmed, func(k []byte, s *jsonFilterScanner) bool {
		switch string(k) {
		case "type":
			seenType = true
			raw, escaped, isStr := s.readStringBytes()
			if isStr {
				if !escaped {
					ev.kind = canonicalDSHEventKind(raw)
				} else {
					var dec string
					if json.Unmarshal(raw, &dec) == nil {
						ev.kind = canonicalDSHEventKind([]byte(dec))
					}
				}
			}
			return true
		case "time":
			ev.ts = s.readTimestamp()
			return true
		case "data":
			if seenType {
				if ev.kind == "" || ev.kind == "turn/start" || ev.kind == "turn/end" || ev.kind == "step/end" {
					return false
				}
				scanDSHDataObject(s, 1, ev.kind, &ev)
				return true
			}
			// "data" appeared before "type": skip at raw byte speed and only parse
			// afterwards if "type" turns out to be one of the tracked event kinds.
			s.skipWS()
			start := s.i
			if !s.skipValue(1) {
				s.failed = true
				return true
			}
			dataStart, dataEnd = start, s.i
			return true
		default:
			return false
		}
	})
	if !ok || ev.kind == "" {
		return dshFastEvent{}, false
	}
	if dataStart >= 0 && dataEnd > dataStart &&
		ev.kind != "turn/start" && ev.kind != "turn/end" && ev.kind != "step/end" {
		ds := jsonFilterScanner{b: trimmed[dataStart:dataEnd]}
		scanDSHDataObject(&ds, 0, ev.kind, &ev)
	}
	return ev, true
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

	events := make([]dshFastEvent, 0, min(len(lines), 128))
	for _, raw := range lines[1:] {
		if ev, ok := parseDSHLineFast(bytes.TrimSpace(raw)); ok {
			events = append(events, ev)
		}
	}

	startIdx := 0
	if isSeeded {
		for i, ev := range events {
			if ev.kind == "session/end-seed" && ev.inherited {
				startIdx = i + 1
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
			setNonEmpty(&ctx.Title, ev.title)
		case "subagent/descriptor":
			if ctx.Title == "" {
				setNonEmpty(&ctx.Title, ev.label)
			}
		case "model/selection", "request/header":
			if ev.provider != "" {
				curProvider = ev.provider
			}
			if ev.model != "" {
				curModel = ev.model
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
			if lastKey.valid && lastKey.turn == ev.turn && lastKey.step == ev.step {
				lastKey.valid = false
			}
		case "assistant/message", "assistant/attempt":
			if !ev.hasUsage {
				continue
			}
			normProv := normalizeDSHProvider(curProvider, customProviders)
			var genID string
			if ev.kind == "assistant/message" && normProv == "openrouter" {
				genID = ev.genID
			}
			slot := dshAttemptSlot{
				counted:  i >= startIdx,
				ts:       ev.ts,
				provider: normProv,
				model:    curModel,
				genID:    genID,
				usage:    ev.usage,
				settled:  ev.kind == "assistant/message",
			}
			if lastKey.valid && lastKey.turn == ev.turn && lastKey.step == ev.step && len(slots) > 0 {
				slots[len(slots)-1] = slot
			} else {
				slots = append(slots, slot)
			}
			lastKey = dshSlotKey{turn: ev.turn, step: ev.step, valid: true}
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
			ev, ok := parseDSHLineFast(trimmed)
			if !ok {
				continue
			}

			switch ev.kind {
			case "session/end-seed":
				if ev.inherited {
					slots = slots[:0]
					lastKey.valid = false
					ctx.DSHSeedDone = true
				}
			case "session/title":
				setNonEmpty(&ctx.Title, ev.title)
			case "subagent/descriptor":
				if ctx.Title == "" {
					setNonEmpty(&ctx.Title, ev.label)
				}
			case "model/selection", "request/header":
				if ev.provider != "" {
					curProv = ev.provider
				}
				if ev.model != "" {
					curModel = ev.model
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
				if lastKey.valid && lastKey.turn == ev.turn && lastKey.step == ev.step {
					lastKey.valid = false
				}
			case "assistant/message", "assistant/attempt":
				if !ev.hasUsage {
					continue
				}
				normProv := normalizeDSHProvider(curProv, customProviders)
				var genID string
				if ev.kind == "assistant/message" && normProv == "openrouter" {
					genID = ev.genID
				}
				slot := dshAttemptSlot{
					counted:  true,
					ts:       ev.ts,
					provider: normProv,
					model:    curModel,
					genID:    genID,
					usage:    ev.usage,
					settled:  ev.kind == "assistant/message",
				}
				if lastKey.valid && lastKey.turn == ev.turn && lastKey.step == ev.step && len(slots) > 0 {
					slots[len(slots)-1] = slot
				} else {
					slots = append(slots, slot)
				}
				lastKey = dshSlotKey{turn: ev.turn, step: ev.step, valid: true}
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

func cloneCostPtr(c *float64) *float64 {
	if c == nil {
		return nil
	}
	v := *c
	return &v
}

func reconcileTokenUsageReceipt(u *TokenUsage, fallbackProvider string, part EstimatePart, estCost *float64, actualCost float64, prices *PriceTable) {
	if u == nil {
		return
	}
	if u.Est != nil {
		u.Est = cloneEstimatedCost(u.Est)
		removedPart := false
		for i := range u.Est.Parts {
			q := &u.Est.Parts[i]
			if q.Provider == part.Provider && q.Model == part.Model && q.Long == part.Long && q.USOnly == part.USOnly && q.Fast == part.Fast &&
				q.Input >= part.Input && q.Output >= part.Output && q.CacheRead >= part.CacheRead &&
				q.CacheWrite5m >= part.CacheWrite5m && q.CacheWrite1h >= part.CacheWrite1h && q.WebSearches >= part.WebSearches {
				q.Input -= part.Input
				q.Output -= part.Output
				q.CacheRead -= part.CacheRead
				q.CacheWrite5m -= part.CacheWrite5m
				q.CacheWrite1h -= part.CacheWrite1h
				q.WebSearches -= part.WebSearches
				if q.Input == 0 && q.Output == 0 && q.CacheRead == 0 && q.CacheWrite5m == 0 && q.CacheWrite1h == 0 && q.WebSearches == 0 {
					u.Est.Parts = append(u.Est.Parts[:i], u.Est.Parts[i+1:]...)
				}
				removedPart = true
				break
			}
		}
		if u.Est.Fixed == nil {
			v := actualCost
			u.Est.Fixed = &v
		} else {
			*u.Est.Fixed += actualCost
		}
		if len(u.Est.Parts) == 0 {
			u.Cost = u.Est.Fixed
			u.Est = nil
			return
		}
		if removedPart && prices != nil {
			prices.repriceWithProvider(u, fallbackProvider)
			return
		}
		base := 0.0
		if u.Cost != nil {
			base = *u.Cost
		}
		if estCost != nil {
			base = max(0.0, base-*estCost)
		}
		v := base + actualCost
		u.Cost = &v
		return
	}
	base := 0.0
	if u.Cost != nil {
		base = *u.Cost
	}
	if estCost != nil {
		base = max(0.0, base-*estCost)
	}
	v := base + actualCost
	u.Cost = &v
}

func (u *UsageTracker) reconcilePendingOpenRouterLocked(cutoff, now int64) {
	if len(u.state.PendingOpenRouter) == 0 {
		return
	}
	genCache := readOpenRouterGenCache(openRouterGenCachePathForState(u.opts.StatePath))
	u.reconcilePendingOpenRouterWithCacheLocked(genCache, cutoff)
}

func (u *UsageTracker) reconcilePendingOpenRouterWithCacheLocked(genCache *OpenRouterGenCache, cutoff int64) {
	if len(u.state.PendingOpenRouter) == 0 {
		return
	}
	for id, p := range u.state.PendingOpenRouter {
		if p == nil || (p.TS > 0 && p.TS < cutoff) {
			delete(u.state.PendingOpenRouter, id)
			u.dirty = true
			continue
		}
		if genCache == nil {
			continue
		}
		rec, ok := genCache.Entries[id]
		if !ok {
			continue
		}
		bts := p.TS - (p.TS % usageBucketSec)
		if !u.coldLoaded && u.coldFileInfo != nil && (u.coldCutoff == 0 || bts < u.coldCutoff) {
			u.ensureColdLoadedLocked()
		}
		if b := u.state.Buckets[p.BucketKey]; b != nil {
			reconcileTokenUsageReceipt(&b.Usage, b.Provider, p.Part, p.EstCost, rec.TotalCost, u.prices)
			if u.coldCutoff > 0 && bts < u.coldCutoff {
				u.coldDirty = true
				u.coldRollup.valid = false
			}
		}
		if tf := u.state.Files[p.FilePath]; tf != nil {
			reconcileTokenUsageReceipt(&tf.Ctx.Sum, tf.Ctx.Provider, p.Part, p.EstCost, rec.TotalCost, u.prices)
		}
		delete(u.state.PendingOpenRouter, id)
		u.dirty = true
		u.bumpStateRevLocked()
	}
	if len(u.state.PendingOpenRouter) == 0 {
		u.state.PendingOpenRouter = nil
	}
}

type dshPendingSlotRecord struct {
	eventIdx int
	genID    string
	reqModel string
	part     EstimatePart
	estCost  *float64
}

func emitDSHParsedSlotsFrom(parsed dshParsedLog, startSlot int, fallbackTS int64, ctx *ParseCtx, prices *PriceTable, genCache *OpenRouterGenCache, out *ParseOut) []dshPendingSlotRecord {
	if startSlot < 0 {
		startSlot = 0
	}
	var unresolved []dshPendingSlotRecord
	for i := startSlot; i < parsed.emitLimit; i++ {
		s := parsed.slots[i]
		ctx.Seq++
		if !s.counted || s.usage.Total() == 0 {
			continue
		}
		us := s.usage
		resolved := false
		if s.genID != "" && genCache != nil {
			if rec, ok := genCache.Entries[s.genID]; ok {
				us.Cost = optCost(rec.TotalCost, true)
				resolved = true
			}
		}
		if us.Cost == nil {
			prices.setEstimateWithProvider(&us, s.provider, s.model, PriceExtra{})
		}
		var part EstimatePart
		if us.Est != nil && len(us.Est.Parts) > 0 {
			part = us.Est.Parts[0]
		}
		estCost := cloneCostPtr(us.Cost)
		ts := s.ts
		if ts == 0 {
			ts = fallbackTS
		}
		evIdx := len(out.Events)
		emitUsageWithProvider(ctx, out, ts, s.provider, s.model, us)
		if s.genID != "" && !resolved && len(out.Events) > evIdx {
			unresolved = append(unresolved, dshPendingSlotRecord{
				eventIdx: evIdx,
				genID:    s.genID,
				reqModel: s.model,
				part:     part,
				estCost:  estCost,
			})
		}
	}
	return unresolved
}

func (u *UsageTracker) scanDSHLocked(cutoff, now int64) {
	u.ensureLoaded()
	if !u.isStage && len(u.state.PendingOpenRouter) > 0 {
		u.reconcilePendingOpenRouterLocked(cutoff, now)
	}
	home := u.dshHome()
	logs := discoverDSHSessionLogs(filepath.Join(home, "sessions"))
	if len(logs) == 0 && len(u.state.PendingOpenRouter) == 0 {
		return
	}
	var customProviders map[string]string
	if len(logs) > 0 {
		customProviders = loadDSHCustomProviders(home)
	}
	genCachePath := openRouterGenCachePathForState(u.opts.StatePath)

	var pending []pendingDSHFile
	var dshIndex map[string]string
	for _, path := range logs {
		info, err := os.Stat(path)
		if err != nil || info.IsDir() {
			continue
		}
		size := info.Size()
		mtimeNS := info.ModTime().UnixNano()
		mtimeUnix := info.ModTime().Unix()
		tf := u.state.Files[path]
		if tf == nil && mtimeUnix < cutoff {
			continue
		}
		if tf == nil {
			u.transferDSHGenerationWithIndexLocked(path, &dshIndex)
			tf = u.state.Files[path]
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
	if len(pending) == 0 && len(u.state.PendingOpenRouter) == 0 {
		return
	}

	genCache := readOpenRouterGenCache(genCachePath)

	if u.opts.AllowNetPriceRefresh && !openRouterGenCircuitOpen(genCache, now) {
		// Resolve newest pending OpenRouter generation IDs asynchronously so slow or
		// failing networks never stall Scan(), while still allowing fast/cached
		// responses to apply immediately within a tiny bounded inline grace window.
		order := make([]int, len(pending))
		for i := range order {
			order[i] = i
		}
		sort.Slice(order, func(i, j int) bool {
			return pending[order[i]].mtimeNS > pending[order[j]].mtimeNS
		})
		var reqs []openRouterGenReq
		seenReq := map[string]bool{}
		for _, idx := range order {
			p := &pending[idx]
			start := max(0, p.skipSlots)
			for j := p.parsed.emitLimit - 1; j >= start; j-- {
				s := p.parsed.slots[j]
				if s.counted && s.genID != "" && !seenReq[s.genID] {
					seenReq[s.genID] = true
					if !openRouterGenIsSuppressed(genCache, s.genID, now) {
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
		if len(reqs) < openRouterGenMaxPerScan && len(u.state.PendingOpenRouter) > 0 {
			backlog := make([]*PendingOpenRouterCost, 0, len(u.state.PendingOpenRouter))
			for _, p := range u.state.PendingOpenRouter {
				if p != nil && p.GenID != "" && !seenReq[p.GenID] && (p.TS == 0 || p.TS >= cutoff) {
					backlog = append(backlog, p)
				}
			}
			sort.Slice(backlog, func(i, j int) bool {
				if backlog[i].TS != backlog[j].TS {
					return backlog[i].TS > backlog[j].TS
				}
				return backlog[i].GenID < backlog[j].GenID
			})
			for _, p := range backlog {
				seenReq[p.GenID] = true
				if !openRouterGenIsSuppressed(genCache, p.GenID, now) {
					reqs = append(reqs, openRouterGenReq{id: p.GenID, requestedModel: p.RequestedModel})
					if len(reqs) >= openRouterGenMaxPerScan {
						break
					}
				}
			}
		}
		if len(reqs) > 0 {
			if job, started := startOpenRouterGenResolveAsync(genCachePath, u.opts.CatalogPath, reqs, now); started && job != nil {
				if openRouterGenInlineWait > 0 {
					timer := time.NewTimer(openRouterGenInlineWait)
					select {
					case <-job.done:
						timer.Stop()
						for id, rec := range job.newEntries {
							genCache.Entries[id] = rec
						}
						if job.updatedCatalog && u.opts.CatalogPath != "" {
							u.prices = loadPriceTableWithCatalog(u.opts.ConfigDir, u.opts.CatalogPath)
						}
						if !u.isStage && len(u.state.PendingOpenRouter) > 0 {
							u.reconcilePendingOpenRouterWithCacheLocked(genCache, cutoff)
						}
					case <-timer.C:
						// Background goroutine continues safely on its own cache copy.
					}
				}
			}
		}
	}

	for i := range pending {
		p := &pending[i]
		var out ParseOut
		unresolved := emitDSHParsedSlotsFrom(p.parsed, p.skipSlots, p.mtimeUnix, &p.ctx, u.prices, genCache, &out)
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
		u.bumpStateRevLocked()

		var unresolvedByEvent map[int]dshPendingSlotRecord
		if len(unresolved) > 0 {
			unresolvedByEvent = make(map[int]dshPendingSlotRecord, len(unresolved))
			for _, rec := range unresolved {
				unresolvedByEvent[rec.eventIdx] = rec
			}
		}

		repo := repoLabel(tf.Ctx.Cwd)
		for idx, ev := range out.Events {
			ts := ev.TS
			if ts == 0 {
				ts = p.mtimeUnix
			}
			if ts >= cutoff {
				u.addBucketWithProviderLocked(ts, dshKind, ev.Provider, ev.Model, repo, ev.Usage)
				if rec, ok := unresolvedByEvent[idx]; ok {
					bts := ts - (ts % usageBucketSec)
					bModel := ev.Model
					if bModel == "" {
						bModel = "unknown"
					}
					bRepo := repo
					if bRepo == "" {
						bRepo = "unknown"
					}
					bProv := providerFor(dshKind, ev.Provider, bModel)
					bKey := bucketKeyWithProvider(bts, dshKind, bProv, bModel, bRepo)
					if u.state.PendingOpenRouter == nil {
						u.state.PendingOpenRouter = make(map[string]*PendingOpenRouterCost)
					}
					u.state.PendingOpenRouter[rec.genID] = &PendingOpenRouterCost{
						GenID:          rec.genID,
						TS:             ts,
						FilePath:       p.path,
						BucketKey:      bKey,
						Provider:       bProv,
						Model:          bModel,
						RequestedModel: rec.reqModel,
						Part:           rec.part,
						EstCost:        rec.estCost,
					}
				}
			}
		}
	}
}

func collectRecentDSHOpenRouterGenIDs(dshHome string, limit int) []openRouterGenReq {
	return collectRecentDSHOpenRouterGenIDsAt(dshHome, limit, 0)
}

func collectRecentDSHOpenRouterGenIDsAt(dshHome string, limit int, now int64) []openRouterGenReq {
	if limit <= 0 || strings.TrimSpace(dshHome) == "" {
		return nil
	}
	logs := discoverDSHSessionLogs(filepath.Join(dshHome, "sessions"))
	if len(logs) == 0 {
		return nil
	}
	if now <= 0 {
		now = time.Now().Unix()
	}
	cutoffUnix := now - openRouterGenObservedDays*86400
	type logInfo struct {
		path    string
		mtimeNS int64
	}
	ranked := make([]logInfo, 0, len(logs))
	for _, p := range logs {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() && fi.ModTime().Unix() >= cutoffUnix {
			ranked = append(ranked, logInfo{path: p, mtimeNS: fi.ModTime().UnixNano()})
		}
	}
	if len(ranked) == 0 {
		return nil
	}
	sort.Slice(ranked, func(i, j int) bool {
		return ranked[i].mtimeNS > ranked[j].mtimeNS
	})
	if len(ranked) > openRouterGenMaxScanFiles {
		ranked = ranked[:openRouterGenMaxScanFiles]
	}

	var customProviders map[string]string
	var reqs []openRouterGenReq
	seen := map[string]bool{}
	genNeedle := []byte("gen-")
	var dec *zstd.Decoder
	defer func() {
		if dec != nil {
			putDSHZstdDecoder(dec)
		}
	}()
	var buf bytes.Buffer
	chunk := make([]byte, 32*1024)
	for _, item := range ranked {
		data, ok := readDSHLogBytesReuse(item.path, &dec, &buf, chunk)
		if !ok || len(data) == 0 {
			continue
		}
		// Fast SIMD pre-check before splitting lines or running JSON unmarshaling.
		if !bytes.Contains(data, genNeedle) {
			continue
		}
		rawLines := bytes.Split(data, []byte("\n"))
		if len(rawLines) <= 1 {
			continue
		}
		if customProviders == nil {
			customProviders = loadDSHCustomProviders(dshHome)
		}
		var ctx ParseCtx
		parsed, ok := parseDSHLogSlots(rawLines[:len(rawLines)-1], item.path, customProviders, 0, 0, &ctx)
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
