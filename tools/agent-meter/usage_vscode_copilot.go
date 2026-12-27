package meter

// Incremental usage tracker for VS Code Copilot Chat sessions (`vscode-copilot`).
//
// Reads only session history files VS Code already writes locally:
//   macOS:   ~/Library/Application Support/{Code,Code - Insiders}/User/...
//   Linux:   ${XDG_CONFIG_HOME:-~/.config}/{Code,Code - Insiders}/User/...
//   Windows: %APPDATA%/{Code,Code - Insiders}/User/...
//
// Under each User directory, discovers both:
//   - workspaceStorage/*/chatSessions/*.{json,jsonl} (with sibling workspace.json)
//   - globalStorage/emptyWindowChatSessions/*.{json,jsonl}
//
// Supports both legacy snapshot `.json` files and VS Code 1.118+ append-only
// event-sourced `.jsonl` patch logs (kind 0 snapshot, kind 1 set, kind 2 splice,
// kind 3 delete). Tracks counted request IDs per file in TrackedFile.Ctx.LastIDs
// so growing or compacted session files are never double-counted.
//
// Wiring into UsageTracker.Scan / CLI (2-3 lines outside this file):
//   1. usage_parse.go: append "vscode-copilot" to AgentKinds
//   2. usage.go:       call u.scanVSCodeCopilotLocked(cutoff) inside UsageTracker.Scan
//   3. cli.go:         (optional) mention vscode-copilot in usage command help text

import (
	"bytes"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

const (
	vscodeCopilotKind   = "vscode-copilot"
	vscodeMaxPatchIndex = 100000
)

// ---------------------------------------------------------------- discovery

var vscodeAppDirNames = []string{"Code", "Code - Insiders"}

func (u *UsageTracker) vscodeCopilotSessionFiles() []string {
	var xdgConfig, appData string
	if realHome := homeDir(); u.opts.HomeDir == "" || filepath.Clean(u.opts.HomeDir) == filepath.Clean(realHome) {
		xdgConfig = os.Getenv("XDG_CONFIG_HOME")
		appData = os.Getenv("APPDATA")
	}
	return discoverVSCodeSessionFiles(runtime.GOOS, u.opts.HomeDir, xdgConfig, appData)
}

// vscodeUserDirs returns candidate VS Code User config directories for the
// target OS without touching external environment variables unless passed in.
func vscodeUserDirs(goos, home, xdgConfig, appData string) []string {
	var dirs []string
	seen := map[string]bool{}
	add := func(base string) {
		base = strings.TrimSpace(base)
		if base == "" {
			return
		}
		for _, app := range vscodeAppDirNames {
			d := filepath.Clean(filepath.Join(base, app, "User"))
			if !seen[d] {
				seen[d] = true
				dirs = append(dirs, d)
			}
		}
	}

	switch goos {
	case "darwin":
		if home != "" {
			add(filepath.Join(home, "Library", "Application Support"))
		}
	case "windows":
		if appData != "" {
			add(appData)
		}
		if home != "" {
			add(filepath.Join(home, "AppData", "Roaming"))
		}
	default: // linux and other unix
		if xdgConfig != "" {
			add(expandUser(xdgConfig))
		}
		if home != "" {
			add(filepath.Join(home, ".config"))
		}
	}
	return dirs
}

// discoverVSCodeSessionFiles globs workspace and empty-window chat session
// files across VS Code and VS Code Insiders directories. When both <id>.json
// and <id>.jsonl exist in the same directory (e.g. mid-migration), the newer
// .jsonl file is preferred to avoid double-counting.
func discoverVSCodeSessionFiles(goos, home, xdgConfig, appData string) []string {
	userDirs := vscodeUserDirs(goos, home, xdgConfig, appData)
	byStem := map[string]string{}
	for _, udir := range userDirs {
		globs := []string{
			filepath.Join(udir, "workspaceStorage", "*", "chatSessions", "*.jsonl"),
			filepath.Join(udir, "workspaceStorage", "*", "chatSessions", "*.json"),
			filepath.Join(udir, "globalStorage", "emptyWindowChatSessions", "*.jsonl"),
			filepath.Join(udir, "globalStorage", "emptyWindowChatSessions", "*.json"),
		}
		for _, g := range globs {
			matches, _ := filepath.Glob(g)
			for _, p := range matches {
				ext := strings.ToLower(filepath.Ext(p))
				stem := strings.TrimSuffix(p, filepath.Ext(p))
				if prev, exists := byStem[stem]; exists {
					// Prefer .jsonl over .json if both exist for the same session UUID.
					if strings.EqualFold(filepath.Ext(prev), ".jsonl") || ext != ".jsonl" {
						continue
					}
				}
				byStem[stem] = p
			}
		}
	}
	files := make([]string, 0, len(byStem))
	for _, p := range byStem {
		files = append(files, p)
	}
	sort.Strings(files)
	return files
}

// ---------------------------------------------------------------- workspace.json

type vscodeWorkspaceJSON struct {
	Folder    string `json:"folder"`
	Workspace string `json:"workspace"`
}

// readVSCodeWorkspaceCwd looks up the workspace folder path from the
// workspace.json sibling to a chatSessions/ directory.
func readVSCodeWorkspaceCwd(sessionPath string, cache map[string]string) string {
	chatDir := filepath.Dir(sessionPath)
	if !strings.EqualFold(filepath.Base(chatDir), "chatSessions") {
		return ""
	}
	wsDir := filepath.Dir(chatDir)
	if cache != nil {
		if cwd, ok := cache[wsDir]; ok {
			return cwd
		}
	}
	cwd := ""
	if data, err := os.ReadFile(filepath.Join(wsDir, "workspace.json")); err == nil {
		var ws vscodeWorkspaceJSON
		if json.Unmarshal(data, &ws) == nil {
			if ws.Folder != "" {
				cwd = parseVSCodeWorkspaceURI(ws.Folder, false)
			} else if ws.Workspace != "" {
				cwd = parseVSCodeWorkspaceURI(ws.Workspace, true)
			}
		}
	}
	if cache != nil {
		cache[wsDir] = cwd
	}
	return cwd
}

func parseVSCodeWorkspaceURI(raw string, isWorkspaceFile bool) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	p := raw
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return ""
		}
		p = u.Path
		if p == "" {
			p = u.Opaque
		}
		if decoded, err := url.PathUnescape(p); err == nil {
			p = decoded
		}
		// Normalize Windows file URIs like "/c:/Users/me/repo" -> "c:/Users/me/repo".
		if len(p) >= 3 && p[0] == '/' && isASCIIAlpha(p[1]) && p[2] == ':' {
			p = p[1:]
		}
	}
	p = strings.TrimRight(p, "/\\")
	if isWorkspaceFile && strings.HasSuffix(strings.ToLower(p), ".code-workspace") {
		p = p[:len(p)-len(".code-workspace")]
	}
	return p
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// ---------------------------------------------------------------- session schema & parsers

type vscodeSessionDoc struct {
	SessionID       string             `json:"sessionId"`
	CustomTitle     string             `json:"customTitle"`
	CreationDate    any                `json:"creationDate"`
	LastMessageDate any                `json:"lastMessageDate"`
	Requests        []vscodeRequestDoc `json:"requests"`
}

type vscodeRequestDoc struct {
	RequestID        string               `json:"requestId"`
	Timestamp        any                  `json:"timestamp"`
	ModelID          string               `json:"modelId"`
	CompletionTokens int64                `json:"completionTokens"`
	IsCanceled       bool                 `json:"isCanceled"`
	ModelState       *vscodeModelStateDoc `json:"modelState"`
	Result           *vscodeResultDoc     `json:"result"`
}

type vscodeModelStateDoc struct {
	Value       int `json:"value"`
	CompletedAt any `json:"completedAt"`
}

type vscodeResultDoc struct {
	Details  string               `json:"details"`
	Metadata *vscodeResultMetaDoc `json:"metadata"`
}

type vscodeResultMetaDoc struct {
	ResolvedModel  string               `json:"resolvedModel"`
	PromptTokens   int64                `json:"promptTokens"`
	OutputTokens   int64                `json:"outputTokens"`
	Usage          map[string]any       `json:"usage"`
	ToolCallRounds []vscodeToolRoundDoc `json:"toolCallRounds"`
}

type vscodeToolRoundDoc struct {
	ModelID  string             `json:"modelId"`
	Thinking *vscodeThinkingDoc `json:"thinking"`
}

type vscodeThinkingDoc struct {
	Tokens int64 `json:"tokens"`
}

type vscodeJSONLPatch struct {
	Kind int             `json:"kind"`
	K    []any           `json:"k"`
	I    *int            `json:"i"`
	V    json.RawMessage `json:"v"`
}

// vscodeTailState persists minimal incremental tailing state for append-only
// VS Code Copilot .jsonl patch logs so subsequent appends seek directly to
// TrackedFile.Offset without re-reading megabytes of historical response chunks.
type vscodeTailState struct {
	ReqLen        int                       `json:"req_len"`
	CreationTS    int64                     `json:"creation_ts,omitempty"`
	LastMessageTS int64                     `json:"last_message_ts,omitempty"`
	HeadHash      uint64                    `json:"head_hash,omitempty"`
	TailHash      uint64                    `json:"tail_hash,omitempty"`
	Pending       map[int]*vscodeRequestDoc `json:"pending,omitempty"`
}

func hashVSCodeFilePrefix(f *os.File, upToOffset int64) (headHash, tailHash uint64) {
	if f == nil || upToOffset <= 0 {
		return 0, 0
	}
	var headBuf [256]byte
	hn := int(min(upToOffset, int64(len(headBuf))))
	if n, err := f.ReadAt(headBuf[:hn], 0); n == hn && (err == nil || err == io.EOF) {
		h := fnv.New64a()
		_, _ = h.Write(headBuf[:n])
		headHash = h.Sum64()
	} else {
		return 0, 0
	}
	var tailBuf [64]byte
	tn := int(min(upToOffset, int64(len(tailBuf))))
	if n, err := f.ReadAt(tailBuf[:tn], upToOffset-int64(tn)); n == tn && (err == nil || err == io.EOF) {
		h := fnv.New64a()
		_, _ = h.Write(tailBuf[:n])
		tailHash = h.Sum64()
	} else {
		return 0, 0
	}
	return headHash, tailHash
}

func cloneVSCodeRequestDoc(src *vscodeRequestDoc) *vscodeRequestDoc {
	if src == nil {
		return nil
	}
	cp := *src
	if src.ModelState != nil {
		ms := *src.ModelState
		cp.ModelState = &ms
	}
	if src.Result != nil {
		res := *src.Result
		if src.Result.Metadata != nil {
			meta := *src.Result.Metadata
			if src.Result.Metadata.Usage != nil {
				u := make(map[string]any, len(src.Result.Metadata.Usage))
				for k, v := range src.Result.Metadata.Usage {
					u[k] = v
				}
				meta.Usage = u
			}
			if len(src.Result.Metadata.ToolCallRounds) > 0 {
				rounds := make([]vscodeToolRoundDoc, len(src.Result.Metadata.ToolCallRounds))
				for i, r := range src.Result.Metadata.ToolCallRounds {
					rounds[i] = r
					if r.Thinking != nil {
						th := *r.Thinking
						rounds[i].Thinking = &th
					}
				}
				meta.ToolCallRounds = rounds
			}
			res.Metadata = &meta
		}
		cp.Result = &res
	}
	return &cp
}

func cloneVSCodeTailState(src *vscodeTailState) *vscodeTailState {
	if src == nil {
		return nil
	}
	cp := *src
	if len(src.Pending) > 0 {
		cp.Pending = make(map[int]*vscodeRequestDoc, len(src.Pending))
		for k, v := range src.Pending {
			cp.Pending[k] = cloneVSCodeRequestDoc(v)
		}
	} else {
		cp.Pending = nil
	}
	return &cp
}

// vscodeJSONLPatchRelevant inspects the leading {"kind":N,"k":[...]} header of
// a VS Code Copilot .jsonl patch line in raw bytes (without scanning or
// unmarshaling huge "v" payloads like response/variableData/contentReferences).
// Returns (relevant, headerRecognized). On unrecognized key order, returns
// (true, false) so the caller safely falls back to json.Unmarshal.
func vscodeJSONLPatchRelevant(trimmed []byte) (relevant bool, recognized bool) {
	head := trimmed
	if len(head) > 256 {
		head = head[:256]
	}
	i := 0
	skipWS := func() {
		for i < len(head) && (head[i] == ' ' || head[i] == '\t' || head[i] == '\r' || head[i] == '\n') {
			i++
		}
	}
	skipWS()
	if i >= len(head) || head[i] != '{' {
		return false, true
	}
	i++
	skipWS()
	if !bytes.HasPrefix(head[i:], []byte(`"kind"`)) {
		return true, false
	}
	i += len(`"kind"`)
	skipWS()
	if i >= len(head) || head[i] != ':' {
		return true, false
	}
	i++
	skipWS()
	if i >= len(head) || head[i] < '0' || head[i] > '9' {
		return true, false
	}
	kind := int(head[i] - '0')
	i++
	if i < len(head) && head[i] >= '0' && head[i] <= '9' {
		// Multi-digit kind (>9): never used by VS Code patch protocol.
		return false, true
	}
	if kind == 0 {
		return true, true
	}
	if kind != 1 && kind != 2 && kind != 3 {
		return false, true
	}
	skipWS()
	if i >= len(head) || head[i] != ',' {
		return true, false
	}
	i++
	skipWS()
	if !bytes.HasPrefix(head[i:], []byte(`"k"`)) {
		return true, false
	}
	i += len(`"k"`)
	skipWS()
	if i >= len(head) || head[i] != ':' {
		return true, false
	}
	i++
	skipWS()
	if i >= len(head) || head[i] != '[' {
		return true, false
	}
	i++

	var kStr [6][]byte
	kLen := 0
	for {
		skipWS()
		if i >= len(head) {
			return true, false
		}
		if head[i] == ']' {
			break
		}
		if kLen >= len(kStr) {
			// Path deeper than 5 (e.g. ["requests",0,"response",0,"value",...]) is never needed.
			return false, true
		}
		if head[i] == '"' {
			i++
			start := i
			for i < len(head) && head[i] != '"' {
				if head[i] == '\\' {
					return true, false // escaped key: fall back to full unmarshal
				}
				i++
			}
			if i >= len(head) {
				return true, false
			}
			kStr[kLen] = head[start:i]
			kLen++
			i++
		} else if head[i] >= '0' && head[i] <= '9' {
			start := i
			for i < len(head) && head[i] >= '0' && head[i] <= '9' {
				i++
			}
			kStr[kLen] = head[start:i]
			kLen++
		} else {
			return true, false
		}
		skipWS()
		if i >= len(head) {
			return true, false
		}
		if head[i] == ',' {
			i++
			continue
		}
		if head[i] == ']' {
			break
		}
		return true, false
	}

	switch kind {
	case 2:
		return kLen == 1 && bytes.Equal(kStr[0], []byte("requests")), true
	case 3:
		return kLen == 2 && bytes.Equal(kStr[0], []byte("requests")), true
	case 1:
		if kLen == 0 {
			return false, true
		}
		if kLen == 1 {
			switch string(kStr[0]) {
			case "sessionId", "customTitle", "creationDate", "lastMessageDate", "requests":
				return true, true
			default:
				return false, true
			}
		}
		if !bytes.Equal(kStr[0], []byte("requests")) {
			return false, true
		}
		if kLen == 2 {
			return true, true
		}
		if kLen == 3 {
			switch string(kStr[2]) {
			case "result", "completionTokens", "modelState", "modelId", "requestId", "timestamp", "isCanceled":
				return true, true
			default:
				return false, true
			}
		}
		if !bytes.Equal(kStr[2], []byte("result")) {
			return false, true
		}
		if kLen == 4 {
			return bytes.Equal(kStr[3], []byte("details")) || bytes.Equal(kStr[3], []byte("metadata")), true
		}
		if kLen == 5 && bytes.Equal(kStr[3], []byte("metadata")) {
			switch string(kStr[4]) {
			case "resolvedModel", "promptTokens", "outputTokens", "usage", "toolCallRounds":
				return true, true
			}
		}
		return false, true
	}
	return false, true
}

func parseVSCodeSessionFile(path string) (*vscodeSessionDoc, error) {
	if strings.EqualFold(filepath.Ext(path), ".jsonl") {
		return parseVSCodeSessionJSONL(path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc vscodeSessionDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	return &doc, nil
}

func parseVSCodeSessionJSONL(path string) (*vscodeSessionDoc, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	br := getScanBufReader()
	br.Reset(f)
	defer putScanBufReader(br)
	var scratch []byte
	var doc vscodeSessionDoc
	parsedAny := false

	for {
		line, _, rerr := readLineReuse(br, &scratch)
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) >= 2 && trimmed[0] == '{' {
			rel, rec := vscodeJSONLPatchRelevant(trimmed)
			if !rel {
				if rec {
					parsedAny = true
				}
			} else {
				var p vscodeJSONLPatch
				if json.Unmarshal(trimmed, &p) == nil {
					applyVSCodeJSONLPatch(&doc, &p)
					parsedAny = true
				}
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			if parsedAny {
				break
			}
			return nil, rerr
		}
	}
	if !parsedAny {
		return nil, nil
	}
	return &doc, nil
}

func applyVSCodeJSONLPatch(doc *vscodeSessionDoc, p *vscodeJSONLPatch) {
	switch p.Kind {
	case 0:
		if len(p.V) == 0 {
			return
		}
		var snap vscodeSessionDoc
		if json.Unmarshal(p.V, &snap) == nil {
			*doc = snap
		}
	case 1:
		applyVSCodeSetPatch(doc, p.K, p.V)
	case 2:
		if len(p.K) == 1 && patchKeyStr(p.K[0]) == "requests" && len(p.V) > 0 {
			var items []vscodeRequestDoc
			if json.Unmarshal(p.V, &items) != nil {
				return
			}
			if p.I == nil {
				doc.Requests = append(doc.Requests, items...)
			} else if *p.I >= 0 {
				cut := min(*p.I, len(doc.Requests))
				doc.Requests = append(doc.Requests[:cut], items...)
			}
		}
	case 3:
		if len(p.K) == 2 && patchKeyStr(p.K[0]) == "requests" {
			if idx, ok := patchKeyIndex(p.K[1]); ok && idx < len(doc.Requests) {
				doc.Requests[idx] = vscodeRequestDoc{}
			}
		}
	}
}

func applyVSCodeSetPatch(doc *vscodeSessionDoc, k []any, raw json.RawMessage) {
	if len(k) == 0 || len(raw) == 0 {
		return
	}
	k0 := patchKeyStr(k[0])
	if len(k) == 1 {
		switch k0 {
		case "sessionId":
			_ = json.Unmarshal(raw, &doc.SessionID)
		case "customTitle":
			_ = json.Unmarshal(raw, &doc.CustomTitle)
		case "creationDate":
			_ = json.Unmarshal(raw, &doc.CreationDate)
		case "lastMessageDate":
			_ = json.Unmarshal(raw, &doc.LastMessageDate)
		case "requests":
			var reqs []vscodeRequestDoc
			if json.Unmarshal(raw, &reqs) == nil {
				doc.Requests = reqs
			}
		}
		return
	}
	if k0 != "requests" {
		return
	}
	idx, ok := patchKeyIndex(k[1])
	if !ok {
		return
	}
	if len(k) == 2 {
		var req vscodeRequestDoc
		if json.Unmarshal(raw, &req) == nil {
			ensureVSCodeReqSlot(&doc.Requests, idx)
			doc.Requests[idx] = req
		}
		return
	}
	ensureVSCodeReqSlot(&doc.Requests, idx)
	req := &doc.Requests[idx]
	k2 := patchKeyStr(k[2])
	if len(k) == 3 {
		switch k2 {
		case "result":
			var res vscodeResultDoc
			if json.Unmarshal(raw, &res) == nil {
				req.Result = &res
			}
		case "completionTokens":
			_ = json.Unmarshal(raw, &req.CompletionTokens)
		case "modelState":
			var ms vscodeModelStateDoc
			if json.Unmarshal(raw, &ms) == nil {
				req.ModelState = &ms
			}
		case "modelId":
			_ = json.Unmarshal(raw, &req.ModelID)
		case "requestId":
			_ = json.Unmarshal(raw, &req.RequestID)
		case "timestamp":
			_ = json.Unmarshal(raw, &req.Timestamp)
		case "isCanceled":
			_ = json.Unmarshal(raw, &req.IsCanceled)
		}
		return
	}
	if k2 != "result" {
		return
	}
	if req.Result == nil {
		req.Result = &vscodeResultDoc{}
	}
	k3 := patchKeyStr(k[3])
	if len(k) == 4 {
		switch k3 {
		case "details":
			_ = json.Unmarshal(raw, &req.Result.Details)
		case "metadata":
			var meta vscodeResultMetaDoc
			if json.Unmarshal(raw, &meta) == nil {
				req.Result.Metadata = &meta
			}
		}
		return
	}
	if k3 != "metadata" || len(k) != 5 {
		return
	}
	if req.Result.Metadata == nil {
		req.Result.Metadata = &vscodeResultMetaDoc{}
	}
	switch patchKeyStr(k[4]) {
	case "resolvedModel":
		_ = json.Unmarshal(raw, &req.Result.Metadata.ResolvedModel)
	case "promptTokens":
		_ = json.Unmarshal(raw, &req.Result.Metadata.PromptTokens)
	case "outputTokens":
		_ = json.Unmarshal(raw, &req.Result.Metadata.OutputTokens)
	case "usage":
		var u map[string]any
		if json.Unmarshal(raw, &u) == nil {
			req.Result.Metadata.Usage = u
		}
	case "toolCallRounds":
		var rounds []vscodeToolRoundDoc
		if json.Unmarshal(raw, &rounds) == nil {
			req.Result.Metadata.ToolCallRounds = rounds
		}
	}
}

func ensureVSCodeReqSlot(reqs *[]vscodeRequestDoc, idx int) {
	if idx < len(*reqs) {
		return
	}
	grow := make([]vscodeRequestDoc, idx+1)
	copy(grow, *reqs)
	*reqs = grow
}

func patchKeyStr(v any) string {
	s, _ := v.(string)
	return s
}

func patchKeyIndex(v any) (int, bool) {
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || x < 0 || x > vscodeMaxPatchIndex || x != math.Trunc(x) {
			return 0, false
		}
		return int(x), true
	case string:
		n, err := strconv.Atoi(x)
		if err != nil || n < 0 || n > vscodeMaxPatchIndex {
			return 0, false
		}
		return n, true
	}
	return 0, false
}

// ---------------------------------------------------------------- usage extraction

// extractVSCodeRequestUsage extracts normalized token usage, model ID, timestamp,
// and cost from one completed VS Code Copilot Chat request. Returns ok=false
// when the request has no result yet or carries neither tokens nor credit cost.
func extractVSCodeRequestUsage(req *vscodeRequestDoc, prices *PriceTable) (model string, ts int64, us TokenUsage, ok bool) {
	if req == nil || req.Result == nil {
		return "", 0, TokenUsage{}, false
	}

	var inTok, outTok, cacheR, cacheW, reasonTok int64
	var explicitCost *float64
	var usageModel, resolvedModel, roundModel string

	if meta := req.Result.Metadata; meta != nil {
		resolvedModel = meta.ResolvedModel
		if uObj := meta.Usage; uObj != nil {
			usageModel = strAt(uObj, "model")
			anthIn := intAt(uObj, "input_tokens")
			anthCacheR := intAt(uObj, "cache_read_input_tokens")
			anthCacheW := intAt(uObj, "cache_creation_input_tokens")
			if anthIn > 0 || anthCacheR > 0 || anthCacheW > 0 {
				// Anthropic-style usage: input_tokens is already non-cached fresh input.
				inTok = anthIn
				cacheR = anthCacheR
				cacheW = anthCacheW
			} else {
				// OpenAI / Copilot-style usage: promptTokens includes cached tokens.
				rawIn := firstPositiveInt64(
					intAt(uObj, "promptTokens"),
					intAt(uObj, "prompt_tokens"),
					intAt(uObj, "inputTokens"),
				)
				cacheR = firstPositiveInt64(
					intAt(uObj, "cacheReadTokens"),
					intAt(uObj, "cache_read_tokens"),
					intAt(uObj, "cachedTokens"),
					intAt(uObj, "prompt_tokens_details", "cached_tokens"),
				)
				cacheW = firstPositiveInt64(
					intAt(uObj, "cacheWriteTokens"),
					intAt(uObj, "cache_write_tokens"),
				)
				inTok = max(0, rawIn-cacheR-cacheW)
			}
			outTok = firstPositiveInt64(
				intAt(uObj, "completionTokens"),
				intAt(uObj, "completion_tokens"),
				intAt(uObj, "outputTokens"),
				intAt(uObj, "output_tokens"),
			)
			reasonTok = firstPositiveInt64(
				intAt(uObj, "reasoningTokens"),
				intAt(uObj, "reasoning_tokens"),
				intAt(uObj, "thinkingTokens"),
				intAt(uObj, "completion_tokens_details", "reasoning_tokens"),
				intAt(uObj, "output_tokens_details", "thinking_tokens"),
			)
			if c, has := floatAt(uObj, "cost"); has {
				explicitCost = optCost(c, true)
			} else if c, has := floatAt(uObj, "cost", "total"); has {
				explicitCost = optCost(c, true)
			} else if nano, has := floatAt(uObj, "copilotUsage", "totalNanoAiu"); has && prices != nil {
				explicitCost = optCost(nano/1e9*prices.CopilotUSDPerCredit, true)
			}
		}

		// Modern VS Code 1.118+ records promptTokens/outputTokens directly on result.metadata.
		if inTok == 0 && cacheR == 0 && cacheW == 0 && meta.PromptTokens > 0 {
			inTok = meta.PromptTokens
		}
		if meta.OutputTokens > outTok {
			outTok = meta.OutputTokens
		}
		var sumThinking int64
		for i := range meta.ToolCallRounds {
			r := &meta.ToolCallRounds[i]
			if m := normalizeVSCodeModel(r.ModelID); m != "" && m != "auto" {
				roundModel = m
			}
			if r.Thinking != nil && r.Thinking.Tokens > 0 {
				sumThinking += r.Thinking.Tokens
			}
		}
		if sumThinking > reasonTok {
			reasonTok = sumThinking
		}
	}

	// req.CompletionTokens sums output tokens across all toolCallRounds of the turn
	// (whereas metadata.outputTokens only reflects the final round).
	if req.CompletionTokens > outTok {
		outTok = req.CompletionTokens
	}
	// Reasoning is a subset of Output in TokenUsage.
	if reasonTok > outTok {
		outTok = reasonTok
	}

	detailsModel, credits, hasCredits := parseVSCodeDetails(req.Result.Details)

	model = pickVSCodeModel(resolvedModel, usageModel, roundModel, req.ModelID, detailsModel)

	us = TokenUsage{
		Input:      inTok,
		Output:     outTok,
		CacheRead:  cacheR,
		CacheWrite: cacheW,
		Reasoning:  reasonTok,
		Turns:      1,
	}

	switch {
	case explicitCost != nil:
		us.Cost = explicitCost
	case hasCredits && prices != nil:
		us.Cost = optCost(credits*prices.CopilotUSDPerCredit, true)
	default:
		prices.setEstimate(&us, model, PriceExtra{})
	}

	if us.Total() == 0 && (us.Cost == nil || *us.Cost == 0) {
		return "", 0, TokenUsage{}, false
	}

	if req.ModelState != nil {
		ts = parseUsageTime(req.ModelState.CompletedAt)
	}
	if ts == 0 {
		ts = parseUsageTime(req.Timestamp)
	}
	return model, ts, us, true
}

func firstPositiveInt64(vals ...int64) int64 {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}

func normalizeVSCodeModel(m string) string {
	m = strings.TrimSpace(m)
	if m == "" {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(m), "copilot/") {
		m = m[len("copilot/"):]
	}
	return strings.TrimSpace(m)
}

func pickVSCodeModel(resolved, usageModel, roundModel, reqModel, detailsModel string) string {
	for _, cand := range []string{resolved, usageModel, roundModel, reqModel, detailsModel} {
		n := normalizeVSCodeModel(cand)
		if n != "" && !strings.EqualFold(n, "auto") {
			return n
		}
	}
	return normalizeVSCodeModel(reqModel)
}

// parseVSCodeDetails parses VS Code Copilot Chat's result.details string, e.g.
// "GPT-4.1 • 5.7 credits", "Gemini 3.5 Flash • 7.6 credits", or
// "Claude Haiku 4.5 • 0.3x". Only explicit "credit"/"credits" entries yield
// hasCredits=true (premium multipliers like "0.3x" or "1x" are ignored).
func parseVSCodeDetails(details string) (modelFallback string, credits float64, hasCredits bool) {
	details = strings.TrimSpace(details)
	if details == "" {
		return "", 0, false
	}
	parts := strings.FieldsFunc(details, func(r rune) bool {
		return r == '•' || r == '·' || r == '|'
	})
	for i, raw := range parts {
		part := strings.TrimSpace(raw)
		if part == "" {
			continue
		}
		if i == 0 {
			modelFallback = slugifyVSCodeDisplayModel(part)
			continue
		}
		fields := strings.Fields(strings.ToLower(part))
		if len(fields) == 2 && (fields[1] == "credit" || fields[1] == "credits") {
			if v, err := strconv.ParseFloat(fields[0], 64); err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 {
				credits = v
				hasCredits = true
			}
		}
	}
	return modelFallback, credits, hasCredits
}

func slugifyVSCodeDisplayModel(display string) string {
	s := strings.TrimSpace(display)
	// Strip trailing parenthetical qualifiers like "(Preview)" or "(Beta)".
	if idx := strings.IndexByte(s, '('); idx > 0 {
		s = strings.TrimSpace(s[:idx])
	}
	fields := strings.Fields(strings.ToLower(s))
	return strings.Join(fields, "-")
}

// ---------------------------------------------------------------- scanner

// scanVSCodeCopilotLocked incrementally scans local VS Code Copilot Chat
// sessions (.json and .jsonl) and updates usage buckets and TrackedFile state.
// Caller must hold u.mu.
func (u *UsageTracker) scanVSCodeCopilotLocked(cutoff int64) {
	u.ensureLoaded()
	files := u.vscodeCopilotSessionFiles()
	if len(files) == 0 {
		return
	}
	wsCache := map[string]string{}
	for _, path := range files {
		u.scanVSCodeCopilotFileLocked(path, cutoff, wsCache)
	}
}

func applyVSCodeRequestFieldPatch(req *vscodeRequestDoc, k []any, raw json.RawMessage) {
	if req == nil || len(k) < 3 {
		return
	}
	k2 := patchKeyStr(k[2])
	if len(k) == 3 {
		switch k2 {
		case "result":
			var res vscodeResultDoc
			if json.Unmarshal(raw, &res) == nil {
				req.Result = &res
			}
		case "completionTokens":
			_ = json.Unmarshal(raw, &req.CompletionTokens)
		case "modelState":
			var ms vscodeModelStateDoc
			if json.Unmarshal(raw, &ms) == nil {
				req.ModelState = &ms
			}
		case "modelId":
			_ = json.Unmarshal(raw, &req.ModelID)
		case "requestId":
			_ = json.Unmarshal(raw, &req.RequestID)
		case "timestamp":
			_ = json.Unmarshal(raw, &req.Timestamp)
		case "isCanceled":
			_ = json.Unmarshal(raw, &req.IsCanceled)
		}
		return
	}
	if k2 != "result" {
		return
	}
	if req.Result == nil {
		req.Result = &vscodeResultDoc{}
	}
	k3 := patchKeyStr(k[3])
	if len(k) == 4 {
		switch k3 {
		case "details":
			_ = json.Unmarshal(raw, &req.Result.Details)
		case "metadata":
			var meta vscodeResultMetaDoc
			if json.Unmarshal(raw, &meta) == nil {
				req.Result.Metadata = &meta
			}
		}
		return
	}
	if k3 != "metadata" || len(k) != 5 {
		return
	}
	if req.Result.Metadata == nil {
		req.Result.Metadata = &vscodeResultMetaDoc{}
	}
	switch patchKeyStr(k[4]) {
	case "resolvedModel":
		_ = json.Unmarshal(raw, &req.Result.Metadata.ResolvedModel)
	case "promptTokens":
		_ = json.Unmarshal(raw, &req.Result.Metadata.PromptTokens)
	case "outputTokens":
		_ = json.Unmarshal(raw, &req.Result.Metadata.OutputTokens)
	case "usage":
		var u map[string]any
		if json.Unmarshal(raw, &u) == nil {
			req.Result.Metadata.Usage = u
		}
	case "toolCallRounds":
		var rounds []vscodeToolRoundDoc
		if json.Unmarshal(raw, &rounds) == nil {
			req.Result.Metadata.ToolCallRounds = rounds
		}
	}
}

func (u *UsageTracker) scanVSCodeCopilotJSONLIncrementalLocked(
	path string,
	size, mtimeNS, mtimeUnix, cutoff int64,
	tf *TrackedFile,
	migratedFrom string,
	wsCache map[string]string,
) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	canIncremental := tf != nil && tf.VSCodeTail != nil && tf.Offset > 0 && size >= tf.Offset &&
		tf.VSCodeTail.HeadHash != 0 && tf.VSCodeTail.TailHash != 0
	if canIncremental {
		hh, th := hashVSCodeFilePrefix(f, tf.Offset)
		if hh == 0 || hh != tf.VSCodeTail.HeadHash || th != tf.VSCodeTail.TailHash {
			canIncremental = false
		}
	}
	startOff := int64(0)
	var tail *vscodeTailState
	if canIncremental {
		startOff = tf.Offset
		tail = cloneVSCodeTailState(tf.VSCodeTail)
		if tail.Pending == nil {
			tail.Pending = map[int]*vscodeRequestDoc{}
		}
	} else {
		tail = &vscodeTailState{Pending: map[int]*vscodeRequestDoc{}}
	}

	if startOff > 0 {
		if _, err := f.Seek(startOff, io.SeekStart); err != nil {
			return
		}
	}

	br := getScanBufReader()
	br.Reset(f)
	defer putScanBufReader(br)

	var scratch []byte
	consumed := startOff
	parsedAny := canIncremental
	var sessionID, customTitle string

	for {
		line, complete, rerr := readLineReuse(br, &scratch)
		trimmed := bytes.TrimSpace(line)
		lineValid := false
		if len(trimmed) >= 2 && trimmed[0] == '{' {
			rel, rec := vscodeJSONLPatchRelevant(trimmed)
			if !rel {
				if complete || trimmed[len(trimmed)-1] == '}' {
					lineValid = rec
					if rec {
						parsedAny = true
					}
				}
			} else {
				var p vscodeJSONLPatch
				if json.Unmarshal(trimmed, &p) == nil {
					lineValid = true
					parsedAny = true
					switch p.Kind {
					case 0:
						if len(p.V) > 0 {
							var snap vscodeSessionDoc
							if json.Unmarshal(p.V, &snap) == nil {
								if snap.SessionID != "" {
									sessionID = snap.SessionID
								}
								if snap.CustomTitle != "" {
									customTitle = snap.CustomTitle
								}
								if ts := parseUsageTime(snap.CreationDate); ts > 0 {
									tail.CreationTS = ts
								}
								if ts := parseUsageTime(snap.LastMessageDate); ts > 0 {
									tail.LastMessageTS = ts
								}
								tail.Pending = make(map[int]*vscodeRequestDoc, len(snap.Requests))
								tail.ReqLen = len(snap.Requests)
								for idx := range snap.Requests {
									reqCopy := snap.Requests[idx]
									tail.Pending[idx] = &reqCopy
								}
							}
						}
					case 1:
						if len(p.K) == 1 && len(p.V) > 0 {
							switch patchKeyStr(p.K[0]) {
							case "sessionId":
								_ = json.Unmarshal(p.V, &sessionID)
							case "customTitle":
								_ = json.Unmarshal(p.V, &customTitle)
							case "creationDate":
								var raw any
								if json.Unmarshal(p.V, &raw) == nil {
									if ts := parseUsageTime(raw); ts > 0 {
										tail.CreationTS = ts
									}
								}
							case "lastMessageDate":
								var raw any
								if json.Unmarshal(p.V, &raw) == nil {
									if ts := parseUsageTime(raw); ts > 0 {
										tail.LastMessageTS = ts
									}
								}
							case "requests":
								var reqs []vscodeRequestDoc
								if json.Unmarshal(p.V, &reqs) == nil {
									tail.Pending = make(map[int]*vscodeRequestDoc, len(reqs))
									tail.ReqLen = len(reqs)
									for idx := range reqs {
										reqCopy := reqs[idx]
										tail.Pending[idx] = &reqCopy
									}
								}
							}
						} else if len(p.K) >= 2 && patchKeyStr(p.K[0]) == "requests" && len(p.V) > 0 {
							if idx, ok := patchKeyIndex(p.K[1]); ok {
								prevLen := tail.ReqLen
								if idx >= tail.ReqLen {
									tail.ReqLen = idx + 1
								}
								if len(p.K) == 2 {
									var req vscodeRequestDoc
									if json.Unmarshal(p.V, &req) == nil {
										tail.Pending[idx] = &req
									}
								} else {
									req := tail.Pending[idx]
									if req == nil && idx >= prevLen {
										req = &vscodeRequestDoc{}
										tail.Pending[idx] = req
									}
									if req != nil {
										applyVSCodeRequestFieldPatch(req, p.K, p.V)
									}
								}
							}
						}
					case 2:
						if len(p.K) == 1 && patchKeyStr(p.K[0]) == "requests" && len(p.V) > 0 {
							var items []vscodeRequestDoc
							if json.Unmarshal(p.V, &items) == nil {
								base := tail.ReqLen
								if p.I != nil && *p.I >= 0 {
									base = min(*p.I, tail.ReqLen)
									for idx := range tail.Pending {
										if idx >= base {
											delete(tail.Pending, idx)
										}
									}
								}
								for j := range items {
									reqCopy := items[j]
									tail.Pending[base+j] = &reqCopy
								}
								tail.ReqLen = base + len(items)
							}
						}
					case 3:
						if len(p.K) == 2 && patchKeyStr(p.K[0]) == "requests" {
							if idx, ok := patchKeyIndex(p.K[1]); ok && idx < tail.ReqLen {
								delete(tail.Pending, idx)
							}
						}
					}
				}
			}
		} else if len(trimmed) == 0 {
			lineValid = true
		}

		if complete || lineValid {
			consumed += int64(len(line))
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			if parsedAny {
				break
			}
			return
		}
	}

	if !parsedAny {
		return
	}

	if tf == nil {
		tf = &TrackedFile{Kind: vscodeCopilotKind}
		if migratedFrom != "" {
			if legacyTF := u.state.Files[migratedFrom]; legacyTF != nil {
				if sessionID == "" || legacyTF.Ctx.Session == "" || sessionID == legacyTF.Ctx.Session {
					tf.Ctx = cloneParseCtx(legacyTF.Ctx)
				}
				delete(u.state.Files, migratedFrom)
			}
		}
		u.state.Files[path] = tf
	} else if sessionID != "" && tf.Ctx.Session != "" && sessionID != tf.Ctx.Session {
		tf.Ctx = ParseCtx{}
	}

	if cwd := readVSCodeWorkspaceCwd(path, wsCache); cwd != "" {
		setNonEmpty(&tf.Ctx.Cwd, cwd)
	}
	if sessionID != "" {
		setNonEmpty(&tf.Ctx.Session, sessionID)
	} else if tf.Ctx.Session == "" {
		stem := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
		setNonEmpty(&tf.Ctx.Session, stem)
	}
	setNonEmpty(&tf.Ctx.Title, customTitle)

	seenIDs := make(map[string]bool, len(tf.Ctx.LastIDs))
	for _, id := range tf.Ctx.LastIDs {
		seenIDs[id] = true
	}

	sessTS := tail.LastMessageTS
	if sessTS == 0 {
		sessTS = tail.CreationTS
	}
	if sessTS == 0 {
		sessTS = mtimeUnix
	}
	repo := repoLabel(tf.Ctx.Cwd)

	pendingIdxs := make([]int, 0, len(tail.Pending))
	for idx := range tail.Pending {
		pendingIdxs = append(pendingIdxs, idx)
	}
	sort.Ints(pendingIdxs)

	turnOpen := false
	for _, idx := range pendingIdxs {
		req := tail.Pending[idx]
		if req == nil {
			delete(tail.Pending, idx)
			continue
		}
		if req.Result == nil {
			completed := req.ModelState != nil && parseUsageTime(req.ModelState.CompletedAt) > 0
			if !req.IsCanceled && !completed {
				turnOpen = true
			}
			continue
		}
		turnOpen = false

		reqKey := strings.TrimSpace(req.RequestID)
		if reqKey == "" {
			reqKey = fmt.Sprintf("idx:%d:%d", idx, parseUsageTime(req.Timestamp))
		}
		if seenIDs[reqKey] {
			delete(tail.Pending, idx)
			continue
		}

		model, ts, us, ok := extractVSCodeRequestUsage(req, u.prices)
		if !ok {
			// Keep in Pending in case metadata/completionTokens arrives in a subsequent patch.
			continue
		}
		if ts == 0 {
			ts = sessTS
		}

		seenIDs[reqKey] = true
		tf.Ctx.LastIDs = append(tf.Ctx.LastIDs, reqKey)
		tf.Ctx.Seq++
		delete(tail.Pending, idx)

		setNonEmpty(&tf.Ctx.Model, model)
		tf.Ctx.Sum.Add(us)
		updateSpan(&tf.Ctx, ts)
		if ts >= cutoff {
			u.addBucketLocked(ts, vscodeCopilotKind, model, repo, us)
		}
	}

	if len(tail.Pending) == 0 {
		tail.Pending = nil
	}
	if consumed > 0 {
		tail.HeadHash, tail.TailHash = hashVSCodeFilePrefix(f, consumed)
	}
	tf.VSCodeTail = tail
	tf.Ctx.TurnOpen = turnOpen
	tf.Size = size
	tf.Offset = consumed
	tf.MtimeNS = mtimeNS
	u.dirty = true
	u.bumpStateRevLocked()
}

func (u *UsageTracker) scanVSCodeCopilotFileLocked(path string, cutoff int64, wsCache map[string]string) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return
	}
	size := info.Size()
	mtimeNS := info.ModTime().UnixNano()
	mtimeUnix := info.ModTime().Unix()

	tf := u.state.Files[path]
	isJSONL := strings.EqualFold(filepath.Ext(path), ".jsonl")
	var migratedFrom string
	if tf == nil && isJSONL {
		legacyPath := path[:len(path)-len(filepath.Ext(path))] + ".json"
		if legacyTF := u.state.Files[legacyPath]; legacyTF != nil && legacyTF.Kind == vscodeCopilotKind {
			migratedFrom = legacyPath
		}
	}
	if tf == nil && migratedFrom == "" && mtimeUnix < cutoff {
		return
	}
	if tf != nil && tf.Size == size && tf.MtimeNS == mtimeNS {
		return
	}
	if isJSONL {
		u.scanVSCodeCopilotJSONLIncrementalLocked(path, size, mtimeNS, mtimeUnix, cutoff, tf, migratedFrom, wsCache)
		return
	}

	doc, err := parseVSCodeSessionFile(path)
	if err != nil || doc == nil {
		return
	}

	if tf == nil {
		tf = &TrackedFile{Kind: vscodeCopilotKind}
		if migratedFrom != "" {
			if legacyTF := u.state.Files[migratedFrom]; legacyTF != nil {
				if doc.SessionID == "" || legacyTF.Ctx.Session == "" || doc.SessionID == legacyTF.Ctx.Session {
					tf.Ctx = cloneParseCtx(legacyTF.Ctx)
				}
				delete(u.state.Files, migratedFrom)
			}
		}
		u.state.Files[path] = tf
	} else if doc.SessionID != "" && tf.Ctx.Session != "" && doc.SessionID != tf.Ctx.Session {
		// Unlikely path reuse for a different session ID; reset per-session state.
		tf.Ctx = ParseCtx{}
	}

	if cwd := readVSCodeWorkspaceCwd(path, wsCache); cwd != "" {
		setNonEmpty(&tf.Ctx.Cwd, cwd)
	}
	if doc.SessionID != "" {
		setNonEmpty(&tf.Ctx.Session, doc.SessionID)
	} else if tf.Ctx.Session == "" {
		stem := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
		setNonEmpty(&tf.Ctx.Session, stem)
	}
	setNonEmpty(&tf.Ctx.Title, doc.CustomTitle)

	seenIDs := make(map[string]bool, len(tf.Ctx.LastIDs))
	for _, id := range tf.Ctx.LastIDs {
		seenIDs[id] = true
	}

	sessTS := parseUsageTime(doc.LastMessageDate)
	if sessTS == 0 {
		sessTS = parseUsageTime(doc.CreationDate)
	}
	if sessTS == 0 {
		sessTS = mtimeUnix
	}
	repo := repoLabel(tf.Ctx.Cwd)
	turnOpen := false

	for i := range doc.Requests {
		req := &doc.Requests[i]
		if req.Result == nil {
			completed := req.ModelState != nil && parseUsageTime(req.ModelState.CompletedAt) > 0
			if !req.IsCanceled && !completed {
				turnOpen = true
			}
			continue
		}
		turnOpen = false

		reqKey := strings.TrimSpace(req.RequestID)
		if reqKey == "" {
			reqKey = fmt.Sprintf("idx:%d:%d", i, parseUsageTime(req.Timestamp))
		}
		if seenIDs[reqKey] {
			continue
		}

		model, ts, us, ok := extractVSCodeRequestUsage(req, u.prices)
		if !ok {
			continue
		}
		if ts == 0 {
			ts = sessTS
		}

		seenIDs[reqKey] = true
		tf.Ctx.LastIDs = append(tf.Ctx.LastIDs, reqKey)
		tf.Ctx.Seq++

		setNonEmpty(&tf.Ctx.Model, model)
		tf.Ctx.Sum.Add(us)
		updateSpan(&tf.Ctx, ts)
		if ts >= cutoff {
			u.addBucketLocked(ts, vscodeCopilotKind, model, repo, us)
		}
	}

	tf.Ctx.TurnOpen = turnOpen
	tf.Size = size
	tf.Offset = size
	tf.MtimeNS = mtimeNS
	u.dirty = true
	u.bumpStateRevLocked()
}
