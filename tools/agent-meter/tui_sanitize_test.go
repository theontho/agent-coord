package meter

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
	"unsafe"
)

// hostileText covers each family of terminal control a label, agent name,
// title or peer reply could carry: OSC 52 (clipboard) and OSC 0 (title) ended
// by BEL and ST, CSI (clear, cursor), DCS, APC, an SGR conceal, an OSC 8 link,
// 8-bit C1 introducers both as runes and as raw bytes, and bare C0 bytes.
const hostileText = "\x1b]52;c;ZXZpbA==\a\x1b]0;owned\x1b\\\x1b[2J\x1b[1;1H\x1bP1$r\x1b\\\x1b_apc\x1b\\" +
	"\x1b[8;31m\x1b]8;;http://evil.invalid/\x1b\\\u009b2J\u009d0;t\u009c\x9b3J\r\n\b\v\x7f\x1bc"

// poisonStrings puts hostile in front of every non-empty string reachable from
// v, map keys in the skip set aside. v must be addressable.
func poisonStrings(v reflect.Value, skipKeys map[string]bool, depth int) {
	if depth > 24 || v.Type() == reflect.TypeOf(time.Time{}) {
		return
	}
	if v.CanAddr() && !v.CanSet() {
		v = reflect.NewAt(v.Type(), unsafe.Pointer(v.UnsafeAddr())).Elem()
	}
	switch v.Kind() {
	case reflect.String:
		if v.Len() > 0 {
			v.SetString(hostileText + v.String())
		}
	case reflect.Pointer:
		if !v.IsNil() {
			poisonStrings(v.Elem(), skipKeys, depth+1)
		}
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			poisonStrings(v.Field(i), skipKeys, depth+1)
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			poisonStrings(v.Index(i), skipKeys, depth+1)
		}
	case reflect.Interface:
		if !v.IsNil() {
			n := reflect.New(v.Elem().Type()).Elem()
			n.Set(v.Elem())
			poisonStrings(n, skipKeys, depth+1)
			v.Set(n)
		}
	case reflect.Map:
		if v.IsNil() {
			return
		}
		out := reflect.MakeMap(v.Type())
		for it := v.MapRange(); it.Next(); {
			k := reflect.New(v.Type().Key()).Elem()
			k.Set(it.Key())
			if k.Kind() != reflect.String || !skipKeys[k.String()] {
				poisonStrings(k, skipKeys, depth+1)
			}
			e := reflect.New(v.Type().Elem()).Elem()
			e.Set(it.Value())
			poisonStrings(e, skipKeys, depth+1)
			out.SetMapIndex(k, e)
		}
		v.Set(out)
	}
}

// statusFieldNames are the map keys of a status reply that are field names,
// not text somebody chose.
var statusFieldNames = map[string]bool{
	"capacity": true, "free": true, "cores": true, "mem": true, "available": true, "load": true,
	"leases": true, "queue": true, "locks": true, "alerts": true, "id": true, "agent": true,
	"project": true, "label": true, "granted": true, "mem_used": true, "reason": true, "why": true,
	"host": true, "name": true, "kind": true, "subject": true, "detail": true, "lease": true,
}

// assertOnlyTerminalText fails when frame holds anything but printable runes,
// newlines between rows and the renderer's own SGR styling.
func assertOnlyTerminalText(t *testing.T, label, frame string, color bool) {
	t.Helper()
	if !utf8.ValidString(frame) {
		t.Fatalf("%s: frame is not valid UTF-8", label)
	}
	for i := 0; i < len(frame); {
		r, sz := utf8.DecodeRuneInString(frame[i:])
		switch {
		case r == 0x1b:
			j := i + 2
			for j < len(frame) && (frame[j] == ';' || (frame[j] >= '0' && frame[j] <= '9')) {
				j++
			}
			if !color || i+1 >= len(frame) || frame[i+1] != '[' || j >= len(frame) || frame[j] != 'm' {
				t.Fatalf("%s: escape sequence reached the terminal: %q", label, frame[i:min(len(frame), i+24)])
			}
			if seq := frame[i : j+1]; seq == "\x1b[8;31m" {
				t.Fatalf("%s: styling from untrusted text reached the terminal: %q", label, seq)
			}
			i = j + 1
			continue
		case r != '\n' && (r < 0x20 || (r >= 0x7f && r <= 0x9f)):
			t.Fatalf("%s: control character %U reached the terminal near %q", label, r, frame[max(0, i-20):min(len(frame), i+20)])
		}
		i += sz
	}
}

// poisonedTuiModel is the fleet sample model with every string its data
// sources supplied made hostile.
func poisonedTuiModel(now int64, fleetOn bool) *tuiModel {
	m := buildFleetAllTabsTestModel(now, fleetOn)
	msgs := []TuiInboxMessage{{ID: 7, Host: "lin-box-a", From: "codex-a", To: "claude-1", Text: "first line\nsecond line", Time: float64(now - 60)}}
	alerts := []TuiAlertItem{{Kind: "stall", Host: "lin-box-a", Subject: "L401", Detail: "no progress", Agent: "codex-a", Lease: "L401", Time: float64(now - 30), Event: "active", Active: true}}
	m.snap.inboxMessages, m.snap.alerts = msgs, alerts
	m.snap.loadedInbox, m.snap.loadedAlerts = true, true
	m.snap.inboxFleet, m.snap.alertsFleet = fleetOn, fleetOn
	m.snap.fleet.InboxMessages, m.snap.fleet.Alerts = msgs, alerts
	m.snap.fleet.Hosts[1].Error = "ssh failed"
	m.snap.usageErr, m.snap.fleetErr, m.snap.statusErr = "usage failed", "peer failed", "status failed"
	m.notice = "sent to codex-a"
	poisonStrings(reflect.ValueOf(&m.snap).Elem(), statusFieldNames, 0)
	poisonStrings(reflect.ValueOf(&m.notice).Elem(), statusFieldNames, 0)
	m.bumpSnapGen()
	return m
}

func TestTuiUntrustedTextNeverReachesTerminal(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC).Unix()
	for _, fleetOn := range []bool{false, true} {
		mTabs := poisonedTuiModel(now, fleetOn)
		for tab := tuiTab(0); tab < tuiTabCount; tab++ {
			mTabs.detailOpen[tab] = true
		}
		mSess := poisonedTuiModel(now, fleetOn)
		mSess.sessionViewOpen = true
		mSess.sessionViewSession = mSess.snap.linked.Sessions[0]
		mSess.sessionViewSeries = &TuiSessionSeries{HostErr: hostileText + "no series"}

		mJob := poisonedTuiModel(now, fleetOn)
		mJob.jobViewOpen = true
		mJob.jobViewJob = mJob.snap.recentJobs[0]
		mJob.jobViewSeries = &TuiJobSeries{Err: hostileText + "no series"}

		for _, sz := range [][2]int{{150, 42}, {44, 24}} {
			w, h := sz[0], sz[1]
			for _, privacy := range []int{0, 2} {
				check := func(m *tuiModel, label string) {
					t.Helper()
					m.privacy = privacy
					for _, color := range []bool{false, true} {
						tag := fmt.Sprintf("%s fleet=%v %dx%d privacy=%d color=%v", label, fleetOn, w, h, privacy, color)
						frame := m.renderFrame(w, h, color)
						assertOnlyTerminalText(t, tag, frame, color)
						lines := strings.Split(frame, "\n")
						if len(lines) != h {
							t.Fatalf("%s: %d rows, want %d", tag, len(lines), h)
						}
						for i, ln := range lines {
							if vw := tuiVisibleWidth(ln); vw != w {
								t.Fatalf("%s: row %d is %d cells, want %d: %q", tag, i, vw, w, ln)
							}
						}
					}
				}
				for tab := tuiTab(0); tab < tuiTabCount; tab++ {
					mTabs.tab = tab
					check(mTabs, tuiTabNames[tab])
				}
				check(mSess, "session view")
				check(mJob, "job view")
			}
		}
	}
}

// A tab that draws text the snapshot cleaning does not know about is still
// covered by the last step of renderFrame.
func TestTuiGuardFrameDropsEverythingButStyling(t *testing.T) {
	own := tuiColorPalette.bold + "title" + tuiColorPalette.reset + " │ ok ▸ 日本"
	if got := tuiGuardFrame(own+"\n"+own, true); got != own+"\n"+own {
		t.Fatalf("own styling changed: %q", got)
	}
	got := tuiGuardFrame("a"+strings.ReplaceAll(hostileText, "\n", "")+"b\n"+own, true)
	first, second, _ := strings.Cut(got, "\n")
	if second != own {
		t.Fatalf("the row after a hostile one changed: %q", second)
	}
	assertOnlyTerminalText(t, "guarded", strings.ReplaceAll(first, "\x1b[8;31m", "")+"\n"+second, true)
	if got := tuiGuardFrame(own, false); strings.Contains(got, "\x1b") || !strings.Contains(got, "title │ ok") {
		t.Fatalf("no-color frame = %q", got)
	}
	// An unterminated sequence costs its own row only.
	if got := tuiGuardFrame("x\x1b]52;c;AAAA\nnext", true); got != "x\nnext" {
		t.Fatalf("unterminated OSC: %q", got)
	}
}

func FuzzTuiGuardFrame(f *testing.F) {
	f.Add(hostileText)
	f.Add("\x1b[1mplain\x1b[0m\nrow")
	f.Add("\xc2\x9b2J\x1b\x1b]0;x\a\x1b[38;2;1;2;3")
	f.Fuzz(func(t *testing.T, s string) {
		got := strings.ReplaceAll(tuiGuardFrame(s, true), "\x1b[8;31m", "")
		assertOnlyTerminalText(t, "guard", got, true)
		fit := tuiFit(s, 20)
		assertOnlyTerminalText(t, "fit", strings.ReplaceAll(fit, "\x1b[8;31m", ""), true)
		if w := tuiVisibleWidth(fit); w != 20 || strings.Contains(fit, "\n") {
			t.Fatalf("tuiFit(%q) = %q, %d cells", s, fit, w)
		}
	})
}

// Refresh goroutines and the fleet cache share the values in a snapshot, so
// cleaning copies what it changes; message line breaks survive it.
func TestTuiCleanValueCopiesSharedData(t *testing.T) {
	t.Parallel()
	shared := map[string]any{"locks": map[string]any{"gpu\x1b[2J": map[string]any{"reason": "a\nb"}}}
	msgs := []TuiInboxMessage{{From: "x\ny", Text: "one\r\ntwo\x1b]0;t\a"}}
	snap := tuiSnapshot{status: shared, inboxMessages: msgs, fleet: &FleetSnapshot{allLinked: LinkedUsageReport{Sessions: []LinkedSession{{Title: "t\a"}}}}}
	fleet := snap.fleet
	tuiCleanValue(&snap)
	want := map[string]any{"locks": map[string]any{"gpu": map[string]any{"reason": "a b"}}}
	if !reflect.DeepEqual(snap.status, want) {
		t.Fatalf("status = %#v", snap.status)
	}
	if m := snap.inboxMessages[0]; m.From != "x y" || m.Text != "one\ntwo" {
		t.Fatalf("message = %#v", m)
	}
	if snap.fleet.allLinked.Sessions[0].Title != "t" {
		t.Fatalf("unexported field kept %q", snap.fleet.allLinked.Sessions[0].Title)
	}
	if _, ok := shared["locks"].(map[string]any)["gpu\x1b[2J"]; !ok || msgs[0].From != "x\ny" || fleet.allLinked.Sessions[0].Title != "t\a" {
		t.Fatal("shared data was modified in place")
	}
}

func TestTuiWideTextKeepsColumns(t *testing.T) {
	t.Parallel()
	if got := tuiFit("日本語", 5); got != "日本 " {
		t.Fatalf("tuiFit = %q", got)
	}
	for _, ln := range tuiWrapLine(strings.Repeat("日本語", 10)+" tail", 20, " ") {
		if w := tuiVisibleWidth(ln); w > 20 {
			t.Fatalf("wrapped line is %d cells: %q", w, ln)
		}
	}
}
