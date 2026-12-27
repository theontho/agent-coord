//go:build windows

package main

import (
	"sync"

	win "golang.org/x/sys/windows"
)

// handleWatcher waits on each watched process's handle (with a cancel
// event) in a goroutine of its own.
type handleWatcher struct {
	mu      sync.Mutex
	watched map[int]*handleWatch
	wake    func(pid int)
}

type handleWatch struct{ process, cancel win.Handle }

func newExitWatcher(wake func(pid int)) exitWatcher {
	return &handleWatcher{watched: map[int]*handleWatch{}, wake: wake}
}

func (w *handleWatcher) watch(pid int) error {
	h, err := openProcess(pid, synchronize)
	if err != nil {
		return err
	}
	cancel, err := win.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		win.CloseHandle(h)
		return err
	}
	e := &handleWatch{h, cancel}
	w.mu.Lock()
	if old, ok := w.watched[pid]; ok {
		_ = win.SetEvent(old.cancel)
	}
	w.watched[pid] = e
	w.mu.Unlock()
	go func() {
		r, _ := win.WaitForMultipleObjects([]win.Handle{e.process, e.cancel}, false, win.INFINITE)
		w.mu.Lock()
		if w.watched[pid] == e {
			delete(w.watched, pid)
		}
		w.mu.Unlock()
		// Nobody else reaches e now: unwatch signals cancel only while
		// e is still listed.
		win.CloseHandle(e.process)
		win.CloseHandle(e.cancel)
		if r == win.WAIT_OBJECT_0 {
			w.wake(pid)
		}
	}()
	return nil
}

func (w *handleWatcher) unwatch(pid int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if e, ok := w.watched[pid]; ok {
		delete(w.watched, pid)
		_ = win.SetEvent(e.cancel)
	}
}

func (w *handleWatcher) close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	for pid, e := range w.watched {
		delete(w.watched, pid)
		_ = win.SetEvent(e.cancel)
	}
}
