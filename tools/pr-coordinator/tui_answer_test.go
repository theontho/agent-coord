package prcoord

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

func assertModalBoxBorders(t *testing.T, label, frame string) {
	t.Helper()
	plain := stripANSI(frame)
	lines := strings.Split(plain, "\n")
	topCol := -1
	botCol := -1
	for i, l := range lines {
		rs := []rune(l)
		for idx, r := range rs {
			if r == '╭' && idx > 0 {
				topCol = idx
				if rs[len(rs)-1] != '╮' {
					// Centered modal: verify matching ╮ exists on same line.
					if !strings.ContainsRune(l, '╮') {
						t.Errorf("%s line %d: modal top border missing ╮: %q", label, i+1, l)
					}
				}
				break
			}
			if r == '╰' && idx > 0 {
				botCol = idx
				if !strings.ContainsRune(l, '╯') {
					t.Errorf("%s line %d: modal bottom border missing ╯: %q", label, i+1, l)
				}
				break
			}
		}
		if strings.HasPrefix(l, "╭") && !strings.HasSuffix(l, "╮") {
			t.Errorf("%s line %d: full-width top border misaligned: %q", label, i+1, l)
		}
		if strings.HasPrefix(l, "│") && !strings.HasSuffix(l, "│") {
			t.Errorf("%s line %d: full-width body border misaligned: %q", label, i+1, l)
		}
		if strings.HasPrefix(l, "╰") && !strings.HasSuffix(l, "╯") {
			t.Errorf("%s line %d: full-width bottom border misaligned: %q", label, i+1, l)
		}
	}
	if topCol >= 0 && botCol >= 0 && topCol != botCol {
		t.Errorf("%s: modal left border shifted between top (%d) and bottom (%d)", label, topCol, botCol)
	}
}

func TestTuiAnswerEndToEndEventsAndKeyIsolation(t *testing.T) {
	c, _ := buildRichTuiFixture(t)

	// 1. Open 5:Events and press 'a' to open the Answer Modal (verify modal renders question + default + blocks).
	rOpen := c.Invoke("tui", "--tab", "events", "--offline", "--dump", "120x36", "--keys", "a")
	if rOpen.Code != 0 {
		t.Fatalf("tui open answer modal failed: code=%d stderr=%q", rOpen.Code, rOpen.Stderr)
	}
	openFrame := strings.TrimSuffix(rOpen.Stdout, "\n")
	assertFrameGeometry(t, "events open answer modal", openFrame, 120, 36)
	assertModalBoxBorders(t, "events open answer modal", openFrame)
	for _, want := range []string{
		"Answer Owner Ask · Q1",
		"Approve $142.50 budget override for alice@acme-corp.com?",
		"PR #101 merge",
		"skip cloud run",
	} {
		if !strings.Contains(openFrame, want) {
			t.Fatalf("answer modal missing %q:\n%s", want, openFrame)
		}
	}

	// 2. End-to-end key replay: open modal, type an answer containing ALL hotkeys
	// (q, r, p, ?, 1, 2, f, s, j, k, space), press Enter, verify disk persistence + UI update.
	answerText := "yes, merge pr 1 q r p ? f s j k"
	rSubmit := c.Invoke("tui", "--tab", "events", "--offline", "--dump", "120x36", "--keys", "a"+answerText+"\r")
	if rSubmit.Code != 0 {
		t.Fatalf("tui submit answer failed: code=%d stderr=%q", rSubmit.Code, rSubmit.Stderr)
	}
	doneFrame := strings.TrimSuffix(rSubmit.Stdout, "\n")
	assertFrameGeometry(t, "events after answer submit", doneFrame, 120, 36)
	if !strings.Contains(doneFrame, "Answered Q1") {
		t.Fatalf("expected confirmation notice 'Answered Q1' in frame:\n%s", doneFrame)
	}
	if strings.Contains(doneFrame, "Answer Owner Ask") {
		t.Fatalf("modal should have closed after submitting answer:\n%s", doneFrame)
	}
	if !strings.Contains(doneFrame, "ANSWERED") {
		t.Fatalf("expected Q1 to appear as ANSWERED after submit:\n%s", doneFrame)
	}

	// Verify questions.json on disk has exact Answer + AnsweredAt.
	qs, err := state.LoadQuestions(c.DataPath("questions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(qs) < 2 {
		t.Fatalf("expected 2 questions on disk, got %d", len(qs))
	}
	if qs[0].Answer != answerText {
		t.Fatalf("questions.json Q1 Answer = %q, want %q", qs[0].Answer, answerText)
	}
	if qs[0].AnsweredAt != "2026-12-14 12:00" {
		t.Fatalf("questions.json Q1 AnsweredAt = %q, want %q", qs[0].AnsweredAt, "2026-12-14 12:00")
	}
	// Existing Q2 must remain untouched.
	if qs[1].Answer != "yes" || qs[1].AnsweredAt != "2026-12-14 10:05" {
		t.Fatalf("questions.json Q2 unexpectedly changed: %+v", qs[1])
	}
}

func TestTuiAnswerFromOverviewOffline(t *testing.T) {
	c, _ := buildRichTuiFixture(t)

	// Verify Overview shows a:answer hint before answering.
	rInit := c.Invoke("tui", "--tab", "overview", "--offline", "--dump", "120x36")
	if rInit.Code != 0 {
		t.Fatalf("overview dump failed: code=%d stderr=%q", rInit.Code, rInit.Stderr)
	}
	if !strings.Contains(rInit.Stdout, "a:answer") {
		t.Fatalf("expected a:answer hint on Overview when open asks exist:\n%s", rInit.Stdout)
	}

	// Press 'a' on Overview, type reply, press Enter — works cleanly even with --offline.
	rAns := c.Invoke("tui", "--tab", "overview", "--offline", "--dump", "120x36", "--keys", "aapproved offline\r")
	if rAns.Code != 0 {
		t.Fatalf("overview answer failed: code=%d stderr=%q", rAns.Code, rAns.Stderr)
	}
	frame := strings.TrimSuffix(rAns.Stdout, "\n")
	assertFrameGeometry(t, "overview after answer", frame, 120, 36)
	if !strings.Contains(frame, "Answered Q1") {
		t.Fatalf("expected Answered Q1 notice on Overview:\n%s", frame)
	}
	if !strings.Contains(frame, "0 owner · 1 agent") {
		t.Fatalf("expected Pending Asks count to update to '0 owner · 1 agent':\n%s", frame)
	}

	qs, err := state.LoadQuestions(c.DataPath("questions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if qs[0].Answer != "approved offline" {
		t.Fatalf("questions.json Q1 Answer = %q, want %q", qs[0].Answer, "approved offline")
	}
}

func TestTuiAnswerAgentQuestionVsOwnerQuestion(t *testing.T) {
	c, _ := buildRichTuiFixture(t)

	// On 5:Events, row 0 is owner ask Q1, row 1 is agent ask aq-1.
	// Press 'j' to select aq-1, then Enter (testing Enter entry point!) to open modal,
	// type reply, and press Enter to submit.
	r := c.Invoke("tui", "--tab", "events", "--offline", "--dump", "120x36", "--keys", "j\rrebase onto main\r")
	if r.Code != 0 {
		t.Fatalf("agent question answer failed: code=%d stderr=%q", r.Code, r.Stderr)
	}
	frame := strings.TrimSuffix(r.Stdout, "\n")
	assertFrameGeometry(t, "events after agent answer", frame, 120, 36)
	if !strings.Contains(frame, "Answered aq-1") {
		t.Fatalf("expected confirmation 'Answered aq-1':\n%s", frame)
	}

	// agent_questions.json must be updated.
	aqs, err := state.LoadQuestions(c.DataPath("agent_questions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(aqs) != 1 || aqs[0].Answer != "rebase onto main" || aqs[0].AnsweredAt != "2026-12-14 12:00" {
		t.Fatalf("agent_questions.json unexpected: %+v", aqs)
	}

	// questions.json Q1 must still be unanswered.
	qs, err := state.LoadQuestions(c.DataPath("questions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if qs[0].Answer != "" {
		t.Fatalf("owner question Q1 should remain open when answering agent question, got %q", qs[0].Answer)
	}
}

func TestTuiAnswerEditingTabPrefillBackspaceCtrlUEscCancel(t *testing.T) {
	c, proj := buildRichTuiFixture(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	origBytes, err := os.ReadFile(c.DataPath("questions.json"))
	if err != nil {
		t.Fatal(err)
	}

	m := newTuiModel(proj, false, []string{proj.Name}, tuiFlags{tab: "events", offline: true})
	m.snap = tuiLoadLocalSnapshot(proj, false, now)

	// Open modal for Q1 (Default: "skip cloud run").
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'a'})
	if !m.answer.open || m.answer.questionID != "1" {
		t.Fatalf("expected Q1 modal open, got %+v", m.answer)
	}

	// Tab prefills Default value.
	m.handleKey(tuiKeyEvent{kind: keyTab})
	if got := string(m.answer.input); got != "skip cloud run" {
		t.Fatalf("Tab prefill = %q, want %q", got, "skip cloud run")
	}

	// Backspace deletes last rune ('n'), then insert UTF-8 + move cursor Left/Home/End/Delete.
	m.handleKey(tuiKeyEvent{kind: keyBackspace})
	if got := string(m.answer.input); got != "skip cloud ru" {
		t.Fatalf("after Backspace = %q, want %q", got, "skip cloud ru")
	}
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'n'})
	m.handleKey(tuiKeyEvent{kind: keyLeft})
	m.handleKey(tuiKeyEvent{kind: keyLeft})
	m.handleKey(tuiKeyEvent{kind: keyLeft})
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: '🚀'})
	if got := string(m.answer.input); got != "skip cloud 🚀run" {
		t.Fatalf("after Left+insert = %q, want %q", got, "skip cloud 🚀run")
	}
	m.handleKey(tuiKeyEvent{kind: keyHome})
	m.handleKey(tuiKeyEvent{kind: keyDelete})
	if got := string(m.answer.input); got != "kip cloud 🚀run" {
		t.Fatalf("after Home+Delete = %q, want %q", got, "kip cloud 🚀run")
	}
	m.handleKey(tuiKeyEvent{kind: keyEnd})
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: '!'})
	if got := string(m.answer.input); got != "kip cloud 🚀run!" {
		t.Fatalf("after End+insert = %q, want %q", got, "kip cloud 🚀run!")
	}

	// Ctrl+U clears the entire input.
	m.handleKey(tuiKeyEvent{kind: keyCtrlU})
	if len(m.answer.input) != 0 || m.answer.cursor != 0 {
		t.Fatalf("after Ctrl+U expected empty input, got %q cursor=%d", string(m.answer.input), m.answer.cursor)
	}

	// Verify hotkeys type into input instead of quitting or switching tabs.
	for _, ev := range tuiDecodeKeys("q12345rp?") {
		m.handleKey(ev)
	}
	if m.quit || m.showHelp || m.privacy != 0 || m.tab != tuiTabEvents {
		t.Fatalf("modal leaked hotkeys: quit=%v help=%v priv=%d tab=%v", m.quit, m.showHelp, m.privacy, m.tab)
	}
	if got := string(m.answer.input); got != "q12345rp?" {
		t.Fatalf("typed hotkeys = %q, want %q", got, "q12345rp?")
	}

	// Esc cancels without saving; disk file must be byte-for-byte identical!
	m.handleKey(tuiKeyEvent{kind: keyEsc})
	if m.answer.open {
		t.Fatal("expected Esc to close modal")
	}
	if m.notice != "cancelled" {
		t.Fatalf("expected cancelled notice, got %q", m.notice)
	}
	afterBytes, err := os.ReadFile(c.DataPath("questions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(afterBytes) != string(origBytes) {
		t.Fatalf("Esc cancel mutated questions.json:\ngot:  %s\nwant: %s", string(afterBytes), string(origBytes))
	}
}

func TestTuiAnswerBlankRejectedAndErrorPreservesInput(t *testing.T) {
	c, proj := buildRichTuiFixture(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	origBytes, err := os.ReadFile(c.DataPath("questions.json"))
	if err != nil {
		t.Fatal(err)
	}

	m := newTuiModel(proj, false, []string{proj.Name}, tuiFlags{tab: "events", offline: true})
	m.snap = tuiLoadLocalSnapshot(proj, false, now)

	// Open modal and hit Enter with empty input.
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'a'})
	m.handleKey(tuiKeyEvent{kind: keyEnter})
	if !m.answer.open || !strings.Contains(m.answer.errMsg, "cannot be blank") {
		t.Fatalf("expected inline blank validation error, open=%v err=%q", m.answer.open, m.answer.errMsg)
	}
	frame := stripANSI(m.renderFrame(100, 28, false))
	assertFrameGeometry(t, "blank validation modal", frame, 100, 28)
	if !strings.Contains(frame, "Answer cannot be blank") {
		t.Fatalf("expected blank validation message rendered in modal:\n%s", frame)
	}

	// Whitespace-only input must also be rejected.
	for _, ev := range tuiDecodeKeys("   \r") {
		m.handleKey(ev)
	}
	if !m.answer.open || !strings.Contains(m.answer.errMsg, "cannot be blank") {
		t.Fatalf("expected whitespace-only answer rejected, open=%v err=%q", m.answer.open, m.answer.errMsg)
	}
	afterBytes, err := os.ReadFile(c.DataPath("questions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(afterBytes) != string(origBytes) {
		t.Fatal("blank/whitespace submission must not modify questions.json")
	}

	// Concurrent answer on disk: save failure must show error honestly WITHOUT losing user's typed text.
	if err := tuiSaveQuestionAnswer(proj.Name, c.Data, false, "1", "answered via web", now); err != nil {
		t.Fatal(err)
	}
	m.handleKey(tuiKeyEvent{kind: keyCtrlU})
	for _, ev := range tuiDecodeKeys("my careful reply\r") {
		m.handleKey(ev)
	}
	if !m.answer.open {
		t.Fatal("modal should stay open when save fails")
	}
	if !strings.Contains(m.answer.errMsg, "already answered") {
		t.Fatalf("expected honest already-answered error, got %q", m.answer.errMsg)
	}
	if got := string(m.answer.input); got != "my careful reply" {
		t.Fatalf("save error must preserve typed text, got %q", got)
	}

	// When noConfig / no dataDir: answering is disabled with clear explanation.
	emptyProj, err := NewProject("unconfigured", ProjectOpts{ReadConfig: false})
	if err != nil {
		t.Fatal(err)
	}
	emptyProj.Data = ""
	noCfgModel := newTuiModel(emptyProj, true, nil, tuiFlags{tab: "overview"})
	noCfgModel.snap = tuiLoadLocalSnapshot(emptyProj, true, now)
	noCfgModel.handleKey(tuiKeyEvent{kind: keyChar, ch: 'a'})
	if noCfgModel.answer.open {
		t.Fatal("modal must not open when noConfig is true")
	}
	if !strings.Contains(noCfgModel.notice, "no project data directory") {
		t.Fatalf("expected no-config explanation notice, got %q", noCfgModel.notice)
	}
}

func TestTuiAnswerMouseEntryPoints(t *testing.T) {
	_, proj := buildRichTuiFixture(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	// 1. Clicking an open ask row in Pending Asks on 1:Overview opens the modal for that exact ask.
	m := newTuiModel(proj, false, []string{proj.Name}, tuiFlags{tab: "overview", offline: true})
	m.devBar = ""
	m.snap = tuiLoadLocalSnapshot(proj, false, now)
	_ = m.renderFrame(120, 36, false)
	if len(m.layout.overviewAsks) < 2 {
		t.Fatalf("expected clickable ask hit zones on Overview, got %+v", m.layout.overviewAsks)
	}
	// Click the agent ask zone specifically.
	var agentZone *tuiAskHitZone
	for i := range m.layout.overviewAsks {
		if m.layout.overviewAsks[i].target.isAgent {
			agentZone = &m.layout.overviewAsks[i]
			break
		}
	}
	if agentZone == nil {
		t.Fatalf("expected clickable agent ask zone on Overview: %+v", m.layout.overviewAsks)
	}
	m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: agentZone.col.start + 2, mouseRow: agentZone.row})
	if !m.answer.open || !m.answer.isAgent || m.answer.questionID != "aq-1" {
		t.Fatalf("clicking agent ask row should open aq-1 modal, got %+v", m.answer)
	}
	// Right-click closes modal.
	m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 2, mouseCol: 10, mouseRow: 10})
	if m.answer.open {
		t.Fatal("right-click should cancel answer modal")
	}

	// 2. On 5:Events, opening detail drawer with Space shows [a: answer], and clicking it opens the modal.
	m.tab = tuiTabEvents
	m.cursor[tuiTabEvents] = 0
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: ' '})
	evFrame := stripANSI(m.renderFrame(120, 36, false))
	assertFrameGeometry(t, "events drawer with answer prompt", evFrame, 120, 36)
	if !strings.Contains(evFrame, "[a: answer]") {
		t.Fatalf("expected [a: answer] prompt in Events detail drawer:\n%s", evFrame)
	}
	if m.layout.detailAnswerRow <= 0 {
		t.Fatal("expected detailAnswerRow hit zone populated")
	}
	m.handleKey(tuiKeyEvent{
		kind:     keyMouse,
		mouseBtn: 0,
		mouseCol: m.layout.detailAnswerSpan.start + 1,
		mouseRow: m.layout.detailAnswerRow,
	})
	if !m.answer.open || m.answer.isAgent || m.answer.questionID != "1" {
		t.Fatalf("clicking [a: answer] should open Q1 modal, got %+v", m.answer)
	}
}

func TestTuiAnswerModalGeometryPrivacyAndLongScroll(t *testing.T) {
	c, proj := buildRichTuiFixture(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	// Add a very long question to test wrapping & scrolling.
	longQ := strings.Repeat("Should we proceed with deploying the canary to gpu-box-01.ts.net for alice@acme-corp.com with $142.50 cap? ", 8)
	if err := state.SaveQuestions(c.DataPath("questions.json"), []state.Question{
		{ID: state.NumberID(1), PR: "#101", Question: longQ, Default: "wait for alice@acme-corp.com", Blocks: "PR #101 merge on gpu-box-01.ts.net", Asked: "2026-12-14T11:30:00Z"},
	}); err != nil {
		t.Fatal(err)
	}

	m := newTuiModel(proj, false, []string{proj.Name}, tuiFlags{tab: "events", offline: true})
	m.snap = tuiLoadLocalSnapshot(proj, false, now)
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'a'})

	// Type a long answer including CJK + secret email/money to verify horizontal scroll & privacy redaction.
	typed := "Proceed on gpu-box-01.ts.net for alice@acme-corp.com with $142.50 budget and 日本語テスト confirmation"
	for _, r := range typed {
		m.handleKey(tuiKeyEvent{kind: keyChar, ch: r})
	}

	viewports := [][2]int{
		{36, 20},
		{44, 24},
		{100, 28},
		{140, 36},
	}
	for _, vp := range viewports {
		w, h := vp[0], vp[1]
		for _, useColor := range []bool{false, true} {
			for _, priv := range []int{0, 1, 2} {
				m.privacy = priv
				frame := m.renderFrame(w, h, useColor)
				label := fmt.Sprintf("modal %dx%d color=%v priv=%d", w, h, useColor, priv)
				assertFrameGeometry(t, label, frame, w, h)
				assertModalBoxBorders(t, label, frame)

				plain := stripANSI(frame)
				if priv >= 1 {
					for _, secret := range []string{"alice@acme-corp.com", "gpu-box-01.ts.net"} {
						if strings.Contains(plain, secret) {
							t.Errorf("%s leaked %q:\n%s", label, secret, plain)
						}
					}
				}
				if priv >= 2 {
					for _, secret := range []string{"$142.50", "Should we proceed", "wait for", "日本語テスト"} {
						if strings.Contains(plain, secret) {
							t.Errorf("%s leaked %q:\n%s", label, secret, plain)
						}
					}
				}
			}
		}
	}

	// Verify live modal state was NOT mutated by privacy rendering.
	if string(m.answer.input) != typed {
		t.Fatalf("privacy rendering mutated live modal input: got %q", string(m.answer.input))
	}
	if m.answer.defVal != "wait for alice@acme-corp.com" {
		t.Fatalf("privacy rendering mutated live modal defVal: got %q", m.answer.defVal)
	}

	// Verify scrolling long question works with Down/Up keys on narrow 44x24.
	m.privacy = 0
	m.renderFrame(44, 24, false)
	m.handleKey(tuiKeyEvent{kind: keyDown})
	m.handleKey(tuiKeyEvent{kind: keyDown})
	frameScrolled := stripANSI(m.renderFrame(44, 24, false))
	assertFrameGeometry(t, "scrolled modal 44x24", frameScrolled, 44, 24)
	if m.answer.qScroll == 0 {
		t.Fatal("expected Down key to scroll long question on 44x24")
	}
}

func TestTuiDecodeEditingKeysAndUnknownCSI(t *testing.T) {
	t.Parallel()
	evs := tuiDecodeKeys("\x7f\x08\x15\x01\x05\x0b\x17\x1b[3~\x1b[1~\x1b[4~\x1bOH\x1bOF\x1b[1;5C\x1bOP\x1bOQok")
	want := []tuiKey{
		keyBackspace, keyBackspace, keyCtrlU, keyCtrlA, keyCtrlE, keyCtrlK, keyCtrlW,
		keyDelete, keyHome, keyEnd, keyHome, keyEnd,
		keyChar, keyChar,
	}
	if len(evs) != len(want) {
		t.Fatalf("got %d events (%+v), want %d (%+v)", len(evs), evs, len(want), want)
	}
	for i, w := range want {
		if evs[i].kind != w {
			t.Errorf("event[%d] = %v, want %v", i, evs[i].kind, w)
		}
	}
	if evs[len(evs)-2].ch != 'o' || evs[len(evs)-1].ch != 'k' {
		t.Fatalf("expected trailing 'ok' after ignored CSI/SS3, got %+v", evs[len(evs)-2:])
	}
}

func TestTuiAnswerCopilotReviewRegressions(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	t.Run("FormatGateBlocksIncompatibleDataDirWithoutCreatingLocks", func(t *testing.T) {
		cases := []struct {
			name       string
			formatJSON string // empty means omit format.json (format 0)
			wantSub    string
		}{
			{"format0", "", "migrate-data"},
			{"newer", fmt.Sprintf(`{"version": %d}`, dataFormatVersion+1), "newer than this pr-coord"},
			{"corrupt", "{not-json", formatFile},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				qPath := filepath.Join(dir, "questions.json")
				orig := `[{"id":1,"pr":"#101","question":"Proceed?","asked":"2026-12-14T11:30:00Z"}]`
				if err := os.WriteFile(qPath, []byte(orig), 0o644); err != nil {
					t.Fatal(err)
				}
				if tc.formatJSON != "" {
					if err := os.WriteFile(filepath.Join(dir, formatFile), []byte(tc.formatJSON), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				proj, err := NewProject("legacy", ProjectOpts{DataDir: dir, ReadConfig: false})
				if err != nil {
					t.Fatal(err)
				}
				m := newTuiModel(proj, false, []string{proj.Name}, tuiFlags{tab: "events", offline: true})
				m.snap = tuiLoadLocalSnapshot(proj, false, now)
				m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'a'})
				for _, ev := range tuiDecodeKeys("my reply\r") {
					m.handleKey(ev)
				}
				if !m.answer.open {
					t.Fatalf("modal should stay open when format gate blocks save")
				}
				if !strings.Contains(m.answer.errMsg, tc.wantSub) {
					t.Fatalf("errMsg = %q, want substring %q", m.answer.errMsg, tc.wantSub)
				}
				if got := string(m.answer.input); got != "my reply" {
					t.Fatalf("typed text lost on format error: got %q", got)
				}
				if Exists(filepath.Join(dir, "locks")) {
					t.Fatal("format gate must reject write before creating locks/")
				}
				after, err := os.ReadFile(qPath)
				if err != nil || string(after) != orig {
					t.Fatalf("questions.json was modified despite incompatible format: %q", string(after))
				}
			})
		}
	})

	t.Run("SS3FunctionKeyDoesNotCancelModalOrSwitchProject", func(t *testing.T) {
		_, proj := buildRichTuiFixture(t)
		m := newTuiModel(proj, false, []string{proj.Name, "other"}, tuiFlags{tab: "events", offline: true})
		m.snap = tuiLoadLocalSnapshot(proj, false, now)
		m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'a'})
		for _, ev := range tuiDecodeKeys("draft\x1bOP!") {
			act := m.handleKey(ev)
			if act.switchProject {
				t.Fatal("F1 (ESC O P) must not trigger project switching while composing")
			}
		}
		if !m.answer.open {
			t.Fatal("F1 (ESC O P) must not cancel answer modal")
		}
		if got := string(m.answer.input); got != "draft!" {
			t.Fatalf("input after F1 = %q, want %q", got, "draft!")
		}
	})

	t.Run("Privacy1MapsCursorOffsetAcrossRedactedToken", func(t *testing.T) {
		_, proj := buildRichTuiFixture(t)
		m := newTuiModel(proj, false, []string{proj.Name}, tuiFlags{tab: "events", offline: true, privacy: 1})
		m.snap = tuiLoadLocalSnapshot(proj, false, now)
		m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'a'})
		for _, ev := range tuiDecodeKeys("alice@acme-corp.com yes") {
			m.handleKey(ev)
		}
		// Move cursor left 3 times so it sits directly before "yes".
		for range 3 {
			m.handleKey(tuiKeyEvent{kind: keyLeft})
		}
		frame := stripANSI(m.renderFrame(120, 36, false))
		assertFrameGeometry(t, "privacy1 mapped cursor", frame, 120, 36)
		if strings.Contains(frame, "alice@acme-corp.com") {
			t.Fatalf("privacy=1 leaked email:\n%s", frame)
		}
		// Plain mode renders '|' directly before the rune at the mapped cursor position.
		if !strings.Contains(frame, "@example |yes") {
			t.Fatalf("expected mapped cursor right before 'yes' ('@example |yes'), got:\n%s", frame)
		}
	})
}
