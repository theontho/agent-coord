package prcoord

// Wait for a batch of main failures, queue drops, questions, or idle hosts.
//
// event-collect (the producer) appends events to DATA/events_journal.json;
// `events --wait` (a consumer) prints the events after its cursor and
// advances the cursor once the output was written.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

const (
	eventsJournal             = "events_journal.json"
	eventsDefaultConsumer     = "supervisor"
	eventsProducerLock        = "event-collect.lock"
	eventsJournalLock         = "events-journal.lock"
	eventsMaxJournalEvents    = 1000
	eventsRetainJournalEvents = 500
	eventsMaxLegacySeen       = 2000
)

var eventsParkedLabels = map[string]bool{"check-later": true, "research-done": true, "hands-off": true}

// Journal is events_journal.json.
type Journal struct {
	Events    []Event             `json:"events"`
	Consumers map[string]Consumer `json:"consumers"`
	// LegacySeen holds the event IDs seen before the journal existed
	// (events_seen.json), which are never appended again.
	LegacySeen []string    `json:"legacy_seen"`
	Supervisor *Supervisor `json:"supervisor,omitempty"`
	// CollectionPending asks the next collector to import the legacy seen
	// IDs (a heartbeat created the journal).
	CollectionPending bool `json:"collection_pending,omitempty"`
}

// Event is a journal entry; ID is stable across collections.
type Event struct {
	ID      string `json:"id"`
	At      string `json:"at"`
	Message string `json:"message"`
}

// Consumer is a reader's position in the journal.
type Consumer struct {
	Cursor       int    `json:"cursor"`
	LastConsumed string `json:"last_consumed"`
}

// Supervisor records the supervisor's activity.
type Supervisor struct {
	LastHeartbeat   string `json:"last_heartbeat,omitempty"`
	MonitoringSince string `json:"monitoring_since,omitempty"`
}

// ActivitySince is the last heartbeat, or when monitoring started.
func (s *Supervisor) ActivitySince() string {
	if s == nil {
		return ""
	}
	if s.LastHeartbeat != "" {
		return s.LastHeartbeat
	}
	return s.MonitoringSince
}

// Seen returns the IDs of the journal's events and legacy seen IDs.
func (j *Journal) Seen() map[string]bool {
	seen := make(map[string]bool, len(j.LegacySeen)+len(j.Events))
	for _, id := range j.LegacySeen {
		seen[id] = true
	}
	for _, e := range j.Events {
		seen[e.ID] = true
	}
	return seen
}

func (j *Journal) supervisor() *Supervisor {
	if j.Supervisor == nil {
		j.Supervisor = &Supervisor{}
	}
	return j.Supervisor
}

// compact drops already-consumed events from the front of the journal when
// it grows past eventsMaxJournalEvents, preserving at least
// eventsRetainJournalEvents recent events, shifting every consumer cursor
// by the dropped count, and recording dropped IDs in LegacySeen so they
// are never re-emitted.
func (j *Journal) compact() bool {
	if len(j.Events) <= eventsMaxJournalEvents || len(j.Consumers) == 0 {
		return false
	}
	if _, ok := j.Consumers[eventsDefaultConsumer]; !ok {
		return false
	}
	minCursor := len(j.Events)
	for _, c := range j.Consumers {
		minCursor = min(minCursor, max(c.Cursor, 0))
	}
	drop := min(minCursor, len(j.Events)-eventsRetainJournalEvents)
	if drop <= 0 {
		return false
	}
	seenLegacy := make(map[string]bool, len(j.LegacySeen)+drop)
	for _, id := range j.LegacySeen {
		seenLegacy[id] = true
	}
	for _, e := range j.Events[:drop] {
		if !seenLegacy[e.ID] {
			j.LegacySeen = append(j.LegacySeen, e.ID)
			seenLegacy[e.ID] = true
		}
	}
	if len(j.LegacySeen) > eventsMaxLegacySeen {
		j.LegacySeen = append([]string(nil), j.LegacySeen[len(j.LegacySeen)-eventsMaxLegacySeen:]...)
	}
	j.Events = append([]Event(nil), j.Events[drop:]...)
	for name, c := range j.Consumers {
		c.Cursor = max(0, c.Cursor-drop)
		j.Consumers[name] = c
	}
	return true
}

// MarshalJSON writes empty lists and objects rather than null.
func (j Journal) MarshalJSON() ([]byte, error) {
	type plain Journal
	p := plain(j)
	if p.Events == nil {
		p.Events = []Event{}
	}
	if p.Consumers == nil {
		p.Consumers = map[string]Consumer{}
	}
	if p.LegacySeen == nil {
		p.LegacySeen = []string{}
	}
	return state.Marshal(p)
}

// eventItem is a candidate event: its stable ID and message.
type eventItem struct{ Key, Message string }

func eventsJournalPath() string { return filepath.Join(P.Data, eventsJournal) }

// eventsLock takes DATA/locks/NAME; without wait it fails with errLockHeld
// when another process holds it.
func eventsLock(name string, wait bool) (func(), error) {
	return lockFile(filepath.Join(P.Data, "locks", name), wait)
}

// readJournal reads the journal; a missing file is an empty journal (and
// exists is false).
func readJournal() (j *Journal, exists bool, err error) {
	j = &Journal{}
	if err := state.ReadJSON(eventsJournalPath(), j); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return j, false, nil
		}
		return nil, false, err
	}
	return j, true, nil
}

// updateJournal runs update on the journal under its lock and saves it
// when update reports a change.
func updateJournal(update func(j *Journal, exists bool) (bool, error)) error {
	release, err := eventsLock(eventsJournalLock, true)
	if err != nil {
		return err
	}
	defer release()
	j, exists, err := readJournal()
	if err != nil {
		return err
	}
	changed, err := update(j, exists)
	if err != nil || !changed {
		return err
	}
	return state.WriteJSON(eventsJournalPath(), j)
}

func eventsTimestamp() string {
	return IsoFormat(app.Clock.Now().UTC().Truncate(time.Second))
}

// eventsIgnoredChecks are the check-name prefixes never reported as main
// failures.
func eventsIgnoredChecks() []string {
	if prefixes := P.Cfg.Events.IgnoredCheckPrefixes; prefixes != nil {
		return prefixes
	}
	return []string{P.Cfg.Certification.StatusPrefix}
}

// eventsGhCapture runs gh and returns its stdout plus any stderr warning
// from a nonzero exit without touching app.Stderr (safe for parallel callers).
func eventsGhCapture(ctx context.Context, args ...string) (stdout, warn string, err error) {
	r, err := runCapture(ctx, GhArgv(args...), 90*time.Second)
	if err != nil {
		return "", "", err
	}
	if r.Code != 0 {
		return "", strings.TrimSpace(r.Stderr), nil
	}
	return r.Stdout, "", nil
}

// eventsGh runs gh and returns its output. A failed gh call is reported on
// standard error and yields ""; only a gh that cannot run is an error.
func eventsGh(ctx context.Context, args ...string) (string, error) {
	out, warn, err := eventsGhCapture(ctx, args...)
	if err != nil {
		return "", err
	}
	if warn != "" {
		fmt.Fprintf(app.Stderr, "events: %s\n", warn)
	}
	return out, nil
}

// eventsKnownChecks are the failing checks already assigned: the
// configured ones and DATA/events_known.json.
func eventsKnownChecks() map[string]bool {
	known := map[string]bool{}
	for _, k := range P.Cfg.Events.KnownChecks {
		known[k] = true
	}
	var listed []string
	if err := state.ReadJSON(filepath.Join(P.Data, "events_known.json"), &listed); err != nil && !errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintf(app.Stderr, "events: %v\n", err)
	}
	for _, k := range listed {
		known[k] = true
	}
	return known
}

func eventsMainFailures(ctx context.Context) ([]eventItem, []string, error) {
	var warns []string
	out, warn, err := eventsGhCapture(ctx, "api", fmt.Sprintf("repos/%s/commits/%s", P.Repo, P.Base), "--jq", ".sha")
	if warn != "" {
		warns = append(warns, warn)
	}
	sha := strings.TrimSpace(out)
	if err != nil || sha == "" {
		return nil, warns, err
	}
	runs, warn, err := eventsGhCapture(ctx, "api", fmt.Sprintf("repos/%s/commits/%s/check-runs?per_page=100", P.Repo, sha), "--paginate", "--jq",
		`.check_runs[] | select(.status=="completed" and (.conclusion=="failure" or .conclusion=="timed_out"))`+
			` | "\(.name)\t\(.html_url)"`)
	if warn != "" {
		warns = append(warns, warn)
	}
	if err != nil {
		return nil, warns, err
	}
	known := eventsKnownChecks()
	ignored := eventsIgnoredChecks()
	var events []eventItem
	for _, line := range splitLines(runs) {
		name, url, _ := strings.Cut(line, "\t")
		if known[name] || slices.ContainsFunc(ignored, func(prefix string) bool { return strings.HasPrefix(name, prefix) }) {
			continue
		}
		events = append(events, eventItem{
			fmt.Sprintf("main:%s:%s", sha, name),
			fmt.Sprintf("MAIN RED: '%s' failed on main %s — %s", name, runePrefix(sha, 9), url),
		})
	}
	return events, warns, nil
}

// eventsQueueResponse is the part of the merge-queue removals query read.
type eventsQueueResponse struct {
	Data struct {
		Repository struct {
			PullRequests struct {
				Nodes []struct {
					Number        int    `json:"number"`
					Title         string `json:"title"`
					TimelineItems struct {
						Nodes []struct {
							Reason    string `json:"reason"`
							CreatedAt string `json:"createdAt"`
						} `json:"nodes"`
					} `json:"timelineItems"`
				} `json:"nodes"`
			} `json:"pullRequests"`
		} `json:"repository"`
	} `json:"data"`
}

func eventsQueueRemovals(ctx context.Context) ([]eventItem, []string, error) {
	q := `{repository(owner:"__OWNER__",name:"__REPO__"){pullRequests(states:OPEN,first:60,` +
		"orderBy:{field:UPDATED_AT,direction:DESC}){nodes{number title timelineItems(last:1," +
		"itemTypes:[REMOVED_FROM_MERGE_QUEUE_EVENT]){nodes{... on RemovedFromMergeQueueEvent{reason createdAt}}}}}}}"
	q = strings.ReplaceAll(q, "__OWNER__", P.RepoOwner)
	q = strings.ReplaceAll(q, "__REPO__", P.RepoName)
	var warns []string
	out, warn, err := eventsGhCapture(ctx, "api", "graphql", "-f", "query="+q)
	if warn != "" {
		warns = append(warns, warn)
	}
	if err != nil || out == "" {
		return nil, warns, err
	}
	var resp eventsQueueResponse
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		return nil, warns, fmt.Errorf("merge queue removals: %w", err)
	}
	var events []eventItem
	for _, pr := range resp.Data.Repository.PullRequests.Nodes {
		for _, ev := range pr.TimelineItems.Nodes {
			if ev.Reason == "" || ev.Reason == "manual" || ev.Reason == "merged" {
				continue
			}
			events = append(events, eventItem{
				fmt.Sprintf("dropped:%d:%s", pr.Number, ev.CreatedAt),
				fmt.Sprintf("DROPPED: #%d (%s) removed from merge queue: %s at %s",
					pr.Number, runePrefix(pr.Title, 60), ev.Reason, ev.CreatedAt),
			})
		}
	}
	return events, warns, nil
}

func eventsAnswers() ([]eventItem, error) {
	qs, err := state.LoadQuestions(questionsPath(false))
	if err != nil {
		return nil, err
	}
	var out []eventItem
	for _, q := range qs {
		if q.Answer == "" || strings.HasPrefix(q.Answer, "(coordinator)") {
			continue
		}
		out = append(out, eventItem{
			fmt.Sprintf("answer:%s:%s", q.ID, q.AnsweredAt),
			fmt.Sprintf("ANSWER Q%s: %s  (question: %s)", q.ID, q.Answer, runePrefix(q.Question, 160)),
		})
	}
	return out, nil
}

func eventsAgentQuestions() ([]eventItem, error) {
	qs, err := state.LoadQuestions(questionsPath(true))
	if err != nil {
		return nil, err
	}
	var out []eventItem
	for _, q := range qs {
		if q.Answer != "" {
			continue
		}
		msg := fmt.Sprintf("AGENT QUESTION from %s about %s: %s", q.Agent, q.PR, q.Question)
		if q.Default != "" {
			msg += fmt.Sprintf(" [default: %s]", q.Default)
		}
		if q.Blocks != "" {
			msg += fmt.Sprintf(" [blocks: %s]", q.Blocks)
		}
		out = append(out, eventItem{"agentq:" + q.ID.String(), msg})
	}
	return out, nil
}

// eventsReviewEscalations reports open PRs with too many Copilot review
// rounds (lifecycle.json).
func eventsReviewEscalations() []eventItem {
	var snapshot struct {
		ReviewRounds []lcReviewRound `json:"review_rounds"`
	}
	lifecycleLoad("lifecycle.json", &snapshot)
	var out []eventItem
	for _, row := range snapshot.ReviewRounds {
		if row.Merged != nil || row.Rounds < lifecycleModelReviewEscalation {
			continue
		}
		out = append(out, eventItem{
			fmt.Sprintf("review-rounds:%d", row.PR),
			fmt.Sprintf("REVIEW ESCALATION: PR #%d has %d Copilot review rounds; check the recurring findings before another push — %s/pull/%d",
				row.PR, row.Rounds, P.Web, row.PR),
		})
	}
	return out
}

// eventsPaused reports a pause of landing that has lasted
// events.paused_minutes, and a yield marker too old to pause it.
// locks/paused-since holds the time the pause was first seen.
func eventsPaused() ([]eventItem, error) {
	now := app.Clock.Now()
	since := filepath.Join(P.Data, "locks", "paused-since")
	marker := landingPause()
	if marker == "" {
		if err := os.Remove(since); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		fi, err := os.Stat(yieldRunnersYield())
		if err != nil {
			return nil, nil
		}
		at := Strftime("%Y-%m-%dT%H:%M:%SZ", fi.ModTime().UTC())
		return []eventItem{{"yield-stale:" + at, fmt.Sprintf(
			"STALE: ignoring locks/yield, last refreshed at %s; check that the collector runs with --mutate and that yield-runners succeeds", at)}}, nil
	}
	text, err := os.ReadFile(since)
	start, perr := time.Parse(time.RFC3339, strings.TrimSpace(string(text)))
	if err != nil || perr != nil {
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		return nil, state.WriteFileAtomic(since, []byte(now.UTC().Format(time.RFC3339)+"\n"))
	}
	paused := now.Sub(start)
	if paused < time.Duration(P.Cfg.Events.PausedMinutes)*time.Minute {
		return nil, nil
	}
	return []eventItem{{"paused:" + start.Format(time.RFC3339), fmt.Sprintf("PAUSED: landing has been paused for %d min by locks/%s",
		int(paused.Minutes()), marker)}}, nil
}

// eventsLoadState reads state.json for the idle checks; an unreadable file
// is reported and read as an empty state.
func eventsLoadState() *state.State {
	s, err := loadState()
	if err != nil {
		fmt.Fprintf(app.Stderr, "events: %v\n", err)
		return &state.State{}
	}
	return s
}

// eventsReachableIdleHosts are the idle-alerting hosts that the latest
// probe (taken within the probe window) saw reachable and without work.
func eventsReachableIdleHosts(s *state.State, project *Project, now float64) []string {
	if s.HostsObservedAt == nil {
		return nil
	}
	if d := now - *s.HostsObservedAt; !(0 <= d && d <= hostActivityProbeWindow(project)) {
		return nil
	}
	busy := hostActivityBusyHosts(s, project.Cfg)
	var out []string
	for _, spec := range project.Cfg.Hosts {
		obs := s.Hosts[spec.Key]
		if spec.IdleAlert && !busy[spec.Key] && obs != nil && obs.Reachable && obs.Activity() {
			out = append(out, spec.Key)
		}
	}
	return out
}

func eventsIdleHosts(s *state.State, project *Project, now float64) []eventItem {
	threshold := float64(project.Cfg.Events.IdleMinutes)
	var events []eventItem
	for _, key := range eventsReachableIdleHosts(s, project, now) {
		observedAt := *s.HostsObservedAt
		episode := s.HostIdle[key]
		if episode == nil || episode.Since == nil {
			continue
		}
		if idle := observedAt - *episode.Since; idle >= threshold*60 {
			events = append(events, eventItem{
				fmt.Sprintf("idle:%s:%s", key, episode.ID),
				fmt.Sprintf("IDLE: %s has had no agent, lease or long run for %d min",
					project.HostSpec(key).DisplayName(), int(math.Floor(idle/60))),
			})
		}
	}
	if len(events) > 0 {
		if hint := azureBudgetSuggestion(project, FromUnix(now).UTC()); hint != "" {
			for i := range events {
				events[i].Message += "; " + hint
			}
		}
	}
	return events
}

// eventsSignedInLogin caches only a successful lookup on P so a transient gh
// failure is retried and project switches start fresh. It returns "" when unknown.
func eventsSignedInLogin(ctx context.Context) string {
	P.signedInLoginMu.Lock()
	cached := P.signedInLogin
	P.signedInLoginMu.Unlock()
	if cached != "" {
		return cached
	}
	out, err := eventsGh(ctx, "api", "user", "--jq", ".login")
	if err != nil {
		fmt.Fprintf(app.Stderr, "events: viewer login: %v\n", err)
		return ""
	}
	login := strings.TrimSpace(out)
	if login == "" || login == "null" || strings.IndexFunc(login, unicode.IsSpace) >= 0 {
		return ""
	}
	folded := casefold(login)
	P.signedInLoginMu.Lock()
	P.signedInLogin = folded
	P.signedInLoginMu.Unlock()
	return folded
}

// eventsIssue is a row of `gh issue list --json number,state,labels,author`.
type eventsIssue struct {
	Number int    `json:"number"`
	State  string `json:"state"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
	Author *struct {
		Login string `json:"login"`
	} `json:"author"`
}

// eventsEligibleIssue returns the first open issue an idle host could take
// (0 if none).
func eventsEligibleIssue(ctx context.Context) (int, error) {
	args := []string{"issue", "list", "--repo", P.Repo, "--state", "open", "--limit", "1000", "--json", "number,state,labels,author"}
	if search := P.Cfg.Events.QueueSearch; search != "" {
		args = append(args, "--search", search)
	}
	out, err := eventsGh(ctx, args...)
	if err != nil || out == "" {
		return 0, err
	}
	var issues []eventsIssue
	if err := json.Unmarshal([]byte(out), &issues); err != nil {
		return 0, fmt.Errorf("issue list: %w", err)
	}
	machinePrefix := casefold(P.Cfg.Labels.MachinePrefix)
	creatorOnly := casefold(P.Cfg.Labels.CreatorOnly)
	viewerChecked := false
	viewer := ""
	for _, issue := range issues {
		if issue.State != "OPEN" {
			continue
		}
		labels := map[string]bool{}
		parked := false
		for _, label := range issue.Labels {
			l := casefold(label.Name)
			labels[l] = true
			parked = parked || eventsParkedLabels[l] || strings.HasPrefix(l, machinePrefix)
		}
		if parked {
			continue
		}
		if creatorOnly != "" && labels[creatorOnly] {
			if !viewerChecked {
				viewer = eventsSignedInLogin(ctx)
				viewerChecked = true
			}
			if viewer == "" || issue.Author == nil || casefold(issue.Author.Login) != viewer {
				continue
			}
		}
		return issue.Number, nil
	}
	return 0, nil
}

// eventsInactiveMinutes is the whole minutes from since to at (both ISO
// timestamps).
func eventsInactiveMinutes(since, at string) (int, error) {
	from, _, ok := ParseISO(since)
	if !ok {
		return 0, fmt.Errorf("invalid supervisor activity time %s", strconv.Quote(since))
	}
	to, _, ok := ParseISO(at)
	if !ok {
		return 0, fmt.Errorf("invalid time %s", strconv.Quote(at))
	}
	return int(math.Floor(to.Sub(from).Seconds() / 60)), nil
}

// eventsHeartbeat records a supervisor heartbeat; with ownerResume a long
// gap since the previous one becomes an OWNER-RESUME event.
func eventsHeartbeat(ownerResume bool) error {
	return updateJournal(func(j *Journal, exists bool) (bool, error) {
		if !exists {
			// Let the first collector still import legacy seen IDs.
			j.CollectionPending = true
		}
		supervisor := j.supervisor()
		at := eventsTimestamp()
		if since := supervisor.ActivitySince(); ownerResume && since != "" {
			minutes, err := eventsInactiveMinutes(since, at)
			if err != nil {
				return false, err
			}
			if minutes >= P.Cfg.Events.SupervisorIdleMinutes {
				j.Events = append(j.Events, Event{
					ID:      "owner-resume:" + since,
					At:      at,
					Message: fmt.Sprintf("OWNER-RESUME: owner prompted the supervisor after %d min without a heartbeat", minutes),
				})
			}
		}
		supervisor.LastHeartbeat = at
		return true, nil
	})
}

// eventsLegacySeen reads events_seen.json, the seen IDs of the journal's
// predecessor. Without it a legacy baseline treats the current events
// (other than idle and review alerts) as seen.
func eventsLegacySeen(events []eventItem, legacyBaseline bool) ([]string, error) {
	var seen []string
	err := state.ReadJSON(filepath.Join(P.Data, "events_seen.json"), &seen)
	switch {
	case err == nil:
		return seen, nil
	case !errors.Is(err, fs.ErrNotExist):
		return nil, err
	}
	keys := []string{}
	if legacyBaseline {
		for _, e := range events {
			if !strings.HasPrefix(e.Key, "idle:") && !strings.HasPrefix(e.Key, "paused:") && !strings.HasPrefix(e.Key, "review-rounds:") {
				keys = append(keys, e.Key)
			}
		}
		slices.Sort(keys)
		keys = slices.Compact(keys)
	}
	return keys, nil
}

// eventsCollect gathers the current events and appends the unseen ones to
// the journal. A source that fails is reported and skipped.
func eventsCollect(ctx context.Context, legacyBaseline bool) error {
	var events []eventItem
	for _, source := range []func() ([]eventItem, error){eventsAnswers, eventsAgentQuestions, eventsPaused} {
		found, err := source()
		if err != nil {
			fmt.Fprintf(app.Stderr, "events: %v\n", err)
		}
		events = append(events, found...)
	}
	events = append(events, eventsReviewEscalations()...)
	type ghResult struct {
		items []eventItem
		warns []string
		err   error
	}
	ghSources := []func(context.Context) ([]eventItem, []string, error){eventsMainFailures, eventsQueueRemovals}
	if githubPause() > 0 {
		ghSources = nil
	}
	ghResults := make([]ghResult, len(ghSources))
	var wg sync.WaitGroup
	for i, src := range ghSources {
		wg.Add(1)
		go func() {
			defer wg.Done()
			items, warns, err := src(ctx)
			ghResults[i] = ghResult{items: items, warns: warns, err: err}
		}()
	}
	wg.Wait()
	for _, res := range ghResults {
		for _, w := range res.warns {
			fmt.Fprintf(app.Stderr, "events: %s\n", w)
		}
		if res.err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			fmt.Fprintf(app.Stderr, "events: %v\n", res.err)
		}
		events = append(events, res.items...)
	}
	events = append(events, eventsIdleHosts(eventsLoadState(), P, UnixNow())...)

	var since, at string
	var seen map[string]bool
	err := updateJournal(func(j *Journal, exists bool) (bool, error) {
		first := !exists || j.CollectionPending
		j.CollectionPending = false
		if first {
			legacy, err := eventsLegacySeen(events, legacyBaseline)
			if err != nil {
				return false, err
			}
			j.LegacySeen = legacy
		}
		seen = j.Seen()
		at = eventsTimestamp()
		changed := first
		supervisor := j.supervisor()
		since = supervisor.ActivitySince()
		if since == "" {
			since = at
			supervisor.MonitoringSince = at
			changed = true
		}
		for _, e := range events {
			if !seen[e.Key] {
				j.Events = append(j.Events, Event{ID: e.Key, At: at, Message: e.Message})
				seen[e.Key] = true
				changed = true
			}
		}
		if j.compact() {
			changed = true
		}
		return changed, nil
	})
	if err != nil {
		return err
	}
	key := "supervisor-idle:" + since
	if seen[key] {
		return nil
	}
	minutes, err := eventsInactiveMinutes(since, at)
	if err != nil || minutes < P.Cfg.Events.SupervisorIdleMinutes {
		return err
	}
	return eventsCollectSupervisorIdle(ctx, key, since)
}

// eventsCollectSupervisorIdle records a SUPERVISOR-IDLE event when hosts
// are idle and the issue queue has work for them.
func eventsCollectSupervisorIdle(ctx context.Context, key, since string) error {
	idleNow := func() []string { return eventsReachableIdleHosts(eventsLoadState(), P, UnixNow()) }
	if len(idleNow()) == 0 {
		return nil
	}
	issue, err := eventsEligibleIssue(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		fmt.Fprintf(app.Stderr, "events: issue queue: %v\n", err)
		return nil
	}
	if issue == 0 {
		return nil
	}
	return updateJournal(func(j *Journal, _ bool) (bool, error) {
		// A heartbeat or host update may have arrived during the GitHub query.
		if j.Supervisor.ActivitySince() != since {
			return false, nil
		}
		hosts := idleNow()
		if len(hosts) == 0 {
			return false, nil
		}
		names := make([]string, len(hosts))
		for i, host := range hosts {
			names[i] = P.HostSpec(host).DisplayName()
		}
		at := eventsTimestamp()
		minutes, err := eventsInactiveMinutes(since, at)
		if err != nil {
			return false, err
		}
		j.Events = append(j.Events, Event{
			ID: key,
			At: at,
			Message: fmt.Sprintf("SUPERVISOR-IDLE: no heartbeat for %d min; idle hosts: %s; eligible queue item: #%d",
				minutes, strings.Join(names, ", "), issue),
		})
		return true, nil
	})
}

// eventsSleep waits d unless ctx ends first.
func eventsSleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-app.Clock.After(d):
		return nil
	}
}

// eventsInterruptible returns a context that an interrupt cancels; the
// commands then exit with status 130.
func eventsInterruptible() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt)
}

func eventsCollectMain(args []string) int {
	cl := newCommandLine("event-collect", "", "Collect events independently of waiters.")
	once := cl.Bool("once", false, "collect once and exit")
	if _, err := cl.Parse(args); err != nil {
		return cl.Fail(err)
	}
	ctx, stop := eventsInterruptible()
	defer stop()
	interval := time.Duration(P.Cfg.Events.Interval) * time.Second
	release, err := eventsLock(eventsProducerLock, true)
	if err != nil {
		fmt.Fprintf(app.Stderr, "event-collect: %v\n", err)
		return 1
	}
	defer release()
	for {
		if err := eventsCollect(ctx, false); err != nil {
			if ctx.Err() != nil {
				return 130
			}
			fmt.Fprintf(app.Stderr, "event-collect: %v\n", err)
			if *once {
				return 1
			}
		}
		if *once {
			return 0
		}
		if eventsSleep(ctx, interval) != nil {
			return 130
		}
	}
}

// eventsWrite writes text to standard output; a reader that has gone is
// reported as a broken pipe.
func eventsWrite(text string) error {
	if _, err := io.WriteString(app.Stdout, text); err != nil {
		if isBrokenPipe(err) {
			return fmt.Errorf("broken pipe: %w", err)
		}
		return err
	}
	return nil
}

// jsonArrayTail scans a JSON array without allocating per-element wrappers,
// returning the total element count and raw slices for elements at index >= start.
func jsonArrayTail(b []byte, start int) (total int, tail [][]byte, ok bool) {
	i, n := 0, len(b)
	for i < n && (b[i] == ' ' || b[i] == '\t' || b[i] == '\n' || b[i] == '\r') {
		i++
	}
	if i >= n || b[i] != '[' {
		return 0, nil, false
	}
	i++
	for {
		for i < n && (b[i] == ' ' || b[i] == '\t' || b[i] == '\n' || b[i] == '\r') {
			i++
		}
		if i >= n {
			return 0, nil, false
		}
		if b[i] == ']' {
			return total, tail, true
		}
		if total > 0 {
			if b[i] != ',' {
				return 0, nil, false
			}
			i++
			for i < n && (b[i] == ' ' || b[i] == '\t' || b[i] == '\n' || b[i] == '\r') {
				i++
			}
			if i >= n {
				return 0, nil, false
			}
		}
		elemStart := i
		switch b[i] {
		case '"':
			i++
			for i < n && b[i] != '"' {
				if b[i] == '\\' {
					i += 2
					continue
				}
				i++
			}
			if i >= n {
				return 0, nil, false
			}
			i++
		case '{', '[':
			depth := 1
			i++
			for i < n && depth > 0 {
				switch b[i] {
				case '"':
					i++
					for i < n && b[i] != '"' {
						if b[i] == '\\' {
							i += 2
							continue
						}
						i++
					}
					if i >= n {
						return 0, nil, false
					}
				case '{', '[':
					depth++
				case '}', ']':
					depth--
				}
				i++
			}
			if depth != 0 {
				return 0, nil, false
			}
		default:
			for i < n && b[i] != ',' && b[i] != ']' && b[i] != ' ' && b[i] != '\t' && b[i] != '\n' && b[i] != '\r' {
				i++
			}
		}
		if total >= start {
			tail = append(tail, b[elemStart:i])
		}
		total++
	}
}

// eventsDeliver prints the events after consumer's cursor and advances the
// cursor; it reports whether there were any.
func eventsDeliver(consumer string, asJSON bool) (bool, error) {
	var view struct {
		Events    json.RawMessage     `json:"events"`
		Consumers map[string]Consumer `json:"consumers"`
	}
	if err := state.ReadJSON(eventsJournalPath(), &view); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	wantCursor := max(view.Consumers[consumer].Cursor, 0)
	var batch []Event
	var cursor int
	if total, rawTail, ok := jsonArrayTail(view.Events, wantCursor); ok {
		cursor = min(wantCursor, total)
		if len(rawTail) == 0 {
			return false, nil
		}
		batch = make([]Event, len(rawTail))
		for i, raw := range rawTail {
			if err := json.Unmarshal(raw, &batch[i]); err != nil {
				return false, fmt.Errorf("%s: %w", eventsJournalPath(), err)
			}
		}
	} else {
		var all []Event
		if len(view.Events) > 0 {
			if err := json.Unmarshal(view.Events, &all); err != nil {
				return false, fmt.Errorf("%s: %w", eventsJournalPath(), err)
			}
		}
		cursor = min(wantCursor, len(all))
		batch = all[cursor:]
		if len(batch) == 0 {
			return false, nil
		}
	}
	var body string
	if asJSON {
		raw, err := state.Marshal(batch)
		if err != nil {
			return false, err
		}
		body = string(raw)
	} else {
		lines := make([]string, len(batch))
		for i, e := range batch {
			lines[i] = e.Message
		}
		body = strings.Join(lines, "\n")
	}
	if err := eventsWrite(body + "\n"); err != nil {
		// A failed output never advances the cursor.
		return false, err
	}
	lastID := batch[len(batch)-1].ID
	// The waiter lock keeps reads for this consumer exclusive even while the
	// producer appends or compacts the journal. Resolve the cursor against
	// the locked journal by the last delivered event ID so a concurrent
	// compaction between read and commit never advances past len(j.Events).
	err := updateJournal(func(j *Journal, _ bool) (bool, error) {
		if j.Consumers == nil {
			j.Consumers = map[string]Consumer{}
		}
		nextCursor := resolveDeliveredCursor(j, consumer, cursor+len(batch), lastID)
		j.Consumers[consumer] = Consumer{Cursor: nextCursor, LastConsumed: eventsTimestamp()}
		j.compact()
		return true, nil
	})
	return true, err
}

// resolveDeliveredCursor returns consumer's cursor immediately after lastID
// in j.Events. If lastID is empty it clamps fallback; if lastID is no longer
// in j.Events (e.g. already compacted out) it keeps consumer's current cursor
// clamped to len(j.Events).
func resolveDeliveredCursor(j *Journal, consumer string, fallback int, lastID string) int {
	if lastID == "" {
		return min(max(fallback, 0), len(j.Events))
	}
	for i := len(j.Events) - 1; i >= 0; i-- {
		if j.Events[i].ID == lastID {
			return i + 1
		}
	}
	return min(max(j.Consumers[consumer].Cursor, 0), len(j.Events))
}

// eventsWaitForEvents blocks until the journal has events for consumer and
// prints them. While no collector service runs it collects every interval
// itself.
func eventsWaitForEvents(ctx context.Context, consumer string, asJSON bool, interval time.Duration, legacyBaseline bool) error {
	var pollAt time.Time
	var previous os.FileInfo
	announced := false
	path := eventsJournalPath()
	for {
		if fi, err := os.Stat(path); err == nil {
			if previous == nil || !os.SameFile(previous, fi) || !previous.ModTime().Equal(fi.ModTime()) || previous.Size() != fi.Size() {
				delivered, err := eventsDeliver(consumer, asJSON)
				if err != nil || delivered {
					return err
				}
				previous = fi
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if !app.Clock.Now().Before(pollAt) {
			release, err := eventsLock(eventsProducerLock, false)
			switch {
			case err == nil:
				if !announced && !legacyBaseline {
					fmt.Fprintln(app.Stderr, "events: no collector is running; collecting while waiting")
					announced = true
				}
				err = eventsCollect(ctx, legacyBaseline)
				release()
				if err != nil {
					return err
				}
				pollAt = app.Clock.Now().Add(interval)
				continue
			case !errors.Is(err, errLockHeld):
				return err
			}
			// The collector service (or another legacy waiter) owns detection.
		}
		if err := eventsSleep(ctx, time.Second); err != nil {
			return err
		}
	}
}

func eventsMain(args []string) int {
	cl := newCommandLine("events", "[INTERVAL]", "Wait for a batch of main failures, queue drops, questions, or idle hosts.")
	wait := cl.Bool("wait", false, "read the journal, collecting if no service is running")
	consumer := cl.String("consumer", eventsDefaultConsumer, "cursor `name`")
	asJSON := cl.Bool("json", false, "include stable event IDs")
	rest, err := cl.Parse(args)
	if err == nil {
		err = wantArgs(rest, 0, 1, "[INTERVAL]")
	}
	interval := P.Cfg.Events.Interval
	if err == nil && len(rest) == 1 {
		interval, err = positionalInt("interval", rest[0])
		if err == nil && *wait {
			err = usagef("interval is for legacy polling, not --wait")
		}
	}
	if err == nil && (len([]rune(*consumer)) > 64 || !slugRe.MatchString(*consumer)) {
		err = usagef("consumer must be a slug of at most 64 characters")
	}
	if err == nil && interval < 1 {
		err = usagef("interval must be positive")
	}
	if err != nil {
		return cl.Fail(err)
	}
	release, err := eventsLock(fmt.Sprintf("events-wait-%s.lock", *consumer), false)
	if errors.Is(err, errLockHeld) {
		fmt.Fprintf(app.Stderr, "events: consumer %s already has a waiter\n", strconv.Quote(*consumer))
		return 1
	}
	if err != nil {
		fmt.Fprintf(app.Stderr, "pr-coord: %v\n", err)
		return 1
	}
	defer release()
	// Let a closed reader surface as EPIPE instead of killing the process.
	signal.Ignore(syscall.SIGPIPE)
	ctx, stop := eventsInterruptible()
	defer stop()
	err = eventsWaitForEvents(ctx, *consumer, *asJSON, time.Duration(interval)*time.Second, !*wait)
	switch {
	case ctx.Err() != nil:
		return 130
	case err != nil:
		fmt.Fprintf(app.Stderr, "pr-coord: %v\n", err)
		return 1
	}
	return 0
}

func init() {
	registerCommand("events", eventsMain)
	registerCommand("event-collect", eventsCollectMain)
}

// Data files this area writes (migrated by migrate-data).
var _ = ownDataFiles("events_journal.json", "events_seen.json", "events_known.json")
