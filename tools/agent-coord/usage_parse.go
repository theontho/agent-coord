package main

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

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// AgentKinds are the supported coding-agent kinds in canonical display order.
var AgentKinds = []string{
	"claude", "codex", "agy", "gemini", "grok",
	"copilot", "vscode-copilot", "cursor", "cursor-agent",
	"pi", "opencode", "amp", "hermes",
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
}

func (u TokenUsage) Total() int64 {
	return u.Input + u.Output + u.CacheRead + u.CacheWrite
}

func (u *TokenUsage) Add(o TokenUsage) {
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
	Session       string           `json:"session,omitempty"`
	Cwd           string           `json:"cwd,omitempty"`
	Branch        string           `json:"branch,omitempty"`
	Model         string           `json:"model,omitempty"`
	Title         string           `json:"title,omitempty"`
	Sub           bool             `json:"sub,omitempty"`
	ParentSession string           `json:"parent_session,omitempty"`
	ChildSessions []string         `json:"child_sessions,omitempty"`
	LastIDs       []string         `json:"last_ids,omitempty"`
	Tot           [5]int64         `json:"tot,omitempty"`     // Codex cumulative [in, cache_r, out, reason, cache_w]
	Seq           int64            `json:"seq,omitempty"`     // Copilot root sequence, Agy step_index, Grok turnNumber
	SubSeq        map[string]int64 `json:"sub_seq,omitempty"` // Copilot per-sourceSessionId sequence (subagents have independent sequences)
	Sum           TokenUsage       `json:"sum,omitempty"`
	FirstTS       int64            `json:"first_ts,omitempty"`
	LastTS        int64            `json:"last_ts,omitempty"`
	TurnOpen      bool             `json:"turn_open,omitempty"`
	BG            int              `json:"bg,omitempty"`
}

// ParseOut collects events and local limits parsed from a batch of lines.
type ParseOut struct {
	Events []UsageEvent
	Limits []LocalLimit
}

// SeenResponses deduplicates Claude responses across streaming lines, forked
// subagents, and backgrounded sessions using FNV-1a hashes (7-day retention).
type SeenResponses struct {
	Keys map[string]int64 `json:"keys"` // hex fnv64a -> unix ts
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
	if s.Keys == nil {
		s.Keys = map[string]int64{}
	}
	hk := fnvKey(key)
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

func emitUsage(ctx *ParseCtx, out *ParseOut, ts int64, model string, u TokenUsage) {
	if u.Total() == 0 && (u.Cost == nil || *u.Cost == 0) {
		return
	}
	if u.Turns == 0 {
		u.Turns = 1
	}
	setNonEmpty(&ctx.Model, model)
	ctx.Sum.Add(u)
	updateSpan(ctx, ts)
	out.Events = append(out.Events, UsageEvent{TS: ts, Model: ctx.Model, Usage: u})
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
	v, ok := parseJSONFiltered(line, keepClaudeJSON)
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
	setNonEmpty(&ctx.Session, strAt(v, "sessionId"))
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
	model := strAt(msg, "model")
	key := strAt(msg, "id") + "/" + strAt(v, "requestId")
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
	if cost, ok := prices.Estimate(model, us, extra); ok {
		us.Cost = &cost
	}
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

func keepCodexJSON(depth int, key []byte) bool {
	switch depth {
	case 0:
		switch string(key) {
		case "type", "timestamp", "payload":
			return true
		}
		return false
	case 1:
		switch string(key) {
		case "id", "cwd", "git", "source", "model", "type", "rate_limits", "info":
			return true
		}
		return false
	default:
		return true
	}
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
	v, ok := parseJSONFiltered(line, keepCodexJSON)
	if !ok {
		return
	}
	p, ok := v["payload"].(map[string]any)
	if !ok {
		return
	}
	ts := parseUsageTime(v["timestamp"])
	switch strAt(v, "type") {
	case "session_meta":
		setNonEmpty(&ctx.Session, strAt(p, "id"))
		setNonEmpty(&ctx.Cwd, strAt(p, "cwd"))
		setNonEmpty(&ctx.Branch, strAt(p, "git", "branch"))
		if src, ok := p["source"].(map[string]any); ok && src["subagent"] != nil {
			ctx.Sub = true
			parentID := strAt(src, "subagent", "thread_spawn", "parent_thread_id")
			if parentID == "" {
				parentID = strAt(src, "subagent", "parent_thread_id")
			}
			setNonEmpty(&ctx.ParentSession, parentID)
		}
	case "turn_context":
		setNonEmpty(&ctx.Model, strAt(p, "model"))
		setNonEmpty(&ctx.Cwd, strAt(p, "cwd"))
	case "event_msg":
		if strAt(p, "type") != "token_count" {
			return
		}
		if rl, ok := p["rate_limits"].(map[string]any); ok {
			plan := strAt(rl, "plan_type")
			for _, k := range []string{"primary", "secondary"} {
				w, ok := rl[k].(map[string]any)
				if !ok {
					continue
				}
				pct, ok := floatAt(w, "used_percent")
				if !ok {
					continue
				}
				mins := intAt(w, "window_minutes")
				name := windowName(mins)
				if name == "" {
					continue
				}
				out.Limits = append(out.Limits, LocalLimit{
					Provider: "codex",
					Plan:     plan,
					Name:     name,
					UsedPct:  pct,
					RemPct:   math.Max(0, 100-pct),
					ResetsAt: intAt(w, "resets_at"),
					TS:       ts,
				})
			}
		}
		info, ok := p["info"].(map[string]any)
		if !ok {
			return
		}
		counts := func(o map[string]any) [5]int64 {
			if o == nil {
				return [5]int64{}
			}
			return [5]int64{
				intAt(o, "input_tokens"),
				intAt(o, "cached_input_tokens"),
				intAt(o, "output_tokens"),
				intAt(o, "reasoning_output_tokens"),
				intAt(o, "cache_write_input_tokens"),
			}
		}
		var d [5]int64
		if totObj, ok := info["total_token_usage"].(map[string]any); ok {
			cur := counts(totObj)
			back := false
			for i := 0; i < 5; i++ {
				if cur[i] < ctx.Tot[i] {
					back = true
					break
				}
			}
			if back {
				if lastObj, ok := info["last_token_usage"].(map[string]any); ok {
					d = counts(lastObj)
				}
			} else {
				for i := 0; i < 5; i++ {
					d[i] = cur[i] - ctx.Tot[i]
				}
			}
			ctx.Tot = cur
		} else if lastObj, ok := info["last_token_usage"].(map[string]any); ok {
			d = counts(lastObj)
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
		if cost, ok := prices.Estimate(ctx.Model, us, PriceExtra{}); ok {
			us.Cost = &cost
		}
		emitUsage(ctx, out, ts, ctx.Model, us)
	}
}

func keepPiJSON(depth int, key []byte) bool {
	switch depth {
	case 0:
		switch string(key) {
		case "type", "id", "parentSession", "cwd", "modelId", "model", "timestamp", "message":
			return true
		}
		return false
	case 1:
		switch string(key) {
		case "role", "stopReason", "usage", "model", "timestamp":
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
		if c, ok := floatAt(uObj, "cost", "total"); ok {
			us.Cost = optCost(c, true)
		}
		if us.Cost == nil {
			if c, ok := prices.Estimate(model, us, PriceExtra{}); ok {
				us.Cost = &c
			}
		}
		ts := parseUsageTime(v["timestamp"])
		if ts == 0 {
			ts = parseUsageTime(msg["timestamp"])
		}
		emitUsage(ctx, out, ts, model, us)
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
			if !bytes.Contains(line, []byte(`"quotaSnapshots"`)) {
				return
			}
		default:
			return
		}
	} else {
		hasUsage := bytes.Contains(line, []byte(`"session.usage_record"`))
		hasStart := bytes.Contains(line, []byte(`"session.start"`))
		hasModel := bytes.Contains(line, []byte(`"session.model_change"`))
		hasQuota := bytes.Contains(line, []byte(`"quotaSnapshots"`))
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
			if c, ok := prices.Estimate(model, us, PriceExtra{}); ok {
				us.Cost = &c
			}
		}
		emitUsage(ctx, out, ts, model, us)
	}
}

func keepAgyJSON(depth int, key []byte) bool {
	if depth != 0 {
		return false
	}
	switch string(key) {
	case "source", "step_index", "model", "created_at", "input_tokens", "cache_read_tokens", "output_tokens", "thinking_tokens":
		return true
	}
	return false
}

func parseAgyLine(line []byte, ctx *ParseCtx, prices *PriceTable, out *ParseOut) {
	// Older agy transcripts (pre-Nov 2026) omitted "model" on PLANNER_RESPONSE
	// lines, recording the chosen model only in <USER_SETTINGS_CHANGE> lines.
	if bytes.Contains(line, []byte("Model Selection")) {
		if m := extractAgyModelSelection(line); m != "" {
			ctx.Model = m
		}
	}
	if bytes.Contains(line, []byte(`"invoke_subagent"`)) {
		// Record child conversation IDs spawned by invoke_subagent for session-tree linking.
		for _, field := range []string{`"conversationId":"`, `"conversation_id":"`} {
			idx := 0
			for {
				pos := bytes.Index(line[idx:], []byte(field))
				if pos < 0 {
					break
				}
				start := idx + pos + len(field)
				end := bytes.IndexByte(line[start:], '"')
				if end <= 0 || end > 128 {
					break
				}
				cid := string(line[start : start+end])
				if cid != "" && cid != ctx.Session && !contains(ctx.ChildSessions, cid) {
					ctx.ChildSessions = append(ctx.ChildSessions, cid)
				}
				idx = start + end
			}
		}
	}
	if !bytes.Contains(line, []byte(`"input_tokens"`)) && !bytes.Contains(line, []byte(`"output_tokens"`)) {
		return
	}
	v, ok := parseJSONFiltered(line, keepAgyJSON)
	if !ok {
		return
	}
	if strAt(v, "source") != "MODEL" {
		return
	}
	hasStep := false
	if step, ok := floatAt(v, "step_index"); ok {
		hasStep = true
		s := int64(step)
		if s <= ctx.Seq {
			return
		}
		ctx.Seq = s
	}
	us := TokenUsage{
		Input:     intAt(v, "input_tokens"),
		CacheRead: intAt(v, "cache_read_tokens"),
		Output:    intAt(v, "output_tokens"),
		Reasoning: intAt(v, "thinking_tokens"),
	}
	model := strAt(v, "model")
	if model == "" {
		model = ctx.Model
	}
	if c, ok := prices.Estimate(model, us, PriceExtra{}); ok {
		us.Cost = &c
	}
	ts := parseUsageTime(v["created_at"])
	if !hasStep {
		key := fmt.Sprintf("agy:%d:%s:%d:%d:%d:%d", ts, model, us.Input, us.Output, us.CacheRead, us.Reasoning)
		if contains(ctx.LastIDs, key) {
			return
		}
		ctx.LastIDs = append(ctx.LastIDs, key)
	}
	emitUsage(ctx, out, ts, model, us)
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
	msgTable string
	typed    bool
	sesTable string
	hasDir   bool
	hasTitle bool
}

type openCodeMsg struct {
	ID          string
	Session     string
	Cwd         string
	Title       string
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
		if has("session_v2", "id") {
			s.sesTable = "session_v2"
		}
	case full("message"):
		s.msgTable = "message"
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
			`SELECT 'M', m.id, m.session_id, %s, %s, CAST(%s AS INTEGER), %s, %s, %s, %s, %s, %s, %s FROM m %s `+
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
		join,
		x("time.completed"), loMS, roleCond, openCodeBatch,
	)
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
		if len(r) != 13 || r[0] != "M" {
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
			if c, ok := prices.Estimate(model, u, PriceExtra{}); ok {
				u.Cost = &c
			}
		}
		out = append(out, openCodeMsg{
			ID:          r[1],
			Session:     r[2],
			Cwd:         strings.TrimSpace(r[3]),
			Title:       strings.TrimSpace(r[4]),
			CompletedMS: parseTok(r[5]),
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
