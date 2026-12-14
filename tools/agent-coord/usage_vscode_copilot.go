package main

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
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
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

	br := bufio.NewReaderSize(f, scanBufSize)
	var scratch []byte
	var doc vscodeSessionDoc
	parsedAny := false

	for {
		line, _, rerr := readLineReuse(br, &scratch)
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) >= 2 && trimmed[0] == '{' {
			var p vscodeJSONLPatch
			if json.Unmarshal(trimmed, &p) == nil {
				applyVSCodeJSONLPatch(&doc, &p)
				parsedAny = true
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
	case prices != nil:
		if c, ok := prices.Estimate(model, us, PriceExtra{}); ok {
			us.Cost = &c
		}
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

func (u *UsageTracker) scanVSCodeCopilotFileLocked(path string, cutoff int64, wsCache map[string]string) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return
	}
	size := info.Size()
	mtimeNS := info.ModTime().UnixNano()
	mtimeUnix := info.ModTime().Unix()

	tf := u.state.Files[path]
	var migratedFrom string
	if tf == nil && strings.EqualFold(filepath.Ext(path), ".jsonl") {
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
}
