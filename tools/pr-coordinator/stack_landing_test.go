package prcoord

// Replay GitHub's published native stack and merge-async response examples
// offline.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

// nativeStackPR is a stack member as GitHub's stacks API describes it.
type nativeStackPR struct {
	Number   int     `json:"number"`
	State    string  `json:"state"`
	Draft    bool    `json:"draft"`
	MergedAt *string `json:"merged_at"`
	Head     struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

// nativeStack is GitHub's description of a stack.
type nativeStack struct {
	Number int `json:"number"`
	Base   struct {
		Ref string `json:"ref"`
	} `json:"base"`
	Open         bool            `json:"open"`
	PullRequests []nativeStackPR `json:"pull_requests"`
}

// mergeAsync is a merge-async operation's status response.
type mergeAsync struct {
	Status  string `json:"status"`
	Details struct {
		Message         string `json:"message"`
		UUID            string `json:"uuid,omitempty"`
		MergeMethod     string `json:"merge_method,omitempty"`
		MergeAction     string `json:"merge_action,omitempty"`
		ExpectedHeadSHA string `json:"expected_head_sha,omitempty"`
		SHA             string `json:"sha,omitempty"`
	} `json:"details"`
}

// nativeStackExamples is fixtures/native-stack.json: a stack and GitHub's
// example responses.
type nativeStackExamples struct {
	Stack       nativeStack `json:"stack"`
	Pending     mergeAsync  `json:"pending"`
	Enqueued    mergeAsync  `json:"enqueued"`
	Merged      mergeAsync  `json:"merged"`
	Failed      mergeAsync  `json:"failed"`
	Unavailable struct {
		Message string `json:"message"`
	} `json:"unavailable"`
}

// final is the terminal response named status.
func (e *nativeStackExamples) final(t *testing.T, status string) mergeAsync {
	switch status {
	case "enqueued":
		return e.Enqueued
	case "merged":
		return e.Merged
	case "failed":
		return e.Failed
	}
	t.Fatalf("no %s response", status)
	return mergeAsync{}
}

// stackSubmission is one merge-async PUT: its route and form fields.
type stackSubmission struct {
	route  string
	fields map[string]string
}

type stackFixture struct {
	t               *testing.T
	project         *Project
	fx              nativeStackExamples
	pr, upper       *nativeStackPR
	head, uuid      string
	target          int
	final           string
	membershipCode  int
	putCode         int
	getCodes        []int
	retryAfter      string
	ready           bool
	queueConfigured bool
	repoSettings    map[string]bool // GET repos/OWNER/REPO; default allows squash only
	seconds         float64
	delays          []float64
	submissions     []stackSubmission
	polls           []string
	terminal        string
}

var (
	stackPullRe      = regexp.MustCompile(`pullRequest\(number:(\d+)\)`)
	stackAliasPullRe = regexp.MustCompile(`(p\d+):pullRequest\(number:(\d+)\)`)
)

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
	s := &stackFixture{t: t, project: project,
		fx: readJSONFile[nativeStackExamples](t, filepath.Join(toolDir(), "fixtures/native-stack.json"))}
	s.pr, s.upper = &s.fx.Stack.PullRequests[0], &s.fx.Stack.PullRequests[1]
	s.head = s.pr.Head.SHA
	s.uuid = s.fx.Pending.Details.UUID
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
	for _, pr := range []*nativeStackPR{s.pr, s.upper} {
		landingAdmit(t, pr.Number, s.review(pr))
	}
	return s
}

func (s *stackFixture) sleep(_ context.Context, d time.Duration) error {
	s.delays = append(s.delays, d.Seconds())
	s.seconds += d.Seconds()
	return nil
}

// review is the GraphQL review row of a stack member.
func (s *stackFixture) review(pr *nativeStackPR) PullRequest {
	st := strings.ToUpper(pr.State)
	if pr.MergedAt != nil || (pr.Number == s.target && s.terminal == "merged") {
		st = "MERGED"
	}
	var entry *QueueEntry
	if pr.Number == s.target && s.terminal == "enqueued" {
		entry = &QueueEntry{Position: 1}
	}
	return PullRequest{
		ID:                strconv.Itoa(pr.Number),
		State:             st,
		IsDraft:           pr.Draft,
		Author:            ghActor{Login: "octocat"},
		IsCrossRepository: false,
		BaseRefName:       pr.Base.Ref,
		HeadRefName:       pr.Head.Ref,
		HeadRefOid:        pr.Head.SHA,
		Mergeable:         "MERGEABLE",
		MergeStateStatus:  "CLEAN",
		MergeQueueEntry:   entry,
	}
}

func (s *stackFixture) gh(_ context.Context, _ time.Duration, args ...string) (*Proc, error) {
	t := s.t
	if len(args) > 1 && args[0] == "api" && args[1] == "graphql" {
		if strings.Contains(args[3], "mergeQueue(branch:") {
			queue := "null"
			if s.queueConfigured {
				queue = `{"id": "queue"}`
			}
			return &Proc{Args: args, Stdout: `{"data": {"repository": {"mergeQueue": ` + queue + `}}}`}, nil
		}
		if aliases := stackAliasPullRe.FindAllStringSubmatch(args[3], -1); len(aliases) > 0 {
			repo := map[string]*PullRequest{}
			for _, a := range aliases {
				n, _ := strconv.Atoi(a[2])
				var found *PullRequest
				for i := range s.fx.Stack.PullRequests {
					if pr := &s.fx.Stack.PullRequests[i]; pr.Number == n {
						r := s.review(pr)
						found = &r
						break
					}
				}
				repo[a[1]] = found
			}
			return &Proc{Args: args, Stdout: `{"data": {"repository": ` + mustJSON(t, repo) + `}}`}, nil
		}
		m := stackPullRe.FindStringSubmatch(args[3])
		if m == nil {
			t.Fatalf("unexpected query %s", args[3])
		}
		n, _ := strconv.Atoi(m[1])
		for i := range s.fx.Stack.PullRequests {
			if pr := &s.fx.Stack.PullRequests[i]; pr.Number == n {
				return &Proc{Args: args, Stdout: landingPullResponse(t, s.review(pr))}, nil
			}
		}
		return &Proc{Args: args, Stdout: `{"data": {"repository": null}}`}, nil
	}
	if len(args) > 1 && args[0] == "pr" && args[1] == "checks" {
		bucket, code := "pass", 0
		if !s.ready {
			bucket, code = "fail", 1
		}
		return &Proc{Args: args, Code: code, Stdout: `[{"name": "required", "bucket": "` + bucket + `"}]`}, nil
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
		code, body = s.membershipCode, []nativeStack{s.fx.Stack}
		if code != 200 {
			body = s.fx.Unavailable
		}
	case route == "/stacks/42":
		code, body = 200, s.fx.Stack
	case route == "":
		code, body = 200, map[string]bool{"allow_squash_merge": true}
		if s.repoSettings != nil {
			body = s.repoSettings
		}
	case route == fmt.Sprintf("/pulls/%d/merge-async", s.target):
		if args[index("--method")+1] != "PUT" {
			t.Fatalf("method in %v", args)
		}
		fields := map[string]string{}
		for i := 0; i+1 < len(args); i++ {
			if args[i] == "-f" {
				k, v, _ := strings.Cut(args[i+1], "=")
				fields[k] = v
			}
		}
		s.submissions = append(s.submissions, stackSubmission{route, fields})
		code, body = s.putCode, s.fx.Pending
		headers = "Retry-After: " + s.retryAfter + "\r\n"
	case route == fmt.Sprintf("/pulls/%d/merge-async/%s", s.target, s.uuid):
		s.polls = append(s.polls, route)
		code, s.getCodes = s.getCodes[0], s.getCodes[1:]
		switch {
		case code != 200:
			body = map[string]string{"message": "Service unavailable"}
		case len(s.getCodes) > 0:
			body = s.fx.Pending
		default:
			s.terminal = s.final
			body = s.fx.final(t, s.final)
		}
	default:
		t.Fatalf("unexpected GitHub call: %v", args)
	}
	failed, stderr := 0, ""
	if code >= 400 {
		failed, stderr = 1, fmt.Sprintf("gh: HTTP %d", code)
	}
	return &Proc{Args: args, Code: failed,
		Stdout: fmt.Sprintf("HTTP/2 %d status\r\n%s\r\n%s", code, headers, mustJSON(t, body)), Stderr: stderr}, nil
}

// record reads the one stack merge record.
func (s *stackFixture) record() stackMergeRecord {
	paths, _ := filepath.Glob(filepath.Join(s.project.Data, "logs", "stack-merge-*.json"))
	if len(paths) != 1 {
		s.t.Fatalf("records %v", paths)
	}
	return readJSONFile[stackMergeRecord](s.t, paths[0])
}

// recordUUID is the record's operation UUID ("" when it has none).
func recordUUID(r stackMergeRecord) string {
	if r.UUID == nil {
		return ""
	}
	return *r.UUID
}

func TestIssue35QueuesOnlyThroughTheRequestedBoundary(t *testing.T) {
	s := newStackFixture(t)
	if queued, err := trainEnqueueChecked(context.Background(), 101, s.head, nil); err != nil || !queued {
		t.Fatal("not queued")
	}
	// Contract: exact head, explicit queue action, no method or upper PR.
	want := stackSubmission{"/pulls/101/merge-async", map[string]string{"sha": s.head, "merge_action": "merge_queue"}}
	if !reflect.DeepEqual(s.submissions[0], want) {
		t.Fatalf("submission %+v", s.submissions[0])
	}
	if len(s.submissions) != 1 || !reflect.DeepEqual(s.delays, []float64{7, 2}) {
		t.Fatalf("submissions %d delays %v", len(s.submissions), s.delays)
	}
	record := s.record()
	if record.Status != "enqueued" || recordUUID(record) != s.uuid {
		t.Fatalf("record %s", mustJSON(t, record))
	}
	if !reflect.DeepEqual(record.Upper, []int{102}) {
		t.Fatalf("upper %v", record.Upper)
	}
}

func TestIssue35DoesNotInferAuthorizationForOpenLowerMembers(t *testing.T) {
	s := newStackFixture(t)
	s.target = 102
	s.upper.Draft = false
	_, err := trainEnqueueChecked(context.Background(), 102, s.upper.Head.SHA, nil)
	landingAssertErr(t, err, `lower stack members first: #101`)
	if len(s.submissions) != 0 {
		t.Fatal("submitted")
	}
}

func TestIssue35CanLandAnUpperMemberAfterTheLowerOneMerged(t *testing.T) {
	s := newStackFixture(t)
	s.target = 102
	s.pr.State, s.pr.MergedAt = "closed", ptr("2026-11-27T18:00:00Z")
	s.upper.Draft = false
	s.head = s.upper.Head.SHA
	s.fx.Pending.Details.ExpectedHeadSHA = s.head
	if queued, err := trainEnqueueChecked(context.Background(), 102, s.head, nil); err != nil || !queued {
		t.Fatal("not queued")
	}
	if prefix := s.record().Prefix; !reflect.DeepEqual(prefix, []int{101, 102}) {
		t.Fatalf("prefix %v", prefix)
	}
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
	details := &s.fx.Pending.Details
	for _, tc := range []struct {
		field string
		value *string
		bad   string
	}{
		{"uuid", &details.UUID, "../not-an-operation"},
		{"expected_head_sha", &details.ExpectedHeadSHA, strings.Repeat("a", 40)},
		{"merge_action", &details.MergeAction, "direct_merge"},
	} {
		saved := *tc.value
		*tc.value = tc.bad
		_, _, _, err := landingEnqueueResult(context.Background(), 101, s.head, false, nil)
		landingAssertErr(t, err, "does not match")
		if len(s.polls) != 0 {
			t.Fatalf("%s: polled", tc.field)
		}
		// Each response is an independent replay against an empty journal.
		paths, _ := filepath.Glob(filepath.Join(s.project.Data, "logs", "*.json"))
		for _, p := range paths {
			os.Remove(p)
		}
		*tc.value = saved
	}
	if queued, err := trainEnqueueChecked(context.Background(), 101, s.head, nil); err != nil || !queued {
		t.Fatal("not queued")
	}
	if recordUUID(s.record()) != s.uuid {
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
	if len(s.submissions) != 1 || len(s.polls) != 0 || s.record().Status != "pending" {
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
	if len(s.submissions) != 1 || s.record().Status != "failed" {
		t.Fatalf("submissions %d", len(s.submissions))
	}
}

func TestIssue35DirectMergeUsesOnlyAnAllowedMethod(t *testing.T) {
	s := newStackFixture(t)
	s.queueConfigured = false
	s.project.Cfg.Landing.StackMergeAction, s.project.Cfg.Landing.StackMergeMethod = "direct_merge", "squash"
	s.fx.Pending.Details.MergeAction, s.fx.Pending.Details.MergeMethod = "direct_merge", "squash"
	s.final = "merged"
	if queued, err := trainEnqueueChecked(context.Background(), 101, s.head, nil); err != nil || !queued {
		t.Fatal("not merged")
	}
	if s.submissions[0].fields["merge_method"] != "squash" || s.record().Status != "merged" {
		t.Fatal("method or status")
	}
}

func TestDirectMergeRecognisesGitHubsMergeCommitSetting(t *testing.T) {
	s := newStackFixture(t)
	s.queueConfigured = false
	s.repoSettings = map[string]bool{"allow_merge_commit": true, "allow_squash_merge": false, "allow_rebase_merge": false}
	s.project.Cfg.Landing.StackMergeAction, s.project.Cfg.Landing.StackMergeMethod = "direct_merge", "merge"
	s.fx.Pending.Details.MergeAction, s.fx.Pending.Details.MergeMethod = "direct_merge", "merge"
	s.final = "merged"
	if queued, err := trainEnqueueChecked(context.Background(), 101, s.head, nil); err != nil || !queued {
		t.Fatalf("not merged: %v", err)
	}
	if s.submissions[0].fields["merge_method"] != "merge" {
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

// jsonObjectKeys lists a JSON object's keys in their written order.
func jsonObjectKeys(t *testing.T, text string) []string {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(text))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		t.Fatalf("not an object: %s", text)
	}
	var keys []string
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, tok.(string))
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			t.Fatal(err)
		}
	}
	return keys
}

func TestIssue35DashboardShowsDraftStackPosition(t *testing.T) {
	s := newStackFixture(t)
	d := s.review(s.upper)
	body := fmt.Sprintf(`{"data": {"repository": {"p102": {
		"title": "Add user API", "isDraft": %t, "author": {"login": "octocat"},
		"mergeable": %q, "mergeStateStatus": %q, "headRefName": %q, "headRefOid": %q,
		"autoMergeRequest": null, "mergeQueueEntry": null,
		"labels": {"nodes": []}, "reviewThreads": {"nodes": []}, "reviews": {"nodes": []},
		"closingIssuesReferences": {"nodes": []},
		"commits": {"nodes": [{"commit": {"statusCheckRollup": null}}]}}}}}`,
		d.IsDraft, d.Mergeable, d.MergeStateStatus, d.HeadRefName, d.HeadRefOid)
	Patch(t, &triageGh, func(args ...string) (string, error) { return body, nil })
	rows, err := triageRows(context.Background(), []int{102})
	if err != nil {
		t.Fatal(err)
	}
	row := rows[0]
	if row.Stack == nil || row.Stack.Number != 42 || row.Stack.Size != 2 {
		t.Fatalf("%+v", row.Stack)
	}
	line := mustJSON(t, row)
	keys := strings.Join(jsonObjectKeys(t, line), ",")
	if keys != "n,author,title,draft,stack,merge,mergeable,head,branch,unresolved,copilot_on_head,copilot_reviews,local,failing,rollup,auto,queue,machine,labels,issues" {
		t.Fatal(keys)
	}
	if err := os.WriteFile(filepath.Join(s.project.Data, "triage.jsonl"), []byte(line+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st := state.State{PRs: []state.PR{{Number: 102, Stage: "todo", Title: "Add user API"}}}
	if err := os.WriteFile(filepath.Join(s.project.Data, "state.json"), []byte(mustJSON(t, st)), 0o644); err != nil {
		t.Fatal(err)
	}
	if page, err := dashboardMainPage(); err != nil || !strings.Contains(page, "stack #42 (2/2)") {
		t.Fatal("dashboard lacks the stack position")
	}
}
