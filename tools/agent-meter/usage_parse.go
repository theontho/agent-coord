package meter

// Per-agent session log parsers (borrowed from bedside/src/agents/parse.rs
// and opencode.rs). Only session logs already written by each agent are read;
// credential files are never opened here.
//
// Supported agents:
//   claude          ~/.claude/projects (and $CLAUDE_CONFIG_DIR, ~/.config/claude/projects, Cowork desktop)
//   codex           ~/.codex/sessions (and $CODEX_HOME, shared with Codex Desktop)
//   agy             ~/.gemini/antigravity-cli/brain/*/.system_generated/logs/transcript_full.jsonl (+ desktop IDE)
//   gemini          ~/.gemini/tmp/*/chats/session-*.{jsonl,json} (and $GEMINI_CLI_HOME)
//   grok            ~/.grok/sessions/*/*/events.jsonl + ~/.grok/agent-host/sessions/*/usage.json
//   copilot         ~/.copilot/session-state/*/events.jsonl
//   vscode-copilot  VS Code workspaceStorage/*/chatSessions + emptyWindowChatSessions
//   cursor          Cursor state.vscdb + local tokscale/CSV cache
//   cursor-agent    ~/.cursor/projects/*/agent-transcripts/*.jsonl + ~/.cursor/chats/*/*/store.db
//   pi              ~/.pi/agent/sessions and ~/.omp/agent/sessions
//   opencode        ~/.local/share/opencode/opencode.db (read-only via sqlite3 CLI)
//   amp             ~/.local/share/amp/threads/**/*.json (and $AMP_DATA_DIR)
//   hermes          ~/.hermes/state.db and profiles/*/state.db (and $HERMES_HOME)
//   dsh             ~/.dsh/sessions/*/*/session[.vN].jsonl[.zstd] (and $DSH_HOME)

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// AgentKinds are the supported coding-agent kinds in canonical display order.
var AgentKinds = []string{
	"claude", "codex", "agy", "gemini", "grok",
	"copilot", "vscode-copilot", "cursor", "cursor-agent",
	"pi", "opencode", "amp", "hermes", "dsh",
}

// TokenUsage holds normalized token counts and optional USD cost for one turn
// or aggregated bucket. Reasoning is a subset of Output (not added again in Total).
type TokenUsage struct {
	Input      int64    `json:"input"`
	Output     int64    `json:"output"`
	CacheRead  int64    `json:"cache_read"`
	CacheWrite int64    `json:"cache_write"`
	Reasoning  int64    `json:"reasoning,omitempty"`
	Cost       *float64 `json:"cost,omitempty"`
	Turns      int64    `json:"turns,omitempty"`
	// Est is the estimated part of Cost, kept so it can be priced again. It
	// is shared between copies: replace it, never change it.
	Est *EstimatedCost `json:"est,omitempty"`
}

func (u TokenUsage) Total() int64 {
	return u.Input + u.Output + u.CacheRead + u.CacheWrite
}

func (u *TokenUsage) Add(o TokenUsage) {
	if u.Est != nil || o.Est != nil {
		u.Est = addEstimates(*u, o)
	}
	u.Input += o.Input
	u.Output += o.Output
	u.CacheRead += o.CacheRead
	u.CacheWrite += o.CacheWrite
	u.Reasoning += o.Reasoning
	u.Turns += o.Turns
	if o.Cost != nil {
		if u.Cost == nil {
			v := *o.Cost
			u.Cost = &v
		} else {
			*u.Cost += *o.Cost
		}
	}
}

// UsageEvent is one model response's usage extracted from a session log.
// When DedupeKey is non-empty (Claude parallel worker mode), the caller must
// filter it through SeenResponses.First before counting it into Sum/buckets.
type UsageEvent struct {
	TS        int64
	Provider  string
	Model     string
	Usage     TokenUsage
	DedupeKey string
}

// LocalLimit is a plan-limit reading logged locally by an agent (Codex
// rate_limits or Copilot quotaSnapshots).
type LocalLimit struct {
	Provider  string
	Plan      string
	Name      string
	UsedPct   float64
	RemPct    float64
	Unlimited bool
	ResetsAt  int64
	TS        int64
}

// ParseCtx is the per-log-file state persisted alongside its byte offset so
// incremental scans resume mid-file cleanly.
type ParseCtx struct {
	Session        string           `json:"session,omitempty"`
	Cwd            string           `json:"cwd,omitempty"`
	Branch         string           `json:"branch,omitempty"`
	Provider       string           `json:"provider,omitempty"`
	Model          string           `json:"model,omitempty"`
	Title          string           `json:"title,omitempty"`
	Sub            bool             `json:"sub,omitempty"`
	ParentSession  string           `json:"parent_session,omitempty"`
	ChildSessions  []string         `json:"child_sessions,omitempty"`
	LastIDs        []string         `json:"last_ids,omitempty"`
	Tot            [5]int64         `json:"tot,omitempty"`     // Codex cumulative [in, cache_r, out, reason, cache_w]
	Seq            int64            `json:"seq,omitempty"`     // Copilot root sequence, Agy step_index, Grok turnNumber
	SubSeq         map[string]int64 `json:"sub_seq,omitempty"` // Copilot per-sourceSessionId sequence (subagents have independent sequences)
	Sum            TokenUsage       `json:"sum,omitempty"`
	FirstTS        int64            `json:"first_ts,omitempty"`
	LastTS         int64            `json:"last_ts,omitempty"`
	TurnOpen       bool             `json:"turn_open,omitempty"`
	BG             int              `json:"bg,omitempty"`
	DSHIncremental bool             `json:"dsh_inc,omitempty"`
	DSHHeaderDone  bool             `json:"dsh_hdr,omitempty"`
	DSHSeeded      bool             `json:"dsh_seeded,omitempty"`
	DSHSeedDone    bool             `json:"dsh_seed_done,omitempty"`
	DSHCurProvider string           `json:"dsh_cur_prov,omitempty"`
	DSHCurModel    string           `json:"dsh_cur_model,omitempty"`
	DSHSafeSkip    int64            `json:"dsh_safe_skip,omitempty"`
}

// ParseOut collects events and local limits parsed from a batch of lines.
type ParseOut struct {
	Events   []UsageEvent
	Limits   []LocalLimit
	sumOwned bool
}

// SeenResponses deduplicates Claude responses across streaming lines, forked
// subagents, and backgrounded sessions using FNV-1a hashes (7-day retention).
type SeenResponses struct {
	Keys map[string]int64 `json:"keys"` // hex fnv64a -> unix ts
	base map[string]int64 // optional read-only snapshot for zero-copy parallel staging
}

const seenRetentionSec = 7 * 86400

func fnvKey(s string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return strconv.FormatUint(h.Sum64(), 16)
}

func (s *SeenResponses) First(key string, ts int64) bool {
	if s == nil {
		return true
	}
	hk := fnvKey(key)
	if s.base != nil {
		if _, exists := s.base[hk]; exists {
			return false
		}
	}
	if s.Keys == nil {
		s.Keys = map[string]int64{}
	}
	if _, exists := s.Keys[hk]; exists {
		return false
	}
	s.Keys[hk] = ts
	return true
}

func (s *SeenResponses) Prune(before int64) {
	if s == nil {
		return
	}
	for k, ts := range s.Keys {
		if ts > 0 && ts < before {
			delete(s.Keys, k)
		}
	}
}

// ---------------------------------------------------------------- helpers

func parseUsageTime(v any) int64 {
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || x <= 0 {
			return 0
		}
		if x > 1e12 { // milliseconds
			return int64(x / 1000)
		}
		return int64(x)
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return 0
		}
		if ts, ok := parseISO8601Bytes([]byte(s)); ok {
			return ts
		}
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t.Unix()
		}
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			return t.Unix()
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil && f > 0 {
			if f > 1e12 {
				return int64(f / 1000)
			}
			return int64(f)
		}
	}
	return 0
}

func mapAt(m map[string]any, keys ...string) any {
	var cur any = m
	for _, k := range keys {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = obj[k]
	}
	return cur
}

func strAt(m map[string]any, keys ...string) string {
	s, _ := mapAt(m, keys...).(string)
	return s
}

func intAt(m map[string]any, keys ...string) int64 {
	f, ok := mapAt(m, keys...).(float64)
	if !ok || math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
		return 0
	}
	if f > 1e15 {
		f = 1e15
	}
	return int64(f)
}

func floatAt(m map[string]any, keys ...string) (float64, bool) {
	f, ok := mapAt(m, keys...).(float64)
	if !ok || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

func optCost(c float64, ok bool) *float64 {
	if !ok || math.IsNaN(c) || math.IsInf(c, 0) || c < 0 || c > 1e12 {
		return nil
	}
	return &c
}

func setNonEmpty(dst *string, val string) {
	if val != "" {
		if len(val) > 512 {
			val = val[:512]
		}
		*dst = val
	}
}

func updateSpan(ctx *ParseCtx, ts int64) {
	if ts <= 0 {
		return
	}
	if ctx.FirstTS == 0 || ts < ctx.FirstTS {
		ctx.FirstTS = ts
	}
	if ts > ctx.LastTS {
		ctx.LastTS = ts
	}
}

func normalizeProvider(provider string) string {
	return strings.ToLower(strings.TrimSpace(provider))
}

// modelVendorAlias maps a model-ID namespace (OpenRouter's vendor prefix or a
// dotted provider prefix) to its provider label.
func modelVendorAlias(prefix string) string {
	switch normalizeProvider(prefix) {
	case "anthropic":
		return "anthropic"
	case "openai":
		return "openai"
	case "google", "google-ai-studio", "google-vertex", "google-vertex-ai", "vertex":
		return "google"
	case "xai", "x-ai", "x.ai":
		return "xai"
	case "deepseek":
		return "deepseek"
	case "alibaba", "alibaba-cloud", "dashscope", "qwen":
		return "alibaba"
	case "moonshot", "moonshotai", "kimi":
		return "moonshot"
	case "z-ai", "zai", "zhipu", "zhipuai", "thudm":
		return "zhipu"
	case "minimax":
		return "minimax"
	case "meta", "meta-llama", "llama":
		return "meta"
	case "mistral", "mistralai":
		return "mistral"
	case "microsoft", "azure":
		return "microsoft"
	case "nvidia":
		return "nvidia"
	case "tencent":
		return "tencent"
	case "xiaomi":
		return "xiaomi"
	case "stepfun":
		return "stepfun"
	case "meituan":
		return "meituan"
	case "amazon", "aws":
		return "amazon"
	case "cohere":
		return "cohere"
	case "perplexity":
		return "perplexity"
	case "ai21":
		return "ai21"
	case "databricks":
		return "databricks"
	default:
		return ""
	}
}

// providerFromModel infers the provider from a model ID when the session log
// did not record one (older buckets, harnesses such as Antigravity/Cursor that
// only name the model). Explicit providers always win over this fallback.
func providerFromModel(model string) string {
	m := normalizeProvider(model)
	if m == "" {
		return ""
	}
	if i := strings.IndexAny(m, "[:@"); i > 0 {
		m = m[:i]
	}
	if i := strings.IndexByte(m, '/'); i > 0 {
		if p := modelVendorAlias(m[:i]); p != "" {
			return p
		}
		m = m[i+1:]
	}
	if i := strings.IndexByte(m, '.'); i > 0 {
		if p := modelVendorAlias(m[:i]); p != "" {
			return p
		}
	}
	hasPrefix := func(prefixes ...string) bool {
		for _, prefix := range prefixes {
			if strings.HasPrefix(m, prefix) {
				return true
			}
		}
		return false
	}
	switch {
	case hasPrefix("claude"):
		return "anthropic"
	case hasPrefix("gpt-", "gpt4", "gpt5", "gpt6", "chatgpt", "o1-", "o1", "o3-", "o3", "o4-", "o4", "codex"):
		return "openai"
	case hasPrefix("gemini", "gemma", "palm", "imagen", "veo"):
		return "google"
	case hasPrefix("grok"):
		return "xai"
	case hasPrefix("deepseek"):
		return "deepseek"
	case hasPrefix("qwen", "qwq", "qvq"):
		return "alibaba"
	case hasPrefix("kimi", "moonshot"):
		return "moonshot"
	case hasPrefix("glm", "chatglm", "codegeex"):
		return "zhipu"
	case hasPrefix("minimax"):
		return "minimax"
	case hasPrefix("mimo"):
		return "xiaomi"
	case hasPrefix("longcat"):
		return "meituan"
	case hasPrefix("hunyuan", "hy3", "hy4", "hy5"):
		return "tencent"
	case hasPrefix("step-", "stepfun"):
		return "stepfun"
	case hasPrefix("muse", "llama", "codellama", "opt-"):
		return "meta"
	case hasPrefix("mai-", "phi-", "phi3", "phi4"):
		return "microsoft"
	case hasPrefix("nemotron"):
		return "nvidia"
	case hasPrefix("nova-"):
		return "amazon"
	case hasPrefix("command-", "command_"):
		return "cohere"
	case hasPrefix("mistral", "mixtral", "codestral", "devstral", "magistral", "pixtral"):
		return "mistral"
	case hasPrefix("sonar"):
		return "perplexity"
	case hasPrefix("jamba"):
		return "ai21"
	case hasPrefix("dbrx"):
		return "databricks"
	}
	return ""
}

func providerFor(kind, provider, model string) string {
	if p := normalizeProvider(provider); p != "" {
		return p
	}
	k := strings.ToLower(strings.TrimSpace(kind))
	switch k {
	case "claude":
		return "anthropic"
	case "codex":
		return "openai"
	case "copilot", "vscode-copilot":
		return "github-copilot"
	case "gemini":
		return "google"
	case "grok":
		return "xai"
	}
	if p := providerFromModel(model); p != "" {
		return p
	}
	// Old OpenCode buckets did not store providerID; its unidentified local
	// models (big-pickle, flint, ...) are served by OpenCode's own provider.
	if k == "opencode" {
		return "opencode"
	}
	return ""
}

func providerGroupKey(kind, provider, model string) string {
	if p := providerFor(kind, provider, model); p != "" {
		return p
	}
	return "unknown"
}

func emitUsage(ctx *ParseCtx, out *ParseOut, ts int64, model string, u TokenUsage) {
	emitUsageWithProvider(ctx, out, ts, "", model, u)
}

func emitUsageWithProvider(ctx *ParseCtx, out *ParseOut, ts int64, provider, model string, u TokenUsage) {
	if u.Total() == 0 && (u.Cost == nil || *u.Cost == 0) {
		return
	}
	if u.Turns == 0 {
		u.Turns = 1
	}
	p := normalizeProvider(provider)
	if p != "" {
		setNonEmpty(&ctx.Provider, p)
	} else {
		p = normalizeProvider(ctx.Provider)
	}
	setNonEmpty(&ctx.Model, model)
	if !out.sumOwned {
		ctx.Sum = cloneTokenUsageWithEst(ctx.Sum)
		out.sumOwned = true
	}
	ctx.Sum.addOwned(u, false)
	updateSpan(ctx, ts)
	out.Events = append(out.Events, UsageEvent{TS: ts, Provider: p, Model: ctx.Model, Usage: u})
}

func percentDecodePath(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
				b.WriteByte(byte(v))
				i += 2
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// ---------------------------------------------------------------- line parsers

// parseAgentLine parses one JSONL line for agent kind into ctx and out.
func parseAgentLine(kind string, line []byte, ctx *ParseCtx, seen *SeenResponses, prices *PriceTable, out *ParseOut) {
	line = bytes.TrimSpace(line)
	if len(line) < 2 || line[0] != '{' {
		return
	}
	switch kind {
	case "claude":
		parseClaudeLine(line, ctx, seen, prices, out)
	case "codex":
		parseCodexLine(line, ctx, prices, out)
	case "pi":
		parsePiLine(line, ctx, prices, out)
	case "copilot":
		parseCopilotLine(line, ctx, prices, out)
	case "agy":
		parseAgyLine(line, ctx, prices, out)
	case "grok":
		parseGrokEventLine(line, ctx)
	}
}

// rawStr holds either an unescaped raw byte slice from the JSON line or an
// already-decoded Go string (only populated when escapes are present).
type rawStr struct {
	raw     []byte
	decoded string
	escaped bool
}

func (r *rawStr) read(s *jsonFilterScanner) {
	raw, esc, isStr := s.readStringBytes()
	if !isStr || len(raw) == 0 {
		*r = rawStr{}
		return
	}
	if !esc {
		*r = rawStr{raw: raw}
		return
	}
	var out string
	if err := json.Unmarshal(raw, &out); err != nil {
		s.failed = true
		return
	}
	*r = rawStr{decoded: out, escaped: true}
}

func (r rawStr) empty() bool {
	if r.escaped {
		return r.decoded == ""
	}
	return len(r.raw) == 0
}

func (r rawStr) str() string {
	if r.escaped {
		return r.decoded
	}
	if len(r.raw) == 0 {
		return ""
	}
	return string(r.raw)
}

func (r rawStr) applyNonEmpty(dst *string) {
	if r.escaped {
		setNonEmpty(dst, r.decoded)
		return
	}
	raw := r.raw
	if len(raw) == 0 {
		return
	}
	if len(raw) > 512 {
		raw = raw[:512]
	}
	if len(*dst) == len(raw) && *dst == string(raw) {
		return
	}
	*dst = string(raw)
}

func (r rawStr) eqBytes(want []byte) bool {
	if r.escaped {
		return len(r.decoded) == len(want) && r.decoded == string(want)
	}
	return bytes.Equal(r.raw, want)
}

func (r rawStr) len() int {
	if r.escaped {
		return len(r.decoded)
	}
	return len(r.raw)
}

func keepClaudeJSON(depth int, key []byte) bool {
	switch depth {
	case 0:
		switch string(key) {
		case "type", "sessionId", "cwd", "gitBranch", "isSidechain", "timestamp", "requestId", "message", "customTitle", "aiTitle":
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

func parseClaudeLine(line []byte, ctx *ParseCtx, seen *SeenResponses, prices *PriceTable, out *ParseOut) {
	head := line
	if len(head) > 512 {
		head = head[:512]
	}
	if ty, ok := prefixType(line); ok {
		switch string(ty) {
		case "user":
			if bytes.Contains(head, []byte(`"type":"user","message"`)) {
				ctx.TurnOpen = !bytes.Contains(line, []byte("[Request interrupted by user"))
			}
			return
		case "ai-title", "custom-title":
			// fall through to parse title
		case "assistant":
			if !bytes.Contains(line, []byte(`"usage"`)) {
				return
			}
		default:
			return
		}
	} else {
		if bytes.Contains(head, []byte(`"type":"user","message"`)) {
			ctx.TurnOpen = !bytes.Contains(line, []byte("[Request interrupted by user"))
			return
		}
		if bytes.HasPrefix(line, []byte(`{"parentUuid":`)) &&
			(bytes.Contains(head, []byte(`,"type":"attachment",`)) ||
				bytes.Contains(head, []byte(`,"type":"system",`)) ||
				bytes.Contains(head, []byte(`,"type":"progress",`))) {
			return
		}
		knownAssistant := bytes.Contains(head, []byte(`"type":"assistant"`))
		if !knownAssistant {
			hasTitle := bytes.Contains(head, []byte(`"ai-title"`)) || bytes.Contains(head, []byte(`"custom-title"`))
			if !hasTitle {
				if !bytes.Contains(line, []byte(`"usage"`)) || !bytes.Contains(line, []byte(`"assistant"`)) {
					return
				}
			}
		} else if !bytes.Contains(line, []byte(`"usage"`)) {
			return
		}
	}

	const (
		claudeTypeNone = iota
		claudeTypeTitle
		claudeTypeAssistant
	)
	var (
		lineType    int
		customTitle rawStr
		aiTitle     rawStr
		sessionID   rawStr
		cwd         rawStr
		gitBranch   rawStr
		requestID   rawStr
		isSidechain bool
		ts          int64
		hasMsg      bool
		msgID       rawStr
		model       rawStr
		stopReason  rawStr
		hasUsage    bool
		us          TokenUsage
		ephem1h     int64
		webSearches int64
		usOnly      bool
		fast        bool
	)

	ok := scanJSONObject(line, func(key []byte, s *jsonFilterScanner) bool {
		switch string(key) {
		case "type":
			var ty rawStr
			ty.read(s)
			switch {
			case ty.eqBytes([]byte("assistant")):
				lineType = claudeTypeAssistant
			case ty.eqBytes([]byte("ai-title")), ty.eqBytes([]byte("custom-title")):
				lineType = claudeTypeTitle
			default:
				lineType = claudeTypeNone
			}
			return true
		case "customTitle":
			customTitle.read(s)
			return true
		case "aiTitle":
			aiTitle.read(s)
			return true
		case "sessionId":
			sessionID.read(s)
			return true
		case "cwd":
			cwd.read(s)
			return true
		case "gitBranch":
			gitBranch.read(s)
			return true
		case "isSidechain":
			isSidechain = s.readBool()
			return true
		case "timestamp":
			ts = s.readTimestamp()
			return true
		case "requestId":
			requestID.read(s)
			return true
		case "message":
			hasMsg = s.scanSubObject(1, func(mk []byte, ms *jsonFilterScanner) bool {
				switch string(mk) {
				case "id":
					msgID.read(ms)
					return true
				case "model":
					model.read(ms)
					return true
				case "stop_reason":
					stopReason.read(ms)
					return true
				case "usage":
					hasUsage = ms.scanSubObject(2, func(uk []byte, uss *jsonFilterScanner) bool {
						switch string(uk) {
						case "input_tokens":
							us.Input = uss.readInt64()
							return true
						case "output_tokens":
							us.Output = uss.readInt64()
							return true
						case "cache_read_input_tokens":
							us.CacheRead = uss.readInt64()
							return true
						case "cache_creation_input_tokens":
							us.CacheWrite = uss.readInt64()
							return true
						case "output_tokens_details":
							uss.scanSubObject(3, func(dk []byte, ds *jsonFilterScanner) bool {
								if bytes.Equal(dk, []byte("thinking_tokens")) {
									us.Reasoning = ds.readInt64()
									return true
								}
								return false
							})
							return true
						case "cache_creation":
							uss.scanSubObject(3, func(ck []byte, cs *jsonFilterScanner) bool {
								if bytes.Equal(ck, []byte("ephemeral_1h_input_tokens")) {
									ephem1h = cs.readInt64()
									return true
								}
								return false
							})
							return true
						case "server_tool_use":
							uss.scanSubObject(3, func(sk []byte, ss *jsonFilterScanner) bool {
								if bytes.Equal(sk, []byte("web_search_requests")) {
									webSearches = ss.readInt64()
									return true
								}
								return false
							})
							return true
						case "inference_geo":
							usOnly = uss.readStringEquals([]byte("us"))
							return true
						case "speed":
							fast = uss.readStringEquals([]byte("fast"))
							return true
						}
						return false
					})
					return true
				}
				return false
			})
			return true
		}
		return false
	})
	if !ok {
		return
	}
	if lineType == claudeTypeTitle {
		if !customTitle.empty() {
			customTitle.applyNonEmpty(&ctx.Title)
		} else {
			aiTitle.applyNonEmpty(&ctx.Title)
		}
		return
	}
	if lineType != claudeTypeAssistant {
		return
	}
	sessionID.applyNonEmpty(&ctx.Session)
	cwd.applyNonEmpty(&ctx.Cwd)
	gitBranch.applyNonEmpty(&ctx.Branch)
	if isSidechain {
		ctx.Sub = true
	}
	if !hasMsg {
		return
	}
	if !stopReason.empty() {
		if stopReason.eqBytes([]byte("tool_use")) {
			ctx.TurnOpen = true
		} else {
			ctx.TurnOpen = false
		}
	}
	if !hasUsage {
		return
	}
	deferredKey := ""
	if msgID.len()+requestID.len() > 0 {
		var key string
		if !msgID.escaped && !requestID.escaped && len(msgID.raw)+1+len(requestID.raw) <= 128 {
			var kbuf [128]byte
			n := copy(kbuf[:], msgID.raw)
			kbuf[n] = '/'
			n += 1 + copy(kbuf[n+1:], requestID.raw)
			key = string(kbuf[:n])
		} else {
			key = msgID.str() + "/" + requestID.str()
		}
		if contains(ctx.LastIDs, key) {
			return
		}
		if len(ctx.LastIDs) == 8 {
			copy(ctx.LastIDs, ctx.LastIDs[1:])
			ctx.LastIDs[7] = key
		} else {
			ctx.LastIDs = append(ctx.LastIDs, key)
			if len(ctx.LastIDs) > 8 {
				ctx.LastIDs = ctx.LastIDs[len(ctx.LastIDs)-8:]
			}
		}
		if seen != nil {
			if !seen.First(key, ts) {
				return
			}
		} else {
			deferredKey = key
		}
	}
	modelStr := ""
	if !model.empty() {
		if !model.escaped && len(ctx.Model) == len(model.raw) && ctx.Model == string(model.raw) {
			modelStr = ctx.Model
		} else {
			modelStr = model.str()
		}
	}
	extra := PriceExtra{
		CacheWrite1h: min(ephem1h, us.CacheWrite),
		WebSearches:  webSearches,
		USOnly:       usOnly,
		Fast:         fast,
	}
	prices.setEstimate(&us, modelStr, extra)
	if deferredKey != "" {
		if us.Total() == 0 && (us.Cost == nil || *us.Cost == 0) {
			return
		}
		if us.Turns == 0 {
			us.Turns = 1
		}
		setNonEmpty(&ctx.Model, modelStr)
		out.Events = append(out.Events, UsageEvent{TS: ts, Model: ctx.Model, Usage: us, DedupeKey: deferredKey})
		return
	}
	emitUsage(ctx, out, ts, modelStr, us)
}

type codexRateWindow struct {
	hasPct  bool
	usedPct float64
	mins    int64
	resets  int64
}

func scanCodexRateWindow(s *jsonFilterScanner, dst *codexRateWindow) bool {
	return s.scanSubObject(3, func(k []byte, ws *jsonFilterScanner) bool {
		switch string(k) {
		case "used_percent":
			if f, ok := ws.readFloat64(); ok {
				dst.usedPct = f
				dst.hasPct = true
			}
			return true
		case "window_minutes":
			dst.mins = ws.readInt64()
			return true
		case "resets_at":
			dst.resets = ws.readInt64()
			return true
		}
		return false
	})
}

func scanCodexTokenCounts(s *jsonFilterScanner, dst *[5]int64) bool {
	return s.scanSubObject(3, func(k []byte, ts *jsonFilterScanner) bool {
		switch string(k) {
		case "input_tokens":
			dst[0] = ts.readInt64()
			return true
		case "cached_input_tokens":
			dst[1] = ts.readInt64()
			return true
		case "output_tokens":
			dst[2] = ts.readInt64()
			return true
		case "reasoning_output_tokens":
			dst[3] = ts.readInt64()
			return true
		case "cache_write_input_tokens":
			dst[4] = ts.readInt64()
			return true
		}
		return false
	})
}

func parseCodexLine(line []byte, ctx *ParseCtx, prices *PriceTable, out *ParseOut) {
	head := line
	if len(head) > 200 {
		head = head[:200]
	}
	ty, hasPfx := codexPrefixType(line)
	if !hasPfx {
		ty, hasPfx = prefixType(line)
	}
	if hasPfx {
		switch string(ty) {
		case "event_msg":
			if bytes.Contains(head, []byte(`{"type":"task_started"`)) {
				ctx.TurnOpen = true
				return
			}
			if bytes.Contains(head, []byte(`{"type":"task_complete"`)) || bytes.Contains(head, []byte(`{"type":"turn_aborted"`)) {
				ctx.TurnOpen = false
				return
			}
			if !bytes.Contains(line, []byte(`"token_count"`)) {
				return
			}
		case "turn_context", "session_meta":
		default:
			return
		}
	} else {
		if bytes.Contains(head, []byte(`"type":"task_started"`)) {
			ctx.TurnOpen = true
			return
		}
		if bytes.Contains(head, []byte(`"type":"task_complete"`)) || bytes.Contains(head, []byte(`"type":"turn_aborted"`)) {
			ctx.TurnOpen = false
			return
		}
		if !bytes.Contains(line, []byte(`"token_count"`)) &&
			!bytes.Contains(line, []byte(`"turn_context"`)) &&
			!bytes.Contains(line, []byte(`"session_meta"`)) {
			return
		}
	}

	const (
		codexTypeNone = iota
		codexTypeSessionMeta
		codexTypeTurnContext
		codexTypeEventMsg
	)
	var (
		lineType      int
		ts            int64
		hasPayload    bool
		pID           rawStr
		pCwd          rawStr
		pBranch       rawStr
		pModel        rawStr
		pIsTokenCount bool
		hasSubagent   bool
		parentThread1 rawStr
		parentThread2 rawStr
		hasRateLimits bool
		rlPlan        rawStr
		rlPrimary     codexRateWindow
		rlSecondary   codexRateWindow
		hasInfo       bool
		hasTotal      bool
		totCounts     [5]int64
		hasLast       bool
		lastCounts    [5]int64
	)

	ok := scanJSONObject(line, func(key []byte, s *jsonFilterScanner) bool {
		switch string(key) {
		case "type":
			var lt rawStr
			lt.read(s)
			switch {
			case lt.eqBytes([]byte("event_msg")):
				lineType = codexTypeEventMsg
			case lt.eqBytes([]byte("turn_context")):
				lineType = codexTypeTurnContext
			case lt.eqBytes([]byte("session_meta")):
				lineType = codexTypeSessionMeta
			default:
				lineType = codexTypeNone
			}
			return true
		case "timestamp":
			ts = s.readTimestamp()
			return true
		case "payload":
			hasPayload = s.scanSubObject(1, func(pk []byte, ps *jsonFilterScanner) bool {
				switch string(pk) {
				case "id":
					pID.read(ps)
					return true
				case "cwd":
					pCwd.read(ps)
					return true
				case "model":
					pModel.read(ps)
					return true
				case "type":
					pIsTokenCount = ps.readStringEquals([]byte("token_count"))
					return true
				case "git":
					ps.scanSubObject(2, func(gk []byte, gs *jsonFilterScanner) bool {
						if bytes.Equal(gk, []byte("branch")) {
							pBranch.read(gs)
							return true
						}
						return false
					})
					return true
				case "source":
					ps.scanSubObject(2, func(sk []byte, ss *jsonFilterScanner) bool {
						if bytes.Equal(sk, []byte("subagent")) {
							ss.skipWS()
							if ss.i < len(ss.b) && bytes.HasPrefix(ss.b[ss.i:], []byte("null")) {
								ss.i += 4
								return true
							}
							hasSubagent = true
							if ss.i < len(ss.b) && ss.b[ss.i] == '{' {
								ss.scanObject(3, func(subk []byte, subs *jsonFilterScanner) bool {
									switch string(subk) {
									case "thread_spawn":
										subs.scanSubObject(4, func(tk []byte, ts2 *jsonFilterScanner) bool {
											if bytes.Equal(tk, []byte("parent_thread_id")) {
												parentThread1.read(ts2)
												return true
											}
											return false
										})
										return true
									case "parent_thread_id":
										parentThread2.read(subs)
										return true
									}
									return false
								})
								return true
							}
							if !ss.skipValue(3) {
								ss.failed = true
							}
							return true
						}
						return false
					})
					return true
				case "rate_limits":
					hasRateLimits = ps.scanSubObject(2, func(rk []byte, rs *jsonFilterScanner) bool {
						switch string(rk) {
						case "plan_type":
							rlPlan.read(rs)
							return true
						case "primary":
							scanCodexRateWindow(rs, &rlPrimary)
							return true
						case "secondary":
							scanCodexRateWindow(rs, &rlSecondary)
							return true
						}
						return false
					})
					return true
				case "info":
					hasInfo = ps.scanSubObject(2, func(ik []byte, is *jsonFilterScanner) bool {
						switch string(ik) {
						case "total_token_usage":
							hasTotal = scanCodexTokenCounts(is, &totCounts)
							return true
						case "last_token_usage":
							hasLast = scanCodexTokenCounts(is, &lastCounts)
							return true
						}
						return false
					})
					return true
				}
				return false
			})
			return true
		}
		return false
	})
	if !ok || !hasPayload {
		return
	}

	switch lineType {
	case codexTypeSessionMeta:
		pID.applyNonEmpty(&ctx.Session)
		pCwd.applyNonEmpty(&ctx.Cwd)
		pBranch.applyNonEmpty(&ctx.Branch)
		if hasSubagent {
			ctx.Sub = true
			if !parentThread1.empty() {
				parentThread1.applyNonEmpty(&ctx.ParentSession)
			} else {
				parentThread2.applyNonEmpty(&ctx.ParentSession)
			}
		}
	case codexTypeTurnContext:
		pModel.applyNonEmpty(&ctx.Model)
		pCwd.applyNonEmpty(&ctx.Cwd)
	case codexTypeEventMsg:
		if !pIsTokenCount {
			return
		}
		if hasRateLimits {
			plan := rlPlan.str()
			for _, w := range [2]codexRateWindow{rlPrimary, rlSecondary} {
				if !w.hasPct {
					continue
				}
				name := windowName(w.mins)
				if name == "" {
					continue
				}
				out.Limits = append(out.Limits, LocalLimit{
					Provider: "codex",
					Plan:     plan,
					Name:     name,
					UsedPct:  w.usedPct,
					RemPct:   math.Max(0, 100-w.usedPct),
					ResetsAt: w.resets,
					TS:       ts,
				})
			}
		}
		if !hasInfo {
			return
		}
		var d [5]int64
		if hasTotal {
			back := false
			for i := 0; i < 5; i++ {
				if totCounts[i] < ctx.Tot[i] {
					back = true
					break
				}
			}
			if back {
				if hasLast {
					d = lastCounts
				}
			} else {
				for i := 0; i < 5; i++ {
					d[i] = totCounts[i] - ctx.Tot[i]
				}
			}
			ctx.Tot = totCounts
		} else if hasLast {
			d = lastCounts
		}
		// OpenAI input_tokens includes cached reads and writes.
		freshIn := max(0, d[0]-d[1]-d[4])
		us := TokenUsage{
			Input:      freshIn,
			CacheRead:  d[1],
			Output:     d[2],
			Reasoning:  d[3],
			CacheWrite: d[4],
		}
		prices.setEstimate(&us, ctx.Model, PriceExtra{})
		emitUsage(ctx, out, ts, ctx.Model, us)
	}
}

func keepPiJSON(depth int, key []byte) bool {
	switch depth {
	case 0:
		switch string(key) {
		case "type", "id", "parentSession", "cwd", "modelId", "model", "provider", "timestamp", "message":
			return true
		}
		return false
	case 1:
		switch string(key) {
		case "role", "stopReason", "usage", "model", "provider", "timestamp":
			return true
		}
		return false
	default:
		return true
	}
}

func parsePiLine(line []byte, ctx *ParseCtx, prices *PriceTable, out *ParseOut) {
	head := line
	if len(head) > 256 {
		head = head[:256]
	}
	if ty, ok := prefixType(line); ok {
		switch string(ty) {
		case "message":
			if bytes.Contains(head, []byte(`"role":"user"`)) || bytes.Contains(head, []byte(`"role":"toolResult"`)) {
				ctx.TurnOpen = true
				return
			}
			if !bytes.Contains(line, []byte(`"usage"`)) {
				return
			}
		case "session", "model_change":
		default:
			return
		}
	} else {
		if bytes.Contains(head, []byte(`"type":"message"`)) &&
			(bytes.Contains(head, []byte(`"role":"user"`)) || bytes.Contains(head, []byte(`"role":"toolResult"`))) {
			ctx.TurnOpen = true
			return
		}
		if !bytes.Contains(line, []byte(`"usage"`)) &&
			!bytes.Contains(line, []byte(`"session"`)) &&
			!bytes.Contains(line, []byte(`"model_change"`)) {
			return
		}
	}
	v, ok := parseJSONFiltered(line, keepPiJSON)
	if !ok {
		return
	}
	switch strAt(v, "type") {
	case "session":
		parent := strAt(v, "parentSession")
		setNonEmpty(&ctx.Session, strAt(v, "id"))
		if p := normalizeProvider(strAt(v, "provider")); p != "" {
			setNonEmpty(&ctx.Provider, p)
		}
		if parent != "" {
			stem := strings.TrimSuffix(filepath.Base(strings.ReplaceAll(parent, `\`, "/")), ".jsonl")
			if i := strings.LastIndexByte(stem, '_'); i >= 0 && i+1 < len(stem) {
				stem = stem[i+1:]
			}
			ctx.Sub = true
			if stem != "" {
				setNonEmpty(&ctx.ParentSession, stem)
			}
		}
		setNonEmpty(&ctx.Cwd, strAt(v, "cwd"))
	case "model_change":
		if p := normalizeProvider(strAt(v, "provider")); p != "" {
			setNonEmpty(&ctx.Provider, p)
		}
		m := strAt(v, "modelId")
		if m == "" {
			m = strAt(v, "model")
		}
		setNonEmpty(&ctx.Model, m)
	case "message":
		msg, ok := v["message"].(map[string]any)
		if !ok {
			return
		}
		if strAt(msg, "role") == "assistant" {
			switch strAt(msg, "stopReason") {
			case "":
			case "toolUse":
				ctx.TurnOpen = true
			default:
				ctx.TurnOpen = false
			}
		}
		uObj, ok := msg["usage"].(map[string]any)
		if !ok {
			return
		}
		us := TokenUsage{
			Input:      intAt(uObj, "input"),
			CacheRead:  intAt(uObj, "cacheRead"),
			Output:     intAt(uObj, "output"),
			Reasoning:  intAt(uObj, "reasoning"),
			CacheWrite: intAt(uObj, "cacheWrite"),
		}
		model := strAt(msg, "model")
		provider := strAt(msg, "provider")
		if c, ok := floatAt(uObj, "cost", "total"); ok {
			us.Cost = optCost(c, true)
		}
		if us.Cost == nil {
			prices.setEstimateWithProvider(&us, provider, model, PriceExtra{})
		}
		ts := parseUsageTime(v["timestamp"])
		if ts == 0 {
			ts = parseUsageTime(msg["timestamp"])
		}
		emitUsageWithProvider(ctx, out, ts, provider, model, us)
	}
}

func keepCopilotJSON(depth int, key []byte) bool {
	switch depth {
	case 0:
		switch string(key) {
		case "type", "timestamp", "data":
			return true
		}
		return false
	case 1:
		switch string(key) {
		case "sessionId", "context", "newModel", "usage", "quotaSnapshots":
			return true
		}
		return false
	default:
		return true
	}
}

// hasQuotedBytes checks whether line contains `"` + tail without searching for
// a leading `"` byte, avoiding Go's bytes.Index Rabin-Karp fallback on dense JSON.
func hasQuotedBytes(line, tail []byte) bool {
	off := 1
	for off < len(line) {
		p := bytes.Index(line[off:], tail)
		if p < 0 {
			return false
		}
		pos := off + p
		if line[pos-1] == '"' {
			return true
		}
		off = pos + len(tail)
	}
	return false
}

// hasAgySubagentInvoke checks whether line contains `"invoke_subagent"` using
// rare leading `_` to stay in SIMD IndexByte instead of Rabin-Karp.
func hasAgySubagentInvoke(line []byte) bool {
	const suffix = `_subagent"`
	off := 7
	for off < len(line) {
		p := bytes.Index(line[off:], []byte(suffix))
		if p < 0 {
			return false
		}
		pos := off + p
		if bytes.Equal(line[pos-7:pos], []byte(`"invoke`)) {
			return true
		}
		off = pos + len(suffix)
	}
	return false
}

// hasAgyTokenField checks whether line contains `"input_tokens"` or `"output_tokens"`
// in a single SIMD pass anchored on rare leading `_`.
func hasAgyTokenField(line []byte) bool {
	const suffix = `_tokens"`
	off := 6
	for off < len(line) {
		p := bytes.Index(line[off:], []byte(suffix))
		if p < 0 {
			return false
		}
		pos := off + p
		if bytes.Equal(line[pos-6:pos], []byte(`"input`)) {
			return true
		}
		if pos >= 7 && bytes.Equal(line[pos-7:pos], []byte(`"output`)) {
			return true
		}
		off = pos + len(suffix)
	}
	return false
}

func extractAgySubagentIDs(line []byte, ctx *ParseCtx) {
	// Search without leading '"' to stay in SIMD IndexByte.
	for _, field := range [][]byte{[]byte(`conversationId":"`), []byte(`conversation_id":"`)} {
		idx := 1
		for idx < len(line) {
			pos := bytes.Index(line[idx:], field)
			if pos < 0 {
				break
			}
			abs := idx + pos
			if line[abs-1] != '"' {
				idx = abs + len(field)
				continue
			}
			start := abs + len(field)
			end := bytes.IndexByte(line[start:], '"')
			if end <= 0 || end > 128 {
				break
			}
			cid := string(line[start : start+end])
			if cid != "" && cid != ctx.Session && !contains(ctx.ChildSessions, cid) {
				ctx.ChildSessions = append(ctx.ChildSessions, cid)
			}
			idx = start + end + 1
		}
	}
}

// scanJSONArray scans a JSON array at s.b[s.i] == '[', calling onElem(s) for
// each element. If onElem returns false, the element is skipped cleanly. If the
// next token is not '[', the value (e.g. null) is skipped and false is returned.
func (s *jsonFilterScanner) scanJSONArray(depth int, onElem func(s *jsonFilterScanner) bool) bool {
	s.skipWS()
	if s.i >= len(s.b) {
		s.failed = true
		return false
	}
	if s.b[s.i] != '[' {
		if !s.skipValue(depth) {
			s.failed = true
		}
		return false
	}
	if depth > maxFilterJSONDepth {
		s.failed = true
		return false
	}
	s.i++
	s.skipWS()
	if s.i < len(s.b) && s.b[s.i] == ']' {
		s.i++
		return true
	}
	for {
		s.skipWS()
		if !onElem(s) {
			if !s.skipValue(depth + 1) {
				s.failed = true
				return false
			}
		} else if s.failed {
			return false
		}
		s.skipWS()
		if s.i >= len(s.b) {
			s.failed = true
			return false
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
		return false
	}
}

func (s *jsonFilterScanner) readAnyScalar() any {
	s.skipWS()
	if s.i >= len(s.b) {
		s.failed = true
		return nil
	}
	switch s.b[s.i] {
	case '"':
		str, ok := s.decodeString()
		if !ok {
			s.failed = true
			return nil
		}
		return str
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		f, ok := s.readFloat64()
		if !ok {
			return nil
		}
		return f
	default:
		if !s.skipValue(0) {
			s.failed = true
		}
		return nil
	}
}

var largeFileBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 64*1024)
		return &b
	},
}

const maxPooledFileBufCap = 32 * 1024 * 1024

func readFilePooled(path string, hintSize int64) (data []byte, release func(), err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	sz := hintSize
	if sz <= 0 {
		if fi, serr := f.Stat(); serr == nil && fi.Size() > 0 {
			sz = fi.Size()
		}
	}
	bp := largeFileBufPool.Get().(*[]byte)
	buf := (*bp)[:0]
	releaseFn := func() {
		if cap(buf) <= maxPooledFileBufCap {
			*bp = buf[:0]
			largeFileBufPool.Put(bp)
		}
	}
	if sz > 0 {
		want := int(sz) + 1
		if cap(buf) < want {
			buf = make([]byte, 0, want)
		}
	}
	for {
		if len(buf) == cap(buf) {
			nextCap := cap(buf) * 2
			if nextCap < 64*1024 {
				nextCap = 64 * 1024
			}
			nb := make([]byte, len(buf), nextCap)
			copy(nb, buf)
			buf = nb
		}
		n, rerr := f.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if rerr == io.EOF {
			return buf, releaseFn, nil
		}
		if rerr != nil {
			releaseFn()
			return nil, nil, rerr
		}
	}
}

func parseCopilotLine(line []byte, ctx *ParseCtx, prices *PriceTable, out *ParseOut) {
	if ty, ok := prefixType(line); ok {
		switch string(ty) {
		case "abort", "session.error", "session.task_complete":
			ctx.TurnOpen = false
			return
		case "session.shutdown":
			ctx.TurnOpen = false
			ctx.BG = 0
			return
		case "subagent.started":
			ctx.BG = min(ctx.BG+1, 1000)
			return
		case "subagent.completed", "subagent.failed":
			ctx.BG = max(ctx.BG-1, 0)
			return
		case "session.usage_record", "session.start", "session.model_change":
		case "model.model_call_success", "assistant.usage":
			if !hasQuotedBytes(line, []byte(`quotaSnapshots"`)) {
				return
			}
		default:
			return
		}
	} else {
		hasUsage := hasQuotedBytes(line, []byte(`session.usage_record"`))
		hasStart := hasQuotedBytes(line, []byte(`session.start"`))
		hasModel := hasQuotedBytes(line, []byte(`session.model_change"`))
		hasQuota := hasQuotedBytes(line, []byte(`quotaSnapshots"`))
		if !hasUsage && !hasStart && !hasModel && !hasQuota {
			head := line
			if len(head) > 256 {
				head = head[:256]
			}
			switch {
			case bytes.Contains(head, []byte(`"type":"abort"`)),
				bytes.Contains(head, []byte(`"type":"session.error"`)),
				bytes.Contains(head, []byte(`"type":"session.task_complete"`)):
				ctx.TurnOpen = false
			case bytes.Contains(head, []byte(`"type":"session.shutdown"`)):
				ctx.TurnOpen = false
				ctx.BG = 0
			case bytes.Contains(head, []byte(`"type":"subagent.started"`)):
				ctx.BG = min(ctx.BG+1, 1000)
			case bytes.Contains(head, []byte(`"type":"subagent.completed"`)),
				bytes.Contains(head, []byte(`"type":"subagent.failed"`)):
				ctx.BG = max(ctx.BG-1, 0)
			}
			return
		}
	}
	v, ok := parseJSONFiltered(line, keepCopilotJSON)
	if !ok {
		return
	}
	d, ok := v["data"].(map[string]any)
	if !ok {
		return
	}
	ts := parseUsageTime(v["timestamp"])
	if qs, ok := d["quotaSnapshots"].(map[string]any); ok {
		for name, raw := range qs {
			snap, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			rem, ok := floatAt(snap, "remainingPercentage")
			if !ok {
				continue
			}
			unlim, _ := snap["isUnlimitedEntitlement"].(bool)
			out.Limits = append(out.Limits, LocalLimit{
				Provider:  "copilot",
				Name:      name,
				RemPct:    rem,
				UsedPct:   math.Max(0, 100-rem),
				Unlimited: unlim,
				ResetsAt:  parseUsageTime(snap["resetDate"]),
				TS:        ts,
			})
		}
	}
	switch strAt(v, "type") {
	case "session.start":
		setNonEmpty(&ctx.Session, strAt(d, "sessionId"))
		setNonEmpty(&ctx.Cwd, strAt(d, "context", "cwd"))
		setNonEmpty(&ctx.Branch, strAt(d, "context", "branch"))
	case "session.model_change":
		setNonEmpty(&ctx.Model, strAt(d, "newModel"))
	case "session.usage_record":
		uObj, ok := d["usage"].(map[string]any)
		if !ok {
			return
		}
		if seq, ok := floatAt(uObj, "accounting", "sequence"); ok {
			s := int64(seq)
			srcSess := strAt(uObj, "accounting", "sourceSessionId")
			if srcSess != "" && srcSess != ctx.Session {
				if ctx.SubSeq == nil {
					ctx.SubSeq = map[string]int64{}
				}
				if s <= ctx.SubSeq[srcSess] {
					return
				}
				ctx.SubSeq[srcSess] = s
			} else {
				if s <= ctx.Seq {
					return
				}
				ctx.Seq = s
			}
		}
		rawIn := intAt(uObj, "inputTokens")
		cacheR := intAt(uObj, "cacheReadTokens")
		cacheW := intAt(uObj, "cacheWriteTokens")
		us := TokenUsage{
			Input:      max(0, rawIn-cacheR-cacheW),
			CacheRead:  cacheR,
			CacheWrite: cacheW,
			Output:     intAt(uObj, "outputTokens"),
			Reasoning:  intAt(uObj, "reasoningTokens"),
		}
		model := strAt(uObj, "model")
		if nano, ok := floatAt(uObj, "copilotUsage", "totalNanoAiu"); ok && prices != nil {
			us.Cost = optCost(nano/1e9*prices.CopilotUSDPerCredit, true)
		}
		if us.Cost == nil {
			prices.setEstimate(&us, model, PriceExtra{})
		}
		emitUsage(ctx, out, ts, model, us)
	}
}

const (
	agyMaxLastIDs     = 64
	agyNoStepLinesKey = "agy:nostep_lines"
	agyNoStepSkipKey  = "agy:nostep_skip"
)

func parseAgyLine(line []byte, ctx *ParseCtx, prices *PriceTable, out *ParseOut) {
	// Fast-skip leading USER lines: they never carry MODEL token usage and only
	// need checking for rare <USER_SETTINGS_CHANGE> "Model Selection" updates.
	if bytes.HasPrefix(line, []byte(`{"source":"USER"`)) {
		if bytes.Contains(line, []byte("Model Selection")) {
			if m := extractAgyModelSelection(line); m != "" {
				ctx.Model = m
			}
		}
		return
	}
	// Fast-skip leading TOOL lines: they never carry MODEL token usage, only
	// check for invoke_subagent child conversation IDs using SIMD-friendly '_'.
	if bytes.HasPrefix(line, []byte(`{"source":"TOOL"`)) {
		if hasAgySubagentInvoke(line) {
			extractAgySubagentIDs(line, ctx)
		}
		return
	}

	// Older agy transcripts (pre-Nov 2026) omitted "model" on PLANNER_RESPONSE
	// lines, recording the chosen model only in <USER_SETTINGS_CHANGE> lines.
	if bytes.Contains(line, []byte("Model Selection")) {
		if m := extractAgyModelSelection(line); m != "" {
			ctx.Model = m
		}
	}
	if hasAgySubagentInvoke(line) {
		extractAgySubagentIDs(line, ctx)
	}
	leadingModel := bytes.HasPrefix(line, []byte(`{"source":"MODEL"`))
	if !leadingModel && !hasAgyTokenField(line) {
		return
	}

	var (
		isModel     bool
		hasTokField bool
		hasStep     bool
		stepVal     float64
		model       rawStr
		ts          int64
		us          TokenUsage
	)
	ok := scanJSONObject(line, func(key []byte, s *jsonFilterScanner) bool {
		switch string(key) {
		case "source":
			isModel = s.readStringEquals([]byte("MODEL"))
			return true
		case "step_index":
			if f, isNum := s.readFloat64(); isNum {
				stepVal = f
				hasStep = true
			}
			return true
		case "model":
			model.read(s)
			return true
		case "created_at":
			ts = s.readTimestamp()
			return true
		case "input_tokens":
			hasTokField = true
			us.Input = s.readInt64()
			return true
		case "cache_read_tokens":
			us.CacheRead = s.readInt64()
			return true
		case "output_tokens":
			hasTokField = true
			us.Output = s.readInt64()
			return true
		case "thinking_tokens":
			us.Reasoning = s.readInt64()
			return true
		}
		return false
	})
	if !ok || !isModel || !hasTokField {
		return
	}
	if hasStep {
		s := int64(stepVal)
		if s <= ctx.Seq {
			return
		}
		ctx.Seq = s
	}
	modelStr := ctx.Model
	if !model.empty() {
		if !model.escaped && len(ctx.Model) == len(model.raw) && ctx.Model == string(model.raw) {
			modelStr = ctx.Model
		} else {
			modelStr = model.str()
		}
	}
	prices.setEstimate(&us, modelStr, PriceExtra{})
	if !hasStep {
		if ctx.SubSeq == nil {
			ctx.SubSeq = map[string]int64{}
		}
		ctx.SubSeq[agyNoStepLinesKey]++
		if skip := ctx.SubSeq[agyNoStepSkipKey]; skip > 0 {
			if skip == 1 {
				delete(ctx.SubSeq, agyNoStepSkipKey)
			} else {
				ctx.SubSeq[agyNoStepSkipKey] = skip - 1
			}
			return
		}
		key := fmt.Sprintf("agy:%d:%s:%d:%d:%d:%d", ts, modelStr, us.Input, us.Output, us.CacheRead, us.Reasoning)
		if contains(ctx.LastIDs, key) {
			return
		}
		ctx.LastIDs = append(ctx.LastIDs, key)
		if len(ctx.LastIDs) > agyMaxLastIDs {
			drop := len(ctx.LastIDs) - agyMaxLastIDs
			copy(ctx.LastIDs, ctx.LastIDs[drop:])
			clear(ctx.LastIDs[agyMaxLastIDs:])
			ctx.LastIDs = ctx.LastIDs[:agyMaxLastIDs]
		}
	}
	emitUsage(ctx, out, ts, modelStr, us)
}

// extractAgyModelSelection parses the model display name from an agy
// <USER_SETTINGS_CHANGE> entry ("The user changed setting `Model Selection`
// from X to Y.") and normalizes it to a canonical slug (e.g.
// "Gemini 3.8 Flash (Medium)" -> "gemini-3.8-flash-medium").
func extractAgyModelSelection(line []byte) string {
	var row struct {
		Content string `json:"content"`
	}
	content := ""
	if json.Unmarshal(line, &row) == nil && row.Content != "" {
		content = row.Content
	} else {
		content = string(line)
	}
	const marker = "Model Selection` from "
	idx := strings.LastIndex(content, marker)
	if idx < 0 {
		return ""
	}
	rest := content[idx+len(marker):]
	toIdx := strings.Index(rest, " to ")
	if toIdx < 0 {
		return ""
	}
	rest = rest[toIdx+len(" to "):]
	// Stop at sentence-ending period (followed by space, newline, '<', or EOF),
	// NOT a decimal dot inside a version number like "3.8".
	end := len(rest)
	for i := 0; i < len(rest); i++ {
		if rest[i] == '\n' || rest[i] == '\r' || rest[i] == '<' {
			end = i
			break
		}
		if rest[i] == '.' && (i+1 == len(rest) || rest[i+1] == ' ' || rest[i+1] == '\n' || rest[i+1] == '\r' || rest[i+1] == '<') {
			end = i
			break
		}
	}
	return normalizeAgyDisplayModel(rest[:end])
}

func normalizeAgyDisplayModel(name string) string {
	name = strings.TrimSpace(strings.ToLower(name))
	if name == "" || name == "none" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(name))
	prevDash := false
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' {
			b.WriteByte(c)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	return strings.Trim(b.String(), "-.")
}

func parseGrokEventLine(line []byte, ctx *ParseCtx) {
	if !bytes.Contains(line, []byte(`"turn_started"`)) && !bytes.Contains(line, []byte(`"turn_ended"`)) {
		return
	}
	var v map[string]any
	if err := json.Unmarshal(line, &v); err != nil {
		return
	}
	switch strAt(v, "type") {
	case "turn_started":
		ctx.TurnOpen = true
		setNonEmpty(&ctx.Session, strAt(v, "session_id"))
		setNonEmpty(&ctx.Model, strAt(v, "model_id"))
	case "turn_ended":
		ctx.TurnOpen = false
	}
}

// parseGrokUsageJSON parses Grok Build's usage.json, emitting only turns with
// turnNumber > ctx.Seq.
func parseGrokUsageJSON(data []byte, ctx *ParseCtx, out *ParseOut) {
	var v map[string]any
	if err := json.Unmarshal(data, &v); err != nil {
		return
	}
	setNonEmpty(&ctx.Session, strAt(v, "sessionId"))
	turnsRaw, ok := v["turns"].([]any)
	if !ok {
		return
	}
	type numberedTurn struct {
		n int64
		m map[string]any
	}
	var turns []numberedTurn
	for _, item := range turnsRaw {
		t, ok := item.(map[string]any)
		if !ok {
			continue
		}
		nf, ok := floatAt(t, "turnNumber")
		if !ok {
			continue
		}
		n := int64(nf)
		if n > ctx.Seq {
			turns = append(turns, numberedTurn{n, t})
		}
	}
	sort.Slice(turns, func(i, j int) bool { return turns[i].n < turns[j].n })
	for _, item := range turns {
		ctx.Seq = item.n
		t := item.m
		rawIn := intAt(t, "inputTokens")
		cacheR := intAt(t, "cachedReadTokens")
		us := TokenUsage{
			Input:      max(0, rawIn-cacheR),
			CacheRead:  cacheR,
			CacheWrite: intAt(t, "cacheCreationTokens"),
			Output:     intAt(t, "outputTokens"),
			Reasoning:  intAt(t, "reasoningTokens"),
		}
		if ticks, ok := floatAt(t, "costUsdTicks"); ok {
			us.Cost = optCost(ticks/1e10, true)
		}
		emitUsage(ctx, out, parseUsageTime(t["endedAt"]), strAt(t, "primaryModelId"), us)
	}
}

// ---------------------------------------------------------------- OpenCode (SQLite via sqlite3 CLI)

const (
	openCodeLookbackMS = 5 * 60 * 1000
	openCodeBatch      = 4000
	asciiUS            = byte(0x1f)
	asciiRS            = byte(0x1e)
)

type openCodeSchema struct {
	msgTable   string
	typed      bool
	hasUpdated bool
	sesTable   string
	hasDir     bool
	hasTitle   bool
}

type openCodeMsg struct {
	ID          string
	Session     string
	Cwd         string
	Title       string
	Provider    string
	Model       string
	CompletedMS int64
	Usage       TokenUsage
}

var sqlite3RunFn = runSQLite3

func findSQLite3() string {
	if p, err := exec.LookPath("sqlite3"); err == nil {
		return p
	}
	for _, d := range []string{"/usr/bin", "/bin", "/usr/local/bin", "/opt/homebrew/bin", "/opt/local/bin"} {
		cand := filepath.Join(d, "sqlite3")
		if windows {
			cand += ".exe"
		}
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			return cand
		}
	}
	return ""
}

func runSQLite3(dbPath, sql string) ([]byte, error) {
	bin := findSQLite3()
	if bin == "" {
		return nil, fmt.Errorf("sqlite3 not found")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "-readonly", "-bail", "-batch", "-noheader", "-ascii", "-init", os.DevNull, dbPath)
	cmd.Stdin = strings.NewReader(".timeout 250\n" + sql + "\n")
	cmd.Env = []string{}
	return cmd.Output()
}

func sqlite3RunIsDefault() bool {
	return reflect.ValueOf(sqlite3RunFn).Pointer() == reflect.ValueOf(runSQLite3).Pointer()
}

func splitASCIIColsReuse(rec []byte, cols [][]byte) [][]byte {
	cols = cols[:0]
	for {
		p := bytes.IndexByte(rec, asciiUS)
		if p < 0 {
			cols = append(cols, rec)
			return cols
		}
		cols = append(cols, rec[:p])
		rec = rec[p+1:]
	}
}

func readASCIIRecordReuse(r *bufio.Reader, scratch *[]byte) (rec []byte, err error) {
	frag, err := r.ReadSlice(asciiRS)
	if err == nil {
		return frag[:len(frag)-1], nil
	}
	if err != bufio.ErrBufferFull {
		if len(frag) > 0 && frag[len(frag)-1] == asciiRS {
			frag = frag[:len(frag)-1]
		}
		return frag, err
	}
	buf := append((*scratch)[:0], frag...)
	for err == bufio.ErrBufferFull {
		frag, err = r.ReadSlice(asciiRS)
		buf = append(buf, frag...)
	}
	*scratch = buf
	if len(buf) > 0 && buf[len(buf)-1] == asciiRS {
		buf = buf[:len(buf)-1]
	}
	return buf, err
}

// runSQLite3Stream executes a read-only SQLite query and streams each
// asciiRS-delimited row directly to onRow via StdoutPipe + bufio.Reader.
// When tests override sqlite3RunFn, it transparently delegates to sqlite3RunFn.
func runSQLite3Stream(dbPath, sql string, onRow func(cols [][]byte) error) error {
	if !sqlite3RunIsDefault() {
		raw, err := sqlite3RunFn(dbPath, sql)
		if err != nil {
			return err
		}
		var cols [][]byte
		for len(raw) > 0 {
			var rec []byte
			if p := bytes.IndexByte(raw, asciiRS); p >= 0 {
				rec = raw[:p]
				raw = raw[p+1:]
			} else {
				rec = raw
				raw = nil
			}
			if len(rec) == 0 || bytes.Equal(rec, []byte("\n")) {
				continue
			}
			cols = splitASCIIColsReuse(rec, cols)
			if err := onRow(cols); err != nil {
				return err
			}
		}
		return nil
	}

	bin := findSQLite3()
	if bin == "" {
		return fmt.Errorf("sqlite3 not found")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "-readonly", "-bail", "-batch", "-noheader", "-ascii", "-init", os.DevNull, dbPath)
	cmd.Stdin = strings.NewReader(".timeout 250\n" + sql + "\n")
	cmd.Env = []string{}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}

	br := getScanBufReader()
	defer putScanBufReader(br)
	br.Reset(stdout)
	var scratch []byte
	var cols [][]byte
	var cbErr error

	for {
		rec, rerr := readASCIIRecordReuse(br, &scratch)
		if len(rec) > 0 && !bytes.Equal(rec, []byte("\n")) {
			cols = splitASCIIColsReuse(rec, cols)
			if err := onRow(cols); err != nil {
				cbErr = err
				cancel()
				break
			}
		}
		if rerr != nil {
			if rerr != io.EOF {
				cbErr = rerr
				cancel()
			}
			break
		}
	}
	waitErr := cmd.Wait()
	if cbErr != nil {
		return cbErr
	}
	return waitErr
}

func splitSQLiteASCII(out []byte) [][]string {
	var rows [][]string
	for _, raw := range bytes.Split(out, []byte{asciiRS}) {
		if len(raw) == 0 || bytes.Equal(raw, []byte("\n")) {
			continue
		}
		cols := bytes.Split(raw, []byte{asciiUS})
		row := make([]string, len(cols))
		for i, c := range cols {
			row[i] = string(c)
		}
		rows = append(rows, row)
	}
	return rows
}

func probeOpenCodeSchema(rows [][]string) *openCodeSchema {
	has := func(table, col string) bool {
		for _, r := range rows {
			if len(r) == 2 && r[0] == table && r[1] == col {
				return true
			}
		}
		return false
	}
	full := func(table string) bool {
		return has(table, "id") && has(table, "session_id") && has(table, "time_created") && has(table, "data")
	}
	s := &openCodeSchema{}
	switch {
	case full("session_message"):
		s.msgTable = "session_message"
		s.typed = has("session_message", "type")
		s.hasUpdated = has("session_message", "time_updated")
		if has("session_v2", "id") {
			s.sesTable = "session_v2"
		}
	case full("message"):
		s.msgTable = "message"
		s.hasUpdated = has("message", "time_updated")
		if has("session", "id") {
			s.sesTable = "session"
		}
	default:
		return nil
	}
	if s.sesTable != "" {
		s.hasDir = has(s.sesTable, "directory")
		s.hasTitle = has(s.sesTable, "title")
	}
	return s
}

const openCodeProbeSQL = "SELECT m.name, p.name FROM sqlite_master m JOIN pragma_table_info(m.name) p " +
	"WHERE m.type = 'table' AND m.name IN ('session_message','session_v2','message','session');"

func buildOpenCodeQuerySQL(s *openCodeSchema, loMS int64) string {
	clean := func(expr string) string {
		return fmt.Sprintf("replace(replace(%s,char(30),' '),char(31),' ')", expr)
	}
	x := func(p string) string { return fmt.Sprintf("json_extract(m.d,'$.%s')", p) }
	join, dirExpr, titleExpr := "", "NULL", "NULL"
	if s.sesTable != "" {
		join = fmt.Sprintf(`LEFT JOIN "%s" s ON s.id = m.session_id`, s.sesTable)
		if s.hasDir {
			dirExpr = "s.directory"
		}
		if s.hasTitle {
			titleExpr = clean("s.title")
		}
	}
	typCond, roleCond := "", fmt.Sprintf("AND %s = 'assistant'", x("role"))
	if s.typed {
		typCond, roleCond = "AND type = 'assistant'", ""
	}
	createdLo := loMS - 24*3600*1000
	updatedLo := loMS - 60*1000
	if loMS <= 0 {
		createdLo = 0
		updatedLo = 0
	}
	return fmt.Sprintf(
		`WITH m AS (SELECT id, session_id, CASE WHEN json_valid(data) THEN data ELSE '{}' END AS d FROM "%s" `+
			`WHERE time_created >= %d AND time_updated >= %d %s) `+
			`SELECT 'M', m.id, m.session_id, %s, %s, CAST(%s AS INTEGER), %s, %s, %s, %s, %s, %s, %s, %s FROM m %s `+
			`WHERE %s >= %d %s ORDER BY 6, 2 LIMIT %d;`,
		s.msgTable, createdLo, updatedLo, typCond,
		clean(fmt.Sprintf("coalesce(%s, %s)", x("path.cwd"), dirExpr)),
		titleExpr,
		x("time.completed"),
		clean(fmt.Sprintf("coalesce(%s, %s)", x("model.id"), x("modelID"))),
		x("tokens.input"),
		x("tokens.output"),
		x("tokens.reasoning"),
		x("tokens.cache.read"),
		x("tokens.cache.write"),
		x("cost"),
		clean(fmt.Sprintf("coalesce(CASE WHEN json_type(m.d,'$.model')='object' THEN json_extract(m.d,'$.model.providerID') END, %s)", x("providerID"))),
		join,
		x("time.completed"), loMS, roleCond, openCodeBatch,
	)
}

// buildOpenCodeStreamSQL builds a single streaming query that avoids SQLite's
// per-row json_extract/json_valid calls, ORDER BY, and 4000-row LIMIT paging.
// Row JSON payloads are parsed once in Go via scanJSONObject.
func buildOpenCodeStreamSQL(s *openCodeSchema, loMS int64) string {
	clean := func(expr string) string {
		return fmt.Sprintf("replace(replace(COALESCE(%s,''),char(30),' '),char(31),' ')", expr)
	}
	join, dirExpr, titleExpr := "", "''", "''"
	if s.sesTable != "" {
		join = fmt.Sprintf(`LEFT JOIN "%s" s ON s.id = m.session_id`, s.sesTable)
		if s.hasDir {
			dirExpr = clean("s.directory")
		}
		if s.hasTitle {
			titleExpr = clean("s.title")
		}
	}
	roleCond := `AND instr(m.data, '"assistant"') > 0`
	if s.typed {
		roleCond = `AND m.type = 'assistant'`
	}
	createdLo := loMS - 24*3600*1000
	updatedLo := loMS - 60*1000
	if loMS <= 0 {
		createdLo = 0
		updatedLo = 0
	}
	timeCond := fmt.Sprintf("m.time_created >= %d", createdLo)
	if s.hasUpdated {
		timeCond += fmt.Sprintf(" AND m.time_updated >= %d", updatedLo)
	}
	return fmt.Sprintf(
		`SELECT 'D', %s, %s, %s, %s, %s FROM "%s" m %s WHERE %s %s;`,
		clean("m.id"),
		clean("m.session_id"),
		dirExpr,
		titleExpr,
		clean("m.data"),
		s.msgTable,
		join,
		timeCond,
		roleCond,
	)
}

func parseOpenCodeDataJSON(raw []byte, requireRole bool, loMS int64, fallbackDir string, prices *PriceTable) (cwd, provider, model string, completedMS int64, us TokenUsage, ok bool) {
	var (
		isAssistant  bool
		pathCwd      rawStr
		modelObjID   rawStr
		modelObjProv rawStr
		topModelID   rawStr
		topProvID    rawStr
		hasCompleted bool
		inp          int64
		outTok       int64
		reason       int64
		cacheR       int64
		cacheW       int64
		hasCost      bool
		costVal      float64
	)
	parsed := scanJSONObject(raw, func(key []byte, s *jsonFilterScanner) bool {
		switch string(key) {
		case "role":
			if requireRole {
				isAssistant = s.readStringEquals([]byte("assistant"))
				return true
			}
			return false
		case "path":
			s.scanSubObject(1, func(pk []byte, ps *jsonFilterScanner) bool {
				if bytes.Equal(pk, []byte("cwd")) {
					pathCwd.read(ps)
					return true
				}
				return false
			})
			return true
		case "time":
			s.scanSubObject(1, func(tk []byte, ts *jsonFilterScanner) bool {
				if bytes.Equal(tk, []byte("completed")) {
					if f, isNum := ts.readFloat64(); isNum && f > 0 {
						if f > 1e15 {
							f = 1e15
						}
						completedMS = int64(f)
						hasCompleted = true
					}
					return true
				}
				return false
			})
			return true
		case "model":
			s.scanSubObject(1, func(mk []byte, ms *jsonFilterScanner) bool {
				switch string(mk) {
				case "id":
					modelObjID.read(ms)
					return true
				case "providerID":
					modelObjProv.read(ms)
					return true
				}
				return false
			})
			return true
		case "modelID":
			topModelID.read(s)
			return true
		case "providerID":
			topProvID.read(s)
			return true
		case "tokens":
			s.scanSubObject(1, func(tk []byte, ts *jsonFilterScanner) bool {
				switch string(tk) {
				case "input":
					inp = ts.readInt64()
					return true
				case "output":
					outTok = ts.readInt64()
					return true
				case "reasoning":
					reason = ts.readInt64()
					return true
				case "cache":
					ts.scanSubObject(2, func(ck []byte, cs *jsonFilterScanner) bool {
						switch string(ck) {
						case "read":
							cacheR = cs.readInt64()
							return true
						case "write":
							cacheW = cs.readInt64()
							return true
						}
						return false
					})
					return true
				}
				return false
			})
			return true
		case "cost":
			if f, isNum := s.readFloat64(); isNum && f >= 0 {
				costVal = f
				hasCost = true
			}
			return true
		}
		return false
	})
	if !parsed {
		return "", "", "", 0, TokenUsage{}, false
	}
	if requireRole && !isAssistant {
		return "", "", "", 0, TokenUsage{}, false
	}
	if !hasCompleted || completedMS < loMS {
		return "", "", "", 0, TokenUsage{}, false
	}
	if !pathCwd.empty() {
		cwd = strings.TrimSpace(pathCwd.str())
	} else {
		cwd = strings.TrimSpace(fallbackDir)
	}
	if !modelObjID.empty() {
		model = strings.TrimSpace(modelObjID.str())
	} else {
		model = strings.TrimSpace(topModelID.str())
	}
	if !modelObjProv.empty() {
		provider = normalizeProvider(modelObjProv.str())
	} else {
		provider = normalizeProvider(topProvID.str())
	}
	us = TokenUsage{
		Input:      inp,
		Output:     outTok + reason, // OpenCode excludes reasoning from output
		Reasoning:  reason,
		CacheRead:  cacheR,
		CacheWrite: cacheW,
		Turns:      1,
	}
	if hasCost {
		c := costVal
		us.Cost = &c
	} else if prices != nil {
		prices.setEstimate(&us, model, PriceExtra{})
	}
	return cwd, provider, model, completedMS, us, true
}

func parseOpenCodeStreamRow(cols [][]byte, requireRole bool, loMS int64, prices *PriceTable) (openCodeMsg, bool) {
	if len(cols) == 0 {
		return openCodeMsg{}, false
	}
	if len(cols) == 6 && len(cols[0]) == 1 && cols[0][0] == 'D' {
		cwd, prov, model, completedMS, us, ok := parseOpenCodeDataJSON(cols[5], requireRole, loMS, string(cols[3]), prices)
		if !ok {
			return openCodeMsg{}, false
		}
		return openCodeMsg{
			ID:          string(cols[1]),
			Session:     string(cols[2]),
			Cwd:         cwd,
			Title:       strings.TrimSpace(string(cols[4])),
			CompletedMS: completedMS,
			Provider:    prov,
			Model:       model,
			Usage:       us,
		}, true
	}
	if len(cols) == 14 && len(cols[0]) == 1 && cols[0][0] == 'M' {
		row := make([]string, 14)
		for i := range cols {
			row[i] = string(cols[i])
		}
		msgs := parseOpenCodeRows([][]string{row}, prices)
		if len(msgs) == 1 {
			return msgs[0], true
		}
	}
	return openCodeMsg{}, false
}

func parseOpenCodeRows(rows [][]string, prices *PriceTable) []openCodeMsg {
	parseTok := func(s string) int64 {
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
	var out []openCodeMsg
	for _, r := range rows {
		if len(r) != 14 || r[0] != "M" {
			continue
		}
		inp, outTok, reason := parseTok(r[7]), parseTok(r[8]), parseTok(r[9])
		u := TokenUsage{
			Input:      inp,
			Output:     outTok + reason, // OpenCode excludes reasoning from output
			Reasoning:  reason,
			CacheRead:  parseTok(r[10]),
			CacheWrite: parseTok(r[11]),
			Turns:      1,
		}
		if c, err := strconv.ParseFloat(strings.TrimSpace(r[12]), 64); err == nil && !math.IsNaN(c) && !math.IsInf(c, 0) && c >= 0 {
			u.Cost = &c
		}
		model := strings.TrimSpace(r[6])
		if u.Cost == nil && prices != nil {
			prices.setEstimate(&u, model, PriceExtra{})
		}
		out = append(out, openCodeMsg{
			ID:          r[1],
			Session:     r[2],
			Cwd:         strings.TrimSpace(r[3]),
			Title:       strings.TrimSpace(r[4]),
			CompletedMS: parseTok(r[5]),
			Provider:    normalizeProvider(r[13]),
			Model:       model,
			Usage:       u,
		})
	}
	return out
}

func windowName(minutes int64) string {
	switch minutes {
	case 0:
		return ""
	case 300:
		return "5h"
	case 10080:
		return "weekly"
	case 43200:
		return "monthly"
	default:
		if minutes%1440 == 0 {
			return fmt.Sprintf("%dd", minutes/1440)
		}
		if minutes%60 == 0 {
			return fmt.Sprintf("%dh", minutes/60)
		}
		return fmt.Sprintf("%dm", minutes)
	}
}
