package prcoord

// Read native stack membership and track exact-head asynchronous landing.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

var (
	stackSHARe  = regexp.MustCompile(`^(?:[a-fA-F0-9]{40}|[a-fA-F0-9]{64})$`)
	stackUUIDRe = regexp.MustCompile(`^[a-fA-F0-9]{8}(?:-[a-fA-F0-9]{4}){3}-[a-fA-F0-9]{12}$`)
)

// stackPollSeconds bounds waiting for a merge-async operation.
var stackPollSeconds = 300.0

// Patchable for tests: gh, waiting, and the wall and monotonic clocks (in
// seconds).
var (
	stackGh        = ghCall
	stackSleep     = sleepContext
	stackTime      = UnixNow
	stackMonotonic = func() float64 { return float64(app.Clock.Now().UnixNano()) / 1e9 }
)

// StackError reports a native stack landing problem.
type StackError struct {
	msg string
	err error
}

func (e *StackError) Error() string { return e.msg }
func (e *StackError) Unwrap() error { return e.err }

func stackErrorf(format string, args ...any) error {
	return &StackError{msg: fmt.Sprintf(format, args...)}
}

// stackAPI calls the REST API with --include and returns the HTTP status,
// the headers (lower-cased) and the body.
func stackAPI(ctx context.Context, path string, timeout time.Duration, args ...string) (int, map[string]string, json.RawMessage, error) {
	endpoint := "repos/" + P.Repo
	if path != "" {
		endpoint += "/" + path
	}
	argv := append([]string{"api", "--hostname", "github.com", "--include",
		"-H", "Accept: application/vnd.github+json",
		"-H", "X-GitHub-Api-Version: 2026-03-10"}, args...)
	argv = append(argv, endpoint)
	result, err := stackGh(ctx, timeout, argv...)
	if err != nil {
		if ctx.Err() != nil {
			return 0, nil, nil, err
		}
		return 0, nil, nil, &StackError{msg: path + ": " + err.Error(), err: err}
	}
	status, headers, body, ok := stackResponse(result)
	if !ok {
		diagnostic := strings.TrimSpace(result.Stderr)
		if diagnostic == "" {
			diagnostic = "invalid HTTP response"
		}
		return 0, nil, nil, &StackError{msg: path + ": " + diagnostic, err: ghError(nil, diagnostic)}
	}
	return status, headers, body, nil
}

// stackResponse parses gh api --include output. An HTTP error still has a
// useful body (notably a pending operation on 409); one that is not JSON
// becomes {"message": ...}.
func stackResponse(result *Proc) (status int, headers map[string]string, body json.RawMessage, ok bool) {
	head, rest, found := strings.Cut(strings.ReplaceAll(result.Stdout, "\r\n", "\n"), "\n\n")
	if !found {
		return 0, nil, nil, false
	}
	lines := splitLines(head)
	if len(lines) == 0 {
		return 0, nil, nil, false
	}
	fields := strings.Fields(lines[0])
	if len(fields) < 2 {
		return 0, nil, nil, false
	}
	status, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0, nil, nil, false
	}
	headers = map[string]string{}
	for _, line := range lines[1:] {
		if k, v, ok := strings.Cut(line, ":"); ok {
			headers[casefold(k)] = strings.TrimSpace(v)
		}
	}
	if result.Code != 0 && status < 400 {
		return 0, nil, nil, false
	}
	if rest = strings.TrimSpace(rest); rest == "" || !json.Valid([]byte(rest)) {
		if status < 400 {
			return 0, nil, nil, false
		}
		msg := strings.TrimSpace(result.Stderr)
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", status)
		}
		raw, _ := json.Marshal(map[string]string{"message": msg})
		return status, headers, raw, true
	}
	return status, headers, json.RawMessage(rest), true
}

// stackObject decodes a JSON object (nil for anything else).
func stackObject(body json.RawMessage) map[string]any {
	var m map[string]any
	if json.Unmarshal(body, &m) != nil {
		return nil
	}
	return m
}

// stackMessage is a response's message, for errors and records.
func stackMessage(body json.RawMessage) string {
	m := stackObject(body)
	if m == nil {
		return "unexpected response"
	}
	text := func(v any) string { s, _ := v.(string); return s }
	if details, ok := m["details"].(map[string]any); ok && text(details["message"]) != "" {
		return text(details["message"])
	}
	if text(m["message"]) != "" {
		return text(m["message"])
	}
	return "unexpected response"
}

// stackRead GETs a stacks endpoint and requires HTTP 200.
func stackRead(ctx context.Context, path string) (json.RawMessage, error) {
	status, _, body, err := stackAPI(ctx, path, 30*time.Second)
	if err != nil {
		return nil, err
	}
	if status != 200 {
		msg := fmt.Sprintf("%s: HTTP %d: %s", path, status, stackMessage(body))
		return nil, &StackError{msg: msg, err: ghError(nil, msg)}
	}
	return body, nil
}

// errStackNumber rejects a PR or stack number below 1.
var errStackNumber = errors.New("invalid PR or stack number")

func stackNumberValid(n int) error {
	if n < 1 {
		return &StackError{msg: errStackNumber.Error(), err: errStackNumber}
	}
	return nil
}

// stackMembershipRow returns the stack pr is in (its number and GitHub's
// description), or 0 after a successful, empty probe.
func stackMembershipRow(ctx context.Context, pr int) (int, json.RawMessage, error) {
	if err := stackNumberValid(pr); err != nil {
		return 0, nil, err
	}
	data, err := stackRead(ctx, fmt.Sprintf("stacks?pull_request=%d", pr))
	if err != nil {
		return 0, nil, err
	}
	var rows []json.RawMessage
	if json.Unmarshal(data, &rows) == nil && rows != nil {
		if len(rows) == 0 {
			return 0, nil, nil
		}
		var row struct {
			Number int `json:"number"`
		}
		if len(rows) == 1 && bytes.HasPrefix(bytes.TrimSpace(rows[0]), []byte("{")) &&
			json.Unmarshal(rows[0], &row) == nil && row.Number >= 1 {
			return row.Number, rows[0], nil
		}
	}
	return 0, nil, stackErrorf("PR #%d: invalid stack membership response", pr)
}

// stackMembership returns the number of pr's stack, or 0 only after a
// successful, empty probe.
func stackMembership(ctx context.Context, pr int) (int, error) {
	n, _, err := stackMembershipRow(ctx, pr)
	return n, err
}

// Stack is a native stack seen from one member.
type Stack struct {
	Number  int
	Base    string
	Members []StackMember
	// Position is the member's 1-based place, bottom first.
	Position int
}

// StackMember is a stack's pull request as GitHub describes it.
type StackMember struct {
	Number   int    `json:"number"`
	State    string `json:"state"`
	Draft    *bool  `json:"draft"`
	MergedAt string `json:"merged_at"`
	Head     struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"head"`

	raw json.RawMessage // the description, compared whole
}

// Prefix is the members up to and including the member.
func (s *Stack) Prefix() []StackMember { return s.Members[:s.Position] }

// Upper is the numbers above the member.
func (s *Stack) Upper() []int { return memberNumbers(s.Members[s.Position:]) }

func memberNumbers(members []StackMember) []int {
	out := []int{}
	for _, m := range members {
		out = append(out, m.Number)
	}
	return out
}

// sameMembers reports whether GitHub describes the members identically.
func sameMembers(a, b []StackMember) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		var x, y any
		if json.Unmarshal(a[i].raw, &x) != nil || json.Unmarshal(b[i].raw, &y) != nil || !reflect.DeepEqual(x, y) {
			return false
		}
	}
	return true
}

// stackParse reads GitHub's description of stack as seen from pr.
func stackParse(data json.RawMessage, stack, pr int) (*Stack, error) {
	invalid := stackErrorf("invalid stack #%d detail for PR #%d", stack, pr)
	var d struct {
		Number json.RawMessage `json:"number"`
		Base   *struct {
			Ref *string `json:"ref"`
		} `json:"base"`
		PullRequests *[]json.RawMessage `json:"pull_requests"`
	}
	if json.Unmarshal(data, &d) != nil || d.Base == nil || d.Base.Ref == nil || d.PullRequests == nil {
		return nil, invalid
	}
	var number float64
	if json.Unmarshal(d.Number, &number) != nil || number != float64(stack) {
		return nil, invalid
	}
	seen := map[int]bool{}
	members := []StackMember{}
	pos := -1
	for _, raw := range *d.PullRequests {
		var m StackMember
		if !bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) || json.Unmarshal(raw, &m) != nil || m.Number < 1 || seen[m.Number] {
			return nil, invalid
		}
		m.raw = raw
		seen[m.Number] = true
		if m.Number == pr && pos < 0 {
			pos = len(members)
		}
		members = append(members, m)
	}
	if pos < 0 {
		return nil, invalid
	}
	return &Stack{Number: stack, Base: *d.Base.Ref, Members: members, Position: pos + 1}, nil
}

// stackDetail reads a stack seen from pr.
func stackDetail(ctx context.Context, stack, pr int) (*Stack, error) {
	if err := stackNumberValid(stack); err != nil {
		return nil, err
	}
	data, err := stackRead(ctx, fmt.Sprintf("stacks/%d", stack))
	if err != nil {
		return nil, err
	}
	return stackParse(data, stack, pr)
}

// stackLookup returns pr's stack, or nil when it is not in one.
func stackLookup(ctx context.Context, pr int) (*Stack, error) {
	n, err := stackMembership(ctx, pr)
	if err != nil || n == 0 {
		return nil, err
	}
	return stackDetail(ctx, n, pr)
}

// stackPrefixProblem: a train entry authorizes this PR only. Do not infer
// consent for downstack PRs.
func stackPrefixProblem(stack *Stack) string {
	var lower []string
	prefix := stack.Prefix()
	for _, row := range prefix[:len(prefix)-1] {
		if row.MergedAt == "" {
			lower = append(lower, fmt.Sprintf("#%d", row.Number))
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

// stackMergeRecord is DATA/logs/stack-merge-PR-HEAD.json, the journal of
// one exact-head merge-async operation. The first six fields identify the
// landing it authorizes.
type stackMergeRecord struct {
	PR        int     `json:"pr"`
	Stack     int     `json:"stack"`
	Head      string  `json:"head"`
	Action    string  `json:"action"`
	Method    *string `json:"method"`
	Prefix    []int   `json:"prefix"`
	Status    string  `json:"status"`
	Message   string  `json:"message"`
	UUID      *string `json:"uuid"`
	Upper     []int   `json:"upper"`
	NotBefore float64 `json:"not_before"`
}

// sameLanding reports whether r records the landing want authorizes.
func (r *stackMergeRecord) sameLanding(want *stackMergeRecord) bool {
	return r.PR == want.PR && r.Stack == want.Stack && r.Head == want.Head && r.Action == want.Action &&
		reflect.DeepEqual(r.Method, want.Method) && slices.Equal(r.Prefix, want.Prefix)
}

// stackOperation verifies that a pending operation is the authorized merge
// and returns its UUID.
func stackOperation(body json.RawMessage, conflict bool, action, head, method string) (string, error) {
	top := stackObject(body)
	fields, ok := top["details"].(map[string]any)
	if !ok {
		fields = map[string]any{}
		if conflict && top != nil {
			fields = top
		}
	}
	uuid, isStr := fields["uuid"].(string)
	bypass, hasBypass := fields["bypass_rules"]
	if !isStr || !stackUUIDRe.MatchString(uuid) ||
		fields["merge_action"] != action ||
		fields["expected_head_sha"] != head ||
		(hasBypass && bypass != false) ||
		(method != "" && fields["merge_method"] != method) {
		identity := ""
		if isStr && stackUUIDRe.MatchString(uuid) {
			identity = " " + uuid
		}
		return "", stackErrorf("pending operation%s does not match the authorized merge: %s", identity, stackMessage(body))
	}
	return uuid, nil
}

// stackMerge submits (or follows) a merge-async operation for the exact
// head and returns its final status (enqueued or merged) and the record's
// path. An indeterminate submission is never repeated: a later call polls
// the recorded operation.
func stackMerge(ctx context.Context, pr int, head string, stack *Stack, action, method string, preflight func() error) (string, string, error) {
	if !stackSHARe.MatchString(head) {
		return "", "", stackErrorf("invalid head SHA for stack merge")
	}
	if err := stackNumberValid(pr); err != nil {
		return "", "", err
	}
	endpoint := fmt.Sprintf("pulls/%d/merge-async", pr)
	journal := filepath.Join(P.Data, "logs")
	if err := os.Mkdir(journal, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", "", err
	}
	path := filepath.Join(journal, fmt.Sprintf("stack-merge-%d-%s.json", pr, head))
	expected := stackMergeRecord{PR: pr, Stack: stack.Number, Head: head, Action: action, Prefix: memberNumbers(stack.Prefix())}
	if method != "" {
		expected.Method = &method
	}
	record := func(status, text, uuid string, notBefore float64) error {
		rec := expected
		rec.Status, rec.Message, rec.Upper, rec.NotBefore = status, text, stack.Upper(), notBefore
		if uuid != "" {
			rec.UUID = &uuid
		}
		return state.WriteJSON(path, rec)
	}

	release, err := lockFile(filepath.Join(P.Data, "locks", fmt.Sprintf("stack-merge-%d.lock", pr)), true)
	if err != nil {
		return "", "", err
	}
	defer release()
	uuid := ""
	status, err := func() (string, error) {
		delay := 1.0
		var notBefore float64
		var previous stackMergeRecord
		switch err := state.ReadJSON(path, &previous); {
		case err == nil:
			if !previous.sameLanding(&expected) {
				return "", stackErrorf("existing operation record does not match this landing")
			}
			if previous.UUID != nil {
				uuid = *previous.UUID
			}
			if previous.Status == "enqueued" || previous.Status == "merged" {
				return previous.Status, nil
			}
			if previous.Status != "pending" || uuid == "" || !stackUUIDRe.MatchString(uuid) {
				return "", stackErrorf("previous operation %s: %s", previous.Status, previous.Message)
			}
			// Poll the recorded operation; never repeat an indeterminate PUT.
			notBefore = previous.NotBefore
		case errors.Is(err, fs.ErrNotExist):
			if err := preflight(); err != nil {
				return "", err
			}
			if err := record("submitting", "awaiting the merge-async response", "", 0); err != nil {
				return "", err
			}
			fields := []string{"-f", "sha=" + head, "-f", "merge_action=" + action}
			if method != "" {
				fields = append(fields, "-f", "merge_method="+method)
			}
			code, headers, body, err := stackAPI(ctx, endpoint, 30*time.Second, append([]string{"--method", "PUT"}, fields...)...)
			if err != nil {
				return "", err
			}
			st := stackObject(body)["status"]
			if code == 200 && (st == "enqueued" || st == "merged") {
				if err := record(st.(string), stackMessage(body), "", 0); err != nil {
					return "", err
				}
				return st.(string), nil
			}
			if !((code == 202 && st == "pending") || (code == 409 && st == "pending") || (code == 409 && st == nil)) {
				msg := fmt.Sprintf("HTTP %d: %s", code, stackMessage(body))
				if err := record("failed", msg, "", 0); err != nil {
					return "", err
				}
				return "", stackErrorf("%s", msg)
			}
			op, err := stackOperation(body, code == 409, action, head, method)
			if err != nil {
				if rerr := record("unverified", err.Error(), "", 0); rerr != nil {
					return "", rerr
				}
				return "", err
			}
			uuid = op
			notBefore = stackTime() + stackRetryAfter(headers)
			if err := record("pending", stackMessage(body), uuid, notBefore); err != nil {
				return "", err
			}
		default:
			return "", err
		}
		deadline := stackMonotonic() + stackPollSeconds
		for {
			wait := math.Max(delay, notBefore-stackTime())
			remaining := deadline - stackMonotonic()
			if wait >= remaining {
				return "", stackErrorf("timed out waiting for merge-async")
			}
			if err := stackSleep(ctx, seconds(wait)); err != nil {
				return "", err
			}
			remaining = deadline - stackMonotonic()
			if remaining <= 0 {
				return "", stackErrorf("timed out waiting for merge-async")
			}
			code, headers, body, err := stackAPI(ctx, endpoint+"/"+uuid, seconds(math.Min(30, remaining)))
			if err != nil {
				return "", err
			}
			delay = math.Min(delay*2, 15)
			notBefore = stackTime() + stackRetryAfter(headers)
			_, hasRetry := headers["retry-after"]
			if code == 429 || code == 502 || code == 503 || code == 504 || (code == 403 && hasRetry) {
				if err := record("pending", stackMessage(body), uuid, notBefore); err != nil {
					return "", err
				}
				continue
			}
			top := stackObject(body)
			if code != 200 || top == nil {
				return "", stackErrorf("HTTP %d: %s", code, stackMessage(body))
			}
			st := top["status"]
			if st == "pending" {
				op, err := stackOperation(body, false, action, head, method)
				if err != nil {
					return "", err
				}
				if op == uuid {
					if err := record("pending", stackMessage(body), uuid, notBefore); err != nil {
						return "", err
					}
					continue
				}
			}
			if st != "enqueued" && st != "merged" && st != "failed" {
				return "", stackErrorf("unexpected operation result: %s", stackMessage(body))
			}
			if err := record(st.(string), stackMessage(body), uuid, 0); err != nil {
				return "", err
			}
			if st == "failed" {
				return "", stackErrorf("%s", stackMessage(body))
			}
			return st.(string), nil
		}
	}()
	if se := (*StackError)(nil); errors.As(err, &se) {
		identity := ""
		if uuid != "" {
			identity = " operation " + uuid + ";"
		}
		return "", "", &StackError{msg: fmt.Sprintf("%v;%s record: %s", err, identity, path), err: err}
	}
	if err != nil {
		return "", "", err
	}
	return status, path, nil
}
