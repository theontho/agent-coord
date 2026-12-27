package meter

import (
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// sourcesTestMsg is a fleet refresh: this machine (mac-c) and one peer.
func sourcesTestMsg(now int64) tuiUsageMsg {
	quota := func(provider, account, source string) AccountQuota {
		return AccountQuota{Provider: provider, Name: provider, Account: account, Source: source, Status: "ok", FetchedAt: now,
			Windows: []QuotaWindow{{Name: "weekly", Used: 40, Remaining: 60}}}
	}
	linked := LinkedUsageReport{SinceSec: 7 * 86400, Sessions: []LinkedSession{
		{Session: "s1", Kind: "claude", Host: "mac-c", LastTS: now - 60},
		{Session: "s2", Kind: "codex", Host: "lin-box-a", LastTS: now - 90},
	}}
	local := LinkedUsageReport{SinceSec: 7 * 86400, Sessions: linked.Sessions[:1]}
	return tuiUsageMsg{
		seq: 1, now: now, fleet: true, by: "agent", sinceLbl: "7d",
		linked:     local,
		recentJobs: []TuiJobSummary{{ID: "L1", EndTS: now - 60}},
		fleetSnap: &FleetSnapshot{
			SinceSec:      7 * 86400,
			Hosts:         []FleetHostSummary{{Host: "mac-c", Local: true, Online: true}, {Host: "lin-box-a", Online: true}},
			Linked:        linked,
			allLinked:     linked,
			RecentJobs:    []TuiJobSummary{{ID: "L1", EndTS: now - 60}, {ID: "L9", Host: "lin-box-a", EndTS: now - 70}},
			Quotas:        []AccountQuota{quota("claude", "a@x", "cached"), quota("codex", "b@x", "cached@lin-box-a")},
			InboxMessages: []TuiInboxMessage{{ID: 4, Host: "lin-box-a", Text: "peer", Time: float64(now - 50)}},
			Alerts:        []TuiAlertItem{{Kind: "stall", Host: "lin-box-a", Time: float64(now - 40)}},
		},
	}
}

func sourcesTestModel(now int64) *tuiModel {
	m := &tuiModel{fleetEnabled: true, winIdx: 1, fleetPeers: []string{"local", "lin-box-a"}}
	m.snap.host, m.snap.now = "mac-c", now
	return m
}

// projected is the part of the snapshot that projectSources computes.
func projected(m *tuiModel) map[string]any {
	s := m.snap
	return map[string]any{
		"linked": s.linked.Sessions, "linkedSince": s.linkedSince, "linkedAgent": s.linkedAgent, "linkedFleet": s.linkedFleet,
		"jobs": s.recentJobs, "jobsSince": s.jobsSince, "jobsFleet": s.jobsFleet,
		"quotas": s.quotas, "quotaAt": s.quotaAt, "inbox": s.inboxMessages, "alerts": s.alerts,
		"loaded": []bool{s.loadedLinked, s.loadedJobs, s.loadedQuotas, s.loadedOrgCredits, s.loadedInbox, s.loadedAlerts},
	}
}

func diffProjected(t *testing.T, what string, got, want map[string]any) {
	t.Helper()
	for k := range want {
		if !reflect.DeepEqual(got[k], want[k]) {
			t.Errorf("%s: %s = %+v, want %+v", what, k, got[k], want[k])
		}
	}
}

// The same data gives the same view, whatever arrived last and however often
// fleet mode was switched.
func TestTuiViewDoesNotDependOnArrivalOrder(t *testing.T) {
	now := int64(1_790_000_000)
	inbox := tuiInboxMsg{messages: []TuiInboxMessage{{ID: 9, Text: "just sent", Time: float64(now - 1)}}, now: now}
	quotas := []AccountQuota{{Provider: "claude", Name: "claude", Account: "a@x", Source: "live", Status: "ok", FetchedAt: now + 5,
		Windows: []QuotaWindow{{Name: "weekly", Used: 55, Remaining: 45}}}}
	steps := map[string]func(*tuiModel){
		"usage":  func(m *tuiModel) { m.applyUsageMsg(sourcesTestMsg(now), 1, nil) },
		"inbox":  func(m *tuiModel) { m.applyInboxMsg(inbox) },
		"quotas": func(m *tuiModel) { m.applyQuotaMsg(quotas, now+5) },
		"toggle": func(m *tuiModel) {
			m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'f'})
			m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'f'})
		},
	}
	run := func(order ...string) map[string]any {
		m := sourcesTestModel(now)
		for _, s := range order {
			steps[s](m)
		}
		return projected(m)
	}
	want := run("usage", "inbox", "quotas")
	if n := len(want["inbox"].([]TuiInboxMessage)); n != 2 {
		t.Fatalf("inbox has %d messages, want the local and the peer's", n)
	}
	diffProjected(t, "usage last", run("inbox", "quotas", "usage"), want)
	diffProjected(t, "usage between", run("quotas", "usage", "inbox"), want)
	diffProjected(t, "switched off and on", run("usage", "inbox", "quotas", "toggle"), want)
}

// With an agent selected while the refresh ran, sessions are filtered for it.
func TestTuiProjectsLinkedSessionsForSelectedAgent(t *testing.T) {
	t.Parallel()
	now := int64(1_790_000_000)
	m := sourcesTestModel(now)
	m.setFilterAgent("codex")
	m.applyUsageMsg(sourcesTestMsg(now), 1, nil)
	if got := m.snap.linked.Sessions; len(got) != 1 || got[0].Kind != "codex" || !m.linkedScopeMatches() {
		t.Fatalf("sessions = %+v (agent %q), want the codex one", got, m.snap.linkedAgent)
	}
}

// Keys replayed by --dump regroup usage from the rollup, which has to include
// the scan that --dump itself does.
func TestTuiDumpRegroupsFreshUsage(t *testing.T) {
	setConst(t, &nowFn, func() float64 { return storeTestNow })
	setConst(t, &callFn, func(map[string]any, string, float64, bool) (map[string]any, error) {
		return nil, errors.New("no service")
	})
	for keys, row := range map[string]string{"": "claude ", "v": "anthropic ", "vv": "claude-sonnet-4-5 "} {
		t.Run("keys "+keys, func(t *testing.T) {
			home := t.TempDir() // with no usage.json yet
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home) // Windows
			setConst(t, &StateFile, filepath.Join(home, "state", "state.json"))
			logTurn(t, UsageOptions{ClaudeDir: filepath.Join(home, ".claude")}, "s1", 1)
			out, _ := captureOutput(t)
			code := run([]string{"tui", "--dump", "100x26", "--tab", "usage", "--keys", keys})
			found := false
			for line := range strings.Lines(out.String()) {
				found = found || strings.Contains(line, row) && strings.Contains(line, " 110 ")
			}
			if code != 0 || !found {
				t.Errorf("exit %d, no %srow with the 110 tokens logged:\n%s", code, row, out.String())
			}
		})
	}
}
