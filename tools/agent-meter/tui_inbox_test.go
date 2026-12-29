package meter

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

func buildInboxTestModel(now int64, fleetOn bool) *tuiModel {
	localMsgs := []TuiInboxMessage{
		{
			ID:   12,
			Time: float64(now - 90),
			From: "worker-alpha",
			To:   "worker-beta",
			Text: "Build finished on mac-work.ts.net; logs at /Users/alice/out.log cost $42.50 (150 AIC). Contact alice@corp.example.com.",
			Host: "mac-work",
			Read: false,
		},
		{
			ID:   10,
			Time: float64(now - 600),
			From: "agent-coord",
			To:   "worker-beta",
			Text: "L401 (pytest) has used 0 CPU seconds in 30 min held. Release it if stuck.",
			Host: "mac-work",
			Read: true,
		},
	}
	remoteMsgs := []TuiInboxMessage{
		{
			ID:   25,
			Time: float64(now - 30),
			From: "gpu-runner",
			To:   "all",
			Text: "GPU training checkpoint saved on lin-box-a.ts.net",
			Host: "lin-box-a",
			Read: false,
		},
	}
	localAlerts := []TuiAlertItem{
		{
			Time:    float64(now - 120),
			Since:   float64(now - 1900),
			Event:   "active",
			Kind:    alertStalled,
			Subject: "L401",
			Detail:  "L401 (pytest) has used 0 CPU seconds in 30 min held on mac-work.ts.net ($12.34)",
			Agent:   "worker-beta",
			Lease:   "L401",
			Host:    "mac-work",
			Active:  true,
		},
		{
			Time:    float64(now - 3600),
			Since:   float64(now - 5400),
			Event:   "alert-cleared",
			Kind:    alertLongWait,
			Subject: "L399",
			Detail:  "condition ended",
			Agent:   "worker-alpha",
			Lease:   "L399",
			Host:    "mac-work",
			Active:  false,
		},
	}
	remoteAlerts := []TuiAlertItem{
		{
			Time:    float64(now - 60),
			Since:   float64(now - 1800),
			Event:   "active",
			Kind:    alertIdleQueue,
			Subject: "host",
			Detail:  "2 request(s) waiting on lin-box-a.ts.net",
			Host:    "lin-box-a",
			Active:  true,
		},
	}

	m := buildFleetAllTabsTestModel(now, fleetOn)
	m.senderAgent = "tui-operator"
	m.localInbox = append([]TuiInboxMessage(nil), localMsgs...)
	m.localLoadedInbox = true
	m.localAlerts = append([]TuiAlertItem(nil), localAlerts...)
	m.localLoadedAlerts = true

	if m.snap.fleet != nil {
		m.snap.fleet.InboxMessages = MergeFleetInboxMessages([][]TuiInboxMessage{localMsgs, remoteMsgs}, 200)
		m.snap.fleet.Alerts = MergeFleetAlerts([][]TuiAlertItem{localAlerts, remoteAlerts}, 200)
	}
	if fleetOn && m.snap.fleet != nil {
		m.snap.inboxMessages = append([]TuiInboxMessage(nil), m.snap.fleet.InboxMessages...)
		m.snap.loadedInbox = true
		m.snap.inboxFleet = true
		m.snap.alerts = append([]TuiAlertItem(nil), m.snap.fleet.Alerts...)
		m.snap.loadedAlerts = true
		m.snap.alertsFleet = true
	} else {
		m.snap.inboxMessages = append([]TuiInboxMessage(nil), localMsgs...)
		m.snap.loadedInbox = true
		m.snap.inboxFleet = false
		m.snap.alerts = append([]TuiAlertItem(nil), localAlerts...)
		m.snap.loadedAlerts = true
		m.snap.alertsFleet = false
	}
	m.bumpSnapGen()
	return m
}

func TestTuiInboxTabSwitchingAndOverviewIndicator(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC).Unix()

	// 1. parseTuiTab accepts inbox/messages/6.
	assertEq(t, tuiTabInbox, tuiTab(5))
	assertEq(t, tuiTabNames[tuiTabInbox], "Inbox")
	assertEq(t, tuiTabShort[tuiTabInbox], "In")
	assertEq(t, parseTuiTab("inbox"), tuiTabInbox)
	assertEq(t, parseTuiTab("messages"), tuiTabInbox)
	assertEq(t, parseTuiTab("6"), tuiTabInbox)

	// 2. Key '6' switches to 6:Inbox; unread badge appears in header; Overview shows Inbox & Alerts shortcut.
	m := buildInboxTestModel(now, false)
	m.tab = tuiTabOverview
	ov := stripANSI(m.renderFrame(150, 42, false))
	assertTuiBoxBordersAligned(t, "overview-with-unread", ov, 150, 42)
	for _, want := range []string{"6:Inbox(1)", "Inbox: 1 unread", "Alerts: 1 active"} {
		if !strings.Contains(ov, want) {
			t.Fatalf("Overview missing %q:\n%s", want, ov)
		}
	}

	// Clicking Overview's Inbox & Alerts region jumps to 6:Inbox.
	var foundInboxRegion bool
	for _, reg := range m.layout.regions {
		if reg.Kind == "overview_inbox" {
			foundInboxRegion = true
			m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: reg.StartCol + 2, mouseRow: reg.TopRow})
			break
		}
	}
	if !foundInboxRegion {
		t.Fatal("expected overview_inbox clickable region when unread messages or active alerts exist")
	}
	assertEq(t, m.tab, tuiTabInbox)

	// Switch back to Overview and test key '6'.
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: '1'})
	assertEq(t, m.tab, tuiTabOverview)
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: '6'})
	assertEq(t, m.tab, tuiTabInbox)

	// 3. Mouse click on 6:Inbox tab zone works across 150x42, 110x32, 44x24.
	for _, sz := range [][2]int{{150, 42}, {110, 32}, {44, 24}} {
		m.tab = tuiTabOverview
		frame := stripANSI(m.renderFrame(sz[0], sz[1], false))
		assertTuiBoxBordersAligned(t, fmt.Sprintf("tabclick-%dx%d", sz[0], sz[1]), frame, sz[0], sz[1])
		z := m.layout.tabZones[tuiTabInbox]
		if z.start <= 0 || z.end < z.start {
			t.Fatalf("%dx%d: invalid 6:Inbox tab zone %+v", sz[0], sz[1], z)
		}
		m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: (z.start + z.end) / 2, mouseRow: m.layout.tabRow})
		assertEq(t, m.tab, tuiTabInbox)
	}

	// Narrow screen renders short name `In`.
	m.tab = tuiTabInbox
	narrow := stripANSI(m.renderFrame(44, 24, false))
	if !strings.Contains(strings.Split(narrow, "\n")[0], "6:In(1)") {
		t.Fatalf("narrow 44x24 header should show 6:In(1): %q", strings.Split(narrow, "\n")[0])
	}
}

func TestTuiInboxListDrawerFiltersAndAlerts(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC).Unix()
	m := buildInboxTestModel(now, false)
	m.tab = tuiTabInbox

	// 1. Default view renders newest-first list AND Alerts & Stall History panel.
	frame := stripANSI(m.renderFrame(150, 42, false))
	assertTuiBoxBordersAligned(t, "inbox-local-list", frame, 150, 42)
	for _, want := range []string{
		"Agent Inbox",
		"worker-alpha",
		"worker-beta",
		"• new",
		"read",
		"Alerts & Stall History",
		"ACTIVE",
		"CLEARED",
		"stalled-lease",
		"long-wait",
	} {
		if !strings.Contains(frame, want) {
			t.Fatalf("6:Inbox missing %q:\n%s", want, frame)
		}
	}
	// Local mode must NOT show HOST column or remote host.
	if strings.Contains(frame, "lin-box-a") {
		t.Fatalf("Local mode leaked remote host:\n%s", frame)
	}

	// 2. Pressing Enter opens stacked Message Details drawer WITHOUT hiding the list!
	m.handleKey(tuiKeyEvent{kind: keyEnter})
	assertEq(t, m.detailOpen[tuiTabInbox], true)
	withDrawer := stripANSI(m.renderFrame(150, 42, false))
	assertTuiBoxBordersAligned(t, "inbox-local-drawer", withDrawer, 150, 42)
	for _, want := range []string{
		"Agent Inbox",
		"Message Details",
		"From: worker-alpha",
		"To: worker-beta",
		"Status: unread",
		"Build finished on mac-work.ts.net",
		"Contact alice@corp.example.com.",
		"Alerts & Stall History",
	} {
		if !strings.Contains(withDrawer, want) {
			t.Fatalf("6:Inbox with drawer missing %q:\n%s", want, withDrawer)
		}
	}

	// Esc closes the drawer cleanly.
	m.handleKey(tuiKeyEvent{kind: keyEsc})
	assertEq(t, m.detailOpen[tuiTabInbox], false)

	// 3. Filter toggle: 'u' toggles unread-only; 'a' cycles all -> unread -> recipients -> all.
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'u'})
	assertEq(t, m.inboxFilterMode, "unread")
	assertEq(t, m.rowCount(tuiTabInbox), 1)
	unrdFrame := stripANSI(m.renderFrame(150, 42, false))
	if strings.Contains(unrdFrame, "Release it if stuck.") {
		t.Fatalf("unread filter should hide read messages:\n%s", unrdFrame)
	}
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'u'})
	assertEq(t, m.inboxFilterMode, "")
	assertEq(t, m.rowCount(tuiTabInbox), 2)

	// 'a' cycles: "" -> "unread" -> "to:worker-beta" -> "".
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'a'})
	assertEq(t, m.inboxFilterMode, "unread")
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'a'})
	assertEq(t, m.inboxFilterMode, "to:worker-beta")
	assertEq(t, m.rowCount(tuiTabInbox), 2)
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'a'})
	assertEq(t, m.inboxFilterMode, "")
}

func TestTuiInboxFleetModeAndRemoteScriptParsing(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC).Unix()

	// 1. Remote script includes non-destructive inbox peek and NDJSON alerts converter.
	script := buildFleetRemoteScript(7*86400, "agent", "", false)
	for _, want := range []string{
		`agent-coord inbox --peek --everyone --all --json`,
		`agent-coord alerts --since '7d' --json`,
		`_ac_ndj()`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("buildFleetRemoteScript missing %q:\n%s", want, script)
		}
	}

	// 2. Parse remote payload with inbox + alerts AND backwards-compatible legacy null payload.
	payloadJSON := `{
		"status": {"alerts": [{"kind": "stalled-lease", "subject": "L9", "detail": "stalled 40m", "since": 1000, "raised": 2000, "agent": "w1", "lease": "L9"}]},
		"inbox": {"messages": [{"id": 5, "time": 2500, "from": "w1", "to": "all", "text": "hello fleet"}], "read": {"w2": 4}},
		"alerts": [
			{"time": 2000, "since": 1000, "event": "alert", "kind": "stalled-lease", "subject": "L9", "detail": "stalled 40m", "agent": "w1", "id": "L9"},
			{"time": 1500, "since": 900, "event": "alert-cleared", "kind": "long-wait", "subject": "L8", "detail": "condition ended", "agent": "w2", "id": "L8"}
		]
	}`
	p, err := parseFleetRemotePayload([]byte(payloadJSON))
	if err != nil {
		t.Fatalf("parseFleetRemotePayload: %v", err)
	}
	msgs, msgsErr := parseFleetInboxJSONWithErr(p.Inbox, "mac@lin-box-a.ts.net")
	if msgsErr != "" || len(msgs) != 1 || msgs[0].Host != "lin-box-a" || msgs[0].Read {
		t.Fatalf("unexpected parsed fleet inbox (err=%q): %+v", msgsErr, msgs)
	}
	als, alsErr := parseFleetAlertsJSONWithErr(p.Alerts, p.Status, "mac@lin-box-a.ts.net")
	// Active L9 deduplicates against matching raised history entry -> 2 alerts total (1 active + 1 cleared).
	if alsErr != "" || len(als) != 2 || !als[0].Active || als[0].Host != "lin-box-a" || als[1].Event != "alert-cleared" {
		t.Fatalf("unexpected parsed fleet alerts (err=%q): %+v", alsErr, als)
	}

	// Legacy peer with null inbox/alerts parses cleanly with zero error.
	legacy, err := parseFleetRemotePayload([]byte(`{"status":null,"inbox":null,"alerts":null}`))
	if err != nil {
		t.Fatalf("legacy payload failed: %v", err)
	}
	if legacyMsgs, _ := parseFleetInboxJSONWithErr(legacy.Inbox, "old-host"); len(legacyMsgs) != 0 {
		t.Fatal("expected 0 messages for legacy null inbox")
	}

	// 3. Fleet mode renders HOST column & multi-host messages/alerts; toggling 'f' restores local-only.
	m := buildInboxTestModel(now, true)
	m.tab = tuiTabInbox
	fleetFrame := stripANSI(m.renderFrame(150, 42, false))
	assertTuiBoxBordersAligned(t, "inbox-fleet-150x42", fleetFrame, 150, 42)
	for _, want := range []string{
		"Agent Inbox (fleet)",
		"Alerts & Stall History (fleet)",
		"HOST",
		"lin-box-a",
		"mac-work",
		"gpu-runner",
		"idle-with-queue",
	} {
		if !strings.Contains(fleetFrame, want) {
			t.Fatalf("Fleet 6:Inbox missing %q:\n%s", want, fleetFrame)
		}
	}

	// Toggle Fleet OFF ('f') -> strictly local messages/alerts only!
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'f'})
	assertEq(t, m.fleetEnabled, false)
	localFrame := stripANSI(m.renderFrame(150, 42, false))
	if strings.Contains(localFrame, "gpu-runner") || strings.Contains(localFrame, "idle-with-queue") {
		t.Fatalf("Local mode after toggling Fleet OFF leaked remote items:\n%s", localFrame)
	}
}

func TestTuiInboxSendComposerModalAndIsolation(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC).Unix()
	m := buildInboxTestModel(now, false)
	m.tab = tuiTabInbox

	type sentCall struct{ sender, to, text string }
	var sent []sentCall
	var nextErr error
	savedSend := tuiSendInboxFn
	t.Cleanup(func() { tuiSendInboxFn = savedSend })
	tuiSendInboxFn = func(sender, to, text string) error {
		if nextErr != nil {
			return nextErr
		}
		sent = append(sent, sentCall{sender, to, text})
		return nil
	}

	// 1. Pressing 'm' opens composer with reply prefill (selected msg's From = "worker-alpha").
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'm'})
	assertEq(t, m.inboxComposeOpen, true)
	assertEq(t, m.inboxComposeTo, "worker-alpha")
	assertEq(t, m.inboxComposeField, 1) // Message field focused

	// 2. Pressing Enter on blank message rejects with inline error and does NOT send.
	m.handleKey(tuiKeyEvent{kind: keyEnter})
	assertEq(t, m.inboxComposeOpen, true)
	assertEq(t, len(sent), 0)
	if !strings.Contains(m.inboxComposeErr, "cannot be empty") {
		t.Fatalf("expected blank validation error, got %q", m.inboxComposeErr)
	}

	// 3. Strict modal key isolation: typing global hotkeys q/1/6/p/f/r/? types into message field!
	for _, ch := range "q16pfr? hello" {
		m.handleKey(tuiKeyEvent{kind: keyChar, ch: ch})
	}
	assertEq(t, m.quit, false)
	assertEq(t, m.tab, tuiTabInbox)
	assertEq(t, m.privacy, 0)
	assertEq(t, m.showHelp, false)
	assertEq(t, m.inboxComposeBody, "q16pfr? hello")

	// Backspace removes one rune; Ctrl+U clears field.
	m.handleKey(tuiKeyEvent{kind: keyBackspace})
	assertEq(t, m.inboxComposeBody, "q16pfr? hell")
	m.handleKey(tuiKeyEvent{kind: keyCtrlU})
	assertEq(t, m.inboxComposeBody, "")

	// Tab switches to To: field; Ctrl+U + type custom recipient + Tab back to Message:.
	m.handleKey(tuiKeyEvent{kind: keyTab})
	assertEq(t, m.inboxComposeField, 0)
	m.handleKey(tuiKeyEvent{kind: keyCtrlU})
	for _, ch := range "worker-q6" {
		m.handleKey(tuiKeyEvent{kind: keyChar, ch: ch})
	}
	assertEq(t, m.inboxComposeTo, "worker-q6")
	m.handleKey(tuiKeyEvent{kind: keyTab})
	assertEq(t, m.inboxComposeField, 1)
	for _, ch := range "please rebase now" {
		m.handleKey(tuiKeyEvent{kind: keyChar, ch: ch})
	}

	// Render composer across viewports and verify exact box borders.
	for _, sz := range [][2]int{{150, 42}, {110, 32}, {44, 24}} {
		f := stripANSI(m.renderFrame(sz[0], sz[1], false))
		assertTuiBoxBordersAligned(t, fmt.Sprintf("compose-%dx%d", sz[0], sz[1]), f, sz[0], sz[1])
		if !strings.Contains(f, "Send Message") {
			t.Fatalf("%dx%d composer missing title:\n%s", sz[0], sz[1], f)
		}
	}

	// 4. Send error keeps modal open, preserves input, and displays error.
	nextErr = errors.New("daemon offline")
	m.handleKey(tuiKeyEvent{kind: keyEnter})
	assertEq(t, m.inboxComposeOpen, true)
	assertEq(t, m.inboxComposeBody, "please rebase now")
	if !strings.Contains(m.inboxComposeErr, "daemon offline") {
		t.Fatalf("expected send error, got %q", m.inboxComposeErr)
	}

	// 5. Esc cancels without sending.
	m.handleKey(tuiKeyEvent{kind: keyEsc})
	assertEq(t, m.inboxComposeOpen, false)
	assertEq(t, len(sent), 0)

	// 6. Successful Enter sends via daemon IPC, closes modal, shows confirmation, and triggers refresh!
	nextErr = nil
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'n'})
	assertEq(t, m.inboxComposeOpen, true)
	for _, ch := range "ready to merge" {
		m.handleKey(tuiKeyEvent{kind: keyChar, ch: ch})
	}
	m.handleKey(tuiKeyEvent{kind: keyEnter})
	assertEq(t, m.inboxComposeOpen, false)
	assertEq(t, m.inboxNeedsRefresh, true)
	assertEq(t, len(sent), 1)
	assertEq(t, sent[0].sender, "tui-operator")
	assertEq(t, sent[0].to, "worker-alpha")
	assertEq(t, sent[0].text, "ready to merge")
	if !strings.Contains(m.notice, "Sent message to worker-alpha") {
		t.Fatalf("expected confirmation notice, got %q", m.notice)
	}

	// 7. Ctrl+C still exits even when modal is open.
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'm'})
	assertEq(t, m.inboxComposeOpen, true)
	m.handleKey(tuiKeyEvent{kind: keyCtrlC})
	assertEq(t, m.quit, true)
}

func TestTuiInboxTriStateLoadingErrorEmptyAndPrivacyGeometry(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC).Unix()

	// 1. Loading state: NEVER disguised as empty!
	mLoad := &tuiModel{
		tab: tuiTabInbox,
		snap: tuiSnapshot{
			now:  now,
			host: "mac-work",
		},
	}
	loadFrame := stripANSI(mLoad.renderFrame(110, 32, false))
	assertTuiBoxBordersAligned(t, "inbox-loading", loadFrame, 110, 32)
	if !strings.Contains(loadFrame, "Loading inbox...") || !strings.Contains(loadFrame, "Loading alerts...") {
		t.Fatalf("expected Loading inbox... & Loading alerts...:\n%s", loadFrame)
	}
	if strings.Contains(loadFrame, "No messages in inbox.") {
		t.Fatalf("loading state must never display empty marker:\n%s", loadFrame)
	}

	// 2. Error state: scrubbed error in red, NEVER disguised as empty!
	mErr := &tuiModel{
		tab:     tuiTabInbox,
		privacy: 1,
		snap: tuiSnapshot{
			now:          now,
			host:         "mac-work",
			loadedInbox:  true,
			loadedAlerts: true,
			inboxErr:     "dial unix /Users/alice/.local/state/agent-coord/sock: connection refused",
			alertsErr:    "read /Users/alice/history.jsonl: permission denied",
		},
	}
	errFrame := stripANSI(mErr.renderFrame(110, 32, true))
	assertTuiBoxBordersAligned(t, "inbox-error", errFrame, 110, 32)
	if !strings.Contains(errFrame, "Error:") {
		t.Fatalf("error state missing Error: line:\n%s", errFrame)
	}
	if strings.Contains(errFrame, "No messages in inbox.") {
		t.Fatalf("error state must never be disguised as empty:\n%s", errFrame)
	}
	if strings.Contains(errFrame, "/Users/alice") {
		t.Fatalf("privacy level 1 leaked home path in error:\n%s", errFrame)
	}

	// 3. True Empty state: honest empty copy.
	mEmpty := &tuiModel{
		tab: tuiTabInbox,
		snap: tuiSnapshot{
			now:          now,
			host:         "mac-work",
			loadedInbox:  true,
			loadedAlerts: true,
		},
	}
	emptyFrame := stripANSI(mEmpty.renderFrame(110, 32, false))
	assertTuiBoxBordersAligned(t, "inbox-empty", emptyFrame, 110, 32)
	if !strings.Contains(emptyFrame, "No messages in inbox.") || !strings.Contains(emptyFrame, "No active or recent stall alerts.") {
		t.Fatalf("true empty state missing honest copy:\n%s", emptyFrame)
	}

	// 4. Privacy levels 1 & 2 redaction + exact border geometry across 150x42, 110x32, 44x24 in Local & Fleet.
	for _, fleetOn := range []bool{false, true} {
		for _, priv := range []int{1, 2} {
			for _, sz := range [][2]int{{150, 42}, {110, 32}, {44, 24}} {
				m := buildInboxTestModel(now, fleetOn)
				m.tab = tuiTabInbox
				m.privacy = priv
				m.detailOpen[tuiTabInbox] = true
				for _, useColor := range []bool{false, true} {
					frame := stripANSI(m.renderFrame(sz[0], sz[1], useColor))
					tag := fmt.Sprintf("fleet=%v priv=%d color=%v %dx%d", fleetOn, priv, useColor, sz[0], sz[1])
					assertTuiBoxBordersAligned(t, tag, frame, sz[0], sz[1])
					for _, secret := range []string{"worker-alpha", "worker-beta", "gpu-runner", "mac-work", "lin-box-a", "/Users/alice", "alice@corp.example.com"} {
						if strings.Contains(frame, secret) {
							t.Fatalf("%s: leaked %q under privacy %d:\n%s", tag, secret, priv, frame)
						}
					}
					if priv >= 2 {
						for _, money := range []string{"$42.50", "$12.34", "150 AIC", "#12"} {
							if strings.Contains(frame, money) {
								t.Fatalf("%s: leaked %q under privacy 2:\n%s", tag, money, frame)
							}
						}
					}
				}
			}
		}
	}

	// 5. CLI `--tab inbox --dump 110x32` end-to-end smoke check with isolated HOME + USERPROFILE.
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "xdg"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	savedFetch := tuiFetchInboxFn
	savedCall := callFn
	savedStdout := stdout
	t.Cleanup(func() {
		tuiFetchInboxFn = savedFetch
		callFn = savedCall
		stdout = savedStdout
	})
	callFn = func(req map[string]any, _ string, _ float64) (map[string]any, error) {
		return map[string]any{"capacity": map[string]any{"cores": 8.0, "mem": float64(16 * GiB)}, "free": map[string]any{"cores": 8.0, "mem": float64(16 * GiB)}}, nil
	}
	tuiFetchInboxFn = func(_ float64, _ map[string]any, ts int64) ([]TuiInboxMessage, string, []TuiAlertItem, string) {
		return []TuiInboxMessage{
			{ID: 1, Time: float64(ts - 10), From: "smoke-a", To: "smoke-b", Text: "hello dump inbox", Host: "local", Read: false},
		}, "", nil, ""
	}
	var outBuf bytes.Buffer
	stdout = &outBuf
	for _, tabArg := range []string{"inbox", "messages", "6"} {
		ta, err := parseArgs([]string{"tui", "--tab", tabArg})
		if err != nil || parseTuiTab(ta.Tab) != tuiTabInbox {
			t.Fatalf("parseArgs tui --tab %s: err=%v tab=%v", tabArg, err, ta)
		}
	}
	a, err := parseArgs([]string{"tui", "--tab", "inbox", "--dump", "110x32", "--no-color", "--local"})
	if err != nil {
		t.Fatalf("parseArgs tui --tab inbox: %v", err)
	}
	if err := cmdTUI(a); err != nil {
		t.Fatalf("cmdTUI: %v", err)
	}
	dumpStr := strings.TrimSuffix(outBuf.String(), "\n")
	assertTuiBoxBordersAligned(t, "cli-dump-inbox", dumpStr, 110, 32)
	if !strings.Contains(dumpStr, "hello dump inbox") || !strings.Contains(dumpStr, "6:Inbox(1)") {
		t.Fatalf("CLI dump missing expected inbox content:\n%s", dumpStr)
	}
}

func TestTuiInboxVerifierReviewRegressions(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC).Unix()

	// 1. Privacy redaction of to:<agent> filter in footer + box header AND keeping matching rows visible!
	for _, priv := range []int{1, 2} {
		m := buildInboxTestModel(now, false)
		m.tab = tuiTabInbox
		m.inboxFilterMode = "to:worker-beta"
		m.privacy = priv
		frame := stripANSI(m.renderFrame(150, 42, false))
		assertTuiBoxBordersAligned(t, fmt.Sprintf("filter-priv-%d", priv), frame, 150, 42)
		if strings.Contains(frame, "worker-beta") {
			t.Fatalf("privacy %d leaked worker-beta in footer or header:\n%s", priv, frame)
		}
		if strings.Contains(frame, "No messages matching") {
			t.Fatalf("privacy %d broke to:worker-beta filtering (hid matching rows):\n%s", priv, frame)
		}
		if !strings.Contains(frame, "Build finished on") {
			t.Fatalf("privacy %d expected matching message preview to stay visible:\n%s", priv, frame)
		}
		footer := strings.Split(frame, "\n")[41]
		if !strings.Contains(footer, "a:filter(to:agent-") {
			t.Fatalf("privacy %d footer missing redacted filter label: %q", priv, footer)
		}
	}

	// 2. Unredacted status["alerts"] fallback under --privacy 1|2 (both []*Alert and []any forms).
	for _, tc := range []struct {
		name   string
		alerts any
	}{
		{
			name: "typed-slice",
			alerts: []*Alert{{
				Kind:    alertStalled,
				Subject: "L999",
				Detail:  "L999 stalled on mac-work.ts.net at /Users/bob/secret cost $99.99",
				Since:   float64(now - 1800),
				Raised:  float64(now - 60),
				Agent:   "secret-worker",
				Lease:   "L999",
			}},
		},
		{
			name: "map-slice",
			alerts: []any{map[string]any{
				"kind":    alertStalled,
				"subject": "L999",
				"detail":  "L999 stalled on mac-work.ts.net at /Users/bob/secret cost $99.99",
				"since":   float64(now - 1800),
				"raised":  float64(now - 60),
				"agent":   "secret-worker",
				"lease":   "L999",
				"host":    "mac-work.ts.net",
			}},
		},
	} {
		for _, priv := range []int{1, 2} {
			m := &tuiModel{
				tab:     tuiTabInbox,
				privacy: priv,
				snap: tuiSnapshot{
					now:          now,
					host:         "mac-work",
					loadedStatus: true,
					loadedInbox:  true,
					loadedAlerts: true,
					status:       map[string]any{"alerts": tc.alerts},
				},
			}
			frame := stripANSI(m.renderFrame(150, 42, false))
			assertTuiBoxBordersAligned(t, fmt.Sprintf("status-alerts-%s-priv%d", tc.name, priv), frame, 150, 42)
			for _, secret := range []string{"secret-worker", "mac-work", "/Users/bob"} {
				if strings.Contains(frame, secret) {
					t.Fatalf("%s priv=%d leaked %q from status[\"alerts\"] fallback:\n%s", tc.name, priv, secret, frame)
				}
			}
			if priv >= 2 {
				for _, secret2 := range []string{"$99.99", "L999"} {
					if strings.Contains(frame, secret2) {
						t.Fatalf("%s priv=2 leaked %q from status[\"alerts\"] fallback:\n%s", tc.name, secret2, frame)
					}
				}
			}
		}
	}

	// 3. UTF-8 column alignment on "• new" vs "read" in 6:Inbox wide table (Local & Fleet).
	for _, fleetOn := range []bool{false, true} {
		m := buildInboxTestModel(now, fleetOn)
		m.tab = tuiTabInbox
		frame := stripANSI(m.renderFrame(150, 42, false))
		var hdrCol, unreadCol, readCol int = -1, -1, -1
		for _, line := range strings.Split(frame, "\n") {
			if idx := strings.Index(line, "MESSAGE"); idx >= 0 && strings.Contains(line, "STATUS") {
				hdrCol = len([]rune(line[:idx]))
			}
			if idx := strings.Index(line, "Build finished"); idx >= 0 {
				unreadCol = len([]rune(line[:idx]))
			}
			if idx := strings.Index(line, "L401 (pytest)"); idx >= 0 && strings.Contains(line, "read") {
				readCol = len([]rune(line[:idx]))
			}
		}
		if hdrCol <= 0 || unreadCol != hdrCol || readCol != hdrCol {
			t.Fatalf("fleet=%v UTF-8 column misalignment: hdrCol=%d unreadCol=%d readCol=%d\n%s",
				fleetOn, hdrCol, unreadCol, readCol, frame)
		}
	}

	// 4. Daemon status error propagated into alertsErr in collectLocalInboxAndAlerts.
	savedCall := callFn
	savedHist := readHistoryFn
	t.Cleanup(func() {
		callFn = savedCall
		readHistoryFn = savedHist
	})
	readHistoryFn = func(float64, string) []map[string]any { return nil }
	callFn = func(req map[string]any, _ string, _ float64) (map[string]any, error) {
		return nil, errors.New("daemon unreachable")
	}
	_, ierr, _, aerr := collectLocalInboxAndAlerts(7*86400, nil, now)
	if !strings.Contains(ierr, "daemon unreachable") || !strings.Contains(aerr, "daemon unreachable") {
		t.Fatalf("expected daemon error in both inboxErr (%q) and alertsErr (%q)", ierr, aerr)
	}
	// Also when inbox peek succeeds but fallback status fails.
	callFn = func(req map[string]any, _ string, _ float64) (map[string]any, error) {
		if req["op"] == "inbox" {
			return map[string]any{"messages": []any{}, "read": map[string]any{}}, nil
		}
		return nil, errors.New("status timeout")
	}
	_, ierr2, _, aerr2 := collectLocalInboxAndAlerts(7*86400, nil, now)
	if ierr2 != "" || !strings.Contains(aerr2, "status timeout") {
		t.Fatalf("expected status error in alertsErr: inboxErr=%q alertsErr=%q", ierr2, aerr2)
	}
	mErrAl := &tuiModel{
		tab: tuiTabInbox,
		snap: tuiSnapshot{
			now:          now,
			host:         "mac-work",
			loadedInbox:  true,
			loadedAlerts: true,
			alertsErr:    aerr2,
		},
	}
	errAlFrame := stripANSI(mErrAl.renderFrame(110, 32, false))
	if !strings.Contains(errAlFrame, "Error: status timeout") || strings.Contains(errAlFrame, "No active or recent stall alerts.") {
		t.Fatalf("Alerts panel should show error instead of empty:\n%s", errAlFrame)
	}
}

func TestTuiInboxCopilotReviewRegressions(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC).Unix()

	// 1. Per-section InboxErr / AlertsErr when remote peer returns null inbox/alerts (legacy or failing command).
	savedSSH := fleetSSHRunFn
	t.Cleanup(func() { fleetSSHRunFn = savedSSH })
	fleetSSHRunFn = func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		return []byte(`{"status":{"capacity":{"cores":8,"mem":17179869184},"free":{"cores":8,"mem":17179869184}},"inbox":null,"alerts":null}`), nil
	}
	r := collectRemoteFleetHost(context.Background(), "mac@legacy-box.ts.net", FleetOptions{SinceSec: 7 * 86400}, now)
	if !r.summary.Online {
		t.Fatalf("expected legacy peer to remain online, err=%q", r.summary.Error)
	}
	if r.summary.InboxErr == "" || r.summary.AlertsErr == "" {
		t.Fatalf("expected per-section InboxErr/AlertsErr for null sections, got inbox=%q alerts=%q",
			r.summary.InboxErr, r.summary.AlertsErr)
	}

	// 2. Alert history file-stat cache hits when unchanged and invalidates when HistoryFile grows.
	histDir := t.TempDir()
	histPath := filepath.Join(histDir, "history.jsonl")
	savedHistPath := HistoryFile
	t.Cleanup(func() {
		HistoryFile = savedHistPath
		alertHistoryCache.mu.Lock()
		alertHistoryCache.loaded = false
		alertHistoryCache.mu.Unlock()
	})
	HistoryFile = histPath
	alertHistoryCache.mu.Lock()
	alertHistoryCache.loaded = false
	alertHistoryCache.mu.Unlock()

	line1 := fmt.Sprintf(`{"time":%d,"since":%d,"event":"alert","kind":"stalled-lease","subject":"L10","detail":"first alert"}`+"\n", now-100, now-500)
	if err := os.WriteFile(histPath, []byte(line1), 0o600); err != nil {
		t.Fatalf("write history.jsonl: %v", err)
	}
	first := loadLocalAlertHistoryCached(float64(now-3600), "mac-work")
	if len(first) != 1 || first[0].Detail != "first alert" {
		t.Fatalf("first cached load got %+v", first)
	}
	// Calling again with unchanged file stats serves from cache.
	second := loadLocalAlertHistoryCached(float64(now-1800), "mac-work")
	if len(second) != 1 || second[0].Detail != "first alert" {
		t.Fatalf("second cached load got %+v", second)
	}
	// Appending a second alert changes size -> invalidates cache immediately.
	line2 := fmt.Sprintf(`{"time":%d,"since":%d,"event":"alert-cleared","kind":"stalled-lease","subject":"L10","detail":"second cleared"}`+"\n", now-20, now-500)
	if err := os.WriteFile(histPath, []byte(line1+line2), 0o600); err != nil {
		t.Fatalf("append history.jsonl: %v", err)
	}
	third := loadLocalAlertHistoryCached(float64(now-3600), "mac-work")
	if len(third) != 2 {
		t.Fatalf("expected cache invalidation after HistoryFile append, got %d items: %+v", len(third), third)
	}

	// 3. Partial fleet peer failures propagate into effectiveInboxErr/effectiveAlertsErr & render Warning / Error.
	mPart := buildInboxTestModel(now, true)
	mPart.tab = tuiTabInbox
	mPart.snap.fleetErr = "1/3 peers offline (lin-box-b: connection timed out)"
	mPart.snap.fleet.InboxErr = "legacy-box: inbox unavailable"
	mPart.snap.fleet.AlertsErr = "legacy-box: alert history unavailable"
	if got := mPart.effectiveInboxErr(); !strings.Contains(got, "1/3 peers offline") || !strings.Contains(got, "legacy-box: inbox unavailable") {
		t.Fatalf("effectiveInboxErr missed partial fleet/section errors: %q", got)
	}
	if got := mPart.effectiveAlertsErr(); !strings.Contains(got, "1/3 peers offline") || !strings.Contains(got, "legacy-box: alert history unavailable") {
		t.Fatalf("effectiveAlertsErr missed partial fleet/section errors: %q", got)
	}
	partFrame := stripANSI(mPart.renderFrame(150, 42, false))
	assertTuiBoxBordersAligned(t, "inbox-partial-fleet-err", partFrame, 150, 42)
	if !strings.Contains(partFrame, "partial · err") || !strings.Contains(partFrame, "Warning:") {
		t.Fatalf("expected partial · err and Warning: banner on partial fleet failure:\n%s", partFrame)
	}
	// Privacy level 1 scrubs peer hostnames inside FleetSnapshot InboxErr/AlertsErr too.
	mPart.privacy = 1
	partPriv := stripANSI(mPart.renderFrame(150, 42, false))
	if strings.Contains(partPriv, "lin-box-b") {
		t.Fatalf("privacy 1 leaked peer hostname in partial error:\n%s", partPriv)
	}

	// 4. Remote Fleet reply routing via fleetSSHRunFn + redacted host in composer & footer notice.
	mRem := buildInboxTestModel(now, true)
	mRem.tab = tuiTabInbox
	mRem.fleetPeers = []string{"local", "mac@lin-box-a.ts.net", "mac@lin-box-b.ts.net"}
	// Cursor 0 in Fleet mode is newest message (from gpu-runner on lin-box-a).
	mRem.cursor[tuiTabInbox] = 0
	var sshTarget, sshScript string
	fleetSSHRunFn = func(_ context.Context, target string, args ...string) ([]byte, error) {
		sshTarget = target
		sshScript = strings.Join(args, " ")
		return []byte(""), nil
	}
	savedLocalSend := tuiSendInboxFn
	t.Cleanup(func() { tuiSendInboxFn = savedLocalSend })
	localCalled := false
	tuiSendInboxFn = func(_, _, _ string) error {
		localCalled = true
		return nil
	}

	mRem.handleKey(tuiKeyEvent{kind: keyChar, ch: 'm'})
	assertEq(t, mRem.inboxComposeOpen, true)
	assertEq(t, mRem.inboxComposeTo, "gpu-runner")
	assertEq(t, mRem.inboxComposeHost, "mac@lin-box-a.ts.net")

	// Composer displays remote host cleanly and redacts it under --privacy 1.
	compPlain := stripANSI(mRem.renderFrame(110, 32, false))
	if !strings.Contains(compPlain, "Send Message (@lin-box-a)") {
		t.Fatalf("composer missing remote host indicator:\n%s", compPlain)
	}
	mRem.privacy = 1
	compPriv := stripANSI(mRem.renderFrame(110, 32, false))
	if strings.Contains(compPriv, "lin-box-a") || strings.Contains(compPriv, "gpu-runner") {
		t.Fatalf("privacy 1 leaked remote host or recipient in composer:\n%s", compPriv)
	}
	mRem.privacy = 0

	for _, ch := range "checkpoint verified" {
		mRem.handleKey(tuiKeyEvent{kind: keyChar, ch: ch})
	}
	mRem.handleKey(tuiKeyEvent{kind: keyEnter})
	if localCalled {
		t.Fatal("remote reply must NOT send to local daemon")
	}
	assertEq(t, mRem.inboxComposeOpen, false)
	assertEq(t, mRem.inboxNeedsFleetRefresh, true)
	assertEq(t, sshTarget, "mac@lin-box-a.ts.net")
	if !strings.Contains(sshScript, `agent-coord --as 'tui-operator' send --to 'gpu-runner' -- 'checkpoint verified'`) {
		t.Fatalf("unexpected remote send SSH script: %s", sshScript)
	}
	if !strings.Contains(mRem.notice, "Sent message to gpu-runner@lin-box-a") {
		t.Fatalf("expected remote confirmation notice, got %q", mRem.notice)
	}
	mRem.privacy = 1
	redNotice := mRem.displayFooterNotice()
	if strings.Contains(redNotice, "gpu-runner") || strings.Contains(redNotice, "lin-box-a") {
		t.Fatalf("privacy 1 leaked remote recipient/host in footer notice: %q", redNotice)
	}

	// 5. Privacy level 2 redacts lease IDs (L401) inside BOTH message bodies AND alert details!
	mPriv2 := buildInboxTestModel(now, false)
	mPriv2.tab = tuiTabInbox
	mPriv2.privacy = 2
	mPriv2.cursor[tuiTabInbox] = 1 // message containing "L401 (pytest) has used 0 CPU seconds..."
	mPriv2.detailOpen[tuiTabInbox] = true
	priv2Frame := stripANSI(mPriv2.renderFrame(150, 42, false))
	assertTuiBoxBordersAligned(t, "inbox-priv2-lease-id", priv2Frame, 150, 42)
	if strings.Contains(priv2Frame, "L401") {
		t.Fatalf("privacy 2 leaked lease ID L401 in message body or alert detail:\n%s", priv2Frame)
	}
}

func assertNoRawCurlyQuotes(t *testing.T, label, s string) {
	t.Helper()
	for _, r := range []rune{'\u2018', '\u2019', '\u201A', '\u201B'} {
		if strings.ContainsRune(s, r) {
			t.Fatalf("%s leaked raw Unicode curly quote %U: %s", label, r, s)
		}
	}
}

func assertUTF8Base64Payload(t *testing.T, label, script, payload string) {
	t.Helper()
	wantB64 := base64.StdEncoding.EncodeToString([]byte(payload))
	if !strings.Contains(script, wantB64) {
		t.Fatalf("%s missing UTF-8 base64 payload %q (%s): %s", label, payload, wantB64, script)
	}
}

func decodeTestPowerShellEncodedCommand(t *testing.T, cmd string) string {
	t.Helper()
	for _, r := range cmd {
		if r < 0x20 || r > 0x7e {
			t.Fatalf("outer SSH command contained non-ASCII char %U: %s", r, cmd)
		}
	}
	const prefix = "powershell -NoProfile -NonInteractive -EncodedCommand "
	if !strings.HasPrefix(cmd, prefix) {
		t.Fatalf("expected %q prefix, got: %s", prefix, cmd)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(cmd, prefix))
	if err != nil {
		t.Fatalf("invalid base64 in -EncodedCommand: %v", err)
	}
	if len(raw)%2 != 0 {
		t.Fatalf("expected even UTF-16LE byte length, got %d", len(raw))
	}
	units := make([]uint16, len(raw)/2)
	for i := range units {
		units[i] = uint16(raw[2*i]) | uint16(raw[2*i+1])<<8
	}
	decoded := string(utf16.Decode(units))
	assertNoRawCurlyQuotes(t, "decoded PowerShell script", decoded)
	return decoded
}

func TestDefaultTuiSendInboxToHostPowerShellFallback(t *testing.T) {
	savedSSH := fleetSSHRunFn
	t.Cleanup(func() {
		fleetSSHRunFn = savedSSH
		resetPowerShellFleetPeers()
	})
	resetPowerShellFleetPeers()

	var seen []string
	fleetSSHRunFn = func(ctx context.Context, target string, args ...string) ([]byte, error) {
		script := strings.Join(args, " ")
		seen = append(seen, script)
		if strings.HasPrefix(script, "PATH=") {
			return nil, errors.New("At line:1 char:1 The term 'PATH=' is not recognized as the name of a cmdlet")
		}
		return []byte("sent\n"), nil
	}

	if err := defaultTuiSendInboxToHost("win-minipc", "mac", "worker-1", "hi 'there'"); err != nil {
		t.Fatalf("expected PowerShell fallback to succeed, got: %v", err)
	}
	if len(seen) != 2 {
		t.Fatalf("expected POSIX attempt + PowerShell retry, got %d calls: %v", len(seen), seen)
	}
	if !strings.HasPrefix(seen[0], "PATH=") {
		t.Fatalf("expected initial POSIX attempt, got: %s", seen[0])
	}
	decoded := decodeTestPowerShellEncodedCommand(t, seen[1])
	if !strings.Contains(decoded, psQuote("hi 'there'")) {
		t.Fatalf("expected PowerShell-quoted payload in decoded command, got: %s", decoded)
	}

	// Second send to cached PowerShell peer should go directly to PowerShell.
	seen = nil
	if err := defaultTuiSendInboxToHost("win-minipc", "mac", "worker-1", "second"); err != nil {
		t.Fatalf("second send failed: %v", err)
	}
	if len(seen) != 1 {
		t.Fatalf("expected direct PowerShell send for cached peer, got %d calls: %v", len(seen), seen)
	}
	decoded2 := decodeTestPowerShellEncodedCommand(t, seen[0])
	if !strings.Contains(decoded2, psQuote("second")) {
		t.Fatalf("expected PowerShell-quoted payload in cached peer command, got: %s", decoded2)
	}
}

func TestPowerShellQuotingAndNativeArgPassingRegressions(t *testing.T) {
	savedSSH := fleetSSHRunFn
	t.Cleanup(func() {
		fleetSSHRunFn = savedSSH
		resetPowerShellFleetPeers()
	})
	resetPowerShellFleetPeers()
	setPowerShellFleetPeer("win-minipc", true)

	// 1. Unicode curly single quotes (\u2018, \u2019, \u201A, \u201B) must never
	// appear raw inside single-quoted PowerShell literals, and must round-trip
	// faithfully from Base64 UTF-8.
	for _, r := range []rune{'\u2018', '\u2019', '\u201A', '\u201B'} {
		payload := fmt.Sprintf("breakout %c; Write-Output pwned; %c", r, r)
		quoted := psQuote(payload)
		assertNoRawCurlyQuotes(t, fmt.Sprintf("psQuote(%q)", payload), quoted)
		const b64Prefix = "([System.Text.Encoding]::UTF8.GetString([System.Convert]::FromBase64String('"
		if !strings.HasPrefix(quoted, b64Prefix) {
			t.Fatalf("expected Base64 UTF-8 PowerShell expression for %U, got: %s", r, quoted)
		}
		b64 := strings.TrimSuffix(strings.TrimPrefix(quoted, b64Prefix), "')))")
		gotBytes, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			t.Fatalf("psQuote produced invalid base64 %q: %v", b64, err)
		}
		if string(gotBytes) != payload {
			t.Fatalf("psQuote base64 round-trip = %q, want %q", string(gotBytes), payload)
		}
	}

	// 2. ASCII ', ", $, and empty strings are quoted cleanly without interpolation.
	assertEq(t, psQuote(""), "''")
	assertEq(t, psQuote("a'b"), "'a''b'")
	assertEq(t, psQuote(`say "hi" $env:USERNAME`), `'say "hi" $env:USERNAME'`)

	var sentCmds []string
	fleetSSHRunFn = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		sentCmds = append(sentCmds, strings.Join(args, " "))
		return nil, nil
	}

	curlyMsg := "don\u2019t \u2018break\u201A \u201Bquotes\u2019; say \"hi\" $HOME 'ok' \\"
	if err := defaultTuiSendInboxToHost("win-minipc", "mac", "", curlyMsg); err != nil {
		t.Fatalf("defaultTuiSendInboxToHost curly/empty send failed: %v", err)
	}
	if len(sentCmds) != 1 {
		t.Fatalf("expected 1 SSH call, got %d", len(sentCmds))
	}
	decoded := decodeTestPowerShellEncodedCommand(t, sentCmds[0])
	if !strings.Contains(decoded, `'--to', '', '--'`) {
		t.Fatalf("expected explicit empty recipient argument, got: %s", decoded)
	}
	assertUTF8Base64Payload(t, "decoded send script", decoded, curlyMsg)

	// 3. buildFleetRemotePowerShellScript protects agentFilter from curly quotes via UTF-8 Base64.
	fleetFilter := "bot\u2019;calc \"x\" $HOME"
	fleetPS := buildFleetRemotePowerShellScript(7*86400, "agent", fleetFilter, false)
	assertNoRawCurlyQuotes(t, "buildFleetRemotePowerShellScript", fleetPS)
	assertUTF8Base64Payload(t, "buildFleetRemotePowerShellScript", fleetPS, fleetFilter)

	// 4. Real pwsh parser verification: evaluate psQuote(payload) via Write-Output and verify verbatim output.
	t.Run("pwsh parses psQuote verbatim", func(t *testing.T) {
		pwsh, err := exec.LookPath("pwsh")
		if err != nil {
			t.Skipf("pwsh not installed: %v", err)
		}
		cases := []struct {
			name    string
			payload string
		}{
			{name: "empty", payload: ""},
			{name: "ascii single quote", payload: "a'b"},
			{name: "ascii double quote and env var", payload: `say "hi" $env:USERNAME`},
			{name: "backslash", payload: `\path\to\dir\`},
			{name: "semicolon injection", payload: "; calc"},
			{name: "single quote breakout", payload: `'; Write-Output pwned; '`},
			{name: "left single curly quote U+2018", payload: "breakout \u2018; Write-Output pwned; \u2018"},
			{name: "right single curly quote U+2019", payload: "breakout \u2019; Write-Output pwned; \u2019"},
			{name: "low-9 single curly quote U+201A", payload: "breakout \u201A; Write-Output pwned; \u201A"},
			{name: "high-reversed-9 curly quote U+201B", payload: "breakout \u201B; Write-Output pwned; \u201B"},
			{name: "combined special chars", payload: "don\u2019t \u2018break\u201A \u201Bquotes\u2019; say \"hi\" $env:USERNAME 'ok' \\; calc"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				script := fmt.Sprintf("Write-Output -InputObject (%s)", psQuote(tc.payload))
				cmd := exec.CommandContext(ctx, pwsh, "-NoProfile", "-NonInteractive", "-Command", script)
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("pwsh failed for %q: %v\noutput: %s", tc.payload, err, out)
				}
				got := strings.TrimSuffix(strings.TrimSuffix(string(out), "\n"), "\r")
				if got != tc.payload {
					t.Fatalf("pwsh output = %q, want %q", got, tc.payload)
				}
			})
		}
	})
}
