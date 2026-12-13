package main

// Read native stack membership and track exact-head asynchronous landing
// (stack_landing.py).

import (
	"fmt"
	"math"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	stackSHARe  = regexp.MustCompile(`^(?:[a-fA-F0-9]{40}|[a-fA-F0-9]{64})$`)
	stackUUIDRe = regexp.MustCompile(`^[a-fA-F0-9]{8}(?:-[a-fA-F0-9]{4}){3}-[a-fA-F0-9]{12}$`)
)

// stackPollSeconds bounds waiting for a merge-async operation.
var stackPollSeconds = 300.0

// Patchable for tests (time.sleep, time.time, time.monotonic and gh).
var (
	stackGh        = Gh
	stackSleep     = func(seconds float64) { time.Sleep(time.Duration(seconds * float64(time.Second))) }
	stackTime      = UnixNow
	stackMonotonic = func() float64 { return float64(time.Now().UnixNano()) / 1e9 }
)

// StackError is raised for any stack landing problem.
func StackError(msg string) *PyErr { return &PyErr{Type: "StackError", Msg: msg} }

// stackAPI calls the REST API with --include and returns status, headers
// (lower-cased) and the decoded body.
func stackAPI(path string, timeout float64, args ...string) (int, map[string]string, any) {
	var result *Proc
	var status int
	headers := map[string]string{}
	var body any
	err := Try(func() {
		endpoint := "repos/" + P.Repo
		if path != "" {
			endpoint += "/" + path
		}
		argv := append([]string{"api", "--hostname", "github.com", "--include",
			"-H", "Accept: application/vnd.github+json",
			"-H", "X-GitHub-Api-Version: 2026-03-10"}, args...)
		argv = append(argv, endpoint)
		result = stackGh(RunOpts{Capture: true, Timeout: timeout}, argv...)
		head, rest, ok := strings.Cut(strings.ReplaceAll(result.Stdout, "\r\n", "\n"), "\n\n")
		if !ok {
			panic(ValueError("not enough values to unpack (expected 2, got 1)"))
		}
		lines := splitLines(head)
		if len(lines) == 0 {
			panic(&PyErr{Type: "IndexError", Msg: "list index out of range"})
		}
		fields := strings.Fields(lines[0])
		if len(fields) < 2 {
			panic(&PyErr{Type: "IndexError", Msg: "list index out of range"})
		}
		n, convErr := strconv.Atoi(fields[1])
		if convErr != nil {
			panic(ValueError(fmt.Sprintf("invalid literal for int() with base 10: %s", pyStrRepr(fields[1]))))
		}
		status = n
		for _, line := range lines[1:] {
			if k, v, ok := strings.Cut(line, ":"); ok {
				headers[casefold(k)] = strings.TrimSpace(v)
			}
		}
		// An HTTP error still has a useful body (notably a pending operation on 409).
		if result.Code != 0 && status < 400 {
			panic(ValueError(strings.TrimSpace(result.Stderr)))
		}
		parsed, perr := JSONLoadsString(rest)
		if perr != nil {
			if status < 400 {
				panic(perr)
			}
			msg := strings.TrimSpace(result.Stderr)
			if msg == "" {
				msg = fmt.Sprintf("HTTP %d", status)
			}
			parsed = NewMap("message", msg)
		}
		body = parsed
	}, "OSError", "ValueError", "IndexError", "SubprocessError")
	if err != nil {
		diagnostic := err.Msg
		if result != nil {
			diagnostic = strings.TrimSpace(result.Stderr)
		}
		if diagnostic == "" {
			diagnostic = "invalid HTTP response"
		}
		panic(&PyErr{Type: "StackError", Msg: path + ": " + diagnostic, Cause: err})
	}
	return status, headers, body
}

func stackMessage(body any) string {
	m, ok := body.(*Map)
	if !ok {
		return "unexpected response"
	}
	if details, ok := m.Get("details").(*Map); ok {
		if msg := details.Get("message"); Truthy(msg) {
			return PyStr(msg)
		}
	}
	if msg := m.Get("message"); Truthy(msg) {
		return PyStr(msg)
	}
	return "unexpected response"
}

// stackRead GETs a stacks endpoint and requires HTTP 200.
func stackRead(path string) any {
	status, _, body := stackAPI(path, 30)
	if status != 200 {
		panic(StackError(fmt.Sprintf("%s: HTTP %d: %s", path, status, stackMessage(body))))
	}
	return body
}

// stackNumber validates a positive int.
func stackNumber(value any) int {
	n, ok := value.(int)
	if !ok || n < 1 {
		panic(StackError("invalid PR or stack number"))
	}
	return n
}

func stackMembershipRow(pr int) *Map {
	data := stackRead(fmt.Sprintf("stacks?pull_request=%d", stackNumber(pr)))
	if list, ok := data.([]any); ok {
		if len(list) == 0 {
			return nil
		}
		if len(list) == 1 {
			if row, ok := list[0].(*Map); ok {
				stackNumber(row.Get("number"))
				return row
			}
		}
	}
	panic(StackError(fmt.Sprintf("PR #%d: invalid stack membership response", pr)))
}

// stackMembership returns the stack number, or nil only after a successful,
// empty probe.
func stackMembership(pr int) *int {
	row := stackMembershipRow(pr)
	if row == nil {
		return nil
	}
	n := row.Int("number")
	return &n
}

// Stack is a native stack seen from one member.
type Stack struct {
	Number   int
	Base     string
	Members  []*Map
	Position int
}

// Prefix is members[:position].
func (s *Stack) Prefix() []*Map { return s.Members[:s.Position] }

// Upper is the numbers above the member.
func (s *Stack) Upper() []int {
	var out []int
	for _, row := range s.Members[s.Position:] {
		out = append(out, row.Int("number"))
	}
	return out
}

func stackParse(data any, stack, pr int) *Stack {
	var st *Stack
	err := Try(func() {
		d := data.(*Map)
		baseV, ok := d.Get("base").(*Map).Lookup("ref")
		if !ok {
			panic(KeyError("ref"))
		}
		rowsV, ok := d.Lookup("pull_requests")
		if !ok {
			panic(KeyError("pull_requests"))
		}
		rows := rowsV.([]any)
		ids := []int{}
		seen := map[int]bool{}
		members := []*Map{}
		for _, r := range rows {
			row := r.(*Map)
			if !row.Has("number") {
				panic(KeyError("number"))
			}
			id := stackNumber(row.Get("number"))
			ids = append(ids, id)
			seen[id] = true
			members = append(members, row)
		}
		base, isStr := baseV.(string)
		if !PyEqual(d.Get("number"), stack) || !isStr || len(seen) != len(ids) {
			panic(ValueError(""))
		}
		pos := -1
		for i, id := range ids {
			if id == pr {
				pos = i
				break
			}
		}
		if pos < 0 {
			panic(ValueError(""))
		}
		st = &Stack{Number: stack, Base: base, Members: members, Position: pos + 1}
	}, "KeyError", "TypeError", "ValueError", "AttributeError", "StackError")
	if err != nil {
		if err.Type == "StackError" && err.Msg == "invalid PR or stack number" {
			panic(&PyErr{Type: "StackError", Msg: fmt.Sprintf("invalid stack #%d detail for PR #%d", stack, pr), Cause: err})
		}
		panic(&PyErr{Type: "StackError", Msg: fmt.Sprintf("invalid stack #%d detail for PR #%d", stack, pr), Cause: err})
	}
	return st
}

// stackDetail reads a stack seen from pr.
func stackDetail(stack, pr int) *Stack {
	return stackParse(stackRead(fmt.Sprintf("stacks/%d", stackNumber(stack))), stack, pr)
}

// stackLookup returns pr's stack, or nil when it is not in one.
func stackLookup(pr int) *Stack {
	n := stackMembership(pr)
	if n == nil {
		return nil
	}
	return stackDetail(*n, pr)
}

// stackPrefixProblem: a train entry authorizes this PR only. Do not infer
// consent for downstack PRs.
func stackPrefixProblem(stack *Stack) string {
	var lower []string
	prefix := stack.Prefix()
	for _, row := range prefix[:len(prefix)-1] {
		if !Truthy(row.Get("merged_at")) {
			lower = append(lower, fmt.Sprintf("#%d", row.Int("number")))
		}
	}
	if len(lower) > 0 {
		return "land the lower stack members first: " + strings.Join(lower, ", ")
	}
	return ""
}

func stackRetryAfter(headers map[string]string) float64 {
	value := headers["retry-after"]
	isDigits := value != ""
	for _, c := range value {
		if c < '0' || c > '9' {
			isDigits = false
		}
	}
	if isDigits && len(value) < 20 {
		f, _ := strconv.ParseFloat(value, 64)
		return f
	}
	if t, err := http.ParseTime(value); err == nil {
		return math.Max(0, float64(t.UnixNano())/1e9-stackTime())
	}
	return 0
}

// stackMerge submits (or follows) a merge-async operation for the exact head.
func stackMerge(pr int, head string, stack *Stack, action string, method *string, preflight func()) (string, string) {
	if !stackSHARe.MatchString(head) {
		panic(StackError("invalid head SHA for stack merge"))
	}
	endpoint := fmt.Sprintf("pulls/%d/merge-async", stackNumber(pr))
	journal := filepath.Join(P.Data, "logs")
	MkdirMode(journal, 0o700, false, true)
	path := filepath.Join(journal, fmt.Sprintf("stack-merge-%d-%s.json", pr, head))
	var methodV any
	if method != nil {
		methodV = *method
	}
	prefix := []any{}
	for _, row := range stack.Prefix() {
		prefix = append(prefix, row.Int("number"))
	}
	upper := []any{}
	for _, n := range stack.Upper() {
		upper = append(upper, n)
	}
	expected := NewMap("pr", pr, "stack", stack.Number, "head", head, "action", action, "method", methodV, "prefix", prefix)
	record := func(state, text string, uuid any, notBefore any) {
		rec := expected.Copy()
		rec.UpdateKV("status", state, "message", text, "uuid", uuid, "upper", upper, "not_before", notBefore)
		Save(path, rec)
	}
	operation := func(body any, conflict bool) string {
		bm, _ := body.(*Map)
		fields, ok := bm.Get("details").(*Map)
		if !ok {
			fields = NewMap()
			if conflict && bm != nil {
				fields = bm
			}
		}
		uuid, isStr := fields.Get("uuid").(string)
		if !isStr || !stackUUIDRe.MatchString(uuid) ||
			fields.Get("merge_action") != action ||
			fields.Get("expected_head_sha") != head ||
			fields.GetOr("bypass_rules", false) != false ||
			(method != nil && fields.Get("merge_method") != *method) {
			identity := ""
			if isStr && stackUUIDRe.MatchString(uuid) {
				identity = " " + uuid
			}
			panic(StackError(fmt.Sprintf("pending operation%s does not match the authorized merge: %s", identity, stackMessage(body))))
		}
		return uuid
	}

	release := Locked(fmt.Sprintf("stack-merge-%d.lock", pr), true, P.Data)
	defer release()
	delay := 1.0
	uuid := ""
	var state string
	var outPath string
	err := Try(func() {
		var notBefore float64
		if Exists(path) {
			v, perr := JSONLoadsString(ReadText(path))
			if perr != nil {
				panic(perr)
			}
			previous, _ := v.(*Map)
			for _, k := range expected.Keys() {
				if !PyEqual(previous.Get(k), expected.Get(k)) {
					panic(StackError("existing operation record does not match this landing"))
				}
			}
			state = previous.Str("status")
			uuid, _ = previous.Get("uuid").(string)
			if state == "enqueued" || state == "merged" {
				outPath = path
				return
			}
			if state != "pending" || uuid == "" || !stackUUIDRe.MatchString(uuid) {
				panic(StackError(fmt.Sprintf("previous operation %s: %s", PyStr(previous.Get("status")), PyStr(previous.Get("message")))))
			}
			// Poll the recorded operation; never repeat an indeterminate PUT.
			notBefore, _ = AsFloat(previous.GetOr("not_before", 0))
		} else {
			preflight()
			record("submitting", "awaiting the merge-async response", nil, 0)
			fields := []string{"-f", "sha=" + head, "-f", "merge_action=" + action}
			if method != nil {
				fields = append(fields, "-f", "merge_method="+*method)
			}
			code, headers, body := stackAPI(endpoint, 30, append([]string{"--method", "PUT"}, fields...)...)
			var st any
			if bm, ok := body.(*Map); ok {
				st = bm.Get("status")
			}
			if code == 200 && (st == "enqueued" || st == "merged") {
				record(st.(string), stackMessage(body), nil, 0)
				state, outPath = st.(string), path
				return
			}
			if !((code == 202 && st == "pending") || (code == 409 && st == "pending") || (code == 409 && st == nil)) {
				record("failed", fmt.Sprintf("HTTP %d: %s", code, stackMessage(body)), nil, 0)
				panic(StackError(fmt.Sprintf("HTTP %d: %s", code, stackMessage(body))))
			}
			if e := Try(func() { uuid = operation(body, code == 409) }, "StackError"); e != nil {
				record("unverified", e.Msg, nil, 0)
				panic(e)
			}
			notBefore = stackTime() + stackRetryAfter(headers)
			record("pending", stackMessage(body), uuid, notBefore)
		}
		deadline := stackMonotonic() + stackPollSeconds
		for {
			wait := math.Max(delay, notBefore-stackTime())
			remaining := deadline - stackMonotonic()
			if wait >= remaining {
				panic(StackError("timed out waiting for merge-async"))
			}
			stackSleep(wait)
			remaining = deadline - stackMonotonic()
			if remaining <= 0 {
				panic(StackError("timed out waiting for merge-async"))
			}
			code, headers, body := stackAPI(endpoint+"/"+uuid, math.Min(30, remaining))
			delay = math.Min(delay*2, 15)
			notBefore = stackTime() + stackRetryAfter(headers)
			_, hasRetry := headers["retry-after"]
			if code == 429 || code == 502 || code == 503 || code == 504 || (code == 403 && hasRetry) {
				record("pending", stackMessage(body), uuid, notBefore)
				continue
			}
			bm, isMap := body.(*Map)
			if code != 200 || !isMap {
				panic(StackError(fmt.Sprintf("HTTP %d: %s", code, stackMessage(body))))
			}
			st := bm.Get("status")
			if st == "pending" && operation(body, false) == uuid {
				record("pending", stackMessage(body), uuid, notBefore)
				continue
			}
			if st != "enqueued" && st != "merged" && st != "failed" {
				panic(StackError("unexpected operation result: " + stackMessage(body)))
			}
			record(st.(string), stackMessage(body), uuid, 0)
			if st == "failed" {
				panic(StackError(stackMessage(body)))
			}
			state, outPath = st.(string), path
			return
		}
	}, "StackError")
	if err != nil {
		identity := ""
		if uuid != "" {
			identity = " operation " + uuid + ";"
		}
		panic(&PyErr{Type: "StackError", Msg: fmt.Sprintf("%s;%s record: %s", err.Msg, identity, path), Cause: err})
	}
	return state, outPath
}
