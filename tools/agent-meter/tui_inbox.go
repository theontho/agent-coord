package meter

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// TuiInboxMessage is a normalized inbox message for TUI and Fleet display.
type TuiInboxMessage struct {
	ID   int     `json:"id"`
	Time float64 `json:"time"`
	From string  `json:"from"`
	To   string  `json:"to"`
	Text string  `json:"text"`
	Host string  `json:"host,omitempty"`
	Read bool    `json:"read,omitempty"`
}

// TuiAlertItem is a normalized active or historical stall alert for TUI and Fleet display.
type TuiAlertItem struct {
	Time    float64 `json:"time"`
	Since   float64 `json:"since,omitempty"`
	Event   string  `json:"event"` // "active", "alert" (raised), "alert-cleared" (cleared)
	Kind    string  `json:"kind"`
	Subject string  `json:"subject"`
	Detail  string  `json:"detail"`
	Agent   string  `json:"agent,omitempty"`
	Lease   string  `json:"lease,omitempty"`
	Host    string  `json:"host,omitempty"`
	Active  bool    `json:"active,omitempty"`
}

type tuiInboxMsg struct {
	messages  []TuiInboxMessage
	inboxErr  string
	alerts    []TuiAlertItem
	alertsErr string
	now       int64
}

// Injectable hooks for tests (default to live local daemon IPC + history reader).
var (
	tuiFetchInboxFn      = defaultTuiFetchInbox
	tuiSendInboxFn       = defaultTuiSendInbox
	tuiSendInboxToHostFn = defaultTuiSendInboxToHost
)

var reLeaseIDToken = regexp.MustCompile(`\bL[0-9]+\b`)

var alertHistoryNeedle = []byte(`"alert`)

type alertHistoryArchiveEntry struct {
	size   int64
	mtime  int64
	events []TuiAlertItem
}

type activeAlertHistoryState struct {
	valid      bool
	path       string
	fileInfo   os.FileInfo
	offset     int64
	size       int64
	mtime      int64
	head64     [64]byte
	headN      int
	hasPartial bool
	events     []TuiAlertItem
}

var alertHistoryCache struct {
	mu       sync.Mutex
	histPath string
	loaded   bool
	archives map[string]alertHistoryArchiveEntry
	active   activeAlertHistoryState
	br       *bufio.Reader
}

func parseAlertHistoryLine(line []byte) (TuiAlertItem, bool) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 || !bytes.Contains(trimmed, alertHistoryNeedle) {
		return TuiAlertItem{}, false
	}
	var e map[string]any
	if json.Unmarshal(trimmed, &e) != nil || e == nil {
		return TuiAlertItem{}, false
	}
	return alertHistoryItemFromMap(e, "")
}

func parseAlertHistoryReader(br *bufio.Reader, rc io.Reader, dst []TuiAlertItem) (events []TuiAlertItem, completeBytes int64, trailing []TuiAlertItem, hasPartial bool, readErr error) {
	br.Reset(rc)
	defer br.Reset(nil)
	for {
		line, err := br.ReadBytes('\n')
		if err == nil {
			completeBytes += int64(len(line))
			if item, ok := parseAlertHistoryLine(line); ok {
				dst = append(dst, item)
			}
			continue
		}
		if len(line) > 0 {
			hasPartial = true
			if item, ok := parseAlertHistoryLine(line); ok {
				trailing = append(trailing, item)
			}
		}
		if err != io.EOF {
			readErr = err
		}
		break
	}
	return dst, completeBytes, trailing, hasPartial, readErr
}

func ensureAlertHistoryReaderLocked() *bufio.Reader {
	if alertHistoryCache.br == nil {
		alertHistoryCache.br = bufio.NewReaderSize(nil, 64*1024)
	}
	return alertHistoryCache.br
}

func loadActiveAlertHistoryLocked(histPath string) ([]TuiAlertItem, []TuiAlertItem) {
	f, err := os.Open(histPath)
	if err != nil {
		alertHistoryCache.active = activeAlertHistoryState{}
		return nil, nil
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		alertHistoryCache.active = activeAlertHistoryState{}
		return nil, nil
	}
	size := fi.Size()
	mtime := fi.ModTime().UnixNano()

	var headBuf [64]byte
	headN := 0
	if size > 0 {
		want := 64
		if size < 64 {
			want = int(size)
		}
		n, rerr := io.ReadFull(f, headBuf[:want])
		if rerr != nil && rerr != io.EOF && rerr != io.ErrUnexpectedEOF {
			alertHistoryCache.active = activeAlertHistoryState{}
			return nil, nil
		}
		headN = n
	}

	act := &alertHistoryCache.active
	headMatches := act.valid && act.path == histPath && !act.hasPartial &&
		act.fileInfo != nil && os.SameFile(act.fileInfo, fi) &&
		headN >= act.headN && bytes.Equal(headBuf[:act.headN], act.head64[:act.headN])

	// Fast path 1: active file unchanged (identity, size, mtime, and head64 all match).
	if headMatches && size == act.size && mtime == act.mtime {
		return act.events, nil
	}

	br := ensureAlertHistoryReaderLocked()

	// Fast path 2: incremental append tail from cached complete-line offset.
	if headMatches && size > act.offset {
		if _, err := f.Seek(act.offset, io.SeekStart); err == nil {
			baseLen := len(act.events)
			events, deltaComplete, _, hasPartial, readErr := parseAlertHistoryReader(br, f, act.events)
			if readErr == nil && !hasPartial && act.offset+deltaComplete >= size {
				act.events = events
				act.fileInfo = fi
				act.offset += deltaComplete
				act.size = act.offset
				act.mtime = mtime
				act.head64 = headBuf
				act.headN = headN
				act.hasPartial = false
				return act.events, nil
			}
			// Partial trailing line, concurrent shrink, or read error: restore slice length and fall back to full re-read.
			act.events = act.events[:baseLen]
		}
	}

	// Fallback: full re-read (first load, truncation, rotation, identity/head64 mismatch,
	// same-size in-place rewrite, or partial trailing line).
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		alertHistoryCache.active = activeAlertHistoryState{}
		return nil, nil
	}
	events, completeBytes, trailing, hasPartial, readErr := parseAlertHistoryReader(br, f, nil)
	if readErr != nil {
		alertHistoryCache.active = activeAlertHistoryState{}
		return events, trailing
	}
	act.valid = !hasPartial
	act.path = histPath
	act.fileInfo = fi
	act.offset = completeBytes
	act.size = size
	act.mtime = mtime
	act.head64 = headBuf
	act.headN = headN
	act.hasPartial = hasPartial
	act.events = events
	return events, trailing
}

func appendAlertHistoryCutoff(out []TuiAlertItem, items []TuiAlertItem, cutoff float64, shortLocal string) []TuiAlertItem {
	for _, ev := range items {
		if ev.Time >= cutoff {
			if ev.Host == "" {
				ev.Host = shortLocal
			}
			out = append(out, ev)
		}
	}
	return out
}

func loadLocalAlertHistoryCached(cutoff float64, shortLocal string) []TuiAlertItem {
	// If a test replaced readHistoryFn, bypass disk stat caching and invoke it directly.
	if reflect.ValueOf(readHistoryFn).Pointer() != reflect.ValueOf(readHistory).Pointer() {
		var hist []TuiAlertItem
		for _, e := range readHistoryFn(cutoff, "") {
			if item, ok := alertHistoryItemFromMap(e, shortLocal); ok {
				hist = append(hist, item)
			}
		}
		return hist
	}
	histPath := HistoryFile
	files := historyFiles(histPath)
	useMtimeSkip := cutoff > 0 && math.Abs(nowFn()-float64(time.Now().Unix())) < 300

	alertHistoryCache.mu.Lock()
	defer alertHistoryCache.mu.Unlock()

	if !alertHistoryCache.loaded || alertHistoryCache.histPath != histPath {
		alertHistoryCache.histPath = histPath
		alertHistoryCache.loaded = true
		alertHistoryCache.archives = make(map[string]alertHistoryArchiveEntry)
		alertHistoryCache.active = activeAlertHistoryState{}
	}

	var out []TuiAlertItem
	seenArchive := make(map[string]struct{}, len(files))
	sawActive := false

	for _, name := range files {
		if name == histPath {
			sawActive = true
			events, trailing := loadActiveAlertHistoryLocked(histPath)
			out = appendAlertHistoryCutoff(out, events, cutoff, shortLocal)
			if len(trailing) > 0 {
				out = appendAlertHistoryCutoff(out, trailing, cutoff, shortLocal)
			}
			continue
		}
		seenArchive[name] = struct{}{}
		fi, err := os.Stat(name)
		if err != nil {
			delete(alertHistoryCache.archives, name)
			continue
		}
		if useMtimeSkip && float64(fi.ModTime().Unix())+60 < cutoff {
			continue
		}
		size := fi.Size()
		mtime := fi.ModTime().UnixNano()
		entry, hit := alertHistoryCache.archives[name]
		if !hit || entry.size != size || entry.mtime != mtime {
			rc, err := openHistoryFile(name)
			if err != nil {
				delete(alertHistoryCache.archives, name)
				continue
			}
			br := ensureAlertHistoryReaderLocked()
			events, _, trailing, _, _ := parseAlertHistoryReader(br, rc, nil)
			_ = rc.Close()
			if len(trailing) > 0 {
				events = append(events, trailing...)
			}
			entry = alertHistoryArchiveEntry{
				size:   size,
				mtime:  mtime,
				events: events,
			}
			alertHistoryCache.archives[name] = entry
		}
		out = appendAlertHistoryCutoff(out, entry.events, cutoff, shortLocal)
	}

	if !sawActive {
		alertHistoryCache.active = activeAlertHistoryState{}
	}
	for k := range alertHistoryCache.archives {
		if _, ok := seenArchive[k]; !ok {
			delete(alertHistoryCache.archives, k)
		}
	}
	return out
}

// inboxMessageIsRead determines whether m has been read according to the
// coordinator's per-agent Read cursors (map[agent]lastReadMessageID).
func inboxMessageIsRead(m TuiInboxMessage, readCursors map[string]int) bool {
	if len(readCursors) == 0 || m.ID <= 0 {
		return false
	}
	if m.To == "all" {
		// A broadcast is considered read once at least one non-sender agent
		// has read it and no known non-sender reader is still behind m.ID.
		sawReader := false
		for name, cursor := range readCursors {
			if name == m.From {
				continue
			}
			sawReader = true
			if cursor < m.ID {
				return false
			}
		}
		return sawReader
	}
	return readCursors[m.To] >= m.ID
}

func sortInboxMessagesNewestFirst(msgs []TuiInboxMessage) {
	sort.SliceStable(msgs, func(i, j int) bool {
		if msgs[i].Time != msgs[j].Time {
			return msgs[i].Time > msgs[j].Time
		}
		if msgs[i].ID != msgs[j].ID {
			return msgs[i].ID > msgs[j].ID
		}
		if msgs[i].Host != msgs[j].Host {
			return msgs[i].Host < msgs[j].Host
		}
		return msgs[i].From < msgs[j].From
	})
}

func sortAlertsNewestFirst(alerts []TuiAlertItem) {
	sort.SliceStable(alerts, func(i, j int) bool {
		if alerts[i].Active != alerts[j].Active {
			return alerts[i].Active
		}
		if alerts[i].Time != alerts[j].Time {
			return alerts[i].Time > alerts[j].Time
		}
		if alerts[i].Host != alerts[j].Host {
			return alerts[i].Host < alerts[j].Host
		}
		if alerts[i].Kind != alerts[j].Kind {
			return alerts[i].Kind < alerts[j].Kind
		}
		return alerts[i].Subject < alerts[j].Subject
	})
}

func parseReadCursorMap(raw any) map[string]int {
	if raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case map[string]int:
		return v
	case map[string]any:
		out := make(map[string]int, len(v))
		for k, val := range v {
			out[k] = int(fv(val))
		}
		return out
	default:
		return nil
	}
}

// parseInboxReply converts a coordinator op:"inbox" reply into sorted
// TuiInboxMessages tagged with shortHost.
func parseInboxReply(rep map[string]any, hostLabel string) []TuiInboxMessage {
	if rep == nil {
		return nil
	}
	shortH := shortFleetHost(hostLabel)
	readCursors := parseReadCursorMap(rep["read"])
	var msgs []TuiInboxMessage
	switch raw := rep["messages"].(type) {
	case []*Message:
		for _, m := range raw {
			if m == nil {
				continue
			}
			item := TuiInboxMessage{
				ID:   m.ID,
				Time: m.Time,
				From: m.From,
				To:   m.To,
				Text: m.Text,
				Host: shortH,
			}
			item.Read = inboxMessageIsRead(item, readCursors)
			msgs = append(msgs, item)
		}
	case []any:
		for _, entry := range raw {
			mm, ok := entry.(map[string]any)
			if !ok {
				continue
			}
			item := TuiInboxMessage{
				ID:   int(fv(mm["id"])),
				Time: fv(mm["time"]),
				From: str(mm["from"]),
				To:   str(mm["to"]),
				Text: str(mm["text"]),
				Host: firstNonEmpty(shortFleetHost(str(mm["host"])), shortH),
			}
			if r, has := mm["read"].(bool); has {
				item.Read = r
			} else {
				item.Read = inboxMessageIsRead(item, readCursors)
			}
			msgs = append(msgs, item)
		}
	}
	sortInboxMessagesNewestFirst(msgs)
	return msgs
}

// parseFleetInboxJSON parses the "inbox" section of a fleet remote payload.
func parseFleetInboxJSON(raw json.RawMessage, host string) []TuiInboxMessage {
	msgs, _ := parseFleetInboxJSONWithErr(raw, host)
	return msgs
}

// parseFleetInboxJSONWithErr parses the "inbox" section of a fleet remote
// payload and reports a non-empty error string when the section was missing,
// null (e.g. legacy peer or failed command), or returned a coordinator error.
func parseFleetInboxJSONWithErr(raw json.RawMessage, host string) ([]TuiInboxMessage, string) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, "inbox unavailable"
	}
	shortH := shortFleetHost(host)
	if trimmed[0] == '[' {
		var msgs []TuiInboxMessage
		if json.Unmarshal(trimmed, &msgs) == nil {
			for i := range msgs {
				if msgs[i].Host == "" {
					msgs[i].Host = shortH
				}
			}
			sortInboxMessagesNewestFirst(msgs)
			return msgs, ""
		}
		return nil, "invalid inbox JSON"
	}
	var obj map[string]any
	if json.Unmarshal(trimmed, &obj) != nil {
		return nil, "invalid inbox JSON"
	}
	if obj["error"] != nil {
		return nil, str(obj["error"])
	}
	return parseInboxReply(obj, shortH), ""
}

// extractActiveAlertsFromStatus extracts active alerts from a coordinator status map.
func extractActiveAlertsFromStatus(status map[string]any, hostLabel string) []TuiAlertItem {
	if status == nil {
		return nil
	}
	shortH := shortFleetHost(hostLabel)
	var out []TuiAlertItem
	switch raw := status["alerts"].(type) {
	case []*Alert:
		for _, a := range raw {
			if a == nil {
				continue
			}
			ts := a.Raised
			if ts <= 0 {
				ts = a.Since
			}
			out = append(out, TuiAlertItem{
				Time:    ts,
				Since:   a.Since,
				Event:   "active",
				Kind:    a.Kind,
				Subject: a.Subject,
				Detail:  a.Detail,
				Agent:   a.Agent,
				Lease:   a.Lease,
				Host:    shortH,
				Active:  true,
			})
		}
	case []any:
		for _, entry := range raw {
			am, ok := entry.(map[string]any)
			if !ok {
				continue
			}
			ts := fv(am["raised"])
			if ts <= 0 {
				ts = fv(am["since"])
			}
			out = append(out, TuiAlertItem{
				Time:    ts,
				Since:   fv(am["since"]),
				Event:   "active",
				Kind:    str(am["kind"]),
				Subject: str(am["subject"]),
				Detail:  str(am["detail"]),
				Agent:   str(am["agent"]),
				Lease:   str(am["lease"]),
				Host:    firstNonEmpty(shortFleetHost(str(am["host"])), shortH),
				Active:  true,
			})
		}
	}
	return out
}

func alertHistoryItemFromMap(e map[string]any, shortH string) (TuiAlertItem, bool) {
	ev := str(e["event"])
	if ev != "alert" && ev != "alert-cleared" {
		return TuiAlertItem{}, false
	}
	lease := str(e["lease"])
	if lease == "" {
		lease = str(e["id"])
	}
	return TuiAlertItem{
		Time:    fv(e["time"]),
		Since:   fv(e["since"]),
		Event:   ev,
		Kind:    str(e["kind"]),
		Subject: str(e["subject"]),
		Detail:  str(e["detail"]),
		Agent:   str(e["agent"]),
		Lease:   lease,
		Host:    firstNonEmpty(shortFleetHost(str(e["host"])), shortH),
		Active:  false,
	}, true
}

// combineActiveAndHistoryAlerts merges active status alerts with historical
// alert / alert-cleared events, deduplicating an active alert's matching
// raised history entry so active alerts appear once with Active=true.
func combineActiveAndHistoryAlerts(active []TuiAlertItem, history []TuiAlertItem) []TuiAlertItem {
	type activeKey struct {
		host    string
		kind    string
		subject string
		since   int64
	}
	activeKeys := make(map[activeKey]bool, len(active))
	out := make([]TuiAlertItem, 0, len(active)+len(history))
	for _, a := range active {
		a.Active = true
		if a.Event == "" {
			a.Event = "active"
		}
		out = append(out, a)
		activeKeys[activeKey{a.Host, a.Kind, a.Subject, int64(a.Since)}] = true
	}
	for _, h := range history {
		if h.Event == "alert" {
			if activeKeys[activeKey{h.Host, h.Kind, h.Subject, int64(h.Since)}] {
				continue
			}
		}
		out = append(out, h)
	}
	sortAlertsNewestFirst(out)
	return out
}

// parseFleetAlertsJSON parses the "alerts" section (JSON array or NDJSON) plus
// active alerts from payload.Status for one fleet host.
func parseFleetAlertsJSON(raw json.RawMessage, status map[string]any, host string) []TuiAlertItem {
	als, _ := parseFleetAlertsJSONWithErr(raw, status, host)
	return als
}

// parseFleetAlertsJSONWithErr parses the "alerts" section plus active alerts
// from payload.Status, returning an error string when alert history (or both
// status and alert history) could not be collected on the remote host.
func parseFleetAlertsJSONWithErr(raw json.RawMessage, status map[string]any, host string) ([]TuiAlertItem, string) {
	shortH := shortFleetHost(host)
	active := extractActiveAlertsFromStatus(status, shortH)
	var hist []TuiAlertItem
	var sectionErr string
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		if status == nil {
			sectionErr = "alerts unavailable"
		} else {
			sectionErr = "alert history unavailable"
		}
	} else if trimmed[0] == '[' {
		var arr []map[string]any
		if json.Unmarshal(trimmed, &arr) == nil {
			for _, e := range arr {
				if item, ok := alertHistoryItemFromMap(e, shortH); ok {
					hist = append(hist, item)
				}
			}
		} else {
			sectionErr = "invalid alerts JSON"
		}
	} else {
		for _, line := range bytes.Split(trimmed, []byte("\n")) {
			line = bytes.TrimSpace(line)
			if len(line) == 0 || line[0] != '{' {
				continue
			}
			var e map[string]any
			if json.Unmarshal(line, &e) == nil {
				if item, ok := alertHistoryItemFromMap(e, shortH); ok {
					hist = append(hist, item)
				}
			}
		}
	}
	return combineActiveAndHistoryAlerts(active, hist), sectionErr
}

// collectLocalInboxAndAlerts reads local inbox messages via non-destructive
// daemon peek and combines local active + historical stall alerts.
func collectLocalInboxAndAlerts(sinceSec float64, status map[string]any, now int64) ([]TuiInboxMessage, string, []TuiAlertItem, string) {
	shortLocal := shortFleetHost(LocalHostLabel())
	if sinceSec <= 0 {
		sinceSec = 7 * 86400
	}
	var msgs []TuiInboxMessage
	var inboxErr string
	rep, err := callFn(map[string]any{
		"op":       "inbox",
		"peek":     true,
		"everyone": true,
		"all":      true,
	}, "", 0, false)
	if err != nil {
		inboxErr = err.Error()
	} else {
		msgs = parseInboxReply(rep, shortLocal)
	}

	var alertsErr string
	active := extractActiveAlertsFromStatus(status, shortLocal)
	if status == nil {
		if inboxErr != "" {
			alertsErr = inboxErr
		} else if st, serr := callFn(map[string]any{"op": "status"}, "", 0, false); serr != nil {
			alertsErr = serr.Error()
		} else if st != nil {
			active = extractActiveAlertsFromStatus(st, shortLocal)
		}
	}
	cutoff := float64(now) - sinceSec
	if now <= 0 {
		cutoff = nowFn() - sinceSec
	}
	hist := loadLocalAlertHistoryCached(cutoff, shortLocal)
	alerts := combineActiveAndHistoryAlerts(active, hist)
	return msgs, inboxErr, alerts, alertsErr
}

func defaultTuiFetchInbox(sinceSec float64, status map[string]any, now int64) ([]TuiInboxMessage, string, []TuiAlertItem, string) {
	return collectLocalInboxAndAlerts(sinceSec, status, now)
}

func defaultTuiSendInbox(sender, to, text string) error {
	sender = strings.TrimSpace(sender)
	if sender == "" {
		sender = defaultAgent()
	}
	_, err := callFn(map[string]any{
		"op":    "send",
		"agent": sender,
		"cwd":   cwd(),
		"to":    to,
		"text":  text,
	}, "", 2, false)
	return err
}

func defaultTuiSendInboxToHost(targetHost, sender, to, text string) error {
	targetHost = strings.TrimSpace(targetHost)
	if targetHost == "" || isLocalFleetTarget(targetHost) {
		return tuiSendInboxFn(sender, to, text)
	}
	if strings.HasPrefix(targetHost, "-") || strings.ContainsAny(targetHost, " \t\r\n") {
		return errors.New("invalid remote host target")
	}
	sender = strings.TrimSpace(sender)
	if sender == "" {
		sender = defaultAgent()
	}
	script := fmt.Sprintf(`PATH="$HOME/.local/bin:$PATH"; agent-coord --as %s send --to %s -- %s`,
		sshQuote(sender), sshQuote(to), sshQuote(text))
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	_, err := fleetSSHRunFn(ctx, targetHost, script)
	return err
}

// MergeFleetInboxMessages merges and sorts inbox messages across all fleet hosts newest-first.
func MergeFleetInboxMessages(sets [][]TuiInboxMessage, limit int) []TuiInboxMessage {
	var merged []TuiInboxMessage
	for _, s := range sets {
		merged = append(merged, s...)
	}
	if len(merged) == 0 {
		return nil
	}
	sortInboxMessagesNewestFirst(merged)
	if limit > 0 && len(merged) > limit {
		merged = merged[:limit]
	}
	return merged
}

// MergeFleetAlerts merges and sorts alerts across all fleet hosts (active first, then newest-first).
func MergeFleetAlerts(sets [][]TuiAlertItem, limit int) []TuiAlertItem {
	var merged []TuiAlertItem
	for _, s := range sets {
		merged = append(merged, s...)
	}
	if len(merged) == 0 {
		return nil
	}
	sortAlertsNewestFirst(merged)
	if limit > 0 && len(merged) > limit {
		merged = merged[:limit]
	}
	return merged
}

// ---------------------------------------------------------------- Model state & queries

func tuiInboxMessagesEqual(a, b []TuiInboxMessage) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func tuiAlertItemsEqual(a, b []TuiAlertItem) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (m *tuiModel) applyInboxMsg(msg tuiInboxMsg) bool {
	m.refreshingInbox = false
	inboxErr := strings.TrimSpace(msg.inboxErr)
	alertsErr := strings.TrimSpace(msg.alertsErr)
	if m.localLoadedInbox && m.localLoadedAlerts &&
		(!m.showsLocal() || (m.snap.loadedInbox && m.snap.loadedAlerts)) &&
		inboxErr == m.localInboxErr && alertsErr == m.localAlertsErr &&
		tuiInboxMessagesEqual(m.localInbox, msg.messages) &&
		tuiAlertItemsEqual(m.localAlerts, msg.alerts) {
		return false
	}

	m.localInbox = append([]TuiInboxMessage(nil), msg.messages...)
	m.localLoadedInbox = true
	m.localInboxErr = inboxErr
	m.localAlerts = append([]TuiAlertItem(nil), msg.alerts...)
	m.localLoadedAlerts = true
	m.localAlertsErr = alertsErr

	m.projectInbox()
	fleetErr := ""
	if fs := m.activeFleet(); fs != nil {
		if allOffline, errTxt := summarizeFleetErrors(fs); allOffline {
			fleetErr = errTxt
		}
	}
	m.projectInboxErrors(fleetErr)
	if msg.now > 0 {
		m.snap.now = msg.now
	}
	m.bumpInboxGen()
	return true
}

func appendUniqueErr(parts []string, s string) []string {
	s = strings.TrimSpace(s)
	if s == "" {
		return parts
	}
	for _, p := range parts {
		if p == s || strings.Contains(p, s) {
			return parts
		}
	}
	return append(parts, s)
}

func (m *tuiModel) effectiveInboxErr() string {
	var parts []string
	parts = appendUniqueErr(parts, m.snap.inboxErr)
	if m.fleetEnabled {
		parts = appendUniqueErr(parts, m.snap.fleetErr)
		if m.snap.fleet != nil {
			parts = appendUniqueErr(parts, m.snap.fleet.InboxErr)
		}
	}
	return strings.Join(parts, "; ")
}

func (m *tuiModel) effectiveAlertsErr() string {
	var parts []string
	parts = appendUniqueErr(parts, m.snap.alertsErr)
	if m.fleetEnabled {
		parts = appendUniqueErr(parts, m.snap.fleetErr)
		if m.snap.fleet != nil {
			parts = appendUniqueErr(parts, m.snap.fleet.AlertsErr)
		}
	}
	return strings.Join(parts, "; ")
}

func (m *tuiModel) inboxIsLoading() bool {
	if m.effectiveInboxErr() != "" {
		return false
	}
	incLocal := !m.fleetEnabled || m.fleetIncludesLocal()
	if m.fleetEnabled {
		if !incLocal {
			return !m.snap.loadedFleet && len(m.snap.inboxMessages) == 0
		}
		if !m.snap.loadedInbox && !m.snap.loadedFleet && len(m.snap.inboxMessages) == 0 {
			return true
		}
		return false
	}
	return !m.snap.loadedInbox && len(m.snap.inboxMessages) == 0
}

func (m *tuiModel) alertsIsLoading() bool {
	if m.effectiveAlertsErr() != "" {
		return false
	}
	incLocal := !m.fleetEnabled || m.fleetIncludesLocal()
	if m.fleetEnabled {
		if !incLocal {
			return !m.snap.loadedFleet && len(m.snap.alerts) == 0
		}
		if !m.snap.loadedAlerts && !m.snap.loadedFleet && len(m.snap.alerts) == 0 {
			return true
		}
		return false
	}
	return !m.snap.loadedAlerts && len(m.snap.alerts) == 0
}

func (m *tuiModel) activeInboxMessages() []TuiInboxMessage {
	if m.inboxIsLoading() {
		return nil
	}
	if m.fleetEnabled && m.snap.fleet != nil {
		if m.snap.inboxFleet || len(m.snap.inboxMessages) > 0 {
			return m.snap.inboxMessages
		}
		if len(m.snap.fleet.InboxMessages) > 0 {
			return m.snap.fleet.InboxMessages
		}
	}
	return m.snap.inboxMessages
}

func (m *tuiModel) filteredInboxMessages() []TuiInboxMessage {
	all := m.activeInboxMessages()
	if len(all) == 0 {
		return nil
	}
	filter := strings.TrimSpace(m.inboxFilterMode)
	if filter == "" {
		return all
	}
	var out []TuiInboxMessage
	if filter == "unread" {
		for _, msg := range all {
			if !msg.Read {
				out = append(out, msg)
			}
		}
		return out
	}
	if recipient, ok := strings.CutPrefix(filter, "to:"); ok {
		matchTarget := recipient
		if m.snapRedacted && m.privacy > 0 && !strings.EqualFold(recipient, "all") && m.redactedRedactor != nil {
			matchTarget = m.redactedRedactor.agentName(recipient)
		}
		for _, msg := range all {
			if strings.EqualFold(msg.To, matchTarget) {
				out = append(out, msg)
			}
		}
		return out
	}
	return all
}

func (m *tuiModel) activeAlertsList() []TuiAlertItem {
	if m.alertsIsLoading() {
		return nil
	}
	if m.fleetEnabled && m.snap.fleet != nil {
		if m.snap.alertsFleet || len(m.snap.alerts) > 0 {
			return m.snap.alerts
		}
		if len(m.snap.fleet.Alerts) > 0 {
			return m.snap.fleet.Alerts
		}
	}
	// If alerts list wasn't explicitly populated yet (e.g. test fixtures that only set snap.status["alerts"]),
	// surface active alerts from status automatically.
	if len(m.snap.alerts) == 0 && m.snap.status != nil {
		if act := extractActiveAlertsFromStatus(m.snap.status, m.snap.host); len(act) > 0 {
			return act
		}
	}
	return m.snap.alerts
}

func (m *tuiModel) unreadInboxCount() int {
	n := 0
	for _, msg := range m.activeInboxMessages() {
		if !msg.Read {
			n++
		}
	}
	return n
}

func (m *tuiModel) activeAlertsCount() int {
	n := 0
	for _, al := range m.activeAlertsList() {
		if al.Active {
			n++
		}
	}
	return n
}

func (m *tuiModel) inboxFilterLabel() string {
	switch {
	case m.inboxFilterMode == "":
		return "all"
	case m.inboxFilterMode == "unread":
		return "unread"
	case strings.HasPrefix(m.inboxFilterMode, "to:"):
		return m.inboxFilterMode
	default:
		return "all"
	}
}

func (m *tuiModel) displayInboxFilterLabel() string {
	lbl := m.inboxFilterLabel()
	if m.privacy > 0 && strings.HasPrefix(lbl, "to:") {
		target := strings.TrimPrefix(lbl, "to:")
		if target != "" && !strings.EqualFold(target, "all") {
			r := m.redactedRedactor
			if r == nil {
				r = newTuiPrivacyRedactor(m.privacy)
			}
			return "to:" + r.agentName(target)
		}
	}
	return lbl
}

func (m *tuiModel) inboxRecipients() []string {
	seen := map[string]bool{}
	var out []string
	for _, msg := range m.activeInboxMessages() {
		to := strings.TrimSpace(msg.To)
		if to == "" || seen[to] {
			continue
		}
		seen[to] = true
		out = append(out, to)
	}
	sort.Strings(out)
	return out
}

// cycleInboxFilter cycles: all -> unread -> to:<recipient1> -> to:<recipient2> -> ... -> all.
func (m *tuiModel) cycleInboxFilter() {
	modes := []string{"", "unread"}
	for _, r := range m.inboxRecipients() {
		modes = append(modes, "to:"+r)
	}
	cur := 0
	for i, mode := range modes {
		if mode == m.inboxFilterMode {
			cur = i
			break
		}
	}
	m.inboxFilterMode = modes[(cur+1)%len(modes)]
	m.cursor[tuiTabInbox] = 0
	m.scroll[tuiTabInbox] = 0
	m.viewScroll[tuiTabInbox] = 0
	m.detailOpen[tuiTabInbox] = false
	m.invalidateViewportBounds()
	m.notice = "inbox filter: " + m.inboxFilterLabel()
}

// toggleInboxUnreadFilter switches quickly between unread-only and all messages.
func (m *tuiModel) toggleInboxUnreadFilter() {
	if m.inboxFilterMode == "unread" {
		m.inboxFilterMode = ""
	} else {
		m.inboxFilterMode = "unread"
	}
	m.cursor[tuiTabInbox] = 0
	m.scroll[tuiTabInbox] = 0
	m.viewScroll[tuiTabInbox] = 0
	m.detailOpen[tuiTabInbox] = false
	m.invalidateViewportBounds()
	m.notice = "inbox filter: " + m.inboxFilterLabel()
}

// ---------------------------------------------------------------- Inline Send Composer Modal

func (m *tuiModel) resolveInboxRemoteHostTarget(host string) string {
	host = strings.TrimSpace(host)
	if host == "" || isLocalFleetTarget(host) || fleetHostsMatch(host, m.snap.host) {
		return ""
	}
	for _, peer := range m.fleetPeers {
		p := strings.TrimSpace(peer)
		if p != "" && !isLocalFleetTarget(p) && fleetHostsMatch(p, host) {
			return p
		}
	}
	if m.snap.fleet != nil {
		for _, h := range m.snap.fleet.Hosts {
			if !h.Local && strings.TrimSpace(h.Host) != "" && fleetHostsMatch(h.Host, host) {
				return strings.TrimSpace(h.Host)
			}
		}
	}
	return host
}

func (m *tuiModel) openInboxComposer() {
	defaultTo := "all"
	targetHost := ""
	msgs := m.filteredInboxMessages()
	if len(msgs) > 0 {
		idx := min(max(0, m.cursor[tuiTabInbox]), len(msgs)-1)
		from := strings.TrimSpace(msgs[idx].From)
		if from != "" && from != "agent-coord" {
			defaultTo = from
		}
		if m.fleetEnabled {
			targetHost = m.resolveInboxRemoteHostTarget(msgs[idx].Host)
		}
	}
	m.inboxComposeOpen = true
	m.inboxComposeTo = defaultTo
	m.inboxComposeBody = ""
	m.inboxComposeErr = ""
	m.inboxComposeHost = targetHost
	// Start cursor in Message body so quick reply / broadcast is type + Enter,
	// while Tab switches immediately to To: for editing recipient.
	m.inboxComposeField = 1
	m.notice = ""
	m.viewScroll[tuiTabInbox] = 0
	m.invalidateViewportBounds()
}

func trimLastRune(s string) string {
	if s == "" {
		return ""
	}
	_, size := utf8.DecodeLastRuneInString(s)
	if size <= 0 || size > len(s) {
		return ""
	}
	return s[:len(s)-size]
}

// handleInboxComposeKey handles all keys when the Send Message modal is open.
// Provides strict modal key isolation: hotkeys like q, 1..6, r, p, f type into
// the active text field and never trigger global TUI actions.
func (m *tuiModel) handleInboxComposeKey(ev tuiKeyEvent) (requery bool, refresh bool, forceQuota bool) {
	switch ev.kind {
	case keyEsc:
		m.inboxComposeOpen = false
		m.inboxComposeErr = ""
		m.notice = "send cancelled"
		m.invalidateViewportBounds()
		return false, false, false
	case keyTab, keyBacktab:
		m.inboxComposeField = 1 - m.inboxComposeField
		m.inboxComposeErr = ""
		return false, false, false
	case keyUp:
		m.inboxComposeField = 0
		m.inboxComposeErr = ""
		return false, false, false
	case keyDown:
		m.inboxComposeField = 1
		m.inboxComposeErr = ""
		return false, false, false
	case keyBackspace:
		if m.inboxComposeField == 0 {
			m.inboxComposeTo = trimLastRune(m.inboxComposeTo)
		} else {
			m.inboxComposeBody = trimLastRune(m.inboxComposeBody)
		}
		m.inboxComposeErr = ""
		return false, false, false
	case keyCtrlU:
		if m.inboxComposeField == 0 {
			m.inboxComposeTo = ""
		} else {
			m.inboxComposeBody = ""
		}
		m.inboxComposeErr = ""
		return false, false, false
	case keyEnter:
		to := strings.TrimSpace(m.inboxComposeTo)
		body := strings.TrimSpace(m.inboxComposeBody)
		if to == "" {
			m.inboxComposeErr = "recipient (To) cannot be empty"
			m.inboxComposeField = 0
			return false, false, false
		}
		if body == "" {
			m.inboxComposeErr = "message cannot be empty"
			m.inboxComposeField = 1
			return false, false, false
		}
		if err := tuiSendInboxToHostFn(m.inboxComposeHost, m.senderAgent, to, body); err != nil {
			m.inboxComposeErr = "send failed: " + err.Error()
			return false, false, false
		}
		sentHost := m.inboxComposeHost
		m.inboxComposeOpen = false
		m.inboxComposeErr = ""
		m.inboxComposeBody = ""
		m.inboxComposeHost = ""
		m.lastSentTo = to
		m.lastSentHost = sentHost
		if sentHost != "" {
			m.notice = fmt.Sprintf("Sent message to %s@%s", to, firstNonEmpty(shortFleetHost(sentHost), sentHost))
			m.inboxNeedsFleetRefresh = true
		} else {
			m.notice = fmt.Sprintf("Sent message to %s", to)
		}
		m.inboxNeedsRefresh = true
		m.invalidateViewportBounds()
		return false, false, false
	case keyChar:
		if ev.ch >= 32 {
			if m.inboxComposeField == 0 {
				// Prevent whitespace in agent names.
				if ev.ch != ' ' && ev.ch != '\t' && len(m.inboxComposeTo) < 64 {
					m.inboxComposeTo += string(ev.ch)
				}
			} else {
				if utf8.RuneCountInString(m.inboxComposeBody) < 512 {
					m.inboxComposeBody += string(ev.ch)
				}
			}
			m.inboxComposeErr = ""
		}
		return false, false, false
	case keyMouse:
		if !ev.mouseRelease && ev.mouseBtn == 2 {
			m.inboxComposeOpen = false
			m.inboxComposeErr = ""
			m.notice = "send cancelled"
			m.invalidateViewportBounds()
		}
		return false, false, false
	}
	return false, false, false
}

// ---------------------------------------------------------------- Privacy redaction helpers

func redactLeaseIDTokens(s string, r *tuiPrivacyRedactor) string {
	if s == "" || r == nil || !strings.ContainsRune(s, 'L') {
		return s
	}
	return reLeaseIDToken.ReplaceAllStringFunc(s, func(tok string) string {
		return strings.ToUpper(r.alias("j", tok))
	})
}

func redactInboxMessage(msg TuiInboxMessage, r *tuiPrivacyRedactor, level int) TuiInboxMessage {
	if r == nil || level <= 0 {
		return msg
	}
	if msg.Host != "" {
		msg.Host = r.host(msg.Host)
	}
	origFrom := msg.From
	if msg.From != "" && msg.From != "agent-coord" {
		msg.From = r.agentName(msg.From)
	}
	origTo := msg.To
	if msg.To != "" && msg.To != "all" {
		msg.To = r.agentName(msg.To)
	}
	msg.Text = r.scrubText(msg.Text)
	if origFrom != "" && origFrom != "agent-coord" && msg.From != "" && origFrom != msg.From && strings.Contains(msg.Text, origFrom) {
		msg.Text = strings.ReplaceAll(msg.Text, origFrom, msg.From)
	}
	if origTo != "" && origTo != "all" && msg.To != "" && origTo != msg.To && strings.Contains(msg.Text, origTo) {
		msg.Text = strings.ReplaceAll(msg.Text, origTo, msg.To)
	}
	if level >= 2 {
		msg.Text = redactLeaseIDTokens(msg.Text, r)
		msg.Text = tuiMaskMoneyCompact(msg.Text)
	}
	return msg
}

func redactAlertItem(al TuiAlertItem, r *tuiPrivacyRedactor, level int) TuiAlertItem {
	if r == nil || level <= 0 {
		return al
	}
	if al.Host != "" {
		al.Host = r.host(al.Host)
	}
	origAgent := al.Agent
	if al.Agent != "" {
		al.Agent = r.agentName(al.Agent)
	}
	origLease := al.Lease
	var leaseAlias string
	if level >= 2 && origLease != "" {
		leaseAlias = strings.ToUpper(r.alias("j", origLease))
		al.Lease = leaseAlias
	}
	if al.Subject != "" && al.Subject != "host" {
		if leaseAlias != "" && al.Subject == origLease {
			al.Subject = leaseAlias
		} else {
			al.Subject = r.scrubText(al.Subject)
			if origAgent != "" && al.Agent != "" && origAgent != al.Agent && strings.Contains(al.Subject, origAgent) {
				al.Subject = strings.ReplaceAll(al.Subject, origAgent, al.Agent)
			}
			if leaseAlias != "" && origLease != leaseAlias && strings.Contains(al.Subject, origLease) {
				al.Subject = strings.ReplaceAll(al.Subject, origLease, leaseAlias)
			}
			if level >= 2 {
				al.Subject = redactLeaseIDTokens(al.Subject, r)
			}
		}
	}
	al.Detail = r.scrubText(r.knownNames(al.Detail)) // a long wait's detail is its reason
	if origAgent != "" && al.Agent != "" && origAgent != al.Agent && strings.Contains(al.Detail, origAgent) {
		al.Detail = strings.ReplaceAll(al.Detail, origAgent, al.Agent)
	}
	if leaseAlias != "" && origLease != leaseAlias && strings.Contains(al.Detail, origLease) {
		al.Detail = strings.ReplaceAll(al.Detail, origLease, leaseAlias)
	}
	if level >= 2 {
		al.Detail = redactLeaseIDTokens(al.Detail, r)
		al.Detail = tuiMaskMoneyCompact(al.Detail)
	}
	return al
}

// ---------------------------------------------------------------- Rendering 6:Inbox

func padRightRunes(s string, width int) string {
	n := utf8.RuneCountInString(s)
	if n >= width {
		return s
	}
	return s + strings.Repeat(" ", width-n)
}

func sanitizeInboxControl(s string) string {
	s = stripANSI(s)
	var sb strings.Builder
	sb.Grow(len(s))
	for _, r := range s {
		if r == '\t' {
			sb.WriteByte(' ')
		} else if r >= 32 && r != 0x7f {
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

func sanitizeInboxOneLine(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	return strings.TrimSpace(sanitizeInboxControl(s))
}

func (m *tuiModel) formatInboxAge(ts float64) string {
	if ts <= 0 {
		return "-"
	}
	now := m.snap.now
	if now <= 0 {
		now = int64(nowFn())
	}
	diff := now - int64(ts)
	if diff < 0 {
		diff = 0
	}
	return tuiFormatAge(diff)
}

func (m *tuiModel) renderInboxComposerBlock(width int, pal tuiPalette) tuiVBlock {
	innerW := width - 2
	var rows []string

	toVal := m.inboxComposeTo
	bodyVal := m.inboxComposeBody
	errVal := m.inboxComposeErr
	hostVal := firstNonEmpty(shortFleetHost(m.inboxComposeHost), m.inboxComposeHost)
	if m.privacy > 0 {
		r := m.redactedRedactor
		if r == nil {
			r = newTuiPrivacyRedactor(m.privacy)
		}
		if toVal != "" && toVal != "all" {
			toVal = r.agentName(toVal)
		}
		if m.inboxComposeHost != "" {
			hostVal = r.host(m.inboxComposeHost)
		}
		bodyVal = r.scrubText(bodyVal)
		errVal = r.scrubText(errVal)
		if m.privacy >= 2 {
			bodyVal = tuiMaskMoneyCompact(bodyVal)
			errVal = tuiMaskMoneyCompact(errVal)
		}
	}

	cur := "█"
	toPrefix := "  To:      "
	msgPrefix := "  Message: "
	if innerW < 46 {
		toPrefix = " To:  "
		msgPrefix = " Msg: "
	}
	toLblStyle := pal.dim
	msgLblStyle := pal.dim
	toDisplay := toVal
	msgDisplay := bodyVal
	if m.inboxComposeField == 0 {
		toLblStyle = pal.accent
		toDisplay += cur
		if innerW >= 46 {
			toPrefix = "▸ To:      "
		} else {
			toPrefix = "▸To:  "
		}
	} else {
		msgLblStyle = pal.accent
		msgDisplay += cur
		if innerW >= 46 {
			msgPrefix = "▸ Message: "
		} else {
			msgPrefix = "▸Msg: "
		}
	}

	toBudget := max(8, innerW-utf8.RuneCountInString(toPrefix)-1)
	if utf8.RuneCountInString(toDisplay) > toBudget {
		runes := []rune(toDisplay)
		toDisplay = "…" + string(runes[len(runes)-toBudget+1:])
	}
	rows = append(rows, toLblStyle+toPrefix+pal.reset+toDisplay)

	msgBudget := max(8, innerW-utf8.RuneCountInString(msgPrefix)-1)
	if utf8.RuneCountInString(msgDisplay) <= msgBudget {
		rows = append(rows, msgLblStyle+msgPrefix+pal.reset+msgDisplay)
	} else {
		wrapped := tuiWrapLine(msgDisplay, msgBudget, "")
		indent := strings.Repeat(" ", utf8.RuneCountInString(msgPrefix))
		for i, wl := range wrapped {
			if i == 0 {
				rows = append(rows, msgLblStyle+msgPrefix+pal.reset+wl)
			} else {
				rows = append(rows, indent+wl)
			}
		}
	}

	if errVal != "" {
		errLine := " " + pal.red + "Error: " + errVal + pal.reset
		rows = append(rows, tuiWrapLine(errLine, innerW, "   ")...)
	}

	hint := " Tab:switch field  Enter:send  Ctrl+U:clear  Esc:cancel"
	if innerW < 58 {
		hint = " Tab:field  Enter:send  Esc:cancel"
	}
	rows = append(rows, pal.dim+truncateRunes(hint, innerW)+pal.reset)

	note := "Enter:send │ Esc:cancel"
	if width < 52 {
		note = "Esc:cancel"
	}
	title := "Send Message"
	if hostVal != "" {
		title = fmt.Sprintf("Send Message (@%s)", hostVal)
	}
	box := tuiBox(title, note, rows, width, pal)
	return tuiVBlock{
		kind:  "compose",
		title: title,
		tab:   tuiTabInbox,
		lines: box,
	}
}

func (m *tuiModel) renderInboxBlocks(width, height int, pal tuiPalette) []tuiVBlock {
	var blocks []tuiVBlock
	innerW := width - 2
	compact := width < 76

	if m.inboxComposeOpen {
		blocks = append(blocks, m.renderInboxComposerBlock(width, pal))
	}

	fleetTag := ""
	if m.fleetEnabled {
		fleetTag = " (fleet)"
	}

	// 1. Agent Messages / Inbox Panel.
	allMsgs := m.activeInboxMessages()
	msgs := m.filteredInboxMessages()
	inboxLoading := m.inboxIsLoading()
	inboxErr := m.effectiveInboxErr()
	unread := m.unreadInboxCount()

	if m.cursor[tuiTabInbox] >= len(msgs) {
		m.cursor[tuiTabInbox] = max(0, len(msgs)-1)
	}
	showDetail := !inboxLoading && m.detailOpen[tuiTabInbox] && len(msgs) > 0

	inboxTitle := "Agent Inbox" + fleetTag
	if compact {
		inboxTitle = "Inbox" + fleetTag
	}
	filterTag := m.displayInboxFilterLabel()

	var inboxNote string
	switch {
	case inboxLoading:
		if compact {
			inboxNote = "loading…"
		} else if m.fleetEnabled && !m.snap.loadedFleet {
			inboxNote = "loading fleet..."
		} else {
			inboxNote = "loading..."
		}
	case len(msgs) == 0 && inboxErr != "":
		inboxNote = "error"
	default:
		if compact {
			inboxNote = fmt.Sprintf("%d/%d %s", len(msgs), unread, filterTag)
		} else {
			inboxNote = fmt.Sprintf("%d msgs │ %d unread │ filter:%s", len(msgs), unread, filterTag)
			if m.fleetEnabled && !m.snap.loadedFleet && inboxErr == "" {
				inboxNote = "local · loading fleet... │ " + inboxNote
			} else if inboxErr != "" {
				inboxNote = "partial · err │ " + inboxNote
			}
		}
	}

	var body []string
	var listRowOff, listStart, listCount int
	if inboxLoading {
		msg := "Loading inbox..."
		if m.fleetEnabled && !m.snap.loadedFleet {
			msg = fmt.Sprintf("Loading fleet inbox (%d hosts)...", len(m.fleetPeers))
		}
		body = append(body, " "+pal.yellow+truncateRunes(msg, max(12, innerW-2))+pal.reset)
	} else if len(msgs) == 0 && inboxErr != "" {
		body = append(body, " "+pal.red+"Error: "+truncateRunes(inboxErr, max(12, innerW-9))+pal.reset)
	} else if len(msgs) == 0 {
		if len(allMsgs) > 0 && m.inboxFilterMode != "" {
			if m.inboxFilterMode == "unread" {
				body = append(body, " "+pal.dim+truncateRunes("No unread messages (press u/a for all).", max(12, innerW-2))+pal.reset)
			} else {
				body = append(body, " "+pal.dim+truncateRunes("No messages matching "+filterTag+" (press a for all).", max(12, innerW-2))+pal.reset)
			}
		} else {
			emptyMsg := "No messages in inbox. Press m to send a message."
			if compact {
				emptyMsg = "No messages in inbox."
			}
			body = append(body, " "+pal.dim+truncateRunes(emptyMsg, max(12, innerW-2))+pal.reset)
		}
	} else {
		if inboxErr != "" {
			body = append(body, " "+pal.red+"Warning: "+truncateRunes(inboxErr, max(12, innerW-11))+pal.reset)
		}
		visRows := min(len(msgs), max(6, height/2))
		if len(msgs) <= 12 {
			visRows = len(msgs)
		}
		m.clampScroll(tuiTabInbox, len(msgs), visRows)
		start := m.scroll[tuiTabInbox]
		end := min(len(msgs), start+visRows)
		listStart = start
		listCount = end - start

		if width >= 84 {
			hostW := 0
			if m.fleetEnabled {
				hostW = 12
				if width >= 130 {
					hostW = 14
				}
			}
			timeW := 11 // "15:04 (2m)" or "2m ago"
			fromW := 13
			toW := 12
			stW := 6
			if width >= 130 {
				fromW = 16
				toW = 15
			}
			fixed := 1 + timeW + 1 + fromW + 1 + toW + 1 + stW + 2
			if hostW > 0 {
				fixed += hostW + 1
			}
			msgW := max(14, innerW-fixed)
			var hdr string
			if hostW > 0 {
				hdr = fmt.Sprintf(" %-*s %-*s %-*s %-*s %-*s %s",
					hostW, "HOST", timeW, "TIME", fromW, "FROM", toW, "TO", stW, "STATUS", "MESSAGE")
			} else {
				hdr = fmt.Sprintf(" %-*s %-*s %-*s %-*s %s",
					timeW, "TIME", fromW, "FROM", toW, "TO", stW, "STATUS", "MESSAGE")
			}
			body = append(body, pal.dim+hdr+pal.reset)
			listRowOff = 1 + len(body) // box top border (1) + header/warning lines

			for i := start; i < end; i++ {
				msg := msgs[i]
				ageStr := m.formatInboxAge(msg.Time)
				tmStr := localTime(msg.Time, "15:04")
				timeCell := tmStr
				if ageStr != "" && ageStr != "-" {
					timeCell = tmStr + " " + ageStr
				}
				timeCell = truncateRunes(timeCell, timeW)
				fromCell := truncateRunes(msg.From, fromW)
				toCell := truncateRunes(msg.To, toW)
				stText := "read"
				stStyle := pal.dim
				if !msg.Read {
					stText = "• new"
					stStyle = pal.accent
				}
				preview := truncateRunes(sanitizeInboxOneLine(msg.Text), msgW)
				var line string
				if hostW > 0 {
					hostCell := padRightRunes(truncateRunes(firstNonEmpty(msg.Host, "-"), hostW), hostW)
					line = fmt.Sprintf(" %s%s%s %s%s%s %s %s %s%s%s %s",
						pal.cyan, hostCell, pal.reset,
						pal.dim, padRightRunes(timeCell, timeW), pal.reset,
						padRightRunes(fromCell, fromW),
						padRightRunes(toCell, toW),
						stStyle, padRightRunes(stText, stW), pal.reset,
						preview)
				} else {
					line = fmt.Sprintf(" %s%s%s %s %s %s%s%s %s",
						pal.dim, padRightRunes(timeCell, timeW), pal.reset,
						padRightRunes(fromCell, fromW),
						padRightRunes(toCell, toW),
						stStyle, padRightRunes(stText, stW), pal.reset,
						preview)
				}
				body = append(body, tuiSelectRow(line, i == m.cursor[tuiTabInbox], pal))
			}
		} else {
			// Compact/narrow layout (e.g. 44x24): `• 2m a→b: msg...` (with host tag in Fleet mode).
			listRowOff = 1 + len(body)
			for i := start; i < end; i++ {
				msg := msgs[i]
				dot := pal.dim + " " + pal.reset
				if !msg.Read {
					dot = pal.accent + "•" + pal.reset
				}
				age := truncateRunes(m.formatInboxAge(msg.Time), 4)
				prefix := ""
				if m.fleetEnabled && msg.Host != "" {
					prefix = pal.cyan + truncateRunes(msg.Host, 6) + pal.reset + " "
				}
				route := truncateRunes(msg.From, 8) + "→" + truncateRunes(msg.To, 7)
				head := fmt.Sprintf(" %s %s%-4s%s %s%s: ", dot, pal.dim, age, pal.reset, prefix, route)
				rem := max(4, innerW-tuiVisibleWidth(head))
				line := head + truncateRunes(sanitizeInboxOneLine(msg.Text), rem)
				body = append(body, tuiSelectRow(line, i == m.cursor[tuiTabInbox], pal))
			}
		}
	}

	inboxBox := tuiBox(inboxTitle, inboxNote, body, width, pal)
	blocks = append(blocks, tuiVBlock{
		kind:         "list",
		title:        inboxTitle,
		tab:          tuiTabInbox,
		lines:        inboxBox,
		hasList:      listCount > 0,
		listRowOff:   listRowOff,
		listStartIdx: listStart,
		listCount:    listCount,
		listTotal:    len(msgs),
	})

	// 2. Stacked Message Details drawer (below list, never hiding it!).
	if showDetail {
		sel := msgs[min(m.cursor[tuiTabInbox], len(msgs)-1)]
		var dlines []string
		metaParts := []string{
			fmt.Sprintf("%sFrom:%s %s", pal.dim, pal.reset, sel.From),
			fmt.Sprintf("%sTo:%s %s", pal.dim, pal.reset, sel.To),
		}
		if sel.Host != "" {
			metaParts = append(metaParts, fmt.Sprintf("%sHost:%s %s", pal.dim, pal.reset, pal.cyan+sel.Host+pal.reset))
		}
		dlines = append(dlines, tuiWrapLine(" "+strings.Join(metaParts, "   "), innerW, "   ")...)

		statusTxt := pal.accent + "unread" + pal.reset
		if sel.Read {
			statusTxt = pal.dim + "read" + pal.reset
		}
		tsFull := localTime(sel.Time, "2006-01-02 15:04:05")
		ageTxt := m.formatInboxAge(sel.Time)
		timeLine := fmt.Sprintf(" %sTime:%s %s (%s ago)   %sStatus:%s %s",
			pal.dim, pal.reset, tsFull, ageTxt, pal.dim, pal.reset, statusTxt)
		if sel.ID > 0 && m.privacy < 2 {
			timeLine += fmt.Sprintf("   %sID:%s #%d", pal.dim, pal.reset, sel.ID)
		}
		dlines = append(dlines, tuiWrapLine(timeLine, innerW, "   ")...)

		dlines = append(dlines, pal.dim+" "+strings.Repeat("─", max(4, innerW-2))+pal.reset)

		rawBody := strings.ReplaceAll(sel.Text, "\r\n", "\n")
		for _, para := range strings.Split(rawBody, "\n") {
			clean := sanitizeInboxControl(para)
			if strings.TrimSpace(clean) == "" {
				dlines = append(dlines, "")
				continue
			}
			dlines = append(dlines, tuiWrapLine(" "+clean, innerW, " ")...)
		}

		replyHint := "m:reply │ Esc:close"
		if width < 48 {
			replyHint = "m │ Esc"
		}
		dBox := tuiBox("Message Details", replyHint, dlines, width, pal)
		blocks = append(blocks, tuiVBlock{
			kind:  "detail",
			title: "Message Details",
			tab:   tuiTabInbox,
			lines: dBox,
		})
	}

	// 3. Stacked Alerts & Stall History panel (unified vertical scroll).
	alerts := m.activeAlertsList()
	alertsLoading := m.alertsIsLoading()
	alertsErr := m.effectiveAlertsErr()
	activeCnt := m.activeAlertsCount()

	alertsTitle := "Alerts & Stall History" + fleetTag
	if compact {
		alertsTitle = "Alerts" + fleetTag
	}
	var alertsNote string
	switch {
	case alertsLoading:
		if compact {
			alertsNote = "loading…"
		} else {
			alertsNote = "loading..."
		}
	case len(alerts) == 0 && alertsErr != "":
		alertsNote = "error"
	default:
		if compact {
			alertsNote = fmt.Sprintf("%d (%d act)", len(alerts), activeCnt)
		} else {
			alertsNote = fmt.Sprintf("%d active │ %d total", activeCnt, len(alerts))
			if m.fleetEnabled && !m.snap.loadedFleet && alertsErr == "" {
				alertsNote = "local · loading fleet... │ " + alertsNote
			} else if alertsErr != "" {
				alertsNote = "partial · err │ " + alertsNote
			}
		}
	}

	var alBody []string
	if alertsLoading {
		msg := "Loading alerts..."
		if m.fleetEnabled && !m.snap.loadedFleet {
			msg = "Loading fleet alerts..."
		}
		alBody = append(alBody, " "+pal.yellow+truncateRunes(msg, max(12, innerW-2))+pal.reset)
	} else if len(alerts) == 0 && alertsErr != "" {
		alBody = append(alBody, " "+pal.red+"Error: "+truncateRunes(alertsErr, max(12, innerW-9))+pal.reset)
	} else if len(alerts) == 0 {
		alBody = append(alBody, " "+pal.dim+truncateRunes("No active or recent stall alerts.", max(12, innerW-2))+pal.reset)
	} else {
		if alertsErr != "" {
			alBody = append(alBody, " "+pal.red+"Warning: "+truncateRunes(alertsErr, max(12, innerW-11))+pal.reset)
		}
		maxAlerts := min(len(alerts), 25)
		if width >= 84 {
			hostW := 0
			if m.fleetEnabled {
				hostW = 12
				if width >= 130 {
					hostW = 14
				}
			}
			timeW := 11
			stateW := 7
			kindW := 16
			subjW := 14
			fixed := 1 + timeW + 1 + stateW + 1 + kindW + 1 + subjW + 2
			if hostW > 0 {
				fixed += hostW + 1
			}
			detW := max(14, innerW-fixed)
			var hdr string
			if hostW > 0 {
				hdr = fmt.Sprintf(" %-*s %-*s %-*s %-*s %-*s %s",
					hostW, "HOST", timeW, "TIME", stateW, "STATE", kindW, "KIND", subjW, "AGENT/LEASE", "DETAIL")
			} else {
				hdr = fmt.Sprintf(" %-*s %-*s %-*s %-*s %s",
					timeW, "TIME", stateW, "STATE", kindW, "KIND", subjW, "AGENT/LEASE", "DETAIL")
			}
			alBody = append(alBody, pal.dim+hdr+pal.reset)
			for i := 0; i < maxAlerts; i++ {
				al := alerts[i]
				tmStr := localTime(al.Time, "01-02 15:04")
				if age := m.formatInboxAge(al.Time); age != "" && age != "-" && timeW >= 11 {
					tmStr = truncateRunes(localTime(al.Time, "15:04")+" "+age, timeW)
				}
				stLbl, stClr := "RAISED", pal.yellow
				if al.Active {
					stLbl, stClr = "ACTIVE", pal.red
				} else if al.Event == "alert-cleared" {
					stLbl, stClr = "CLEARED", pal.green
				}
				who := firstNonEmpty(al.Agent, firstNonEmpty(al.Lease, firstNonEmpty(al.Subject, "-")))
				if al.Agent != "" && al.Lease != "" {
					who = al.Agent + "/" + al.Lease
				}
				detail := truncateRunes(sanitizeInboxOneLine(al.Detail), detW)
				var line string
				if hostW > 0 {
					hostCell := padRightRunes(truncateRunes(firstNonEmpty(al.Host, "-"), hostW), hostW)
					line = fmt.Sprintf(" %s%s%s %s%s%s %s%s%s %s %s %s",
						pal.cyan, hostCell, pal.reset,
						pal.dim, padRightRunes(truncateRunes(tmStr, timeW), timeW), pal.reset,
						stClr, padRightRunes(stLbl, stateW), pal.reset,
						padRightRunes(truncateRunes(al.Kind, kindW), kindW),
						padRightRunes(truncateRunes(who, subjW), subjW),
						detail)
				} else {
					line = fmt.Sprintf(" %s%s%s %s%s%s %s %s %s",
						pal.dim, padRightRunes(truncateRunes(tmStr, timeW), timeW), pal.reset,
						stClr, padRightRunes(stLbl, stateW), pal.reset,
						padRightRunes(truncateRunes(al.Kind, kindW), kindW),
						padRightRunes(truncateRunes(who, subjW), subjW),
						detail)
				}
				alBody = append(alBody, line)
			}
		} else {
			for i := 0; i < maxAlerts; i++ {
				al := alerts[i]
				stLbl, stClr := "!", pal.yellow
				if al.Active {
					stLbl, stClr = "●", pal.red
				} else if al.Event == "alert-cleared" {
					stLbl, stClr = "✓", pal.green
				}
				prefix := ""
				if m.fleetEnabled && al.Host != "" {
					prefix = pal.cyan + truncateRunes(al.Host, 6) + pal.reset + " "
				}
				head := fmt.Sprintf(" %s%s%s %s%s ", stClr, stLbl, pal.reset, prefix, truncateRunes(al.Kind, 14))
				rem := max(4, innerW-tuiVisibleWidth(head))
				alBody = append(alBody, head+truncateRunes(sanitizeInboxOneLine(al.Detail), rem))
			}
		}
	}

	alBox := tuiBox(alertsTitle, alertsNote, alBody, width, pal)
	blocks = append(blocks, tuiVBlock{
		kind:  "alerts",
		title: alertsTitle,
		tab:   tuiTabInbox,
		lines: alBox,
	})

	return blocks
}
