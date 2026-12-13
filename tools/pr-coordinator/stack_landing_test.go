package main

// Replay GitHub's published native stack and merge-async response examples
// offline.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

type stackFixture struct {
	t               *testing.T
	project         *Project
	fx              *Map
	stack           *Map
	pr, upper       *Map
	head, uuid      string
	target          int
	final           string
	membershipCode  int
	putCode         int
	getCodes        []int
	retryAfter      string
	ready           bool
	queueConfigured bool
	repoSettings    *Map // GET repos/OWNER/REPO; default allows squash only
	seconds         float64
	delays          []float64
	submissions     [][2]any
	polls           []string
	terminal        string
}

var stackPullRe = regexp.MustCompile(`pullRequest\(number:(\d+)\)`)

func newStackFixture(t *testing.T) *stackFixture {
	root := t.TempDir()
	project, err := NewProject("default", ProjectOpts{DataDir: root})
	if err != nil {
		t.Fatal(err)
	}
	project.Prepare()
	project.Owner = "octocat"
	old := P
	P = project
	t.Cleanup(func() { P = old })
	fx, perr := JSONLoadsString(string(mustRead(t, filepath.Join(toolDir(), "fixtures/native-stack.json"))))
	if perr != nil {
		t.Fatal(perr)
	}
	s := &stackFixture{t: t, project: project, fx: fx.(*Map)}
	s.stack = s.fx.Map("stack")
	prs := s.stack.List("pull_requests")
	s.pr, s.upper = prs[0].(*Map), prs[1].(*Map)
	s.head = IdxStr(s.pr, "head", "sha")
	s.uuid = IdxStr(s.fx, "pending", "details", "uuid")
	s.target, s.final = 101, "enqueued"
	s.membershipCode, s.putCode = 200, 202
	s.getCodes = []int{200, 200}
	s.retryAfter = "7"
	s.ready, s.queueConfigured = true, true
	Patch(t, &landingGh, s.gh)
	Patch(t, &stackGh, s.gh)
	Patch(t, &trainSh, func(context.Context, []string, string, time.Duration) (int, string, error) { return 0, "", nil })
	Patch(t, &stackSleep, s.sleep)
	Patch(t, &trainSleep, s.sleep)
	Patch(t, &stackTime, func() float64 { return 1_795_804_200 + s.seconds })
	Patch(t, &stackMonotonic, func() float64 { return s.seconds })
	return s
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	return []byte(ReadText(path))
}

func (s *stackFixture) sleep(_ context.Context, d time.Duration) error {
	s.delays = append(s.delays, d.Seconds())
	s.seconds += d.Seconds()
	return nil
}

func (s *stackFixture) review(pr *Map) *Map {
	n := pr.Int("number")
	state := strings.ToUpper(pr.Str("state"))
	if Truthy(pr.Get("merged_at")) || (n == s.target && s.terminal == "merged") {
		state = "MERGED"
	}
	var entry any
	if n == s.target && s.terminal == "enqueued" {
		entry = NewMap("position", 1)
	}
	return NewMap(
		"id", strconv.Itoa(n),
		"state", state,
		"isDraft", pr.Get("draft"),
		"author", NewMap("login", "octocat"),
		"isCrossRepository", false,
		"baseRefName", Idx(pr, "base", "ref"),
		"headRefName", Idx(pr, "head", "ref"),
		"headRefOid", Idx(pr, "head", "sha"),
		"mergeable", "MERGEABLE",
		"mergeStateStatus", "CLEAN",
		"reviewDecision", nil,
		"autoMergeRequest", nil,
		"mergeQueueEntry", entry,
		"labels", NewMap("nodes", []any{}, "pageInfo", NewMap("hasNextPage", false)),
		"reviewThreads", NewMap("nodes", []any{}, "pageInfo", NewMap("hasNextPage", false)),
	)
}

func (s *stackFixture) gh(_ context.Context, _ time.Duration, args ...string) (*Proc, error) {
	t := s.t
	if len(args) > 1 && args[0] == "api" && args[1] == "graphql" {
		var row *Map
		if strings.Contains(args[3], "mergeQueue(branch:") {
			var q any
			if s.queueConfigured {
				q = NewMap("id", "queue")
			}
			row = NewMap("mergeQueue", q)
		} else {
			m := stackPullRe.FindStringSubmatch(args[3])
			if m == nil {
				t.Fatalf("unexpected query %s", args[3])
			}
			n, _ := strconv.Atoi(m[1])
			for _, pr := range s.stack.List("pull_requests") {
				if pr.(*Map).Int("number") == n {
					row = NewMap("pullRequest", s.review(pr.(*Map)))
				}
			}
		}
		return &Proc{Args: args, Stdout: JSONCompact(NewMap("data", NewMap("repository", row)))}, nil
	}
	if len(args) > 1 && args[0] == "pr" && args[1] == "checks" {
		bucket, code := "pass", 0
		if !s.ready {
			bucket, code = "fail", 1
		}
		return &Proc{Args: args, Code: code, Stdout: JSONCompact([]any{NewMap("name", "required", "bucket", bucket)})}, nil
	}
	index := func(flag string) int {
		for i, a := range args {
			if a == flag {
				return i
			}
		}
		t.Fatalf("%s missing from %v", flag, args)
		return -1
	}
	index("--include")
	if args[index("--hostname")+1] != "github.com" {
		t.Fatalf("hostname in %v", args)
	}
	route := strings.TrimPrefix(args[len(args)-1], "repos/example/project")
	headers := ""
	var code int
	var body any
	switch {
	case strings.HasPrefix(route, "/stacks?pull_request="):
		code, body = s.membershipCode, []any{s.stack}
		if code != 200 {
			body = s.fx.Get("unavailable")
		}
	case route == "/stacks/42":
		code, body = 200, s.stack
	case route == "":
		code, body = 200, NewMap("allow_squash_merge", true)
		if s.repoSettings != nil {
			body = s.repoSettings
		}
	case route == fmt.Sprintf("/pulls/%d/merge-async", s.target):
		if args[index("--method")+1] != "PUT" {
			t.Fatalf("method in %v", args)
		}
		fields := NewMap()
		for i := 0; i+1 < len(args); i++ {
			if args[i] == "-f" {
				k, v, _ := strings.Cut(args[i+1], "=")
				fields.Set(k, v)
			}
		}
		s.submissions = append(s.submissions, [2]any{route, fields})
		code, body = s.putCode, s.fx.Get("pending")
		headers = "Retry-After: " + s.retryAfter + "\r\n"
	case route == fmt.Sprintf("/pulls/%d/merge-async/%s", s.target, s.uuid):
		s.polls = append(s.polls, route)
		code, s.getCodes = s.getCodes[0], s.getCodes[1:]
		switch {
		case code != 200:
			body = NewMap("message", "Service unavailable")
		case len(s.getCodes) > 0:
			body = s.fx.Get("pending")
		default:
			s.terminal = s.final
			body = s.fx.Get(s.final)
		}
	default:
		t.Fatalf("unexpected GitHub call: %v", args)
	}
	failed, stderr := 0, ""
	if code >= 400 {
		failed, stderr = 1, fmt.Sprintf("gh: HTTP %d", code)
	}
	return &Proc{Args: args, Code: failed,
		Stdout: fmt.Sprintf("HTTP/2 %d status\r\n%s\r\n%s", code, headers, JSONCompact(body)), Stderr: stderr}, nil
}

func (s *stackFixture) record() *Map {
	paths, _ := filepath.Glob(filepath.Join(s.project.Data, "logs", "stack-merge-*.json"))
	if len(paths) != 1 {
		s.t.Fatalf("records %v", paths)
	}
	return LoadMap(paths[0])
}

func TestIssue35QueuesOnlyThroughTheRequestedBoundary(t *testing.T) {
	s := newStackFixture(t)
	if queued, err := trainEnqueueChecked(context.Background(), 101, s.head, nil); err != nil || !queued {
		t.Fatal("not queued")
	}
	// Contract: exact head, explicit queue action, no method or upper PR.
	AssertEqualJSON(t, []any{[]any{s.submissions[0][0], s.submissions[0][1]}},
		[]any{[]any{"/pulls/101/merge-async", NewMap("sha", s.head, "merge_action", "merge_queue")}})
	if len(s.submissions) != 1 || !reflect.DeepEqual(s.delays, []float64{7, 2}) {
		t.Fatalf("submissions %d delays %v", len(s.submissions), s.delays)
	}
	record := s.record()
	if record.Get("status") != "enqueued" || record.Get("uuid") != s.uuid {
		t.Fatalf("record %s", JSONCompact(record))
	}
	AssertEqualJSON(t, record.Get("upper"), []any{102})
}

func TestIssue35DoesNotInferAuthorizationForOpenLowerMembers(t *testing.T) {
	s := newStackFixture(t)
	s.target = 102
	s.upper.Set("draft", false)
	_, err := trainEnqueueChecked(context.Background(), 102, IdxStr(s.upper, "head", "sha"), nil)
	landingAssertErr(t, err, `lower stack members first: #101`)
	if len(s.submissions) != 0 {
		t.Fatal("submitted")
	}
}

func TestIssue35CanLandAnUpperMemberAfterTheLowerOneMerged(t *testing.T) {
	s := newStackFixture(t)
	s.target = 102
	s.pr.UpdateKV("state", "closed", "merged_at", "2026-11-27T18:00:00Z")
	s.upper.Set("draft", false)
	s.head = IdxStr(s.upper, "head", "sha")
	IdxMap(s.fx, "pending", "details").Set("expected_head_sha", s.head)
	if queued, err := trainEnqueueChecked(context.Background(), 102, s.head, nil); err != nil || !queued {
		t.Fatal("not queued")
	}
	AssertEqualJSON(t, s.record().Get("prefix"), []any{101, 102})
}

func TestIssue35UnknownMembershipNeverEnablesAutoMerge(t *testing.T) {
	s := newStackFixture(t)
	s.membershipCode = 404
	_, err := trainEnqueueChecked(context.Background(), 101, s.head, nil)
	landingAssertErr(t, err, "HTTP 404")
	if len(s.submissions) != 0 || len(s.polls) != 0 {
		t.Fatal("submitted or polled")
	}
}

func TestIssue35ResumesMatchingConflictAndRejectsMismatches(t *testing.T) {
	s := newStackFixture(t)
	s.putCode = 409
	details := IdxMap(s.fx, "pending", "details")
	for _, tc := range [][2]string{
		{"uuid", "../not-an-operation"},
		{"expected_head_sha", strings.Repeat("a", 40)},
		{"merge_action", "direct_merge"},
	} {
		saved := details.Get(tc[0])
		details.Set(tc[0], tc[1])
		_, _, _, err := landingEnqueueResult(context.Background(), 101, s.head, false, nil)
		landingAssertErr(t, err, "does not match")
		if len(s.polls) != 0 {
			t.Fatalf("%s: polled", tc[0])
		}
		// Each response is an independent replay against an empty journal.
		paths, _ := filepath.Glob(filepath.Join(s.project.Data, "logs", "*.json"))
		for _, p := range paths {
			Unlink(p)
		}
		details.Set(tc[0], saved)
	}
	if queued, err := trainEnqueueChecked(context.Background(), 101, s.head, nil); err != nil || !queued {
		t.Fatal("not queued")
	}
	if s.record().Get("uuid") != s.uuid {
		t.Fatal("uuid")
	}
}

func TestIssue35TimesOutWithoutPollingEarlyOrResubmitting(t *testing.T) {
	s := newStackFixture(t)
	s.retryAfter = "301"
	for i := 0; i < 2; i++ {
		_, _, _, err := landingEnqueueResult(context.Background(), 101, s.head, false, nil)
		landingAssertErr(t, err, "timed out.*"+regexp.QuoteMeta(s.uuid))
	}
	if len(s.submissions) != 1 || len(s.polls) != 0 || s.record().Get("status") != "pending" {
		t.Fatalf("submissions %d polls %d", len(s.submissions), len(s.polls))
	}
}

func TestIssue35RecordsServerFailureWithoutResubmitting(t *testing.T) {
	s := newStackFixture(t)
	s.final = "failed"
	s.getCodes = []int{503, 200}
	for i := 0; i < 2; i++ {
		_, _, _, err := landingEnqueueResult(context.Background(), 101, s.head, false, nil)
		landingAssertErr(t, err, "Merge conflict.*"+regexp.QuoteMeta(s.uuid))
	}
	if len(s.submissions) != 1 || s.record().Get("status") != "failed" {
		t.Fatalf("submissions %d", len(s.submissions))
	}
}

func TestIssue35DirectMergeUsesOnlyAnAllowedMethod(t *testing.T) {
	s := newStackFixture(t)
	s.queueConfigured = false
	s.project.Cfg.Landing.StackMergeAction, s.project.Cfg.Landing.StackMergeMethod = "direct_merge", "squash"
	IdxMap(s.fx, "pending", "details").UpdateKV("merge_action", "direct_merge", "merge_method", "squash")
	s.final = "merged"
	if queued, err := trainEnqueueChecked(context.Background(), 101, s.head, nil); err != nil || !queued {
		t.Fatal("not merged")
	}
	if s.submissions[0][1].(*Map).Get("merge_method") != "squash" || s.record().Get("status") != "merged" {
		t.Fatal("method or status")
	}
}

func TestDirectMergeRecognisesGitHubsMergeCommitSetting(t *testing.T) {
	s := newStackFixture(t)
	s.queueConfigured = false
	s.repoSettings = NewMap("allow_merge_commit", true, "allow_squash_merge", false, "allow_rebase_merge", false)
	s.project.Cfg.Landing.StackMergeAction, s.project.Cfg.Landing.StackMergeMethod = "direct_merge", "merge"
	IdxMap(s.fx, "pending", "details").UpdateKV("merge_action", "direct_merge", "merge_method", "merge")
	s.final = "merged"
	if queued, err := trainEnqueueChecked(context.Background(), 101, s.head, nil); err != nil || !queued {
		t.Fatalf("not merged: %v", err)
	}
	if s.submissions[0][1].(*Map).Get("merge_method") != "merge" {
		t.Fatal(s.submissions)
	}
}

func TestIssue35RefusesAnActionThatDoesNotMatchTheUltimateBase(t *testing.T) {
	s := newStackFixture(t)
	s.queueConfigured = false
	_, err := trainEnqueueChecked(context.Background(), 101, s.head, nil)
	landingAssertErr(t, err, "does not match the queue")
	if len(s.submissions) != 0 {
		t.Fatal("submitted")
	}
}

func TestIssue35DashboardShowsDraftStackPosition(t *testing.T) {
	s := newStackFixture(t)
	d := s.review(s.upper)
	d.UpdateKV("title", "Add user API", "reviews", NewMap("nodes", []any{}),
		"closingIssuesReferences", NewMap("nodes", []any{}),
		"commits", NewMap("nodes", []any{NewMap("commit", NewMap("statusCheckRollup", nil))}))
	body := JSONCompact(NewMap("data", NewMap("repository", NewMap("pullRequest", d))))
	Patch(t, &triageGh, func(args ...string) (string, error) { return body, nil })
	row, err := triageInfo(102)
	if err != nil {
		t.Fatal(err)
	}
	if row.Stack == nil || row.Stack.Number != 42 || row.Stack.Size != 2 {
		t.Fatalf("%+v", row.Stack)
	}
	keys := strings.Join(Must(JSONCompact(row)).(*Map).Keys(), ",")
	if keys != "n,author,title,draft,stack,merge,mergeable,head,branch,unresolved,copilot_on_head,copilot_reviews,local,failing,rollup,auto,queue,machine,labels,issues" {
		t.Fatal(keys)
	}
	os.WriteFile(filepath.Join(s.project.Data, "triage.jsonl"), []byte(JSONCompact(row)+"\n"), 0o644)
	os.WriteFile(filepath.Join(s.project.Data, "state.json"),
		[]byte(JSONCompact(NewMap("prs", []any{NewMap("number", 102, "stage", "todo", "title", "Add user API")}))), 0o644)
	if page := dashboardPage(); !strings.Contains(page, "stack #42 (2/2)") {
		t.Fatal("dashboard lacks the stack position")
	}
}
