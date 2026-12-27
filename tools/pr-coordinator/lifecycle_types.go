package prcoord

// Data of the lifecycle collector: GitHub records, the API cache
// (lifecycle-cache.json), coordinator history (lifecycle-coord-history.json)
// and the snapshot (lifecycle.json).

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

// ---- GitHub records ----

type ghLogin struct {
	Login string `json:"login"`
}

// login is the login of an optional actor ("" when absent).
func (l *ghLogin) login() string {
	if l == nil {
		return ""
	}
	return l.Login
}

type ghCommit struct {
	OID           string `json:"oid"`
	CommittedDate string `json:"committedDate,omitempty"`
	PushedDate    string `json:"pushedDate,omitempty"`
}

// oid is the OID of an optional commit ("" when absent).
func (c *ghCommit) oid() string {
	if c == nil {
		return ""
	}
	return c.OID
}

// ghEvent is a PR timeline item (the fields lifecycleFields asks for).
type ghEvent struct {
	Typename          string    `json:"__typename"`
	CreatedAt         string    `json:"createdAt,omitempty"`
	Commit            *ghCommit `json:"commit,omitempty"`
	BeforeCommit      *ghCommit `json:"beforeCommit,omitempty"`
	AfterCommit       *ghCommit `json:"afterCommit,omitempty"`
	RequestedReviewer *ghLogin  `json:"requestedReviewer,omitempty"`
	URL               string    `json:"url,omitempty"`
	SubmittedAt       string    `json:"submittedAt,omitempty"`
	State             string    `json:"state,omitempty"`
	Author            *ghLogin  `json:"author,omitempty"`
	Reason            string    `json:"reason,omitempty"`
}

// ghPR is a pull request with its whole timeline (cache key pr:N).
type ghPR struct {
	CreatedAt   string    `json:"createdAt"`
	MergedAt    string    `json:"mergedAt,omitempty"`
	ClosedAt    string    `json:"closedAt,omitempty"`
	State       string    `json:"state"`
	IsDraft     *bool     `json:"isDraft,omitempty"`
	HeadRefName string    `json:"headRefName"`
	HeadRefOid  string    `json:"headRefOid"`
	Title       string    `json:"title"`
	Author      *ghLogin  `json:"author,omitempty"`
	Events      []ghEvent `json:"events"`
}

func (p *ghPR) draft() bool { return p.IsDraft != nil && *p.IsDraft }

// ghRun is a workflow run (lifecycleRun's fields).
type ghRun struct {
	ID           int    `json:"id"`
	Name         string `json:"name"`
	HeadBranch   string `json:"head_branch"`
	HeadSHA      string `json:"head_sha"`
	CreatedAt    string `json:"created_at"`
	RunStartedAt string `json:"run_started_at"`
	UpdatedAt    string `json:"updated_at"`
	Status       string `json:"status"`
	Conclusion   string `json:"conclusion"`
	HTMLURL      string `json:"html_url"`
	RunAttempt   int    `json:"run_attempt"`
}

// ghJob is a workflow job (lifecycleJob's fields).
type ghJob struct {
	ID          int      `json:"id"`
	Name        string   `json:"name"`
	CreatedAt   string   `json:"created_at"`
	StartedAt   string   `json:"started_at"`
	CompletedAt string   `json:"completed_at"`
	Labels      []string `json:"labels"`
	Conclusion  string   `json:"conclusion"`
	HTMLURL     string   `json:"html_url"`
	RunAttempt  int      `json:"run_attempt"`
	Status      string   `json:"status"`
}

// ghCheck is a check run (lifecycleCheck's fields).
type ghCheck struct {
	ID          int    `json:"id"`
	Name        string `json:"name"`
	StartedAt   string `json:"started_at"`
	CompletedAt string `json:"completed_at"`
	DetailsURL  string `json:"details_url"`
	Conclusion  string `json:"conclusion"`
	Status      string `json:"status"`
}

// job is the check as a job without queue time or attempt.
func (c ghCheck) job() ghJob {
	return ghJob{ID: c.ID, Name: c.Name, StartedAt: c.StartedAt, CompletedAt: c.CompletedAt,
		Conclusion: c.Conclusion, HTMLURL: c.DetailsURL, Status: c.Status}
}

// ghStatus is a commit status (lifecycleStatus's fields).
type ghStatus struct {
	Context     string `json:"context"`
	State       string `json:"state"`
	CreatedAt   string `json:"created_at"`
	TargetURL   string `json:"target_url"`
	Description string `json:"description"`
}

// ---- timestamps ----

// lcInstant parses a GitHub or coordinator timestamp to epoch seconds
// (naive times are local).
func lcInstant(s string) (int, bool) {
	t, naive, ok := ParseISO(s)
	if !ok {
		return 0, false
	}
	if naive {
		t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.Local)
	}
	// Truncate toward zero (matching Python int(datetime.timestamp())).
	sec := t.Unix()
	if sec < 0 && t.Nanosecond() != 0 {
		sec++
	}
	return int(sec), true
}

// lcTime is the epoch seconds of an optional timestamp; nil when it is
// empty or not a timestamp.
func lcTime(s string) *int {
	if n, ok := lcInstant(s); ok {
		return &n
	}
	return nil
}

// timeSet reports a set time (the model, like the Python-era tool, takes
// 0 for unset).
func timeSet(t *int) bool { return t != nil && *t != 0 }

// timeOr is *t when set, else def.
func timeOr(t *int, def int) int {
	if timeSet(t) {
		return *t
	}
	return def
}

// ptr is a pointer to a copy of v.
func ptr[T any](v T) *T { return &v }

// ---- files ----

// lcRecord is a cached API value.
type lcRecord struct {
	At    int             `json:"at"`
	Seen  *int            `json:"seen,omitempty"`
	Value json.RawMessage `json:"value"`
}

// lcHistory is lifecycle-coord-history.json: coordinator records kept
// beyond state.json's limits.
type lcHistory struct {
	Log   []state.LogEntry `json:"log"`
	Certs []state.Cert     `json:"certs"`
}

// lcTrainRow is the part of a train.json row the lifecycle reads.
type lcTrainRow struct {
	PR    int    `json:"pr"`
	At    string `json:"at"`
	Stage string `json:"stage"`
	Note  string `json:"note"`
}

// lcSnapshot is lifecycle.json.
type lcSnapshot struct {
	Generated     int             `json:"generated"`
	PRs           []*lcSeries     `json:"prs"`
	Summary       lcSummary       `json:"summary"`
	ReviewRounds  []lcReviewRound `json:"review_rounds"`
	WeeklyReviews lcWeekly        `json:"weekly_reviews"`
	Warnings      []string        `json:"warnings"`
	ScopeHours    int             `json:"scope_hours"`
}

// lcSeries is one PR's lifecycle.
type lcSeries struct {
	Number      int         `json:"number"`
	Title       string      `json:"title"`
	URL         string      `json:"url"`
	State       string      `json:"state"` // open, draft or merged
	First       int         `json:"first"`
	FirstSource string      `json:"first_source"`
	Merged      *int        `json:"merged"`
	Segments    []lcSegment `json:"segments"`
	Jobs        []lcSegment `json:"jobs"`
	Waste       []lcWaste   `json:"waste"`
}

// lcSegment is a timed interval of a phase; End is nil while it lasts.
type lcSegment struct {
	Phase    string `json:"phase"`
	Start    int    `json:"start"`
	End      *int   `json:"end"`
	Label    string `json:"label"`
	Activity string `json:"activity"`
	Status   string `json:"status"`
	URL      string `json:"url"`
	Note     string `json:"note,omitempty"`
	Lane     string `json:"lane,omitempty"`
	Run      *int   `json:"run,omitempty"`
	Job      string `json:"job,omitempty"`
}

// lcWaste is repeated or discarded work.
type lcWaste struct {
	Kind  string `json:"kind"`
	Label string `json:"label"`
	At    int    `json:"at"`
	URL   string `json:"url"`
	Count int    `json:"count"`
	Note  string `json:"note,omitempty"`
}

// lcSummary is the merged PRs' time by phase and waste counts.
type lcSummary struct {
	Merged int            `json:"merged"`
	Phases []lcPhaseRow   `json:"phases"`
	Waste  map[string]int `json:"waste"`
}

type lcPhaseRow struct {
	Phase   string `json:"phase"`
	PRs     int    `json:"prs"`
	Median  int    `json:"median"`
	P90     int    `json:"p90"`
	Waiting int    `json:"waiting"`
	Running int    `json:"running"`
	Unknown int    `json:"unknown"`
}

// lcReviewRound is a PR's count of Copilot review rounds.
type lcReviewRound struct {
	PR     int  `json:"pr"`
	Merged *int `json:"merged"`
	Rounds int  `json:"rounds"`
}

// lcWeekly is the review rounds of PRs merged in the last week.
type lcWeekly struct {
	PRs        int  `json:"prs"`
	P90        *int `json:"p90"`
	FourOrMore int  `json:"four_or_more"`
}

// lifecycleLoad decodes DATA/name into v; it reports false (leaving v
// alone) when the file is missing or not valid JSON for v.
func lifecycleLoad(name string, v any) bool {
	data, err := os.ReadFile(filepath.Join(P.Data, name))
	if err != nil {
		return false
	}
	return json.Unmarshal(data, v) == nil
}

// lifecycleWrite writes compact JSON through NAME with its suffix replaced
// by .new.
func lifecycleWrite(name string, value any) error {
	raw, err := state.Marshal(value)
	if err != nil {
		return err
	}
	target := filepath.Join(P.Data, name)
	temp := strings.TrimSuffix(target, filepath.Ext(target)) + ".new"
	if err := os.WriteFile(temp, append(raw, '\n'), 0o666); err != nil {
		return err
	}
	return os.Rename(temp, target)
}

// isMissing reports a file that does not exist.
func isMissing(err error) bool { return errors.Is(err, fs.ErrNotExist) }
