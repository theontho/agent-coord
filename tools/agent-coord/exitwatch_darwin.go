//go:build darwin

package main

import (
	"sync"

	"golang.org/x/sys/unix"
)

// kqueueWatcher waits for NOTE_EXIT on the watched PIDs in one goroutine.
type kqueueWatcher struct {
	mu      sync.Mutex
	kq      int
	watched map[int]bool
	wake    func()
}

const kqueueStop = 1 // EVFILT_USER ident that ends the loop

func newExitWatcher(wake func()) exitWatcher {
	kq, err := unix.Kqueue()
	if err != nil {
		return nil
	}
	unix.CloseOnExec(kq)
	var ev unix.Kevent_t
	unix.SetKevent(&ev, kqueueStop, unix.EVFILT_USER, unix.EV_ADD|unix.EV_CLEAR)
	if _, err := unix.Kevent(kq, []unix.Kevent_t{ev}, nil, nil); err != nil {
		unix.Close(kq)
		return nil
	}
	w := &kqueueWatcher{kq: kq, watched: map[int]bool{}, wake: wake}
	go w.loop()
	return w
}

func (w *kqueueWatcher) loop() {
	events := make([]unix.Kevent_t, 16)
	for {
		n, err := unix.Kevent(w.kq, nil, events, nil)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return
		}
		fired := false
		for _, e := range events[:n] {
			if e.Filter == unix.EVFILT_USER {
				unix.Close(w.kq)
				return
			}
			fired = true
		}
		if fired {
			w.wake()
		}
	}
}

func (w *kqueueWatcher) watch(pid int) error {
	var ev unix.Kevent_t
	unix.SetKevent(&ev, pid, unix.EVFILT_PROC, unix.EV_ADD|unix.EV_ONESHOT)
	ev.Fflags = unix.NOTE_EXIT
	if _, err := unix.Kevent(w.kq, []unix.Kevent_t{ev}, nil, nil); err != nil {
		if err == unix.ESRCH { // already gone
			w.wake()
		}
		return err
	}
	w.mu.Lock()
	w.watched[pid] = true
	w.mu.Unlock()
	return nil
}

func (w *kqueueWatcher) unwatch(pid int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.watched[pid] {
		var ev unix.Kevent_t
		unix.SetKevent(&ev, pid, unix.EVFILT_PROC, unix.EV_DELETE)
		_, _ = unix.Kevent(w.kq, []unix.Kevent_t{ev}, nil, nil) // gone already after a one-shot exit
		delete(w.watched, pid)
	}
}

func (w *kqueueWatcher) close() {
	var ev unix.Kevent_t
	unix.SetKevent(&ev, kqueueStop, unix.EVFILT_USER, 0)
	ev.Fflags = unix.NOTE_TRIGGER
	_, _ = unix.Kevent(w.kq, []unix.Kevent_t{ev}, nil, nil)
}
