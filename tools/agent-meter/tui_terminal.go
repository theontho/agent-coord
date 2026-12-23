package meter

import (
	"fmt"
	"io"
	"slices"
	"sync"
	"sync/atomic"
)

// tuiTerminal is the terminal while the TUI owns it: raw mode, alternate
// screen, hidden cursor and mouse reporting. close puts it back, once, from
// whichever goroutine gets there first.
type tuiTerminal struct {
	mu       sync.Mutex
	out      io.Writer
	leave    string // sequence that undoes the one written on entry
	restore  func() // leaves raw mode
	closed   bool
	warnings []string
}

// tuiWarningsMax bounds the warnings held back while the TUI is up.
const tuiWarningsMax = 20

// activeTuiTerminal is nil unless an interactive TUI is running.
var activeTuiTerminal atomic.Pointer[tuiTerminal]

func openTuiTerminal(out io.Writer, enter, leave string, restore func()) *tuiTerminal {
	t := &tuiTerminal{out: out, leave: leave, restore: restore}
	_, _ = io.WriteString(out, enter)
	activeTuiTerminal.Store(t)
	return t
}

// write sends s to the terminal unless it was already handed back.
func (t *tuiTerminal) write(s string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.closed {
		_, _ = io.WriteString(t.out, s)
	}
}

func (t *tuiTerminal) close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return
	}
	t.closed = true
	_, _ = io.WriteString(t.out, t.leave)
	t.restore()
	activeTuiTerminal.CompareAndSwap(t, nil)
	for _, w := range t.warnings {
		fmt.Fprintln(stderr, w)
	}
}

// restoreTerminalOnPanic is deferred first thing in every goroutine the TUI can
// start. Only the panicking goroutine's deferred functions run, so without it a
// panic in a background refresh leaves the shell in raw mode with mouse reports
// on. The panic goes on afterwards, so its trace is readable and the exit status
// stays a crash's. Outside the TUI it does nothing.
func restoreTerminalOnPanic() {
	t := activeTuiTerminal.Load()
	if t == nil {
		return
	}
	if v := recover(); v != nil {
		t.close()
		panic(v)
	}
}

// warnf prints a warning on stderr. While the TUI is up it is held back (and
// repeats dropped) until the terminal is restored, instead of landing in the
// middle of a frame.
func warnf(format string, args ...any) {
	msg := "agent-coord: " + fmt.Sprintf(format, args...)
	if t := activeTuiTerminal.Load(); t != nil {
		t.mu.Lock()
		defer t.mu.Unlock()
		if !t.closed {
			if len(t.warnings) < tuiWarningsMax && !slices.Contains(t.warnings, msg) {
				t.warnings = append(t.warnings, msg)
			}
			return
		}
	}
	fmt.Fprintln(stderr, msg)
}
