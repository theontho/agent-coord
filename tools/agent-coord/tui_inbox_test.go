package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

func TestCoordinatorInboxNonDestructivePeekAndCLI(t *testing.T) {
	f := newFixture(t)

	// Register a session token for beta so we verify peek works even with sessions enabled.
	sessRep := f.c.Handle(map[string]any{"op": "session", "agent": "beta"})
	tokBeta := str(sessRep["session"])
	if tokBeta == "" {
		t.Fatalf("expected session token for beta, got %v", sessRep)
	}

	// alpha sends a direct message to beta and a broadcast to all.
	f.c.Handle(map[string]any{"op": "send", "agent": "alpha", "to": "beta", "text": "direct note for beta"})
	f.c.Handle(map[string]any{"op": "send", "agent": "alpha", "to": "all", "text": "broadcast to everyone"})

	// Non-destructive peek (as TUI / Fleet observer does) MUST return all messages
	// without requiring beta's session token and MUST NOT advance Read cursors!
	peekRep := f.c.Handle(map[string]any{"op": "inbox", "peek": true, "everyone": true, "all": true})
	if peekRep["error"] != nil {
		t.Fatalf("peek failed: %v", peekRep["error"])
	}
	if f.c.State.Read["beta"] != 0 {
		t.Fatalf("peek MUST NOT advance beta Read cursor, got %d", f.c.State.Read["beta"])
	}
	parsed := parseInboxReply(peekRep, "mac-work")
	if len(parsed) != 2 {
		t.Fatalf("expected 2 messages from peek, got %d", len(parsed))
	}
	for _, msg := range parsed {
		if msg.Read {
			t.Fatalf("expected message %+v to remain unread after peek", msg)
		}
	}

	// beta now checks its own inbox normally -> MUST still receive BOTH unread messages!
	betaRep := f.c.Handle(map[string]any{"op": "inbox", "agent": "beta", "session": tokBeta})
	betaMsgs, _ := betaRep["messages"].([]*Message)
	if len(betaMsgs) != 2 {
		t.Fatalf("beta should still receive both unread messages after TUI peek, got %d", len(betaMsgs))
	}

	// Subsequent peek now shows both messages as Read == true!
	peekAfter := parseInboxReply(f.c.Handle(map[string]any{"op": "inbox", "peek": true, "everyone": true, "all": true}), "mac-work")
	for _, msg := range peekAfter {
		if !msg.Read {
			t.Fatalf("expected message %+v to be marked read after beta consumed inbox", msg)
		}
	}

	// Verify CLI `inbox --peek --everyone --all --json` outputs valid JSON and does not consume unread messages.
	f.c.Handle(map[string]any{"op": "send", "agent": "gamma", "to": "beta", "text": "third unread msg"})
	savedCall := callFn
	savedStdout := stdout
	t.Cleanup(func() {
		callFn = savedCall
		stdout = savedStdout
	})
	callFn = func(req map[string]any, _ string, _ float64, _ bool) (map[string]any, error) {
		raw, err := json.Marshal(f.c.Handle(req))
		if err != nil {
			return nil, err
		}
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil, err
		}
		return out, nil
	}
	var buf bytes.Buffer
	stdout = &buf
	a, err := parseArgs([]string{"inbox", "--peek", "--everyone", "--all", "--json"})
	if err != nil {
		t.Fatalf("parseArgs inbox --peek --everyone --all --json: %v", err)
	}
	if err := cmdInbox(a); err != nil {
		t.Fatalf("cmdInbox: %v", err)
	}
	cliMsgs := parseFleetInboxJSON(buf.Bytes(), "mac-work")
	if len(cliMsgs) != 3 {
		t.Fatalf("expected 3 messages from CLI JSON peek, got %d (%s)", len(cliMsgs), buf.String())
	}
	// Newest message (third unread msg) MUST still be unread!
	if cliMsgs[0].Text != "third unread msg" || cliMsgs[0].Read {
		t.Fatalf("newest message should be unread 'third unread msg', got %+v", cliMsgs[0])
	}
	// Confirm beta still receives it on normal inbox call.
	betaRep2 := f.c.Handle(map[string]any{"op": "inbox", "agent": "beta", "session": tokBeta})
	betaMsgs2, _ := betaRep2["messages"].([]*Message)
	if len(betaMsgs2) != 1 || betaMsgs2[0].Text != "third unread msg" {
		t.Fatalf("beta lost unread message after CLI peek: %v", betaMsgs2)
	}
}

func TestTuiInboxListDrawerFiltersAndAlerts(t *testing.T) {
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
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC).Unix()

	// 1. Remote script includes non-destructive inbox peek and NDJSON alerts converter.
	script := buildFleetRemoteScript(7*86400, "agent", "", false)
	for _, want := range []string{
		`agent-coord inbox --peek --everyone --all --json`,
		`agent-coord alerts --since '7d' --json`,
		`_ac_ndj()`,
		`"inbox":%s,"alerts":%s`,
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
	msgs := parseFleetInboxJSON(p.Inbox, "mac@lin-box-a.ts.net")
	if len(msgs) != 1 || msgs[0].Host != "lin-box-a" || msgs[0].Read {
		t.Fatalf("unexpected parsed fleet inbox: %+v", msgs)
	}
	als := parseFleetAlertsJSON(p.Alerts, p.Status, "mac@lin-box-a.ts.net")
	// Active L9 deduplicates against matching raised history entry -> 2 alerts total (1 active + 1 cleared).
	if len(als) != 2 || !als[0].Active || als[0].Host != "lin-box-a" || als[1].Event != "alert-cleared" {
		t.Fatalf("unexpected parsed fleet alerts: %+v", als)
	}

	// Legacy peer with null inbox/alerts parses cleanly with zero error.
	legacy, err := parseFleetRemotePayload([]byte(`{"status":null,"inbox":null,"alerts":null}`))
	if err != nil {
		t.Fatalf("legacy payload failed: %v", err)
	}
	if len(parseFleetInboxJSON(legacy.Inbox, "old-host")) != 0 {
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
	callFn = func(req map[string]any, _ string, _ float64, _ bool) (map[string]any, error) {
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
	callFn = func(req map[string]any, _ string, _ float64, _ bool) (map[string]any, error) {
		return nil, errors.New("daemon unreachable")
	}
	_, ierr, _, aerr := collectLocalInboxAndAlerts(7*86400, nil, now)
	if !strings.Contains(ierr, "daemon unreachable") || !strings.Contains(aerr, "daemon unreachable") {
		t.Fatalf("expected daemon error in both inboxErr (%q) and alertsErr (%q)", ierr, aerr)
	}
	// Also when inbox peek succeeds but fallback status fails.
	callFn = func(req map[string]any, _ string, _ float64, _ bool) (map[string]any, error) {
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

	// 5. Single-agent `inbox --peek` must NOT mutate c.State.Agents / agents.json.
	f := newFixture(t)
	f.c.Handle(map[string]any{"op": "send", "agent": "alpha", "to": "ghost-observer", "text": "hello ghost"})
	rep := f.c.Handle(map[string]any{"op": "inbox", "agent": "ghost-observer", "cwd": "/tmp/ghost", "peek": true})
	if rep["error"] != nil {
		t.Fatalf("single-agent peek failed: %v", rep["error"])
	}
	if _, recorded := f.c.State.Agents["ghost-observer"]; recorded {
		t.Fatalf("single-agent inbox --peek MUST NOT record agent in c.State.Agents")
	}
	if f.c.State.Read["ghost-observer"] != 0 {
		t.Fatalf("single-agent inbox --peek MUST NOT advance Read cursor, got %d", f.c.State.Read["ghost-observer"])
	}
	if msgs, _ := rep["messages"].([]*Message); len(msgs) != 1 || msgs[0].Text != "hello ghost" {
		t.Fatalf("single-agent peek returned unexpected messages: %v", rep["messages"])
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
