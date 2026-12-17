package prcoord

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

const tuiAnswerMaxRunes = 4096

// tuiAskTarget uniquely identifies a question in questions.json or
// agent_questions.json.
type tuiAskTarget struct {
	isAgent    bool
	questionID string
}

// tuiAskHitZone maps a rendered screen row + column span on 1:Overview to an
// open ask so clicking it opens the answer composer directly.
type tuiAskHitZone struct {
	row    int // 1-based screen row
	col    tuiColSpan
	target tuiAskTarget
}

// tuiAnswerModal holds the interactive composer state while answering an owner
// or agent question inside `pr-coord tui`.
type tuiAnswerModal struct {
	open       bool
	isAgent    bool
	questionID string
	displayID  string
	pr         string
	agent      string
	asked      string
	blocks     string
	defVal     string
	question   string
	input      []rune
	cursor     int
	qScroll    int
	errMsg     string
}

func (ev tuiEventRow) isAsk() bool {
	return ev.Kind == "owner_ask" || ev.Kind == "agent_ask"
}

func (ev tuiEventRow) isOpenAsk() bool {
	return ev.isAsk() && ev.Answer == ""
}

func (m *tuiModel) hasOpenAsks() bool {
	return m.snap.openOwnerAsks > 0 || m.snap.openAgentAsks > 0
}

func (m *tuiModel) selectedEvent() (tuiEventRow, bool) {
	evs := m.filteredEvents()
	if len(evs) == 0 {
		return tuiEventRow{}, false
	}
	idx := min(max(0, m.cursor[tuiTabEvents]), len(evs)-1)
	return evs[idx], true
}

func (m *tuiModel) selectedOpenAsk() (tuiEventRow, bool) {
	ev, ok := m.selectedEvent()
	if !ok || !ev.isOpenAsk() {
		return tuiEventRow{}, false
	}
	return ev, true
}

func (m *tuiModel) canWriteAnswers() bool {
	return !m.noConfig && m.proj != nil && strings.TrimSpace(m.proj.Data) != ""
}

func (m *tuiModel) currentClockNow() time.Time {
	if app != nil && app.Clock != nil {
		return app.Clock.Now()
	}
	return time.Now()
}

func (m *tuiModel) openAnswerModal(q state.Question, isAgent bool) bool {
	if !m.canWriteAnswers() {
		m.notice = "cannot answer: no project data directory configured"
		return false
	}
	if q.Answer != "" {
		disp := q.ID.String()
		if !isAgent {
			disp = "Q" + disp
		}
		m.notice = disp + " is already answered"
		return false
	}
	dispID := q.ID.String()
	if !isAgent {
		dispID = "Q" + dispID
	}
	m.answer = tuiAnswerModal{
		open:       true,
		isAgent:    isAgent,
		questionID: q.ID.String(),
		displayID:  dispID,
		pr:         q.PR,
		agent:      q.Agent,
		asked:      q.Asked,
		blocks:     q.Blocks,
		defVal:     q.Default,
		question:   q.Question,
	}
	m.notice = ""
	return true
}

func (m *tuiModel) openAskByTarget(target tuiAskTarget) bool {
	list := m.snap.questions
	if target.isAgent {
		list = m.snap.agentQuestions
	}
	for _, q := range list {
		if q.ID.String() == target.questionID {
			return m.openAnswerModal(q, target.isAgent)
		}
	}
	m.notice = "question no longer open"
	return false
}

// openTopAsk opens the answer composer for the first unanswered owner ask,
// falling back to the first unanswered agent ask.
func (m *tuiModel) openTopAsk() bool {
	if !m.canWriteAnswers() {
		m.notice = "cannot answer: no project data directory configured"
		return false
	}
	for _, q := range m.snap.questions {
		if q.Answer == "" {
			return m.openAnswerModal(q, false)
		}
	}
	for _, q := range m.snap.agentQuestions {
		if q.Answer == "" {
			return m.openAnswerModal(q, true)
		}
	}
	m.notice = "no open asks to answer"
	return false
}

// triggerAnswerKey handles pressing 'a' from Overview or Events.
func (m *tuiModel) triggerAnswerKey() {
	if m.tab == tuiTabEvents {
		if ev, ok := m.selectedEvent(); ok {
			if ev.isOpenAsk() {
				m.openAskByTarget(tuiAskTarget{
					isAgent:    ev.Kind == "agent_ask",
					questionID: ev.QuestionID,
				})
				return
			}
			if ev.isAsk() {
				m.notice = ev.ID + " is already answered"
				return
			}
		}
	}
	m.openTopAsk()
}

// tuiValidateDataFormatForWrite enforces the same format compatibility gate as
// checkDataFormat without stamping format.json on read-only/empty directories.
func tuiValidateDataFormatForWrite(projectName, dataDir string) error {
	version, hasData, err := readDataFormat(dataDir)
	switch {
	case err != nil:
		return err
	case hasData && version < dataFormatVersion:
		return fmt.Errorf("%s holds data in format %d; run `pr-coord --project %s migrate-data` first", dataDir, version, cmp.Or(projectName, "default"))
	case hasData && version > dataFormatVersion:
		return fmt.Errorf("%s holds data in format %d, newer than this pr-coord (%d); update pr-coord", dataDir, version, dataFormatVersion)
	}
	return nil
}

// tuiSaveQuestionAnswer atomically records answer for qid in dataDir's
// questions.json (isAgent=false) or agent_questions.json (isAgent=true) under
// the same per-file lock used by `pr-coord answer` and the web dashboard.
func tuiSaveQuestionAnswer(projectName, dataDir string, isAgent bool, qid, answer string, now time.Time) error {
	answer = strings.TrimSpace(answer)
	if answer == "" {
		return errors.New("answer cannot be blank")
	}
	if strings.TrimSpace(dataDir) == "" {
		return errors.New("no project data directory configured")
	}
	if err := tuiValidateDataFormatForWrite(projectName, dataDir); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "locks"), 0o700); err != nil {
		return err
	}
	var notFound, alreadyAnswered bool
	err := updateQuestionsInDir(dataDir, isAgent, func(rows []state.Question) ([]state.Question, bool) {
		for i := range rows {
			if rows[i].ID.String() == qid {
				if rows[i].Answer != "" {
					alreadyAnswered = true
					return rows, false
				}
				rows[i].Answer = answer
				rows[i].AnsweredAt = Strftime("%Y-%m-%d %H:%M", now)
				return rows, true
			}
		}
		notFound = true
		return rows, false
	})
	if err != nil {
		return err
	}
	if alreadyAnswered {
		return fmt.Errorf("question %s is already answered", qid)
	}
	if notFound {
		return fmt.Errorf("question %s not found", qid)
	}
	return nil
}

func (m *tuiModel) reloadLocalPreservingIssues(now time.Time) {
	prevIssues := m.snap.issues
	prevSource := m.snap.issuesSource
	prevErr := m.snap.issuesErr
	prevLoaded := m.snap.issuesLoaded
	prevViewer := m.snap.issuesViewer
	m.snap = tuiLoadLocalSnapshot(m.proj, m.noConfig, now)
	if prevLoaded || prevSource == "loading" || prevSource == "github" || prevSource == "error" {
		m.snap.issues = prevIssues
		m.snap.issuesSource = prevSource
		m.snap.issuesErr = prevErr
		m.snap.issuesLoaded = prevLoaded
		m.snap.issuesViewer = prevViewer
	}
	if m.tab == tuiTabEvents {
		m.clampCursor(tuiTabEvents, len(m.filteredEvents()))
	}
}

func (m *tuiModel) submitAnswer() {
	trimmed := strings.TrimSpace(string(m.answer.input))
	if trimmed == "" {
		if m.answer.defVal != "" {
			m.answer.errMsg = "Answer cannot be blank (type a reply or press Tab for default)"
		} else {
			m.answer.errMsg = "Answer cannot be blank"
		}
		return
	}
	if !m.canWriteAnswers() {
		m.answer.errMsg = "Cannot save: no project data directory configured"
		return
	}
	now := m.currentClockNow()
	if err := tuiSaveQuestionAnswer(m.proj.Name, m.proj.Data, m.answer.isAgent, m.answer.questionID, trimmed, now); err != nil {
		m.answer.errMsg = "Save failed: " + err.Error()
		return
	}
	dispID := m.answer.displayID
	m.answer = tuiAnswerModal{}
	m.reloadLocalPreservingIssues(now)
	m.notice = "Answered " + dispID
}

// handleAnswerKey isolates all keyboard input while the answer composer modal
// is open so hotkeys (q, 1-5, p, r, j/k, ?, etc.) type directly into the reply.
func (m *tuiModel) handleAnswerKey(ev tuiKeyEvent) tuiKeyAction {
	var act tuiKeyAction
	switch ev.kind {
	case keyEsc:
		m.answer = tuiAnswerModal{}
		m.notice = "cancelled"
	case keyEnter:
		m.submitAnswer()
	case keyTab:
		if m.answer.defVal != "" {
			m.answer.input = []rune(m.answer.defVal)
			m.answer.cursor = len(m.answer.input)
			m.answer.errMsg = ""
		} else {
			m.answer.errMsg = "No default answer defined for this question"
		}
	case keyBackspace:
		if m.answer.cursor > 0 && m.answer.cursor <= len(m.answer.input) {
			m.answer.input = append(m.answer.input[:m.answer.cursor-1], m.answer.input[m.answer.cursor:]...)
			m.answer.cursor--
			m.answer.errMsg = ""
		}
	case keyDelete:
		if m.answer.cursor >= 0 && m.answer.cursor < len(m.answer.input) {
			m.answer.input = append(m.answer.input[:m.answer.cursor], m.answer.input[m.answer.cursor+1:]...)
			m.answer.errMsg = ""
		}
	case keyCtrlU:
		m.answer.input = nil
		m.answer.cursor = 0
		m.answer.errMsg = ""
	case keyCtrlK:
		if m.answer.cursor < len(m.answer.input) {
			m.answer.input = m.answer.input[:m.answer.cursor]
			m.answer.errMsg = ""
		}
	case keyCtrlW:
		if m.answer.cursor > 0 {
			i := m.answer.cursor
			for i > 0 && unicode.IsSpace(m.answer.input[i-1]) {
				i--
			}
			for i > 0 && !unicode.IsSpace(m.answer.input[i-1]) {
				i--
			}
			m.answer.input = append(m.answer.input[:i], m.answer.input[m.answer.cursor:]...)
			m.answer.cursor = i
			m.answer.errMsg = ""
		}
	case keyLeft:
		if m.answer.cursor > 0 {
			m.answer.cursor--
		}
	case keyRight:
		if m.answer.cursor < len(m.answer.input) {
			m.answer.cursor++
		}
	case keyHome, keyCtrlA:
		m.answer.cursor = 0
	case keyEnd, keyCtrlE:
		m.answer.cursor = len(m.answer.input)
	case keyUp:
		m.answer.qScroll = max(0, m.answer.qScroll-1)
	case keyDown:
		m.answer.qScroll++
	case keyPgUp:
		m.answer.qScroll = max(0, m.answer.qScroll-4)
	case keyPgDn:
		m.answer.qScroll += 4
	case keyChar:
		if unicode.IsControl(ev.ch) {
			return act
		}
		if len(m.answer.input) >= tuiAnswerMaxRunes {
			m.answer.errMsg = fmt.Sprintf("Answer limit reached (%d characters)", tuiAnswerMaxRunes)
			return act
		}
		if m.answer.cursor < 0 {
			m.answer.cursor = 0
		}
		if m.answer.cursor > len(m.answer.input) {
			m.answer.cursor = len(m.answer.input)
		}
		m.answer.input = slices.Insert(m.answer.input, m.answer.cursor, ev.ch)
		m.answer.cursor++
		m.answer.errMsg = ""
	}
	return act
}

func (m *tuiModel) handleAnswerMouse(ev tuiKeyEvent) tuiKeyAction {
	var act tuiKeyAction
	if ev.mouseRelease {
		return act
	}
	btn := ev.mouseBtn
	if btn&64 != 0 {
		if (btn & 1) == 0 {
			m.answer.qScroll = max(0, m.answer.qScroll-2)
		} else {
			m.answer.qScroll += 2
		}
		return act
	}
	if btn&32 != 0 {
		return act
	}
	// Right-click cancels modal without saving.
	if (btn & 3) == 2 {
		m.answer = tuiAnswerModal{}
		m.notice = "cancelled"
	}
	return act
}

// renderAnswerModal renders the interactive Answer Question composer centered
// in the available body region (full-width on narrow screens) while respecting
// --privacy 1|2 redaction without mutating m.answer.
func (m *tuiModel) renderAnswerModal(width, bodyH int, redactor *tuiPrivacyRedactor, pal tuiPalette) ([]string, string) {
	dispID := m.answer.displayID
	dispPR := m.answer.pr
	dispAgent := m.answer.agent
	dispQuestion := m.answer.question
	dispDefault := m.answer.defVal
	dispBlocks := m.answer.blocks
	dispErr := m.answer.errMsg
	dispInput := m.answer.input
	dispCursor := m.answer.cursor

	if redactor != nil {
		dispID = redactor.scrubText(dispID)
		dispPR = redactor.scrubText(dispPR)
		dispAgent = redactor.agent(dispAgent)
		dispQuestion = redactor.redactFreeText(dispQuestion)
		dispDefault = redactor.redactFreeText(dispDefault)
		dispBlocks = redactor.redactFreeText(dispBlocks)
		dispErr = redactor.scrubText(dispErr)
		if m.privacy >= 2 {
			masked := make([]rune, len(dispInput))
			for i := range masked {
				masked[i] = '•'
			}
			dispInput = masked
		} else if len(dispInput) > 0 {
			scrubbed, mappedCur := redactor.scrubTextWithCursor(string(dispInput), dispCursor)
			dispInput = []rune(scrubbed)
			dispCursor = mappedCur
		}
	}

	dispID = tuiSanitizeText(dispID)
	dispPR = tuiSanitizeText(dispPR)
	dispAgent = tuiSanitizeText(dispAgent)
	dispQuestion = tuiSanitizeText(dispQuestion)
	dispDefault = tuiSanitizeText(dispDefault)
	dispBlocks = tuiSanitizeText(dispBlocks)
	dispErr = tuiSanitizeText(dispErr)

	modalW := width
	leftPad := 0
	if width >= 60 {
		modalW = min(width-4, 92)
		leftPad = (width - modalW) / 2
	}
	innerW := max(16, modalW-2)
	innerH := max(4, bodyH-2)
	compact := modalW < 56

	// Title & right note.
	var title, rightNote string
	if m.answer.isAgent {
		if compact {
			title = "Answer Agent " + dispID
			rightNote = "agent_questions"
		} else {
			title = "Answer Agent Ask · " + dispID
			rightNote = "agent_questions.json"
		}
	} else {
		if compact {
			title = "Answer " + dispID
			rightNote = "questions.json"
		} else {
			title = "Answer Owner Ask · " + dispID
			rightNote = "questions.json"
		}
	}

	// Metadata lines.
	age := tuiAgeFromString(m.answer.asked, m.frameNow())
	var metaParts []string
	if m.answer.isAgent {
		metaParts = append(metaParts, pal.cyan+pal.bold+"AGENT-Q"+pal.reset)
	} else {
		metaParts = append(metaParts, pal.yellow+pal.bold+"OWNER-ASK"+pal.reset)
	}
	if dispAgent != "" {
		if compact {
			metaParts = append(metaParts, pal.cyan+truncateRunes(dispAgent, 12)+pal.reset)
		} else {
			metaParts = append(metaParts, pal.dim+"Agent:"+pal.reset+" "+pal.cyan+dispAgent+pal.reset)
		}
	}
	if dispPR != "" {
		if compact {
			metaParts = append(metaParts, pal.cyan+dispPR+pal.reset)
		} else {
			metaParts = append(metaParts, pal.dim+"PR:"+pal.reset+" "+pal.cyan+dispPR+pal.reset)
		}
	}
	if compact {
		metaParts = append(metaParts, pal.dim+age+pal.reset)
	} else {
		metaParts = append(metaParts, pal.dim+"Age:"+pal.reset+" "+age)
	}

	var metaLines []string
	metaLines = append(metaLines, " "+strings.Join(metaParts, "  "))
	if dispBlocks != "" && innerH >= 8 {
		metaLines = append(metaLines, " "+pal.dim+"Blocks:"+pal.reset+" "+truncateRunes(dispBlocks, max(10, innerW-10)))
	}
	if dispDefault != "" && innerH >= 7 {
		if compact {
			metaLines = append(metaLines, " "+pal.dim+"Default:"+pal.reset+" "+truncateRunes(dispDefault, max(8, innerW-17))+" "+pal.cyan+"(Tab)"+pal.reset)
		} else {
			metaLines = append(metaLines, " "+pal.dim+"Default:"+pal.reset+" "+truncateRunes(dispDefault, max(10, innerW-27))+"  "+pal.cyan+"(Tab to prefill)"+pal.reset)
		}
	}

	// Determine vertical budget for question text vs fixed chrome.
	showRules := innerH >= 9
	showHintLine := dispErr != "" || innerH >= 6
	fixedLines := len(metaLines) + 1 // meta + input field
	if showRules {
		fixedLines += 2 // Question rule + Your Answer rule
	}
	if showHintLine {
		fixedLines++ // error or action hint
	}
	qMaxH := max(1, innerH-fixedLines)

	// Full untruncated word-wrapped question text (scrollable when longer than qMaxH).
	qWrapped := tuiWrapText(cmp.Or(dispQuestion, "(no question text)"), max(10, innerW-2), 0)
	maxQScroll := max(0, len(qWrapped)-qMaxH)
	if m.answer.qScroll < 0 {
		m.answer.qScroll = 0
	} else if m.answer.qScroll > maxQScroll {
		m.answer.qScroll = maxQScroll
	}
	qStart := m.answer.qScroll
	qEnd := min(len(qWrapped), qStart+qMaxH)
	scrollHint := ""
	if len(qWrapped) > qMaxH {
		scrollHint = fmt.Sprintf("↕ %d-%d/%d", qStart+1, qEnd, len(qWrapped))
	}

	var modalBody []string
	modalBody = append(modalBody, metaLines...)
	if showRules {
		modalBody = append(modalBody, " "+tuiSectionRule("Question", scrollHint, max(10, innerW-2), pal.color))
	}
	for i := qStart; i < qEnd; i++ {
		modalBody = append(modalBody, " "+qWrapped[i])
	}

	if showRules {
		ansRight := "Enter: submit · Esc: cancel"
		if compact {
			ansRight = "↵:send Esc:cancel"
		}
		modalBody = append(modalBody, " "+tuiSectionRule("Your Answer", ansRight, max(10, innerW-2), pal.color))
	}

	placeholder := "Type your answer..."
	if dispDefault != "" {
		if compact {
			placeholder = "Reply or Tab..."
		} else {
			placeholder = "Type your answer (or press Tab for default)..."
		}
	}
	fieldW := max(8, innerW-5)
	renderedField := tuiRenderInputField(dispInput, dispCursor, fieldW, placeholder, pal)
	modalBody = append(modalBody, " "+pal.accent+">"+pal.reset+" "+renderedField)

	if showHintLine {
		if dispErr != "" {
			modalBody = append(modalBody, " "+pal.red+pal.bold+"! "+truncateRunes(dispErr, max(10, innerW-4))+pal.reset)
		} else if compact {
			hint := "↵:save ^U:clr Esc:cancel"
			if dispDefault != "" {
				hint = "↵:save Tab:def ^U:clr Esc"
			}
			modalBody = append(modalBody, " "+pal.dim+hint+pal.reset)
		} else {
			hint := "Enter: save · Ctrl+U: clear · ←/→: cursor · Esc: cancel"
			if dispDefault != "" {
				hint = "Enter: save · Tab: default · Ctrl+U: clear · ←/→: cursor · Esc: cancel"
			}
			modalBody = append(modalBody, " "+pal.dim+hint+pal.reset)
		}
	}

	box := tuiBox(title, rightNote, modalBody, modalW, pal)
	if len(box) > bodyH {
		box = box[:bodyH]
	}

	topPad := max(0, (bodyH-len(box))/2)
	if compact {
		topPad = 0
	}
	prefix := strings.Repeat(" ", leftPad)
	out := make([]string, 0, bodyH)
	for i := 0; i < topPad; i++ {
		out = append(out, "")
	}
	for _, l := range box {
		out = append(out, prefix+l)
	}
	return out, scrollHint
}

// tuiRenderInputField renders a horizontally-scrollable single-line text input
// with a visible cursor within fieldW terminal cells.
func tuiRenderInputField(runes []rune, cursor, fieldW int, placeholder string, pal tuiPalette) string {
	if fieldW < 4 {
		fieldW = 4
	}
	if len(runes) == 0 {
		ph := truncateRunes(placeholder, max(0, fieldW-1))
		if pal.color {
			return "\x1b[7m \x1b[27m" + pal.dim + ph + pal.reset
		}
		return "█" + ph
	}

	cursor = min(max(0, cursor), len(runes))
	widths := make([]int, len(runes))
	totalW := 0
	for i, r := range runes {
		w := tuiRuneWidth(r)
		widths[i] = w
		totalW += w
	}
	extraCursorW := 0
	if cursor == len(runes) || !pal.color {
		extraCursorW = 1
	}

	winStart := 0
	winEnd := len(runes)
	if totalW+extraCursorW > fieldW {
		// Reserve up to 2 cells for left/right scroll indicators (‹ / ›).
		budget := max(2, fieldW-2)
		used := 0
		if cursor == len(runes) {
			used = 1 // trailing cursor cell
		} else if !pal.color {
			used = 1 + widths[cursor]
		} else {
			used = max(1, widths[cursor])
		}
		winStart = cursor
		for winStart > 0 && used+widths[winStart-1] <= budget {
			winStart--
			used += widths[winStart]
		}
		winEnd = cursor
		if cursor < len(runes) {
			winEnd = cursor + 1
		}
		for winEnd < len(runes) && used+widths[winEnd] <= budget {
			used += widths[winEnd]
			winEnd++
		}
		// If space remains to the left (e.g. cursor near start), expand left.
		for winStart > 0 && used+widths[winStart-1] <= budget {
			winStart--
			used += widths[winStart]
		}
	}

	var b strings.Builder
	if winStart > 0 {
		b.WriteString(pal.dim + "‹" + pal.reset)
	}
	for i := winStart; i < winEnd; i++ {
		if i == cursor {
			if pal.color {
				b.WriteString("\x1b[7m")
				b.WriteRune(runes[i])
				b.WriteString("\x1b[27m")
			} else {
				b.WriteByte('|')
				b.WriteRune(runes[i])
			}
			continue
		}
		b.WriteRune(runes[i])
	}
	if cursor == len(runes) {
		if pal.color {
			b.WriteString("\x1b[7m \x1b[27m")
		} else {
			b.WriteRune('█')
		}
	}
	if winEnd < len(runes) {
		b.WriteString(pal.dim + "›" + pal.reset)
	}
	return b.String()
}
